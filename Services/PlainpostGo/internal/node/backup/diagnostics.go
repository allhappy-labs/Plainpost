package backup

import "errors"

// FailureStage is the closed vocabulary used for privacy-safe backup failure
// diagnostics. It deliberately carries no operation details or child stderr.
type FailureStage string

const (
	FailureStageObligationReserve             FailureStage = "obligation-reserve"
	FailureStageQuiesce                       FailureStage = "quiesce"
	FailureStageKey                           FailureStage = "key"
	FailureStageStagingCleanupContainerCreate FailureStage = "staging-cleanup/container-create"
	FailureStagePostgresDump                  FailureStage = "postgres-dump"
	FailureStageAttachments                   FailureStage = "attachments"
	FailureStageManifestFinalize              FailureStage = "manifest/finalize"
	FailureStagePublication                   FailureStage = "publication"
	FailureStageObligationComplete            FailureStage = "obligation-complete"
	FailureStageUnknown                       FailureStage = "unknown"
)

type backupFailure struct {
	stage FailureStage
	err   error
}

// sanitizedBackupFailure carries only the already-classified stage across a
// boundary that intentionally drops the underlying operation error.
type sanitizedBackupFailure struct{ stage FailureStage }

func (failure sanitizedBackupFailure) Error() string { return "backup operation unavailable" }

func (failure *backupFailure) Error() string {
	if failure == nil || failure.err == nil {
		return string(FailureStageUnknown)
	}
	return failure.err.Error()
}

func (failure *backupFailure) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.err
}

func wrapBackupFailure(stage FailureStage, err error) error {
	if err == nil {
		return nil
	}
	return &backupFailure{stage: stage, err: err}
}

func validFailureStage(stage FailureStage) bool {
	switch stage {
	case FailureStageObligationReserve, FailureStageQuiesce, FailureStageKey, FailureStageStagingCleanupContainerCreate, FailureStagePostgresDump, FailureStageAttachments, FailureStageManifestFinalize, FailureStagePublication, FailureStageObligationComplete, FailureStageUnknown:
		return true
	default:
		return false
	}
}

// ClassifyBackupFailure returns only a fixed stage and never exposes the
// underlying error. A coordinator backup error preserves its cause for local
// recovery, while a sanitized boundary error intentionally does not.
func ClassifyBackupFailure(err error) FailureStage {
	var failure *backupFailure
	if errors.As(err, &failure) && validFailureStage(failure.stage) {
		return failure.stage
	}
	var sanitized sanitizedBackupFailure
	if errors.As(err, &sanitized) && validFailureStage(sanitized.stage) {
		return sanitized.stage
	}
	return FailureStageUnknown
}

// SanitizeBackupFailure returns a generic, non-unwrapping error that retains
// only the closed stage classification for a higher-level diagnostic seam.
func SanitizeBackupFailure(stage FailureStage) error {
	if !validFailureStage(stage) {
		stage = FailureStageUnknown
	}
	return sanitizedBackupFailure{stage: stage}
}
