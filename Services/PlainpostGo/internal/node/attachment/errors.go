package attachment

import (
	"context"
	"errors"
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// The attachment module exports only stable, identity-free error categories.
// Adapters retain their own implementation errors; the repository translates
// them at its caller-facing seam without formatting untrusted backend text.
var (
	ErrInvalid       = errors.New("attachment invalid")
	ErrNotFound      = errors.New("attachment not found")
	ErrNotHydrated   = errors.New("attachment not hydrated")
	ErrQuotaExceeded = errors.New("attachment quota exceeded")
	// ErrQuotaBelowUsage reports a configured attachment quota lower than the
	// bytes the account already stores or has reserved. See
	// QuotaBelowUsageError for the numbers.
	ErrQuotaBelowUsage = errors.New("attachment quota below stored usage")
	ErrConflict        = errors.New("attachment conflict")
	ErrCorrupt         = errors.New("attachment corrupt")
	ErrUnavailable     = errors.New("attachment unavailable")
	ErrCleanupRequired = errors.New("attachment cleanup required")
	ErrClosed          = errors.New("attachment repository closed")
)

// QuotaBelowUsageError is ErrQuotaBelowUsage with the configured limit and
// the bytes already stored or reserved. It carries only byte counts.
type QuotaBelowUsageError struct {
	ConfiguredBytes uint64
	StoredBytes     uint64
}

func (e *QuotaBelowUsageError) Error() string {
	return fmt.Sprintf("%s: configured %d bytes, already stored %d bytes", ErrQuotaBelowUsage, e.ConfiguredBytes, e.StoredBytes)
}

func (e *QuotaBelowUsageError) Is(target error) bool { return target == ErrQuotaBelowUsage }

type operationError struct {
	category error
	code     string
	cause    error
}

func (e *operationError) Error() string {
	if e == nil || e.category == nil {
		return "attachment unavailable"
	}
	if e.code == "" {
		return e.category.Error()
	}
	return e.category.Error() + ": " + e.code
}

func (e *operationError) Unwrap() error { return e.category }

// As exposes only the typed provider category needed by the Task 5/8 caller
// boundary. In particular it does not put arbitrary SQL, SDK, endpoint, or
// filesystem errors in the ordinary unwrap chain, where callers could format
// their sensitive text by accident.
func (e *operationError) As(target any) bool {
	providerTarget, ok := target.(**provider.ProviderError)
	if !ok || providerTarget == nil || e == nil || e.cause == nil {
		return false
	}
	var typed *provider.ProviderError
	if !errors.As(e.cause, &typed) {
		return false
	}
	*providerTarget = typed
	return true
}

// sanitized wraps a typed dependency error for errors.As consumers without
// letting Error expose SQL, endpoint, path, provider, credential, or key text.
func sanitized(category error, code string, cause error) error {
	if cause == nil {
		return category
	}
	if errors.Is(cause, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(cause, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return &operationError{category: category, code: code, cause: cause}
}
