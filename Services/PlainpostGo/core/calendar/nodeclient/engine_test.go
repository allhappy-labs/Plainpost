package nodeclient

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
)

func receiptResult(t *testing.T, op, calendarState, delivery string) []byte {
	return encodeFamily(t, "command-result", wire.CalendarCommandResult{Receipt: wire.CalendarReceipt{OperationID: op, Owner: "google",
		Calendar: calendar.StepState(calendarState), Delivery: calendar.StepState(delivery), Event: "event-001"}})
}

func operationRead(t *testing.T, receipts []wire.CalendarReceipt, unknown ...string) []byte {
	if receipts == nil {
		receipts = []wire.CalendarReceipt{}
	}
	if unknown == nil {
		unknown = []string{}
	}
	return encodeFamily(t, "operation-read-result", wire.CalendarOperationReadResult{Receipts: receipts, UnknownOperationIDs: unknown})
}

func createCommand(op string) calendar.Command {
	return calendar.Command{OperationID: op, Connection: "4a7f52f8-0b83-4ce5-b4cc-9646a22e84ba", Generation: 1, Scope: "occurrence",
		Create: &calendar.Create{Calendar: "calendar-001", Title: "Planning", Start: calendar.CalendarTime{Kind: "date", Value: "2027-01-01", Timezone: "UTC"},
			End: calendar.CalendarTime{Kind: "date", Value: "2027-01-02", Timezone: "UTC"}, Repeat: "none", Guests: []string{}, Conference: "none"}}
}

func (w *world) receipts(e *Engine, ops ...string) ([]wire.CalendarReceipt, []string) {
	w.t.Helper()
	receipts, unknown, _, err := e.Receipts(w.ctx, testAccount, ops)
	if err != nil {
		w.t.Fatal(err)
	}
	return receipts, unknown
}

// The receipt follow loop: a command's receipt is kept in the ledger and read again on Swift's schedule until it
// settles; every change is calendarChanged{receipts}.
func TestEngineCommandFollowsTheReceiptUntilSettled(t *testing.T) {
	w := newWorld(t)
	e, db, seen := w.newEngine(true)
	w.answer(200, receiptResult(t, "op-1", "pending", "not_needed"))
	receipt, err := e.Command(w.ctx, testAccount, createCommand("op-1"))
	if err != nil || receipt.Calendar != "pending" {
		t.Fatalf("command %+v %v", receipt, err)
	}
	if got, _ := w.receipts(e, "op-1"); len(got) != 1 || got[0].Calendar != "pending" || !seen.has(ScopeReceipts) {
		t.Fatalf("receipts %+v", got)
	}
	if wait := e.Pass(w.ctx); wait != time.Second {
		t.Fatalf("next pass in %v, want 1s", wait)
	}
	w.clock.Advance(time.Second)
	w.answer(200, operationRead(t, []wire.CalendarReceipt{{OperationID: "op-1", Owner: "google", Calendar: "in_flight", Delivery: "not_needed", Event: "event-001"}}))
	if wait := e.Pass(w.ctx); wait != time.Second {
		t.Fatalf("second wait %v", wait)
	}
	w.clock.Advance(time.Second)
	w.answer(200, operationRead(t, []wire.CalendarReceipt{{OperationID: "op-1", Owner: "google", Calendar: "confirmed", Delivery: "not_needed", Event: "event-001", Revision: "r2"}}))
	if wait := e.Pass(w.ctx); wait != 0 {
		t.Fatalf("a settled receipt is still followed (%v)", wait)
	}
	got, unknown := w.receipts(e, "op-1", "op-never")
	if len(got) != 1 || got[0].Calendar != "confirmed" || got[0].Revision != "r2" || !slices.Equal(unknown, []string{"op-never"}) {
		t.Fatalf("settled %+v %v", got, unknown)
	}
	if _, ok, _ := db.NextNodeIntentCheck(w.ctx); ok {
		t.Fatal("still scheduled")
	}
	paths, _ := w.arrivals()
	if !slices.Equal(paths, []string{"POST /v1/calendar/commands", "POST /v1/calendar/operations/read", "POST /v1/calendar/operations/read"}) {
		t.Fatalf("arrivals %v", paths)
	}
}

// A receipt that isn't settled asks the core's loop for a pass, so its follow runs on FollowDelays and not on the
// loop's longer wait (a subscription's RefreshInterval); a settled one doesn't.
func TestEngineUnsettledReceiptNudgesTheLoop(t *testing.T) {
	w := newWorld(t)
	db := openStore(w.t, w.clock)
	nudges := 0
	e := New(Config{Transport: w.transport(), Clock: w.clock, Writer: true, Changed: (&changes{}).add, Nudge: func() { nudges++ },
		Store: func(context.Context) (Store, func(), error) { return db, func() {}, nil }, Log: func(m string) { t.Log(m) }})
	t.Cleanup(e.Close)
	w.answer(200, receiptResult(t, "op-1", "pending", "not_needed"))
	if _, err := e.Command(w.ctx, testAccount, createCommand("op-1")); err != nil || nudges != 1 {
		t.Fatalf("pending: %v, %d nudges", err, nudges)
	}
	w.answer(200, receiptResult(t, "op-2", "confirmed", "not_needed"))
	if _, err := e.Command(w.ctx, testAccount, createCommand("op-2")); err != nil || nudges != 1 {
		t.Fatalf("settled: %v, %d nudges", err, nudges)
	}
}

// A lost answer leaves the operation followed and answers the error; Receipts has it in neither list until the
// Node says. "Unknown" within UnknownGrace of the send isn't believed; after it, it is.
func TestEngineCommandThatMayHaveArrivedIsFollowed(t *testing.T) {
	w := newWorld(t)
	e, _, _ := w.newEngine(true)
	w.node.Script(nodetest.Answer{Fail: nodetest.FailAfterDispatch}, nodetest.Answer{Fail: nodetest.FailAfterDispatch})
	if _, err := e.Command(w.ctx, testAccount, createCommand("op-lost")); KindOf(err) != DeliveryUncertain {
		t.Fatalf("lost: %v", err)
	}
	if got, unknown := w.receipts(e, "op-lost"); len(got)+len(unknown) != 0 {
		t.Fatalf("not known yet either way: %v %v", got, unknown)
	}
	w.clock.Advance(time.Second)
	// The lane's next slot first settles the lost command (it replays the same signed request; the real Node
	// answers it from its sequence record), then reads.
	w.answer(200, receiptResult(t, "op-lost", "pending", "not_needed"))
	w.answer(200, operationRead(t, nil, "op-lost"))
	e.Pass(w.ctx)
	if _, unknown := w.receipts(e, "op-lost"); len(unknown) != 0 {
		t.Fatal("unknown believed within the grace")
	}
	w.clock.Advance(UnknownGrace)
	w.answer(200, operationRead(t, nil, "op-lost"))
	e.Pass(w.ctx)
	if _, unknown := w.receipts(e, "op-lost"); !slices.Equal(unknown, []string{"op-lost"}) {
		t.Fatalf("unknown after the grace: %v", unknown)
	}
	// The command was signed once: every later arrival of it is the lane's replay of the same request.
	first := true
	for _, a := range w.node.Arrivals() {
		if a.Path != "/v1/calendar/commands" {
			continue
		}
		if !first && !a.Replay {
			t.Fatal("the command was sent again, not replayed")
		}
		first = false
	}
}

// Nothing reached the Node: the operation leaves the ledger (unknown) and the error is the caller's.
func TestEngineCommandThatNeverLeftIsForgotten(t *testing.T) {
	w := newWorld(t)
	e, _, _ := w.newEngine(true)
	w.answer(409, problemBody("conflict", "calendar_index_pending"))
	response := calendar.Participation("accepted")
	command := calendar.Command{OperationID: "op-pending", Connection: "c", Generation: 1, Event: "identity", Invitation: "inv", Revision: "r", Scope: "occurrence", Response: &response}
	if _, err := e.Command(w.ctx, testAccount, command); KindOf(err) != CalendarIndexPending {
		t.Fatalf("index pending: %v", err)
	}
	if _, unknown := w.receipts(e, "op-pending"); !slices.Equal(unknown, []string{"op-pending"}) {
		t.Fatalf("nothing was admitted: %v", unknown)
	}
	w.node.FailBeforeDispatch("/v1/calendar/", 1)
	if _, err := e.Command(w.ctx, testAccount, createCommand("op-unreachable")); KindOf(err) != Unavailable {
		t.Fatalf("unreachable: %v", err)
	}
	if _, unknown := w.receipts(e, "op-unreachable"); !slices.Equal(unknown, []string{"op-unreachable"}) {
		t.Fatalf("never left: %v", unknown)
	}
	if wait := e.Pass(w.ctx); wait != 0 {
		t.Fatalf("something is followed: %v", wait)
	}
}

// The follow ends after FollowGiveUp even when the Node never answers the receipt reads again (removed, unreachable):
// the operation is abandoned and nothing more is due.
func TestEngineFollowGivesUpWhenReceiptsNeverAnswer(t *testing.T) {
	w := newWorld(t)
	e, db, _ := w.newEngine(true)
	if _, err := e.Follow(w.ctx, testAccount, createCommand("op-gone")); err != nil {
		t.Fatal(err)
	}
	w.clock.Advance(FollowGiveUp + time.Minute)
	w.answer(503, problemBody("unavailable", ""))
	if wait := e.Pass(w.ctx); wait != 0 {
		t.Fatalf("still followed after the give-up: next pass in %v", wait)
	}
	rows, err := db.NodeIntents(w.ctx, testAccount, []string{"op-gone"})
	if err != nil || rows["op-gone"].State != IntentAbandoned {
		t.Fatalf("intent %+v %v", rows["op-gone"], err)
	}
}

// P7-u1 review: giving up is a terminal, visible outcome. Receipts lists the operation as abandoned (its last receipt,
// if any, still in receipts, never as unknown), calendarChanged{receipts} names it once, and nothing reads it again.
func TestEngineFollowGiveUpIsATerminalReceiptState(t *testing.T) {
	w := newWorld(t)
	e, _, seen := w.newEngine(true)
	w.answer(200, receiptResult(t, "op-held", "pending", "not_needed"))
	if _, err := e.Command(w.ctx, testAccount, createCommand("op-held")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Follow(w.ctx, testAccount, createCommand("op-gone")); err != nil {
		t.Fatal(err)
	}
	seen.reset()
	w.clock.Advance(FollowGiveUp + time.Minute)
	w.answer(503, problemBody("unavailable", ""))
	e.Pass(w.ctx)
	receipts, unknown, abandoned, err := e.Receipts(w.ctx, testAccount, []string{"op-held", "op-gone"})
	if err != nil || len(unknown) != 0 || !slices.Equal(abandoned, []string{"op-held", "op-gone"}) {
		t.Fatalf("receipts %+v unknown %v abandoned %v %v", receipts, unknown, abandoned, err)
	}
	if len(receipts) != 1 || receipts[0].OperationID != "op-held" || receipts[0].Calendar != "pending" {
		t.Fatalf("the last receipt isn't kept: %+v", receipts)
	}
	announce := func() (n int, ops []string) {
		seen.mu.Lock()
		defer seen.mu.Unlock()
		for _, c := range seen.list {
			if c.scope == ScopeReceipts {
				n++
				ops = append(ops, c.operations...)
			}
		}
		return n, ops
	}
	n, ops := announce()
	slices.Sort(ops)
	if n != 1 || !slices.Equal(ops, []string{"op-gone", "op-held"}) {
		t.Fatalf("give-up announced %d times: %v", n, ops)
	}
	before, _ := w.arrivals()
	w.clock.Advance(FollowGiveUp)
	if wait := e.Pass(w.ctx); wait != 0 {
		t.Fatalf("still followed: %v", wait)
	}
	if after, _ := w.arrivals(); len(after) != len(before) {
		t.Fatalf("read again after the give-up: %v", after[len(before):])
	}
	if n, _ := announce(); n != 1 {
		t.Fatalf("announced again (%d)", n)
	}
}

// CalendarFollowOperation: an app's pending operation joins the ledger once (a repeat is a no-op) and is read, never
// sent.
func TestEngineFollowTakesOverAnAppIntent(t *testing.T) {
	w := newWorld(t)
	e, _, seen := w.newEngine(true)
	if known, err := e.Follow(w.ctx, testAccount, createCommand("op-app")); known || err != nil {
		t.Fatalf("follow %v %v", known, err)
	}
	if known, _ := e.Follow(w.ctx, testAccount, createCommand("op-app")); !known {
		t.Fatal("a repeat isn't known")
	}
	w.answer(200, operationRead(t, []wire.CalendarReceipt{{OperationID: "op-app", Owner: "google", Calendar: "confirmed", Delivery: "not_needed", Event: "event-001"}}))
	e.Pass(w.ctx)
	if got, _ := w.receipts(e, "op-app"); len(got) != 1 || got[0].Calendar != "confirmed" || !seen.has(ScopeReceipts) {
		t.Fatalf("followed %+v", got)
	}
	if paths, _ := w.arrivals(); !slices.Equal(paths, []string{"POST /v1/calendar/operations/read"}) {
		t.Fatalf("arrivals %v", paths)
	}
}

func testWindow() calendar.Window {
	return calendar.Window{Start: time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC), Timezone: "Europe/Zurich"}
}

// Refresh fills the cache the calls answer from; a subscription refreshes every RefreshInterval until its lease
// ends, and a renewal of the same window within RefreshFloor doesn't fetch.
func TestEngineRefreshAndTheFiveMinuteSubscription(t *testing.T) {
	w := newWorld(t)
	e, _, seen := w.newEngine(true)
	window := testWindow()
	_, page := windowPage(t, "", "event-001")
	w.answer(200, fixture(t, "capabilities"))
	w.answer(200, fixture(t, "connectionsResult"))
	w.answer(200, page)
	yes := true
	state, err := e.Refresh(w.ctx, testAccount, &window, &yes)
	if err != nil || state.Coverage != "complete" || state.RefreshedAt != "2026-10-24T12:00:00Z" {
		t.Fatalf("refresh %+v %v", state, err)
	}
	if !seen.has(ScopeWindow) || !seen.has(ScopeConnections) || !seen.has(ScopeAccess) || !e.Subscribed(testAccount) {
		t.Fatal("changes or subscription missing")
	}
	view, err := e.Window(w.ctx, testAccount, window, nil, false)
	if err != nil || view.Stale || len(view.Events) != 1 || view.Events[0].Color != "#123456" {
		t.Fatalf("view %+v %v", view, err)
	}
	if got := view.Events[0].Times; !got.Start.Equal(time.Date(2026, 10, 25, 8, 0, 0, 0, time.UTC)) || got.StartDay != "" {
		t.Fatalf("span %+v", got)
	}
	if access, _ := e.Access(w.ctx, testAccount); access != AccessReady {
		t.Fatalf("access %s", access)
	}
	// A renewal right away doesn't fetch.
	before := len(w.node.Arrivals())
	if _, err := e.Refresh(w.ctx, testAccount, &window, &yes); err != nil || len(w.node.Arrivals()) != before {
		t.Fatalf("renewal fetched: %v", err)
	}
	// Five minutes on, the pass refreshes it (connections and the window with refresh).
	if wait := e.Pass(w.ctx); wait != RefreshInterval {
		t.Fatalf("next pass in %v", wait)
	}
	w.clock.Advance(RefreshInterval)
	w.answer(200, fixture(t, "connectionsResult"))
	w.answer(200, page)
	e.Pass(w.ctx)
	paths, bodies := w.arrivals()
	if len(paths) != before+2 || !strings.Contains(string(bodies[len(bodies)-1]), `"refresh":true`) {
		t.Fatalf("subscribed refresh %v", paths)
	}
	// A window older than StaleAfter is stale.
	w.clock.Advance(StaleAfter + time.Second)
	if view, _ := e.Window(w.ctx, testAccount, window, nil, false); !view.Stale {
		t.Fatal("an old window isn't stale")
	}
	// The lease ends without a renewal.
	w.clock.Advance(SubscriptionLease)
	e.Pass(w.ctx)
	if e.Subscribed(testAccount) {
		t.Fatal("the subscription outlived its lease")
	}
	// A refresh without subscribe ends it, as does EndSubscriptions (lifecycle background).
	w.answer(200, fixture(t, "connectionsResult"))
	w.answer(200, page)
	if _, err := e.Refresh(w.ctx, testAccount, &window, &yes); err != nil || !e.Subscribed(testAccount) {
		t.Fatalf("subscribe: %v", err)
	}
	w.answer(200, fixture(t, "connectionsResult"))
	w.answer(200, page)
	if _, err := e.Refresh(w.ctx, testAccount, &window, nil); err != nil || e.Subscribed(testAccount) {
		t.Fatalf("a plain refresh kept the subscription: %v", err)
	}
	w.answer(200, fixture(t, "connectionsResult"))
	w.answer(200, page)
	if _, err := e.Refresh(w.ctx, testAccount, &window, &yes); err != nil {
		t.Fatal(err)
	}
	e.EndSubscriptions()
	if e.Subscribed(testAccount) {
		t.Fatal("EndSubscriptions kept one")
	}
	// subscribe:false ends it at once.
	w.answer(200, fixture(t, "connectionsResult"))
	w.answer(200, page)
	if _, err := e.Refresh(w.ctx, testAccount, &window, &yes); err != nil || !e.Subscribed(testAccount) {
		t.Fatalf("subscribe again: %v", err)
	}
	no := false
	w.answer(200, fixture(t, "connectionsResult"))
	w.answer(200, page)
	if _, err := e.Refresh(w.ctx, testAccount, &window, &no); err != nil || e.Subscribed(testAccount) {
		t.Fatalf("unsubscribe: %v", err)
	}
}

// Calls never touch the network: a miss answers what the cache has and queues a background read the pass runs.
func TestEngineCallsQueueBackgroundReads(t *testing.T) {
	w := newWorld(t)
	e, _, seen := w.newEngine(true)
	window := testWindow()
	if view, err := e.Window(w.ctx, testAccount, window, nil, false); err != nil || !view.Stale || view.Cached || len(view.Events) != 0 {
		t.Fatalf("miss %+v %v", view, err)
	}
	if _, err := e.Event(w.ctx, testAccount, "event-001"); KindOf(err) != Unavailable {
		t.Fatalf("event miss: %v", err)
	}
	if got, err := e.Invitations(w.ctx, testAccount, []string{"message-001"}); err != nil || len(got) != 0 {
		t.Fatalf("invitations miss %v %v", got, err)
	}
	if access, _ := e.Access(w.ctx, testAccount); access != AccessUnavailable {
		t.Fatalf("access before a read: %s", access)
	}
	if paths, _ := w.arrivals(); len(paths) != 0 {
		t.Fatalf("a call went to the Node: %v", paths)
	}
	// The pass reads, by account and kind: connections, window (no refresh), event, invitations.
	_, page := windowPage(t, "", "event-001")
	w.answer(200, fixture(t, "connectionsResult"))
	w.answer(200, page)
	w.answer(200, fixture(t, "eventResult"))
	w.answer(200, fixture(t, "invitationReadResult"))
	if wait := e.Pass(w.ctx); wait != 0 {
		t.Fatalf("wait %v", wait)
	}
	paths, bodies := w.arrivals()
	if !slices.Equal(paths, []string{"POST /v1/calendar/connections/read", "POST /v1/calendar/window", "POST /v1/calendar/event", "POST /v1/calendar/invitations"}) ||
		strings.Contains(string(bodies[1]), "refresh") {
		t.Fatalf("background reads %v", paths)
	}
	if !seen.has(ScopeInvitations) || !seen.has(ScopeWindow) {
		t.Fatal("no change announced")
	}
	if view, _ := e.Window(w.ctx, testAccount, window, nil, false); !view.Cached || len(view.Events) != 1 {
		t.Fatalf("window after %+v", view)
	}
	if event, err := e.Event(w.ctx, testAccount, "event-001"); err != nil || event.ConferenceURL == "" {
		t.Fatalf("event after %+v %v", event, err)
	}
	got, err := e.Invitations(w.ctx, testAccount, []string{"message-001", "message-002"})
	if err != nil || len(got) != 1 || got[0].ID != "invitation-001" {
		t.Fatalf("invitations after %+v %v", got, err)
	}
	// message-002 was never read: the next pass reads it alone (a repeat within FetchRetry waits).
	w.answer(200, fixture(t, "invitationReadResult"))
	w.clock.Advance(FetchRetry)
	e.Pass(w.ctx)
	if got, _ := e.Invitations(w.ctx, testAccount, []string{"message-001", "message-002"}); len(got) != 2 {
		t.Fatalf("both after %+v", got)
	}
}

func TestEngineWindowFiltersHiddenAndDeclined(t *testing.T) {
	w := newWorld(t)
	e, _, _ := w.newEngine(true)
	window := testWindow()
	page, _ := windowPage(t, "", "event-001", "event-002", "event-003")
	page.Events[1].Response = "declined"
	page.Events[2].CalendarID = "calendar-002"
	w.answer(200, fixture(t, "capabilities"))
	w.answer(200, fixture(t, "connectionsResult"))
	w.answer(200, encodeFamily(t, "window-result", page))
	if _, err := e.Refresh(w.ctx, testAccount, &window, nil); err != nil {
		t.Fatal(err)
	}
	view, err := e.Window(w.ctx, testAccount, window, []string{"calendar-002"}, false)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, event := range view.Events {
		ids = append(ids, event.Event.ID)
	}
	if !slices.Equal(ids, []string{"event-001"}) {
		t.Fatalf("filtered %v", ids)
	}
	view, _ = e.Window(w.ctx, testAccount, window, nil, true)
	if len(view.Events) != 3 {
		t.Fatalf("all %d", len(view.Events))
	}
}

func TestEngineAccessStates(t *testing.T) {
	w := newWorld(t)
	e, db, _ := w.newEngine(true)
	if err := db.PutNodeConnections(w.ctx, testAccount, []byte(`[]`), w.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if access, _ := e.Access(w.ctx, testAccount); access != AccessConnect {
		t.Fatalf("no connections: %s", access)
	}
	caps := encodeFamily(t, "capabilities", wire.CalendarCapabilities{Version: 1, Providers: []string{"google"}, Enabled: false})
	if err := db.PutNodeCapabilities(w.ctx, testAccount, caps, w.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if access, _ := e.Access(w.ctx, testAccount); access != AccessUnavailable {
		t.Fatalf("calendar off: %s", access)
	}
}

// A reader core's engine answers calls only: it sends nothing and queues nothing.
func TestEngineOnAReaderSendsNothing(t *testing.T) {
	w := newWorld(t)
	e, _, _ := w.newEngine(false)
	window := testWindow()
	if _, err := e.Refresh(w.ctx, testAccount, &window, nil); err == nil {
		t.Fatal("a reader refreshed")
	}
	if _, err := e.Command(w.ctx, testAccount, createCommand("op")); err == nil {
		t.Fatal("a reader sent a command")
	}
	_, _ = e.Window(w.ctx, testAccount, window, nil, false)
	if wait := e.Pass(w.ctx); wait != 0 || len(w.node.Arrivals()) != 0 {
		t.Fatalf("a reader went to the Node (%v)", wait)
	}
}

// A settled response drops the cached invitations (the card reads its new state) and refreshes the subscribed window.
func TestEngineSettledResponseRefreshesInvitations(t *testing.T) {
	w := newWorld(t)
	e, db, seen := w.newEngine(true)
	if err := db.PutNodeInvitations(w.ctx, testAccount, map[string][]byte{"message-001": []byte(`[]`)}, w.clock.Now()); err != nil {
		t.Fatal(err)
	}
	response := calendar.Participation("accepted")
	command := calendar.Command{OperationID: "op-rsvp", Connection: "c", Generation: 1, Event: "identity", Invitation: "inv", Revision: "r", Scope: "occurrence", Response: &response}
	w.answer(200, receiptResult(t, "op-rsvp", "confirmed", "not_needed"))
	if _, err := e.Command(w.ctx, testAccount, command); err != nil {
		t.Fatal(err)
	}
	if cached, _ := db.NodeInvitations(w.ctx, testAccount, []string{"message-001"}); len(cached) != 0 || !seen.has(ScopeInvitations) {
		t.Fatalf("invitations kept %v", cached)
	}
}

// A response the Node dedupes answers with the canonical operation's receipt: the core passes that ID on (the dedupe
// signal) and keeps the receipt in its ledger under the operation it sent, which Receipts answers by. A create
// answered for another operation is still refused.
func TestEngineDedupedResponseKeepsTheCanonicalReceipt(t *testing.T) {
	w := newWorld(t)
	e, _, _ := w.newEngine(true)
	response := calendar.Participation("accepted")
	command := calendar.Command{OperationID: "op-again", Connection: "c", Generation: 1, Event: "identity", Invitation: "inv", Revision: "r", Scope: "occurrence", Response: &response}
	w.answer(200, receiptResult(t, "op-first", "confirmed", "confirmed"))
	w.answer(200, operationRead(t, []wire.CalendarReceipt{
		{OperationID: "op-again", Owner: "google", Calendar: "confirmed", Delivery: "confirmed", Event: "event-001"},
		{OperationID: "op-first", Owner: "google", Calendar: "confirmed", Delivery: "confirmed", Event: "event-001"},
	}))
	receipt, err := e.Command(w.ctx, testAccount, command)
	if err != nil || receipt.OperationID != "op-first" {
		t.Fatalf("deduped answer %+v %v", receipt, err)
	}
	got, unknown := w.receipts(e, "op-again")
	if len(unknown) != 0 || len(got) != 1 || got[0].OperationID != "op-again" || got[0].Calendar != "confirmed" {
		t.Fatalf("ledger %+v %v", got, unknown)
	}
	w.answer(200, receiptResult(t, "op-other", "pending", "not_needed"))
	if _, err := e.Command(w.ctx, testAccount, createCommand("op-create")); KindOf(err) != InvalidResponse {
		t.Fatalf("a create answered for another operation: %v", err)
	}
}

func TestEngineAbandonedCommandNeverResends(t *testing.T) {
	w := newWorld(t)
	e, _, _ := w.newEngine(true)
	command := createCommand("abandoned")
	if _, err := e.Follow(w.ctx, testAccount, command); err != nil {
		t.Fatal(err)
	}
	w.clock.Advance(FollowGiveUp + time.Minute)
	w.answer(503, problemBody("unavailable", ""))
	e.Pass(w.ctx)
	e.Close()
	e = New(e.cfg) // fresh engine; its only evidence is the durable ledger
	t.Cleanup(e.Close)
	before, _ := w.arrivals()
	w.answer(200, receiptResult(t, "abandoned", "pending", "not_needed"))
	if _, err := e.Command(w.ctx, testAccount, command); KindOf(err) != DeliveryUncertain {
		t.Fatalf("abandoned submit: %v", err)
	}
	after, _ := w.arrivals()
	if len(after) != len(before) {
		t.Fatal("abandoned command sent again")
	}
	_, _, abandoned, err := e.Receipts(w.ctx, testAccount, []string{"abandoned"})
	if err != nil || !slices.Equal(abandoned, []string{"abandoned"}) {
		t.Fatalf("lost terminal state: %v %v", abandoned, err)
	}
}

func TestEngineConfirmationOnLastFollowIsNotAbandoned(t *testing.T) {
	w := newWorld(t)
	e, _, _ := w.newEngine(true)
	if _, err := e.Follow(w.ctx, testAccount, createCommand("late")); err != nil {
		t.Fatal(err)
	}
	w.clock.Advance(FollowGiveUp + time.Minute)
	w.answer(200, operationRead(t, []wire.CalendarReceipt{{OperationID: "late", Owner: "google", Calendar: "confirmed", Delivery: "not_needed", Event: "event"}}))
	e.Pass(w.ctx)
	receipts, _, abandoned, err := e.Receipts(w.ctx, testAccount, []string{"late"})
	if err != nil || len(abandoned) != 0 || len(receipts) != 1 || receipts[0].Calendar != "confirmed" {
		t.Fatalf("late confirmation lost: %+v %v %v", receipts, abandoned, err)
	}
}

// New mail with calendar parts (decision 9, from the mirror's commit): only those messages' invitations are read again
// (the rest of the cache stays, nothing is dropped) and the Node's one calendar refreshes once, through the first of
// the Node's accounts holding a subscription. Mail naming no message, or no subscription, sends nothing more.
func TestEngineMailArrivedRereadsOnlyItsMessagesAndRefreshesOnce(t *testing.T) {
	w := newWorld(t)
	e, db, seen := w.newEngine(true)
	if err := db.PutNodeInvitations(w.ctx, testAccount, map[string][]byte{"message-001": []byte(`[]`), "message-002": []byte(`[]`)}, w.clock.Now()); err != nil {
		t.Fatal(err)
	}
	window := testWindow()
	_, page := windowPage(t, "", "event-001")
	w.answer(200, fixture(t, "capabilities"))
	w.answer(200, fixture(t, "connectionsResult"))
	w.answer(200, page)
	yes := true
	if _, err := e.Refresh(w.ctx, testAccount, &window, &yes); err != nil {
		t.Fatal(err)
	}
	before := len(w.node.Arrivals())
	e.Pass(w.ctx) // nothing due
	if len(w.node.Arrivals()) != before {
		t.Fatal("an idle pass reached the Node")
	}

	// No subscription among the accounts and no message: nothing.
	e.MailArrived([]string{"22222222-2222-4222-8222-222222222222"}, map[string][]string{testAccount: nil})
	e.Pass(w.ctx)
	if len(w.node.Arrivals()) != before {
		t.Fatal("mail with no calendar message reached the Node")
	}

	// The representative (an unsubscribed sibling first, then testAccount) refreshes once; message-002 is read again
	// at once, though it was fetched just now.
	seen.reset()
	e.MailArrived([]string{"00000000-0000-4000-8000-000000000000", testAccount}, map[string][]string{testAccount: {"message-002", "message-002"}})
	w.answer(200, fixture(t, "connectionsResult"))
	w.answer(200, page)
	w.answer(200, fixture(t, "invitationReadResult"))
	e.Pass(w.ctx)
	paths, bodies := w.arrivals()
	paths, bodies = paths[before:], bodies[before:]
	if !slices.Equal(paths, []string{"POST /v1/calendar/connections/read", "POST /v1/calendar/window", "POST /v1/calendar/invitations"}) ||
		!strings.Contains(string(bodies[1]), `"refresh":true`) {
		t.Fatalf("after calendar mail %v", paths)
	}
	if body := string(bodies[2]); !strings.Contains(body, "message-002") || strings.Contains(body, "message-001") {
		t.Fatalf("invitations read %s", body)
	}
	if cached, _ := db.NodeInvitations(w.ctx, testAccount, []string{"message-001", "message-002"}); len(cached) != 2 {
		t.Fatalf("the cache lost an entry: %v", cached)
	}
	if !seen.has(ScopeInvitations) || !seen.has(ScopeWindow) {
		t.Fatal("no change announced")
	}

	// A reader core sends nothing.
	reader, _, _ := w.newEngine(false)
	reader.MailArrived([]string{testAccount}, map[string][]string{testAccount: {"message-003"}})
	if reader.Pass(w.ctx); len(w.node.Arrivals()) != before+3 {
		t.Fatal("a reader reached the Node")
	}
}

func TestEngineMailArrivedBypassesAlreadyQueuedRetry(t *testing.T) {
	w := newWorld(t)
	e, _, _ := w.newEngine(true)
	nudges := 0
	e.cfg.Nudge = func() { nudges++ }
	w.answer(200, fixture(t, "invitationReadResult"))
	e.MailArrived(nil, map[string][]string{testAccount: {"message-001"}})
	e.Pass(w.ctx)
	// A cache miss queued during FetchRetry must not delay a fresh arrival.
	old := make([]string, MaxBatchIDs)
	for i := range old {
		old[i] = fmt.Sprintf("old-%03d", i)
	}
	if _, err := e.Invitations(w.ctx, testAccount, old); err != nil {
		t.Fatal(err)
	}
	before := len(w.node.Arrivals())
	beforeNudges := nudges
	e.MailArrived(nil, map[string][]string{testAccount: {"message-003"}})
	if nudges <= beforeNudges {
		t.Fatal("forced pending read did not wake the sleeping engine")
	}
	w.answer(200, fixture(t, "invitationReadResult"))
	e.Pass(w.ctx)
	if len(w.node.Arrivals()) != before+1 {
		t.Fatal("fresh mail remained behind the retry throttle")
	}
	_, bodies := w.arrivals()
	if !strings.Contains(string(bodies[len(bodies)-1]), "message-003") {
		t.Fatal("old queued work delayed the fresh arrival")
	}
}

func TestEngineMailArrivedBoundsEachPass(t *testing.T) {
	w := newWorld(t)
	e, _, _ := w.newEngine(true)
	ids := make([]string, MaxBatchIDs+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("message-%03d", i)
	}
	e.MailArrived(nil, map[string][]string{testAccount: ids})
	w.answer(200, fixture(t, "invitationReadResult"))
	w.answer(200, fixture(t, "invitationReadResult"))
	e.Pass(w.ctx)
	if got := w.node.Count("/v1/calendar/invitations"); got != 1 {
		t.Fatalf("one pass read %d batches, want 1", got)
	}
	e.Pass(w.ctx)
	if got := w.node.Count("/v1/calendar/invitations"); got != 1 {
		t.Fatalf("idle pass bypassed throttle: %d", got)
	}
	w.clock.Advance(FetchRetry)
	e.Pass(w.ctx)
	if got := w.node.Count("/v1/calendar/invitations"); got != 2 {
		t.Fatalf("remaining batch was lost: %d", got)
	}
}
