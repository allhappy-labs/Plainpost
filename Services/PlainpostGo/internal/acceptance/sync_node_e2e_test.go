package acceptance

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSyncNodeE2ERequiredStagesAreClosedAndOrdered(t *testing.T) {
	want := []string{
		"postgres-isolation",
		"tls-readiness",
		"native-enrollment",
		"gmail-sync",
		"client-api-content",
		"client-api-mutations",
		"restart-recovery",
		"backup-restore",
		"replacement-fence",
		"notification",
		"erase",
		"privacy-network",
		"cleanup",
	}
	if got := RequiredReleaseStages(); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("required stages = %#v, want %#v", got, want)
	}
}

func TestSyncNodeE2EGmailGateIsIncompleteWithoutExplicitOptIn(t *testing.T) {
	decision := EvaluateGmailReleaseGate(map[string]string{})
	if decision.Status != ReleaseGateIncomplete || decision.Reason != "gmail-e2e-disabled" {
		t.Fatalf("decision = %#v, want explicit incomplete gate", decision)
	}
}

func TestValidateGmailCredentialFileRequiresPrivateRegularFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "credentials.json")
	if err := os.WriteFile(path, []byte("opaque"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateGmailCredentialFile(path); err != nil {
		t.Fatalf("private regular credential file rejected: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateGmailCredentialFile(path); err == nil {
		t.Fatal("group-readable credential file accepted")
	}
}

func TestValidateGmailCredentialJSONParsesWithoutReturningContents(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "credentials.json")
	if err := os.WriteFile(path, []byte(`{"installed":{"client_id":"opaque"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateGmailCredentialJSON(path); err != nil {
		t.Fatalf("valid credential JSON rejected: %v", err)
	}
	if err := os.WriteFile(path, []byte(`not-json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateGmailCredentialJSON(path); err == nil {
		t.Fatal("malformed credential JSON accepted")
	}
}

func TestTask6FunctionalOwnerHasExplicitBlocker(t *testing.T) {
	if ReleaseScenarioFunctionalBlocker == "" || strings.Contains(ReleaseScenarioFunctionalBlocker, "status=passed") {
		t.Fatalf("functional owner blocker is unsafe: %q", ReleaseScenarioFunctionalBlocker)
	}
}

func TestSyncNodeE2EWrapperIsFailClosedAndSelfCleaning(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test path")
	}
	scriptPath := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../Scripts/test-sync-node-e2e.sh"))
	document, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatal(err)
	}
	script := string(document)
	for _, required := range []string{
		"PLAINPOST_RUN_GMAIL_E2E",
		"INCOMPLETE",
		"umask 077",
		"mkdir -m 0700",
		"trap cleanup EXIT",
		"docker compose",
		"stage=postgres-isolation",
		"stage=tls-readiness",
		"stage=native-enrollment",
		"stage=gmail-sync",
		"stage=backup-restore",
		"stage=replacement-fence",
		"stage=notification",
		"stage=erase",
		"stage=privacy-network",
		"stage=cleanup",
		"find \"$temporary\" -depth -delete",
		"[ ! -e \"$temporary\" ]",
	} {
		if !strings.Contains(script, required) {
			t.Fatalf("Task 6 wrapper missing contract %q", required)
		}
	}
	for _, forbidden := range []string{
		"ssh ",
		"root@192.168.1.2",
		"docker compose up --build",
		"docker compose pull",
		"PLAINPOST_GMAIL_PASSWORD=",
		"PLAINPOST_GMAIL_REFRESH_TOKEN=",
		"PLAINPOST_SYNC_NODE_RELEASE_EVIDENCE_FILE",
		"status=passed",
		"stage=client-api-content\n",
	} {
		if strings.Contains(script, forbidden) {
			t.Fatalf("Task 6 wrapper contains forbidden surface %q", forbidden)
		}
	}
	if strings.Contains(script, "task6-owner-not-wired") {
		t.Fatal("wrapper must report a concrete functional-owner blocker")
	}
}

func TestSyncNodeE2EWrapperRefusesUncredentialedGmailBeforeStartingCompose(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test path")
	}
	scriptPath := filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../Scripts/test-sync-node-e2e.sh"))
	document, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatal(err)
	}
	script := string(document)
	gmailGate := strings.Index(script, "PLAINPOST_RUN_GMAIL_E2E")
	composeStart := strings.Index(script, "docker compose")
	if gmailGate < 0 || composeStart < 0 || gmailGate > composeStart {
		t.Fatal("Gmail credential gate must run before Compose startup")
	}
	if !strings.Contains(script, "status=incomplete") {
		t.Fatal("uncredentialed Gmail path must record incomplete status")
	}
}

func TestSyncNodeE2EWrapperRoutesSignalsThroughCleanup(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test path")
	}
	document, err := os.ReadFile(filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../Scripts/test-sync-node-e2e.sh")))
	if err != nil {
		t.Fatal(err)
	}
	script := string(document)
	if !strings.Contains(script, "trap cleanup EXIT") || !strings.Contains(script, "trap 'exit 130' HUP INT TERM") {
		t.Fatal("signals must terminate through the EXIT cleanup trap")
	}
	if !strings.Contains(script, "find \"$temporary\" -depth -delete") || !strings.Contains(script, "[ ! -e \"$temporary\" ]") {
		t.Fatal("signal cleanup must remove and verify the exact private temporary tree")
	}
}

func TestSyncNodeE2EWrapperRecordsHealthStagesAfterOwnedExercise(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test path")
	}
	document, err := os.ReadFile(filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../Scripts/test-sync-node-e2e.sh")))
	if err != nil {
		t.Fatal(err)
	}
	script := string(document)
	exercise := strings.Index(script, `bash "$native_tls_owner" "$release_dir"`)
	postgresStage := strings.Index(script, "record_stage postgres-isolation")
	tlsStage := strings.Index(script, "record_stage tls-readiness")
	if exercise < 0 || postgresStage < exercise || tlsStage < postgresStage {
		t.Fatalf("health stages must follow the owned exercise: exercise=%d postgres=%d tls=%d", exercise, postgresStage, tlsStage)
	}
}
