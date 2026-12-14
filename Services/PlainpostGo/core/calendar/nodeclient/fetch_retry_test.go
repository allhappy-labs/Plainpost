package nodeclient

import (
	"testing"
	"time"
)

// FetchRetry stays 30 s in production; only a config that asks (DebugSeedCalendar's fetchRetryMs, debug hooks only)
// changes it, and a zero answer keeps the default (R7).
func TestFetchRetryDefaultsToThirtySeconds(t *testing.T) {
	if FetchRetry != 30*time.Second {
		t.Fatalf("FetchRetry = %v, want 30s", FetchRetry)
	}
	if got := New(Config{}).fetchRetry(); got != FetchRetry {
		t.Fatalf("no override: %v", got)
	}
	if got := New(Config{FetchRetry: func() time.Duration { return 0 }}).fetchRetry(); got != FetchRetry {
		t.Fatalf("a zero override: %v", got)
	}
	if got := New(Config{FetchRetry: func() time.Duration { return 200 * time.Millisecond }}).fetchRetry(); got != 200*time.Millisecond {
		t.Fatalf("an override: %v", got)
	}
}
