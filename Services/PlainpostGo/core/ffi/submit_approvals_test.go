package ffi

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/actions"
	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The approval queue through the core (agent-actions #71): a queue verdict is held, listed, and run or dropped on a
// person's answer; it expires; it survives a restart; an approval re-decides, so a grant revoked before it refuses.

var (
	// The app's own runner, unattended, after reading mail: its change is a queue verdict (tainted_change).
	unattendedAgent = map[string]any{"origin": "agent", "runID": "run-runner"} // TF-14: an agent names its run
	unattended      = map[string]any{"attended": false, "tainted": true}
)

func holdArchive(t *testing.T, handle int64, events *recorder, callID uint64, key string, ids ...string) api.ActionResult {
	t.Helper()
	request := map[string]any{"kind": "PerformAction", "action": map[string]any{"kind": "mail.archive", "messageIDs": ids},
		"actor": unattendedAgent, "context": unattended, "idempotencyKey": key, "undoWindowMs": 600000, "undoTitle": "Runner: Mark Done"}
	return actionResult(t, submitIntent(t, handle, events, callID, request))
}

func answerApproval(t *testing.T, handle int64, events *recorder, callID uint64, id, answer string, by map[string]any,
	selection []string) api.ResponseEnvelope {
	t.Helper()
	request := map[string]any{"kind": "AnswerActionApproval", "approvalID": id, "answer": answer, "answeredBy": by}
	if selection != nil {
		request["selection"] = selection
	}
	return submitIntent(t, handle, events, callID, request)
}

func approvals(t *testing.T, handle int64, request map[string]any) []api.ActionApprovalRecord {
	t.Helper()
	request["kind"] = "ActionApprovals"
	response := callRequest(t, handle, request)
	if !response.Ok || response.Result.ActionApprovalsResult == nil {
		t.Fatalf("ActionApprovals = %+v (error %+v)", response, response.Error)
	}
	return response.Result.ActionApprovalsResult.Approvals
}

func intentCount(t *testing.T, db *sqlite.DB) int {
	t.Helper()
	intents, err := db.MailIntents(context.Background(), undoAccount, sqlite.MailIntentPending, sqlite.MailIntentDispatching,
		sqlite.MailIntentAdmitted, sqlite.MailIntentConfirmed, sqlite.MailIntentUncertain, sqlite.MailIntentFailed)
	if err != nil {
		t.Fatal(err)
	}
	return len(intents)
}

// Held, listed with its card, announced; a retry holds it once; approved on a selection it runs as its proposer under
// its undo title, the record keeping the result; the same answer again answers the same; another is refused.
func TestAHeldChangeRunsOnAPersonsApproval(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	for i, id := range []string{"m1", "m2"} {
		seedDirectMessage(t, db, id, 41+i)
	}
	held := holdArchive(t, handle, events, 1, actionKey, "m1", "m2")
	if held.Status != api.ActionResultStatusWaitingForApproval || held.Verdict != api.ActionResultVerdictQueue || held.ApprovalID == nil ||
		*held.ApprovalID != actions.ApprovalIDFor(actionKey) || held.ApprovalExpiresAt == nil || len(held.Targets) != 0 ||
		held.Card == nil || held.Card.TargetCount != 2 {
		t.Fatalf("held %+v", held)
	}
	if n := intentCount(t, db); n != 0 {
		t.Fatalf("a held change journaled %d intents", n)
	}
	events.waitFor(t, "the hold's MailboxChanged", func(e api.EventEnvelope) bool {
		return e.Event.MailboxChanged != nil && e.Event.MailboxChanged.AccountID == undoAccount
	})
	if again := holdArchive(t, handle, events, 2, actionKey, "m1", "m2"); again.ApprovalID == nil || *again.ApprovalID != *held.ApprovalID {
		t.Fatalf("a retry %+v", again)
	}
	listed := approvals(t, handle, map[string]any{})
	if len(listed) != 1 || listed[0].State != api.ActionApprovalStateWaiting || listed[0].ActionID != "mail.archive" ||
		listed[0].Card.TargetCount != 2 || listed[0].Actor.Origin != api.ActionActorOriginAgent || len(listed[0].AccountIDs) != 1 ||
		listed[0].Reason == nil || *listed[0].Reason != "tainted_change" {
		t.Fatalf("listed %+v", listed)
	}

	callID := uint64(10)
	for _, refused := range []struct {
		by        map[string]any
		selection []string
		code      api.CoreErrorCode
	}{
		{askMail, nil, api.CoreErrorCodeForbidden},
		{mcpAgent, nil, api.CoreErrorCodeForbidden},
		{map[string]any{"origin": "human"}, nil, api.CoreErrorCodeForbidden},
		{person, []string{"m1", "m9"}, api.CoreErrorCodeInvalidRequest},
	} {
		callID++
		if response := answerApproval(t, handle, events, callID, *held.ApprovalID, "approve", refused.by, refused.selection); response.Ok ||
			response.Error.Code != refused.code {
			t.Fatalf("%v %v: %+v %+v", refused.by, refused.selection, response, response.Error)
		}
	}
	if n := intentCount(t, db); n != 0 {
		t.Fatalf("a refused answer journaled %d intents", n)
	}

	response := answerApproval(t, handle, events, 4, *held.ApprovalID, "approve", person, []string{"m1"})
	if !response.Ok {
		t.Fatalf("approve %+v", response.Error)
	}
	approved := response.Result.ActionApprovalAnswerResult.Approval
	if approved.State != api.ActionApprovalStateApproved || approved.Result == nil || len(approved.Result.Targets) != 1 ||
		approved.Result.Targets[0].ID != "m1" || approved.AnsweredBy == nil || approved.AnsweredBy.Origin != api.ActionActorOriginHuman {
		t.Fatalf("approved %+v", approved)
	}
	journaled := journaledIntent(t, db, *approved.Result.Targets[0].OperationID)
	if journaled.Actor == nil || *journaled.Actor != `{"origin":"agent","runID":"run-runner"}` {
		t.Fatalf("the run's actor %v", journaled.Actor)
	}
	// TF-14: the log has the person's approval and the run as the agent's (its run), once.
	logged := approvalActivity(t, db)
	if want := []string{"approval.approve human ui approval " + *held.ApprovalID, "mail.archive agent run-runner message m1"}; !reflect.DeepEqual(logged, want) {
		t.Fatalf("activity %v, want %v", logged, want)
	}
	if approved.Result.Undo == nil || approved.Result.Undo.UndoEntryID == nil {
		t.Fatalf("the run's undo %+v", approved.Result.Undo)
	}
	again := answerApproval(t, handle, events, 5, *held.ApprovalID, "approve", person, []string{"m1"})
	if !again.Ok || again.Result.ActionApprovalAnswerResult.Approval.Result == nil || intentCount(t, db) != 1 {
		t.Fatalf("the same answer again %+v, intents %d", again, intentCount(t, db))
	}
	if n := len(approvalActivity(t, db)); n != 2 {
		t.Fatalf("the same answer again logged more: %d entries", n)
	}
	if deny := answerApproval(t, handle, events, 6, *held.ApprovalID, "deny", person, nil); deny.Ok || deny.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("a deny after the approval %+v", deny)
	}
	if unknown := answerApproval(t, handle, events, 7, "9e8d7c6b-5a49-5382-9170-6f5e4d3c2b1a", "deny", person, nil); unknown.Ok ||
		unknown.Error.Code != api.CoreErrorCodeNotFound {
		t.Fatalf("unknown %+v", unknown)
	}
}

// Denied, nothing runs; expired, nothing runs and an approval answers expired; listed by state and by ID.
func TestAHeldChangeIsDroppedOnADenialOrItsExpiry(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	for i, id := range []string{"m1", "m2"} {
		seedDirectMessage(t, db, id, 41+i)
	}
	denied := holdArchive(t, handle, events, 1, actionKey, "m1")
	expiring := holdArchive(t, handle, events, 2, otherActionKey, "m2")
	response := answerApproval(t, handle, events, 3, *denied.ApprovalID, "deny", person, nil)
	if !response.Ok || response.Result.ActionApprovalAnswerResult.Approval.State != api.ActionApprovalStateDenied {
		t.Fatalf("deny %+v", response)
	}
	later := time.Now().Add(actions.ApprovalLifetime + time.Minute)
	lookup(handle).actionClock.Store(&later)
	if waiting := approvals(t, handle, map[string]any{"states": []string{"waiting"}}); len(waiting) != 0 {
		t.Fatalf("waiting after the expiry %+v", waiting)
	}
	if expired := approvals(t, handle, map[string]any{"approvalIDs": []string{*expiring.ApprovalID}}); len(expired) != 1 ||
		expired[0].State != api.ActionApprovalStateExpired {
		t.Fatalf("expired %+v", expired)
	}
	late := answerApproval(t, handle, events, 4, *expiring.ApprovalID, "approve", person, nil)
	if !late.Ok || late.Result.ActionApprovalAnswerResult.Approval.State != api.ActionApprovalStateExpired ||
		late.Result.ActionApprovalAnswerResult.Approval.Result != nil {
		t.Fatalf("approve after the expiry %+v", late)
	}
	if n := intentCount(t, db); n != 0 {
		t.Fatalf("a denied or expired change journaled %d intents", n)
	}
}

// The queue is durable: a held change outlives the core, and a person approves it after the restart.
func TestAHeldChangeSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	events := newRecorder()
	handle, db := openIntentCore(t, dir, events)
	seedDirectMessage(t, db, "m1", 41)
	held := holdArchive(t, handle, events, 1, actionKey, "m1")
	Close(handle)

	events = newRecorder()
	handle, db = openIntentCore(t, dir, events)
	listed := approvals(t, handle, map[string]any{})
	if len(listed) != 1 || listed[0].ApprovalID != *held.ApprovalID || listed[0].State != api.ActionApprovalStateWaiting {
		t.Fatalf("after the restart %+v", listed)
	}
	response := answerApproval(t, handle, events, 2, *held.ApprovalID, "approve", person, nil)
	if !response.Ok || response.Result.ActionApprovalAnswerResult.Approval.State != api.ActionApprovalStateApproved || intentCount(t, db) != 1 {
		t.Fatalf("approve after the restart %+v %d", *response.Result.ActionApprovalAnswerResult.Approval.Result, intentCount(t, db))
	}
}

// An outside agent's bulk change (more than 25) is held under its grant, labelled with it; a revoke before the
// approval refuses it when the person approves (decided again), and nothing runs. Per owner at most 25 wait.
func TestAnApprovalIsDecidedAgainSoARevokedGrantRefusesIt(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	ids := make([]string, 26)
	for i := range ids {
		ids[i] = fmt.Sprintf("m%d", i+1)
		seedDirectMessage(t, db, ids[i], 41+i)
	}
	key := testAgentKey(t, "agent")
	grant := issueGrant(t, handle, issueKey, key, nil, "change")
	request := signRequest(t, map[string]any{"action": map[string]any{"kind": "mail.archive", "messageIDs": ids}, "actor": mcpAgent,
		"context": unattended, "idempotencyKey": actionKey}, grant.GrantID, key, 1, time.Now())
	held := actionResult(t, submitIntent(t, handle, events, 1, request))
	if held.Status != api.ActionResultStatusWaitingForApproval || held.Reason == nil || *held.Reason != "bulk_change" {
		t.Fatalf("held %+v", held)
	}
	listed := approvals(t, handle, map[string]any{"approvalIDs": []string{*held.ApprovalID}})
	if len(listed) != 1 || listed[0].GrantLabel == nil || *listed[0].GrantLabel != "Claude Desktop" || listed[0].Actor.GrantID == nil ||
		*listed[0].Actor.GrantID != grant.GrantID || listed[0].UndoTitle == nil || *listed[0].UndoTitle != "Claude Desktop: mail.archive" {
		t.Fatalf("listed %+v", listed)
	}
	if revoked := callRequest(t, handle, map[string]any{"kind": "RevokeAgentGrant", "grantID": grant.GrantID, "revokedBy": person}); !revoked.Ok {
		t.Fatal(revoked.Error)
	}
	response := answerApproval(t, handle, events, 2, *held.ApprovalID, "approve", person, nil)
	if !response.Ok {
		t.Fatal(response.Error)
	}
	refused := response.Result.ActionApprovalAnswerResult.Approval
	if refused.State != api.ActionApprovalStateRefused || refused.Refusal == nil || *refused.Refusal != "grant_revoked" || refused.Result != nil {
		t.Fatalf("refused %+v", refused)
	}
	if n := intentCount(t, db); n != 0 {
		t.Fatalf("a refused approval journaled %d intents", n)
	}
}

// The queue is bounded per owner: the app's own runner may have at most 25 waiting (each a change of its own: an
// identical one is the one waiting); the next is denied.
func TestTheApprovalQueueIsBounded(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	for i := 0; i <= actions.MaxWaitingPerOwner; i++ {
		seedDirectMessage(t, db, fmt.Sprintf("m%d", i), 41+i)
	}
	for i := 0; i < actions.MaxWaitingPerOwner; i++ {
		key := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		if held := holdArchive(t, handle, events, uint64(i+1), key, fmt.Sprintf("m%d", i)); held.Status != api.ActionResultStatusWaitingForApproval {
			t.Fatalf("hold %d: %+v", i, held)
		}
	}
	full := holdArchive(t, handle, events, 100, thirdActionKey, fmt.Sprintf("m%d", actions.MaxWaitingPerOwner))
	if full.Status != api.ActionResultStatusDenied || full.Reason == nil || *full.Reason != actions.ReasonApprovalQueueFull {
		t.Fatalf("over the bound %+v", full)
	}
}

// S3: the card names what a person approves: each stored target's subject and sender (a target gone from the store
// left out), a label action's label, and a move's folder as its path on the account's own delimiter ("v1.2 notes"
// whole under "/"; a path the account hasn't cached unsplit). Listed and answered alike.
func TestAnApprovalCardNamesItsTargetsLabelAndFolder(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "m1", 41)
	seedDirectMessage(t, db, "m2", 42)
	ctx := context.Background()
	if err := db.ExecForTest(ctx, `UPDATE messages SET subject = 'Invoice <b>March</b>', from_display_name = 'Ann Example' WHERE id = 'm1'`); err != nil {
		t.Fatal(err)
	}
	if err := db.ExecForTest(ctx, `INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES
		('mb-notes', ?, 'v1.2 notes', 'Projects/v1.2 notes', NULL)`, undoAccount); err != nil {
		t.Fatal(err)
	}
	if err := db.ExecForTest(ctx, `INSERT INTO mail_labels (id, title, normalized_title, created_at, updated_at)
		VALUES ('lbl-receipts', 'Receipts', 'receipts', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	hold := func(callID uint64, key string, action map[string]any) api.ActionResult {
		t.Helper()
		return actionResult(t, submitIntent(t, handle, events, callID, map[string]any{"kind": "PerformAction", "action": action,
			"actor": unattendedAgent, "context": unattended, "idempotencyKey": key}))
	}
	moved := hold(1, actionKey, map[string]any{"kind": "mail.move", "messageIDs": []string{"m1", "m-gone", "m2"},
		"destination": "Projects/v1.2 notes"})
	labelled := hold(2, otherActionKey, map[string]any{"kind": "mail.label_add", "messageIDs": []string{"m2"}, "labelID": "lbl-receipts"})
	uncached := hold(3, thirdActionKey, map[string]any{"kind": "mail.move", "messageIDs": []string{"m2"}, "destination": "Old.v1.2 notes"})
	byID := map[string]api.ActionApprovalRecord{}
	for _, r := range approvals(t, handle, map[string]any{}) {
		byID[r.ApprovalID] = r
	}
	move := byID[*moved.ApprovalID]
	if len(move.Targets) != 2 || move.Targets[0].MessageID != "m1" || move.Targets[0].Subject != "Invoice <b>March</b>" ||
		move.Targets[0].FromName == nil || *move.Targets[0].FromName != "Ann Example" || move.Targets[0].FromEmail != "a@example.test" ||
		move.Targets[0].AccountID != undoAccount || move.Targets[1].MessageID != "m2" || move.Targets[1].FromName != nil {
		t.Fatalf("the move's targets %+v", move.Targets)
	}
	if len(move.DestinationPath) != 2 || move.DestinationPath[0] != "Projects" || move.DestinationPath[1] != "v1.2 notes" {
		t.Fatalf("the move's folder %q", move.DestinationPath)
	}
	if label := byID[*labelled.ApprovalID]; label.LabelTitle == nil || *label.LabelTitle != "Receipts" || len(label.Targets) != 1 {
		t.Fatalf("the label's card %+v", label)
	}
	if other := byID[*uncached.ApprovalID]; len(other.DestinationPath) != 1 || other.DestinationPath[0] != "Old.v1.2 notes" {
		t.Fatalf("an uncached folder %q", other.DestinationPath)
	}
	response := answerApproval(t, handle, events, 4, *labelled.ApprovalID, "deny", person, nil)
	if !response.Ok || response.Result.ActionApprovalAnswerResult.Approval.LabelTitle == nil ||
		len(response.Result.ActionApprovalAnswerResult.Approval.Targets) != 1 {
		t.Fatalf("the answer's card %+v", response)
	}
}

// Nit: the queue is bounded per grant (MaxWaitingPerOwner), so one client at its bound holds no more while another
// client still can.
func TestOneClientAtItsBoundDoesntBlockAnother(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	ids := make([]string, actions.MaxWaitingPerOwner+3)
	for i := range ids {
		ids[i] = fmt.Sprintf("m%d", i+1)
		seedDirectMessage(t, db, ids[i], 41+i)
	}
	first, second := testAgentKey(t, "agent"), testAgentKey(t, "other agent")
	firstGrant := issueGrant(t, handle, issueKey, first, nil, "change")
	secondGrant := issueGrant(t, handle, "2f8e6d4c-3b1a-4c9e-8d7f-6a5b4c3d2e1f", second, nil, "change")
	callID := uint64(0)
	// Proposal n archives every message but the nth: a bulk change, held, and none another's identical proposal.
	hold := func(grant string, key *ecdsa.PrivateKey, n int) api.ActionResult {
		t.Helper()
		callID++
		targets := append(append([]string{}, ids[:n]...), ids[n+1:]...)
		request := signRequest(t, map[string]any{"action": map[string]any{"kind": "mail.archive", "messageIDs": targets},
			"actor": mcpAgent, "context": unattended, "idempotencyKey": fmt.Sprintf("00000000-0000-4000-8000-%012d", callID)},
			grant, key, int64(callID), time.Now())
		return actionResult(t, submitIntent(t, handle, events, callID, request))
	}
	for n := 0; n < actions.MaxWaitingPerOwner; n++ {
		if held := hold(firstGrant.GrantID, first, n); held.Status != api.ActionResultStatusWaitingForApproval {
			t.Fatalf("hold %d: %+v", n, held)
		}
	}
	if full := hold(firstGrant.GrantID, first, actions.MaxWaitingPerOwner); full.Status != api.ActionResultStatusDenied ||
		full.Reason == nil || *full.Reason != actions.ReasonApprovalQueueFull {
		t.Fatalf("the client over its bound %+v", full)
	}
	if other := hold(secondGrant.GrantID, second, actions.MaxWaitingPerOwner+1); other.Status != api.ActionResultStatusWaitingForApproval {
		t.Fatalf("another client %+v", other)
	}
}

// approvalActivity is the log as "action origin run-or-surface targetKind targetID", oldest first.
func approvalActivity(t *testing.T, db *sqlite.DB) []string {
	t.Helper()
	var out []string
	for _, entry := range activityLog(t, db) {
		who := entry.Actor.RunID
		if who == "" {
			who = entry.Actor.Surface
		}
		out = append(out, strings.Join([]string{entry.Action, string(entry.Actor.Origin), who, entry.Target.Kind, entry.Target.ID}, " "))
	}
	return out
}
