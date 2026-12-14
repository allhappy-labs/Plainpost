package ingest

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/unread"
)

// The core's unread count leaves out a bulk mail job's queued moves by their source; it must
// name the same source this package queues them under.
func TestBulkMailSourceIsTheUnreadCountsBulkMoveSource(t *testing.T) {
	if BulkMailSource != unread.BulkMoveSource {
		t.Fatalf("ingest.BulkMailSource = %q, unread.BulkMoveSource = %q", BulkMailSource, unread.BulkMoveSource)
	}
}
