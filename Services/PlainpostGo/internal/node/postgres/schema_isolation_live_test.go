package postgres

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

const schemaIsolationPostgresImage = "postgres:18.6-alpine3.24@sha256:d3e1620b530c944afa6e887d22eb899824da68e19c52024bf98f5220c88a65b2"

var schemaIsolationHelperNames []string
var schemaIsolationHelperSequence int

// TestNodeSchemaIsolationLive owns one disposable PostgreSQL 18 instance. It is
// deliberately opt-in because Docker access is an integration prerequisite,
// not a unit-test dependency.
func TestNodeSchemaIsolationLive(t *testing.T) {
	if os.Getenv("PLAINPOST_RUN_SCHEMA_ISOLATION") != "1" {
		t.Skip("set PLAINPOST_RUN_SCHEMA_ISOLATION=1 to run the disposable PostgreSQL isolation owner")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatal("Docker is required for the PostgreSQL isolation owner")
	}
	schemaIsolationHelperNames = nil
	schemaIsolationHelperSequence = 0

	repository := schemaIsolationRepositoryRoot(t)
	initDirectory := filepath.Join(repository, "Deploy", "sync-node", "postgres", "init")
	for _, name := range []string{"010-plainpost-databases.sh", "020-plainpost-privileges.sql"} {
		if _, err := os.Stat(filepath.Join(initDirectory, name)); err != nil {
			t.Fatalf("required PostgreSQL init asset %s is unavailable", name)
		}
	}

	secrets := t.TempDir()
	tlsDirectory := t.TempDir()
	rootCertificate := schemaIsolationTLSFiles(t, tlsDirectory)
	t.Setenv("PGSSLROOTCERT", rootCertificate)
	passwords := schemaIsolationPasswords(t, secrets)
	schemaIsolationWriteBackupPGPass(t, secrets, passwords["backup"])
	schemaIsolationAssertAlpineUnsafeCredentialRejection(t, initDirectory, secrets)
	container := fmt.Sprintf("plainpost-node-schema-%d", os.Getpid())
	network := fmt.Sprintf("plainpost-node-schema-network-%d", os.Getpid())
	loopbackNetwork := fmt.Sprintf("plainpost-node-schema-loopback-%d", os.Getpid())
	volume := fmt.Sprintf("plainpost-node-schema-data-%d", os.Getpid())
	secretsVolume := fmt.Sprintf("plainpost-node-schema-secrets-%d", os.Getpid())
	tlsVolume := fmt.Sprintf("plainpost-node-schema-tls-%d", os.Getpid())
	cleaned := false
	cleanup := func() {
		if cleaned {
			return
		}
		resources := []struct {
			kind, name string
		}{
			{kind: "container", name: container},
			{kind: "network", name: network},
			{kind: "network", name: loopbackNetwork},
			{kind: "volume", name: secretsVolume},
			{kind: "volume", name: tlsVolume},
			{kind: "volume", name: volume},
		}
		for _, helper := range schemaIsolationHelperNames {
			resources = append(resources, struct{ kind, name string }{kind: "container", name: helper})
		}
		var failures []string
		for _, resource := range resources {
			removeArguments := []string{resource.kind, "rm", resource.name}
			if resource.kind == "container" {
				removeArguments = []string{resource.kind, "rm", "--force", resource.name}
			}
			if _, err := schemaIsolationDocker(removeArguments...); err != nil && !schemaIsolationDockerNotFound(resource.kind, resource.name, err) {
				failures = append(failures, resource.kind+"/"+resource.name+": "+err.Error())
			}
			if _, err := schemaIsolationDocker(resource.kind, "inspect", resource.name); err == nil {
				failures = append(failures, resource.kind+"/"+resource.name+" remains after removal")
			} else if !schemaIsolationDockerNotFound(resource.kind, resource.name, err) {
				failures = append(failures, resource.kind+"/"+resource.name+" absence check failed: "+err.Error())
			}
		}
		if len(failures) != 0 {
			t.Errorf("schema-isolation cleanup failed: %s", strings.Join(failures, "; "))
			return
		}
		cleaned = true
	}
	defer cleanup()
	if _, err := schemaIsolationDocker("network", "create", "--internal", network); err != nil {
		t.Fatalf("create disposable PostgreSQL network: %v", err)
	}
	if _, err := schemaIsolationDocker("network", "create", loopbackNetwork); err != nil {
		t.Fatalf("create disposable PostgreSQL loopback network: %v", err)
	}
	if internal, err := schemaIsolationDocker("network", "inspect", "--format", "{{.Internal}}", network); err != nil || internal != "true" {
		t.Fatalf("disposable PostgreSQL isolation network is not internal: %q (%v)", internal, err)
	}
	if driver, err := schemaIsolationDocker("network", "inspect", "--format", "{{.Driver}} {{.Internal}}", loopbackNetwork); err != nil || driver != "bridge false" {
		t.Fatalf("disposable PostgreSQL loopback network is not a non-internal bridge: %q (%v)", driver, err)
	}
	if _, err := schemaIsolationDocker("volume", "create", volume); err != nil {
		t.Fatalf("create disposable PostgreSQL volume: %v", err)
	}
	if _, err := schemaIsolationDocker("volume", "create", secretsVolume); err != nil {
		t.Fatalf("create disposable PostgreSQL credential volume: %v", err)
	}
	if _, err := schemaIsolationDocker("volume", "create", tlsVolume); err != nil {
		t.Fatalf("create disposable PostgreSQL TLS volume: %v", err)
	}
	if _, err := schemaIsolationDocker(
		"run", "--rm", "--entrypoint", "sh",
		"--mount", "type=volume,src="+secretsVolume+",dst=/run/secrets",
		"--mount", "type=bind,src="+secrets+",dst=/source,readonly",
		schemaIsolationPostgresImage,
		"-ceu", "cp /source/* /run/secrets/ && chmod 0600 /run/secrets/* && chown \"$(id -u postgres):$(id -g postgres)\" /run/secrets/*",
	); err != nil {
		t.Fatalf("prepare disposable PostgreSQL credential leaves: %v", err)
	}
	if _, err := schemaIsolationDocker(
		"run", "--rm", "--entrypoint", "sh",
		"--mount", "type=volume,src="+tlsVolume+",dst=/run/plainpost-public",
		"--mount", "type=bind,src="+tlsDirectory+",dst=/source,readonly",
		schemaIsolationPostgresImage,
		"-ceu", "cp /source/* /run/plainpost-public/ && chmod 0644 /run/plainpost-public/postgres-ca.pem /run/plainpost-public/postgres-server.crt && chmod 0600 /run/plainpost-public/postgres-server.key && chown \"$(id -u postgres):$(id -g postgres)\" /run/plainpost-public/*",
	); err != nil {
		t.Fatalf("prepare disposable PostgreSQL TLS leaves: %v", err)
	}

	if _, err := schemaIsolationDocker(
		"run", "--detach", "--name", container,
		"--publish", "127.0.0.1::5432",
		"--network", loopbackNetwork,
		"--mount", "type=volume,src="+volume+",dst=/var/lib/postgresql",
		"--mount", "type=bind,src="+initDirectory+",dst=/docker-entrypoint-initdb.d,readonly",
		"--mount", "type=volume,src="+secretsVolume+",dst=/run/secrets,readonly",
		"--mount", "type=volume,src="+tlsVolume+",dst=/run/plainpost-public,readonly",
		"--env", "POSTGRES_PASSWORD_FILE=/run/secrets/bootstrap-password",
		"--env", "PLAINPOST_CENTRAL_DB_PASSWORD_FILE=/run/secrets/central-password",
		"--env", "PLAINPOST_NODE_DB_PASSWORD_FILE=/run/secrets/node-password",
		"--env", "PLAINPOST_BACKUP_DB_PASSWORD_FILE=/run/secrets/backup-password",
		"--env", "PLAINPOST_RESTORE_ADMIN_DB_PASSWORD_FILE=/run/secrets/restore-admin-password",
		"--env", "PLAINPOST_RESTORE_STAGE_DB_PASSWORD_FILE=/run/secrets/restore-stage-password",
		schemaIsolationPostgresImage,
		"postgres", "-c", "ssl=on", "-c", "ssl_ca_file=/run/plainpost-public/postgres-ca.pem", "-c", "ssl_cert_file=/run/plainpost-public/postgres-server.crt", "-c", "ssl_key_file=/run/plainpost-public/postgres-server.key", "-c", "hba_file=/run/plainpost-public/pg_hba.conf",
	); err != nil {
		t.Fatalf("start disposable PostgreSQL 18: %v", err)
	}
	// OrbStack does not allocate published host ports for containers whose
	// only network is internal. Keep both networks task-owned: the internal
	// network isolates database peers, while the second task-owned bridge
	// provides only the loopback port used by the host TLS probes.
	if _, err := schemaIsolationDocker("network", "connect", network, container); err != nil {
		t.Fatalf("attach disposable PostgreSQL internal network: %v", err)
	}
	networksJSON, err := schemaIsolationDocker("inspect", "--format", "{{json .NetworkSettings.Networks}}", container)
	if err != nil || !schemaIsolationNetworkSetIsExact(networksJSON, network, loopbackNetwork) {
		t.Fatalf("disposable PostgreSQL attached network set is not exact: %q (%v)", networksJSON, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	schemaIsolationWaitReady(t, ctx, container)
	address := schemaIsolationPublishedAddress(t, container)
	schemaIsolationAssertAlpineCredentialLeafSupport(t, container)
	schemaIsolationAssertPlaintextDenied(t, address, passwords["bootstrap"])

	bootstrap := schemaIsolationBootstrapPool(t, ctx, schemaIsolationURL(address, "postgres", passwords["bootstrap"], "postgres", ""))
	defer bootstrap.Close()
	var version int
	if err := bootstrap.QueryRow(ctx, "SELECT current_setting('server_version_num')::integer").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version < 180000 || version >= 190000 {
		t.Fatalf("disposable image resolved PostgreSQL server version %d, want PostgreSQL 18", version)
	}

	nodeURL := schemaIsolationURL(address, "plainpost_sync_node", passwords["node"], "plainpost_sync_node", "")

	nodeProductionURL := schemaIsolationProductionNodeURL(t, address, ProductionNodeRole, passwords["node"])
	nodeRepository, err := OpenProduction(ctx, nodeProductionURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodeRepository.Migrate(ctx); err != nil {
		t.Fatalf("apply node migrations: %v", err)
	}
	nodeRepository.Close()

	nodeAdmin := schemaIsolationPool(t, schemaIsolationURL(address, "plainpost_sync_node", passwords["bootstrap"], "postgres", ""), false)
	defer nodeAdmin.Close()
	node := schemaIsolationPool(t, nodeURL, true)
	defer node.Close()
	restoreAdmin := schemaIsolationPool(t, schemaIsolationURL(address, "plainpost_sync_node", passwords["restore-admin"], "plainpost_restore_admin", ""), false)
	defer restoreAdmin.Close()
	if _, err := bootstrap.Exec(ctx, "GRANT CONNECT ON DATABASE plainpost_sync_node TO plainpost_restore_stage"); err != nil {
		t.Fatal(err)
	}
	restoreStage := schemaIsolationPool(t, schemaIsolationURL(address, "plainpost_sync_node", passwords["restore-stage"], "plainpost_restore_stage", ""), false)
	defer restoreStage.Close()
	schemaIsolationAssertCatalog(t, ctx, bootstrap, nodeAdmin)
	schemaIsolationAssertSetRole(t, ctx, restoreAdmin, "plainpost_restore_stage", true)
	schemaIsolationAssertSetRole(t, ctx, restoreAdmin, "plainpost_sync_node", true)
	schemaIsolationAssertSetRole(t, ctx, restoreStage, "plainpost_restore_admin", false)
	if _, err := bootstrap.Exec(ctx, "REVOKE CONNECT ON DATABASE plainpost_sync_node FROM plainpost_restore_stage"); err != nil {
		t.Fatalf("revoke temporary restore-stage CONNECT: %v", err)
	}
	schemaIsolationAssertSetRole(t, ctx, node, "plainpost_restore_admin", false)
	schemaIsolationAssertConnectionDenied(t, schemaIsolationURL(address, "plainpost_sync_node", passwords["central"], "plainpost_central", ""))
	schemaIsolationAssertConnectionDenied(t, schemaIsolationURL(address, "plainpost_central", passwords["node"], "plainpost_sync_node", ""))
	for _, credential := range []struct {
		password, role string
	}{
		{password: "central", role: "plainpost_central"},
		{password: "node", role: "plainpost_sync_node"},
		{password: "backup", role: "plainpost_backup"},
	} {
		schemaIsolationAssertConnectionDenied(t, schemaIsolationURL(address, "postgres", passwords[credential.password], credential.role, ""))
	}

	for _, pool := range []*pgxpool.Pool{node} {
		schemaIsolationRequirePermissionDenied(t, schemaIsolationExec(ctx, pool, "CREATE ROLE plainpost_task2_forbidden"))
		schemaIsolationRequirePermissionDenied(t, schemaIsolationExec(ctx, pool, "CREATE DATABASE plainpost_task2_forbidden"))
		schemaIsolationRequirePermissionDenied(t, schemaIsolationExec(ctx, pool, "CREATE EXTENSION hstore"))
		var mayCreateDatabaseObjects bool
		if err := pool.QueryRow(ctx, "SELECT has_database_privilege(current_user,current_database(),'CREATE')").Scan(&mayCreateDatabaseObjects); err != nil {
			t.Fatal(err)
		}
		if mayCreateDatabaseObjects {
			t.Fatal("application role retains CREATE on its database")
		}
	}

	backupNode := schemaIsolationPool(t, schemaIsolationURL(address, "plainpost_sync_node", passwords["backup"], "plainpost_backup", ""), false)
	defer backupNode.Close()
	for _, proof := range []struct {
		pool  *pgxpool.Pool
		query string
	}{
		{pool: backupNode, query: "SELECT count(*) FROM node_schema_migrations"},
	} {
		var count int
		if err := proof.pool.QueryRow(ctx, proof.query).Scan(&count); err != nil {
			t.Fatalf("backup SELECT %q: %v", proof.query, err)
		}
	}
	schemaIsolationRequirePermissionDenied(t, schemaIsolationExec(ctx, backupNode, "INSERT INTO node_schema_migrations(version,name,checksum) VALUES(999,'forbidden',decode(repeat('00',32),'hex'))"))
	schemaIsolationAssertBackupSequenceAccess(t, ctx, node, backupNode, "public")
	schemaIsolationAssertMigratedFunctionsProtected(t, ctx, node)
	schemaIsolationAssertBackupDefaultPrivileges(t, ctx, node, backupNode, "public", "node")
	var nodeInstallation string
	if err := node.QueryRow(ctx, "SELECT tenant_id::text FROM node_tenants WHERE installation").Scan(&nodeInstallation); err != nil {
		t.Fatalf("read node installation tenant: %v", err)
	}
	schemaIsolationAssertLogicalBackup(t, container, nodeInstallation)
	schemaIsolationAssertProductionNodeOpenDenied(t, ctx, bootstrap, nodeProductionURL)
	schemaIsolationAssertProductionMigratorOpen(t, ctx, bootstrap, address, nodeProductionURL)

	for _, pool := range []*pgxpool.Pool{bootstrap, nodeAdmin, node, restoreAdmin, restoreStage, backupNode} {
		pool.Close()
	}
	cleanup()
	if _, err := schemaIsolationDocker("container", "inspect", container); err == nil {
		t.Fatal("disposable PostgreSQL container remains after cleanup")
	}
	for _, helper := range schemaIsolationHelperNames {
		if _, err := schemaIsolationDocker("container", "inspect", helper); err == nil {
			t.Fatalf("disposable PostgreSQL helper container remains after cleanup: %s", helper)
		}
	}
	if _, err := schemaIsolationDocker("volume", "inspect", volume); err == nil {
		t.Fatal("disposable PostgreSQL volume remains after cleanup")
	}
	if _, err := schemaIsolationDocker("volume", "inspect", secretsVolume); err == nil {
		t.Fatal("disposable PostgreSQL credential volume remains after cleanup")
	}
	if _, err := schemaIsolationDocker("volume", "inspect", tlsVolume); err == nil {
		t.Fatal("disposable PostgreSQL TLS volume remains after cleanup")
	}
	if _, err := schemaIsolationDocker("network", "inspect", network); err == nil {
		t.Fatal("disposable PostgreSQL network remains after cleanup")
	}
	if _, err := schemaIsolationDocker("network", "inspect", loopbackNetwork); err == nil {
		t.Fatal("disposable PostgreSQL loopback network remains after cleanup")
	}
	t.Logf("schema-isolation cleanup container=%s network=%s loopback-network=%s volume=%s credential-volume=%s tls-volume=%s", container, network, loopbackNetwork, volume, secretsVolume, tlsVolume)
}

func schemaIsolationRepositoryRoot(t *testing.T) string {
	t.Helper()
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(workingDirectory, "..", "..", "..", "..", ".."))
}

func schemaIsolationTLSFiles(t *testing.T, directory string) string {
	t.Helper()
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Minute)
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "plainpost-test-postgres-ca"},
		NotBefore:             now,
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCertificate, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	serverKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	serverTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    now,
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, caCertificate, &serverKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, block *pem.Block, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(block), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	root := write("postgres-ca.pem", &pem.Block{Type: "CERTIFICATE", Bytes: caDER}, 0o644)
	write("postgres-server.crt", &pem.Block{Type: "CERTIFICATE", Bytes: serverDER}, 0o644)
	write("postgres-server.key", &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(serverKey)}, 0o600)
	if err := os.WriteFile(filepath.Join(directory, "pg_hba.conf"), []byte("local all all trust\nhostssl all all 0.0.0.0/0 scram-sha-256\nhostssl all all ::/0 scram-sha-256\nhostnossl all all 0.0.0.0/0 reject\nhostnossl all all ::/0 reject\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func schemaIsolationProductionNodeURL(t *testing.T, address, role, password string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	value := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(role, password),
		Host:   net.JoinHostPort("localhost", port),
		Path:   "/" + ProductionNodeDatabase,
	}
	value.RawQuery = url.Values{"sslmode": {"verify-full"}}.Encode()
	return value.String()
}

func schemaIsolationAssertProductionNodeOpenDenied(t *testing.T, ctx context.Context, bootstrap *pgxpool.Pool, nodeURL string) {
	t.Helper()
	assertDenied := func(reason string) {
		t.Helper()
		repository, err := OpenProduction(ctx, nodeURL)
		if repository != nil {
			repository.Close()
		}
		if err == nil {
			t.Fatalf("production Node opener accepted %s", reason)
		}
		if strings.Contains(err.Error(), "node-password") {
			t.Fatalf("production Node opener leaked credentials for %s: %v", reason, err)
		}
	}
	assertAllowed := func(reason string) {
		t.Helper()
		repository, err := OpenProduction(ctx, nodeURL)
		if err != nil {
			t.Fatalf("production Node opener stayed unavailable after restoring %s: %v", reason, err)
		}
		repository.Close()
	}
	if _, err := bootstrap.Exec(ctx, "ALTER ROLE plainpost_sync_node SUPERUSER"); err != nil {
		t.Fatal(err)
	}
	assertDenied("an elevated Node role")
	if _, err := bootstrap.Exec(ctx, "ALTER ROLE plainpost_sync_node NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	assertAllowed("the restricted Node role")
	if _, err := bootstrap.Exec(ctx, "ALTER DATABASE plainpost_central OWNER TO plainpost_sync_node"); err != nil {
		t.Fatal(err)
	}
	assertDenied("the Node role owning another connectable database")
	if _, err := bootstrap.Exec(ctx, "ALTER DATABASE plainpost_central OWNER TO postgres"); err != nil {
		t.Fatal(err)
	}
	assertAllowed("the other database owner")
	if _, err := bootstrap.Exec(ctx, "GRANT CONNECT ON DATABASE plainpost_central TO plainpost_sync_node"); err != nil {
		t.Fatal(err)
	}
	assertDenied("Node CONNECT access to another database")
	if _, err := bootstrap.Exec(ctx, "REVOKE CONNECT ON DATABASE plainpost_central FROM plainpost_sync_node"); err != nil {
		t.Fatal(err)
	}
	assertAllowed("cross-database CONNECT")
	if _, err := bootstrap.Exec(ctx, "CREATE ROLE plainpost_task2_set_role NOLOGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := bootstrap.Exec(ctx, "GRANT plainpost_task2_set_role TO plainpost_sync_node"); err != nil {
		t.Fatal(err)
	}
	assertDenied("Node membership that permits SET ROLE")
	if _, err := bootstrap.Exec(ctx, "REVOKE plainpost_task2_set_role FROM plainpost_sync_node"); err != nil {
		t.Fatal(err)
	}
	if _, err := bootstrap.Exec(ctx, "DROP ROLE plainpost_task2_set_role"); err != nil {
		t.Fatal(err)
	}
	assertAllowed("Node role membership")
	if _, err := bootstrap.Exec(ctx, "ALTER DATABASE plainpost_sync_node OWNER TO plainpost_sync_node"); err != nil {
		t.Fatal(err)
	}
	assertDenied("a Node-owned database")
	if _, err := bootstrap.Exec(ctx, "ALTER DATABASE plainpost_sync_node OWNER TO postgres"); err != nil {
		t.Fatal(err)
	}
}

// schemaIsolationAssertProductionMigratorOpen gives the database the hosted
// cell's migrator, as its PostgreSQL bootstrap creates it: migration opens it in multi mode only, serving never does, and the live-role check
// refuses any drift from BYPASSRLS, NOSUPERUSER and sole database ownership.
func schemaIsolationAssertProductionMigratorOpen(t *testing.T, ctx context.Context, bootstrap *pgxpool.Pool, address, nodeURL string) {
	t.Helper()
	exec := func(statement string) {
		t.Helper()
		if _, err := bootstrap.Exec(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	secret := make([]byte, 24)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	password := fmt.Sprintf("%x", secret)
	exec("CREATE ROLE plainpost_node_migrator LOGIN BYPASSRLS NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION PASSWORD '" + password + "'")
	exec("ALTER DATABASE plainpost_sync_node OWNER TO plainpost_node_migrator")
	// The owner changes above dropped the Node role's CONNECT; both the hosted
	// and the single-Node layouts grant it explicitly.
	exec("GRANT CONNECT ON DATABASE plainpost_sync_node TO plainpost_sync_node")
	migratorURL := schemaIsolationProductionNodeURL(t, address, ProductionNodeMigratorRole, password)
	open := func(reason string, want bool, opener func() (*Repository, error)) {
		t.Helper()
		repository, err := opener()
		if repository != nil {
			repository.Close()
		}
		if want && err != nil {
			t.Fatalf("production opener refused %s: %v", reason, err)
		}
		if !want && err == nil {
			t.Fatalf("production opener accepted %s", reason)
		}
		if err != nil && strings.Contains(err.Error(), password) {
			t.Fatalf("production opener leaked credentials for %s: %v", reason, err)
		}
	}
	migrate := func() (*Repository, error) { return OpenProductionMigration(ctx, migratorURL, tenant.Multi) }
	open("the hosted migrator for migration", true, migrate)
	open("the migrator in single mode", false, func() (*Repository, error) { return OpenProductionMigration(ctx, migratorURL, tenant.Single) })
	open("the migrator for serving", false, func() (*Repository, error) { return OpenProduction(ctx, migratorURL) })
	open("the migrator for multi-mode serving", false, func() (*Repository, error) { return OpenProductionTenancy(ctx, migratorURL, tenant.Multi) })
	open("the runtime role for single-mode migration", true, func() (*Repository, error) { return OpenProductionMigration(ctx, nodeURL, tenant.Single) })
	open("the runtime role for serving beside the migrator-owned database", true, func() (*Repository, error) { return OpenProduction(ctx, nodeURL) })
	for _, drift := range []struct{ reason, apply, undo string }{
		{"a migrator without BYPASSRLS", "ALTER ROLE plainpost_node_migrator NOBYPASSRLS", "ALTER ROLE plainpost_node_migrator BYPASSRLS"},
		{"a superuser migrator", "ALTER ROLE plainpost_node_migrator SUPERUSER", "ALTER ROLE plainpost_node_migrator NOSUPERUSER"},
		{"a migrator with CREATEDB", "ALTER ROLE plainpost_node_migrator CREATEDB", "ALTER ROLE plainpost_node_migrator NOCREATEDB"},
		{"a migrator with CREATEROLE", "ALTER ROLE plainpost_node_migrator CREATEROLE", "ALTER ROLE plainpost_node_migrator NOCREATEROLE"},
		{"a migrator that does not own the Node database", "ALTER DATABASE plainpost_sync_node OWNER TO postgres", "ALTER DATABASE plainpost_sync_node OWNER TO plainpost_node_migrator"},
		{"a migrator owning another database", "ALTER DATABASE plainpost_central OWNER TO plainpost_node_migrator", "ALTER DATABASE plainpost_central OWNER TO postgres"},
		{"migrator CONNECT access to another database", "GRANT CONNECT ON DATABASE plainpost_central TO plainpost_node_migrator", "REVOKE CONNECT ON DATABASE plainpost_central FROM plainpost_node_migrator"},
		{"a migrator with REPLICATION", "ALTER ROLE plainpost_node_migrator REPLICATION", "ALTER ROLE plainpost_node_migrator NOREPLICATION"},
		{"migrator role membership", "CREATE ROLE plainpost_migrator_set_role NOLOGIN; GRANT plainpost_migrator_set_role TO plainpost_node_migrator", "REVOKE plainpost_migrator_set_role FROM plainpost_node_migrator; DROP ROLE plainpost_migrator_set_role"},
	} {
		exec(drift.apply)
		open(drift.reason, false, migrate)
		exec(drift.undo)
		open("the migrator after undoing "+drift.reason, true, migrate)
	}
	exec("ALTER DATABASE plainpost_sync_node OWNER TO postgres")
	exec("DROP ROLE plainpost_node_migrator")
}

func schemaIsolationPasswords(t *testing.T, directory string) map[string]string {
	t.Helper()
	passwords := map[string]string{
		"bootstrap":     "bootstrap-password-000000000000000000",
		"central":       "central-password-00000000000000000000",
		"node":          "node-password-00000000000000000000000000",
		"backup":        "backup-password-0000000000000000000000",
		"restore-admin": "restore-admin-password-000000000000000000",
		"restore-stage": "restore-stage-password-0000000000000000000",
	}
	for name, value := range passwords {
		if err := os.WriteFile(filepath.Join(directory, name+"-password"), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return passwords
}

func schemaIsolationWriteBackupPGPass(t *testing.T, directory, password string) {
	t.Helper()
	contents := "*:*:plainpost_central:plainpost_backup:" + password + "\n" +
		"*:*:plainpost_sync_node:plainpost_backup:" + password + "\n"
	if err := os.WriteFile(filepath.Join(directory, "backup.pgpass"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func schemaIsolationDocker(arguments ...string) (string, error) {
	if len(arguments) > 0 && arguments[0] == "run" {
		hasName, hasNetwork := false, false
		for _, argument := range arguments[1:] {
			hasName = hasName || argument == "--name"
			hasNetwork = hasNetwork || argument == "--network"
		}
		if !hasName {
			schemaIsolationHelperSequence++
			helper := fmt.Sprintf("plainpost-node-schema-helper-%d-%d", os.Getpid(), schemaIsolationHelperSequence)
			schemaIsolationHelperNames = append(schemaIsolationHelperNames, helper)
			prefix := []string{"run", "--name", helper}
			if !hasNetwork {
				prefix = append(prefix, "--network", "none")
			}
			prefix = append(prefix, "--tmpfs", "/var/lib/postgresql")
			arguments = append(prefix, arguments[1:]...)
		}
	}
	command := exec.Command("docker", arguments...)
	output, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("Docker command failed: %s", strings.TrimSpace(string(output)))
	}
	return strings.TrimSpace(string(output)), nil
}

func schemaIsolationDockerNotFound(kind, name string, err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(err.Error()), "."))
	resource := strings.ToLower(name)
	switch kind {
	case "container":
		return strings.HasSuffix(message, "no such container: "+resource) || strings.HasSuffix(message, "no such object: "+resource)
	case "network":
		return strings.HasSuffix(message, "network "+resource+" not found")
	case "volume":
		return strings.HasSuffix(message, "get "+resource+": no such volume") || strings.HasSuffix(message, "no such volume: "+resource)
	default:
		return false
	}
}

func schemaIsolationNetworkSetIsExact(raw string, expected ...string) bool {
	var networks map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &networks) != nil || len(networks) != len(expected) {
		return false
	}
	for _, name := range expected {
		if _, ok := networks[name]; !ok {
			return false
		}
	}
	return true
}

func schemaIsolationPublishedAddress(t *testing.T, container string) string {
	t.Helper()
	output, err := schemaIsolationDocker("port", container, "5432/tcp")
	if err != nil {
		t.Fatalf("read disposable PostgreSQL loopback port: %v", err)
	}
	line, _, _ := strings.Cut(output, "\n")
	if host, port, err := net.SplitHostPort(strings.TrimSpace(line)); err != nil || host != "127.0.0.1" || port == "" {
		t.Fatalf("disposable PostgreSQL did not publish a loopback address: %q", line)
	}
	return strings.TrimSpace(line)
}

func schemaIsolationWaitReady(t *testing.T, ctx context.Context, container string) {
	t.Helper()
	for {
		if _, err := schemaIsolationDocker("exec", container, "pg_isready", "--username=postgres", "--dbname=postgres"); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			logs, _ := exec.Command("docker", "logs", container).CombinedOutput()
			t.Fatalf("disposable PostgreSQL did not become ready: %s", strings.TrimSpace(string(logs)))
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func schemaIsolationAssertAlpineCredentialLeafSupport(t *testing.T, container string) {
	t.Helper()
	if _, err := schemaIsolationDocker("exec", "--user", "postgres", container, "bash", "-ceu", `
test -r /proc/$$/fd/0
test "$(stat -c '%F' /run/secrets/central-password)" = 'regular file'
test "$(stat -c '%a' /run/secrets/central-password)" = 600
test "$(stat -c '%u' /run/secrets/central-password)" = "$(id -u)"
test "$(stat -c '%h' /run/secrets/central-password)" = 1
`); err != nil {
		t.Fatal("pinned PostgreSQL 18 Alpine credential leaf contract is unavailable")
	}
}

// Run the credential guard inside the same pinned Alpine userspace that
// executes Docker init scripts. The psql stub makes an old, permissive guard
// succeed, so every non-zero result here is an actual pre-psql rejection.
func schemaIsolationAssertAlpineUnsafeCredentialRejection(t *testing.T, initDirectory, sourceSecrets string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "psql"), []byte("#!/bin/sh\ncat >/dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := "/test-bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	for index, mutation := range []struct {
		name, command string
	}{
		{name: "permissive mode", command: "chmod 0640 /run/secrets/central-password"},
		{name: "hard link", command: "ln /run/secrets/central-password /run/secrets/central-password-extra"},
		{name: "symbolic link", command: "rm /run/secrets/central-password && ln -s /run/secrets/node-password /run/secrets/central-password"},
		{name: "foreign owner", command: "chown 0:0 /run/secrets/central-password"},
	} {
		volume := fmt.Sprintf("plainpost-task2-unsafe-%d-%d", os.Getpid(), index)
		if _, err := schemaIsolationDocker("volume", "create", volume); err != nil {
			t.Fatalf("create %s credential volume: %v", mutation.name, err)
		}
		cleaned := false
		func() {
			defer func() {
				if !cleaned {
					schemaIsolationCleanupVolume(t, volume, mutation.name)
				}
			}()
			if _, err := schemaIsolationDocker(
				"run", "--rm", "--entrypoint", "sh",
				"--mount", "type=volume,src="+volume+",dst=/run/secrets",
				"--mount", "type=bind,src="+sourceSecrets+",dst=/source,readonly",
				schemaIsolationPostgresImage,
				"-ceu", "cp /source/* /run/secrets/ && chmod 0600 /run/secrets/* && chown \"$(id -u postgres):$(id -g postgres)\" /run/secrets/* && chown \"$(id -u postgres):$(id -g postgres)\" /run/secrets && chmod 0700 /run/secrets && "+mutation.command,
			); err != nil {
				t.Fatalf("prepare %s credential leaf: %v", mutation.name, err)
			}
			if _, err := schemaIsolationDocker(
				"run", "--rm", "--user", "postgres", "--entrypoint", "bash",
				"--mount", "type=volume,src="+volume+",dst=/run/secrets,readonly",
				"--mount", "type=bind,src="+initDirectory+",dst=/init,readonly",
				"--mount", "type=bind,src="+bin+",dst=/test-bin,readonly",
				"--env", "PATH="+path,
				"--env", "PLAINPOST_CENTRAL_DB_PASSWORD_FILE=/run/secrets/central-password",
				"--env", "PLAINPOST_NODE_DB_PASSWORD_FILE=/run/secrets/node-password",
				"--env", "PLAINPOST_BACKUP_DB_PASSWORD_FILE=/run/secrets/backup-password",
				schemaIsolationPostgresImage,
				"/init/010-plainpost-databases.sh",
			); err == nil {
				t.Fatalf("pinned Alpine init accepted %s credential leaf", mutation.name)
			}
			if _, err := schemaIsolationDocker("volume", "rm", volume); err != nil {
				t.Fatalf("remove %s credential volume: %v", mutation.name, err)
			}
			if _, err := schemaIsolationDocker("volume", "inspect", volume); err == nil {
				t.Fatalf("%s credential volume remains after cleanup", mutation.name)
			} else if !schemaIsolationDockerNotFound("volume", volume, err) {
				t.Fatalf("inspect %s credential volume absence: %v", mutation.name, err)
			}
			cleaned = true
		}()
	}
	schemaIsolationAssertAlpineCredentialReplacement(t, initDirectory, sourceSecrets, bin, path)
}

func schemaIsolationAssertAlpineCredentialReplacement(t *testing.T, initDirectory, sourceSecrets, bin, path string) {
	t.Helper()
	volume := fmt.Sprintf("plainpost-task2-race-%d", os.Getpid())
	if _, err := schemaIsolationDocker("volume", "create", volume); err != nil {
		t.Fatalf("create replacement credential volume: %v", err)
	}
	cleaned := false
	defer func() {
		if !cleaned {
			schemaIsolationCleanupVolume(t, volume, "replacement credential")
		}
	}()
	if _, err := schemaIsolationDocker(
		"run", "--rm", "--entrypoint", "sh",
		"--mount", "type=volume,src="+volume+",dst=/run/secrets",
		"--mount", "type=bind,src="+sourceSecrets+",dst=/source,readonly",
		schemaIsolationPostgresImage,
		"-ceu", "cp /source/* /run/secrets/ && cp /source/central-password /run/secrets/central-password.replacement && chmod 0600 /run/secrets/* && chown \"$(id -u postgres):$(id -g postgres)\" /run/secrets/* && chown \"$(id -u postgres):$(id -g postgres)\" /run/secrets && chmod 0700 /run/secrets",
	); err != nil {
		t.Fatalf("prepare replacement credential leaf: %v", err)
	}
	stat := filepath.Join(bin, "stat")
	statScript := "#!/bin/sh\n" +
		"for argument in \"$@\"; do last=$argument; done\n" +
		"if [ \"$last\" = \"/run/secrets/central-password\" ]; then\n" +
		"  mv /run/secrets/central-password.replacement /run/secrets/central-password\n" +
		"fi\n" +
		"exec /usr/bin/stat \"$@\"\n"
	if err := os.WriteFile(stat, []byte(statScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := schemaIsolationDocker(
		"run", "--rm", "--user", "postgres", "--entrypoint", "bash",
		"--mount", "type=volume,src="+volume+",dst=/run/secrets",
		"--mount", "type=bind,src="+initDirectory+",dst=/init,readonly",
		"--mount", "type=bind,src="+bin+",dst=/test-bin,readonly",
		"--env", "PATH="+path,
		"--env", "PLAINPOST_CENTRAL_DB_PASSWORD_FILE=/run/secrets/central-password",
		"--env", "PLAINPOST_NODE_DB_PASSWORD_FILE=/run/secrets/node-password",
		"--env", "PLAINPOST_BACKUP_DB_PASSWORD_FILE=/run/secrets/backup-password",
		schemaIsolationPostgresImage,
		"/init/010-plainpost-databases.sh",
	); err == nil {
		t.Fatal("pinned Alpine init accepted a credential pathname replaced after descriptor open")
	}
	if _, err := schemaIsolationDocker("volume", "rm", volume); err != nil {
		t.Fatalf("remove replacement credential volume: %v", err)
	}
	if _, err := schemaIsolationDocker("volume", "inspect", volume); err == nil {
		t.Fatal("replacement credential volume remains after cleanup")
	} else if !schemaIsolationDockerNotFound("volume", volume, err) {
		t.Fatalf("inspect replacement credential volume absence: %v", err)
	}
	cleaned = true
}

func schemaIsolationCleanupVolume(t *testing.T, volume, context string) {
	t.Helper()
	if _, err := schemaIsolationDocker("volume", "rm", volume); err != nil && !schemaIsolationDockerNotFound("volume", volume, err) {
		t.Errorf("cleanup %s credential volume %s: %v", context, volume, err)
	}
	if _, err := schemaIsolationDocker("volume", "inspect", volume); err == nil {
		t.Errorf("cleanup %s credential volume remains: %s", context, volume)
	} else if !schemaIsolationDockerNotFound("volume", volume, err) {
		t.Errorf("inspect cleanup %s credential volume %s: %v", context, volume, err)
	}
}

func schemaIsolationURL(address, database, password, user, searchPath string) string {
	return schemaIsolationURLWithMode(address, database, password, user, searchPath, "verify-full")
}

func schemaIsolationURLWithMode(address, database, password, user, searchPath, sslmode string) string {
	value := &url.URL{Scheme: "postgres", User: url.UserPassword(user, password), Host: address, Path: "/" + database}
	query := url.Values{"sslmode": {sslmode}}
	if searchPath != "" {
		query.Set("search_path", searchPath)
	}
	value.RawQuery = query.Encode()
	return value.String()
}

func schemaIsolationAssertPlaintextDenied(t *testing.T, address, password string) {
	t.Helper()
	rawURL := schemaIsolationURLWithMode(address, "postgres", password, "postgres", "", "disable")
	configuration, err := pgxpool.ParseConfig(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), configuration)
	if err != nil {
		return
	}
	defer pool.Close()
	if err := pool.Ping(context.Background()); err == nil {
		t.Fatal("plaintext PostgreSQL connection unexpectedly succeeded")
	}
}

func schemaIsolationPool(t *testing.T, rawURL string, simpleProtocol bool) *pgxpool.Pool {
	t.Helper()
	configuration, err := pgxpool.ParseConfig(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	if simpleProtocol {
		configuration.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), configuration)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Ping(context.Background()); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	var tlsEnabled bool
	if err := pool.QueryRow(context.Background(), "SELECT ssl FROM pg_stat_ssl WHERE pid=pg_backend_pid()").Scan(&tlsEnabled); err != nil {
		t.Fatal(err)
	}
	if !tlsEnabled {
		t.Fatal("PostgreSQL connection is not TLS protected")
	}
	return pool
}

func schemaIsolationBootstrapPool(t *testing.T, ctx context.Context, rawURL string) *pgxpool.Pool {
	t.Helper()
	configuration, err := pgxpool.ParseConfig(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	for {
		pool, err := pgxpool.NewWithConfig(context.Background(), configuration)
		if err == nil {
			var roles int
			err = pool.QueryRow(context.Background(), "SELECT count(*) FROM pg_roles WHERE rolname IN ('plainpost_central','plainpost_sync_node','plainpost_backup','plainpost_restore_admin','plainpost_restore_stage')").Scan(&roles)
			if err == nil && roles == 5 {
				var tlsEnabled bool
				err = pool.QueryRow(context.Background(), "SELECT ssl FROM pg_stat_ssl WHERE pid=pg_backend_pid()").Scan(&tlsEnabled)
				if err == nil && tlsEnabled {
					return pool
				}
				err = errors.New("PostgreSQL bootstrap connection is not TLS protected")
			}
			pool.Close()
		}
		select {
		case <-ctx.Done():
			t.Fatal("disposable PostgreSQL initialization did not complete")
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func schemaIsolationAssertSetRole(t *testing.T, ctx context.Context, pool *pgxpool.Pool, role string, allowed bool) {
	t.Helper()
	_, err := pool.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
	if (err == nil) != allowed {
		t.Fatalf("SET ROLE %s allowed=%t, want %t (err=%v)", role, err == nil, allowed, err)
	}
	if allowed {
		var current string
		if err := pool.QueryRow(ctx, "SELECT current_user").Scan(&current); err != nil {
			t.Fatal(err)
		}
		if current != role {
			t.Fatalf("SET ROLE %s current_user=%q", role, current)
		}
		if _, err := pool.Exec(ctx, "RESET ROLE"); err != nil {
			t.Fatalf("RESET ROLE %s: %v", role, err)
		}
	}
}

func schemaIsolationAssertCatalog(t *testing.T, ctx context.Context, bootstrap, node *pgxpool.Pool) {
	t.Helper()
	var databaseNames, roleNames []string
	if err := bootstrap.QueryRow(ctx, "SELECT coalesce(array_agg(datname ORDER BY datname),ARRAY[]::text[]) FROM pg_database WHERE datname LIKE 'plainpost\\_%' ESCAPE '\\'").Scan(&databaseNames); err != nil {
		t.Fatal(err)
	}
	if strings.Join(databaseNames, ",") != "plainpost_central,plainpost_sync_node" {
		t.Fatalf("Plainpost logical databases = %v, want exactly central and sync-node", databaseNames)
	}
	if err := bootstrap.QueryRow(ctx, "SELECT coalesce(array_agg(rolname ORDER BY rolname),ARRAY[]::text[]) FROM pg_roles WHERE rolname LIKE 'plainpost\\_%' ESCAPE '\\'").Scan(&roleNames); err != nil {
		t.Fatal(err)
	}
	if strings.Join(roleNames, ",") != "plainpost_backup,plainpost_central,plainpost_restore_admin,plainpost_restore_stage,plainpost_sync_node" {
		t.Fatalf("Plainpost roles = %v, want exactly two application, one backup, and two restore roles", roleNames)
	}
	for _, expected := range []struct {
		name                                         string
		login, superuser, createDatabase, createRole bool
		inherit, replication, bypassRLS              bool
	}{
		{name: "plainpost_central", login: true},
		{name: "plainpost_sync_node", login: true},
		{name: "plainpost_backup", login: true},
		{name: "plainpost_restore_admin", login: true, createDatabase: true},
		{name: "plainpost_restore_stage", login: true},
	} {
		var login, superuser, createDatabase, createRole, inherit, replication, bypassRLS bool
		if err := bootstrap.QueryRow(ctx, "SELECT rolcanlogin,rolsuper,rolcreatedb,rolcreaterole,rolinherit,rolreplication,rolbypassrls FROM pg_roles WHERE rolname=$1", expected.name).Scan(&login, &superuser, &createDatabase, &createRole, &inherit, &replication, &bypassRLS); err != nil {
			t.Fatalf("read role %s: %v", expected.name, err)
		}
		if login != expected.login || superuser != expected.superuser || createDatabase != expected.createDatabase || createRole != expected.createRole || inherit != expected.inherit || replication != expected.replication || bypassRLS != expected.bypassRLS {
			t.Fatalf("role %s flags = login:%t superuser:%t createdb:%t createrole:%t inherit:%t replication:%t bypassrls:%t, want login:%t superuser:%t createdb:%t createrole:%t inherit:%t replication:%t bypassrls:%t", expected.name, login, superuser, createDatabase, createRole, inherit, replication, bypassRLS, expected.login, expected.superuser, expected.createDatabase, expected.createRole, expected.inherit, expected.replication, expected.bypassRLS)
		}
	}
	var memberships string
	if err := bootstrap.QueryRow(ctx, "SELECT coalesce(string_agg(member.rolname || '>' || role.rolname || '>' || grantor.rolname || '>' || admin_option || '>' || inherit_option || '>' || set_option, ',' ORDER BY member.rolname, role.rolname, grantor.rolname), '') FROM pg_auth_members membership JOIN pg_roles member ON member.oid=membership.member JOIN pg_roles role ON role.oid=membership.roleid JOIN pg_roles grantor ON grantor.oid=membership.grantor WHERE member.rolname LIKE 'plainpost\\_%' ESCAPE '\\' OR role.rolname LIKE 'plainpost\\_%' ESCAPE '\\'").Scan(&memberships); err != nil {
		t.Fatal(err)
	}
	if memberships != "plainpost_restore_admin>plainpost_restore_stage>postgres>false>true>true,plainpost_restore_admin>plainpost_sync_node>postgres>false>true>true" {
		t.Fatalf("Plainpost role memberships = %q, want exact restore-admin grants", memberships)
	}
	for _, name := range []string{"plainpost_central", "plainpost_sync_node", "plainpost_backup"} {
		var superuser, createDatabase, createRole, replication, bypassRLS bool
		if err := bootstrap.QueryRow(ctx, "SELECT rolsuper,rolcreatedb,rolcreaterole,rolreplication,rolbypassrls FROM pg_roles WHERE rolname=$1", name).Scan(&superuser, &createDatabase, &createRole, &replication, &bypassRLS); err != nil {
			t.Fatalf("read role %s: %v", name, err)
		}
		if superuser || createDatabase || createRole || replication || bypassRLS {
			t.Fatalf("role %s retains a forbidden cluster privilege", name)
		}
	}
	var centralOwner, nodeOwner string
	if err := bootstrap.QueryRow(ctx, "SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname='plainpost_central'").Scan(&centralOwner); err != nil {
		t.Fatal(err)
	}
	if err := bootstrap.QueryRow(ctx, "SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname='plainpost_sync_node'").Scan(&nodeOwner); err != nil {
		t.Fatal(err)
	}
	if centralOwner != "postgres" || nodeOwner != "plainpost_restore_admin" {
		t.Fatalf("logical database owners = central:%s sync-node:%s, want postgres/plainpost_restore_admin", centralOwner, nodeOwner)
	}
	for _, proof := range []struct {
		pool    *pgxpool.Pool
		schemas []string
		owners  string
	}{
		{pool: node, schemas: []string{"public"}, owners: "public:pg_database_owner"},
	} {
		var owners string
		if err := proof.pool.QueryRow(ctx, "SELECT string_agg(nspname || ':' || pg_get_userbyid(nspowner),',' ORDER BY nspname) FROM pg_namespace WHERE nspname=ANY($1)", proof.schemas).Scan(&owners); err != nil {
			t.Fatal(err)
		}
		if owners != proof.owners {
			t.Fatalf("application schema owners = %q, want %q", owners, proof.owners)
		}
		var applicationOwnedSchemas int
		if err := proof.pool.QueryRow(ctx, "SELECT count(*) FROM pg_namespace WHERE nspname=ANY($1) AND nspowner IN (SELECT oid FROM pg_roles WHERE rolname IN ('plainpost_central','plainpost_sync_node'))", proof.schemas).Scan(&applicationOwnedSchemas); err != nil {
			t.Fatal(err)
		}
		if applicationOwnedSchemas != 0 {
			t.Fatal("an application role owns an application database schema")
		}
	}
}

func schemaIsolationAssertConnectionDenied(t *testing.T, rawURL string) {
	t.Helper()
	configuration, err := pgxpool.ParseConfig(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), configuration)
	if err != nil {
		return
	}
	defer pool.Close()
	if err := pool.Ping(context.Background()); err == nil {
		t.Fatal("database connection unexpectedly succeeded")
	}
}

func schemaIsolationRequirePermissionDenied(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("privileged PostgreSQL operation unexpectedly succeeded")
	}
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != "42501" {
		t.Fatalf("privileged PostgreSQL operation error code = %v, want 42501", err)
	}
}

func schemaIsolationExec(ctx context.Context, pool *pgxpool.Pool, query string) error {
	_, err := pool.Exec(ctx, query)
	return err
}

func schemaIsolationAssertBackupSequenceAccess(t *testing.T, ctx context.Context, application, backup *pgxpool.Pool, schema string) {
	t.Helper()
	var sequence string
	if err := application.QueryRow(ctx, `SELECT relation.relname
		FROM pg_class AS relation
		JOIN pg_namespace AS namespace ON namespace.oid=relation.relnamespace
		WHERE relation.relkind='S' AND namespace.nspname=current_schema()
		ORDER BY relation.relname
		LIMIT 1`).Scan(&sequence); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			t.Logf("%s has no migrated sequence; default-sequence access is asserted separately", schema)
			return
		}
		t.Fatalf("find current %s sequence for backup: %v", schema, err)
	}
	qualified := pgx.Identifier{schema, sequence}.Sanitize()
	var currentValue int64
	if err := backup.QueryRow(ctx, "SELECT last_value FROM "+qualified).Scan(&currentValue); err != nil {
		t.Fatalf("backup read current %s sequence %s: %v", schema, sequence, err)
	}
	_, err := backup.Exec(ctx, "SELECT nextval($1::regclass)", qualified)
	schemaIsolationRequirePermissionDenied(t, err)
}

func schemaIsolationAssertBackupDefaultPrivileges(t *testing.T, ctx context.Context, application, backup *pgxpool.Pool, schema, name string) {
	t.Helper()
	table := "task2_backup_" + name
	function := table + "_function"
	sequence := table + "_id_seq"
	if err := schemaIsolationExec(ctx, application, "CREATE TABLE "+table+" (id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		t.Fatalf("create %s backup table: %v", schema, err)
	}
	if err := schemaIsolationExec(ctx, application, "INSERT INTO "+table+"(value) VALUES('backup-readable')"); err != nil {
		t.Fatalf("insert %s backup table: %v", schema, err)
	}
	if err := schemaIsolationExec(ctx, application, "CREATE FUNCTION "+function+"() RETURNS integer LANGUAGE sql AS 'SELECT 42'"); err != nil {
		t.Fatalf("create %s protected function: %v", schema, err)
	}
	var value string
	if err := backup.QueryRow(ctx, "SELECT value FROM "+table+" WHERE id=1").Scan(&value); err != nil || value != "backup-readable" {
		t.Fatalf("backup read default %s table value=%q err=%v", schema, value, err)
	}
	var sequenceValue int64
	if err := backup.QueryRow(ctx, "SELECT last_value FROM "+pgx.Identifier{schema, sequence}.Sanitize()).Scan(&sequenceValue); err != nil {
		t.Fatalf("backup read default %s sequence: %v", schema, err)
	}
	var answer int
	if err := application.QueryRow(ctx, "SELECT "+function+"()").Scan(&answer); err != nil || answer != 42 {
		t.Fatalf("application execute %s protected function answer=%d err=%v", schema, answer, err)
	}
	schemaIsolationRequirePermissionDenied(t, schemaIsolationExec(ctx, backup, "INSERT INTO "+table+"(value) VALUES('forbidden')"))
	schemaIsolationRequirePermissionDenied(t, schemaIsolationExec(ctx, backup, "CREATE TABLE task2_backup_forbidden_"+name+" (id integer)"))
	schemaIsolationRequirePermissionDenied(t, schemaIsolationExec(ctx, backup, "SELECT "+function+"()"))
}

func schemaIsolationAssertMigratedFunctionsProtected(t *testing.T, ctx context.Context, node *pgxpool.Pool) {
	t.Helper()
	var backupMayExecute, publicMayExecute bool
	function := "public.node_assert_attachment_quota_integrity(uuid, uuid)"
	if err := node.QueryRow(ctx, `SELECT has_function_privilege('plainpost_backup',$1::regprocedure,'EXECUTE'),
		EXISTS(SELECT 1 FROM pg_proc AS procedure,aclexplode(COALESCE(procedure.proacl,acldefault('f',procedure.proowner))) AS privilege
			WHERE procedure.oid=$1::regprocedure AND privilege.grantee=0 AND privilege.privilege_type='EXECUTE')`, function).Scan(&backupMayExecute, &publicMayExecute); err != nil {
		t.Fatalf("read protected migration function %s: %v", function, err)
	}
	if backupMayExecute || publicMayExecute {
		t.Fatalf("migration function %s execute backup=%v public=%v", function, backupMayExecute, publicMayExecute)
	}
}

// schemaIsolationAssertLogicalBackup dumps the Node database as the scoped backup
// role. The Node tables carry forced row-level security (Node migration 0072),
// so the Node dump runs under row security with the installation tenant set,
// as the upgrade runbook instructs.
func schemaIsolationAssertLogicalBackup(t *testing.T, container, nodeInstallation string) {
	t.Helper()
	const database = "plainpost_sync_node"
	archive := "/tmp/" + database + ".task2.backup"
	if _, err := schemaIsolationDocker("exec", "--user", "postgres",
		"--env", "PGPASSFILE=/run/secrets/backup.pgpass",
		"--env", "PGOPTIONS=-c plainpost.tenant_id="+nodeInstallation,
		container, "pg_dump", "--username=plainpost_backup", "--dbname="+database, "--format=custom", "--file="+archive, "--enable-row-security"); err != nil {
		t.Fatalf("logical backup for %s as scoped backup role: %v", database, err)
	}
	if _, err := schemaIsolationDocker("exec", container, "sh", "-ceu", "test -s "+archive+" && pg_restore --list "+archive+" | grep -q 'SEQUENCE SET'"); err != nil {
		t.Fatalf("logical backup for %s does not contain sequence state: %v", database, err)
	}
}
