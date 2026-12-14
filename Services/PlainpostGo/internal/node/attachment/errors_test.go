package attachment

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// TestAttachmentErrorsAreStableAndRedacted freezes the caller-visible
// taxonomy. Backends and unsupported platforms collapse into ErrUnavailable;
// callers never need a platform-specific category or a dependency message.
func TestAttachmentErrorsAreStableAndRedacted(t *testing.T) {
	allowed := []error{
		ErrInvalid,
		ErrNotFound,
		ErrNotHydrated,
		ErrQuotaExceeded,
		ErrConflict,
		ErrCorrupt,
		ErrUnavailable,
		ErrCleanupRequired,
		ErrClosed,
	}
	for _, category := range allowed {
		if category == nil || category.Error() == "" {
			t.Fatal("attachment error taxonomy has an empty category")
		}
		wrapped := sanitized(category, "backend-operation", errors.New("https://secret.example/object?token=forbidden"))
		if !errors.Is(wrapped, category) {
			t.Fatal("sanitized attachment error lost its stable category")
		}
		if got := wrapped.Error(); got != category.Error()+": backend-operation" {
			t.Fatal("sanitized attachment error exposed dependency text")
		}
	}
	if got := sanitized(ErrUnavailable, "", context.Canceled); !errors.Is(got, context.Canceled) {
		t.Fatal("sanitized attachment cancellation did not preserve context")
	}
}

// TestSanitizedAttachmentErrorPreservesOnlyTypedProviderMeaning proves callers
// retain retry/status behavior without gaining a formatting path to arbitrary
// dependency text.
func TestSanitizedAttachmentErrorPreservesOnlyTypedProviderMeaning(t *testing.T) {
	want := provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil)
	wrapped := sanitized(ErrUnavailable, "fetch", want)
	if got := wrapped.Error(); got != "attachment unavailable: fetch" {
		t.Fatal("sanitized provider error exposed unstable dependency text")
	}
	if !errors.Is(wrapped, ErrUnavailable) {
		t.Fatal("sanitized provider error lost its attachment category")
	}
	var providerError *provider.ProviderError
	if !errors.As(wrapped, &providerError) || providerError != want || providerError.Tag != provider.TagUnavailable || providerError.Retry != provider.RetrySafe {
		t.Fatal("sanitized provider error lost its typed retry meaning")
	}
	dependency := &opaqueAttachmentTestError{}
	if errors.As(sanitized(ErrUnavailable, "backend", dependency), &dependency) {
		t.Fatal("sanitized dependency error exposed an arbitrary cause")
	}
}

type opaqueAttachmentTestError struct{}

func (*opaqueAttachmentTestError) Error() string { return "opaque attachment dependency error" }

// TestAttachmentErrorSurfaceHasNoPlatformCategory keeps an unsupported build
// from widening the frozen caller contract. It is intentionally a source gate:
// Go offers no reflection over package exports, while these build-tagged files
// are not selected by this host's test binary.
func TestAttachmentErrorSurfaceHasNoPlatformCategory(t *testing.T) {
	for _, name := range []string{"errors.go", "filesystem_unsupported.go", "s3_unsupported.go"} {
		contents, err := os.ReadFile(name)
		if err != nil {
			t.Fatal("read attachment error surface")
		}
		if strings.Contains(string(contents), "ErrUnsupported") {
			t.Fatal("attachment error surface retains a platform-specific category")
		}
	}
}
