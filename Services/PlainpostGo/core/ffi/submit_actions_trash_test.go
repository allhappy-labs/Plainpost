package ffi

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// Finding 3 of the slice 5 security review: an agent's move to "Deleted Items" on an account that also has "Trash"
// (neither flagged), and a move on an account with no cached mailboxes, asked nothing; both are Trash for the policy
// now.
func TestAnAgentsMoveToAnUnflaggedOrUnknownTrashAsks(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "m1", 41)
	move := func(callID uint64, destination string) api.ActionResult {
		return actionResult(t, perform(t, handle, events, callID, map[string]any{"action": map[string]any{"kind": "mail.move", "messageIDs": []string{"m1"},
			"destination": destination}, "actor": askMail, "context": present, "idempotencyKey": actionKey}))
	}
	if got := move(1, "Trash"); got.Status != api.ActionResultStatusNeedsConfirmation || *got.Reason != "trash" {
		t.Fatalf("no cached mailboxes: %+v", got)
	}
	if err := db.ExecForTest(context.Background(), `INSERT INTO mailboxes (id, account_id, name, path) VALUES
		('mb-inbox', ?, 'Inbox', 'INBOX'), ('mb-trash', ?, 'Trash', 'Trash'), ('mb-deleted', ?, 'Deleted Items', 'Deleted Items'),
		('mb-work', ?, 'Work', 'Work')`, undoAccount, undoAccount, undoAccount, undoAccount); err != nil {
		t.Fatal(err)
	}
	if got := move(2, "Deleted Items"); got.Status != api.ActionResultStatusNeedsConfirmation || *got.Reason != "trash" {
		t.Fatalf("Deleted Items beside Trash: %+v", got)
	}
	if got := move(3, "Work"); got.Verdict != api.ActionResultVerdictAllow || got.Card != nil {
		t.Fatalf("an ordinary folder asks: %+v", got)
	}
}
