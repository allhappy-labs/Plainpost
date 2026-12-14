//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The personal release rule (owner decision 2026-11-21): a write queued for a Node goes only to that Node. A personal
// release keeps it queued under the released Node; the sender of another membership never sees it, and this device
// joining the same Node again (its sender asking for that Node) sends it. Erasing that Node's records drops it. An
// erased Node set up again is a new Node ID (internal/node/enrollment's TestLiveAnErasedNodeSetUpAgainGetsANewNodeID),
// so it is `next` here: a device that never ran the erase keeps the old writes, and they never go to the new Node.
func TestAPersonalReleaseKeepsObjectWritesForTheSameNodeOnly(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	scope := strings.Repeat("s", 43)
	released, next := "50000000-0000-4000-8000-00000000000A", "60000000-0000-4000-8000-000000000006"
	for i, row := range []struct{ node, queued string }{{released, "20"}, {released, "10"}, {next, "5"}, {"", "1"}} {
		mustExec(t, db.db, fmt.Sprintf(`INSERT INTO core_conversation_object_outbox (scope_id, object_id, node_id, base_revision,
            payload, operation_id, queued_at) VALUES ('%s', 'a.%d', '%s', '%d', x'7b7d', 'op-%d', %s)`, scope, i, row.node, i, i, row.queued))
	}
	if _, err := db.ReleaseUserRecordsOfNode(ctx, released, false); err != nil {
		t.Fatal(err)
	}
	ops := func(node string) string {
		t.Helper()
		writes, err := db.ConversationObjectWritesFor(ctx, node, 0)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, w := range writes {
			if !strings.EqualFold(w.NodeID, node) {
				t.Errorf("%s's sender got %s's write %s", node, w.NodeID, w.OperationID)
			}
			out = append(out, w.OperationID)
		}
		return strings.Join(out, ",")
	}
	// The next personal Node's sender gets its own write only; the released Node's stay under it, not re-pointed.
	if got := ops(next); got != "op-2" {
		t.Errorf("the next Node's writes = %q", got)
	}
	if n := count(t, db.db, `SELECT count(*) FROM core_conversation_object_outbox WHERE node_id = ?`, released); n != 2 {
		t.Errorf("the released Node's writes left its node_id: %d stay", n)
	}
	// Joining the same Node again (compared without case) resumes them, oldest first; a limit takes the first.
	if got := ops(strings.ToLower(released)); got != "op-1,op-0" {
		t.Errorf("the same Node again = %q", got)
	}
	if writes, err := db.ConversationObjectWritesFor(ctx, released, 1); err != nil || len(writes) != 1 || writes[0].OperationID != "op-1" ||
		writes[0].BaseRevision != "1" || string(writes[0].Payload) != "{}" || writes[0].QueuedAt.Unix() != 10 {
		t.Errorf("limit 1 = %+v, %v", writes, err)
	}
	// A Direct-local write is never sent.
	if _, err := db.ConversationObjectWritesFor(ctx, " ", 0); !errors.Is(err, ErrNoObjectWriteNode) {
		t.Errorf("no Node = %v", err)
	}
	// Erasing the released Node's records drops its writes, and only its.
	if dropped, err := db.DropConversationObjectWritesOfNode(ctx, strings.ToLower(released)); err != nil || !dropped {
		t.Fatalf("drop = %v, %v", dropped, err)
	}
	if got := ops(released); got != "" {
		t.Errorf("after the erase = %q", got)
	}
	if n := count(t, db.db, `SELECT count(*) FROM core_conversation_object_outbox WHERE node_id IN ('', ?)`, next); n != 2 {
		t.Errorf("the next Node's and the Direct-local writes: %d", n)
	}
	if dropped, err := db.DropConversationObjectWritesOfNode(ctx, released); err != nil || dropped {
		t.Errorf("a second drop = %v, %v", dropped, err)
	}
}
