package acceptance

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

// ReleaseGateStatus deliberately distinguishes configured inputs from a
// completed acceptance. A configured Gmail account is only eligible to run;
// the shell owner must still execute and verify every stage before reporting
// a pass.
type ReleaseGateStatus string

const (
	ReleaseGateIncomplete ReleaseGateStatus = "INCOMPLETE"
	ReleaseGateReady      ReleaseGateStatus = "READY"
)

// ReleaseScenarioFunctionalBlocker is deliberately a code-level diagnostic,
// not an opt-in override. The native-TLS owner exercises the immutable
// release shape and health endpoints, while the repository currently has no
// owner that drives the real Gmail/client acceptance matrix against that
// Compose project. Keeping this diagnostic in the acceptance package makes a
// credentialed run fail closed instead of turning health into a false PASS.
const ReleaseScenarioFunctionalBlocker = "production release has no repository-owned Gmail/client scenario runner; exercise-unraid-native-tls.sh stops after TLS healthz"

type ReleaseGateDecision struct {
	Status          ReleaseGateStatus
	Reason          string
	CredentialPaths []string
}

// RequiredReleaseStages is the closed, ordered stage vocabulary shared by
// the release wrapper and its evidence document. Cleanup is included so a
// successful run cannot omit proof that the disposable project was removed.
func RequiredReleaseStages() []string {
	return []string{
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
}

// EvaluateGmailReleaseGate checks only non-secret configuration values. It
// never opens or logs a credential. File ownership, link count, and mode are
// checked separately by ValidateGmailCredentialFile once the caller has
// resolved the exact mounted paths.
func EvaluateGmailReleaseGate(environment map[string]string) ReleaseGateDecision {
	if environment["PLAINPOST_RUN_GMAIL_E2E"] != "1" {
		return ReleaseGateDecision{Status: ReleaseGateIncomplete, Reason: "gmail-e2e-disabled"}
	}
	paths := []string{environment["PLAINPOST_GMAIL_CREDENTIALS_FILE"], environment["PLAINPOST_GMAIL_TOKEN_FILE"]}
	for _, path := range paths {
		if path == "" {
			return ReleaseGateDecision{Status: ReleaseGateIncomplete, Reason: "gmail-credentials-missing"}
		}
	}
	return ReleaseGateDecision{Status: ReleaseGateReady, Reason: "gmail-inputs-configured", CredentialPaths: paths}
}

// ValidateGmailCredentialJSON parses a mounted credential document without
// returning, logging, or otherwise exposing its contents. The release owner
// uses this to reject malformed credentials before any provider setup.
func ValidateGmailCredentialJSON(path string) error {
	if err := ValidateGmailCredentialFile(path); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return errors.New("gmail credential file cannot be opened")
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	var document any
	if err := decoder.Decode(&document); err != nil {
		return errors.New("gmail credential file is not valid JSON")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("gmail credential file contains multiple JSON documents")
		}
		return errors.New("gmail credential file has invalid trailing data")
	}
	return nil
}

// ValidateGmailCredentialInputs validates both mounted files while preserving
// the paths only for diagnostics. It never returns credential bytes.
func ValidateGmailCredentialInputs(paths []string) error {
	if len(paths) != 2 {
		return fmt.Errorf("expected two Gmail credential files")
	}
	for _, path := range paths {
		if err := ValidateGmailCredentialJSON(path); err != nil {
			return err
		}
	}
	return nil
}

// ValidateGmailCredentialFile accepts only an exact, private regular file.
// The caller should pass mounted credential paths, never credential bytes.
func ValidateGmailCredentialFile(path string) error {
	if path == "" {
		return errors.New("gmail credential path is empty")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() < 1 || info.Size() > 16<<20 {
		return errors.New("gmail credential file is unsafe")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 || stat.Uid != uint32(os.Geteuid()) {
		return errors.New("gmail credential file owner is unsafe")
	}
	return nil
}
