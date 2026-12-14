package router_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
)

// The scenarios of Tests/PlainpostNodeMailModeTests/MailIntentRouterTests.swift (MailIntentRouterTests,
// MailIntentRouterFixRoundTests, MailIntentRouterDeferralTests and MailIntentRouterOrderingTests), one Go test per
// Swift test, over router-v1's world (vector_test.go): a real core store, the fake Node, the scripted Direct route.
// Sends, archive batches, approved delivery and scheduled jobs are P6-r2's and not here. The Swift failpoints that
// make a journal write fail (setBeginFailpoint, setFailAfterDeferralsFailpoint) are a SQLite trigger here
// (failWrites): the write fails in the store as a busy database would.

const (
	markRead   = sqlite.MailIntentMarkRead
	markUnread = sqlite.MailIntentMarkUnread
	archive    = sqlite.MailIntentArchive
	deleteKind = sqlite.MailIntentDelete
	flag       = sqlite.MailIntentFlag
	unflag     = sqlite.MailIntentUnflag
	move       = sqlite.MailIntentMove

	waitingMessage    = "Waiting for an earlier change to this message."
	unreachableReason = "Plainpost couldn't reach your mail server."
)

func scenario(t *testing.T, accounts ...string) *world {
	t.Helper()
	return newWorld(t, worldSetup{Accounts: accounts})
}

// rebuild replaces the world's router (a new process: nothing of the old one survives), attached to its sessions.
func (w *world) rebuild(change func(*router.Config)) *router.Router {
	cfg := router.Config{Store: w.db, Direct: w.direct, Clock: w.clock, OpenedAt: w.clock.Now(), Grants: w.grants,
		Sleep: func(context.Context, time.Duration) error { return nil }}
	if change != nil {
		change(&cfg)
	}
	w.router = router.New(cfg)
	w.router.Attach(w.sessions)
	return w.router
}

func zeroBackoff(cfg *router.Config) { cfg.Backoff = func(int) time.Duration { return 0 } }

func (w *world) seed(ref string, account int, linked bool) string {
	w.t.Helper()
	if err := w.seedMessage(ref, account, linked); err != nil {
		w.t.Fatal(err)
	}
	id, _ := w.message(ref)
	return id
}

func (w *world) newDraft(ref, body string) string {
	w.t.Helper()
	if err := w.makeDraft(ref, 0, body); err != nil {
		w.t.Fatal(err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.drafts[ref]
}

func (w *world) storeDraft(draft sqlite.DraftRecord) sqlite.DraftRecord {
	w.t.Helper()
	if _, _, err := w.db.SaveDraft(w.ctx, draft, nil); err != nil {
		w.t.Fatal(err)
	}
	return draft
}

func (w *world) performAs(kind sqlite.MailIntentKind, messageID string, folder *string, operationID string) router.Dispatch {
	w.t.Helper()
	d, err := w.router.PerformIntent(w.ctx, kind, messageID, folder, operationID)
	if err != nil {
		w.t.Fatalf("perform %s: %v", kind, err)
	}
	return d
}

func (w *world) perform(kind sqlite.MailIntentKind, messageID string) router.Dispatch {
	w.t.Helper()
	return w.performAs(kind, messageID, nil, "")
}

func (w *world) save(draftID string, draft *sqlite.DraftRecord, sendLater *router.SendLaterSave) router.Dispatch {
	w.t.Helper()
	d, err := w.router.SaveDraftIntent(w.ctx, draftID, draft, "", sendLater)
	if err != nil {
		w.t.Fatalf("save %s: %v", draftID, err)
	}
	return d
}

func (w *world) intent(operationID string) sqlite.MailIntentRecord {
	w.t.Helper()
	record, err := w.db.MailIntent(w.ctx, operationID)
	if err != nil || record == nil {
		w.t.Fatalf("intent %s: %v %v", operationID, record, err)
	}
	return *record
}

func (w *world) state(operationID string) sqlite.MailIntentState {
	w.t.Helper()
	return w.intent(operationID).State
}

func (w *world) allIntents(account int) []sqlite.MailIntentRecord {
	w.t.Helper()
	rows, err := w.db.MailIntents(w.ctx, w.accounts[account], allStates()...)
	if err != nil {
		w.t.Fatal(err)
	}
	return rows
}

func (w *world) drain(account int)  { w.router.DispatchPending(w.ctx, w.accounts[account]) }
func (w *world) settle(account int) { w.router.SettleAdmitted(w.ctx, w.accounts[account]) }

func (w *world) mustFlip(account int, mode string) {
	w.t.Helper()
	if err := w.flip(account, mode); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) advance(seconds float64) {
	w.clock.Advance(time.Duration(seconds * float64(time.Second)))
}

// journal journals a row directly (a row an earlier dispatcher left), at the scenario clock plus offset.
func (w *world) journal(operationID string, kind sqlite.MailIntentKind, messageID string, offset float64) {
	w.t.Helper()
	at := w.clock.Now().Add(time.Duration(offset * float64(time.Second)))
	op := map[string]any{"kind": "JournalMailIntent", "operationID": operationID, "accountID": w.accounts[0], "intentKind": kind,
		"now": sqlite.TimeSeconds(at)}
	if messageID != "" {
		op["messageID"] = messageID
	}
	if _, err := w.apply(sqlite.FamilyJournal, op, at); err != nil {
		w.t.Fatal(err)
	}
}

// failWrites makes every journal update matching when fail as a busy database would; the returned func lifts it.
func (w *world) failWrites(name, when string) func() {
	w.t.Helper()
	if err := w.db.ExecForTest(w.ctx, `CREATE TRIGGER `+name+` BEFORE UPDATE ON mail_intent_journal WHEN `+when+
		` BEGIN SELECT RAISE(ABORT, 'test: database is busy'); END`); err != nil {
		w.t.Fatal(err)
	}
	return func() {
		if err := w.db.ExecForTest(w.ctx, `DROP TRIGGER `+name); err != nil {
			w.t.Fatal(err)
		}
	}
}

// failBegin is setBeginFailpoint for one row ("" every row).
func (w *world) failBegin(name, operationID string) func() {
	when := `OLD.state = 'pending' AND NEW.state = 'dispatching'`
	if operationID != "" {
		when += ` AND NEW.operation_id = '` + operationID + `'`
	}
	return w.failWrites(name, when)
}

// retain is the session's retained answer to key (FakeNodeMailServer.retainAnswer).
func (w *world) retain(key, state string) {
	body, _ := json.Marshal(map[string]string{"idempotencyKey": key, "kind": "node-sync.mutation-result.v1", "state": state})
	w.sessions.transport.Retain(&nodeclient.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: body})
}

// accepted decodes the operation the Node accepted under key, with its variant as a map.
func (w *world) accepted(key string) (nodetest.Operation, map[string]any) {
	w.t.Helper()
	got, ok := w.node.Accepted(key)
	if !ok {
		w.t.Fatalf("the Node accepted nothing under %s (keys %v)", key, w.node.AcceptedIdempotencyKeys())
	}
	operation, err := nodetest.DecodeOperation(got.CanonicalOperation)
	if err != nil {
		w.t.Fatal(err)
	}
	variant := map[string]any{}
	if err := json.Unmarshal(operation.Variant, &variant); err != nil {
		w.t.Fatal(err)
	}
	return operation, variant
}

func decodeB64(t *testing.T, value any) string {
	t.Helper()
	text, _ := value.(string)
	for _, encoding := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.StdEncoding} {
		if raw, err := encoding.DecodeString(text); err == nil {
			return string(raw)
		}
	}
	t.Fatalf("not base64: %v", value)
	return ""
}

var operationIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func rekey(key string) string {
	return router.OperationIDDerivedFrom("plainpost.mail-intent.rekey\x00" + key)
}

func (w *world) postCount(prefix string) int {
	count := 0
	for _, request := range w.node.Requests() {
		if strings.HasPrefix(request, prefix) {
			count++
		}
	}
	return count
}

func eq[T any](t *testing.T, got, want T, what string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// goPerform runs PerformIntent in the background; the channel yields its result.
func (w *world) goPerform(kind sqlite.MailIntentKind, messageID string) <-chan heldResult {
	done := make(chan heldResult, 1)
	r := w.router
	go func() {
		d, err := r.PerformIntent(w.ctx, kind, messageID, nil, "")
		done <- heldResult{dispatch: d, err: err}
	}()
	return done
}

func await(t *testing.T, done <-chan heldResult) router.Dispatch {
	t.Helper()
	select {
	case outcome := <-done:
		if outcome.err != nil {
			t.Fatal(outcome.err)
		}
		return outcome.dispatch
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the change")
	}
	return router.Dispatch{}
}

func routeOf(r sqlite.MailIntentRecord) string {
	if r.Route == nil {
		return ""
	}
	return string(*r.Route)
}

// MARK: - Plan tests

// Each message change names its own Node change; nothing becomes a delete by default.
func TestEveryMessageKindMapsToItsOwnNodeChange(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	want := map[sqlite.MailIntentKind]string{markRead: "set_read", markUnread: "set_unread", archive: "archive", deleteKind: "delete",
		flag: "set_flagged", unflag: "set_unflagged", move: "move"}
	for _, kind := range []sqlite.MailIntentKind{markRead, markUnread, archive, deleteKind, flag, unflag, move,
		sqlite.MailIntentSaveDraft, sqlite.MailIntentSend, sqlite.MailIntentCredentialPush} {
		var folder *string
		if kind == move {
			folder = ptr("Receipts")
		}
		w.advance(1)
		d, err := w.router.PerformIntent(w.ctx, kind, id, folder, "")
		display, targets := want[kind]
		if !targets {
			if !errors.Is(err, router.ErrInvalidIntent) {
				t.Fatalf("%s: got %v, want invalidIntent", kind, err)
			}
			continue
		}
		if err != nil || d.Outcome != router.OutcomeConfirmed {
			t.Fatalf("%s: %+v %v", kind, d, err)
		}
		operation, variant := w.accepted(d.OperationID)
		eq(t, operation.DisplayKind, display, string(kind))
		eq(t, variant["messageIDs"], any([]any{"node-m1"}), string(kind)+" message")
		if kind == move {
			eq(t, variant["destinationMailboxPath"], any("Receipts"), "move folder")
		}
	}
	if _, err := w.router.PerformIntent(w.ctx, move, id, nil, ""); !errors.Is(err, router.ErrInvalidIntent) {
		t.Fatalf("a move names its folder: %v", err)
	}
}

// TF-13 on the Node route: a change PerformAction journaled for an agent run (or a rule) is signed as that actor,
// so the Node's activity log names the run, not the person; a change journaled with no actor is the person's own;
// an actor the Node's rules refuse fails the change: it is never signed as the person instead.
func TestANodeChangeIsSignedAsTheActorItWasJournaledFor(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	agent := `{"origin":"agent","runID":"run-7","surface":"agent_chat"}`
	d, err := w.router.PerformIntentWith(w.ctx, archive, id, nil, router.IntentOptions{Actor: &agent})
	if err != nil || d.Outcome != router.OutcomeConfirmed {
		t.Fatalf("agent archive: %+v %v", d, err)
	}
	operation, _ := w.accepted(w.intent(d.OperationID).IdempotencyKey)
	eq(t, operation.Actor, activity.OperationActor{Origin: activity.OriginAgent, RunID: "run-7", Surface: "agent_chat"}, "agent actor")

	w.advance(1)
	d = w.perform(markRead, id)
	operation, _ = w.accepted(w.intent(d.OperationID).IdempotencyKey)
	eq(t, operation.Actor, activity.Human(), "no journaled actor: the person's own")

	w.advance(1)
	runless := `{"origin":"agent","surface":"mcp"}`
	d, err = w.router.PerformIntentWith(w.ctx, flag, id, nil, router.IntentOptions{Actor: &runless})
	if err != nil || d.Outcome != router.OutcomeFailed || len(w.node.AcceptedIdempotencyKeys()) != 2 {
		t.Fatalf("an agent actor without its run must fail unsigned: %+v %v, accepted %v", d, err, w.node.AcceptedIdempotencyKeys())
	}
}

func TestAMoveJournalsItsFolderAndReachesTheNodeAsAMove(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	if _, err := w.router.PerformIntent(w.ctx, move, id, nil, ""); !errors.Is(err, router.ErrInvalidIntent) {
		t.Fatalf("a move without a folder: %v", err)
	}
	if _, err := w.router.PerformIntent(w.ctx, flag, id, ptr("Receipts"), ""); !errors.Is(err, router.ErrInvalidIntent) {
		t.Fatalf("a flag names no folder: %v", err)
	}
	d := w.performAs(move, id, ptr("Receipts"), "")
	record := w.intent(d.OperationID)
	eq(t, record.Kind, move, "kind")
	eq(t, record.ArchiveMailbox, ptr("Receipts"), "folder")
	operation, variant := w.accepted(record.IdempotencyKey)
	eq(t, operation.Kind, "move", "the Node got a move")
	eq(t, variant["destinationMailboxPath"], any("Receipts"), "path")
}

func TestMutationIsSignedForTheOwningAccountAndRejectedDoesNotFallBack(t *testing.T) {
	w := scenario(t, "node", "node")
	id := w.seed("m1", 1, true)
	eq(t, w.perform(archive, id).Outcome, router.OutcomeConfirmed, "archive")
	logical, _ := w.node.LastMutationLogical()
	eq(t, logical, nodetest.AccountLogical(1), "signed for account 1's mailbox")
	w.node.ScriptMutationStates("rejected")
	eq(t, w.perform(deleteKind, id).Outcome, router.OutcomeFailed, "rejected must fail")
	eq(t, len(w.direct.log()), 0, "direct calls")
}

func TestDispatchPendingSkipsLifecycleOwnedCredentialPushes(t *testing.T) {
	w := scenario(t, "fallback")
	w.journal("00000000-0000-4000-8000-000000000031", sqlite.MailIntentCredentialPush, "", 0)
	w.drain(0)
	eq(t, len(w.direct.log()), 0, "direct calls")
	rows, err := w.db.MailIntents(w.ctx, w.accounts[0], sqlite.MailIntentPending)
	if err != nil || len(rows) != 1 || rows[0].Kind != sqlite.MailIntentCredentialPush {
		t.Fatalf("pending rows %+v %v", rows, err)
	}
}

// MARK: - Journal first, one intent, idempotency key pass-through

func TestTheJournalRowExistsBeforeAnyNetworkCall(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	gate := w.node.Hold("/v1/mail/accounts")
	done := w.goPerform(markRead, id)
	waitFor(t, gate.Arrived(), "the catalog read")
	journaled := w.allIntents(0)
	if len(journaled) != 1 || journaled[0].Kind != markRead || journaled[0].State != sqlite.MailIntentPending {
		t.Fatalf("journaled %+v", journaled)
	}
	eq(t, w.node.MutationPostCount(), 0, "posts")
	gate.Release()
	eq(t, await(t, done).Outcome, router.OutcomeConfirmed, "outcome")
}

func TestOneIntentPerActionAndTheOperationIDIsTheNodeIdempotencyKey(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	d := w.perform(archive, id)
	eq(t, d.Outcome, router.OutcomeConfirmed, "outcome")
	rows := w.allIntents(0)
	if len(rows) != 1 || rows[0].OperationID != d.OperationID {
		t.Fatalf("rows %+v", rows)
	}
	if !operationIDPattern.MatchString(d.OperationID) {
		t.Fatalf("operation ID %q", d.OperationID)
	}
	eq(t, w.node.AcceptedIdempotencyKeys(), []string{d.OperationID}, "accepted keys")
	operation, variant := w.accepted(d.OperationID)
	eq(t, operation.IdempotencyKey, d.OperationID, "signed key")
	eq(t, operation.Kind, "archive", "signed kind")
	eq(t, variant["messageIDs"], any([]any{"node-m1"}), "signed message")
}

func TestALostAcknowledgementIsUncertainAndSettlesByReplayingTheExactRequestOnce(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.FailNextMutationAfterDispatch(1)
	w.sessions.failReconcile(1) // the immediate reconcile cannot reach the Node either
	d := w.perform(markRead, id)
	eq(t, d.Outcome, router.OutcomeUncertain, "outcome")
	eq(t, w.state(d.OperationID), sqlite.MailIntentUncertain, "state (waiting for the Node)")
	// A later settle replays the retained exact bytes; the Node dedupes by key.
	w.settle(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "settled")
	eq(t, w.node.MutationCount(), 1, "mutations")
	eq(t, w.signs.Load(), int64(1), "an uncertain intent is never re-encoded")
	eq(t, len(w.direct.log()), 0, "direct calls")
}

func TestAnImmediateReconcileSettlesALostAcknowledgement(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.FailNextMutationAfterDispatch(1)
	eq(t, w.perform(archive, id).Outcome, router.OutcomeConfirmed, "outcome")
	eq(t, w.node.MutationCount(), 1, "mutations")
	eq(t, w.node.MutationPostCount(), 1, "posts")
}

// Adapted: the Swift test is a send (P6-r2's); the rule it pins (a delivery_uncertain answer is uncertain, never
// failed, and never sent Direct) is resolve's, the same for a message change.
func TestDeliveryUncertainIsNeverRecordedAsFailed(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.ScriptMutationStates("delivery_uncertain")
	d := w.perform(archive, id)
	eq(t, d.Outcome, router.OutcomeUncertain, "outcome")
	eq(t, w.state(d.OperationID), sqlite.MailIntentUncertain, "state")
	w.mustFlip(0, "fallback")
	w.drain(0)
	eq(t, len(w.direct.log()), 0, "direct calls")
	eq(t, routeOf(w.intent(d.OperationID)), "node", "route")
}

func TestAnAdmittedIntentSettlesThroughItsRetainedRequest(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.ScriptMutationStates("pending")
	d := w.perform(deleteKind, id)
	eq(t, d.Outcome, router.OutcomeWaitingForNode, "outcome")
	eq(t, w.state(d.OperationID), sqlite.MailIntentAdmitted, "state")
	w.node.SettlePendingMutations("applied")
	w.settle(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "settled")
	eq(t, w.node.MutationCount(), 1, "mutations")
	eq(t, w.signs.Load(), int64(1), "signs")
}

func TestConcurrentDispatchersSendTheIntentOnce(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	gate := w.node.Hold("/v1/mail/accounts")
	done := w.goPerform(archive, id)
	waitFor(t, gate.Arrived(), "the catalog read")
	// The journaled intent is still pending; a second dispatcher takes it.
	w.drain(0)
	gate.Release()
	eq(t, await(t, done).Outcome, router.OutcomeConfirmed, "outcome")
	eq(t, w.node.MutationPostCount(), 1, "only the begin-dispatch winner sends")
	eq(t, w.node.MutationCount(), 1, "mutations")
}

func TestAnIntentIsAdmittedOnlyAfterTheNodeAnswers(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.ScriptMutationStates("pending")
	gate := w.node.Hold("/v1/mutations")
	done := w.goPerform(archive, id)
	waitFor(t, gate.Arrived(), "the mutation")
	rows := w.allIntents(0)
	if len(rows) != 1 || rows[0].State != sqlite.MailIntentDispatching || routeOf(rows[0]) != "node" {
		t.Fatalf("in flight %+v", rows)
	}
	gate.Release()
	eq(t, await(t, done).State, sqlite.MailIntentAdmitted, "state")
}

// MARK: - Retained receipts belong to their own intent

func TestASettledRetainedReceiptUpdatesItsOwnIntentAndNeverFailsTheNewAction(t *testing.T) {
	w := scenario(t, "node")
	first := w.seed("m1", 0, true)
	second := w.seed("m2", 0, true)
	w.node.ScriptMutationStates("pending")
	earlier := w.perform(archive, first)
	eq(t, w.state(earlier.OperationID), sqlite.MailIntentAdmitted, "earlier")
	// The Node settles the earlier operation as conflicted; the session replays its retained request on the next.
	w.retain(earlier.OperationID, "conflicted")
	later := w.perform(markRead, second)
	eq(t, later.Outcome, router.OutcomeConfirmed, "later outcome")
	eq(t, w.state(earlier.OperationID), sqlite.MailIntentFailed, "earlier settled")
	eq(t, w.state(later.OperationID), sqlite.MailIntentConfirmed, "later")
}

// MARK: - Stale epoch and 409

func TestAStaleEpochConflictIsResignedOnceUnderANewKey(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.AnswerNextMutationAsStaleEpoch()
	d := w.perform(archive, id)
	eq(t, d.Outcome, router.OutcomeConfirmed, "outcome")
	newKey := rekey(d.OperationID)
	eq(t, w.node.AcceptedIdempotencyKeys(), []string{d.OperationID, newKey}, "the re-signed operation uses a new key")
	eq(t, w.signs.Load(), int64(2), "signs")
	eq(t, w.intent(d.OperationID).IdempotencyKey, newKey, "journaled key")
	stored, _, err := w.db.MailIntentCanonicalOperation(w.ctx, d.OperationID)
	if err != nil || stored == nil {
		t.Fatalf("stored bytes %v", err)
	}
	operation, err := nodetest.DecodeOperation(stored)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, operation.IdempotencyKey, newKey, "stored key")
	eq(t, operation.AuthorityEpoch, uint64(2), "stored epoch")
}

func TestAConflictedReceiptWithoutAnEpochMoveFailsAndIsNotResigned(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.ScriptMutationStates("conflicted")
	eq(t, w.perform(archive, id).Outcome, router.OutcomeFailed, "outcome")
	eq(t, w.signs.Load(), int64(1), "signs")
	eq(t, len(w.direct.log()), 0, "direct calls")
}

func TestA409IsReplayedWithTheExactBytesAndThenIsUncertainNeverFailed(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	operationID := "00000000-0000-4000-8000-000000000051"
	w.node.BindKey(operationID, "applied")
	d := w.performAs(archive, id, nil, operationID)
	eq(t, d.Outcome, router.OutcomeUncertain, "outcome")
	eq(t, w.state(operationID), sqlite.MailIntentUncertain, "state")
	eq(t, w.node.MutationPostCount(), 2, "the exact bytes are replayed once")
	eq(t, w.signs.Load(), int64(1), "a 409 is never re-signed")
	w.mustFlip(0, "fallback")
	w.drain(0)
	eq(t, len(w.direct.log()), 0, "direct calls")
	// Its exact replay answers 409 again: it ends unconfirmed, never failed.
	w.mustFlip(0, "node")
	w.settle(0)
	eq(t, w.state(operationID), sqlite.MailIntentUnconfirmed, "settled")
}

// MARK: - Durable replay and the uncertain amendment

func TestAnAdmittedIntentSettlesAfterARestartFromItsStoredBytes(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.ScriptMutationStates("pending")
	d := w.perform(archive, id)
	eq(t, w.state(d.OperationID), sqlite.MailIntentAdmitted, "admitted")
	// A new process: nothing of the first router survives.
	w.rebuild(nil)
	w.node.SettlePendingMutations("applied")
	w.settle(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "settled")
	eq(t, w.node.MutationCount(), 1, "mutations")
	eq(t, w.signs.Load(), int64(1), "settled by replaying the stored bytes, never re-encoded")
}

func TestACrashedNodeDispatchSettlesFromItsStoredBytes(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.FailNextMutationAfterDispatch(1)
	w.sessions.failReconcile(1)
	d := w.perform(markRead, id)
	eq(t, d.Outcome, router.OutcomeUncertain, "outcome")
	// The session's retained answer is lost with the process.
	w.sessions.drainRetained()
	w.rebuild(nil)
	w.settle(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "settled")
	eq(t, w.node.MutationCount(), 1, "mutations")
}

func TestAnUncertainIntentFailsOnlyWhenItsExactReplayIsRejected(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.ScriptMutationStates("rejected")
	w.node.FailNextMutationAfterDispatch(1)
	w.sessions.failReconcile(1)
	d := w.perform(deleteKind, id)
	eq(t, w.state(d.OperationID), sqlite.MailIntentUncertain, "uncertain")
	w.sessions.drainRetained()
	w.settle(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentFailed, "failed by its exact replay")
}

func TestAnUncertainIntentWhoseReplayIsConflictedBecomesUnconfirmed(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.ScriptMutationStates("conflicted")
	w.node.FailNextMutationAfterDispatch(1)
	w.sessions.failReconcile(1)
	d := w.perform(archive, id)
	w.sessions.drainRetained()
	w.settle(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentUnconfirmed, "it may have taken effect")
}

// MARK: - Save stage

// Adapted: the Swift race is over a send whose save was lost (P6-r2's); the single flight it pins is settle's, so
// here two settle passes race for a standalone draft save whose answer was lost, after a restart.
func TestConcurrentSettlePassesNeverWorkOnOneRowAtOnce(t *testing.T) {
	w := scenario(t, "node")
	draftID := w.newDraft("d1", "Hello from the router test")
	w.node.FailNextMutationAfterDispatch(1)
	w.sessions.failReconcile(1)
	d := w.save(draftID, nil, nil)
	eq(t, w.state(d.OperationID), sqlite.MailIntentUncertain, "uncertain")
	w.sessions.drainRetained()
	w.rebuild(nil)
	gate := w.node.Hold("/v1/mutations")
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.settle(0)
	}()
	waitFor(t, gate.Arrived(), "the redone save")
	postsWhileHeld := w.node.MutationPostCount()
	w.settle(0)
	eq(t, w.node.MutationPostCount(), postsWhileHeld, "the second pass leaves the row to the first")
	gate.Release()
	waitFor(t, done, "the first settle")
	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "settled")
	eq(t, w.node.AcceptedKinds(), []string{"save_draft", "save_draft"}, "the save is redone once")
}

func sendLaterDraft(w *world, ref string, bcc []string) sqlite.DraftRecord {
	return sqlite.DraftRecord{ID: "drf_router_" + ref, AccountID: w.accounts[0], From: "user0@example.test", To: []string{"to@example.test"},
		Cc: []string{}, Bcc: bcc, Subject: "Router", BodyPlain: "Hi Ada", BodyMarkdown: ptr("**Hi** Ada"), CreatedBy: "local-user"}
}

func TestASendLaterSaveExpectsItsBaseRevisionAndCarriesTheMarkdownSource(t *testing.T) {
	w := scenario(t, "node")
	draft := w.storeDraft(sendLaterDraft(w, "later", []string{}))
	draft.Bcc = []string{"boss@example.test"}
	// The first upload: the Node's current revision, with the source.
	first := w.save(draft.ID, &draft, &router.SendLaterSave{CarriesMarkdown: true})
	eq(t, first.Outcome, router.OutcomeConfirmed, "first")
	_, variant := w.accepted(first.OperationID)
	eq(t, variant["expectedRevision"], any("0"), "first revision")
	eq(t, variant["bcc"], any([]any{"boss@example.test"}), "bcc")
	eq(t, decodeB64(t, variant["bodyMarkdown"]), "**Hi** Ada", "markdown")
	// An edit read at revision 2 saves there; one read at 0 (another device saved since) is refused.
	w.advance(1)
	stale := w.save(draft.ID, &draft, &router.SendLaterSave{BaseRevision: ptr("0"), CarriesMarkdown: true})
	eq(t, stale.Outcome, router.OutcomeFailed, "a stale based save must not overwrite")
	w.advance(1)
	based := w.save(draft.ID, &draft, &router.SendLaterSave{BaseRevision: ptr("2"), CarriesMarkdown: true})
	eq(t, based.Outcome, router.OutcomeConfirmed, "based")
	_, variant = w.accepted(based.OperationID)
	eq(t, variant["expectedRevision"], any("2"), "based revision")
	eq(t, decodeB64(t, variant["bodyMarkdown"]), "**Hi** Ada", "based markdown")
	// An ordinary save still signs today's bytes: no source.
	w.advance(1)
	ordinary := w.save(draft.ID, &draft, nil)
	_, variant = w.accepted(ordinary.OperationID)
	if _, has := variant["bodyMarkdown"]; has {
		t.Fatalf("an ordinary save carries no source: %v", variant)
	}
}

func TestASendLaterSaveRedoneAfterARestartKeepsItsBaseAndMarkdown(t *testing.T) {
	w := scenario(t, "node")
	draft := w.storeDraft(sendLaterDraft(w, "redo", []string{}))
	first := w.save(draft.ID, &draft, &router.SendLaterSave{CarriesMarkdown: true})
	eq(t, first.Outcome, router.OutcomeConfirmed, "first (the Node is at revision 2)")
	// The based save never reaches the Node, and this process forgets it.
	w.node.FailNextMutationBeforeDispatch(1)
	w.advance(1)
	based := w.save(draft.ID, &draft, &router.SendLaterSave{BaseRevision: ptr("2"), CarriesMarkdown: true})
	if based.Outcome == router.OutcomeConfirmed {
		t.Fatalf("based %+v", based)
	}
	record := w.intent(based.OperationID)
	eq(t, record.SendLaterBaseRevision, ptr("2"), "journaled base")
	eq(t, record.SendLaterCarriesMarkdown, true, "journaled markdown")
	w.rebuild(nil)
	w.settle(0)
	w.drain(0)
	record = w.intent(based.OperationID)
	eq(t, record.State, sqlite.MailIntentConfirmed, "settled")
	_, variant := w.accepted(record.IdempotencyKey)
	eq(t, variant["expectedRevision"], any("2"), "the redo expects the base, not the Node's current revision")
	eq(t, decodeB64(t, variant["bodyMarkdown"]), "**Hi** Ada", "and still carries the source")
}

func TestAStandaloneDraftSaveWithALostAnswerIsRedoneAfterARestart(t *testing.T) {
	w := scenario(t, "node")
	draftID := w.newDraft("d1", "Hello from the router test")
	w.node.FailNextMutationAfterDispatch(1)
	w.sessions.failReconcile(1)
	d := w.save(draftID, nil, nil)
	eq(t, w.state(d.OperationID), sqlite.MailIntentUncertain, "uncertain")
	eq(t, w.intent(d.OperationID).IdempotencyKey, d.OperationID, "the save key is journaled")
	w.sessions.drainRetained()
	w.rebuild(nil)
	w.settle(0)
	record := w.intent(d.OperationID)
	eq(t, record.State, sqlite.MailIntentConfirmed, "settled")
	eq(t, record.IdempotencyKey, rekey(d.OperationID), "redone under a fresh key")
}

func TestSettleNeverReplaysBytesSignedForAnotherNode(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	// The custody signs for another Node than the account's source names.
	w.custody.Enroll(w.accounts[0], nodetest.Enrollment{NodeAccountID: nodetest.VectorOperationAccount, ClientID: nodetest.VectorOperationClient,
		NodeID: nodetest.VectorOtherNode, TrustEpoch: 1, Endpoint: w.node.URL()})
	w.node.ScriptMutationStates("pending")
	d := w.perform(archive, id)
	eq(t, w.state(d.OperationID), sqlite.MailIntentAdmitted, "admitted")
	posts := w.node.MutationPostCount()
	w.settle(0)
	eq(t, w.node.MutationPostCount(), posts, "posts")
	eq(t, w.state(d.OperationID), sqlite.MailIntentAdmitted, "still admitted")
}

// pausedSessions pauses exactly one client lookup and answers unavailable after release (PausedRouterSessions);
// other lookups use the real sessions.
type pausedSessions struct {
	base    router.Sessions
	mu      sync.Mutex
	armed   bool
	arrived chan struct{}
	release chan struct{}
}

func (p *pausedSessions) pauseNextLookup() (arrived, release chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed, p.arrived, p.release = true, make(chan struct{}), make(chan struct{})
	return p.arrived, p.release
}

func (p *pausedSessions) Client(ctx context.Context, account, node string) (router.NodeClient, bool) {
	p.mu.Lock()
	if !p.armed {
		p.mu.Unlock()
		return p.base.Client(ctx, account, node)
	}
	p.armed = false
	arrived, release := p.arrived, p.release
	p.mu.Unlock()
	close(arrived)
	<-release
	return nil, false
}

// An unavailable head must stop its drain and reset its stall count, even while an independent row reports a
// different pending reason. (Swift counts the independent row's failed begins through its failpoint; a trigger
// can't count, so here the independent row is checked to stay pending without reaching the provider.)
func TestConcurrentRowsKeepTheirOwnPendingReason(t *testing.T) {
	for _, targetBlocked := range []bool{true, false} {
		t.Run(fmt.Sprintf("targetBlocked=%v", targetBlocked), func(t *testing.T) {
			w := scenario(t, "node", "node")
			first := w.seed("head", 0, true)
			second := w.seed("tail", 0, true)
			other := w.seed("other", 1, true)
			w.sessions.setReachable(false)
			head := w.perform(archive, first)
			w.advance(1)
			tail := w.perform(markRead, second)
			older := w.perform(markRead, other)
			w.advance(1)
			newer := w.perform(markUnread, other)
			w.sessions.setReachable(true)
			w.mustFlip(1, "fallback")
			paused := &pausedSessions{base: w.sessions}
			w.router.Attach(paused)
			if !targetBlocked {
				defer w.failBegin("fail_older", older.OperationID)()
			}
			for pass := 1; pass <= router.HeadStallPassLimit; pass++ {
				arrived, release := paused.pauseNextLookup()
				done := make(chan struct{})
				go func() {
					defer close(done)
					w.drain(0)
				}()
				waitFor(t, arrived, "the head's client lookup")
				kind, operationID := markRead, older.OperationID
				if targetBlocked {
					kind, operationID = markUnread, newer.OperationID
				}
				independent := w.performAs(kind, other, nil, operationID)
				eq(t, independent.State, sqlite.MailIntentPending, "independent row")
				if targetBlocked {
					eq(t, independent.Detail, waitingMessage, "independent detail")
				}
				eq(t, len(w.direct.log()), 0, "the independent row never reached the provider")
				close(release)
				waitFor(t, done, "the drain")
				eq(t, w.state(head.OperationID), sqlite.MailIntentPending, "head")
				eq(t, w.state(tail.OperationID), sqlite.MailIntentPending, fmt.Sprintf("unavailable head stops; pass %d must not skip or spend stall budget", pass))
			}
			// Only this row's actual transient failures count toward its bound.
			defer w.failBegin("fail_head", head.OperationID)()
			for pass := 1; pass < router.HeadStallPassLimit; pass++ {
				w.drain(0)
				eq(t, w.state(tail.OperationID), sqlite.MailIntentPending, "tail while the head may recover")
			}
			w.drain(0)
			eq(t, w.state(tail.OperationID), sqlite.MailIntentConfirmed, "tail")
			eq(t, w.state(head.OperationID), sqlite.MailIntentPending, "head")
			eq(t, w.state(older.OperationID), sqlite.MailIntentPending, "older")
			eq(t, w.state(newer.OperationID), sqlite.MailIntentPending, "newer")
		})
	}
}

func TestAPersistentlyStuckHeadRowStopsBlockingTheQueueWithoutFailing(t *testing.T) {
	w := scenario(t, "node")
	first := w.seed("m1", 0, true)
	second := w.seed("m2", 0, true)
	head := "00000000-0000-4000-8000-000000000061"
	defer w.failBegin("fail_head", head)()
	w.sessions.setReachable(false)
	w.performAs(archive, first, nil, head)
	w.advance(1)
	behind := w.perform(markRead, second)
	w.sessions.setReachable(true)
	for pass := 1; pass < router.HeadStallPassLimit; pass++ {
		w.drain(0)
		eq(t, w.state(behind.OperationID), sqlite.MailIntentPending, "order holds while the head may recover")
	}
	w.drain(0)
	eq(t, w.state(behind.OperationID), sqlite.MailIntentConfirmed, "behind")
	eq(t, w.state(head), sqlite.MailIntentPending, "the stuck row is never failed for it")
}

func TestAnUnrenderableDraftIsRefusedAndDoesNotBlockTheQueue(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	empty := w.storeDraft(sqlite.DraftRecord{ID: "drf_router_no_recipients", AccountID: w.accounts[0], From: "user0@example.test",
		To: []string{}, Cc: []string{}, Bcc: []string{}, Subject: "No one", BodyPlain: "body", CreatedBy: "local-user"})
	w.sessions.setReachable(false)
	save := w.save(empty.ID, nil, nil)
	w.advance(1)
	read := w.perform(markRead, id)
	w.sessions.setReachable(true)
	w.drain(0)
	refused := w.intent(save.OperationID)
	eq(t, refused.State, sqlite.MailIntentFailed, "refused")
	eq(t, routeOf(refused), "", "no route")
	eq(t, w.state(read.OperationID), sqlite.MailIntentConfirmed, "read")
}

func TestAStuckHeadNeverLetsALaterChangeToTheSameMessageOvertakeIt(t *testing.T) {
	w := scenario(t, "node")
	stuck := w.seed("stuck", 0, true)
	other := w.seed("free", 0, true)
	head := "00000000-0000-4000-8000-000000000071"
	defer w.failBegin("fail_head", head)()
	w.sessions.setReachable(false)
	w.performAs(markRead, stuck, nil, head)
	w.advance(1)
	sameTarget := w.perform(markUnread, stuck)
	w.advance(1)
	otherTarget := w.perform(archive, other)
	w.sessions.setReachable(true)
	for range router.HeadStallPassLimit {
		w.drain(0)
	}
	eq(t, w.state(head), sqlite.MailIntentPending, "head")
	eq(t, w.state(sameTarget.OperationID), sqlite.MailIntentPending, "per-message order holds")
	eq(t, w.state(otherTarget.OperationID), sqlite.MailIntentConfirmed, "other target")
}

// MARK: - Errors after journaling

func TestABusyStoreDuringBeginLeavesTheIntentPendingInsteadOfReportingFailure(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	lift := w.failBegin("fail_all", "")
	d := w.perform(archive, id)
	eq(t, d.Outcome, router.OutcomeWaitingForNode, "outcome")
	eq(t, w.state(d.OperationID), sqlite.MailIntentPending, "state")
	lift()
	w.drain(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "drained")
	eq(t, w.node.MutationCount(), 1, "mutations")
}

// The Swift name says "send", but the scenario is a pending draft save whose draft was discarded.
func TestAPendingSendOfADiscardedDraftIsRefusedWithoutBlockingLaterIntents(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	draftID := w.newDraft("d1", "Hello from the router test")
	w.sessions.setReachable(false)
	save := w.save(draftID, nil, nil)
	w.advance(1)
	read := w.perform(markRead, id)
	eq(t, w.state(save.OperationID), sqlite.MailIntentPending, "save pending")
	if err := w.db.ExecForTest(w.ctx, `DELETE FROM drafts WHERE id = ?`, draftID); err != nil {
		t.Fatal(err)
	}
	w.sessions.setReachable(true)
	w.drain(0)
	refused := w.intent(save.OperationID)
	eq(t, refused.State, sqlite.MailIntentFailed, "refused")
	eq(t, routeOf(refused), "", "no route")
	eq(t, w.state(read.OperationID), sqlite.MailIntentConfirmed, "read")
	eq(t, w.node.AcceptedKinds(), []string{"set_read"}, "accepted")
}

// A large Send Later save answers "recorded" while the Node files it: taken, and the row settles later;
// "pending" (nothing recorded yet) is still saving. (Swift's savedPin: SavedRevision and SavedDigest, P6-h2.)
func TestARecordedSendLaterSaveIsTakenAndAPendingOneIsStillSaving(t *testing.T) {
	w := scenario(t, "node")
	w.node.ScriptMutationStates("recorded")
	held := w.save(w.newDraft("d1", "Hello from the router test"), nil, &router.SendLaterSave{CarriesMarkdown: true})
	eq(t, held.Outcome, router.OutcomeConfirmed, "taken: the Node recorded this save")
	eq(t, held.State, sqlite.MailIntentAdmitted, "and the row settles later")
	eq(t, held.SavedRevision, "2", "the revision its save is filed at (expected + 2)")
	keys := w.node.AcceptedIdempotencyKeys()
	accepted, _ := w.node.Accepted(keys[len(keys)-1])
	pin, _ := wire.PinAfterSave(accepted.CanonicalOperation)
	eq(t, held.SavedDigest, pin.Digest, "the content digest the save put on the Node (P6-h2: the scheduled send's pin)")
	if held.SavedDigest == "" {
		t.Fatal("a confirmed Send Later save names its content digest")
	}
	eq(t, w.node.MutationCount(), 1, "one save, no second one")
	eq(t, w.node.MutationPostCount(), 1, "a recorded save isn't polled")

	notYet := scenario(t, "node")
	notYet.node.ScriptMutationStates("pending", "pending", "pending", "pending", "pending", "pending", "pending", "pending")
	waiting := notYet.save(notYet.newDraft("d1", "Hello from the router test"), nil, &router.SendLaterSave{CarriesMarkdown: true})
	eq(t, waiting.Outcome, router.OutcomeWaitingForNode, "nothing recorded yet: still saving")
}

func TestAnArchiveCarriesItsDestinationToTheDirectRoute(t *testing.T) {
	w := scenario(t, "fallback")
	id := w.seed("m1", 0, false)
	w.performAs(archive, id, ptr("Processed/Rules"), "")
	eq(t, w.direct.log(), []string{"archive m1 Processed/Rules"}, "direct calls")
}

// MARK: - Unreachable, detached, unsynced

func TestBeforeAttachANodeIntentStaysPendingAndReturnsWaiting(t *testing.T) {
	w := newWorld(t, worldSetup{Attach: ptr(false)})
	id := w.seed("m1", 0, true)
	d := w.perform(archive, id)
	eq(t, d.Outcome, router.OutcomeWaitingForNode, "outcome")
	record := w.intent(d.OperationID)
	eq(t, record.State, sqlite.MailIntentPending, "state")
	eq(t, routeOf(record), "", "route")
	eq(t, w.node.MutationPostCount(), 0, "posts")
	eq(t, len(w.direct.log()), 0, "direct calls")
	w.router.Attach(w.sessions)
	w.drain(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "drained")
	eq(t, w.node.MutationCount(), 1, "mutations")
}

func TestAnUnreachableNodeLeavesTheIntentPendingForDispatchPending(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.sessions.setReachable(false)
	d := w.perform(markRead, id)
	eq(t, d.Outcome, router.OutcomeWaitingForNode, "outcome")
	eq(t, w.state(d.OperationID), sqlite.MailIntentPending, "state")
	// Fallback then dispatches it directly: it never reached the Node.
	w.mustFlip(0, "fallback")
	w.drain(0)
	record := w.intent(d.OperationID)
	eq(t, record.State, sqlite.MailIntentConfirmed, "state")
	eq(t, routeOf(record), "direct", "route")
	eq(t, w.direct.log(), []string{"mark_read m1"}, "direct calls")
	eq(t, w.node.MutationPostCount(), 0, "posts")
}

func TestAMessageTheFinishedMirrorNeverLinkedFailsWithoutDirectFallback(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, false)
	// The snapshot reached every page and the message was on none of them.
	if err := w.completeBootstrap(0); err != nil {
		t.Fatal(err)
	}
	d := w.perform(archive, id)
	eq(t, d.Outcome, router.OutcomeFailed, "outcome")
	eq(t, d.Failure, "Message isn't synced with your server yet.", "failure")
	eq(t, len(w.direct.log()), 0, "direct calls")
	eq(t, w.node.MutationPostCount(), 0, "posts")
}

// 2026-10-18: a change to mail direct sync downloaded before the flip waits until the mirror links it.
func TestAChangeToAMessageTheMirrorHasNotLinkedYetWaitsAndGoesOnceLinked(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, false)
	d := w.perform(archive, id)
	eq(t, d.Outcome, router.OutcomeWaitingForNode, "outcome")
	eq(t, d.Detail, "Waiting for this message to sync with your server.", "detail")
	eq(t, w.state(d.OperationID), sqlite.MailIntentPending, "state")
	eq(t, w.node.MutationPostCount(), 0, "posts")
	w.mu.Lock()
	w.linkLater["m1"] = true
	w.mu.Unlock()
	if err := w.mirrorPass(); err != nil {
		t.Fatal(err)
	}
	linked, err := w.db.NodeMessageIDOf(w.ctx, id)
	if err != nil || linked != "node-m1" {
		t.Fatalf("linked %q %v", linked, err)
	}
	w.drain(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "drained")
	eq(t, w.node.AcceptedKinds(), []string{"archive"}, "accepted")
}

func TestAChangeWaitingForTheMirrorDoesNotHoldBackChangesToOtherMessages(t *testing.T) {
	w := scenario(t, "node")
	linked := w.seed("lk", 0, true)
	// A re-seed reopens the bootstrap: the mirror may still link older mail.
	if _, err := w.apply(sqlite.FamilyMirror, map[string]any{"kind": "SeedNodeMirrorAccount", "scope": w.scope(0), "accountExists": true}, w.clock.Now()); err != nil {
		t.Fatal(err)
	}
	unlinked := w.seed("ul", 0, false)
	w.sessions.setReachable(false)
	waiting := w.perform(deleteKind, unlinked)
	w.advance(1)
	later := w.perform(markRead, linked)
	w.advance(1)
	laterStill := w.perform(flag, linked)
	w.sessions.setReachable(true)
	w.drain(0)
	eq(t, w.state(waiting.OperationID), sqlite.MailIntentPending, "waiting")
	eq(t, w.state(later.OperationID), sqlite.MailIntentConfirmed, "later")
	eq(t, w.state(laterStill.OperationID), sqlite.MailIntentConfirmed, "later still")
	eq(t, w.node.AcceptedKinds(), []string{"set_read", "set_flagged"}, "accepted")
}

func TestAnUncertainNodeIntentIsNeverReroutedDirect(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.FailNextMutationAfterDispatch(1)
	w.sessions.failReconcile(1)
	d := w.perform(archive, id)
	eq(t, d.Outcome, router.OutcomeUncertain, "outcome")
	w.mustFlip(0, "fallback")
	w.drain(0)
	if _, err := w.router.RerouteUnstarted(w.ctx, w.accounts[0]); err != nil {
		t.Fatal(err)
	}
	eq(t, len(w.direct.log()), 0, "direct calls")
	eq(t, routeOf(w.intent(d.OperationID)), "node", "route")
}

// MARK: - Direct (fallback) outcomes

// Adapted: the Swift test is a send (P6-r2's); the rule (an ambiguous Direct write stays dispatching(direct) and is
// never written again) is dispatchDirect's, the same for a message change.
func TestAnAmbiguousDirectOutcomeStaysDispatchingAndIsNeverFailed(t *testing.T) {
	w := scenario(t, "fallback")
	id := w.seed("m1", 0, false)
	w.direct.failNext("ambiguous", 1)
	d := w.perform(archive, id)
	eq(t, d.Outcome, router.OutcomeUncertain, "outcome")
	record := w.intent(d.OperationID)
	eq(t, record.State, sqlite.MailIntentDispatching, "state")
	eq(t, routeOf(record), "direct", "route")
	w.drain(0)
	eq(t, len(w.direct.log()), 1, "an ambiguous write is never written again")
}

// Adapted: the Swift test is a send (P6-r2's); the refusal path is dispatchDirect's.
func TestAnAuthoritativeDirectRefusalFails(t *testing.T) {
	w := scenario(t, "fallback")
	id := w.seed("m1", 0, false)
	w.direct.failNext("refusal", 1)
	d := w.perform(archive, id)
	eq(t, d.Outcome, router.OutcomeFailed, "outcome")
	eq(t, d.Failure, "The provider refused this change.", "failure")
}

func TestDraftSaveInFallbackUsesTheDirectDraftPath(t *testing.T) {
	w := scenario(t, "fallback")
	draftID := w.newDraft("d1", "Hello from the router test")
	eq(t, w.save(draftID, nil, nil).Outcome, router.OutcomeConfirmed, "outcome")
	eq(t, w.direct.log(), []string{"save_draft d1"}, "direct calls")
	eq(t, w.node.MutationPostCount(), 0, "posts")
}

// MARK: - Source first, recovery, journal content

// Client-runtime slice A2: a pure Direct account's message change is journaled (router-v1's
// direct-account-is-journaled-and-shown); its drafts and sends still never reach the router.
func TestADirectAccountsMessageChangeIsJournaledAndItsDraftsAreRefused(t *testing.T) {
	w := scenario(t, "direct")
	id := w.seed("m1", 0, false)
	d, err := w.router.PerformIntent(w.ctx, archive, id, nil, "")
	if err != nil || d.Outcome != router.OutcomeConfirmed {
		t.Fatalf("got %+v %v, want confirmed", d, err)
	}
	eq(t, len(w.allIntents(0)), 1, "journal rows")
	draftID := w.newDraft("d1", "Hello")
	if _, err := w.router.SaveDraftIntent(w.ctx, draftID, nil, "", nil); !errors.Is(err, router.ErrNotNodeBacked) {
		t.Fatalf("draft save: got %v, want notNodeBacked", err)
	}
	eq(t, len(w.allIntents(0)), 1, "journal rows after the refused draft save")
}

func TestInterruptedNodeDispatchIsRecoveredBeforeTheRouterDispatches(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	_ = id
	// Begun 60 s before this process opened (the world's router opened at the clock's now).
	if err := w.journalCrashed(stepArgs{Ref: "crashed", Intent: string(archive), Message: "m1"}); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	crashed := w.intents["crashed"]
	w.mu.Unlock()
	w.perform(markRead, id)
	eq(t, w.state(crashed), sqlite.MailIntentUncertain, "recovered")
	eq(t, w.node.AcceptedKinds(), []string{"set_read"}, "accepted")
}

// Adapted: the Swift test journals a send (P6-r2's); a draft save carries the same body and recipients, and the
// journal must keep neither. The column list is the store's schema (the same as Swift's v81 table).
func TestJournalRowsCarryNoBodyRecipientOrCredential(t *testing.T) {
	w := scenario(t, "node")
	draft := w.storeDraft(sqlite.DraftRecord{ID: "drf_router_secret", AccountID: w.accounts[0], From: "user0@example.test",
		To: []string{"hidden-recipient@example.test"}, Cc: []string{}, Bcc: []string{}, Subject: "Router", BodyPlain: "secret-body-text",
		CreatedBy: "local-user"})
	eq(t, w.save(draft.ID, nil, nil).Outcome, router.OutcomeConfirmed, "saved")
	rows, err := w.db.DumpRows(w.ctx, `SELECT * FROM mail_intent_journal`)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, len(rows), 1, "rows")
	rendered := fmt.Sprint(rows)
	if strings.Contains(rendered, "secret-body-text") || strings.Contains(rendered, "hidden-recipient") {
		t.Fatalf("the journal carries content: %s", rendered)
	}
	columns := map[string]bool{}
	for column := range rows[0] {
		columns[column] = true
	}
	want := map[string]bool{}
	for _, column := range []string{"operation_id", "account_id", "kind", "route", "state", "message_id", "draft_id",
		"created_at", "updated_at", "idempotency_key", "canonical_operation", "content_hash",
		"archive_mailbox", "send_revision", "reported", "deferral_count", "deferral_reason",
		"first_deferred_at", "deferral_due_at", "next_attempt_at", "send_later_base_revision", "send_later_carries_markdown",
		// Schema 19 (client-runtime A2): the undo window, the actor and how a row ended without effect.
		"not_before", "actor", "withdrawal"} {
		want[column] = true
	}
	eq(t, columns, want, "columns")
}

func TestJournalMovesPostAMailboxChangeSignal(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	var mu sync.Mutex
	changes := 0
	w.rebuild(func(cfg *router.Config) {
		cfg.Changed = func() { mu.Lock(); changes++; mu.Unlock() }
	})
	w.node.ScriptMutationStates("pending")
	w.perform(archive, id)
	mu.Lock()
	defer mu.Unlock()
	if changes < 2 {
		t.Fatalf("journal and admitted moves each post a change: %d", changes)
	}
}

// MARK: - Fix round 1: vault gate, deferral, cancellation

// lockingDirect closes the vault gate right after its first write, as a lock landing mid-drain does.
type lockingDirect struct {
	mu    sync.Mutex
	kinds []sqlite.MailIntentKind
	lock  func()
}

func (d *lockingDirect) Perform(_ context.Context, _ string, kind sqlite.MailIntentKind, _ string, _ *string, _ int64) error {
	d.mu.Lock()
	d.kinds = append(d.kinds, kind)
	d.mu.Unlock()
	d.lock()
	return nil
}

func (d *lockingDirect) SaveDraft(context.Context, sqlite.DraftRecord, string, int64) error {
	return nil
}

func (d *lockingDirect) performed() []sqlite.MailIntentKind {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]sqlite.MailIntentKind{}, d.kinds...)
}

func TestALockMidDrainLeavesTheRemainingRowsPending(t *testing.T) {
	w := scenario(t, "fallback")
	direct := &lockingDirect{}
	r := w.rebuild(func(cfg *router.Config) { cfg.Direct = direct })
	direct.lock = func() { r.SetVaultOpen(false) }
	id := w.seed("m1", 0, false)
	ids := []string{"00000000-0000-4000-8000-000000000171", "00000000-0000-4000-8000-000000000172", "00000000-0000-4000-8000-000000000173"}
	for index, operationID := range ids {
		kind := markRead
		if index == 1 {
			kind = markUnread
		}
		w.journal(operationID, kind, id, float64(index))
	}
	w.drain(0)
	eq(t, direct.performed(), []sqlite.MailIntentKind{markRead}, "performed")
	eq(t, w.state(ids[0]), sqlite.MailIntentConfirmed, "first")
	for _, operationID := range ids[1:] {
		row := w.intent(operationID)
		eq(t, row.State, sqlite.MailIntentPending, "never failed by the lock")
		eq(t, routeOf(row), "", "no route")
	}
	r.SetVaultOpen(true)
	w.drain(0)
	eq(t, len(direct.performed()), 2, "the next open pass resumes (and the gate closes again)")
	r.SetVaultOpen(true)
	w.drain(0)
	for _, operationID := range ids {
		eq(t, w.state(operationID), sqlite.MailIntentConfirmed, operationID)
	}
}

// A pure Direct account has no Node client whose passes would pick up what a closed vault held back: opening the vault
// wakes its waiting changes. A Mac with only Direct accounts kept every read, archive and delete pending for the rest
// of the session after the vault opened, its reads showing unread.
func TestOpeningTheVaultWakesTheDirectChangesItHeld(t *testing.T) {
	w := scenario(t, "direct")
	var mu sync.Mutex
	var woke []string
	r := w.rebuild(func(cfg *router.Config) {
		cfg.Wake = func(account string, _ time.Time) {
			mu.Lock()
			defer mu.Unlock()
			woke = append(woke, account)
		}
	})
	r.SetVaultOpen(false)
	id := w.seed("m1", 0, false)
	d := w.perform(markRead, id)
	eq(t, w.state(d.OperationID), sqlite.MailIntentPending, "held while the vault is closed")
	r.SetVaultOpen(false)
	mu.Lock()
	eq(t, len(woke), 0, "a vault that stays closed wakes nothing")
	mu.Unlock()
	r.SetVaultOpen(true)
	mu.Lock()
	eq(t, woke, []string{w.accounts[0]}, "the account with held changes is woken")
	mu.Unlock()
	r.DispatchPending(w.ctx, w.accounts[0])
	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "the read leaves")
	r.SetVaultOpen(true)
	mu.Lock()
	eq(t, len(woke), 1, "an open vault opening again wakes nothing")
	mu.Unlock()
}

func TestAPreEffectDeferralReturnsTheRowToPendingAndALaterPassSendsIt(t *testing.T) {
	w := scenario(t, "fallback")
	id := w.seed("m1", 0, false)
	w.direct.failNext("deferral", 1)
	d := w.perform(archive, id)
	eq(t, d.State, sqlite.MailIntentPending, "state")
	eq(t, d.Outcome, router.OutcomeWaitingForNode, "outcome")
	eq(t, routeOf(w.intent(d.OperationID)), "", "route")
	w.drain(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "drained")
	eq(t, len(w.direct.log()), 2, "direct calls")
}

func TestACancelledDrainStartsNoDispatch(t *testing.T) {
	w := scenario(t, "fallback")
	id := w.seed("m1", 0, false)
	operationID := "00000000-0000-4000-8000-000000000181"
	w.journal(operationID, markRead, id, 0)
	ctx, cancel := context.WithCancel(w.ctx)
	cancel()
	w.router.DispatchPending(ctx, w.accounts[0])
	eq(t, len(w.direct.log()), 0, "direct calls")
	eq(t, w.state(operationID), sqlite.MailIntentPending, "state")
}

// MARK: - Fix round 7: bounded transient deferrals

// unreachableDirect fails every write before any provider effect (the mail server unreachable), except to the
// reachable messages (UnreachableDirectMailDispatcher).
type unreachableDirect struct {
	mu        sync.Mutex
	reachable map[string]bool
	attempts  map[string]int
	performed []string
	kinds     []sqlite.MailIntentKind
}

func newUnreachableDirect() *unreachableDirect {
	return &unreachableDirect{reachable: map[string]bool{}, attempts: map[string]int{}}
}

func (d *unreachableDirect) Perform(_ context.Context, _ string, kind sqlite.MailIntentKind, messageID string, _ *string, _ int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.reachable[messageID] {
		d.attempts[messageID]++
		return router.TransientDeferral(sqlite.DeferralMailServerUnreachable)
	}
	d.performed = append(d.performed, messageID)
	d.kinds = append(d.kinds, kind)
	return nil
}

func (d *unreachableDirect) SaveDraft(_ context.Context, draft sqlite.DraftRecord, _ string, _ int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.attempts[draft.ID]++
	return router.TransientDeferral(sqlite.DeferralMailServerUnreachable)
}

func (d *unreachableDirect) setReachable(ids ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, id := range ids {
		d.reachable[id] = true
	}
}

func (d *unreachableDirect) attemptsOf(id string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.attempts[id]
}

func (d *unreachableDirect) performedIDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string{}, d.performed...)
}

func (d *unreachableDirect) performedKinds() []sqlite.MailIntentKind {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]sqlite.MailIntentKind{}, d.kinds...)
}

func unreachableWorld(t *testing.T, source string, change func(*router.Config)) (*world, *unreachableDirect) {
	w := scenario(t, source)
	direct := newUnreachableDirect()
	w.rebuild(func(cfg *router.Config) {
		cfg.Direct = direct
		if change != nil {
			change(cfg)
		}
	})
	return w, direct
}

// Adapted: the Swift test queues a send (P6-r2's, and its send-failed notice with it); the bounded attempts are
// deferDirect's, the same for a message change.
func TestAPermanentlyUnreachableServerGetsBoundedAttemptsThenFailsWithANotice(t *testing.T) {
	w, direct := unreachableWorld(t, "node", nil)
	id := w.seed("m1", 0, false)
	if err := w.completeBootstrap(0); err != nil {
		t.Fatal(err)
	}
	w.mustFlip(0, "fallback")
	w.journal("00000000-0000-4000-8000-000000000201", markRead, id, 0)
	queued := "00000000-0000-4000-8000-000000000201"
	passes := 0
	for w.state(queued) == sqlite.MailIntentPending && passes < 200 {
		w.drain(0)
		w.advance(15)
		passes++
	}
	row := w.intent(queued)
	eq(t, row.State, sqlite.MailIntentFailed, "nothing was sent: failed")
	eq(t, direct.attemptsOf(id), router.DirectDeferralLimit, "a bounded number of attempts")
	if passes <= router.DirectDeferralLimit {
		t.Fatalf("backed off between attempts: %d passes", passes)
	}
	eq(t, row.DeferralReason, ptr(sqlite.DeferralMailServerUnreachable), "the notice can say why")
	if row.NextAttemptAt != nil {
		t.Fatalf("next attempt %v", *row.NextAttemptAt)
	}
}

func TestADeferredRowStopsThePassAndLaterPassesSkipItWhileItBacksOff(t *testing.T) {
	w, direct := unreachableWorld(t, "fallback", nil)
	head := w.seed("head", 0, false)
	second := w.seed("second", 0, false)
	reachable := w.seed("reachable", 0, false)
	direct.setReachable(reachable)
	first := w.perform(markRead, head)
	eq(t, first.State, sqlite.MailIntentPending, "state")
	eq(t, first.Detail, unreachableReason+" It will retry.", "detail")
	eq(t, w.intent(first.OperationID).DeferralReason, ptr(sqlite.DeferralMailServerUnreachable), "reason")
	w.journal("00000000-0000-4000-8000-000000000191", markRead, second, 1)
	w.journal("00000000-0000-4000-8000-000000000192", markRead, reachable, 2)
	// The head backs off; the next row fails the same way and ends the pass.
	w.drain(0)
	eq(t, direct.attemptsOf(head), 1, "not retried before its next attempt time")
	eq(t, direct.attemptsOf(second), 1, "second")
	eq(t, len(direct.performedIDs()), 0, "a deferral ends the pass")
	// Both back off: the other target goes out.
	w.drain(0)
	eq(t, direct.performedIDs(), []string{reachable}, "performed")
	eq(t, direct.attemptsOf(head), 1, "head")
	w.advance(31)
	w.drain(0)
	eq(t, direct.attemptsOf(head), 2, "retried once its back-off passed")
}

func TestASleepGapStartsANewRunSoOneErrorDoesNotFailTheRow(t *testing.T) {
	w, direct := unreachableWorld(t, "fallback", zeroBackoff)
	id := w.seed("m1", 0, false)
	queued := w.perform(markRead, id)
	for range router.DirectDeferralLimit - 2 {
		w.advance(1)
		w.drain(0)
	}
	eq(t, w.intent(queued.OperationID).DeferralCount, int64(router.DirectDeferralLimit-1), "deferrals")
	// The Mac slept for an hour: well past the window and the gap.
	w.advance(3600)
	w.drain(0)
	row := w.intent(queued.OperationID)
	eq(t, row.State, sqlite.MailIntentPending, "one error after a long gap is a new run, not the last straw")
	eq(t, row.DeferralCount, int64(1), "deferrals")
	eq(t, row.FirstDeferredAt, ptr(sqlite.TimeSeconds(w.clock.Now())), "first deferred")
	eq(t, direct.attemptsOf(id), router.DirectDeferralLimit, "attempts")
}

func TestAReconnectSendsABackingOffRowThroughTheNodeAtOnce(t *testing.T) {
	w, _ := unreachableWorld(t, "node", nil)
	id := w.seed("m1", 0, true)
	w.mustFlip(0, "fallback")
	queued := w.perform(markRead, id)
	deferred := w.intent(queued.OperationID)
	if deferred.NextAttemptAt == nil || *deferred.NextAttemptAt <= sqlite.TimeSeconds(w.clock.Now()) {
		t.Fatalf("not backing off: %+v", deferred)
	}
	w.mustFlip(0, "node")
	if _, err := w.router.RerouteUnstarted(w.ctx, w.accounts[0]); err != nil {
		t.Fatal(err)
	}
	w.drain(0)
	row := w.intent(queued.OperationID)
	eq(t, routeOf(row), "node", "the direct back-off does not hold a Node dispatch")
	eq(t, w.node.MutationPostCount(), 1, "posts")
	eq(t, row.DeferralCount, int64(0), "a Node dispatch ends the direct run")
	if row.FirstDeferredAt != nil || row.NextAttemptAt != nil || row.DeferralReason != nil {
		t.Fatalf("deferral state kept: %+v", row)
	}
}

// Adapted: the Swift test queues a send (P6-r2's) whose draft save the Node rejects; here a message change the Node
// rejects after the same reconnect.
func TestANodeRefusalAfterAReconnectDoesNotCarryTheMailServerReason(t *testing.T) {
	w, _ := unreachableWorld(t, "node", nil)
	id := w.seed("m1", 0, true)
	w.sessions.setReachable(false)
	queued := w.perform(markRead, id)
	w.mustFlip(0, "fallback")
	w.drain(0)
	eq(t, w.intent(queued.OperationID).DeferralReason, ptr(sqlite.DeferralMailServerUnreachable), "deferred")
	w.mustFlip(0, "node")
	w.sessions.setReachable(true)
	w.node.ScriptMutationStates("rejected")
	w.drain(0)
	row := w.intent(queued.OperationID)
	eq(t, row.State, sqlite.MailIntentFailed, "the Node refused it")
	if row.DeferralReason != nil {
		t.Fatalf("the failure notice must not blame the mail server: %v", *row.DeferralReason)
	}
	eq(t, row.DeferralCount, int64(0), "deferrals")
}

func TestAnInteractiveChangeWaitsBehindAnOlderBackingOffChangeToTheSameMessage(t *testing.T) {
	w, direct := unreachableWorld(t, "fallback", nil)
	id := w.seed("m1", 0, false)
	read := w.perform(markRead, id)
	eq(t, read.State, sqlite.MailIntentPending, "the mail server is unreachable: mark-read backs off")
	direct.setReachable(id)
	w.advance(1)
	unread := w.perform(markUnread, id)
	eq(t, unread.State, sqlite.MailIntentPending, "mark-unread must not overtake the older mark-read")
	eq(t, unread.Detail, unreachableReason+" It will retry.", "it waits on the older change, and says why")
	eq(t, len(direct.performedKinds()), 0, "performed")
	w.advance(31)
	w.drain(0)
	eq(t, direct.performedKinds(), []sqlite.MailIntentKind{markRead, markUnread}, "sent in order")
	eq(t, w.state(read.OperationID), sqlite.MailIntentConfirmed, "read")
	eq(t, w.state(unread.OperationID), sqlite.MailIntentConfirmed, "unread")
}

func TestTheStoreRefusesADirectBeginAheadOfAnOlderChangeToTheSameTarget(t *testing.T) {
	w := scenario(t, "fallback")
	id := w.seed("m1", 0, false)
	other := w.seed("m2", 0, false)
	older, newer, elsewhere := "00000000-0000-4000-8000-000000000301", "00000000-0000-4000-8000-000000000302", "00000000-0000-4000-8000-000000000303"
	w.journal(older, markRead, id, 0)
	w.journal(newer, markUnread, id, 1)
	w.journal(elsewhere, markUnread, other, 2)
	begin := func(operationID string) error {
		_, err := w.apply(sqlite.FamilyJournal, map[string]any{"kind": "BeginMailIntentDispatch", "operationID": operationID, "route": "direct",
			"now": sqlite.TimeSeconds(w.clock.Now())}, w.clock.Now())
		return err
	}
	if refusal, ok := sqlite.AsRefusal(begin(newer)); !ok || refusal != sqlite.RefusalGenerationConflict {
		t.Fatalf("newer ahead of older: %v", refusal)
	}
	for _, operationID := range []string{elsewhere, older} {
		if err := begin(operationID); err != nil {
			t.Fatalf("begin %s: %v", operationID, err)
		}
	}
	if _, err := w.apply(sqlite.FamilyJournal, map[string]any{"kind": "RecordMailIntentOutcome", "operationID": older, "state": "confirmed",
		"now": sqlite.TimeSeconds(w.clock.Now())}, w.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := begin(newer); err != nil {
		t.Fatalf("once the older change settled, the newer one goes: %v", err)
	}
}

func TestARowOlderThanADayFailsAtItsNextTransientDeferral(t *testing.T) {
	w, _ := unreachableWorld(t, "fallback", zeroBackoff)
	id := w.seed("m1", 0, false)
	queued := w.perform(markRead, id)
	// Many sleep cycles: each long gap would start a new run.
	w.advance(router.DirectDeferralMaxAge.Seconds())
	w.drain(0)
	row := w.intent(queued.OperationID)
	eq(t, row.State, sqlite.MailIntentFailed, "a day after it was queued, nothing was sent: failed")
	eq(t, row.DeferralReason, ptr(sqlite.DeferralMailServerUnreachable), "reason")
	retried := w.performAs(markRead, id, nil, queued.OperationID)
	eq(t, retried.Outcome, router.OutcomeFailed, "outcome")
	eq(t, retried.Failure, unreachableReason+" Nothing was sent.", "a failed direct row reports its own reason")
}

func TestTheRestartGapIsMeasuredFromWhenTheRowWasDue(t *testing.T) {
	w, _ := unreachableWorld(t, "fallback", func(cfg *router.Config) { cfg.Backoff = func(int) time.Duration { return 500 * time.Second } })
	id := w.seed("m1", 0, false)
	queued := w.perform(markRead, id)
	// 700 s after the deferral, but only 200 s after it was due (a queue delay, not a sleep): the same run.
	w.advance(700)
	w.drain(0)
	eq(t, w.intent(queued.OperationID).DeferralCount, int64(2), "deferrals")
}

func TestAFailureWriteThatCannotLandPutsTheRowBackToPending(t *testing.T) {
	w, _ := unreachableWorld(t, "fallback", zeroBackoff)
	id := w.seed("m1", 0, false)
	queued := w.perform(markRead, id)
	lift := w.failWrites("fail_failed", `NEW.state = 'failed'`)
	for range router.DirectDeferralLimit - 2 {
		w.advance(1)
		w.drain(0)
	}
	// The last straw arrives on the interactive path (a durable retry).
	w.advance(1)
	reverted := w.performAs(markRead, id, nil, queued.OperationID)
	eq(t, reverted.State, sqlite.MailIntentPending, "state")
	eq(t, reverted.Detail, unreachableReason+" It will retry.", "the caller hears why it waits")
	row := w.intent(queued.OperationID)
	eq(t, row.State, sqlite.MailIntentPending, "never stranded in dispatching(direct)")
	eq(t, routeOf(row), "", "route")
	eq(t, row.DeferralCount, int64(router.DirectDeferralLimit), "the run stays at its limit")
	if row.NextAttemptAt == nil {
		t.Fatal("the next attempt is scheduled, not immediate")
	}
	lift()
	w.advance(1)
	w.drain(0)
	eq(t, w.state(queued.OperationID), sqlite.MailIntentFailed, "the next attempt, still unreachable, fails it")
}

func TestAFailureThatCanNeitherBeWrittenNorRevertedFailsTheRowAtTheNextDrain(t *testing.T) {
	w, direct := unreachableWorld(t, "fallback", zeroBackoff)
	id := w.seed("m1", 0, false)
	queued := w.perform(markRead, id)
	// The failure write and its revert (the deferral back to pending at the limit) both fail.
	liftFail := w.failWrites("fail_failed", `NEW.state = 'failed'`)
	liftRevert := w.failWrites("fail_revert", fmt.Sprintf(`NEW.state = 'pending' AND NEW.deferral_count >= %d`, router.DirectDeferralLimit))
	for range router.DirectDeferralLimit - 1 {
		w.advance(1)
		w.drain(0)
	}
	eq(t, w.state(queued.OperationID), sqlite.MailIntentDispatching, "neither write landed")
	attempts := direct.attemptsOf(id)
	liftFail()
	liftRevert()
	w.advance(1)
	w.drain(0)
	row := w.intent(queued.OperationID)
	eq(t, row.State, sqlite.MailIntentFailed, "never left in dispatching(direct)")
	eq(t, row.DeferralReason, ptr(sqlite.DeferralMailServerUnreachable), "reason")
	eq(t, direct.attemptsOf(id), attempts, "failing it sends nothing")
}

func TestASuccessClearsTheDeferralState(t *testing.T) {
	w := scenario(t, "fallback")
	w.rebuild(zeroBackoff)
	id := w.seed("m1", 0, false)
	w.direct.failNext("transient", 2)
	queued := w.perform(markRead, id)
	w.advance(1)
	w.drain(0)
	eq(t, w.intent(queued.OperationID).DeferralCount, int64(2), "deferrals")
	w.advance(1)
	w.drain(0)
	row := w.intent(queued.OperationID)
	eq(t, row.State, sqlite.MailIntentConfirmed, "state")
	eq(t, row.DeferralCount, int64(0), "deferrals")
	if row.DeferralReason != nil || row.FirstDeferredAt != nil || row.DeferralDueAt != nil || row.NextAttemptAt != nil {
		t.Fatalf("deferral state kept: %+v", row)
	}
}

func TestADurableRetryOfTheSameOperationRespectsTheBackOff(t *testing.T) {
	w, direct := unreachableWorld(t, "fallback", nil)
	id := w.seed("m1", 0, false)
	operationID := router.OperationIDDerivedFrom("mailbox-job\x00job-1")
	w.performAs(markRead, id, nil, operationID)
	retried := w.performAs(markRead, id, nil, operationID)
	eq(t, direct.attemptsOf(id), 1, "a job retry does not spend an attempt early")
	eq(t, retried.State, sqlite.MailIntentPending, "state")
	eq(t, retried.Detail, unreachableReason+" It will retry.", "detail")
	w.advance(31)
	w.performAs(markRead, id, nil, operationID)
	eq(t, direct.attemptsOf(id), 2, "attempts")
}

// MARK: - Same-target ordering

func TestTheWaitingDetailNamesTheOlderReasonOnlyWhileItBacksOff(t *testing.T) {
	w, direct := unreachableWorld(t, "fallback", nil)
	id := w.seed("m1", 0, false)
	read := w.perform(markRead, id)
	due := w.intent(read.OperationID).NextAttemptAt
	if due == nil {
		t.Fatal("no next attempt")
	}
	// The back-off is over, but no drain has retried the older row yet.
	w.advance(*due - sqlite.TimeSeconds(w.clock.Now()) + 1)
	unread := w.perform(markUnread, id)
	eq(t, unread.State, sqlite.MailIntentPending, "state")
	eq(t, unread.Detail, waitingMessage, "the older row is not backing off: no stale reason")
	eq(t, direct.attemptsOf(id), 1, "the newer change never reached the mail server")
}

func TestAnUncertainChangeThatNeverReachedTheNodeIsReplayedBeforeANewerOne(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	// The mark-read is signed and stored, but its request never leaves this device and nothing is retained.
	w.node.FailNextMutationBeforeDispatch(1)
	read := w.perform(markRead, id)
	eq(t, read.State, sqlite.MailIntentUncertain, "read")
	eq(t, w.node.MutationCount(), 0, "mutations")
	w.advance(1)
	unread := w.perform(markUnread, id)
	w.settle(0)
	eq(t, w.node.AcceptedKinds(), []string{"set_read", "set_unread"}, "the Node applies them in order")
	eq(t, unread.State, sqlite.MailIntentConfirmed, "unread")
	eq(t, w.state(read.OperationID), sqlite.MailIntentConfirmed, "read")
}

func TestANewerChangeWaitsWhileAnOlderUncertainOneCannotBeReplayed(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	// Two posts never leave: the dispatch and the replay the newer change asks for.
	w.node.FailNextMutationBeforeDispatch(2)
	read := w.perform(markRead, id)
	eq(t, read.State, sqlite.MailIntentUncertain, "read")
	w.advance(1)
	unread := w.perform(markUnread, id)
	eq(t, unread.State, sqlite.MailIntentPending, "the newer change waits")
	eq(t, unread.Detail, waitingMessage, "detail")
	eq(t, w.node.MutationCount(), 0, "mutations")
	w.drain(0)
	eq(t, w.node.AcceptedKinds(), []string{"set_read", "set_unread"}, "accepted")
	eq(t, w.state(unread.OperationID), sqlite.MailIntentConfirmed, "unread")
}

func TestANewerDirectChangeWaitsBehindAnOlderNodeChangeTheNodeMayStillApply(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.ScriptMutationStates("pending")
	read := w.perform(markRead, id)
	eq(t, read.State, sqlite.MailIntentAdmitted, "read")
	w.mustFlip(0, "fallback")
	w.sessions.setReachable(false)
	w.advance(1)
	unread := w.perform(markUnread, id)
	eq(t, unread.State, sqlite.MailIntentPending, "the Node may still apply the mark-read after a direct mark-unread")
	eq(t, len(w.direct.log()), 0, "direct calls")
}

func TestANewerNodeChangeWaitsWhileAnOlderOneIsOnTheWire(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	gate := w.node.Hold("/v1/mutations")
	done := w.goPerform(markRead, id)
	waitFor(t, gate.Arrived(), "the older mutation")
	w.advance(1)
	newer := w.perform(markUnread, id)
	eq(t, newer.State, sqlite.MailIntentPending, "never started while the older change is in flight")
	eq(t, newer.Detail, waitingMessage, "detail")
	eq(t, w.postCount("POST /v1/mutations"), 1, "posts on the wire")
	gate.Release()
	eq(t, await(t, done).State, sqlite.MailIntentConfirmed, "older")
	w.drain(0)
	eq(t, w.state(newer.OperationID), sqlite.MailIntentConfirmed, "newer")
	eq(t, w.node.MutationPostCount(), 2, "posts")
}

// gatedDirect holds the first gated write until released; later ones go through (GatedDirectMailDispatcher).
type gatedDirect struct {
	mu       sync.Mutex
	arrivals int
	gated    map[string]bool // nil: every write
	arrived  chan struct{}
	released chan struct{}
	kinds    []sqlite.MailIntentKind
}

func newGatedDirect(gated ...string) *gatedDirect {
	d := &gatedDirect{arrived: make(chan struct{}), released: make(chan struct{})}
	if len(gated) > 0 {
		d.gated = map[string]bool{}
		for _, id := range gated {
			d.gated[id] = true
		}
	}
	return d
}

func (d *gatedDirect) Perform(_ context.Context, _ string, kind sqlite.MailIntentKind, messageID string, _ *string, _ int64) error {
	d.mu.Lock()
	holds := d.gated == nil || d.gated[messageID]
	if holds {
		d.arrivals++
	}
	hold := holds && d.arrivals == 1
	d.mu.Unlock()
	if hold {
		close(d.arrived)
		<-d.released
	}
	d.mu.Lock()
	d.kinds = append(d.kinds, kind)
	d.mu.Unlock()
	return nil
}

func (d *gatedDirect) SaveDraft(context.Context, sqlite.DraftRecord, string, int64) error { return nil }

func (d *gatedDirect) arrivalCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.arrivals
}

func (d *gatedDirect) performedKinds() []sqlite.MailIntentKind {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]sqlite.MailIntentKind{}, d.kinds...)
}

func TestANewerDirectChangeWaitsWhileAnOlderOneIsOnTheWire(t *testing.T) {
	w := scenario(t, "fallback")
	direct := newGatedDirect()
	w.rebuild(func(cfg *router.Config) { cfg.Direct = direct })
	id := w.seed("m1", 0, false)
	done := w.goPerform(markRead, id)
	waitFor(t, direct.arrived, "the older write")
	w.advance(1)
	newer := w.perform(markUnread, id)
	eq(t, newer.State, sqlite.MailIntentPending, "never started while the older change is in flight")
	eq(t, newer.Detail, waitingMessage, "detail")
	eq(t, direct.arrivalCount(), 1, "arrivals")
	close(direct.released)
	eq(t, await(t, done).State, sqlite.MailIntentConfirmed, "older")
	w.drain(0)
	eq(t, w.state(newer.OperationID), sqlite.MailIntentConfirmed, "newer")
	eq(t, direct.performedKinds(), []sqlite.MailIntentKind{markRead, markUnread}, "performed")
}

func TestAChangeToAnotherMessageIsNotHeldBackByAnInFlightChange(t *testing.T) {
	w := scenario(t, "fallback")
	id := w.seed("m1", 0, false)
	other := w.seed("m2", 0, false)
	direct := newGatedDirect(id)
	w.rebuild(func(cfg *router.Config) { cfg.Direct = direct })
	done := w.goPerform(markRead, id)
	waitFor(t, direct.arrived, "the older write")
	eq(t, w.perform(markRead, other).State, sqlite.MailIntentConfirmed, "elsewhere")
	close(direct.released)
	await(t, done)
}

func TestAnAdmittedOlderChangeDoesNotHoldBackANewerOneOnTheNode(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("m1", 0, true)
	w.node.ScriptMutationStates("pending", "applied")
	older := w.perform(markRead, id)
	eq(t, older.State, sqlite.MailIntentAdmitted, "older")
	w.advance(1)
	newer := w.perform(markUnread, id)
	eq(t, newer.State, sqlite.MailIntentConfirmed, "the Node orders changes it already holds by arrival")
}

func TestAnAmbiguousDirectChangeDoesNotHoldBackANewerOne(t *testing.T) {
	w := scenario(t, "fallback")
	id := w.seed("m1", 0, false)
	w.direct.failNext("ambiguous", 1)
	older := w.perform(markRead, id)
	eq(t, older.State, sqlite.MailIntentDispatching, "ended ambiguously: never resent")
	w.advance(1)
	newer := w.perform(markUnread, id)
	eq(t, newer.State, sqlite.MailIntentConfirmed, "an ambiguous row has nothing left on the wire to order behind")
}

// MARK: - P6-e fence on the Direct route (decision 7)

// flippingGrants flips the account fallback → node → fallback the first time the router asks mayFallBack: after
// the router read the source and before its Direct write.
type flippingGrants struct {
	w       *world
	flipped bool
}

func (g *flippingGrants) MayFallBack(context.Context, string) (bool, error) {
	if !g.flipped {
		g.flipped = true
		g.w.mustFlip(0, "node")
		g.w.mustFlip(0, "fallback")
	}
	return true, nil
}

// fencedDirect is the provider behind the engine's fence: it refuses (a passing deferral, as EngineDirect maps the
// engine's ErrSourceChanged) a write whose generation isn't the account's current one, and records the others.
type fencedDirect struct {
	w           *world
	generations []int64
	written     int
}

func (d *fencedDirect) check(account string, generation int64) error {
	d.generations = append(d.generations, generation)
	source, err := d.w.db.AccountMailSourceOf(d.w.ctx, account)
	if err != nil {
		return err
	}
	if source.Generation != generation {
		return &router.DirectDeferral{Reason: "This account's mail is handled by your server again."}
	}
	d.written++
	return nil
}

func (d *fencedDirect) Perform(_ context.Context, account string, _ sqlite.MailIntentKind, _ string, _ *string, generation int64) error {
	return d.check(account, generation)
}

func (d *fencedDirect) SaveDraft(_ context.Context, draft sqlite.DraftRecord, _ string, generation int64) error {
	return d.check(draft.AccountID, generation)
}

func TestAFlipBetweenTheRoutersReadAndTheDirectWriteRefusesTheStaleWrite(t *testing.T) {
	w := scenario(t, "fallback")
	id := w.seed("m1", 0, false)
	before, err := w.db.AccountMailSourceOf(w.ctx, w.accounts[0])
	if err != nil {
		t.Fatal(err)
	}
	direct := &fencedDirect{w: w}
	grants := &flippingGrants{w: w}
	w.rebuild(func(cfg *router.Config) { cfg.Direct = direct; cfg.Grants = grants })
	d := w.perform(markRead, id)
	eq(t, direct.generations, []int64{before.Generation}, "the write carries the generation the router read")
	eq(t, direct.written, 0, "the stale write never reached the provider")
	eq(t, d.State, sqlite.MailIntentPending, "deferred: back to pending")
	eq(t, routeOf(w.intent(d.OperationID)), "", "no route")
	// The next pass reads the new source and writes under it.
	w.drain(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "drained under the new source")
	eq(t, direct.generations[1], before.Generation+2, "the retry carries the new generation")
	eq(t, direct.written, 1, "written once")
}

// mayFallBack over the stored grant (decision 5): a Google grant that lost the mail scope (calendar only) never
// writes Direct; the change stays pending, unrouted. With the mail scope it goes.
func TestAGoogleGrantWithoutTheMailScopeStaysPending(t *testing.T) {
	w := scenario(t, "fallback")
	id := w.seed("m1", 0, false)
	scopes := provider.GoogleCalendarScopes()
	w.rebuild(func(cfg *router.Config) {
		cfg.Grants = router.ScopeGrants{Read: func(context.Context, string) (string, []string, bool, error) {
			return "google", scopes, true, nil
		}}
	})
	d := w.perform(markRead, id)
	eq(t, d.State, sqlite.MailIntentPending, "pending")
	eq(t, d.Outcome, router.OutcomeWaitingForNode, "outcome")
	eq(t, routeOf(w.intent(d.OperationID)), "", "no route")
	eq(t, len(w.direct.log()), 0, "never written Direct")
	scopes = append(scopes, provider.GmailMailScope)
	w.drain(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "with the mail scope it goes Direct")
	eq(t, len(w.direct.log()), 1, "written once")
}

// settleRetainedReceipt reads a retained non-result answer as Swift's catch does: a Node problem that says it can't
// be reached now (unavailable, unauthorized) holds the change pending, unsent; any other definite answer lets it go.
func TestARetainedUnavailableOrUnauthorizedProblemHoldsTheChange(t *testing.T) {
	problem := func(status int, category string) *nodeclient.Response {
		body, _ := json.Marshal(map[string]any{"kind": "node-sync.problem.v1", "category": category, "message": "x"})
		return &nodeclient.Response{Status: status, Header: http.Header{"Content-Type": {"application/problem+json"}}, Body: body}
	}
	for _, c := range []struct {
		name     string
		retained *nodeclient.Response
		held     bool
	}{
		{"unavailable", problem(http.StatusServiceUnavailable, "unavailable"), true},
		{"unauthorized", problem(http.StatusUnauthorized, "unauthorized"), true},
		{"invalid request", problem(http.StatusBadRequest, "invalid_request"), false},
		{"not found", &nodeclient.Response{Status: http.StatusNotFound}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := scenario(t, "node")
			id := w.seed("m1", 0, true)
			w.sessions.transport.Retain(c.retained)
			d := w.perform(markRead, id)
			if c.held {
				eq(t, d.State, sqlite.MailIntentPending, "held pending")
				eq(t, w.node.MutationPostCount(), 0, "never posted")
			} else {
				eq(t, d.Outcome, router.OutcomeConfirmed, "a definite foreign answer lets the change go on")
				eq(t, w.node.MutationPostCount(), 1, "posted")
			}
		})
	}
}

// The Direct send of the scenario doubles (P6-r2): as their draft save.

func (d *lockingDirect) Send(context.Context, sqlite.DraftRecord, string, int64) error { return nil }

func (d *unreachableDirect) Send(ctx context.Context, draft sqlite.DraftRecord, _ string, generation int64) error {
	return d.SaveDraft(ctx, draft, "", generation)
}

func (d *gatedDirect) Send(context.Context, sqlite.DraftRecord, string, int64) error { return nil }

func (d *fencedDirect) Send(_ context.Context, draft sqlite.DraftRecord, _ string, generation int64) error {
	return d.check(draft.AccountID, generation)
}

// commitCopy mirrors one more Node message for an already mirrored local message: another folder copy of the same
// RFC message, which a Node on a non-Gmail account holds as its own message.
func (w *world) commitCopy(nodeMessage, id, path string, uid int64) {
	w.t.Helper()
	message := map[string]any{"id": id, "from": "a@example.test", "subject": "Hi", "preview": "Hi", "body": "Hi", "isSeen": false,
		"mailboxPath": path, "isDeleted": false, "references": []string{}, "to": []string{"b@example.test"}, "cc": []string{}}
	membership := map[string]any{"key": map[string]any{"accountID": w.accounts[0], "mailboxPath": path, "uidValidity": 1, "uid": uid}, "flags": []string{}}
	if _, err := w.apply(sqlite.FamilyMirror, map[string]any{"kind": "CommitMirroredMessage", "message": message,
		"metadata": map[string]any{"to": []string{}, "cc": []string{}, "bcc": []string{}, "attachments": []any{}, "messageIdentifiers": []string{}},
		"scope":    w.scope(0), "nodeMessageID": nodeMessage, "memberships": []any{membership}, "notification": map[string]any{"kind": "ineligible"},
		"preserveExistingBodies": false, "hydration": "complete", "nodeAttachmentIDs": []string{}}, w.clock.Now()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) acceptedMessageIDs(operationID string) []string {
	w.t.Helper()
	_, variant := w.accepted(operationID)
	raw, _ := variant["messageIDs"].([]any)
	ids := make([]string, len(raw))
	for i, value := range raw {
		ids[i], _ = value.(string)
	}
	return ids
}

// MR-2: one local message can be several Node messages (a Node on a generic IMAP account holds each folder copy as
// its own). A change goes to the Node messages that own the copies it acts on: an archive to every Inbox copy and
// not to the Sent one, a read change to all of them. Sending only the lowest ID left a copy in the Inbox, which
// came back on its next upsert, or acted on the wrong folder's copy.
func TestAChangeGoesToEveryNodeCopyItActsOn(t *testing.T) {
	w := scenario(t, "node")
	id := w.seed("dup", 0, true)
	w.commitCopy("node-dup-b", id, "INBOX", 9001)
	w.commitCopy("node-a-sent", id, "Sent", 9002)

	read := w.perform(markRead, id)
	eq(t, w.state(read.OperationID), sqlite.MailIntentConfirmed, "read")
	eq(t, w.acceptedMessageIDs(read.OperationID), []string{"node-a-sent", "node-dup", "node-dup-b"}, "a read change names every copy")
	w.advance(1)
	archived := w.perform(archive, id)
	eq(t, w.state(archived.OperationID), sqlite.MailIntentConfirmed, "archive")
	eq(t, w.acceptedMessageIDs(archived.OperationID), []string{"node-dup", "node-dup-b"}, "an archive names the Inbox copies only")
}
