package provider

import (
	"io"
	"strings"
	"sync/atomic"
	"testing"
)

// TestReleaseOnceReaderReleasesExactlyOnceAcrossEOFAndClose protects the
// lifetime hand-off shared by returned parts and their transport literals. A
// later explicit Close after EOF must not release a session or socket twice.
func TestReleaseOnceReaderReleasesExactlyOnceAcrossEOFAndClose(t *testing.T) {
	var releases atomic.Int32
	reader := newReleaseOnceReader(io.NopCloser(strings.NewReader("payload")), func() {
		releases.Add(1)
	})
	if value, err := io.ReadAll(reader); err != nil || string(value) != "payload" {
		t.Fatalf("ReadAll() = %q, %v", value, err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	if got := releases.Load(); got != 1 {
		t.Fatalf("release count = %d, want 1", got)
	}
}
