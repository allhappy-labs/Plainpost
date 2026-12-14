package ffi

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/actions"
	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// PerformAction over a seeded writer store (agent-actions slice 5): the store-first placements with one undo entry,
// the confirmation round trip, the policy's refusals, labels, routing a Node-backed account, and the catalogue.
// calls-actions.json pins what a fresh core answers.

const (
	actionKey      = "5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69"
	otherActionKey = "6a1d3b7f-9c2e-4d4f-8b80-2f3e4d5c6b7a"
)

func targetOperation(key, id string) string {
	return router.OperationIDDerivedFrom("plainpost.action.target\x00" + key + "\x00" + id)
}

func seedTrashFolder(t *testing.T, db *sqlite.DB) {
	t.Helper()
	if err := db.ExecForTest(context.Background(), `INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES
		('mb-inbox', ?, 'Inbox', 'INBOX', '\Inbox'), ('mb-trash', ?, 'Trash', 'Trash', '\Trash')`, undoAccount, undoAccount); err != nil {
		t.Fatal(err)
	}
}

func perform(t *testing.T, handle int64, events *recorder, callID uint64, request map[string]any) api.ResponseEnvelope {
	t.Helper()
	request["kind"] = "PerformAction"
	return submitIntent(t, handle, events, callID, request)
}

func actionResult(t *testing.T, response api.ResponseEnvelope) api.ActionResult {
	t.Helper()
	if !response.Ok || response.Result.ActionResult == nil {
		t.Fatalf("PerformAction = %+v (error %+v)", response, response.Error)
	}
	return *response.Result.ActionResult
}

var (
	person  = map[string]any{"origin": "human", "surface": "ui"}
	askMail = map[string]any{"origin": "agent", "surface": "agent_chat", "runID": "run-1"}
	present = map[string]any{"attended": true, "tainted": false}
)

// A person's archive of three messages is journaled and shown at once, under one undo entry over the three changes;
// its inverse moves them back; a re-submit of the same key journals nothing twice; Undo cancels all three.
func TestPerformActionArchivesStoreFirstUnderOneUndoEntry(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	for i, id := range []string{"m1", "m2", "m3"} {
		seedDirectMessage(t, db, id, 41+i)
	}
	request := map[string]any{"action": map[string]any{"kind": "mail.archive", "messageIDs": []string{"m1", "m2", "m3"}},
		"actor": person, "context": present, "idempotencyKey": actionKey, "undoWindowMs": 600000, "undoTitle": "Archived 3 conversations"}
	result := actionResult(t, perform(t, handle, events, 1, request))
	if result.Status != api.ActionResultStatusQueued || result.Verdict != api.ActionResultVerdictAllow || result.Reason != nil ||
		result.LeavesAt == nil || result.Untrusted || len(result.Targets) != 3 {
		t.Fatalf("result %+v", result)
	}
	for i, target := range result.Targets {
		id := []string{"m1", "m2", "m3"}[i]
		if target.ID != id || target.Outcome != api.ActionTargetResultOutcomeQueued || target.OperationID == nil ||
			*target.OperationID != targetOperation(actionKey, id) || *target.AccountID != undoAccount {
			t.Fatalf("target %d %+v", i, target)
		}
		if inboxCopies(t, db, id) != 0 {
			t.Fatalf("%s isn't shown archived at once", id)
		}
	}
	if result.Undo == nil || result.Undo.UndoEntryID == nil {
		t.Fatalf("undo %+v", result.Undo)
	}
	inverse, _ := json.Marshal(result.Undo.Actions)
	if want := `[{"kind":"mail.move","messageIDs":["m1","m2","m3"],"destination":"INBOX","shownIn":"Archive"}]`; string(inverse) != want {
		t.Fatalf("inverse %s, want %s", inverse, want)
	}
	stack := undoStack(t, handle)
	if len(stack) != 1 || stack[0].ID != *result.Undo.UndoEntryID || stack[0].Title != "Archived 3 conversations" || len(stack[0].OperationIDs) != 3 {
		t.Fatalf("stack %+v", stack)
	}
	if mailboxChangedFor(events, undoAccount) == 0 {
		t.Fatal("no MailboxChanged after the journal writes")
	}

	again := actionResult(t, perform(t, handle, events, 2, request))
	if !reflect.DeepEqual(again.Targets, result.Targets) || again.Undo == nil || again.Undo.UndoEntryID == nil || *again.Undo.UndoEntryID != *result.Undo.UndoEntryID {
		t.Fatalf("re-submit %+v, first %+v", again, result)
	}
	if stack := undoStack(t, handle); len(stack) != 1 || len(stack[0].OperationIDs) != 3 {
		t.Fatalf("a re-submit changed the stack: %+v", stack)
	}

	undone := submitIntent(t, handle, events, 3, map[string]any{"kind": "Undo", "entryID": *result.Undo.UndoEntryID, "actor": person})
	if !undone.Ok || len(undone.Result.UndoResult.Steps) != 3 {
		t.Fatalf("Undo = %+v (error %+v)", undone, undone.Error)
	}
	for _, step := range undone.Result.UndoResult.Steps {
		if step.UndoneBy != api.UndoStepUndoneByCancel {
			t.Fatalf("step %+v", step)
		}
	}
	for _, id := range []string{"m1", "m2", "m3"} {
		if inboxCopies(t, db, id) != 1 {
			t.Fatalf("%s isn't back after Undo", id)
		}
	}
}

// Ask Mail's trash asks first (O1 B: trash always confirms): the card and a token, nothing changed. The app's executor
// re-submits with the person's narrowed selection and the change runs on that alone. A token is bound to its action
// and its actor.
func TestPerformActionConfirmationRoundTrip(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedTrashFolder(t, db)
	seedDirectMessage(t, db, "m1", 41)
	seedDirectMessage(t, db, "m2", 42)
	action := map[string]any{"kind": "mail.trash", "messageIDs": []string{"m1", "m2"}}
	asked := actionResult(t, perform(t, handle, events, 1, map[string]any{"action": action, "actor": askMail, "context": present,
		"idempotencyKey": actionKey, "undoWindowMs": 4000}))
	if asked.Status != api.ActionResultStatusNeedsConfirmation || asked.Verdict != api.ActionResultVerdictConfirm || *asked.Reason != "trash" ||
		asked.Card == nil || asked.Card.TargetCount != 2 || asked.Card.Trash == nil || !*asked.Card.Trash || asked.ConfirmationToken == nil ||
		asked.ConfirmationExpiresAt == nil || len(asked.Targets) != 0 || asked.Undo != nil {
		t.Fatalf("asked %+v", asked)
	}
	if inboxCopies(t, db, "m1") != 1 || inboxCopies(t, db, "m2") != 1 {
		t.Fatal("a card changed mail")
	}
	token := *asked.ConfirmationToken

	refusals := []struct {
		name    string
		request map[string]any
		reason  string
	}{
		{"a forged token", map[string]any{"action": action, "actor": askMail, "approval": map[string]any{"confirmationToken": "AAAA"}}, actions.ReasonConfirmationInvalid},
		{"another run's token", map[string]any{"action": action, "actor": map[string]any{"origin": "agent", "surface": "agent_chat", "runID": "run-2"},
			"approval": map[string]any{"confirmationToken": token}}, actions.ReasonConfirmationInvalid},
		{"another action's token", map[string]any{"action": map[string]any{"kind": "mail.trash", "messageIDs": []string{"m1"}}, "actor": askMail,
			"approval": map[string]any{"confirmationToken": token}}, actions.ReasonConfirmationInvalid},
		{"a selection beyond the card", map[string]any{"action": action, "actor": askMail,
			"approval": map[string]any{"confirmationToken": token, "selection": []string{"m1", "m9"}}}, actions.ReasonSelectionNotSubset},
	}
	for i, refusal := range refusals {
		refusal.request["context"], refusal.request["idempotencyKey"] = present, otherActionKey
		got := actionResult(t, perform(t, handle, events, uint64(10+i), refusal.request))
		if got.Status != api.ActionResultStatusDenied || got.Reason == nil || *got.Reason != refusal.reason || len(got.Targets) != 0 {
			t.Fatalf("%s: %+v", refusal.name, got)
		}
	}

	approved := actionResult(t, perform(t, handle, events, 2, map[string]any{"action": action, "actor": askMail, "context": present,
		"idempotencyKey": actionKey, "undoWindowMs": 4000, "approval": map[string]any{"confirmationToken": token, "selection": []string{"m2"}}}))
	if approved.Status != api.ActionResultStatusQueued || approved.Verdict != api.ActionResultVerdictConfirm || len(approved.Targets) != 1 ||
		approved.Targets[0].ID != "m2" || approved.ConfirmationToken != nil {
		t.Fatalf("approved %+v", approved)
	}
	if inboxCopies(t, db, "m1") != 1 || inboxCopies(t, db, "m2") != 0 {
		t.Fatal("the narrowed selection wasn't what ran")
	}
	inverse, _ := json.Marshal(approved.Undo.Actions)
	if want := `[{"kind":"mail.move","messageIDs":["m2"],"destination":"INBOX","shownIn":"Trash"}]`; string(inverse) != want {
		t.Fatalf("inverse %s, want %s", inverse, want)
	}
}

// A trash on a Direct account with no Trash folder fails each target with the text to show, and changes nothing.
func TestPerformActionTrashWithoutATrashFolderFailsWithItsText(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "m1", 41)
	result := actionResult(t, perform(t, handle, events, 1, map[string]any{"action": map[string]any{"kind": "mail.trash", "messageIDs": []string{"m1"}},
		"actor": person, "context": present, "idempotencyKey": actionKey}))
	if result.Status != api.ActionResultStatusFailed || result.Targets[0].Failure == nil ||
		*result.Targets[0].Failure != "This account has no Trash mailbox, so the message wasn't deleted." || result.Undo != nil {
		t.Fatalf("result %+v", result)
	}
	if inboxCopies(t, db, "m1") != 1 {
		t.Fatal("a refused trash changed mail")
	}
}

// The policy's refusals come back as results that change nothing: an unattended tainted agent's change waits for a
// person (queue, held in the approval queue: submit_approvals_test.go), an origin this build doesn't know is denied, an
// outside agent without a grant is denied, and one with a grant runs at most 25 changes.
func TestPerformActionPolicyRefusals(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "m1", 41)
	archive := map[string]any{"kind": "mail.archive", "messageIDs": []string{"m1"}}
	reader, changer := testAgentKey(t, "reader"), testAgentKey(t, "changer")
	readOnly := issueGrant(t, handle, issueKey, reader, nil, "read")
	grant := issueGrant(t, handle, otherIssueKey, changer, nil, "read", "change")
	cases := []struct {
		name    string
		actor   map[string]any
		context map[string]any
		sign    func(map[string]any) map[string]any
		verdict api.ActionResultVerdict
		reason  string
	}{
		{"unattended tainted", map[string]any{"origin": "agent", "runID": "run-1"}, map[string]any{"attended": false, "tainted": true}, nil, api.ActionResultVerdictQueue, "tainted_change"},
		{"unknown origin", map[string]any{"origin": "robot"}, present, nil, api.ActionResultVerdictDeny, "unknown_origin"},
		{"external without a grant", map[string]any{"origin": "agent", "surface": "mcp"}, present, nil, api.ActionResultVerdictDeny, "grant_required"},
		{"a grant without change", map[string]any{"origin": "agent", "surface": "mcp"}, present, func(r map[string]any) map[string]any {
			return signRequest(t, r, readOnly.GrantID, reader, 1, time.Now())
		}, api.ActionResultVerdictDeny, "capability_not_granted"},
	}
	for i, c := range cases {
		request := map[string]any{"action": archive, "actor": c.actor, "context": c.context, "idempotencyKey": actionKey}
		if c.sign != nil {
			request = c.sign(request)
		}
		got := actionResult(t, perform(t, handle, events, uint64(1+i), request))
		want := api.ActionResultStatusDenied
		if c.verdict == api.ActionResultVerdictQueue {
			want = api.ActionResultStatusWaitingForApproval
		}
		if got.Status != want || got.Verdict != c.verdict || got.Reason == nil || *got.Reason != c.reason {
			t.Fatalf("%s: %+v", c.name, got)
		}
		if inboxCopies(t, db, "m1") != 1 {
			t.Fatalf("%s changed mail", c.name)
		}
	}
	external := actionResult(t, perform(t, handle, events, 9, signRequest(t, map[string]any{"action": archive, "actor": map[string]any{"origin": "agent", "surface": "mcp"},
		"context": present, "idempotencyKey": actionKey, "undoWindowMs": 4000}, grant.GrantID, changer, 1, time.Now())))
	if external.Status != api.ActionResultStatusQueued || external.Verdict != api.ActionResultVerdictAllow {
		t.Fatalf("external with a grant: %+v", external)
	}
}

// A label is a store write at once: done, its inverse a label_remove, no core undo entry; a missing target is
// notFound beside it (partial), and no stored target at all is not_found.
func TestPerformActionLabelsAndMissingTargets(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "m1", 41)
	if err := db.ExecForTest(context.Background(), `INSERT INTO mail_labels (id, title, normalized_title, created_at, updated_at)
		VALUES ('lbl-work', 'Work', 'work', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	result := actionResult(t, perform(t, handle, events, 1, map[string]any{"action": map[string]any{"kind": "mail.label_add",
		"messageIDs": []string{"m1", "m-gone"}, "labelID": "lbl-work"}, "actor": person, "context": present, "idempotencyKey": actionKey}))
	if result.Status != api.ActionResultStatusPartial || len(result.Targets) != 2 || result.Targets[0].Outcome != api.ActionTargetResultOutcomeDone ||
		result.Targets[0].OperationID != nil || result.Targets[1].Outcome != api.ActionTargetResultOutcomeNotFound {
		t.Fatalf("result %+v", result)
	}
	inverse, _ := json.Marshal(result.Undo.Actions)
	if want := `[{"kind":"mail.label_remove","messageIDs":["m1"],"labelID":"lbl-work"}]`; string(inverse) != want || result.Undo.UndoEntryID != nil {
		t.Fatalf("undo %s %+v", inverse, result.Undo)
	}
	states, err := db.ActionTargetStates(context.Background(), []string{"m1"})
	if err != nil || len(states) != 1 || !reflect.DeepEqual(states[0].LabelIDs, []string{"lbl-work"}) {
		t.Fatalf("states %+v, %v", states, err)
	}
	events.waitFor(t, "MailboxChanged", func(e api.EventEnvelope) bool { return e.Event.MailboxChanged != nil })

	none := perform(t, handle, events, 2, map[string]any{"action": map[string]any{"kind": "mail.flag", "messageIDs": []string{"m-gone"}},
		"actor": person, "context": present, "idempotencyKey": actionKey})
	if errorCode(none) != api.CoreErrorCodeNotFound {
		t.Fatalf("no stored target: %+v", none)
	}
	bad := perform(t, handle, events, 3, map[string]any{"action": map[string]any{"kind": "mail.flag", "messageIDs": []string{"m1", "m1"}},
		"actor": person, "context": present, "idempotencyKey": actionKey})
	if errorCode(bad) != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("a duplicate target: %+v", bad)
	}
	key := perform(t, handle, events, 4, map[string]any{"action": map[string]any{"kind": "mail.flag", "messageIDs": []string{"m1"}},
		"actor": person, "context": present, "idempotencyKey": "5F0C2A6E-8B1D-4C3E-9A7F-1E2D3C4B5A69"})
	if errorCode(key) != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("an upper-case key: %+v", key)
	}
}

// A Node-backed account's change takes the Node route inside the core: journaled and waiting for the Node (no
// client attached), where MailboxAction's caller had to pick PerformMailIntent.
func TestPerformActionRoutesANodeAccountInTheCore(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedNodeAccount(t, db, "node", "msg-1")
	result := actionResult(t, perform(t, handle, events, 1, map[string]any{"action": map[string]any{"kind": "mail.flag", "messageIDs": []string{"msg-1"}},
		"actor": person, "context": present, "idempotencyKey": actionKey}))
	if result.Status != api.ActionResultStatusQueued || len(result.Targets) != 1 || result.Targets[0].Outcome != api.ActionTargetResultOutcomeQueued {
		t.Fatalf("result %+v", result)
	}
	record := journaledIntent(t, db, targetOperation(actionKey, "msg-1"))
	if record.Kind != sqlite.MailIntentFlag || record.State != sqlite.MailIntentPending || record.Actor == nil ||
		*record.Actor != `{"origin":"human","surface":"ui"}` {
		t.Fatalf("journaled %+v", record)
	}
	catalog := callCore(t, handle, map[string]any{"kind": "ActionCatalog", "accountIDs": []string{intentAccount, undoAccount}})
	if !catalog.Ok || len(catalog.Result.ActionCatalogResult.Accounts) != 2 ||
		catalog.Result.ActionCatalogResult.Accounts[0].Route != api.ActionAccountAvailabilityRouteNode ||
		catalog.Result.ActionCatalogResult.Accounts[1].Route != api.ActionAccountAvailabilityRouteDirect {
		t.Fatalf("catalog %+v", catalog)
	}
}

// ActionCatalog names what a Direct account can't do once its folders are synced, and nothing before.
func TestActionCatalogAvailability(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	unsynced := callCore(t, handle, map[string]any{"kind": "ActionCatalog", "accountIDs": []string{undoAccount}})
	if !unsynced.Ok || len(unsynced.Result.ActionCatalogResult.Accounts[0].Unavailable) != 0 ||
		!reflect.DeepEqual(unsynced.Result.ActionCatalogResult.Entries, actions.CatalogEntries()) {
		t.Fatalf("unsynced %+v", unsynced)
	}
	if err := db.ExecForTest(context.Background(), `INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES ('mb-inbox', ?, 'Inbox', 'INBOX', '\Inbox')`, undoAccount); err != nil {
		t.Fatal(err)
	}
	synced := callCore(t, handle, map[string]any{"kind": "ActionCatalog", "accountIDs": []string{undoAccount}})
	got, _ := json.Marshal(synced.Result.ActionCatalogResult.Accounts)
	if want := `[{"accountID":"acc-direct","route":"direct","unavailable":[{"actionID":"mail.trash","reason":"no_trash_folder"},{"actionID":"mail.spam","reason":"no_junk_folder"}]}]`; string(got) != want {
		t.Fatalf("synced %s, want %s", got, want)
	}
}
