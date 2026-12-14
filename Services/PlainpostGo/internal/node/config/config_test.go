package config

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

func TestLoadUsesMountedFileReferencesWithoutRetainingSecrets(t *testing.T) {
	env := validEnvironment(t)
	got, err := Load()
	if err != nil {
		t.Fatal("load valid mounted-file configuration")
	}
	if got.MasterKeyFile != env.masterKey || got.DatabaseURLFile != env.databaseURL || got.CentralAPIURL != "https://api.plainpost.dev" {
		t.Fatal("configuration did not retain the expected mounted-file references")
	}
	for _, secret := range []string{"0123456789abcdefghijklmnopqrstuv", "super-secret", "s3-access-secret", "s3-secret-secret"} {
		if strings.Contains(fmt.Sprintf("%#v", got), secret) {
			t.Fatal("configuration retained secret material")
		}
	}
}

func TestLoadBootstrapVerifierRetainsOnlyProtectedFileReference(t *testing.T) {
	env := validEnvironment(t)
	path := filepath.Join(env.dir, "node-bootstrap-verifier.json")
	const document = `{"capabilityID":"AQIDBAUGBwgJCgsMDQ4PEA","capabilityVerifier":"6zNRjGPk4JoRGNU83lTPvEivR9aiOX2Hkbqrr8rNvps","canonicalOrigin":"https://node.tailnet.ts.net:18443","kind":"sync-node.bootstrap-verifier.v3","nodeDeviceID":"11111111-1111-4111-8111-111111111111","purpose":"genesis","signingKeyDigest":"ERERERERERERERERERERERERERERERERERERERERERE"}`
	if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE", path)
	got, err := Load()
	if err != nil || got.BootstrapVerifierFile != path || strings.Contains(fmt.Sprintf("%#v", got), "6zNRjGPk4JoRGNU8") {
		t.Fatalf("bootstrap verifier config retained the wrong value: path=%q err=%v", got.BootstrapVerifierFile, err)
	}
	descriptor, err := got.LoadBootstrapVerifier()
	if err != nil || descriptor.CapabilityID.String() != "AQIDBAUGBwgJCgsMDQ4PEA" || descriptor.CanonicalOrigin != "https://node.tailnet.ts.net:18443" {
		t.Fatal("bootstrap verifier file did not load through the point-of-use reader")
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE", "")
	if _, err := Load(); err != nil {
		t.Fatalf("installation without a bootstrap verifier path = %v", err)
	}
}

func TestLoadBootstrapVerifierRejectsUnsafeFilesAndRawEnvironmentValues(t *testing.T) {
	for _, rawName := range []string{"PLAINPOST_NODE_BOOTSTRAP_CAPABILITY", "PLAINPOST_NODE_BOOTSTRAP_VERIFIER"} {
		t.Run(rawName, func(t *testing.T) {
			validEnvironment(t)
			t.Setenv(rawName, "must-not-be-an-environment-secret")
			if _, err := Load(); err == nil {
				t.Fatalf("Load accepted raw bootstrap material from %s", rawName)
			}
		})
	}

	env := validEnvironment(t)
	path := filepath.Join(env.dir, "node-bootstrap-verifier.json")
	if err := os.WriteFile(path, []byte(canonicalBootstrapVerifierForConfigTest), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE", path)
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted a bootstrap verifier file without mode 0600")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte{'x'}, 4097), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := got.LoadBootstrapVerifier(); err == nil {
		t.Fatal("point-of-use loader accepted an oversized verifier document")
	}
}

const canonicalBootstrapVerifierForConfigTest = `{"capabilityID":"AQIDBAUGBwgJCgsMDQ4PEA","capabilityVerifier":"6zNRjGPk4JoRGNU83lTPvEivR9aiOX2Hkbqrr8rNvps","canonicalOrigin":"https://node.tailnet.ts.net:18443","kind":"sync-node.bootstrap-verifier.v3","nodeDeviceID":"11111111-1111-4111-8111-111111111111","purpose":"genesis","signingKeyDigest":"ERERERERERERERERERERERERERERERERERERERERERE"}`

func TestLoadProvidesWriteBudgetForBoundedProviderOperations(t *testing.T) {
	validEnvironment(t)
	got, err := Load()
	if err != nil {
		t.Fatal("load valid mounted-file configuration")
	}
	if got.WriteTimeout != ProviderMutationWriteTimeout {
		t.Fatalf("provider mutation write timeout = %s, want %s", got.WriteTimeout, ProviderMutationWriteTimeout)
	}
	if got.WriteTimeout <= 15*time.Second {
		t.Fatalf("provider mutation write timeout = %s, must exceed the legacy 15-second response boundary", got.WriteTimeout)
	}
}

func TestLoadRetainsSeparateFixedAttachmentIdentityForS3(t *testing.T) {
	env := validEnvironment(t)
	fixedRoot := filepath.Join(env.dir, "fixed-attachments")
	if err := os.Mkdir(fixedRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	accessFile := filepath.Join(env.dir, "s3-access")
	secretFile := filepath.Join(env.dir, "s3-secret")
	for _, path := range []string{accessFile, secretFile} {
		if err := os.WriteFile(path, []byte("acceptance-secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PLAINPOST_NODE_ATTACHMENT_STORAGE", "s3")
	t.Setenv("PLAINPOST_NODE_ATTACHMENT_DIR", "")
	t.Setenv("PLAINPOST_NODE_S3_ENDPOINT", "https://minio.example.test")
	t.Setenv("PLAINPOST_NODE_S3_BUCKET", "plainpost-test-attachments")
	t.Setenv("PLAINPOST_NODE_S3_REGION", "us-east-1")
	t.Setenv("PLAINPOST_NODE_S3_ADDRESSING", "path")
	t.Setenv("PLAINPOST_NODE_S3_ACCESS_KEY_FILE", accessFile)
	t.Setenv("PLAINPOST_NODE_S3_SECRET_KEY_FILE", secretFile)
	t.Setenv("PLAINPOST_NODE_FIXED_ATTACHMENT_DIR", fixedRoot)
	got, err := Load()
	if err != nil || got.FixedAttachmentDirectory != fixedRoot || got.AttachmentDirectory != "" {
		t.Fatalf("Load() fixed S3 attachment identity = %#v, %v", got, err)
	}
}

func TestLoadRetainsConfiguredS3StagingDirectory(t *testing.T) {
	env := validEnvironment(t)
	stageRoot := filepath.Join(env.dir, "s3-staging")
	if err := os.Mkdir(stageRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	accessFile := filepath.Join(env.dir, "s3-access")
	secretFile := filepath.Join(env.dir, "s3-secret")
	for _, path := range []string{accessFile, secretFile} {
		if err := os.WriteFile(path, []byte("acceptance-secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PLAINPOST_NODE_ATTACHMENT_STORAGE", "s3")
	t.Setenv("PLAINPOST_NODE_ATTACHMENT_DIR", "")
	t.Setenv("PLAINPOST_NODE_S3_ENDPOINT", "https://minio.example.test")
	t.Setenv("PLAINPOST_NODE_S3_BUCKET", "plainpost-test-attachments")
	t.Setenv("PLAINPOST_NODE_S3_REGION", "us-east-1")
	t.Setenv("PLAINPOST_NODE_S3_ADDRESSING", "path")
	t.Setenv("PLAINPOST_NODE_S3_ACCESS_KEY_FILE", accessFile)
	t.Setenv("PLAINPOST_NODE_S3_SECRET_KEY_FILE", secretFile)
	t.Setenv("PLAINPOST_NODE_S3_STAGE_DIR", stageRoot)
	got, err := Load()
	if err != nil {
		t.Fatal("load valid configured S3 staging directory")
	}
	if got.S3StageDirectory != stageRoot {
		t.Fatalf("configured S3 staging directory = %#v, want %q", got, stageRoot)
	}
}

func TestLoadPinsEnrollmentEndpointAndProductionListener(t *testing.T) {
	env := validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ENROLLMENT_ENDPOINT", "https://node.tailnet.ts.net:8443")
	got, err := Load()
	if err != nil || got.EnrollmentEndpoint != "https://node.tailnet.ts.net:8443" {
		t.Fatalf("Load() enrollment endpoint = %#v, %v", got, err)
	}

	env = validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ENV", "production")
	if err := os.WriteFile(env.databaseURL, []byte("postgres://plainpost_sync_node:secret@postgres:5432/plainpost_sync_node?sslmode=verify-full&sslrootcert=/run/plainpost-public/postgres-ca.pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_TAILSCALE_HOSTNAME", "node.tailnet.ts.net")
	t.Setenv("PLAINPOST_NODE_CLIENT_ADDR", "0.0.0.0:8080")
	t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", "https://node.tailnet.ts.net:18443")
	t.Setenv("PLAINPOST_NODE_CENTRAL_API_URL", "https://api.plainpost.dev")
	t.Setenv("PLAINPOST_NODE_ENROLLMENT_ENDPOINT", "https://node.tailnet.ts.net:18443")
	if got, err := Load(); err != nil || got.CentralAPIURL != "https://api.plainpost.dev" {
		t.Fatalf("production Tailscale bridge, externally advertised enrollment endpoint and official Central = %q, %v", got.CentralAPIURL, err)
	}
	t.Setenv("PLAINPOST_NODE_ENROLLMENT_ENDPOINT", "https://node.tailnet.ts.net:8444")
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted a production enrollment endpoint that does not match the public listener")
	}
	for name, tc := range map[string]struct{ variable, value string }{
		"public host differs from MagicDNS authority": {"PLAINPOST_NODE_CLIENT_PUBLIC_URL", "https://other.tailnet.ts.net:18443"},
		"Central has a trailing slash":                {"PLAINPOST_NODE_CENTRAL_API_URL", "https://api.plainpost.dev/"},
		"bridge listener differs from contract":       {"PLAINPOST_NODE_CLIENT_ADDR", "127.0.0.1:8080"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PLAINPOST_NODE_ENROLLMENT_ENDPOINT", "https://node.tailnet.ts.net:18443")
			t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", "https://node.tailnet.ts.net:18443")
			t.Setenv("PLAINPOST_NODE_CENTRAL_API_URL", "https://api.plainpost.dev")
			t.Setenv("PLAINPOST_NODE_CLIENT_ADDR", "0.0.0.0:8080")
			t.Setenv(tc.variable, tc.value)
			if _, err := Load(); err == nil {
				t.Fatalf("Load accepted %s", name)
			}
		})
	}
}

func TestLoadProductionPublicOrigin(t *testing.T) {
	const origin = "https://abc.eu.sync.plainpost.dev:443"
	production := func(t *testing.T) {
		env := validEnvironment(t)
		t.Setenv("PLAINPOST_NODE_ENV", "production")
		if err := os.WriteFile(env.databaseURL, []byte("postgres://plainpost_sync_node:secret@postgres:5432/plainpost_sync_node?sslmode=verify-full&sslrootcert=/run/plainpost-public/postgres-ca.pem"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PLAINPOST_TAILSCALE_HOSTNAME", "")
		t.Setenv("PLAINPOST_NODE_CLIENT_ADDR", "0.0.0.0:8443")
		t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", origin)
		t.Setenv("PLAINPOST_NODE_CENTRAL_API_URL", "https://api.plainpost.dev")
		t.Setenv("PLAINPOST_NODE_ENROLLMENT_ENDPOINT", origin)
	}
	const authorityError = "production Node client authority must be the advertised Tailscale TLS origin or a public HTTPS origin"
	const enrollmentError = "production enrollment endpoint must equal the advertised Tailscale TLS origin or the public HTTPS origin"

	production(t)
	got, err := Load()
	if err != nil || got.ClientPublicURL != origin || got.EnrollmentEndpoint != origin {
		t.Fatalf("production public origin = %q, %q, %v", got.ClientPublicURL, got.EnrollmentEndpoint, err)
	}

	production(t)
	t.Setenv("PLAINPOST_TAILSCALE_HOSTNAME", "node.tailnet.ts.net")
	if _, err := Load(); err == nil || err.Error() != authorityError {
		t.Fatalf("public origin with a Tailscale hostname = %v, want %q", err, authorityError)
	}

	production(t)
	t.Setenv("PLAINPOST_NODE_ENROLLMENT_ENDPOINT", "https://other.eu.sync.plainpost.dev:443")
	if _, err := Load(); err == nil || err.Error() != enrollmentError {
		t.Fatalf("enrollment endpoint other than the public origin = %v, want %q", err, enrollmentError)
	}

	for name, value := range map[string]string{
		"not canonical":                   "https://abc.eu.sync.plainpost.dev:443/",
		"no explicit port":                "https://abc.eu.sync.plainpost.dev",
		"local name":                      "https://mail.local:443",
		"IP literal":                      "https://10.0.0.5:443",
		"a ts.net host without Tailscale": "https://node.tailnet.ts.net:18443",
	} {
		t.Run(name, func(t *testing.T) {
			production(t)
			t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", value)
			t.Setenv("PLAINPOST_NODE_ENROLLMENT_ENDPOINT", value)
			if _, err := Load(); err == nil || err.Error() != authorityError {
				t.Fatalf("Load(%s) = %v, want %q", value, err, authorityError)
			}
		})
	}
	for _, name := range []string{"PLAINPOST_NODE_CLIENT_TLS_CERT_FILE", "PLAINPOST_NODE_CLIENT_TLS_KEY_FILE"} {
		t.Run("without "+name, func(t *testing.T) {
			production(t)
			t.Setenv(name, "")
			if _, err := Load(); err == nil || !strings.HasPrefix(err.Error(), name+": ") {
				t.Fatalf("Load without %s = %v, want the %s error", name, err, name)
			}
		})
	}
}

func TestLoadReadsTheOptionalCentralManifestsTogether(t *testing.T) {
	validEnvironment(t)
	got, err := Load()
	if err != nil || got.AccountBootstrapManifestFile == "" || got.AccountOfflineRootKeyID != "account-root-test" || got.AccountOfflineRootPublicKeyFile == "" {
		t.Fatalf("Load() account authority = %#v, %v", got, err)
	}
	if _, err := got.LoadCentralManifests(time.Now()); err == nil {
		t.Fatal("LoadCentralManifests accepted a document that is no manifest bundle")
	}
	for _, name := range []string{"PLAINPOST_NODE_ACCOUNT_BOOTSTRAP_MANIFEST_FILE", "PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID", "PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_PUBLIC_KEY_FILE"} {
		t.Run(name, func(t *testing.T) {
			validEnvironment(t)
			t.Setenv(name, "")
			if _, err := Load(); err == nil {
				t.Fatalf("Load accepted the Central manifests without %s", name)
			}
		})
	}
	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID", "Not A Key ID")
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted an invalid root key ID")
	}
}

func TestLoadPinsTheOptionalBackupRootBesideThePrimary(t *testing.T) {
	validEnvironment(t)
	primaryFile := os.Getenv("PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_PUBLIC_KEY_FILE")
	backup, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	backupFile := filepath.Join(t.TempDir(), "account-backup-root-public")
	if err := os.WriteFile(backupFile, []byte(base64.RawURLEncoding.EncodeToString(elliptic.Marshal(elliptic.P256(), backup.X, backup.Y))), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_NODE_ACCOUNT_BACKUP_ROOT_KEY_ID", "account-backup-root-test")
	t.Setenv("PLAINPOST_NODE_ACCOUNT_BACKUP_ROOT_PUBLIC_KEY_FILE", backupFile)
	got, err := Load()
	if err != nil {
		t.Fatalf("Load() with a backup root = %v", err)
	}
	authority, err := got.LoadAccountAuthority()
	if err != nil || authority.Roots.Len() != 2 {
		t.Fatalf("authority = %v roots, %v", authority.Roots.Len(), err)
	}
	if _, found := authority.Roots.Root("account-backup-root-test"); !found {
		t.Fatal("the backup root is not pinned")
	}
	for name, setting := range map[string][2]string{
		"ID without key file":   {"account-backup-root-test", ""},
		"key file without ID":   {"", backupFile},
		"invalid ID":            {"Not A Key ID", backupFile},
		"unreadable key file":   {"account-backup-root-test", filepath.Join(t.TempDir(), "missing")},
		"the primary's key":     {"account-backup-root-test", primaryFile},
		"the primary's root ID": {"account-root-test", backupFile},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PLAINPOST_NODE_ACCOUNT_BACKUP_ROOT_KEY_ID", setting[0])
			t.Setenv("PLAINPOST_NODE_ACCOUNT_BACKUP_ROOT_PUBLIC_KEY_FILE", setting[1])
			if _, err := Load(); err == nil {
				t.Fatalf("Load accepted backup root setting %q", setting)
			}
		})
	}
}

func TestLoadRetainsMasterKeyReferenceWithoutLoadingKeyBytes(t *testing.T) {
	env := validEnvironment(t)
	for _, tc := range []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{"missing", nil, 0},
		{"short", make([]byte, 31), 0o600},
		{"long", make([]byte, 33), 0o600},
		{"all zero", make([]byte, 32), 0o600},
		{"repeated byte", bytes.Repeat([]byte{0xff}, 32), 0o600},
		{"weak mode", make([]byte, 32), 0o644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "missing" {
				t.Setenv("PLAINPOST_NODE_MASTER_KEY_FILE", filepath.Join(env.dir, "missing"))
			} else if err := os.WriteFile(env.masterKey, tc.data, tc.mode); err != nil {
				t.Fatal("test operation failed")
			} else if err := os.Chmod(env.masterKey, tc.mode); err != nil {
				t.Fatal("test operation failed")
			}
			if _, err := Load(); err != nil {
				t.Fatal("test assertion failed")
			}
		})
	}
}

func TestLoadMasterKeyVersionsAndPreviousPair(t *testing.T) {
	env := validEnvironment(t)
	got, err := Load()
	if err != nil || got.MasterKeyVersion != 1 || got.PreviousMasterKeyFile != "" || got.PreviousMasterKeyVersion != 0 {
		t.Fatal("unrotated key configuration is inconsistent")
	}
	previous := filepath.Join(env.dir, "previous.key")
	if err := os.WriteFile(previous, []byte("abcdef0123456789abcdef0123456789"), 0o600); err != nil {
		t.Fatal("test operation failed")
	}
	t.Setenv("PLAINPOST_NODE_MASTER_KEY_VERSION", "2")
	t.Setenv("PLAINPOST_NODE_PREVIOUS_MASTER_KEY_FILE", previous)
	t.Setenv("PLAINPOST_NODE_PREVIOUS_MASTER_KEY_VERSION", "1")
	got, err = Load()
	if err != nil || got.MasterKeyVersion != 2 || got.PreviousMasterKeyFile != previous || got.PreviousMasterKeyVersion != 1 {
		t.Fatal("staged key configuration is inconsistent")
	}
	for _, value := range []string{"", "0", "01", "+1", "18446744073709551616"} {
		t.Setenv("PLAINPOST_NODE_MASTER_KEY_VERSION", value)
		if _, err := Load(); err == nil {
			t.Fatalf("Load() accepted master key version %q", value)
		}
	}
	t.Setenv("PLAINPOST_NODE_MASTER_KEY_VERSION", "2")
	t.Setenv("PLAINPOST_NODE_PREVIOUS_MASTER_KEY_VERSION", "")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted an incomplete previous key pair")
	}
}

func TestLoadRejectsInvalidDatabaseSourceAndUnwritableDataDirectory(t *testing.T) {
	env := validEnvironment(t)
	if err := os.WriteFile(env.databaseURL, []byte("mysql://user:super-secret@db/plainpost"), 0o600); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a non-PostgreSQL database source")
	}
	if err := os.WriteFile(env.databaseURL, []byte("postgres://user:super-secret@db/plainpost?sslmode=require"), 0o600); err != nil {
		t.Fatal("test operation failed")
	}
	t.Setenv("PLAINPOST_NODE_DATA_DIR", filepath.Join(env.dir, "missing-data"))
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a missing data directory")
	}
}

// Production configuration must reject a mounted URL that could select any
// authority other than the isolated Node database before startup reads it.
func TestProductionDatabaseURLFileRequiresCanonicalNodeAuthority(t *testing.T) {
	env := validEnvironment(t)
	for _, tc := range []struct {
		name string
		url  string
		want bool
	}{
		{
			name: "canonical Node authority",
			url:  "postgres://plainpost_sync_node:secret@node.internal:5432/plainpost_sync_node?sslmode=verify-full",
			want: true,
		},
		{
			name: "canonical mounted root certificate",
			url:  "postgres://plainpost_sync_node:secret@node.internal:5432/plainpost_sync_node?sslmode=verify-full&sslrootcert=%2Frun%2Fplainpost-public%2Fpostgres-ca.pem",
			want: true,
		},
		{
			name: "unapproved root certificate",
			url:  "postgres://plainpost_sync_node:secret@node.internal:5432/plainpost_sync_node?sslmode=verify-full&sslrootcert=%2Ftmp%2Fattacker.pem",
		},
		{
			name: "Central role and database",
			url:  "postgres://plainpost_central:secret@node.internal:5432/plainpost_central?sslmode=verify-full",
		},
		{
			name: "Node role against Central database",
			url:  "postgres://plainpost_sync_node:secret@node.internal:5432/plainpost_central?sslmode=verify-full",
		},
		{
			name: "fallback hosts",
			url:  "postgres://plainpost_sync_node:secret@one:5432,two:5432/plainpost_sync_node?sslmode=verify-full",
		},
		{
			name: "TLS downgrade",
			url:  "postgres://plainpost_sync_node:secret@node.internal:5432/plainpost_sync_node?sslmode=require",
		},
		{
			name: "runtime authority override",
			url:  "postgres://plainpost_sync_node:secret@node.internal:5432/plainpost_sync_node?sslmode=verify-full&options=-c%20role%3Dpostgres",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(env.databaseURL, []byte(tc.url), 0o600); err != nil {
				t.Fatal(err)
			}
			err := validateDatabaseURLFile(env.databaseURL, true)
			if (err == nil) != tc.want {
				t.Fatalf("validateDatabaseURLFile() error = %v, wantSuccess %v", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatalf("validateDatabaseURLFile() leaked mounted URL credentials: %v", err)
			}
		})
	}
}

func TestLoadRequiresOneAttachmentStoreAndMountedS3Credentials(t *testing.T) {
	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ATTACHMENT_STORAGE", "filesystem")
	t.Setenv("PLAINPOST_NODE_S3_ENDPOINT", "https://s3.example.test")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted filesystem and S3 configuration together")
	}

	env := validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ATTACHMENT_STORAGE", "s3")
	for _, name := range []string{"PLAINPOST_NODE_S3_ENDPOINT", "PLAINPOST_NODE_S3_BUCKET", "PLAINPOST_NODE_S3_ACCESS_KEY_FILE", "PLAINPOST_NODE_S3_SECRET_KEY_FILE"} {
		t.Setenv(name, "")
	}
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted incomplete S3 configuration")
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ATTACHMENT_STORAGE", "s3")
	t.Setenv("PLAINPOST_NODE_ATTACHMENT_DIR", filepath.Join(env.dir, "attachments"))
	t.Setenv("PLAINPOST_NODE_S3_ENDPOINT", "https://s3.example.test")
	t.Setenv("PLAINPOST_NODE_S3_BUCKET", "plainpost")
	access, secret := filepath.Join(env.dir, "s3-access"), filepath.Join(env.dir, "s3-secret")
	for path, value := range map[string]string{access: "s3-access-secret", secret: "s3-secret-secret"} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal("test operation failed")
		}
	}
	t.Setenv("PLAINPOST_NODE_S3_ACCESS_KEY_FILE", access)
	t.Setenv("PLAINPOST_NODE_S3_SECRET_KEY_FILE", secret)
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted filesystem and complete S3 configuration together")
	}

	t.Setenv("PLAINPOST_NODE_ATTACHMENT_DIR", "")
	t.Setenv("PLAINPOST_NODE_S3_REGION", "us-east-1")
	t.Setenv("PLAINPOST_NODE_S3_ADDRESSING", "path")
	got, err := Load()
	if err != nil {
		t.Fatal("Load rejected complete S3-only configuration")
	}
	for _, secret := range []string{"s3-access-secret", "s3-secret-secret"} {
		if strings.Contains(fmt.Sprintf("%#v", got), secret) {
			t.Fatal("S3 configuration retained secret material")
		}
	}
}

func TestLoadRequiresCanonicalAttachmentQuota(t *testing.T) {
	validEnvironment(t)
	for _, value := range []string{"", "0", "104857599", "0104857600", "+104857600", "104857600 ", "9223372036854775808"} {
		t.Setenv("PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES", value)
		if _, err := Load(); err == nil {
			t.Fatalf("Load() accepted attachment quota %q", value)
		}
	}
	t.Setenv("PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES", "104857600")
	got, err := Load()
	if err != nil {
		t.Fatal("test assertion failed")
	}
	if got.AttachmentQuotaBytes != 104857600 {
		t.Fatalf("attachment quota = %d, want 104857600", got.AttachmentQuotaBytes)
	}
}

func TestLoadS3EndpointPolicyAndExplicitAddressing(t *testing.T) {
	env := validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ATTACHMENT_STORAGE", "s3")
	t.Setenv("PLAINPOST_NODE_ATTACHMENT_DIR", "")
	t.Setenv("PLAINPOST_NODE_S3_BUCKET", "plainpost")
	t.Setenv("PLAINPOST_NODE_S3_REGION", "us-east-1")
	t.Setenv("PLAINPOST_NODE_S3_ADDRESSING", "path")
	access, secret := filepath.Join(env.dir, "s3-access-policy"), filepath.Join(env.dir, "s3-secret-policy")
	for path, value := range map[string]string{access: "synthetic-access", secret: "synthetic-secret"} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal("test operation failed")
		}
	}
	t.Setenv("PLAINPOST_NODE_S3_ACCESS_KEY_FILE", access)
	t.Setenv("PLAINPOST_NODE_S3_SECRET_KEY_FILE", secret)

	t.Setenv("PLAINPOST_NODE_S3_ENDPOINT", "http://127.0.0.1:9000")
	if _, err := Load(); err != nil {
		t.Fatal("test assertion failed")
	}

	t.Setenv("PLAINPOST_NODE_S3_ENDPOINT", "http://object-store.example.test")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted plaintext non-loopback S3 endpoint")
	}

	t.Setenv("PLAINPOST_NODE_S3_ENDPOINT", "https://object-store.example.test")
	t.Setenv("PLAINPOST_NODE_S3_ADDRESSING", "")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted S3 configuration without explicit addressing")
	}

	t.Setenv("PLAINPOST_NODE_S3_ADDRESSING", "virtual")
	t.Setenv("PLAINPOST_NODE_ENV", "production")
	t.Setenv("PLAINPOST_NODE_S3_ENDPOINT", "http://127.0.0.1:9000")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted plaintext S3 endpoint in production")
	}
}

func TestLoadRequiresTLSForPublicClientAndCanonicalCentralOrigin(t *testing.T) {
	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", "http://node.example.test")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a plaintext public client endpoint")
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_CLIENT_ADDR", "0.0.0.0:8080")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a public listener without TLS endpoint configuration")
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_CENTRAL_API_URL", "https://central.example.test/api")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a Central origin with a path")
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ENV", "production")
	t.Setenv("PLAINPOST_TAILSCALE_HOSTNAME", "node.tailnet.ts.net")
	t.Setenv("PLAINPOST_NODE_CLIENT_ADDR", "0.0.0.0:8080")
	t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", "https://node.tailnet.ts.net:18443")
	t.Setenv("PLAINPOST_NODE_ENROLLMENT_ENDPOINT", "https://node.tailnet.ts.net:18443")
	t.Setenv("PLAINPOST_NODE_CENTRAL_API_URL", "https://node.tailnet.ts.net:18081")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted the tailnet Central origin in production; apps link only to the official Central")
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", "https://node.example.test/v1")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a non-origin public client URL")
	}
}

func TestLoadRejectsProductionDebugAndSharedListener(t *testing.T) {
	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ENV", "production")
	t.Setenv("PLAINPOST_NODE_DEBUG", "enabled")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted production debug")
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ADMIN_ADDR", "127.0.0.1:8080")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted shared client/admin listener")
	}
}

func TestLoadMetricsPrivateNetworkAndDefaultLoopbackContract(t *testing.T) {
	validEnvironment(t)
	if _, err := Load(); err != nil {
		t.Fatal("test assertion failed")
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_METRICS_ADDR", "172.31.255.2:9090")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted non-loopback metrics without private-network contract")
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_METRICS_ADDR", "172.31.255.2:9090")
	t.Setenv("PLAINPOST_NODE_METRICS_PRIVATE_NETWORK", "enabled")
	if _, err := Load(); err != nil {
		t.Fatal("test assertion failed")
	}
}

func TestLoadAcceptsContainerReachableTLSClientContract(t *testing.T) {
	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_CLIENT_ADDR", "0.0.0.0:8080")
	t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", "https://localhost:8080")
	if _, err := Load(); err != nil {
		t.Fatal("test assertion failed")
	}
}

func TestLoadGoogleOAuthUsesMountedSecretReferenceWithoutRetainingSecret(t *testing.T) {
	env := validEnvironment(t)
	secretFile := filepath.Join(env.dir, "google-client-secret")
	const secret = "synthetic-google-client-secret-marker"
	if err := os.WriteFile(secretFile, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_ID", "synthetic-client.apps.googleusercontent.com")
	t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_REDIRECT_URI", "https://node.example.test/oauth/google")
	t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_SECRET_FILE", secretFile)

	got, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if got.GoogleOAuthClientID != "synthetic-client.apps.googleusercontent.com" || got.GoogleOAuthRedirectURI != "https://node.example.test/oauth/google" || got.GoogleOAuthClientSecretFile != secretFile {
		t.Fatalf("Google OAuth config = %#v", got)
	}
	if strings.Contains(fmt.Sprintf("%#v", got), secret) {
		t.Fatal("Config retained Google client-secret bytes")
	}
	loaded, err := got.LoadGoogleOAuthClientSecret()
	if err != nil || string(loaded) != secret {
		t.Fatalf("LoadGoogleOAuthClientSecret() = %q, %v", loaded, err)
	}
	for index := range loaded {
		loaded[index] = 0
	}
	if err := os.Remove(secretFile); err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(env.dir, "google-client-secret-replacement")
	if err := os.WriteFile(replacement, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(replacement, secretFile); err != nil {
		t.Fatal(err)
	}
	if _, err := got.LoadGoogleOAuthClientSecret(); err == nil {
		t.Fatal("LoadGoogleOAuthClientSecret accepted a path swapped to a symlink")
	}

	for _, tc := range []struct {
		name string
		id   string
		uri  string
		data []byte
		mode os.FileMode
		path func(t *testing.T, dir string, good string) string
	}{
		{name: "missing paired redirect", id: "synthetic-client.apps.googleusercontent.com", uri: ""},
		{name: "missing paired client", id: "", uri: "https://node.example.test/oauth/google"},
		{name: "embedded client whitespace", id: "synthetic client.apps.googleusercontent.com", uri: "https://node.example.test/oauth/google"},
		{name: "non HTTPS redirect", id: "synthetic-client.apps.googleusercontent.com", uri: "http://node.example.test/oauth/google"},
		{name: "secret mode", id: "synthetic-client.apps.googleusercontent.com", uri: "https://node.example.test/oauth/google", data: []byte(secret), mode: 0o644},
		{name: "empty secret", id: "synthetic-client.apps.googleusercontent.com", uri: "https://node.example.test/oauth/google", data: nil, mode: 0o600},
		{name: "multiline secret", id: "synthetic-client.apps.googleusercontent.com", uri: "https://node.example.test/oauth/google", data: []byte("secret\n"), mode: 0o600},
		{name: "NUL secret", id: "synthetic-client.apps.googleusercontent.com", uri: "https://node.example.test/oauth/google", data: []byte("secret\x00"), mode: 0o600},
		{name: "oversized secret", id: "synthetic-client.apps.googleusercontent.com", uri: "https://node.example.test/oauth/google", data: bytes.Repeat([]byte("a"), 16<<10+1), mode: 0o600},
		{name: "directory", id: "synthetic-client.apps.googleusercontent.com", uri: "https://node.example.test/oauth/google", path: func(t *testing.T, dir, _ string) string {
			t.Helper()
			path := filepath.Join(dir, "secret-directory")
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			return path
		}},
		{name: "symlink", id: "synthetic-client.apps.googleusercontent.com", uri: "https://node.example.test/oauth/google", path: func(t *testing.T, dir, good string) string {
			t.Helper()
			path := filepath.Join(dir, "secret-link")
			if err := os.Symlink(good, path); err != nil {
				t.Fatal(err)
			}
			return path
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := validEnvironment(t)
			t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_ID", tc.id)
			t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_REDIRECT_URI", tc.uri)
			path := ""
			if tc.mode != 0 {
				path = filepath.Join(env.dir, "google-client-secret")
				if err := os.WriteFile(path, tc.data, tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			if tc.path != nil {
				good := filepath.Join(env.dir, "valid-secret")
				if err := os.WriteFile(good, []byte(secret), 0o600); err != nil {
					t.Fatal(err)
				}
				path = tc.path(t, env.dir, good)
			}
			t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_SECRET_FILE", path)
			got, err := Load()
			if err == nil && path != "" {
				_, err = got.LoadGoogleOAuthClientSecret()
			}
			if err == nil {
				t.Fatal("Load accepted invalid Google OAuth configuration")
			}
		})
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_ID", "")
	t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_REDIRECT_URI", "")
	t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_SECRET_FILE", "")
	got, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if value, err := got.LoadGoogleOAuthClientSecret(); err != nil || value != nil {
		t.Fatalf("absent optional Google secret = %q, %v", value, err)
	}

	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_SECRET", secret)
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted raw Google OAuth client secret environment value")
	}
}

func TestLoadGoogleOAuthEnforcesFrozenRedirectUTF8ByteLimit(t *testing.T) {
	const prefix = "https://node.example.test/"
	exact := prefix + strings.Repeat("a", 2048-len(prefix))
	over := exact + "a"
	invalidUTF8 := prefix + string([]byte{0xff})
	for _, tc := range []struct {
		name string
		uri  string
		want bool
	}{
		{name: "2048 bytes accepted", uri: exact, want: true},
		{name: "2049 bytes rejected", uri: over},
		{name: "invalid UTF-8 rejected", uri: invalidUTF8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validEnvironment(t)
			t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_ID", "synthetic-client.apps.googleusercontent.com")
			t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_REDIRECT_URI", tc.uri)
			got, err := Load()
			if (err == nil) != tc.want || (err == nil && got.GoogleOAuthRedirectURI != tc.uri) {
				t.Fatalf("Load(%d-byte redirect) = %#v, %v", len(tc.uri), got, err)
			}
		})
	}
}

type testEnvironment struct {
	dir, masterKey, databaseURL string
}

func validEnvironment(t *testing.T) testEnvironment {
	t.Helper()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal("test operation failed")
	}
	masterKey := filepath.Join(dir, "master.key")
	if err := os.WriteFile(masterKey, []byte("0123456789abcdefghijklmnopqrstuv"), 0o600); err != nil {
		t.Fatal("test operation failed")
	}
	databaseURL := filepath.Join(dir, "database-url")
	if err := os.WriteFile(databaseURL, []byte("postgres://user:super-secret@db/plainpost?sslmode=require"), 0o600); err != nil {
		t.Fatal("test operation failed")
	}
	cert := filepath.Join(dir, "client.crt")
	key := filepath.Join(dir, "client.key")
	for _, path := range []string{cert, key} {
		if err := os.WriteFile(path, []byte("placeholder"), 0o600); err != nil {
			t.Fatal("test operation failed")
		}
	}
	accountRoot, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal("test operation failed")
	}
	accountManifest := filepath.Join(dir, "account-bootstrap-manifest.json")
	accountRootFile := filepath.Join(dir, "account-root-public")
	if err := os.WriteFile(accountManifest, []byte(`{"kind":"fixture"}`), 0o644); err != nil {
		t.Fatal("test operation failed")
	}
	if err := os.WriteFile(accountRootFile, []byte(base64.RawURLEncoding.EncodeToString(elliptic.Marshal(elliptic.P256(), accountRoot.X, accountRoot.Y))), 0o644); err != nil {
		t.Fatal("test operation failed")
	}
	for name, value := range map[string]string{
		"PLAINPOST_NODE_ENV":                                  "development",
		"PLAINPOST_NODE_DATA_DIR":                             dataDir,
		"PLAINPOST_NODE_MASTER_KEY_FILE":                      masterKey,
		"PLAINPOST_NODE_MASTER_KEY_VERSION":                   "1",
		"PLAINPOST_NODE_PREVIOUS_MASTER_KEY_FILE":             "",
		"PLAINPOST_NODE_PREVIOUS_MASTER_KEY_VERSION":          "",
		"PLAINPOST_NODE_DATABASE_URL_FILE":                    databaseURL,
		"PLAINPOST_NODE_ATTACHMENT_STORAGE":                   "filesystem",
		"PLAINPOST_NODE_ATTACHMENT_DIR":                       filepath.Join(dataDir, "attachments"),
		"PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES":               "104857600",
		"PLAINPOST_NODE_CLIENT_ADDR":                          "127.0.0.1:8080",
		"PLAINPOST_NODE_ADMIN_ADDR":                           "127.0.0.1:8081",
		"PLAINPOST_NODE_METRICS_ADDR":                         "127.0.0.1:9090",
		"PLAINPOST_NODE_METRICS_PRIVATE_NETWORK":              "disabled",
		"PLAINPOST_NODE_CLIENT_PUBLIC_URL":                    "",
		"PLAINPOST_NODE_CLIENT_TLS_CERT_FILE":                 cert,
		"PLAINPOST_NODE_CLIENT_TLS_KEY_FILE":                  key,
		"PLAINPOST_NODE_CENTRAL_API_URL":                      "https://api.plainpost.dev",
		"PLAINPOST_NODE_ENROLLMENT_ENDPOINT":                  "https://node.tailnet.ts.net:8443",
		"PLAINPOST_NODE_ACCOUNT_BOOTSTRAP_MANIFEST_FILE":      accountManifest,
		"PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID":          "account-root-test",
		"PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_PUBLIC_KEY_FILE": accountRootFile,
		"PLAINPOST_NODE_DEBUG":                                "disabled",
		"PLAINPOST_NODE_S3_ENDPOINT":                          "",
		"PLAINPOST_NODE_S3_BUCKET":                            "",
		"PLAINPOST_NODE_S3_ACCESS_KEY_FILE":                   "",
		"PLAINPOST_NODE_S3_SECRET_KEY_FILE":                   "",
		"PLAINPOST_NODE_S3_REGION":                            "",
		"PLAINPOST_NODE_S3_ADDRESSING":                        "",
		"PLAINPOST_NODE_FINISHED_RECORD_RETENTION_DAYS":       "",
		"PLAINPOST_NODE_KEY_PROVIDER":                         "",
		"PLAINPOST_NODE_OPENBAO_ADDR":                         "",
		"PLAINPOST_NODE_OPENBAO_TOKEN_FILE":                   "",
		"PLAINPOST_NODE_OPENBAO_TRANSIT_MOUNT":                "",
		"PLAINPOST_NODE_OPENBAO_CA_FILE":                      "",
	} {
		t.Setenv(name, value)
	}
	return testEnvironment{dir: dir, masterKey: masterKey, databaseURL: databaseURL}
}

// Imported Gmail refresh tokens were issued by the Desktop-app client, so the
// mail runtime borrows exactly the calendar Desktop client ID and its mounted
// secret loader. Without that client the Desktop runtime is absent; the web
// Gmail client never stands in for it.
func TestGoogleDesktopOAuthRuntimeUsesDesktopClientOnly(t *testing.T) {
	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_CLIENT_ID", "web-client.apps.googleusercontent.com")
	t.Setenv("PLAINPOST_NODE_GOOGLE_OAUTH_REDIRECT_URI", "https://node.example.test/oauth/google")
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if clientID, loader, ok := got.GoogleDesktopOAuthRuntime(); ok || clientID != "" || loader != nil {
		t.Fatalf("desktop runtime without Desktop client = %q/%t/%t, want absent", clientID, loader != nil, ok)
	}
	t.Setenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID", "desktop-client.apps.googleusercontent.com")
	got, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if clientID, loader, ok := got.GoogleDesktopOAuthRuntime(); !ok || clientID != "desktop-client.apps.googleusercontent.com" || loader != nil {
		t.Fatalf("public Desktop runtime = %q/%t/%t", clientID, loader != nil, ok)
	}
	path := t.TempDir() + "/desktop-secret"
	if err := os.WriteFile(path, []byte("synthetic-desktop-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET_FILE", path)
	got, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	clientID, loader, ok := got.GoogleDesktopOAuthRuntime()
	if !ok || clientID != "desktop-client.apps.googleusercontent.com" || loader == nil {
		t.Fatalf("confidential Desktop runtime = %q/%t/%t", clientID, loader != nil, ok)
	}
	secret, err := loader()
	if err != nil || string(secret) != "synthetic-desktop-secret" {
		t.Fatalf("Desktop loader = %v", err)
	}
}

func TestLoadDefaultsFinishedRecordRetentionToSevenDays(t *testing.T) {
	validEnvironment(t)
	config, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if config.FinishedRecordRetention != 7*24*time.Hour {
		t.Fatalf("FinishedRecordRetention = %v, want 7 days", config.FinishedRecordRetention)
	}
}

func TestLoadAcceptsAFinishedRecordRetentionInDays(t *testing.T) {
	for days, want := range map[string]time.Duration{"2": 48 * time.Hour, "5": 5 * 24 * time.Hour, "7": 7 * 24 * time.Hour} {
		validEnvironment(t)
		t.Setenv("PLAINPOST_NODE_FINISHED_RECORD_RETENTION_DAYS", days)
		config, err := Load()
		if err != nil {
			t.Fatalf("Load(%s days) = %v", days, err)
		}
		if config.FinishedRecordRetention != want {
			t.Fatalf("FinishedRecordRetention(%s) = %v, want %v", days, config.FinishedRecordRetention, want)
		}
	}
}

func TestLoadRejectsAFinishedRecordRetentionOutsideItsBounds(t *testing.T) {
	for _, value := range []string{"0", "1", "8", "30", "366", "-7", "7d", "1.5", " 7", "abc"} {
		validEnvironment(t)
		t.Setenv("PLAINPOST_NODE_FINISHED_RECORD_RETENTION_DAYS", value)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_FINISHED_RECORD_RETENTION_DAYS") {
			t.Fatalf("Load(%q) = %v, want a retention error", value, err)
		}
	}
}

func TestLoadOperatorAdmissionIsOffByDefault(t *testing.T) {
	validEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.OperatorAdmission {
		t.Fatalf("default operator admission = %t, %v; want off", cfg.OperatorAdmission, err)
	}
	t.Setenv("PLAINPOST_NODE_OPERATOR_ADMISSION", "enabled")
	if cfg, err := Load(); err != nil || !cfg.OperatorAdmission {
		t.Fatalf("enabled operator admission = %t, %v", cfg.OperatorAdmission, err)
	}
	t.Setenv("PLAINPOST_NODE_OPERATOR_ADMISSION", "yes")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted an operator admission value other than enabled or disabled")
	}
}

var centralSettings = []string{"PLAINPOST_NODE_CENTRAL_API_URL", "PLAINPOST_NODE_ACCOUNT_BOOTSTRAP_MANIFEST_FILE", "PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID", "PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_PUBLIC_KEY_FILE"}

func TestLoadAcceptsANodeWithNoCentralSettingsAtAll(t *testing.T) {
	validEnvironment(t)
	for _, name := range centralSettings {
		t.Setenv(name, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() without Central = %v", err)
	}
	if cfg.CentralConfigured() || cfg.CentralAPIURL != "" || cfg.AccountBootstrapManifestFile != "" || cfg.EnrollmentEndpoint != "https://node.tailnet.ts.net:8443" {
		t.Fatalf("config without Central = %+v", cfg)
	}
	if _, err := cfg.LoadCentralManifests(time.Now()); err == nil {
		t.Fatal("a Node without Central loaded Central manifests")
	}
	// The Central manifests need a Central.
	for _, name := range centralSettings[1:] {
		validEnvironment(t)
		t.Setenv("PLAINPOST_NODE_CENTRAL_API_URL", "")
		if _, err := Load(); err == nil {
			t.Fatalf("Load() accepted %s without a Central URL", name)
		}
		for _, other := range centralSettings {
			t.Setenv(other, "")
		}
	}
	// A Central URL alone is enough: the link then pins the Central key a
	// member device found.
	validEnvironment(t)
	for _, name := range centralSettings[1:] {
		t.Setenv(name, "")
	}
	if cfg, err := Load(); err != nil || !cfg.CentralConfigured() {
		t.Fatalf("Load() with only a Central URL = %v", err)
	}
}

// masterKeySettings are the file provider's variables; openbao requires
// every one of them unset.
var masterKeySettings = []string{
	"PLAINPOST_NODE_MASTER_KEY_FILE",
	"PLAINPOST_NODE_MASTER_KEY_VERSION",
	"PLAINPOST_NODE_PREVIOUS_MASTER_KEY_FILE",
	"PLAINPOST_NODE_PREVIOUS_MASTER_KEY_VERSION",
}

// openBaoEnvironment is a valid single-mode environment switched to the
// openbao key provider: the master key variables are cleared and the address
// and a mounted token file are set.
func openBaoEnvironment(t *testing.T) (testEnvironment, string) {
	t.Helper()
	env := validEnvironment(t)
	token := filepath.Join(env.dir, "openbao-token")
	if err := os.WriteFile(token, []byte("bao-token-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range masterKeySettings {
		t.Setenv(name, "")
	}
	t.Setenv("PLAINPOST_NODE_KEY_PROVIDER", "openbao")
	t.Setenv("PLAINPOST_NODE_OPENBAO_ADDR", "https://bao.internal:8200")
	t.Setenv("PLAINPOST_NODE_OPENBAO_TOKEN_FILE", token)
	t.Setenv("PLAINPOST_NODE_OPENBAO_TRANSIT_MOUNT", "")
	t.Setenv("PLAINPOST_NODE_OPENBAO_CA_FILE", "")
	return env, token
}

// multiEnvironment is a valid openbao environment switched to multi mode:
// the per-installation settings are cleared and the cell address is set.
func multiEnvironment(t *testing.T) testEnvironment {
	t.Helper()
	env, _ := openBaoEnvironment(t)
	t.Setenv("PLAINPOST_NODE_TENANCY", "multi")
	t.Setenv("PLAINPOST_NODE_CELL_ADVERTISE_URL", "https://cell-a.internal:8443")
	t.Setenv("PLAINPOST_NODE_ENROLLMENT_ENDPOINT", "")
	t.Setenv("PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE", "")
	t.Setenv("PLAINPOST_NODE_OPERATOR_ADMISSION", "")
	return env
}

func TestLoadTenancyDefaultsToSingle(t *testing.T) {
	validEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.Tenancy != tenant.Single || cfg.CellAdvertiseURL != "" || cfg.MigrationDatabaseURLFile != "" {
		t.Fatalf("default tenancy = %q, %q, %v", cfg.Tenancy, cfg.CellAdvertiseURL, err)
	}
	t.Setenv("PLAINPOST_NODE_TENANCY", "bogus")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted an unknown tenancy")
	}
}

func TestLoadMultiRequiresCellAdvertiseURL(t *testing.T) {
	multiEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.Tenancy != tenant.Multi || cfg.CellAdvertiseURL != "https://cell-a.internal:8443" {
		t.Fatalf("multi load = %+v, %v", cfg, err)
	}
	for name, value := range map[string]string{"unset": "", "http": "http://cell-a.internal:8443", "no port": "https://cell-a.internal"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PLAINPOST_NODE_CELL_ADVERTISE_URL", value)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_CELL_ADVERTISE_URL") {
				t.Fatalf("Load() = %v, want an error naming PLAINPOST_NODE_CELL_ADVERTISE_URL", err)
			}
		})
	}
}

// multiProductionEnvironment is a cell listener environment switched to
// production with every hosted setting present.
func multiProductionEnvironment(t *testing.T) testEnvironment {
	t.Helper()
	env := cellListenerEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ENV", "production")
	if err := os.WriteFile(env.databaseURL, []byte("postgres://plainpost_sync_node:secret@postgres:5432/plainpost_sync_node?sslmode=verify-full&sslrootcert=/run/plainpost-public/postgres-ca.pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_TAILSCALE_HOSTNAME", "")
	t.Setenv("PLAINPOST_NODE_CLIENT_ADDR", "0.0.0.0:8443")
	t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", "https://cell-1.eu.sync.plainpost.dev:443")
	t.Setenv("PLAINPOST_NODE_GMAIL_OAUTH", "off")
	t.Setenv("PLAINPOST_NODE_TENANT_KEY_DESTROYER", "external")
	t.Setenv("PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT", "off")
	t.Setenv("PLAINPOST_NODE_SENDING_LIMITS", "on")
	t.Setenv("PLAINPOST_NODE_TRUSTED_EDGE_CIDRS", "10.0.0.0/8")
	t.Setenv("PLAINPOST_NODE_CENTRAL_API_URL", "https://api.plainpost.dev")
	return env
}

// API-3: the extra Central CA is the acceptance stack's; a production Node
// refuses it unless the platform says acceptance.
func TestCentralCAFileIsRefusedInProduction(t *testing.T) {
	multiProductionEnvironment(t)
	t.Setenv("PLAINPOST_NODE_CENTRAL_CA_FILE", "/run/plainpost/central-ca.pem")
	t.Setenv("PLAINPOST_ENV", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_CENTRAL_CA_FILE is for acceptance only") {
		t.Fatalf("production with a Central CA: %v", err)
	}
	t.Setenv("PLAINPOST_ENV", "acceptance")
	if _, err := Load(); err != nil {
		t.Fatalf("acceptance with a Central CA: %v", err)
	}
}

func TestCentralCAFileIsHonouredInDevelopment(t *testing.T) {
	validEnvironment(t)
	t.Setenv("PLAINPOST_ENV", "")
	t.Setenv("PLAINPOST_NODE_CENTRAL_CA_FILE", "/run/plainpost/central-ca.pem")
	if _, err := Load(); err != nil {
		t.Fatalf("development with a Central CA: %v", err)
	}
}

func TestLoadMultiRejectsProductionRemoved(t *testing.T) {
	multiProductionEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.Tenancy != tenant.Multi || !cfg.Production {
		t.Fatalf("Load() = %+v, %v", cfg, err)
	}
}

func TestLoadMultiProductionRequiresHostedSettings(t *testing.T) {
	for name, tc := range map[string]struct{ variable, value, want string }{
		"tenant admin address": {"PLAINPOST_NODE_TENANT_ADMIN_ADDR", "", "PLAINPOST_NODE_TENANT_ADMIN_ADDR"},
		"gmail oauth on":       {"PLAINPOST_NODE_GMAIL_OAUTH", "on", "PLAINPOST_NODE_GMAIL_OAUTH"},
		"node key destroyer":   {"PLAINPOST_NODE_TENANT_KEY_DESTROYER", "node", "PLAINPOST_NODE_TENANT_KEY_DESTROYER"},
		"key destroyer unset":  {"PLAINPOST_NODE_TENANT_KEY_DESTROYER", "", "PLAINPOST_NODE_TENANT_KEY_DESTROYER"},
		"cell listener":        {"PLAINPOST_NODE_CELL_ADDR", "", "PLAINPOST_NODE_CELL_ADDR"},
		// API-3: without it, Install takes the origin a member device sends.
		"central origin": {"PLAINPOST_NODE_CENTRAL_API_URL", "", "PLAINPOST_NODE_CENTRAL_API_URL"},
	} {
		t.Run(name, func(t *testing.T) {
			multiProductionEnvironment(t)
			t.Setenv(tc.variable, tc.value)
			if tc.variable == "PLAINPOST_NODE_TENANT_ADMIN_ADDR" {
				for _, f := range tenantAdminTLSSettings {
					t.Setenv(f, "")
				}
			}
			if tc.variable == "PLAINPOST_NODE_CELL_ADDR" {
				for _, f := range cellListenerTLSSettings {
					t.Setenv(f, "")
				}
			}
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load() = %v, want an error naming %s", err, tc.want)
			}
		})
	}
	t.Run("file key provider", func(t *testing.T) {
		multiProductionEnvironment(t)
		t.Setenv("PLAINPOST_NODE_KEY_PROVIDER", "file")
		if _, err := Load(); err == nil || err.Error() != "PLAINPOST_NODE_TENANCY=multi requires PLAINPOST_NODE_KEY_PROVIDER=openbao" {
			t.Fatalf("Load() = %v", err)
		}
	})
}

func TestLoadMultiProductionUsesTheCellTLSName(t *testing.T) {
	multiProductionEnvironment(t)
	if cfg, err := Load(); err != nil || cfg.ClientPublicURL != "https://cell-1.eu.sync.plainpost.dev:443" {
		t.Fatalf("Load() = %q, %v", cfg.ClientPublicURL, err)
	}
	for name, value := range map[string]string{
		"missing":    "",
		"local name": "https://mail.local:443",
		"no port":    "https://cell-1.eu.sync.plainpost.dev",
		"http":       "http://cell-1.eu.sync.plainpost.dev:80",
	} {
		t.Run(name, func(t *testing.T) {
			multiProductionEnvironment(t)
			t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_CLIENT_PUBLIC_URL") {
				t.Fatalf("Load(%q) = %v", value, err)
			}
		})
	}
	for _, name := range []string{"PLAINPOST_NODE_CLIENT_TLS_CERT_FILE", "PLAINPOST_NODE_CLIENT_TLS_KEY_FILE"} {
		t.Run("without "+name, func(t *testing.T) {
			multiProductionEnvironment(t)
			t.Setenv(name, "")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("Load() = %v", err)
			}
		})
	}
}

func TestLoadMultiRejectsPerInstallationSettings(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE", ""},
		{"PLAINPOST_NODE_ENROLLMENT_ENDPOINT", "https://node.tailnet.ts.net:8443"},
		{"PLAINPOST_NODE_OPERATOR_ADMISSION", "enabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := multiEnvironment(t)
			value := tc.value
			if value == "" {
				value = filepath.Join(env.dir, "verifier")
				if err := os.WriteFile(value, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv(tc.name, value)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("Load() = %v, want an error naming %s", err, tc.name)
			}
		})
	}
}

func TestLoadMultiKeepsCellWideCentralSettings(t *testing.T) {
	multiEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.CentralAPIURL != "https://api.plainpost.dev" || cfg.AccountBootstrapManifestFile == "" {
		t.Fatalf("multi with Central = %+v, %v", cfg, err)
	}
}

func TestLoadSingleRejectsCellAdvertiseURL(t *testing.T) {
	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_CELL_ADVERTISE_URL", "https://cell-a.internal:8443")
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_CELL_ADVERTISE_URL") {
		t.Fatalf("Load() = %v", err)
	}
}

func TestLoadMigrationDatabaseURLFile(t *testing.T) {
	env := validEnvironment(t)
	file := filepath.Join(env.dir, "migration-url")
	if err := os.WriteFile(file, []byte("postgres://user:other-secret@db-direct/plainpost"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE", file)
	cfg, err := Load()
	if err != nil || cfg.MigrationDatabaseURLFile != file {
		t.Fatalf("Load() = %q, %v", cfg.MigrationDatabaseURLFile, err)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a migration URL file that is not 0600")
	}
}

// Single mode migrates as the Node role, which must own the tables: a
// migration URL for another user is refused with a fixed message.
func TestLoadSingleRefusesMigrationURLForAnotherUser(t *testing.T) {
	env := validEnvironment(t)
	file := filepath.Join(env.dir, "migration-url")
	t.Setenv("PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE", file)
	for _, content := range []string{"postgres://migrator:m-secret@db/plainpost", "postgres://db/plainpost", "not a url"} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load()
		if err == nil || err.Error() != singleModeMigrationUserMessage {
			t.Fatalf("Load() with migration URL %q = %v; want %q", content, err, singleModeMigrationUserMessage)
		}
		if strings.Contains(err.Error(), "migrator") || strings.Contains(err.Error(), "secret") {
			t.Fatalf("the refusal carries the URL: %v", err)
		}
	}
	multiEnvironment(t)
	if err := os.WriteFile(file, []byte("postgres://migrator:m-secret@db/plainpost"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE", file)
	if _, err := Load(); err != nil {
		t.Fatalf("multi mode refused a separate migrator: %v", err)
	}
}

// Production single mode holds the migration URL to the runtime URL's rules:
// the Node role itself is accepted, the hosted migrator is refused.
func TestLoadProductionSingleMigrationURL(t *testing.T) {
	const origin = "https://abc.eu.sync.plainpost.dev:443"
	const query = "@postgres:5432/plainpost_sync_node?sslmode=verify-full&sslrootcert=/run/plainpost-public/postgres-ca.pem"
	env := validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ENV", "production")
	t.Setenv("PLAINPOST_TAILSCALE_HOSTNAME", "")
	t.Setenv("PLAINPOST_NODE_CLIENT_ADDR", "0.0.0.0:8443")
	t.Setenv("PLAINPOST_NODE_CLIENT_PUBLIC_URL", origin)
	t.Setenv("PLAINPOST_NODE_CENTRAL_API_URL", "https://api.plainpost.dev")
	t.Setenv("PLAINPOST_NODE_ENROLLMENT_ENDPOINT", origin)
	file := filepath.Join(env.dir, "migration-url")
	t.Setenv("PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE", file)
	write := func(path, user string) {
		if err := os.WriteFile(path, []byte("postgres://"+user+":secret"+query), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(env.databaseURL, "plainpost_sync_node")

	write(file, "plainpost_sync_node")
	cfg, err := Load()
	if err != nil || cfg.MigrationDatabaseURLFile != file {
		t.Fatalf("Load() with the runtime-role migration URL = %q, %v", cfg.MigrationDatabaseURLFile, err)
	}
	write(file, "plainpost_node_migrator")
	_, err = Load()
	if err == nil || err.Error() != singleModeMigrationUserMessage {
		t.Fatalf("Load() with the migrator URL = %v; want %q", err, singleModeMigrationUserMessage)
	}
}

func TestLoadTenantDownloadBudget(t *testing.T) {
	validEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.TenantDailyDownloadBudget != 0 {
		t.Fatalf("unset budget = %d, %v", cfg.TenantDailyDownloadBudget, err)
	}
	t.Setenv("PLAINPOST_NODE_TENANT_DAILY_DOWNLOAD_BUDGET_MB", "250")
	cfg, err = Load()
	if err != nil || cfg.TenantDailyDownloadBudget != 250<<20 {
		t.Fatalf("budget = %d, %v", cfg.TenantDailyDownloadBudget, err)
	}
	for _, bad := range []string{"-1", "x"} {
		t.Setenv("PLAINPOST_NODE_TENANT_DAILY_DOWNLOAD_BUDGET_MB", bad)
		if _, err := Load(); err == nil {
			t.Fatalf("Load() accepted budget %q", bad)
		}
	}
}

func TestLoadKeyProviderDefaultsToFile(t *testing.T) {
	env := validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_KEY_PROVIDER", "")
	cfg, err := Load()
	if err != nil || cfg.KeyProvider != "file" || cfg.MasterKeyFile != env.masterKey || cfg.MasterKeyVersion != 1 ||
		cfg.OpenBaoAddr != "" || cfg.OpenBaoTokenFile != "" || cfg.OpenBaoTransitMount != "" || cfg.OpenBaoCAFile != "" {
		t.Fatalf("default key provider = %+v, %v", cfg, err)
	}
	t.Setenv("PLAINPOST_NODE_KEY_PROVIDER", "file")
	if cfg, err := Load(); err != nil || cfg.KeyProvider != "file" {
		t.Fatalf("explicit file provider = %q, %v", cfg.KeyProvider, err)
	}
	// The file provider still requires the master key version.
	t.Setenv("PLAINPOST_NODE_MASTER_KEY_VERSION", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_MASTER_KEY_VERSION") {
		t.Fatalf("file provider without a master key version = %v", err)
	}
	for _, bad := range []string{"File", "vault", "openbao "} {
		validEnvironment(t)
		t.Setenv("PLAINPOST_NODE_KEY_PROVIDER", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_KEY_PROVIDER") {
			t.Fatalf("Load() with key provider %q = %v", bad, err)
		}
	}
}

func TestLoadOpenBaoRequiresAddrAndToken(t *testing.T) {
	_, token := openBaoEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.KeyProvider != "openbao" || cfg.OpenBaoAddr != "https://bao.internal:8200" || cfg.OpenBaoTokenFile != token || cfg.OpenBaoTransitMount != "transit" || cfg.OpenBaoCAFile != "" {
		t.Fatalf("openbao load = %+v, %v", cfg, err)
	}
	if strings.Contains(fmt.Sprintf("%#v", cfg), "bao-token-secret") {
		t.Fatal("configuration retained the OpenBao token")
	}
	for _, name := range []string{"PLAINPOST_NODE_OPENBAO_ADDR", "PLAINPOST_NODE_OPENBAO_TOKEN_FILE"} {
		t.Run(name, func(t *testing.T) {
			openBaoEnvironment(t)
			t.Setenv(name, "")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("Load() without %s = %v", name, err)
			}
		})
	}
}

func TestLoadOpenBaoRejectsMasterKeySettings(t *testing.T) {
	for _, name := range masterKeySettings {
		t.Run(name, func(t *testing.T) {
			env, _ := openBaoEnvironment(t)
			value := "1"
			if strings.HasSuffix(name, "_FILE") {
				value = env.masterKey
			}
			t.Setenv(name, value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("Load() with openbao and %s = %v", name, err)
			}
		})
	}
}

func TestLoadOpenBaoAddr(t *testing.T) {
	openBaoEnvironment(t)
	for _, ok := range []string{"https://bao.internal:8200", "http://127.0.0.1:8200", "http://localhost:8200", "http://[::1]:8200"} {
		t.Setenv("PLAINPOST_NODE_OPENBAO_ADDR", ok)
		if cfg, err := Load(); err != nil || cfg.OpenBaoAddr != ok {
			t.Fatalf("Load() with OpenBao address %q = %q, %v", ok, cfg.OpenBaoAddr, err)
		}
	}
	for _, bad := range []string{
		"http://bao.internal:8200", "https://u:p@bao:8200", "https://bao:8200/?x=1", "https://bao:8200#f",
		"https://bao:8200/v1", "ftp://bao:8200", "bao.internal:8200", "https://", "https://bao:8200?",
	} {
		t.Setenv("PLAINPOST_NODE_OPENBAO_ADDR", bad)
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_OPENBAO_ADDR") {
			t.Fatalf("Load() with OpenBao address %q = %v", bad, err)
		}
		if strings.Contains(err.Error(), "u:p") {
			t.Fatalf("the refusal carries the address: %v", err)
		}
	}
}

// Plaintext loopback OpenBao is a development convenience only.
func TestLoadOpenBaoPlaintextLoopbackRefusedInProduction(t *testing.T) {
	openBaoEnvironment(t)
	t.Setenv("PLAINPOST_NODE_ENV", "production")
	t.Setenv("PLAINPOST_NODE_OPENBAO_ADDR", "http://127.0.0.1:8200")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_OPENBAO_ADDR") {
		t.Fatalf("Load() in production with plaintext loopback OpenBao = %v", err)
	}
}

func TestLoadTransitMountDefault(t *testing.T) {
	openBaoEnvironment(t)
	for value, want := range map[string]string{"": "transit", "transit": "transit", "plainpost_transit-2": "plainpost_transit-2", "0" + strings.Repeat("a", 63): "0" + strings.Repeat("a", 63)} {
		t.Setenv("PLAINPOST_NODE_OPENBAO_TRANSIT_MOUNT", value)
		if cfg, err := Load(); err != nil || cfg.OpenBaoTransitMount != want {
			t.Fatalf("transit mount %q = %q, %v; want %q", value, cfg.OpenBaoTransitMount, err, want)
		}
	}
	for _, bad := range []string{"Transit", "a/b", "-transit", "_transit", "transit/", " transit", "a" + strings.Repeat("b", 64)} {
		t.Setenv("PLAINPOST_NODE_OPENBAO_TRANSIT_MOUNT", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_OPENBAO_TRANSIT_MOUNT") {
			t.Fatalf("Load() with transit mount %q = %v", bad, err)
		}
	}
}

func TestLoadOpenBaoMountedFiles(t *testing.T) {
	for _, name := range []string{"PLAINPOST_NODE_OPENBAO_TOKEN_FILE", "PLAINPOST_NODE_OPENBAO_CA_FILE"} {
		t.Run(name, func(t *testing.T) {
			env, _ := openBaoEnvironment(t)
			path := filepath.Join(env.dir, "openbao-file")
			if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(name, path)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() with %s mounted = %v", name, err)
			}
			if name == "PLAINPOST_NODE_OPENBAO_CA_FILE" && cfg.OpenBaoCAFile != path {
				t.Fatalf("CA file = %q, want %q", cfg.OpenBaoCAFile, path)
			}
			link := filepath.Join(env.dir, "openbao-link")
			if err := os.Symlink(path, link); err != nil {
				t.Fatal(err)
			}
			for _, bad := range []string{filepath.Join(env.dir, "missing"), env.dir, link} {
				t.Setenv(name, bad)
				if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
					t.Fatalf("Load() with %s=%q = %v", name, bad, err)
				}
			}
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
			t.Setenv(name, path)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("Load() accepted %s without mode 0600: %v", name, err)
			}
		})
	}
}

func TestLoadOpenBaoTokenEnvironmentIsForbidden(t *testing.T) {
	openBaoEnvironment(t)
	t.Setenv("PLAINPOST_NODE_OPENBAO_TOKEN", "bao-token-secret")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_OPENBAO_TOKEN") || strings.Contains(err.Error(), "bao-token-secret") {
		t.Fatalf("Load() with a raw OpenBao token = %v", err)
	}
}

func TestLoadMultiRequiresOpenBao(t *testing.T) {
	// A valid multi environment, but on the file provider's master keys.
	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_TENANCY", "multi")
	t.Setenv("PLAINPOST_NODE_CELL_ADVERTISE_URL", "https://cell-a.internal:8443")
	t.Setenv("PLAINPOST_NODE_ENROLLMENT_ENDPOINT", "")
	for _, provider := range []string{"", "file"} {
		t.Setenv("PLAINPOST_NODE_KEY_PROVIDER", provider)
		_, err := Load()
		if err == nil || err.Error() != "PLAINPOST_NODE_TENANCY=multi requires PLAINPOST_NODE_KEY_PROVIDER=openbao" {
			t.Fatalf("multi with key provider %q = %v", provider, err)
		}
	}
	// The key provider is checked before the hosted settings.
	t.Setenv("PLAINPOST_NODE_ENV", "production")
	if _, err := Load(); err == nil || err.Error() != "PLAINPOST_NODE_TENANCY=multi requires PLAINPOST_NODE_KEY_PROVIDER=openbao" {
		t.Fatalf("multi in production with the file provider = %v", err)
	}
}

func TestLoadMultiEnvironmentUsesOpenBao(t *testing.T) {
	multiEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.Tenancy != tenant.Multi || cfg.KeyProvider != "openbao" || cfg.OpenBaoAddr != "https://bao.internal:8200" ||
		cfg.MasterKeyFile != "" || cfg.MasterKeyVersion != 0 || cfg.PreviousMasterKeyFile != "" || cfg.PreviousMasterKeyVersion != 0 {
		t.Fatalf("multi environment = %+v, %v", cfg, err)
	}
}

var tenantAdminTLSSettings = []string{
	"PLAINPOST_NODE_TENANT_ADMIN_TLS_CERT_FILE",
	"PLAINPOST_NODE_TENANT_ADMIN_TLS_KEY_FILE",
	"PLAINPOST_NODE_TENANT_ADMIN_TLS_CLIENT_CA_FILE",
}

// tenantAdminEnvironment is a multi environment with the tenant admin
// listener fully configured.
func tenantAdminEnvironment(t *testing.T) testEnvironment {
	t.Helper()
	env := multiEnvironment(t)
	t.Setenv("PLAINPOST_NODE_TENANT_ADMIN_ADDR", "127.0.0.1:8082")
	for _, name := range tenantAdminTLSSettings {
		path := filepath.Join(env.dir, strings.ToLower(name))
		if err := os.WriteFile(path, []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, path)
	}
	return env
}

func TestLoadHostedDefaultsAreSelfHost(t *testing.T) {
	validEnvironment(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GmailOAuth || cfg.TenantAdmin != (TenantAdminConfig{}) || cfg.TenantKeyDestroyer != "node" {
		t.Fatalf("defaults = %v, %+v, %q", cfg.GmailOAuth, cfg.TenantAdmin, cfg.TenantKeyDestroyer)
	}
}

// A multi-mode Node's Gmail mail signs in with an app password (owner ruling
// 2026-11-20, issue #50): Gmail OAuth defaults to off and has no on path, in
// any environment.
func TestLoadMultiGmailOAuthIsOffWithNoOnPath(t *testing.T) {
	for _, environment := range []func(*testing.T) testEnvironment{multiProductionEnvironment, multiEnvironment} {
		environment(t)
		t.Setenv("PLAINPOST_NODE_GMAIL_OAUTH", "")
		if cfg, err := Load(); err != nil || cfg.GmailOAuth {
			t.Fatalf("unset = %v, %v; want off", cfg.GmailOAuth, err)
		}
		t.Setenv("PLAINPOST_NODE_GMAIL_OAUTH", "on")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_GMAIL_OAUTH=off") {
			t.Fatalf("on = %v, want refused", err)
		}
	}
}

// Issue #50: Gmail mail signs in with an app password on every Node, so a
// self-hosted Node, like a hosted one, defaults Gmail OAuth to off and refuses
// on.
func TestLoadGmailOAuthValues(t *testing.T) {
	validEnvironment(t)
	for _, value := range []string{"", "off"} {
		t.Setenv("PLAINPOST_NODE_GMAIL_OAUTH", value)
		cfg, err := Load()
		if err != nil || cfg.GmailOAuth {
			t.Fatalf("Load(%q) = %v, %v", value, cfg.GmailOAuth, err)
		}
	}
	t.Setenv("PLAINPOST_NODE_GMAIL_OAUTH", "on")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_GMAIL_OAUTH=on is no longer supported") {
		t.Fatalf("Load(on) = %v", err)
	}
	for _, value := range []string{"OFF", "1"} {
		t.Setenv("PLAINPOST_NODE_GMAIL_OAUTH", value)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_GMAIL_OAUTH") {
			t.Fatalf("Load(%q) = %v", value, err)
		}
	}
}

// A multi-mode Node refuses Gmail OAuth in every environment, not only in
// production.
func TestLoadMultiRefusesGmailOAuthOn(t *testing.T) {
	multiEnvironment(t)
	t.Setenv("PLAINPOST_NODE_GMAIL_OAUTH", "")
	if cfg, err := Load(); err != nil || cfg.GmailOAuth {
		t.Fatalf("multi default = %v, %v", cfg.GmailOAuth, err)
	}
	t.Setenv("PLAINPOST_NODE_GMAIL_OAUTH", "on")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_TENANCY=multi requires PLAINPOST_NODE_GMAIL_OAUTH=off") {
		t.Fatalf("multi on = %v", err)
	}
}

func TestLoadSearchBodyIndexDefault(t *testing.T) {
	validEnvironment(t)
	cfg, err := Load()
	if err != nil || !cfg.SearchBodyIndexDefault {
		t.Fatalf("Load(unset) = %v, %v; want true", cfg.SearchBodyIndexDefault, err)
	}
	for value, want := range map[string]bool{"on": true, "off": false} {
		t.Setenv("PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT", value)
		cfg, err := Load()
		if err != nil || cfg.SearchBodyIndexDefault != want {
			t.Fatalf("Load(%q) = %v, %v", value, cfg.SearchBodyIndexDefault, err)
		}
	}
	for _, value := range []string{"no", "OFF", "1"} {
		t.Setenv("PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT", value)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT") {
			t.Fatalf("Load(%q) = %v, want an error naming PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT", value, err)
		}
	}
}

func TestLoadMultiProductionRequiresBodyIndexOff(t *testing.T) {
	for _, value := range []string{"on", ""} {
		t.Run("value "+value, func(t *testing.T) {
			multiProductionEnvironment(t)
			t.Setenv("PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT", value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT") {
				t.Fatalf("Load() = %v, want an error naming PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT", err)
			}
		})
	}
	t.Run("off", func(t *testing.T) {
		multiProductionEnvironment(t)
		cfg, err := Load()
		if err != nil || cfg.SearchBodyIndexDefault {
			t.Fatalf("Load() = %v, %v; want off", cfg.SearchBodyIndexDefault, err)
		}
	})
}

func TestLoadTenantAdminConfigured(t *testing.T) {
	tenantAdminEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.TenantAdmin.Address != "127.0.0.1:8082" || cfg.TenantAdmin.CertFile == "" || cfg.TenantAdmin.KeyFile == "" || cfg.TenantAdmin.ClientCAFile == "" {
		t.Fatalf("Load() = %+v, %v", cfg.TenantAdmin, err)
	}
}

func TestLoadTenantAdminRequiresMulti(t *testing.T) {
	validEnvironment(t)
	t.Setenv("PLAINPOST_NODE_TENANT_ADMIN_ADDR", "127.0.0.1:8082")
	_, err := Load()
	if err == nil || err.Error() != "PLAINPOST_NODE_TENANT_ADMIN_ADDR requires PLAINPOST_NODE_TENANCY=multi" {
		t.Fatalf("Load() = %v", err)
	}
}

func TestLoadTenantAdminRequiresAllTLSFiles(t *testing.T) {
	for _, name := range tenantAdminTLSSettings {
		t.Run(name, func(t *testing.T) {
			tenantAdminEnvironment(t)
			t.Setenv(name, "")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("Load() = %v, want an error naming %s", err, name)
			}
		})
	}
	t.Run("unreadable file", func(t *testing.T) {
		env := tenantAdminEnvironment(t)
		t.Setenv(tenantAdminTLSSettings[0], filepath.Join(env.dir, "missing"))
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), tenantAdminTLSSettings[0]) {
			t.Fatalf("Load() = %v", err)
		}
	})
}

func TestLoadTenantAdminFilesWithoutAddressAreRejected(t *testing.T) {
	for _, name := range tenantAdminTLSSettings {
		t.Run(name, func(t *testing.T) {
			tenantAdminEnvironment(t)
			t.Setenv("PLAINPOST_NODE_TENANT_ADMIN_ADDR", "")
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_TENANT_ADMIN_ADDR") {
				t.Fatalf("Load() = %v", err)
			}
		})
	}
}

func TestLoadTenantAdminAddressMustBeDistinct(t *testing.T) {
	for _, other := range []string{"PLAINPOST_NODE_CLIENT_ADDR", "PLAINPOST_NODE_ADMIN_ADDR", "PLAINPOST_NODE_METRICS_ADDR"} {
		t.Run(other, func(t *testing.T) {
			tenantAdminEnvironment(t)
			t.Setenv("PLAINPOST_NODE_TENANT_ADMIN_ADDR", os.Getenv(other))
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_TENANT_ADMIN_ADDR") {
				t.Fatalf("Load() = %v", err)
			}
		})
	}
	t.Run("malformed", func(t *testing.T) {
		tenantAdminEnvironment(t)
		t.Setenv("PLAINPOST_NODE_TENANT_ADMIN_ADDR", "nonsense")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_TENANT_ADMIN_ADDR") {
			t.Fatalf("Load() = %v", err)
		}
	})
}

func TestLoadTenantKeyDestroyer(t *testing.T) {
	multiEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.TenantKeyDestroyer != "node" {
		t.Fatalf("default = %q, %v", cfg.TenantKeyDestroyer, err)
	}
	t.Setenv("PLAINPOST_NODE_TENANT_KEY_DESTROYER", "external")
	if cfg, err = Load(); err != nil || cfg.TenantKeyDestroyer != "external" {
		t.Fatalf("external = %q, %v", cfg.TenantKeyDestroyer, err)
	}
	t.Setenv("PLAINPOST_NODE_TENANT_KEY_DESTROYER", "x")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_TENANT_KEY_DESTROYER") {
		t.Fatalf("x = %v", err)
	}
	t.Run("single", func(t *testing.T) {
		validEnvironment(t)
		t.Setenv("PLAINPOST_NODE_TENANCY", "")
		t.Setenv("PLAINPOST_NODE_TENANT_KEY_DESTROYER", "external")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_TENANT_KEY_DESTROYER") {
			t.Fatalf("single external = %v", err)
		}
	})
}

func TestLoadTenantImportMaxBytes(t *testing.T) {
	multiEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.TenantImportMaxBytes != DefaultTenantImportMaxBytes {
		t.Fatalf("default = %d, %v", cfg.TenantImportMaxBytes, err)
	}
	t.Setenv("PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES", "10737418240")
	if cfg, err = Load(); err != nil || cfg.TenantImportMaxBytes != 10<<30 {
		t.Fatalf("10 GiB = %d, %v", cfg.TenantImportMaxBytes, err)
	}
	for _, bad := range []string{"x", "-1", "1024", "1e9"} {
		t.Setenv("PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES", bad)
		if _, err = Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES") {
			t.Fatalf("%q = %v", bad, err)
		}
	}
	t.Run("single", func(t *testing.T) {
		validEnvironment(t)
		t.Setenv("PLAINPOST_NODE_TENANCY", "")
		t.Setenv("PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES", "10737418240")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES") {
			t.Fatalf("single = %v", err)
		}
	})
}

var cellListenerTLSSettings = []string{
	"PLAINPOST_NODE_CELL_TLS_CERT_FILE",
	"PLAINPOST_NODE_CELL_TLS_KEY_FILE",
	"PLAINPOST_NODE_CELL_TLS_CLIENT_CA_FILE",
}

// cellListenerEnvironment is a multi environment with the tenant admin
// listener and the cell listener fully configured.
func cellListenerEnvironment(t *testing.T) testEnvironment {
	t.Helper()
	env := tenantAdminEnvironment(t)
	t.Setenv("PLAINPOST_NODE_CELL_ADDR", "127.0.0.1:8443")
	for _, name := range cellListenerTLSSettings {
		path := filepath.Join(env.dir, strings.ToLower(name))
		if err := os.WriteFile(path, []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, path)
	}
	return env
}

// The cell listener takes all four settings or none, only in multi mode,
// on an address no other listener uses.
func TestLoadCellListener(t *testing.T) {
	t.Run("configured", func(t *testing.T) {
		cellListenerEnvironment(t)
		cfg, err := Load()
		if err != nil || cfg.CellListener.Address != "127.0.0.1:8443" || cfg.CellListener.CertFile == "" || cfg.CellListener.KeyFile == "" || cfg.CellListener.ClientCAFile == "" {
			t.Fatalf("Load() = %+v, %v", cfg.CellListener, err)
		}
	})
	t.Run("none", func(t *testing.T) {
		multiEnvironment(t)
		cfg, err := Load()
		if err != nil || cfg.CellListener != (CellListenerConfig{}) {
			t.Fatalf("Load() = %+v, %v; want the listener off", cfg.CellListener, err)
		}
	})
	t.Run("single none", func(t *testing.T) {
		validEnvironment(t)
		if cfg, err := Load(); err != nil || cfg.CellListener != (CellListenerConfig{}) {
			t.Fatalf("single Load() = %+v, %v; want the listener off", cfg.CellListener, err)
		}
	})
	for _, name := range cellListenerTLSSettings {
		t.Run("missing "+name, func(t *testing.T) {
			cellListenerEnvironment(t)
			t.Setenv(name, "")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("Load() = %v, want an error naming %s", err, name)
			}
		})
		t.Run(name+" without the address", func(t *testing.T) {
			cellListenerEnvironment(t)
			t.Setenv("PLAINPOST_NODE_CELL_ADDR", "")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_CELL_ADDR") {
				t.Fatalf("Load() = %v", err)
			}
		})
	}
	t.Run("unreadable file", func(t *testing.T) {
		env := cellListenerEnvironment(t)
		t.Setenv(cellListenerTLSSettings[2], filepath.Join(env.dir, "missing"))
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), cellListenerTLSSettings[2]) {
			t.Fatalf("Load() = %v", err)
		}
	})
	t.Run("single", func(t *testing.T) {
		validEnvironment(t)
		t.Setenv("PLAINPOST_NODE_CELL_ADDR", "127.0.0.1:8443")
		_, err := Load()
		if err == nil || err.Error() != "PLAINPOST_NODE_CELL_ADDR requires PLAINPOST_NODE_TENANCY=multi" {
			t.Fatalf("Load() = %v", err)
		}
	})
	for _, other := range []string{"PLAINPOST_NODE_CLIENT_ADDR", "PLAINPOST_NODE_ADMIN_ADDR", "PLAINPOST_NODE_METRICS_ADDR", "PLAINPOST_NODE_TENANT_ADMIN_ADDR"} {
		t.Run("equal to "+other, func(t *testing.T) {
			cellListenerEnvironment(t)
			t.Setenv("PLAINPOST_NODE_CELL_ADDR", os.Getenv(other))
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_CELL_ADDR") {
				t.Fatalf("Load() = %v", err)
			}
		})
	}
	t.Run("malformed", func(t *testing.T) {
		cellListenerEnvironment(t)
		t.Setenv("PLAINPOST_NODE_CELL_ADDR", "nonsense")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_CELL_ADDR") {
			t.Fatalf("Load() = %v", err)
		}
	})
}

func TestLoadAcceptsAnyCanonicalCentralOrigin(t *testing.T) {
	for _, origin := range []string{"https://api.plainpost.dev", "https://plainpost-api.olhapi.com", "https://central.example:8443"} {
		validEnvironment(t)
		t.Setenv("PLAINPOST_NODE_CENTRAL_API_URL", origin)
		if got, err := Load(); err != nil || got.CentralAPIURL != origin {
			t.Fatalf("Load() with %s = %q, %v", origin, got.CentralAPIURL, err)
		}
	}
}

func TestLoadRefusesNonCanonicalCentralOrigins(t *testing.T) {
	for _, origin := range []string{
		"https://api.plainpost.dev/",
		"https://API.plainpost.dev",
		"https://api.plainpost.dev:443",
		"https://api.plainpost.dev/v1",
		"https://api.plainpost.dev?x=1",
		"https://api.plainpost.dev?",
		"https://api.plainpost.dev#top",
		"https://user@api.plainpost.dev",
		"http://api.plainpost.dev",
		"api.plainpost.dev",
		"https://",
		"https:api.plainpost.dev",
		" https://api.plainpost.dev",
	} {
		validEnvironment(t)
		t.Setenv("PLAINPOST_NODE_CENTRAL_API_URL", origin)
		_, err := Load()
		if err == nil || !strings.HasPrefix(err.Error(), "PLAINPOST_NODE_CENTRAL_API_URL must be a canonical https origin") {
			t.Fatalf("Load() with %q = %v", origin, err)
		}
	}
}

func TestLoadSendingLimitsDefaultOff(t *testing.T) {
	for name, setup := range map[string]func(*testing.T) testEnvironment{
		"single":    validEnvironment,
		"multi dev": multiEnvironment,
	} {
		t.Run(name, func(t *testing.T) {
			setup(t)
			cfg, err := Load()
			if err != nil || cfg.SendingLimits != (SendingLimits{}) {
				t.Fatalf("Load() = %+v, %v; want zero limits", cfg.SendingLimits, err)
			}
		})
	}
}

func TestLoadSendingLimitsOnUsesSpecDefaults(t *testing.T) {
	multiEnvironment(t)
	t.Setenv("PLAINPOST_NODE_SENDING_LIMITS", "on")
	cfg, err := Load()
	if want := (SendingLimits{ScheduledSendsPerDay: 500, RecipientsPerMessage: 100, MailboxesPerTenant: 10, ProviderOpsPerMinute: 120, ProviderOpsBurst: 60, ProviderOpsWait: 2 * time.Second}); err != nil || cfg.SendingLimits != want {
		t.Fatalf("Load() = %+v, %v; want %+v", cfg.SendingLimits, err, want)
	}
}

func TestLoadSendingLimitsOverrides(t *testing.T) {
	multiEnvironment(t)
	t.Setenv("PLAINPOST_NODE_SENDING_LIMITS", "on")
	t.Setenv("PLAINPOST_NODE_SCHEDULED_SENDS_PER_DAY", "3")
	t.Setenv("PLAINPOST_NODE_RECIPIENTS_PER_MESSAGE", "7")
	t.Setenv("PLAINPOST_NODE_MAILBOXES_PER_TENANT", "4")
	t.Setenv("PLAINPOST_NODE_PROVIDER_OPS_PER_MINUTE", "30")
	t.Setenv("PLAINPOST_NODE_PROVIDER_OPS_BURST", "5")
	t.Setenv("PLAINPOST_NODE_PROVIDER_OPS_WAIT_MS", "250")
	cfg, err := Load()
	if want := (SendingLimits{ScheduledSendsPerDay: 3, RecipientsPerMessage: 7, MailboxesPerTenant: 4, ProviderOpsPerMinute: 30, ProviderOpsBurst: 5, ProviderOpsWait: 250 * time.Millisecond}); err != nil || cfg.SendingLimits != want {
		t.Fatalf("Load() = %+v, %v; want %+v", cfg.SendingLimits, err, want)
	}
	for _, tc := range []struct{ name, value string }{
		{"PLAINPOST_NODE_SCHEDULED_SENDS_PER_DAY", "0"},
		{"PLAINPOST_NODE_SCHEDULED_SENDS_PER_DAY", "-1"},
		{"PLAINPOST_NODE_SCHEDULED_SENDS_PER_DAY", "x"},
		{"PLAINPOST_NODE_SCHEDULED_SENDS_PER_DAY", "100001"},
		{"PLAINPOST_NODE_RECIPIENTS_PER_MESSAGE", "0"},
		{"PLAINPOST_NODE_RECIPIENTS_PER_MESSAGE", "257"},
		{"PLAINPOST_NODE_MAILBOXES_PER_TENANT", "0"},
		{"PLAINPOST_NODE_MAILBOXES_PER_TENANT", "201"},
		{"PLAINPOST_NODE_PROVIDER_OPS_PER_MINUTE", "0"},
		{"PLAINPOST_NODE_PROVIDER_OPS_PER_MINUTE", "60001"},
		{"PLAINPOST_NODE_PROVIDER_OPS_BURST", "0"},
		{"PLAINPOST_NODE_PROVIDER_OPS_BURST", "10001"},
		{"PLAINPOST_NODE_PROVIDER_OPS_WAIT_MS", "0"},
		{"PLAINPOST_NODE_PROVIDER_OPS_WAIT_MS", "30001"},
	} {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			t.Setenv(tc.name, tc.value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("Load() = %v, want an error naming %s", err, tc.name)
			}
		})
	}
	t.Run("bad mode", func(t *testing.T) {
		t.Setenv("PLAINPOST_NODE_SENDING_LIMITS", "maybe")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_SENDING_LIMITS") {
			t.Fatalf("Load() = %v", err)
		}
	})
}

func TestLoadSendingLimitNumbersRequireOn(t *testing.T) {
	for _, name := range []string{"PLAINPOST_NODE_SCHEDULED_SENDS_PER_DAY", "PLAINPOST_NODE_RECIPIENTS_PER_MESSAGE", "PLAINPOST_NODE_MAILBOXES_PER_TENANT",
		"PLAINPOST_NODE_PROVIDER_OPS_PER_MINUTE", "PLAINPOST_NODE_PROVIDER_OPS_BURST", "PLAINPOST_NODE_PROVIDER_OPS_WAIT_MS"} {
		t.Run(name, func(t *testing.T) {
			multiEnvironment(t)
			t.Setenv(name, "3")
			want := name + " requires PLAINPOST_NODE_SENDING_LIMITS=on"
			if _, err := Load(); err == nil || err.Error() != want {
				t.Fatalf("Load() = %v, want %q", err, want)
			}
		})
	}
}

func TestProductionMultiRequiresSendingLimits(t *testing.T) {
	multiProductionEnvironment(t)
	t.Setenv("PLAINPOST_NODE_SENDING_LIMITS", "")
	want := "PLAINPOST_NODE_TENANCY=multi in production requires PLAINPOST_NODE_SENDING_LIMITS=on"
	if _, err := Load(); err == nil || err.Error() != want {
		t.Fatalf("Load() = %v, want %q", err, want)
	}
}

func TestLoadTrustedEdgeCIDRs(t *testing.T) {
	cases := []struct {
		name, value string
		want        int
		bad         bool
	}{
		{"unset", "", 0, false},
		{"two", "10.0.0.0/8,2001:db8::/32", 2, false},
		{"too many", strings.TrimSuffix(strings.Repeat("10.0.0.0/8,", 33), ","), 0, true},
		{"max", strings.TrimSuffix(strings.Repeat("10.0.0.0/8,", 32), ","), 32, false},
		{"bare address", "10.0.0.0", 0, true},
		{"v4 /0", "0.0.0.0/0", 0, true},
		{"v6 /0", "::/0", 0, true},
		{"v4 /7", "10.0.0.0/7", 0, true},
		{"v4 /8 ok", "10.0.0.0/8", 1, false},
		{"v6 /15", "2000::/15", 0, true},
		{"v6 /16 ok", "2001::/16", 1, false},
		{"mapped", "::ffff:10.0.0.0/104", 0, true},
		{"whitespace", " 10.0.0.0/8 , 192.168.0.0/16 ", 2, false},
		{"trailing empty", "10.0.0.0/8,", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			multiEnvironment(t)
			t.Setenv("PLAINPOST_NODE_TRUSTED_EDGE_CIDRS", tc.value)
			cfg, err := Load()
			if tc.bad {
				if err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_TRUSTED_EDGE_CIDRS") {
					t.Fatalf("Load() = %v, want an error naming the variable", err)
				}
				return
			}
			if err != nil || len(cfg.TrustedEdgeCIDRs) != tc.want {
				t.Fatalf("Load() = %d CIDRs, %v; want %d", len(cfg.TrustedEdgeCIDRs), err, tc.want)
			}
		})
	}
}

func TestProductionMultiRequiresTrustedEdgeCIDRs(t *testing.T) {
	multiProductionEnvironment(t)
	t.Setenv("PLAINPOST_NODE_TRUSTED_EDGE_CIDRS", "")
	want := "PLAINPOST_NODE_TENANCY=multi in production requires PLAINPOST_NODE_TRUSTED_EDGE_CIDRS"
	if _, err := Load(); err == nil || err.Error() != want {
		t.Fatalf("Load() = %v, want %q", err, want)
	}
}

// hostedMigratorURL is the shape of the hosted migrator's URL as its OpenBao
// Agent template renders it.
const hostedMigratorURL = "postgresql://plainpost_node_migrator:secret@pg-primary.eu1.plainpost.internal:5432/plainpost_sync_node?sslmode=verify-full&sslrootcert=/run/plainpost-public/postgres-ca.pem"

// The hosted migrator passes only the migration validator, with the runtime
// role's canonical-URL rules; serving's validator still refuses it.
func TestValidateProductionMigratorDatabaseURL(t *testing.T) {
	if err := ValidateProductionMigratorDatabaseURL(hostedMigratorURL); err != nil {
		t.Fatalf("ValidateProductionMigratorDatabaseURL(hosted migrator) = %v", err)
	}
	if ValidateProductionDatabaseURL(hostedMigratorURL) == nil {
		t.Fatal("ValidateProductionDatabaseURL accepted the migrator: serving would open it")
	}
	for name, raw := range map[string]string{
		"runtime role":          strings.Replace(hostedMigratorURL, "plainpost_node_migrator:", "plainpost_sync_node:", 1),
		"superuser":             strings.Replace(hostedMigratorURL, "plainpost_node_migrator:", "postgres:", 1),
		"no TLS verification":   strings.Replace(hostedMigratorURL, "verify-full", "require", 1),
		"another root cert":     strings.Replace(hostedMigratorURL, "/run/plainpost-public/postgres-ca.pem", "/tmp/ca.pem", 1),
		"another database":      strings.Replace(hostedMigratorURL, "/plainpost_sync_node?", "/plainpost_central?", 1),
		"restore database":      strings.Replace(hostedMigratorURL, "/plainpost_sync_node?", "/restore_"+strings.Repeat("a", 32)+"?", 1),
		"fallback hosts":        strings.Replace(hostedMigratorURL, "pg-primary.eu1.plainpost.internal:5432", "one:5432,two:5432", 1),
		"runtime user override": hostedMigratorURL + "&user=postgres",
		"fragment":              hostedMigratorURL + "#x",
	} {
		if err := ValidateProductionMigratorDatabaseURL(raw); err == nil {
			t.Errorf("ValidateProductionMigratorDatabaseURL accepted %s", name)
		} else if strings.Contains(err.Error(), "secret") {
			t.Fatalf("refusal leaks the URL: %v", err)
		}
	}
}

// A production cell's migration URL file must hold the canonical migrator
// authority, as its database URL file must hold the runtime one.
func TestLoadMultiProductionMigrationURLIsTheMigrator(t *testing.T) {
	env := multiProductionEnvironment(t)
	file := filepath.Join(env.dir, "migration-url")
	t.Setenv("PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE", file)
	if err := os.WriteFile(file, []byte(hostedMigratorURL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Load(); err != nil || cfg.MigrationDatabaseURLFile != file {
		t.Fatalf("production multi with the hosted migrator = %q, %v", cfg.MigrationDatabaseURLFile, err)
	}
	for name, raw := range map[string]string{
		"runtime role":   strings.Replace(hostedMigratorURL, "plainpost_node_migrator:", "plainpost_sync_node:", 1),
		"plaintext":      strings.Replace(hostedMigratorURL, "verify-full", "disable", 1),
		"other database": strings.Replace(hostedMigratorURL, "/plainpost_sync_node?", "/postgres?", 1),
	} {
		if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE") {
			t.Fatalf("production multi with a %s migration URL = %v, want a refusal naming the setting", name, err)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Fatalf("refusal leaks the URL: %v", err)
		}
	}
}

func TestTenantAdminClientCRLFile(t *testing.T) {
	const name = "PLAINPOST_NODE_TENANT_ADMIN_TLS_CLIENT_CRL_FILE"
	t.Run("set with the listener", func(t *testing.T) {
		tenantAdminEnvironment(t)
		// A path only: the Agent may render the file after start.
		t.Setenv(name, "/run/plainpost-admin-crl/crl.pem")
		cfg, err := Load()
		if err != nil || cfg.TenantAdmin.ClientCRLFile != "/run/plainpost-admin-crl/crl.pem" {
			t.Fatalf("Load = %q, %v", cfg.TenantAdmin.ClientCRLFile, err)
		}
	})
	t.Run("unset", func(t *testing.T) {
		tenantAdminEnvironment(t)
		cfg, err := Load()
		if err != nil || cfg.TenantAdmin.ClientCRLFile != "" {
			t.Fatalf("Load = %q, %v", cfg.TenantAdmin.ClientCRLFile, err)
		}
	})
	t.Run("relative", func(t *testing.T) {
		tenantAdminEnvironment(t)
		t.Setenv(name, "crl.pem")
		if _, err := Load(); err == nil || err.Error() != name+" must be an absolute path" {
			t.Fatalf("Load = %v", err)
		}
	})
	t.Run("without the listener", func(t *testing.T) {
		multiEnvironment(t)
		t.Setenv(name, "/run/plainpost-admin-crl/crl.pem")
		if _, err := Load(); err == nil || err.Error() != name+" requires PLAINPOST_NODE_TENANT_ADMIN_ADDR" {
			t.Fatalf("Load = %v", err)
		}
	})
}

func TestLoadMicrosoftClientSettings(t *testing.T) {
	validEnvironment(t)
	const id = "5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21"
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if clientID, loader, ok := got.MicrosoftOAuthRuntime(); ok || clientID != "" || loader != nil {
		t.Fatalf("runtime without a client = %q/%t/%t", clientID, loader != nil, ok)
	}
	t.Setenv("PLAINPOST_NODE_MICROSOFT_OAUTH_CLIENT_ID", id)
	got, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if clientID, loader, ok := got.MicrosoftOAuthRuntime(); !ok || clientID != id || loader != nil {
		t.Fatalf("public client = %q/%t/%t", clientID, loader != nil, ok)
	}
	path := t.TempDir() + "/microsoft-secret"
	if err := os.WriteFile(path, []byte("synthetic-microsoft-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_NODE_MICROSOFT_OAUTH_CLIENT_SECRET_FILE", path)
	got, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	clientID, loader, ok := got.MicrosoftOAuthRuntime()
	if !ok || clientID != id || loader == nil {
		t.Fatalf("confidential client = %q/%t/%t", clientID, loader != nil, ok)
	}
	if secret, err := loader(); err != nil || string(secret) != "synthetic-microsoft-secret" {
		t.Fatalf("loader = %v", err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err == nil {
		t.Fatal("a readable secret file loaded")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAINPOST_NODE_MICROSOFT_OAUTH_CLIENT_ID", "")
	if _, err := Load(); err == nil {
		t.Fatal("a secret without a client loaded")
	}
	t.Setenv("PLAINPOST_NODE_MICROSOFT_OAUTH_CLIENT_SECRET_FILE", "")
	for _, invalid := range []string{"not-a-uuid", "5b0e8c1a1f4e4c9e9a590d3f1f6a7b21", "{5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21}"} {
		t.Setenv("PLAINPOST_NODE_MICROSOFT_OAUTH_CLIENT_ID", invalid)
		if _, err := Load(); err == nil {
			t.Fatalf("client ID %q loaded", invalid)
		}
	}
}

// A Node that sets nothing caps nothing: self-hosting is unchanged.
func TestMailboxCapOffOnSingleMode(t *testing.T) {
	validEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.SendingLimits.MailboxesPerTenant != 0 {
		t.Fatalf("Load() = %+v, %v; want no mailbox cap", cfg.SendingLimits, err)
	}
}

// Production multi gets Q7's 10 by default, and the validator refuses a
// production multi Node without a mailbox cap.
func TestProductionMultiRequiresTheMailboxCap(t *testing.T) {
	multiProductionEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.SendingLimits.MailboxesPerTenant != 10 {
		t.Fatalf("Load() = %+v, %v; want 10 mailboxes per tenant", cfg.SendingLimits, err)
	}
	limits := SendingLimits{ScheduledSendsPerDay: 500, RecipientsPerMessage: 100}
	err = validateProductionMultiSettings(cfg.TenantAdmin, cfg.CellListener, false, false, TenantKeyDestroyerExternal, limits, cfg.TrustedEdgeCIDRs, cfg.CentralAPIURL)
	if want := "PLAINPOST_NODE_TENANCY=multi in production requires PLAINPOST_NODE_MAILBOXES_PER_TENANT"; err == nil || err.Error() != want {
		t.Fatalf("validate = %v, want %q", err, want)
	}
}
