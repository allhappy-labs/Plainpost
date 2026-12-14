package router_test

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// A Sync Node account's read or unread shows at once, before it leaves, whether or not the Node answers: opening a
// message never waits on the Node, and a read the journal still has to deliver isn't a failure (the iPhone's open went
// to a Node handler that alerted "Unable to mark as read" when this device had no session for the account's Node).

// seen is the message's read state and its seen intent (nil: none).
func (w *world) seen(id string) (bool, *bool) {
	w.t.Helper()
	rows, err := w.db.DumpRows(w.ctx, `SELECT m.is_seen, i.desired_seen FROM messages m
		LEFT JOIN message_seen_intents i ON i.message_id = m.id WHERE m.id = ?`, id)
	if err != nil || len(rows) != 1 {
		w.t.Fatalf("seen %s: %v %v", id, rows, err)
	}
	var intent *bool
	if value, ok := rows[0]["desired_seen"].(int64); ok {
		desired := value == 1
		intent = &desired
	}
	return rows[0]["is_seen"].(int64) == 1, intent
}

func wantSeen(t *testing.T, w *world, id string, seen bool, intent *bool, label string) {
	t.Helper()
	gotSeen, gotIntent := w.seen(id)
	eq(t, gotSeen, seen, label+": read state")
	if (gotIntent == nil) != (intent == nil) || (gotIntent != nil && *gotIntent != *intent) {
		t.Fatalf("%s: seen intent %v, want %v", label, deref(gotIntent), deref(intent))
	}
}

func deref(value *bool) any {
	if value == nil {
		return nil
	}
	return *value
}

func TestANodeReadWhileTheNodeIsAwayShowsAtOnceAndWaits(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.sessions.setReachable(false)
	read := true
	d := w.perform(markRead, id)
	eq(t, d.Outcome, router.OutcomeWaitingForNode, "outcome")
	eq(t, w.state(d.OperationID), sqlite.MailIntentPending, "state")
	wantSeen(t, w, id, true, &read, "queued")
	w.sessions.setReachable(true)
	w.drain(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "delivered")
	wantSeen(t, w, id, true, &read, "confirmed (the mirror acknowledges the intent)")
}

func TestANodeUnreadWithNoSessionForItsNodeShowsAtOnce(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.sessions.setReachable(false)
	unread := false
	_ = w.perform(markRead, id)
	d := w.perform(markUnread, id)
	eq(t, d.Outcome, router.OutcomeWaitingForNode, "outcome")
	wantSeen(t, w, id, false, &unread, "queued unread")
}

func TestANodeReadTheNodeRefusesShowsTheProviderStateAgain(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.ScriptMutationStates("rejected")
	d := w.perform(markRead, id)
	eq(t, d.Outcome, router.OutcomeFailed, "outcome")
	wantSeen(t, w, id, false, nil, "refused")
}

func TestANodeReadCancelledInItsUndoWindowShowsTheProviderStateAgain(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	read := true
	d, err := w.router.PerformIntentWith(w.ctx, markRead, id, nil, router.IntentOptions{UndoWindow: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, w.state(d.OperationID), sqlite.MailIntentPending, "held in its window")
	wantSeen(t, w, id, true, &read, "shown in its window")
	if _, err := w.router.CancelIntent(w.ctx, d.OperationID); err != nil {
		t.Fatal(err)
	}
	wantSeen(t, w, id, false, nil, "cancelled")
}
