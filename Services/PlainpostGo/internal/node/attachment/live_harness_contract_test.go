package attachment

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTask6LiveHarnessOwnsExactRequiredLanes(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate live harness contract test")
	}
	script := filepath.Clean(filepath.Join(filepath.Dir(file), "../../../scripts/test-task6-live.sh"))
	contents, err := os.ReadFile(script)
	if err != nil {
		t.Fatal("read Task 6 live harness")
	}
	text := string(contents)
	for _, required := range []string{
		"require_owners ./internal/node/postgres \"$postgres_live_owners\"",
		"require_owners ./internal/node/attachment \"$attachment_live_owners\"",
		"require_owners ./internal/node/attachment \"$minio_live_owners\"",
		"require_owners ./internal/node/attachment \"$lifecycle_live_owners\"",
		"TestLiveTask6MigrationHeadAndHistory",
		"TestLiveAttachmentStateConstraintsRejectImpossibleRows",
		"TestLiveAttachmentPublishAvailabilityIsAtomic",
		"TestMinIOConditionalConcurrentFirstWriterWins",
		"TestMinIORestartReconcilesPublishingAndOrphans",
		"TestAttachmentProviderDeletePurgesFilesystemWithinPolicy",
		"TestAttachmentProviderDeletePurgesMinIOVersionWithinPolicy",
		"Task 9 external blocker",
		"TestAttachmentBackupRestoreRoundTripFilesystem",
		"TestAttachmentBackupRestoreRoundTripMinIOVersions",
		"PLAINPOST_REQUIRE_PRIVILEGED_FILESYSTEM=1",
		"require_owners ./internal/node/attachment \"$privileged_filesystem_owners\"",
	} {
		if !strings.Contains(text, required) {
			t.Fatal("Task 6 live harness misses a required non-vacuous lane")
		}
	}
	postgresOwners := ownerBlock(t, text, "postgres_live_owners")
	if !strings.Contains(postgresOwners, "TestLiveAttachmentStateConstraintsRejectImpossibleRows") {
		t.Fatal("PostgreSQL state-constraint owner is not preflighted from its declaring package")
	}
	if strings.Contains(ownerBlock(t, text, "attachment_live_owners"), "TestLiveAttachmentStateConstraintsRejectImpossibleRows") {
		t.Fatal("attachment package preflight claims the PostgreSQL state-constraint owner")
	}
	if strings.Contains(ownerBlock(t, text, "lifecycle_live_owners"), "TestAttachmentBackupRestoreRoundTrip") {
		t.Fatal("Task 9 backup owners make the runnable Task 6 lifecycle lane unavailable")
	}
}

func TestTask6LiveHarnessUsesRetrySafeReachableLoopbackPorts(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate live harness contract test")
	}
	script := filepath.Clean(filepath.Join(filepath.Dir(file), "../../../scripts/test-task6-live.sh"))
	contents, err := os.ReadFile(script)
	if err != nil {
		t.Fatal("read Task 6 live harness")
	}
	text := string(contents)
	for _, required := range []string{
		`project="plainpost-task6-$(openssl rand -hex 8)"`,
		`random_loopback_port`,
		`choose_loopback_ports`,
		`PLAINPOST_TASK6_POSTGRES_PORT=$(random_loopback_port 20000 39999)`,
		`PLAINPOST_TASK6_MINIO_PORT=$(random_loopback_port 40000 59999)`,
		`export PLAINPOST_TASK6_POSTGRES_PORT PLAINPOST_TASK6_MINIO_PORT`,
		`postgres_port=$PLAINPOST_TASK6_POSTGRES_PORT`,
		`minio_port=$PLAINPOST_TASK6_MINIO_PORT`,
		`wait_for_tcp "127.0.0.1" "$postgres_port" postgres`,
		`wait_for_http "http://127.0.0.1:${minio_port}/minio/health/live" minio`,
		`while [ "$attempt" -lt 3 ]`,
	} {
		if !strings.Contains(text, required) {
			t.Fatal("Task 6 live harness does not choose and verify retry-safe loopback ports")
		}
	}
	for _, forbidden := range []string{"plainpost-task6-$PPID", "PLAINPOST_TASK6_PORT_HELPER", "random_ephemeral_ports", "published_loopback_port", "55436", "59000"} {
		if strings.Contains(text, forbidden) {
			t.Fatal("Task 6 live harness retains a concurrent-run port or project collision")
		}
	}
}

func ownerBlock(t *testing.T, script, name string) string {
	t.Helper()
	start := strings.Index(script, name+"='")
	if start < 0 {
		t.Fatalf("Task 6 live harness has no %s owner block", name)
	}
	block := script[start+len(name)+2:]
	end := strings.Index(block, "\n'")
	if end < 0 {
		t.Fatalf("Task 6 live harness has unterminated %s owner block", name)
	}
	return block[:end]
}
