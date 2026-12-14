package router_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/policy/sendrequest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The approved-send cases of Tests/PlainpostServiceTests/ServiceMailActionRoutingTests.swift (Task 17's fix
// rounds), over router-v1's world: the host's claim (claimSendRequestForDelivery with a fresh operation ID) is the
// store's ClaimSendRequest here; RouteApprovedSend is the core half of ServiceApprovedSendRouting.handoff, and
// ReconcileApprovedSends/ApprovedSendReconciler its reconcile. The browser-reply wait and the vault-lock cases stay
// with the Swift handoff (they test the service's wait, not the routing).

var agent = sendrequest.Actor{ID: "codex", Kind: "agent", RequestSend: true}

// approvalDraft stores an agent draft of account 0 and its pending send request.
func (w *world) approvalDraft(ref string) (sqlite.DraftRecord, string) {
	w.t.Helper()
	draft := w.storeDraft(sqlite.DraftRecord{ID: "drf_agent_" + ref, AccountID: w.accounts[0], From: "user0@example.test",
		To: []string{"to@example.test"}, Cc: []string{}, Bcc: []string{}, Subject: "Agent reply", BodyPlain: "Hello " + ref, CreatedBy: agent.ID,
		AIGenerated: true})
	request, err := w.db.RequestSend(w.ctx, sqlite.RequestSendInput{DraftID: draft.ID, Actor: agent, Now: w.clock.Now()})
	if err != nil {
		w.t.Fatal(err)
	}
	return draft, request.Request.ID
}

// claim is the host's claim of a new approval: pending → sending with a fresh operation ID.
func (w *world) claim(requestID string, draft sqlite.DraftRecord) string {
	w.t.Helper()
	operationID := router.NewOperationID()
	if _, err := w.db.ClaimSendRequest(w.ctx, requestID, "local-user", draft.ContentHash(), operationID); err != nil {
		w.t.Fatal(err)
	}
	return operationID
}

// approve is the host's handoff: the claim, then ApprovedSendRoute.
func (w *world) approve(requestID string, draft sqlite.DraftRecord) router.ApprovedRoute {
	w.t.Helper()
	w.claim(requestID, draft)
	route, err := w.router.RouteApprovedSend(w.ctx, requestID, "")
	if err != nil {
		w.t.Fatal(err)
	}
	return route
}

func (w *world) requestStatus(requestID string) string {
	w.t.Helper()
	request, found, err := w.db.LoadSendRequest(w.ctx, requestID)
	if err != nil || !found {
		w.t.Fatalf("request %s: %v", requestID, err)
	}
	return request.Status
}

func (w *world) reconcile() {
	w.t.Helper()
	if _, ok := w.router.ReconcileApprovedSends(w.ctx, -1e18); !ok {
		w.t.Fatal("the reconcile read failed")
	}
}

func sendKinds(w *world) []string {
	var out []string
	for _, kind := range w.node.AcceptedKinds() {
		if kind == "save_draft" || kind == "send" {
			out = append(out, kind)
		}
	}
	return out
}

func TestAnApprovedSendOfANodeAccountIsQueuedThenSentThroughTheNodeAndTheRequestFollows(t *testing.T) {
	w := scenario(t, "node")
	draft, request := w.approvalDraft("one")
	w.sessions.setReachable(false)

	route := w.approve(request, draft)

	if route.RequestStatus != sqlite.RequestSending || w.requestStatus(request) != sqlite.RequestSending {
		t.Fatalf("queued: not sent, not failed: %+v", route)
	}
	queued := w.allIntents(0)
	if len(queued) != 1 || queued[0].Kind != sqlite.MailIntentSend || queued[0].State != sqlite.MailIntentPending {
		t.Fatalf("journal %+v", queued)
	}
	stored, _, _ := w.db.LoadSendRequest(w.ctx, request)
	if queued[0].OperationID != stored.DeliveryOperationID {
		t.Fatal("the approval records the intent it was claimed for")
	}
	w.reconcile()
	if w.requestStatus(request) != sqlite.RequestSending {
		t.Fatal("a queued send moves nothing")
	}

	w.sessions.setReachable(true)
	w.drain(0)
	w.reconcile()

	if w.state(queued[0].OperationID) != sqlite.MailIntentConfirmed || w.requestStatus(request) != sqlite.RequestSent {
		t.Fatalf("intent %s, request %s", w.state(queued[0].OperationID), w.requestStatus(request))
	}
	if got := sendKinds(w); !slices.Equal(got, []string{"save_draft", "send"}) {
		t.Fatalf("kinds %v", got)
	}
	// The Node owns the Sent copy; the local record shares its canonical ID.
	sent := identity.SentMessageID(draft.AccountID, draft.ID)
	if rows := w.countRows(`SELECT id FROM messages WHERE id = ?`, sent); rows != 1 {
		t.Fatalf("local Sent copy %s: %d rows", sent, rows)
	}
}

func TestAnApprovedSendRejectedByTheNodeLaterFailsItsRequest(t *testing.T) {
	w := scenario(t, "node")
	draft, request := w.approvalDraft("rejected")
	w.node.ScriptMutationStates("rejected")

	route := w.approve(request, draft)

	if route.RequestStatus != sqlite.RequestFailed || w.requestStatus(request) != sqlite.RequestFailed {
		t.Fatalf("route %+v, request %s", route, w.requestStatus(request))
	}
}

func TestALeaseRecoveredApprovedDeliveryWithAJournaledIntentIsSentOnceAndNeverDirectly(t *testing.T) {
	w := scenario(t, "node")
	draft, request := w.approvalDraft("lease")
	w.sessions.setReachable(false)
	// A delivery that claimed and journaled its intent, then lost its lease: the request is uncertain on missing
	// information, the intent pending.
	operationID := w.claim(request, draft)
	hash := draft.ContentHash()
	if _, err := w.router.SendIntent(w.ctx, draft.ID, &hash, operationID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.db.SettleRoutedSendRequest(w.ctx, request, sqlite.RequestDeliveryUncertain, operationID); err != nil {
		t.Fatal(err)
	}
	// A retried job re-claims nothing (the request isn't pending): it reaches the reconciler only.
	if _, err := w.router.RouteApprovedSend(w.ctx, request, ""); err != nil {
		t.Fatal(err)
	}
	w.sessions.setReachable(true)
	w.drain(0)
	w.settle(0)
	w.reconcile()

	if calls := w.direct.log(); len(calls) != 0 {
		t.Fatalf("never also sent directly: %v", calls)
	}
	if rows := w.allIntents(0); len(rows) != 1 {
		t.Fatalf("one approval, one intent: %d", len(rows))
	}
	if w.requestStatus(request) != sqlite.RequestSent {
		t.Fatalf("the journal's confirmation is authoritative: %s", w.requestStatus(request))
	}
	if sends := slices.DeleteFunc(sendKinds(w), func(kind string) bool { return kind != "send" }); len(sends) != 1 {
		t.Fatalf("sends %v", sends)
	}
}

func TestARetriedApprovalReusesItsIntentAndSendsOnce(t *testing.T) {
	w := scenario(t, "node")
	draft, request := w.approvalDraft("retry")
	w.sessions.setReachable(false)
	w.approve(request, draft)
	// The job is retried (or lease-recovered) while the request is still sending.
	again, err := w.router.RouteApprovedSend(w.ctx, request, "")
	if err != nil || again.Dispatch == nil {
		t.Fatalf("again %+v %v", again, err)
	}
	if rows := w.allIntents(0); len(rows) != 1 {
		t.Fatalf("one approval, one intent: %d", len(rows))
	}
	w.sessions.setReachable(true)
	w.drain(0)
	w.reconcile()
	if w.requestStatus(request) != sqlite.RequestSent || len(sendKinds(w)) != 2 {
		t.Fatalf("request %s, kinds %v", w.requestStatus(request), sendKinds(w))
	}
}

func TestARequestClaimedByAnUnroutedAttemptBecomesUncertainNotResent(t *testing.T) {
	w := scenario(t, "node")
	draft, request := w.approvalDraft("unrouted")
	// The direct SMTP path claimed it (no operation ID) before the account became Node-backed.
	if _, err := w.db.ClaimSendRequest(w.ctx, request, "local-user", draft.ContentHash(), ""); err != nil {
		t.Fatal(err)
	}

	route, err := w.router.RouteApprovedSend(w.ctx, request, "")

	if err != nil || route.Dispatch != nil || route.RequestStatus != sqlite.RequestDeliveryUncertain {
		t.Fatalf("route %+v %v", route, err)
	}
	if w.requestStatus(request) != sqlite.RequestDeliveryUncertain || len(w.allIntents(0)) != 0 || len(sendKinds(w)) != 0 {
		t.Fatal("it may have been sent: uncertain, never routed")
	}
}

func TestAnUnclaimedRequestIsNotRouted(t *testing.T) {
	w := scenario(t, "node")
	_, request := w.approvalDraft("unclaimed")
	if _, err := w.router.RouteApprovedSend(w.ctx, request, ""); !errors.Is(err, router.ErrSendRequestNotClaimed) {
		t.Fatalf("err %v", err)
	}
	if _, err := w.router.RouteApprovedSend(w.ctx, "srq_missing", ""); !errors.Is(err, router.ErrSendRequestNotFound) {
		t.Fatalf("err %v", err)
	}
	if len(w.allIntents(0)) != 0 {
		t.Fatal("journaled")
	}
}

func TestAnApprovedSendOfADirectAccountIsNotRouted(t *testing.T) {
	w := scenario(t, "direct")
	draft, request := w.approvalDraft("direct")
	w.claim(request, draft)
	if _, err := w.router.RouteApprovedSend(w.ctx, request, ""); !errors.Is(err, router.ErrNotNodeBacked) {
		t.Fatalf("err %v", err)
	}
}

func TestAPossiblySentRequestFailsOnlyWhenItsOwnIntentAuthoritativelyFailed(t *testing.T) {
	w := scenario(t, "node")
	draft, request := w.approvalDraft("possibly")
	w.sessions.setReachable(false)
	operationID := w.claim(request, draft)
	hash := draft.ContentHash()
	if _, err := w.router.SendIntent(w.ctx, draft.ID, &hash, operationID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.db.SettleRoutedSendRequest(w.ctx, request, sqlite.RequestDeliveryUncertain, operationID); err != nil {
		t.Fatal(err)
	}
	w.reconcile()
	if w.requestStatus(request) != sqlite.RequestDeliveryUncertain {
		t.Fatal("a pending intent decides nothing")
	}
	if _, err := w.apply(sqlite.FamilyJournal, map[string]any{"kind": "RefuseUnroutedMailIntent", "operationID": operationID,
		"now": sqlite.TimeSeconds(w.clock.Now())}, w.clock.Now()); err != nil {
		t.Fatal(err)
	}
	refused := w.intent(operationID).UpdatedAt
	if _, ok := w.router.ReconcileApprovedSends(w.ctx, refused+60); !ok {
		t.Fatal("read failed")
	}
	if w.requestStatus(request) != sqlite.RequestDeliveryUncertain {
		t.Fatal("only intents that changed since the last sweep are looked at")
	}
	if _, ok := w.router.ReconcileApprovedSends(w.ctx, refused-60); !ok {
		t.Fatal("read failed")
	}
	if w.requestStatus(request) != sqlite.RequestFailed {
		t.Fatalf("request %s", w.requestStatus(request))
	}
}

func TestTheSweepWatermarkFollowsTheNewestChangeSeenNotTheClock(t *testing.T) {
	w := scenario(t, "node")
	uncertain := func(ref string, at float64) string {
		draft, request := w.approvalDraft(ref)
		operationID := w.claim(request, draft)
		hash := draft.ContentHash()
		for _, op := range []map[string]any{
			{"kind": "JournalMailIntent", "operationID": operationID, "accountID": w.accounts[0], "intentKind": "send", "draftID": draft.ID,
				"contentHash": hash, "now": at},
			{"kind": "BeginMailIntentDispatch", "operationID": operationID, "route": "node", "now": at},
			{"kind": "RecordMailIntentOutcome", "operationID": operationID, "state": "confirmed", "now": at},
		} {
			if _, err := w.apply(sqlite.FamilyJournal, op, w.clock.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := w.db.SettleRoutedSendRequest(w.ctx, request, sqlite.RequestDeliveryUncertain, operationID); err != nil {
			t.Fatal(err)
		}
		return request
	}
	past := sqlite.TimeSeconds(w.clock.Now()) - 3600
	first := uncertain("first", past)
	reconciler := router.NewApprovedSendReconciler(w.router)
	reconciler.Sweep(w.ctx)
	if w.requestStatus(first) != sqlite.RequestSent {
		t.Fatalf("first %s", w.requestStatus(first))
	}
	if got := reconciler.Watermark(); fmt.Sprintf("%.2f", got) != fmt.Sprintf("%.2f", past-1) {
		t.Fatalf("the newest change seen, less the overlap, not the clock: %f want %f", got, past-1)
	}
	// A row committed later with an earlier stamp than the clock is still found.
	second := uncertain("second", past+30)
	reconciler.Sweep(w.ctx)
	if w.requestStatus(second) != sqlite.RequestSent {
		t.Fatalf("second %s", w.requestStatus(second))
	}
	if got := reconciler.Watermark(); fmt.Sprintf("%.2f", got) != fmt.Sprintf("%.2f", past+29) {
		t.Fatalf("watermark %f", got)
	}
}

func TestApprovedRequestStatusFollowsTheRow(t *testing.T) {
	direct, node := sqlite.MailIntentRouteDirect, sqlite.MailIntentRouteNode
	cases := []struct {
		state sqlite.MailIntentState
		route *sqlite.MailIntentRoute
		held  bool
		want  string
	}{
		{sqlite.MailIntentConfirmed, &node, false, sqlite.RequestSent},
		{sqlite.MailIntentFailed, &direct, false, sqlite.RequestFailed},
		{sqlite.MailIntentUncertain, &node, false, sqlite.RequestDeliveryUncertain},
		{sqlite.MailIntentUnconfirmed, &node, false, sqlite.RequestDeliveryUncertain},
		{sqlite.MailIntentDispatching, &direct, false, sqlite.RequestDeliveryUncertain},
		{sqlite.MailIntentDispatching, &direct, true, ""},
		{sqlite.MailIntentDispatching, &node, false, ""},
		{sqlite.MailIntentPending, nil, false, ""},
		{sqlite.MailIntentAdmitted, &node, false, ""},
	}
	for _, c := range cases {
		if got := router.ApprovedRequestStatus(c.state, c.route, c.held); got != c.want {
			t.Errorf("%s held %v: %q, want %q", c.state, c.held, got, c.want)
		}
	}
}

// Go-only (Swift's handoff takes no hash from its caller): a hash that contradicts the request's recorded approval
// is refused before anything is journaled, so an edit made after the approval can't go out under it.
func TestAnApprovedSendRefusesAHashTheApprovalDoesNotCover(t *testing.T) {
	w := scenario(t, "node")
	draft, request := w.approvalDraft("one")
	w.claim(request, draft)
	w.editDraft(draft.ID, "Edited after the approval")
	edited, _, err := w.db.LoadDraft(w.ctx, draft.ID)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := w.router.RouteApprovedSend(w.ctx, request, edited.ContentHash()); !errors.Is(err, router.ErrApprovedHashMismatch) {
		t.Fatalf("err %v", err)
	}
	eq(t, len(w.allIntents(0)), 0, "rows")
	eq(t, len(sendKinds(w)), 0, "sent")
}
