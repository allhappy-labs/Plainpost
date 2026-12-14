package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

func writeOperationsMigrateURL(t *testing.T, name, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOperationsMigrateRefusesSameRole(t *testing.T) {
	shared := "postgres://plainpost_node:secret@127.0.0.1:1/plainpost?sslmode=disable"
	cfg := config.Config{
		Tenancy:                  tenant.Multi,
		DatabaseURLFile:          writeOperationsMigrateURL(t, "runtime-url", shared),
		MigrationDatabaseURLFile: writeOperationsMigrateURL(t, "migration-url", strings.Replace(shared, "secret", "other", 1)),
	}
	var stdout bytes.Buffer
	err := runOperationsMigrate(context.Background(), cfg, &stdout)
	if err == nil {
		t.Fatal("operations migrate with the migrator equal to the runtime user succeeded")
	}
	for _, setting := range []string{"PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE", "PLAINPOST_NODE_DATABASE_URL_FILE"} {
		if !strings.Contains(err.Error(), setting) {
			t.Errorf("refusal %q does not name %s", err, setting)
		}
	}
	if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "other") || stdout.Len() != 0 {
		t.Fatalf("refusal leaks the URL or printed output: %q, %q", err, stdout.String())
	}
	diagnostic, ok := operationsFailureDiagnostic([]string{"migrate"}, err)
	if !ok || !strings.HasPrefix(diagnostic, "ERROR operations-migrate ") {
		t.Fatalf("diagnostic = %q, %t; want an operations-migrate line", diagnostic, ok)
	}
}

func TestOperationsMigrateMultiRequiresMigrationURL(t *testing.T) {
	cfg := config.Config{
		Tenancy:         tenant.Multi,
		DatabaseURLFile: writeOperationsMigrateURL(t, "runtime-url", "postgres://plainpost_node@127.0.0.1:1/plainpost?sslmode=disable"),
	}
	var stdout bytes.Buffer
	err := runOperationsMigrate(context.Background(), cfg, &stdout)
	if err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE") {
		t.Fatalf("operations migrate in multi mode without a migration URL = %v, want a refusal naming PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE", err)
	}
}

func TestOperationsMigrateIsDispatched(t *testing.T) {
	called := 0
	runners := operationsCommandRunners{migrate: func(_ context.Context, stdout io.Writer) error {
		called++
		_, err := fmt.Fprintln(stdout, "migrated 1")
		return err
	}}
	noTerminal := func(io.Reader) bool { return false }
	openTerminal := func() (io.ReadCloser, error) { return nil, errors.New("no terminal") }
	var stdout bytes.Buffer
	if err := runOperationsCommandWithTerminalInputAndRunners(context.Background(), []string{"migrate"}, strings.NewReader(""), &stdout, noTerminal, openTerminal, runners); err != nil || called != 1 || stdout.String() != "migrated 1\n" {
		t.Fatalf("operations migrate dispatch = %v, called %d, output %q", err, called, stdout.String())
	}
	if err := runOperationsCommandWithTerminalInputAndRunners(context.Background(), []string{"migrate", "extra"}, strings.NewReader(""), &stdout, noTerminal, openTerminal, runners); err == nil || called != 1 {
		t.Fatalf("operations migrate with an argument = %v, called %d; want a usage refusal", err, called)
	}
}

// operationsMigrateLiveURL returns TEST_POSTGRES_URL pointed at a fresh schema
// that the test drops afterwards.
func operationsMigrateLiveURL(t *testing.T) (string, string, *pgxpool.Pool) {
	t.Helper()
	baseURL := os.Getenv("TEST_POSTGRES_URL")
	if baseURL == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for operations migrate")
	}
	ctx := context.Background()
	base, err := pgxpool.New(ctx, baseURL)
	if err != nil {
		t.Fatal(err)
	}
	var superuser bool
	if err := base.QueryRow(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&superuser); err != nil || !superuser {
		base.Close()
		t.Skip("operations migrate live test needs a superuser TEST_POSTGRES_URL to create the runtime role")
	}
	schema := fmt.Sprintf("node_operations_migrate_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		base.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = base.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		base.Close()
	})
	return schemaURL(t, baseURL, schema), schema, base
}

func TestLiveOperationsMigrateMultiGrantsRuntimeRole(t *testing.T) {
	migrationURL, _, base := operationsMigrateLiveURL(t)
	ctx := context.Background()
	role := fmt.Sprintf("plainpost_rt_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD 'runtime-secret' NOSUPERUSER NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = base.Exec(context.Background(), "DROP OWNED BY "+role)
		_, _ = base.Exec(context.Background(), "DROP ROLE IF EXISTS "+role)
	})
	parsed, err := url.Parse(migrationURL)
	if err != nil {
		t.Fatal(err)
	}
	parsed.User = url.UserPassword(role, "runtime-secret")
	runtimeURL := parsed.String()
	cfg := config.Config{
		Tenancy:                  tenant.Multi,
		DatabaseURLFile:          writeOperationsMigrateURL(t, "runtime-url", runtimeURL),
		MigrationDatabaseURLFile: writeOperationsMigrateURL(t, "migration-url", migrationURL),
	}
	for run := 0; run < 2; run++ {
		var stdout bytes.Buffer
		if err := runOperationsMigrate(ctx, cfg, &stdout); err != nil {
			t.Fatalf("operations migrate run %d = %v", run+1, err)
		}
		authority, err := nodepostgres.CurrentMigrationAuthority()
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("migrated %d grants %s\n", len(authority), role); stdout.String() != want {
			t.Fatalf("operations migrate output = %q, want %q", stdout.String(), want)
		}
	}
	runtime, err := nodepostgres.OpenTenancy(ctx, runtimeURL, tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	runtime.SetContentSealer(contentseal.New(testContentKeys, runtime.TenantOf))
	defer runtime.Close()
	if err := runtime.Ready(ctx); err != nil {
		t.Fatalf("runtime Ready after operations migrate = %v", err)
	}
	if err := runtime.CheckTenancy(ctx); err != nil {
		t.Fatalf("runtime CheckTenancy after operations migrate = %v", err)
	}
	origin, _ := tenant.CanonicalOrigin("a.tail0000.ts.net")
	record, err := runtime.CreateTenant(ctx, origin)
	if err != nil {
		t.Fatalf("runtime CreateTenant = %v", err)
	}
	if err := runtime.PutBootstrapVerifier(tenant.WithID(ctx, record.ID), []byte("verifier")); err != nil {
		t.Fatalf("runtime PutBootstrapVerifier = %v", err)
	}
}

func TestLiveOperationsMigrateMultiRefusesNonBypassMigrator(t *testing.T) {
	baseURL, schema, base := operationsMigrateLiveURL(t)
	ctx := context.Background()
	role := fmt.Sprintf("plainpost_mig_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD 'migrator-secret' NOSUPERUSER NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = base.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		_, _ = base.Exec(context.Background(), "DROP OWNED BY "+role)
		_, _ = base.Exec(context.Background(), "DROP ROLE IF EXISTS "+role)
	})
	if _, err := base.Exec(ctx, "ALTER SCHEMA "+pgx.Identifier{schema}.Sanitize()+" OWNER TO "+role); err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	parsed.User = url.UserPassword(role, "migrator-secret")
	cfg := config.Config{
		Tenancy:                  tenant.Multi,
		DatabaseURLFile:          writeOperationsMigrateURL(t, "runtime-url", baseURL),
		MigrationDatabaseURLFile: writeOperationsMigrateURL(t, "migration-url", parsed.String()),
	}
	var stdout bytes.Buffer
	err = runOperationsMigrate(ctx, cfg, &stdout)
	if err == nil || !strings.Contains(err.Error(), "BYPASSRLS") || strings.Contains(err.Error(), "migrator-secret") {
		t.Fatalf("operations migrate with a non-bypass migrator = %v, want a BYPASSRLS refusal", err)
	}
}

func TestLiveOperationsMigrateSingleUsesMainURL(t *testing.T) {
	databaseURL, _, _ := operationsMigrateLiveURL(t)
	ctx := context.Background()
	cfg := config.Config{Tenancy: tenant.Single, DatabaseURLFile: writeOperationsMigrateURL(t, "database-url", databaseURL)}
	var stdout bytes.Buffer
	if err := runOperationsMigrate(ctx, cfg, &stdout); err != nil {
		t.Fatalf("single operations migrate = %v", err)
	}
	authority, err := nodepostgres.CurrentMigrationAuthority()
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("migrated %d\n", len(authority)); stdout.String() != want {
		t.Fatalf("single operations migrate output = %q, want %q", stdout.String(), want)
	}
	repository, err := nodepostgres.Open(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	defer repository.Close()
	if err := repository.Ready(ctx); err != nil {
		t.Fatalf("Ready after single operations migrate = %v", err)
	}
	if _, err := repository.InstallationTenant(ctx); err != nil {
		t.Fatalf("InstallationTenant after single operations migrate = %v", err)
	}
}

// TestOperationsMigrateConnectionFailureIsFixed: a database the migrator
// cannot reach yields the fixed diagnostic, with no host, user or database.
func TestOperationsMigrateConnectionFailureIsFixed(t *testing.T) {
	cfg := config.Config{
		Tenancy:                  tenant.Multi,
		DatabaseURLFile:          writeOperationsMigrateURL(t, "runtime-url", "postgres://plainpost_runtime_user:secret@127.0.0.1:1/plainpost_db_name?sslmode=disable&connect_timeout=2"),
		MigrationDatabaseURLFile: writeOperationsMigrateURL(t, "migration-url", "postgres://plainpost_migrator_user:secret@127.0.0.1:1/plainpost_db_name?sslmode=disable&connect_timeout=2"),
	}
	err := runOperationsMigrate(context.Background(), cfg, &bytes.Buffer{})
	if err == nil || err.Error() != "node migration database is unavailable" {
		t.Fatalf("operations migrate against an unreachable database = %v, want the fixed unavailable message", err)
	}
	diagnostic, _ := operationsFailureDiagnostic([]string{"migrate"}, err)
	for _, leaked := range []string{"127.0.0.1", "plainpost_migrator_user", "plainpost_db_name", "secret"} {
		if strings.Contains(diagnostic, leaked) {
			t.Fatalf("diagnostic %q names %s", diagnostic, leaked)
		}
	}
}

func TestOperationsMigrateFailureMessagesAreFixed(t *testing.T) {
	for _, test := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("x: %w", nodepostgres.ErrInstallationDatabase), nodepostgres.ErrInstallationDatabase.Error()},
		{nodepostgres.ErrMigratorWithoutBypassRLS, nodepostgres.ErrMigratorWithoutBypassRLS.Error()},
		{fmt.Errorf("apply node migration 73: %w", &pgconn.PgError{Code: "42P07", Message: `relation "node_secret_table" already exists`}), "node migration failed (SQLSTATE 42P07)"},
		{errors.New("node migration drift at version 5 for host db.internal"), "node migration failed"},
	} {
		if got := operationsMigrateFailure(test.err).Error(); got != test.want {
			t.Errorf("operationsMigrateFailure(%v) = %q, want %q", test.err, got, test.want)
		}
	}
}

func TestLiveOperationsMigrateRefusesPrivilegedRuntimeRole(t *testing.T) {
	migrationURL, _, base := operationsMigrateLiveURL(t)
	ctx := context.Background()
	for _, attribute := range []string{"BYPASSRLS", "SUPERUSER"} {
		role := fmt.Sprintf("plainpost_rt_%s_%d", strings.ToLower(attribute), time.Now().UnixNano())
		if _, err := base.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD 'runtime-secret' "+attribute); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = base.Exec(context.Background(), "DROP OWNED BY "+role)
			_, _ = base.Exec(context.Background(), "DROP ROLE IF EXISTS "+role)
		})
		parsed, err := url.Parse(migrationURL)
		if err != nil {
			t.Fatal(err)
		}
		parsed.User = url.UserPassword(role, "runtime-secret")
		cfg := config.Config{
			Tenancy:                  tenant.Multi,
			DatabaseURLFile:          writeOperationsMigrateURL(t, "runtime-url", parsed.String()),
			MigrationDatabaseURLFile: writeOperationsMigrateURL(t, "migration-url", migrationURL),
		}
		var stdout bytes.Buffer
		if err := runOperationsMigrate(ctx, cfg, &stdout); !errors.Is(err, nodepostgres.ErrUnsafeRuntimeRole) || stdout.Len() != 0 {
			t.Fatalf("operations migrate granting a %s runtime role = %v, output %q; want ErrUnsafeRuntimeRole", attribute, err, stdout.String())
		}
	}
}

// testContentKeys is the package tests' one content key provider: every
// repository a test opens seals under it.
var testContentKeys = tenantkeystest.NewEphemeral()
