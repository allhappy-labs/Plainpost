package ffi

import (
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// Finding 4 of the slice 5 security review: Undo names its actor, is decided as that actor before anything is
// undone, and needs one.
func TestUndoIsDecidedAsWhoeverPressedIt(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "m1", 41)
	archived := actionResult(t, perform(t, handle, events, 1, map[string]any{"action": map[string]any{"kind": "mail.archive", "messageIDs": []string{"m1"}},
		"actor": askMail, "context": present, "idempotencyKey": actionKey, "undoWindowMs": 600000, "undoTitle": "Archived"}))
	entryID := *archived.Undo.UndoEntryID
	if missing := submitIntent(t, handle, events, 2, map[string]any{"kind": "Undo", "entryID": entryID}); errorCode(missing) != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("an Undo without its actor: %+v", missing)
	}
	outside := submitIntent(t, handle, events, 3, map[string]any{"kind": "Undo", "entryID": entryID, "actor": map[string]any{"origin": "agent", "surface": "mcp", "runID": "run-1"}})
	if errorCode(outside) != api.CoreErrorCodeForbidden || !strings.Contains(outside.Error.Message, "grant_required") {
		t.Fatalf("an outside agent's Undo: %+v", outside)
	}
	if inboxCopies(t, db, "m1") != 0 {
		t.Fatal("a refused Undo undid")
	}
	undone := submitIntent(t, handle, events, 4, map[string]any{"kind": "Undo", "entryID": entryID, "actor": person})
	if !undone.Ok || len(undone.Result.UndoResult.Steps) != 1 || inboxCopies(t, db, "m1") != 1 {
		t.Fatalf("a person's Undo: %+v (error %+v)", undone, undone.Error)
	}
}
