package config

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The Unraid artifact is deliberately separate from compose.yml: it is the
// immutable release contract, not a development convenience file.
func TestUnraidComposeContract(t *testing.T) {
	repository := repositoryRoot(t)
	composePath := filepath.Join(repository, "Deploy", "sync-node", "compose.unraid.yml")
	envPath := filepath.Join(repository, "Deploy", "sync-node", "env.unraid.example")
	validatorPath := filepath.Join(repository, "Deploy", "sync-node", "scripts", "validate-unraid-bundle.sh")
	for _, path := range []string{composePath, envPath, validatorPath} {
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			t.Fatalf("required Unraid bundle asset is unavailable: %s", filepath.Base(path))
		}
	}
	composeBytes, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatal(err)
	}
	compose := string(composeBytes)
	for _, required := range []string{
		"image: postgres:18.6-alpine3.24@sha256:d3e1620b530c944afa6e887d22eb899824da68e19c52024bf98f5220c88a65b2",
		"image: ${PLAINPOST_CENTRAL_IMAGE:?set immutable Central image}",
		"image: ${PLAINPOST_NODE_IMAGE:?set immutable Sync Node image}",
		"${PLAINPOST_TAILSCALE_IPV4:?set Tailscale IPv4}:18081:8080",
		"${PLAINPOST_TAILSCALE_IPV4:?set Tailscale IPv4}:18443:8080",
		"PLAINPOST_API_PUBLIC_URL: https://${PLAINPOST_TAILSCALE_HOSTNAME:?set Tailscale MagicDNS hostname}:18081",
		"PLAINPOST_NODE_CLIENT_PUBLIC_URL: https://${PLAINPOST_TAILSCALE_HOSTNAME:?set Tailscale MagicDNS hostname}:18443",
		"PLAINPOST_NODE_CENTRAL_API_URL: ${PLAINPOST_NODE_CENTRAL_API_URL:?set the Central origin}",
		"PLAINPOST_TAILSCALE_HOSTNAME: ${PLAINPOST_TAILSCALE_HOSTNAME:?set Tailscale MagicDNS hostname}",
		"postgres-internal:", "internal: true", "app-egress:",
		"user: \"70:70\"", "user: \"65532:65532\"", "read_only: true",
		"no-new-privileges:true", "cap_drop:", "- ALL", "pids_limit:", "mem_limit:", "cpus:",
		"max-size: \"10m\"", "max-file: \"3\"", "create_host_path: false",
		"/run/plainpost-public/postgres-ca.pem", "sslmode=verify-full", "condition: service_healthy",
		"healthcheck", "plainpost-sync-node", "healthcheck",
		"target: /var/lib/postgresql",
		"entrypoint: [\"/docker-entrypoint-initdb.d/plainpost-postgresql-18-guard\"]", "plainpost-postgresql-18-guard",
	} {
		if !strings.Contains(compose, required) {
			t.Fatalf("Unraid Compose contract lacks %q", required)
		}
	}
	if strings.Contains(compose, "target: /var/lib/postgresql/data") {
		t.Fatal("Unraid PostgreSQL data must be mounted at the parent data root")
	}
	for _, forbidden := range []string{
		"build:", ":latest", "/mnt/user", "privileged:", "network_mode: host", "pid: host",
		"docker.sock", "POSTGRES_PASSWORD=", "PLAINPOST_DATABASE_URL=", "PLAINPOST_NODE_DATABASE_URL=",
		"0.0.0.0:18081", "0.0.0.0:18443", "- 5432:5432", "- 8081:", "- 9090:",
	} {
		if strings.Contains(compose, forbidden) {
			t.Fatalf("Unraid Compose contract contains forbidden %q", forbidden)
		}
	}
	if strings.Contains(compose, "${PLAINPOST_TAILSCALE_IPV4:-") || strings.Contains(compose, "${PLAINPOST_TAILSCALE_HOSTNAME:-") {
		t.Fatal("Unraid Compose gives identity inputs an unsafe default")
	}
	for _, required := range []string{"PLAINPOST_TAILSCALE_IPV4=", "PLAINPOST_TAILSCALE_HOSTNAME=", "PLAINPOST_CENTRAL_IMAGE=", "PLAINPOST_NODE_IMAGE="} {
		envBytes, readErr := os.ReadFile(envPath)
		if readErr != nil || !strings.Contains(string(envBytes), required) {
			t.Fatalf("non-secret environment example lacks %q", required)
		}
	}
}

func TestUnraidComposePublishesOnlyApprovedTLSOrigins(t *testing.T) {
	repository := repositoryRoot(t)
	rendered := renderUnraidComposeJSON(
		t,
		filepath.Join(repository, "Deploy", "sync-node", "env.unraid.example"),
		filepath.Join(repository, "Deploy", "sync-node", "compose.unraid.yml"),
	)
	assertPublishedPorts(t, rendered.Services["central"].Ports, map[unraidPublishedPort]int{
		{HostIP: "100.101.102.103", Target: 8080, Published: "18081", Protocol: "tcp", Mode: "ingress"}: 1,
		{HostIP: "127.0.0.1", Target: 8080, Published: "18081", Protocol: "tcp", Mode: "ingress"}:       1,
	})
	assertPublishedPorts(t, rendered.Services["sync-node"].Ports, map[unraidPublishedPort]int{
		{HostIP: "100.101.102.103", Target: 8080, Published: "18443", Protocol: "tcp", Mode: "ingress"}: 1,
	})
}

func TestUnraidComposeMountsBootstrapVerifierAndUsesMagicDNSThenAFallback(t *testing.T) {
	repository := repositoryRoot(t)
	rendered := renderUnraidComposeJSON(
		t,
		filepath.Join(repository, "Deploy", "sync-node", "env.unraid.example"),
		filepath.Join(repository, "Deploy", "sync-node", "compose.unraid.yml"),
	)
	node := rendered.Services["sync-node"]
	const verifierTarget = "/run/secrets/node-bootstrap-verifier.json"
	if got := node.Environment["PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE"]; got != verifierTarget {
		t.Fatalf("bootstrap verifier path = %q, want %q", got, verifierTarget)
	}
	var verifierMounts []unraidVolume
	for _, volume := range node.Volumes {
		if volume.Target == verifierTarget {
			verifierMounts = append(verifierMounts, volume)
		}
	}
	if len(verifierMounts) != 1 || verifierMounts[0].Source != "/mnt/cache/appdata/plainpost-secrets/node-bootstrap-verifier.json" || !verifierMounts[0].ReadOnly || verifierMounts[0].Bind.CreateHostPath {
		t.Fatalf("bootstrap verifier mounts = %#v, want one read-only exact-leaf bind with host creation disabled", verifierMounts)
	}
	// MagicDNS first for the tailnet's names, then the host's resolver for public names
	// (mail providers, Google), which MagicDNS can't answer on a host without Tailscale DNS.
	if !sameStrings(node.DNS, []string{"100.100.100.100", "192.0.2.53"}) {
		t.Fatalf("Sync Node DNS = %#v, want MagicDNS then the example fallback resolver", node.DNS)
	}
	for _, name := range []string{"postgres", "central"} {
		if len(rendered.Services[name].DNS) != 0 {
			t.Fatalf("%s DNS = %#v, want no service override", name, rendered.Services[name].DNS)
		}
	}
	composeBytes, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "compose.unraid.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"PLAINPOST_NODE_BOOTSTRAP_CAPABILITY:", "PLAINPOST_NODE_BOOTSTRAP_VERIFIER:"} {
		if strings.Contains(string(composeBytes), forbidden) {
			t.Fatalf("Unraid Compose contains raw bootstrap input %q", forbidden)
		}
	}
	envBytes, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "env.unraid.example"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"PLAINPOST_NODE_BOOTSTRAP_CAPABILITY", "PLAINPOST_NODE_BOOTSTRAP_VERIFIER", "PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE"} {
		if got := activeExampleAssignments(string(envBytes), key); len(got) != 0 {
			t.Fatalf("environment example assigns bootstrap input %s = %#v", key, got)
		}
	}
}

func TestUnraidExampleAccountAudiencesMatchShippingApplicationAliases(t *testing.T) {
	repository := repositoryRoot(t)
	envBytes, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "env.unraid.example"))
	if err != nil {
		t.Fatal(err)
	}
	env := string(envBytes)
	want := map[string]string{
		"PLAINPOST_ACCOUNT_APPLE_MACOS_AUDIENCE":  "com.marynavdovenko.Plainpost",
		"PLAINPOST_ACCOUNT_APPLE_IOS_AUDIENCE":    "com.marynavdovenko.Plainpost.iOS",
		"PLAINPOST_ACCOUNT_APPLE_IPADOS_AUDIENCE": "com.marynavdovenko.Plainpost.iOS",
	}
	for key, value := range want {
		if got := activeExampleAssignments(env, key); len(got) != 1 || got[0] != value {
			t.Fatalf("%s assignments = %#v, want exactly one %q", key, got, value)
		}
	}
}

func TestActiveExampleAssignmentsRejectDuplicateActiveKeys(t *testing.T) {
	contents := "# KEY=commented\nKEY=first\nKEY=second\n"
	if got := activeExampleAssignments(contents, "KEY"); len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Fatalf("active assignment parser = %#v, want both active values", got)
	}
}

func activeExampleAssignments(contents, key string) []string {
	prefix := key + "="
	var values []string
	for _, line := range strings.Split(contents, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || !strings.HasPrefix(line, prefix) {
			continue
		}
		values = append(values, strings.TrimSpace(strings.TrimPrefix(line, prefix)))
	}
	return values
}

func TestRenderedUnraidComposeHasHardenedTmpfs(t *testing.T) {
	rendered := renderUnraidComposeJSON(t, filepath.Join(repositoryRoot(t), "Deploy", "sync-node", "env.unraid.example"), filepath.Join(repositoryRoot(t), "Deploy", "sync-node", "compose.unraid.yml"))
	for _, name := range []string{"central", "sync-node"} {
		if got := rendered.Services[name].Platform; got != "linux/amd64" {
			t.Fatalf("%s platform = %q, want linux/amd64", name, got)
		}
		if got, want := rendered.Services[name].Tmpfs, []string{"/tmp:rw,noexec,nosuid,size=16m"}; !sameStrings(got, want) {
			t.Fatalf("%s tmpfs = %#v, want %#v", name, got, want)
		}
	}
	if got := rendered.Services["postgres"].Platform; got != "linux/amd64" {
		t.Fatalf("postgres platform = %q, want linux/amd64", got)
	}
	if got, want := rendered.Services["postgres"].Tmpfs, []string{"/tmp:rw,noexec,nosuid,size=16m", "/var/run/postgresql:rw,noexec,nosuid,size=8m"}; !sameStrings(got, want) {
		t.Fatalf("postgres tmpfs = %#v, want %#v", got, want)
	}
}

func TestUnraidBundleValidatorRejectsRenderedRegressions(t *testing.T) {
	repository := repositoryRoot(t)
	validator := filepath.Join(repository, "Deploy", "sync-node", "scripts", "validate-unraid-bundle.sh")
	envFile := filepath.Join(repository, "Deploy", "sync-node", "env.unraid.example")
	composeFile := filepath.Join(repository, "Deploy", "sync-node", "compose.unraid.yml")
	if output, err := runUnraidValidator(t, validator, envFile, composeFile); err != nil {
		t.Fatalf("validator rejected the checked-in rendered bundle: %v: %s", err, output)
	}
	centralPorts := "    ports:\n      - \"${PLAINPOST_TAILSCALE_IPV4:?set Tailscale IPv4}:18081:8080\"\n      - \"127.0.0.1:18081:8080\""
	t.Run("Central binding order is irrelevant", func(t *testing.T) {
		reordered := writeMutatedUnraidCompose(t, composeFile, centralPorts, "    ports:\n      - \"127.0.0.1:18081:8080\"\n      - \"${PLAINPOST_TAILSCALE_IPV4:?set Tailscale IPv4}:18081:8080\"")
		if output, err := runUnraidValidator(t, validator, envFile, reordered); err != nil {
			t.Fatalf("validator rejected reordered approved Central bindings: %v: %s", err, output)
		}
	})
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{name: "mutable application image", env: []string{"PLAINPOST_CENTRAL_IMAGE=registry.invalid/plainpost-central:latest"}},
		{name: "tagged application digest", env: []string{"PLAINPOST_CENTRAL_IMAGE=registry.invalid/plainpost-central:latest@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
		{name: "FUSE secret root", env: []string{"PLAINPOST_SECRET_ROOT=/mnt/user/appdata/plainpost-secrets"}},
		{name: "overlapping backup root", env: []string{"PLAINPOST_BACKUP_ROOT=/mnt/cache/appdata/plainpost-node"}},
		{name: "LAN publication", env: []string{"PLAINPOST_TAILSCALE_IPV4=192.168.1.2"}},
		{name: "invalid MagicDNS hostname", env: []string{"PLAINPOST_TAILSCALE_HOSTNAME=plainpost-unraid.example.test"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if output, err := runUnraidValidator(t, validator, envFile, composeFile, tc.env...); err == nil {
				t.Fatalf("validator accepted rendered regression: %s", output)
			}
		})
	}
	for _, tc := range []struct {
		name, old, replacement string
	}{
		{name: "extra wildcard Central binding", old: centralPorts, replacement: centralPorts + "\n      - \"0.0.0.0:18081:8080\""},
		{name: "extra LAN Central binding", old: centralPorts, replacement: centralPorts + "\n      - \"192.168.1.2:18081:8080\""},
		{name: "unexpected Central loopback port", old: centralPorts, replacement: centralPorts + "\n      - \"127.0.0.1:18082:8080\""},
		{name: "missing Central loopback binding", old: "\n      - \"127.0.0.1:18081:8080\"", replacement: ""},
		{name: "extra Node loopback binding", old: "    ports: [\"${PLAINPOST_TAILSCALE_IPV4:?set Tailscale IPv4}:18443:8080\"]", replacement: "    ports:\n      - \"${PLAINPOST_TAILSCALE_IPV4:?set Tailscale IPv4}:18443:8080\"\n      - \"127.0.0.1:18443:8080\""},
		{name: "split tmpfs options", old: "tmpfs: [\"/tmp:rw,noexec,nosuid,size=16m\"]", replacement: "tmpfs: [/tmp:rw,noexec,nosuid,size=16m]"},
		{name: "non AMD64 platform", old: "platform: linux/amd64", replacement: "platform: linux/arm64"},
		{name: "privileged service", old: "restart: unless-stopped", replacement: "restart: unless-stopped\n    privileged: true"},
		{name: "server build", old: "image: ${PLAINPOST_CENTRAL_IMAGE:?set immutable Central image}", replacement: "image: ${PLAINPOST_CENTRAL_IMAGE:?set immutable Central image}\n    build: ."},
		{name: "extra capability", old: "cap_drop:\n      - ALL", replacement: "cap_add: [NET_ADMIN]\n    cap_drop:\n      - ALL"},
		{name: "writable secret bind", old: "target: /run/secrets/postgres-superuser-password\n        read_only: true", replacement: "target: /run/secrets/postgres-superuser-password\n        read_only: false"},
		{name: "raw database URL", old: "PLAINPOST_ENV: production", replacement: "PLAINPOST_ENV: production\n      PLAINPOST_DATABASE_URL: postgresql://plainpost_central@postgres/plainpost_central"},
		{name: "fake healthcheck", old: "[\"CMD\", \"/plainpost-api\", \"healthcheck\"]", replacement: "[\"CMD\", \"/bin/true\"]"},
		{name: "unsafe identity default", old: "${PLAINPOST_TAILSCALE_IPV4:?set Tailscale IPv4}", replacement: "${PLAINPOST_TAILSCALE_IPV4:-100.101.102.103}"},
		{name: "secret label", old: "restart: unless-stopped", replacement: "restart: unless-stopped\n    labels: {token: synthetic-secret}"},
		{name: "application command secret", old: "restart: unless-stopped", replacement: "restart: unless-stopped\n    command: [\"--token=synthetic-secret\"]"},
		{name: "extra token environment", old: "PLAINPOST_ENV: production", replacement: "PLAINPOST_ENV: production\n      PLAINPOST_TOKEN: synthetic-secret"},
		{name: "Docker socket bind", old: "volumes: &central-volumes", replacement: "volumes: &central-volumes\n      - type: bind\n        source: /var/run/docker.sock\n        target: /var/run/docker.sock\n        read_only: true\n        bind: {create_host_path: false}"},
		{name: "Postgres data bind creates its host path", old: "target: /var/lib/postgresql\n        bind: {create_host_path: false}", replacement: "target: /var/lib/postgresql\n        bind: {create_host_path: true}"},
		{name: "Postgres data bind without bind options", old: "target: /var/lib/postgresql\n        bind: {create_host_path: false}", replacement: "target: /var/lib/postgresql"},
		{name: "Postgres data bind without an explicit create_host_path", old: "target: /var/lib/postgresql\n        bind: {create_host_path: false}", replacement: "target: /var/lib/postgresql\n        bind: {propagation: rprivate}"},
		{name: "Postgres interpolated host path creation", old: "target: /var/lib/postgresql\n        bind: {create_host_path: false}", replacement: "target: /var/lib/postgresql\n        bind: {create_host_path: '${UNRAID_TEST_CREATE_HOST_PATH:-true}'}"},
		{name: "Central empty bind hidden by a comment", old: "target: /run/secrets/central-database-url\n        read_only: true\n        bind: {create_host_path: false}", replacement: "target: /run/secrets/central-database-url\n        read_only: true\n        bind: {} # bind: {create_host_path: false}"},
		{name: "Postgres short syntax bind", old: "- type: bind\n        source: ${PLAINPOST_POSTGRES_DATA_ROOT:?set physical-cache PostgreSQL data root}\n        target: /var/lib/postgresql\n        bind: {create_host_path: false}", replacement: "- ${PLAINPOST_POSTGRES_DATA_ROOT:?set physical-cache PostgreSQL data root}:/var/lib/postgresql"},
		{name: "Postgres empty bind hidden by a comment", old: "target: /var/lib/postgresql\n        bind: {create_host_path: false}", replacement: "target: /var/lib/postgresql\n        bind: {} # bind: {create_host_path: false}"},
		{name: "Postgres flow bind without explicit no-create", old: "- type: bind\n        source: ${PLAINPOST_POSTGRES_DATA_ROOT:?set physical-cache PostgreSQL data root}\n        target: /var/lib/postgresql\n        bind: {create_host_path: false}", replacement: "- {type: bind, source: '${PLAINPOST_POSTGRES_DATA_ROOT:?set physical-cache PostgreSQL data root}', target: /var/lib/postgresql, bind: {}}"},
		{name: "missing required bind", old: "target: /run/secrets/central-database-url", replacement: "target: /run/secrets/not-central-database-url"},
		{name: "wrong Central database file", old: "PLAINPOST_DATABASE_URL_FILE: /run/secrets/central-database-url", replacement: "PLAINPOST_DATABASE_URL_FILE: /run/secrets/not-central-database-url"},
		{name: "wrong Node master-key file", old: "PLAINPOST_NODE_MASTER_KEY_FILE: /run/secrets/node-master-key", replacement: "PLAINPOST_NODE_MASTER_KEY_FILE: /run/secrets/not-node-master-key"},
		{name: "mismatched account root ID", old: "PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID: ${PLAINPOST_ACCOUNT_OFFLINE_ROOT_KEY_ID:?set account root key ID}", replacement: "PLAINPOST_NODE_ACCOUNT_OFFLINE_ROOT_KEY_ID: wrong-account-root"},
		{name: "removed Node Central audience", old: "PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE: /run/secrets/node-bootstrap-verifier.json", replacement: "PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE: /run/secrets/node-bootstrap-verifier.json\n      PLAINPOST_NODE_CENTRAL_AUDIENCE: plainpost-central"},
		{name: "removed Node session manifest", old: "PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE: /run/secrets/node-bootstrap-verifier.json", replacement: "PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE: /run/secrets/node-bootstrap-verifier.json\n      PLAINPOST_NODE_SESSION_MANIFEST_FILE: /run/plainpost-public/session-manifest.json"},
		{name: "Node waits for Central", old: "depends_on: {postgres: {condition: service_healthy}}\n    ports: [\"${PLAINPOST_TAILSCALE_IPV4:?set Tailscale IPv4}:18443:8080\"]", replacement: "depends_on: {postgres: {condition: service_healthy}, central: {condition: service_healthy}}\n    ports: [\"${PLAINPOST_TAILSCALE_IPV4:?set Tailscale IPv4}:18443:8080\"]"},
		{name: "disabled required feature", old: "PLAINPOST_CENTRAL_LINKS: enabled", replacement: "PLAINPOST_CENTRAL_LINKS: disabled"},
		{name: "retired Central deletion journal", old: "PLAINPOST_ENV: production", replacement: "PLAINPOST_ENV: production\n      PLAINPOST_DELETION_JOURNAL_DATABASE_URL_FILE: /run/secrets/central-database-url"},
		{name: "retired Central account bootstrap", old: "PLAINPOST_CENTRAL_LINKS: enabled", replacement: "PLAINPOST_ACCOUNT_BOOTSTRAP: enabled"},
		{name: "Central development environment", old: "PLAINPOST_ENV: production", replacement: "PLAINPOST_ENV: development"},
		{name: "PostgreSQL trust authentication", old: "POSTGRES_INITDB_ARGS: --auth-host=scram-sha-256", replacement: "POSTGRES_INITDB_ARGS: --auth-host=trust"},
		{name: "missing fresh-major guard", old: "entrypoint: [\"/docker-entrypoint-initdb.d/plainpost-postgresql-18-guard\"]", replacement: "entrypoint: [\"docker-entrypoint.sh\"]"},
		{name: "missing shared guard asset", old: "plainpost-postgresql-18-guard", replacement: "plainpost-postgresql-18-guard-missing"},
		{name: "wrong Node data directory", old: "PLAINPOST_NODE_DATA_DIR: /var/lib/plainpost", replacement: "PLAINPOST_NODE_DATA_DIR: /tmp/plainpost"},
		{name: "Central origin with a trailing slash", old: "PLAINPOST_NODE_CENTRAL_API_URL: ${PLAINPOST_NODE_CENTRAL_API_URL:?set the Central origin}", replacement: "PLAINPOST_NODE_CENTRAL_API_URL: https://plainpost-api.olhapi.com/"},
		{name: "Central origin with an uppercase host", old: "PLAINPOST_NODE_CENTRAL_API_URL: ${PLAINPOST_NODE_CENTRAL_API_URL:?set the Central origin}", replacement: "PLAINPOST_NODE_CENTRAL_API_URL: https://Plainpost-API.olhapi.com"},
		{name: "Central origin with an explicit 443", old: "PLAINPOST_NODE_CENTRAL_API_URL: ${PLAINPOST_NODE_CENTRAL_API_URL:?set the Central origin}", replacement: "PLAINPOST_NODE_CENTRAL_API_URL: https://plainpost-api.olhapi.com:443"},
		{name: "Central origin with a path", old: "PLAINPOST_NODE_CENTRAL_API_URL: ${PLAINPOST_NODE_CENTRAL_API_URL:?set the Central origin}", replacement: "PLAINPOST_NODE_CENTRAL_API_URL: https://plainpost-api.olhapi.com/v1"},
		{name: "Central origin over http", old: "PLAINPOST_NODE_CENTRAL_API_URL: ${PLAINPOST_NODE_CENTRAL_API_URL:?set the Central origin}", replacement: "PLAINPOST_NODE_CENTRAL_API_URL: http://plainpost-api.olhapi.com"},
		{name: "Central origin with userinfo", old: "PLAINPOST_NODE_CENTRAL_API_URL: ${PLAINPOST_NODE_CENTRAL_API_URL:?set the Central origin}", replacement: "PLAINPOST_NODE_CENTRAL_API_URL: https://user@plainpost-api.olhapi.com"},
		{name: "tailnet Central origin instead of the public one", old: "PLAINPOST_NODE_CENTRAL_API_URL: ${PLAINPOST_NODE_CENTRAL_API_URL:?set the Central origin}", replacement: "PLAINPOST_NODE_CENTRAL_API_URL: https://${PLAINPOST_TAILSCALE_HOSTNAME:?set Tailscale MagicDNS hostname}:18081"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated := writeMutatedUnraidCompose(t, composeFile, tc.old, tc.replacement)
			if output, err := runUnraidValidator(t, validator, envFile, mutated); err == nil {
				t.Fatalf("validator accepted rendered regression: %s", output)
			}
		})
	}
	t.Run("unused secret environment file entry", func(t *testing.T) {
		mutatedEnv := writeMutatedUnraidEnv(t, envFile, "PLAINPOST_NODE_MASTER_KEY_VERSION=1", "PLAINPOST_NODE_MASTER_KEY_VERSION=1\nPLAINPOST_UNUSED_SECRET=synthetic-secret")
		if output, err := runUnraidValidator(t, validator, mutatedEnv, composeFile); err == nil {
			t.Fatalf("validator accepted unused secret environment entry: %s", output)
		}
	})
	t.Run("non-canonical Central origin in the environment file", func(t *testing.T) {
		mutatedEnv := writeMutatedUnraidEnv(t, envFile, "PLAINPOST_NODE_CENTRAL_API_URL=https://plainpost-api.olhapi.com", "PLAINPOST_NODE_CENTRAL_API_URL=https://plainpost-api.olhapi.com/")
		if output, err := runUnraidValidator(t, validator, mutatedEnv, composeFile); err == nil {
			t.Fatalf("validator accepted a non-canonical Central origin: %s", output)
		}
	})
	t.Run("another canonical Central origin in the environment file", func(t *testing.T) {
		mutatedEnv := writeMutatedUnraidEnv(t, envFile, "PLAINPOST_NODE_CENTRAL_API_URL=https://plainpost-api.olhapi.com", "PLAINPOST_NODE_CENTRAL_API_URL=https://api.plainpost.dev")
		if output, err := runUnraidValidator(t, validator, mutatedEnv, composeFile); err != nil {
			t.Fatalf("validator refused another canonical Central origin: %v: %s", err, output)
		}
	})
}

func TestUnraidBundleValidatorRejectsDuplicateRenderedCentralBinding(t *testing.T) {
	repository := repositoryRoot(t)
	composeFile := filepath.Join(repository, "Deploy", "sync-node", "compose.unraid.yml")
	envFile := filepath.Join(repository, "Deploy", "sync-node", "env.unraid.example")
	command := exec.Command("docker", "compose", "--env-file", envFile, "-f", composeFile, "config", "--format", "json")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("render Unraid Compose JSON: %v: %s", err, output)
	}
	var document map[string]any
	if err := json.Unmarshal(output, &document); err != nil {
		t.Fatal(err)
	}
	services, ok := document["services"].(map[string]any)
	if !ok {
		t.Fatal("rendered Compose services are unavailable")
	}
	central, ok := services["central"].(map[string]any)
	if !ok {
		t.Fatal("rendered Central service is unavailable")
	}
	ports, ok := central["ports"].([]any)
	if !ok || len(ports) != 2 {
		t.Fatalf("rendered Central ports = %#v, want two approved bindings", central["ports"])
	}
	central["ports"] = append(ports, ports[1])
	mutated, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	renderedPath := filepath.Join(t.TempDir(), "rendered.json")
	if err := os.WriteFile(renderedPath, mutated, 0o600); err != nil {
		t.Fatal(err)
	}
	validator := filepath.Join(repository, "Deploy", "sync-node", "scripts", "validate_unraid_bundle.py")
	if output, err := exec.Command("python3", validator, renderedPath, composeFile, envFile, "0").CombinedOutput(); err == nil {
		t.Fatalf("validator accepted a duplicate rendered Central binding: %s", output)
	}
}

func TestUnraidBundleValidatorAllowsOnlyExplicitNativeTLSFixtureRoots(t *testing.T) {
	repository := repositoryRoot(t)
	validator := filepath.Join(repository, "Deploy", "sync-node", "scripts", "validate-unraid-bundle.sh")
	envFile := filepath.Join(repository, "Deploy", "sync-node", "env.unraid.example")
	composeFile := filepath.Join(repository, "Deploy", "sync-node", "compose.unraid.yml")
	document, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	fixtureRoot := "/private/tmp/plainpost-native-tls-fixture-contract"
	fixtureEnv := filepath.Join(t.TempDir(), "fixture.env")
	fixtureDocument := strings.NewReplacer(
		"/mnt/cache/appdata/plainpost-sync-node", fixtureRoot+"/bundle",
		"/mnt/cache/appdata/plainpost-secrets", fixtureRoot+"/secrets",
		"/mnt/cache/appdata/plainpost-public", fixtureRoot+"/public",
		"/mnt/cache/appdata/plainpost-postgres", fixtureRoot+"/postgres-data",
		"/mnt/cache/appdata/plainpost-node", fixtureRoot+"/node-data",
		"/mnt/cache/appdata/plainpost-attachments", fixtureRoot+"/node-attachments",
		"/mnt/cache/appdata/plainpost-backups", fixtureRoot+"/backups",
		"/mnt/cache/appdata/plainpost-receipts", fixtureRoot+"/receipts",
	).Replace(string(document))
	if err := os.WriteFile(fixtureEnv, []byte(fixtureDocument), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := runUnraidValidator(t, validator, fixtureEnv, composeFile); err == nil {
		t.Fatalf("production validator accepted private temporary roots: %s", output)
	}
	if output, err := runUnraidValidatorArguments(t, validator, "--native-tls-fixture", fixtureEnv, composeFile); err != nil {
		t.Fatalf("explicit native TLS fixture validator rejected bounded private roots: %v: %s", err, output)
	}
}

func TestNativeTLSSmokeOwnerRejectsMissingReleaseBeforeDockerMutation(t *testing.T) {
	repository := repositoryRoot(t)
	owner := filepath.Join(repository, "Deploy", "sync-node", "scripts", "exercise-unraid-native-tls.sh")
	command := exec.Command("bash", owner, filepath.Join(t.TempDir(), "missing-release"))
	command.Env = append(os.Environ(), "PLAINPOST_NATIVE_TLS_TAILSCALE_IPV4=100.101.102.103", "PLAINPOST_NATIVE_TLS_TAILSCALE_HOSTNAME=plainpost-unraid.tail1234.ts.net")
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "release artifacts are unavailable") {
		t.Fatalf("native TLS smoke owner did not fail closed before Docker mutation: %v: %s", err, output)
	}
}

func TestNativeTLSOwnerBindsSuppliedImagesToVerifiedReleaseManifest(t *testing.T) {
	repository := repositoryRoot(t)
	binder := filepath.Join(repository, "Deploy", "sync-node", "scripts", "validate-native-tls-images.sh")
	manifest := filepath.Join(t.TempDir(), "release-manifest.json")
	if err := os.WriteFile(manifest, []byte(`{"images":{"api":{"runnable_manifest_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"sync_node":{"runnable_manifest_sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{name: "exact immutable manifest references", args: []string{manifest, "registry.invalid/central@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "registry.invalid/node@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}, want: true},
		{name: "Central mismatch", args: []string{manifest, "registry.invalid/central@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", "registry.invalid/node@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}},
		{name: "malformed reference", args: []string{manifest, "registry.invalid/central:latest", "registry.invalid/node@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}},
		{name: "missing Node reference", args: []string{manifest, "registry.invalid/central@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ""}},
		{name: "extra argument", args: []string{manifest, "registry.invalid/central@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "registry.invalid/node@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "unexpected"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := exec.Command("bash", append([]string{binder}, tc.args...)...).CombinedOutput()
			if (err == nil) != tc.want {
				t.Fatalf("release image binding accepted=%t, want %t: %s", err == nil, tc.want, output)
			}
		})
	}
	for name, document := range map[string]string{
		"missing manifest image":    `{"images":{"api":{"runnable_manifest_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}`,
		"malformed manifest digest": `{"images":{"api":{"runnable_manifest_sha256":"not-a-digest"},"sync_node":{"runnable_manifest_sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			badManifest := filepath.Join(t.TempDir(), "release-manifest.json")
			if err := os.WriteFile(badManifest, []byte(document), 0o600); err != nil {
				t.Fatal(err)
			}
			output, err := exec.Command("bash", binder, badManifest, "registry.invalid/central@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "registry.invalid/node@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb").CombinedOutput()
			if err == nil {
				t.Fatalf("release image binding accepted invalid manifest: %s", output)
			}
		})
	}
}

func TestNativeTLSOwnerRetainsItsOperationalSafetyContract(t *testing.T) {
	repository := repositoryRoot(t)
	owner, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "exercise-unraid-native-tls.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(owner)
	for _, required := range []string{
		"validate-native-tls-images.sh", "validate-unraid-bundle.sh", "--native-tls-fixture", "load-oci-archive-to-local-registry.sh", "workspace=$(mktemp -d \"/private/tmp/plainpost-native-tls.XXXXXX\")", "docker compose --project-name \"$project\"", "up --detach --wait", "--pull never", "down --volumes --remove-orphans", "--entrypoint /usr/bin/curl", "--tlsv1.3", "--cacert", "--connect-to", "${project}_postgres-internal", "quay.io/skopeo/stable@sha256:9fb5c292a0a96ebf9c52076a64e33def0964258ba8e5903aea449e74a27f9914", "100.64.0.0/10", "/private/tmp/plainpost-native-tls-fixture-",
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("native TLS owner lacks operational contract %q", required)
		}
	}
	if strings.Contains(text, "$tls_probe_image\" /usr/bin/curl") {
		t.Fatal("native TLS probe passes the executable token again after --entrypoint; curl would treat it as its first URL")
	}
	if strings.Contains(text, "TMPDIR") {
		t.Fatal("native TLS owner may not place the loader workspace outside its /private/tmp contract")
	}
	if strings.Contains(text, "InsecureSkipVerify") || strings.Contains(text, "api.plainpost.dev") {
		t.Fatal("native TLS owner permits an insecure TLS or public Central authority escape")
	}
	if strings.Contains(text, "docker image load") {
		t.Fatal("native TLS owner feeds an OCI archive to Docker's incompatible image-load format")
	}
	loader, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "load-oci-archive-to-local-registry.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		"docker.io/library/registry:3@sha256:1be55279f18a2fe1a74edf2664cac61c1bea305b7b4642dab412e7affdcb3e33",
		"quay.io/skopeo/stable@sha256:9fb5c292a0a96ebf9c52076a64e33def0964258ba8e5903aea449e74a27f9914",
		"--override-os linux", "--override-arch amd64", "127.0.0.1::5000", "sed -E -n 's#^127\\.0\\.0\\.1:([0-9]+)$#\\1#p'", "Docker-Content-Digest", "docker pull", "central_local_image=127.0.0.1:$registry_port/plainpost-central@sha256:$api_digest", "node_local_image=127.0.0.1:$registry_port/plainpost-sync-node@sha256:$node_digest", "docker image rm --force \"$central_local_image\"", "docker image rm --force \"$node_local_image\"", "--network", "docker rm --force --volumes", "cleanup",
	} {
		if !strings.Contains(string(loader), required) {
			t.Fatalf("OCI loader lacks immutable local-registry contract %q", required)
		}
	}
	if strings.Contains(string(loader), ":latest") || strings.Contains(string(loader), "--tls-verify=false") && !strings.Contains(string(loader), "--dest-tls-verify=false") {
		t.Fatal("OCI loader has a mutable helper image or an unscoped TLS escape")
	}
	for _, required := range []string{
		`if [[ -f $workspace/oci-registry.env ]]; then`,
		`loader_central_image=$(awk -F= '$1 == "PLAINPOST_NATIVE_TLS_CENTRAL_LOCAL_IMAGE"`,
		`loader_node_image=$(awk -F= '$1 == "PLAINPOST_NATIVE_TLS_NODE_LOCAL_IMAGE"`,
		`loader_container=$(awk -F= '$1 == "PLAINPOST_NATIVE_TLS_REGISTRY_CONTAINER"`,
		`loader_network=$(awk -F= '$1 == "PLAINPOST_NATIVE_TLS_REGISTRY_NETWORK"`,
		`docker image rm --force "$image"`,
		`docker rm --force --volumes "$loader_container"`,
		`docker network rm "$loader_network"`,
		`find "$workspace" -depth -delete`,
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("native TLS cleanup lacks exact loader-owned target %q", required)
		}
	}
	cleanupOrder := []string{
		`loader_central_image=$(awk`,
		`loader_node_image=$(awk`,
		`loader_container=$(awk`,
		`loader_network=$(awk`,
		`for image in "$loader_central_image" "$loader_node_image"`,
		`docker rm --force --volumes "$loader_container"`,
		`docker network rm "$loader_network"`,
		`find "$workspace" -depth -delete`,
	}
	lastIndex := -1
	for _, marker := range cleanupOrder {
		index := strings.Index(text, marker)
		if index <= lastIndex {
			t.Fatalf("native TLS cleanup ordering is not loader-state-first for %q", marker)
		}
		lastIndex = index
	}
	for _, required := range []string{
		"docker image rm --force \"$PLAINPOST_NATIVE_TLS_CENTRAL_LOCAL_IMAGE\"",
		"docker image rm --force \"$PLAINPOST_NATIVE_TLS_NODE_LOCAL_IMAGE\"",
		"docker rm --force --volumes \"$PLAINPOST_NATIVE_TLS_REGISTRY_CONTAINER\"",
		"docker image prune",
		"docker system prune",
		"rm -rf -- \"$workspace\"",
	} {
		if strings.Contains(text, required) {
			t.Fatalf("native TLS cleanup uses stale or broad target %q", required)
		}
	}
}

type unraidComposeRender struct {
	Services map[string]struct {
		Platform    string                `json:"platform"`
		Tmpfs       []string              `json:"tmpfs"`
		Ports       []unraidPublishedPort `json:"ports"`
		DNS         []string              `json:"dns"`
		Environment map[string]string     `json:"environment"`
		Volumes     []unraidVolume        `json:"volumes"`
	} `json:"services"`
}

type unraidVolume struct {
	Type     string `json:"type"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
	Bind     struct {
		CreateHostPath bool `json:"create_host_path"`
	} `json:"bind"`
}

type unraidPublishedPort struct {
	HostIP    string `json:"host_ip"`
	Target    int    `json:"target"`
	Published string `json:"published"`
	Protocol  string `json:"protocol"`
	Mode      string `json:"mode"`
}

func assertPublishedPorts(t *testing.T, got []unraidPublishedPort, want map[unraidPublishedPort]int) {
	t.Helper()
	counts := make(map[unraidPublishedPort]int, len(got))
	for _, port := range got {
		counts[port]++
	}
	if len(got) != len(want) || len(counts) != len(want) {
		t.Fatalf("published ports = %#v, want %#v", got, want)
	}
	for port, count := range want {
		if counts[port] != count {
			t.Fatalf("published ports = %#v, want %#v", got, want)
		}
	}
}

func writeMutatedUnraidCompose(t *testing.T, source, old, replacement string) string {
	t.Helper()
	contents, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(contents), old, replacement, 1)
	if updated == string(contents) {
		t.Fatalf("Compose mutation source %q was not found", old)
	}
	path := filepath.Join(t.TempDir(), "compose.unraid.yml")
	if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeMutatedUnraidEnv(t *testing.T, source, old, replacement string) string {
	t.Helper()
	contents, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(contents), old, replacement, 1)
	if updated == string(contents) {
		t.Fatalf("environment mutation source %q was not found", old)
	}
	path := filepath.Join(t.TempDir(), "env.unraid.example")
	if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func renderUnraidComposeJSON(t *testing.T, envFile, composeFile string) unraidComposeRender {
	t.Helper()
	command := exec.Command("docker", "compose", "--env-file", envFile, "-f", composeFile, "config", "--format", "json")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("render Unraid Compose JSON: %v: %s", err, output)
	}
	var rendered unraidComposeRender
	if err := json.Unmarshal(output, &rendered); err != nil {
		t.Fatalf("parse rendered Unraid Compose JSON: %v", err)
	}
	return rendered
}

func runUnraidValidator(t *testing.T, validator, envFile, composeFile string, environment ...string) (string, error) {
	t.Helper()
	command := exec.Command("bash", validator, envFile, composeFile)
	command.Env = append(os.Environ(), environment...)
	output, err := command.CombinedOutput()
	return string(output), err
}

func runUnraidValidatorArguments(t *testing.T, validator string, arguments ...string) (string, error) {
	t.Helper()
	command := exec.Command("bash", append([]string{validator}, arguments...)...)
	output, err := command.CombinedOutput()
	return string(output), err
}

func sameStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}

// The Google Calendar Desktop-app client ID is a non-secret interpolation; its
// client secret is one read-only exact-leaf bind, never an inline value.
func TestUnraidComposeMountsGoogleCalendarClientSecretLeaf(t *testing.T) {
	repository := repositoryRoot(t)
	rendered := renderUnraidComposeJSON(
		t,
		filepath.Join(repository, "Deploy", "sync-node", "env.unraid.example"),
		filepath.Join(repository, "Deploy", "sync-node", "compose.unraid.yml"),
	)
	node := rendered.Services["sync-node"]
	const secretTarget = "/run/secrets/node-google-calendar-oauth-client-secret"
	if got := node.Environment["PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET_FILE"]; got != secretTarget {
		t.Fatalf("calendar client secret path = %q, want %q", got, secretTarget)
	}
	if got := node.Environment["PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID"]; got == "" || strings.ContainsAny(got, " \t\r\n") {
		t.Fatalf("calendar client ID = %q, want the rendered non-secret client ID", got)
	}
	var mounts []unraidVolume
	for _, volume := range node.Volumes {
		if volume.Target == secretTarget {
			mounts = append(mounts, volume)
		}
	}
	if len(mounts) != 1 || mounts[0].Source != "/mnt/cache/appdata/plainpost-secrets/node-google-calendar-oauth-client-secret" || !mounts[0].ReadOnly || mounts[0].Bind.CreateHostPath {
		t.Fatalf("calendar client secret mounts = %#v, want one read-only exact-leaf bind with host creation disabled", mounts)
	}
	for _, name := range []string{"postgres", "central"} {
		for key := range rendered.Services[name].Environment {
			if strings.Contains(key, "GOOGLE_CALENDAR") {
				t.Fatalf("%s receives calendar OAuth input %s", name, key)
			}
		}
	}
	composeBytes, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "compose.unraid.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET:", "PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_REDIRECT_URI"} {
		if strings.Contains(string(composeBytes), forbidden) {
			t.Fatalf("Unraid Compose contains %q", forbidden)
		}
	}
	envBytes, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "env.unraid.example"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET", "PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET_FILE", "PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_REDIRECT_URI"} {
		if got := activeExampleAssignments(string(envBytes), key); len(got) != 0 {
			t.Fatalf("environment example assigns %s = %#v", key, got)
		}
	}
	if got := activeExampleAssignments(string(envBytes), "PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID"); len(got) != 1 {
		t.Fatalf("environment example calendar client ID assignments = %#v, want one", got)
	}
}
