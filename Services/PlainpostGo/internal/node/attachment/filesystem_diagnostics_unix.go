//go:build darwin || linux

package attachment

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"
)

const (
	filesystemFailureStageUnknown      = "unknown"
	filesystemFailureStageRootOpen     = "root-open"
	filesystemFailureStageRootIdentity = "root-identity"
	filesystemFailureStageRootPolicy   = "root-policy"
	filesystemFailureStageStaging      = "staging-open/create"
	filesystemFailureStageObjects      = "objects-open/create"
	filesystemErrnoPermission          = "permission"
	filesystemErrnoIdentityRace        = "identity-race"
	filesystemErrnoMountBoundary       = "mount-boundary"
	filesystemErrnoMissing             = "missing"
	filesystemErrnoOther               = "other"
)

// filesystemFailureError keeps only sanitized category and fixed diagnostic
// vocabulary. It intentionally does not retain or format the syscall cause,
// which could contain a path or other operator-controlled text.
type filesystemFailureError struct {
	category   error
	stage      string
	errnoClass string
}

func (e *filesystemFailureError) Error() string {
	if e == nil || e.category == nil {
		return ErrUnavailable.Error()
	}
	return e.category.Error()
}

func (e *filesystemFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.category
}

func filesystemErrnoClass(err error) string {
	switch {
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
		return filesystemErrnoPermission
	case errors.Is(err, unix.EAGAIN):
		return filesystemErrnoIdentityRace
	case errors.Is(err, unix.EXDEV):
		return filesystemErrnoMountBoundary
	case errors.Is(err, unix.ENOENT):
		return filesystemErrnoMissing
	default:
		return filesystemErrnoOther
	}
}

func filesystemKnownCategory(err error) bool {
	for _, category := range []error{ErrInvalid, ErrNotFound, ErrNotHydrated, ErrQuotaExceeded, ErrConflict, ErrCorrupt, ErrUnavailable, ErrCleanupRequired, ErrClosed} {
		if errors.Is(err, category) {
			return true
		}
	}
	return false
}

func filesystemFailure(stage string, err error) error {
	if err == nil {
		return nil
	}
	category := err
	if !filesystemKnownCategory(category) {
		category = filesystemCategoryForStoreError(err)
	}
	errnoClass := filesystemErrnoClass(err)
	var prior *filesystemFailureError
	if errors.As(err, &prior) {
		category = prior.category
		errnoClass = prior.errnoClass
	}
	return &filesystemFailureError{category: category, stage: filesystemFailureStage(stage), errnoClass: errnoClass}
}

func filesystemFailureStage(stage string) string {
	switch stage {
	case filesystemFailureStageRootOpen, filesystemFailureStageRootIdentity, filesystemFailureStageRootPolicy, filesystemFailureStageStaging, filesystemFailureStageObjects:
		return stage
	default:
		return filesystemFailureStageUnknown
	}
}

func filesystemFailureDiagnostics(err error) (string, string) {
	var failure *filesystemFailureError
	if errors.As(err, &failure) && failure != nil {
		stage := filesystemFailureStage(failure.stage)
		class := failure.errnoClass
		if class == "" {
			class = filesystemErrnoOther
		}
		return stage, class
	}
	return filesystemFailureStageUnknown, filesystemErrnoOther
}

// FilesystemFailureDiagnostics exposes only fixed-vocabulary startup evidence.
// It never returns filesystem paths, IDs, or raw syscall text.
func FilesystemFailureDiagnostics(err error) (string, string) {
	return filesystemFailureDiagnostics(err)
}

func filesystemCategoryForStoreError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return sanitized(ErrUnavailable, "filesystem", err)
	}
	switch {
	case errors.Is(err, unix.ENOENT):
		return ErrNotFound
	case errors.Is(err, unix.EEXIST):
		return ErrConflict
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.EXDEV), errors.Is(err, unix.EMLINK):
		return ErrCorrupt
	default:
		return sanitized(ErrUnavailable, "filesystem", err)
	}
}
