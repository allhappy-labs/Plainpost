package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTask6StorageComposePinsOfficialMultiPlatformMinIOManifest(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve Task 6 storage Compose path")
	}
	composePath := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../Deploy/sync-node/compose.test-storage.yml"))
	contents, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatal("read Task 6 storage Compose")
	}
	const want = "quay.io/minio/minio:RELEASE.2025-09-07T16-13-09Z@sha256:14cea493d9a34af32f524e538b8346cf79f3321eff8e708c1e2960462bd8936e"
	if !strings.Contains(string(contents), want) {
		t.Fatalf("Task 6 storage Compose must pin the official linux/arm64/v8-capable MinIO manifest %q", want)
	}
}

func TestTask6StorageComposeLetsDockerAssignLoopbackPorts(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve Task 6 storage Compose path")
	}
	composePath := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../Deploy/sync-node/compose.test-storage.yml"))
	contents, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatal("read Task 6 storage Compose")
	}
	text := string(contents)
	for _, mapping := range []string{
		`"127.0.0.1:${PLAINPOST_TASK6_POSTGRES_PORT:?required}:5432"`,
		`"127.0.0.1:${PLAINPOST_TASK6_MINIO_PORT:?required}:9000"`,
	} {
		if !strings.Contains(text, mapping) {
			t.Fatal("Task 6 storage Compose does not bind its retry-safe chosen port only on loopback")
		}
	}
	for _, forbidden := range []string{"PLAINPOST_TASK6_POSTGRES_PORT:-", "PLAINPOST_TASK6_MINIO_PORT:-", "127.0.0.1:55436", "127.0.0.1:59000"} {
		if strings.Contains(text, forbidden) {
			t.Fatal("Task 6 storage Compose retains a fixed or caller-selected host port")
		}
	}
}

func TestTask6StorageComposePostgresOwnerIsDeliberatelyEphemeral(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve Task 6 storage Compose path")
	}
	composePath := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../Deploy/sync-node/compose.test-storage.yml"))
	contents, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatal("read Task 6 storage Compose")
	}
	text := string(contents)
	postgresStart := strings.Index(text, "  postgres:\n")
	minioStart := strings.Index(text, "  minio:\n")
	if postgresStart < 0 || minioStart <= postgresStart {
		t.Fatal("locate Task 6 PostgreSQL owner")
	}
	postgres := text[postgresStart:minioStart]
	if strings.Contains(postgres, "volumes:") {
		t.Fatal("deliberately ephemeral Task 6 PostgreSQL owner must not declare persistent storage")
	}
}

func TestPostgreSQL18StorageContractEnumeratesEveryOwner(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve PostgreSQL 18 storage contract path")
	}
	path := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../Scripts/test-postgresql-18-storage-contract.sh"))
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("read PostgreSQL 18 storage contract")
	}
	text := string(contents)
	for _, owner := range []string{
		`"central-postgres"`,
		`"postgres"`,
	} {
		if !strings.Contains(text, owner) {
			t.Fatalf("storage contract does not enumerate owner %s independently of image syntax", owner)
		}
	}
	for _, required := range []string{"postgres:18.6-alpine3.24@sha256:", "must persist at /var/lib/postgresql", "must remain deliberately ephemeral"} {
		if !strings.Contains(text, required) {
			t.Fatalf("storage contract lacks %q", required)
		}
	}
}

func TestPostgreSQL18StorageContractCleansExactResourcesOnFailure(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve PostgreSQL 18 storage contract path")
	}
	path := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../Scripts/test-postgresql-18-storage.sh"))
	command := exec.Command("bash", path)
	command.Env = append(os.Environ(), "PLAINPOST_STORAGE_FORCE_FAILURE=1")
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatalf("failure-path probe unexpectedly passed: %s", output)
	}
	text := string(output)
	if !strings.Contains(text, "intentional failure-path probe") {
		t.Fatalf("failure-path probe did not reach its deliberate failure: %s", text)
	}
	if strings.Contains(text, "cleanup failed") {
		t.Fatalf("failure-path probe reported owned-resource cleanup failure: %s", text)
	}
}

func TestPostgreSQL18PersistentOwnersUseSharedFreshMajorGuard(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve PostgreSQL 18 guard path")
	}
	repository := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../"))
	guardPath := filepath.Join(repository, "Deploy/sync-node/postgres/init/plainpost-postgresql-18-guard")
	guard, err := os.ReadFile(guardPath)
	if err != nil {
		t.Fatalf("read shared PostgreSQL 18 guard: %v", err)
	}
	guardText := string(guard)
	for _, required := range []string{"find /var/lib/postgresql", "PGDATA", "PG_VERSION", "docker-entrypoint.sh", "exec", "unexpected"} {
		if !strings.Contains(guardText, required) {
			t.Fatalf("shared PostgreSQL 18 guard lacks %q", required)
		}
	}
	for _, relative := range []string{
		"Deploy/central/compose.dev.yml",
		"Deploy/sync-node/compose.unraid.yml",
	} {
		contents, err := os.ReadFile(filepath.Join(repository, relative))
		if err != nil {
			t.Fatalf("read persistent owner %s: %v", relative, err)
		}
		if !strings.Contains(string(contents), "plainpost-postgresql-18-guard") {
			t.Fatalf("persistent owner %s does not use the shared PostgreSQL 18 guard", relative)
		}
	}
}

func TestPostgreSQL18StorageFailureCleanupRemovesExactOwnedResources(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve PostgreSQL 18 storage owner path")
	}
	path := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../Scripts/test-postgresql-18-storage.sh"))
	suffix := fmt.Sprintf("failure-probe-%d", os.Getpid())
	command := exec.Command("bash", path)
	command.Env = append(os.Environ(), "PLAINPOST_STORAGE_FORCE_FAILURE=1", "PLAINPOST_STORAGE_RUN_ID="+suffix)
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatalf("failure-path probe unexpectedly passed: %s", output)
	}
	text := string(output)
	if !strings.Contains(text, "intentional failure-path probe") || !strings.Contains(text, "failure-path resources") {
		t.Fatalf("failure-path probe did not create and report its deliberate owned resources: %s", text)
	}
	resources := []struct {
		kind, name string
	}{
		{"container", "plainpost-pg18-storage-" + suffix},
		{"network", "plainpost-pg18-storage-network-" + suffix},
		{"volume", "plainpost-pg18-storage-volume-" + suffix},
		{"volume", "plainpost-pg18-storage-guard-volume-" + suffix},
		{"volume", "plainpost-pg18-storage-legacy-volume-" + suffix},
		{"volume", "plainpost-pg18-storage-wrong-version-volume-" + suffix},
		{"volume", "plainpost-pg18-storage-unreadable-volume-" + suffix},
		{"volume", "plainpost-pg18-storage-traversal-volume-" + suffix},
		{"container", "plainpost-pg18-storage-helper-" + suffix},
	}
	for _, resource := range resources {
		probe := exec.Command("docker", resource.kind, "inspect", resource.name)
		probeOutput, probeErr := probe.CombinedOutput()
		if probeErr == nil {
			t.Fatalf("failure-path cleanup left exact %s %s", resource.kind, resource.name)
		}
		if !storageDockerNotFound(resource.kind, resource.name, probeErr, probeOutput) {
			t.Fatalf("failure-path cleanup could not prove exact %s %s absent: %s", resource.kind, resource.name, probeOutput)
		}
	}
	temporaryRoots, globErr := filepath.Glob(filepath.Join(pg18StorageTemporaryParent(), "plainpost-pg18-storage."+suffix+".*"))
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(temporaryRoots) != 0 {
		t.Fatalf("failure-path cleanup left temporary roots: %v", temporaryRoots)
	}
}

func TestPostgreSQL18StorageOwnerGuardsAndTracksEveryCreatedResource(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve PostgreSQL 18 storage owner path")
	}
	path := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../Scripts/test-postgresql-18-storage.sh"))
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("read PostgreSQL 18 storage owner")
	}
	text := string(contents)
	for _, required := range []string{
		"created_containers=()",
		"created_networks=()",
		"created_volumes=()",
		"assert_absent_before_create()",
		"remove_owned()",
		`assert_absent_before_create volume "$guard_volume"`,
		`assert_absent_before_create container "$guard_container"`,
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("storage owner lacks exact ownership guard %q", required)
		}
	}
}

func TestPostgreSQL18StorageGuardFailureCleansActiveGuard(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve PostgreSQL 18 storage owner path")
	}
	path := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../../Scripts/test-postgresql-18-storage.sh"))
	suffix := fmt.Sprintf("guard-failure-%d", os.Getpid())
	command := exec.Command("bash", path)
	command.Env = append(os.Environ(), "PLAINPOST_STORAGE_FORCE_GUARD_FAILURE=1", "PLAINPOST_STORAGE_RUN_ID="+suffix)
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "intentional guard-container-active failure-path probe") {
		t.Fatalf("guard-active failure probe did not fail at the intended point: %s", output)
	}
	for _, resource := range []struct{ kind, name string }{
		{"container", "plainpost-pg18-storage-guard-" + suffix},
		{"container", "plainpost-pg18-storage-helper-" + suffix},
		{"volume", "plainpost-pg18-storage-guard-volume-" + suffix},
	} {
		probe := exec.Command("docker", resource.kind, "inspect", resource.name)
		probeOutput, probeErr := probe.CombinedOutput()
		if probeErr == nil || !storageDockerNotFound(resource.kind, resource.name, probeErr, probeOutput) {
			t.Fatalf("guard-active failure cleanup did not prove exact %s %s absent: %s", resource.kind, resource.name, probeOutput)
		}
	}
	temporaryRoots, globErr := filepath.Glob(filepath.Join(pg18StorageTemporaryParent(), "plainpost-pg18-storage."+suffix+".*"))
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(temporaryRoots) != 0 {
		t.Fatalf("guard-active failure cleanup left temporary roots: %v", temporaryRoots)
	}
}

func storageDockerNotFound(kind, name string, commandErr error, output []byte) bool {
	if commandErr == nil {
		return false
	}
	message := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(string(output)), "."))
	target := strings.ToLower(name)
	switch kind {
	case "container":
		return strings.HasSuffix(message, "no such container: "+target) || strings.HasSuffix(message, "no such object: "+target)
	case "network":
		return strings.HasSuffix(message, "network "+target+" not found")
	case "volume":
		return strings.HasSuffix(message, "get "+target+": no such volume") || strings.HasSuffix(message, "no such volume: "+target)
	default:
		return false
	}
}

// pg18StorageTemporaryParent mirrors Scripts/test-postgresql-18-storage.sh: /private/tmp on macOS,
// otherwise $TMPDIR or /tmp (os.TempDir), so the cleanup globs look where the script wrote.
func pg18StorageTemporaryParent() string {
	if info, err := os.Stat("/private/tmp"); err == nil && info.IsDir() {
		return "/private/tmp"
	}
	return os.TempDir()
}
