package ffi

import (
	"context"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/actions"
	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The slice 5 security review (2026-11-21) over a real writer core: each test failed before its fix.

const thirdActionKey = "7b2e4c80-ad3f-4e50-9c91-3f4e5d6c7b8a"

// Finding 1: Ask Mail proposed trash m1+m2 and the person kept m2. Re-submitting the token under a new key with
// selection [m1] executed m1; now the token is spent by its key and selection.
func TestAnApprovedTokenCannotBeReplayedForAnotherSelection(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedTrashFolder(t, db)
	seedDirectMessage(t, db, "m1", 41)
	seedDirectMessage(t, db, "m2", 42)
	action := map[string]any{"kind": "mail.trash", "messageIDs": []string{"m1", "m2"}}
	asked := actionResult(t, perform(t, handle, events, 1, map[string]any{"action": action, "actor": askMail, "context": present,
		"idempotencyKey": actionKey, "undoWindowMs": 4000}))
	token := *asked.ConfirmationToken
	approve := func(callID uint64, key string, selection []string) api.ActionResult {
		approval := map[string]any{"confirmationToken": token}
		if selection != nil {
			approval["selection"] = selection
		}
		return actionResult(t, perform(t, handle, events, callID, map[string]any{"action": action, "actor": askMail, "context": present,
			"idempotencyKey": key, "undoWindowMs": 4000, "approval": approval}))
	}
	if got := approve(2, actionKey, []string{"m2"}); got.Status != api.ActionResultStatusQueued {
		t.Fatalf("approved %+v", got)
	}
	for i, replay := range []struct {
		key       string
		selection []string
	}{{otherActionKey, []string{"m1"}}, {thirdActionKey, nil}, {actionKey, []string{"m1"}}} {
		got := approve(uint64(10+i), replay.key, replay.selection)
		if got.Status != api.ActionResultStatusDenied || got.Reason == nil || *got.Reason != actions.ReasonConfirmationInvalid || len(got.Targets) != 0 {
			t.Fatalf("replay %+v: %+v", replay, got)
		}
	}
	if inboxCopies(t, db, "m1") != 1 {
		t.Fatal("a replayed token trashed the message the person kept")
	}
	if got := approve(3, actionKey, []string{"m2"}); got.Status != api.ActionResultStatusQueued {
		t.Fatalf("the approval's own retry: %+v", got)
	}
}

// Finding 2: a person's archive of m1 under K and Ask Mail's flag of m2 under K became one undo entry; now the key is
// bound to the first, and the second is invalid_request with nothing journaled.
func TestAnIdempotencyKeyCannotJoinAnotherActionToItsUndoEntry(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "m1", 41)
	seedDirectMessage(t, db, "m2", 42)
	first := actionResult(t, perform(t, handle, events, 1, map[string]any{"action": map[string]any{"kind": "mail.archive", "messageIDs": []string{"m1"}},
		"actor": person, "context": present, "idempotencyKey": actionKey, "undoWindowMs": 600000, "undoTitle": "Archived"}))
	if first.Undo == nil || first.Undo.UndoEntryID == nil {
		t.Fatalf("first %+v", first)
	}
	reused := perform(t, handle, events, 2, map[string]any{"action": map[string]any{"kind": "mail.flag", "messageIDs": []string{"m2"}},
		"actor": askMail, "context": present, "idempotencyKey": actionKey, "undoWindowMs": 600000, "undoTitle": "Flagged"})
	if errorCode(reused) != api.CoreErrorCodeInvalidRequest || !strings.Contains(reused.Error.Message, "idempotencyKey") {
		t.Fatalf("a reused key: %+v", reused)
	}
	if stack := undoStack(t, handle); len(stack) != 1 || len(stack[0].OperationIDs) != 1 {
		t.Fatalf("stack %+v", stack)
	}
	if record, err := db.MailIntent(context.Background(), targetOperation(actionKey, "m2")); err != nil || record != nil {
		t.Fatalf("the reuse journaled %+v %v", record, err)
	}
}
