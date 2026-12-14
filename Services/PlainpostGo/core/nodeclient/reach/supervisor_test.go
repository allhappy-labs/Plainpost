package reach

import (
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The 32 NodeReachabilitySupervisorTests, ported 1:1 (names kept), over the core's real MailIntentRouter (P6-r1):
// the supervisor's calls, their order, the modes and the journal rows the router leaves are the assertions.

const s = time.Second

func wantModes(t *testing.T, h *harness, want ...Mode) {
	t.Helper()
	for index, mode := range want {
		if got := h.mode(index); got != mode {
			t.Fatalf("account %d is in %q, want %q", index, got, mode)
		}
	}
}

func wantEvents(t *testing.T, h *harness, want ...string) {
	t.Helper()
	if got := h.log.all(); joined(got) != joined(want) {
		t.Fatalf("events %v, want %v", got, want)
	}
}

func wantStatus(t *testing.T, h *harness, want Status) {
	t.Helper()
	if got := h.sup.Status(); got != want {
		t.Fatalf("status %s, want %s", got, want)
	}
}

// perform is one change to message through the real router.
func perform(t *testing.T, h *harness, kind sqlite.MailIntentKind, message string) router.Dispatch {
	t.Helper()
	dispatch, err := h.router.real.PerformIntent(h.ctx, kind, message, nil, "")
	if err != nil {
		t.Fatalf("perform %s: %v", kind, err)
	}
	return dispatch
}

func wantIntent(t *testing.T, h *harness, operationID string, state sqlite.MailIntentState) {
	t.Helper()
	if got := h.intentState(operationID); got != string(state) {
		t.Fatalf("intent %s is %s, want %s", operationID, got, state)
	}
}

func wantNoDirect(t *testing.T, h *harness, why string) {
	t.Helper()
	if got := h.direct.all(); len(got) != 0 {
		t.Fatalf("%s: Direct calls %v", why, got)
	}
}

// loseAnAnswer leaves a Node change uncertain: the Node decides it, its answer is lost on the way back and the
// session can't be asked about it right then.
func loseAnAnswer(t *testing.T, h *harness, message string) router.Dispatch {
	t.Helper()
	h.transport.LoseNextAnswers(1)
	h.transport.FailReconcile(1)
	d := perform(t, h, sqlite.MailIntentMarkRead, message)
	if d.Outcome != router.OutcomeUncertain || d.Route == nil || *d.Route != sqlite.MailIntentRouteNode || d.State != sqlite.MailIntentUncertain {
		t.Fatalf("a lost answer: %+v", d)
	}
	if got := h.node.MutationCount(); got != 1 {
		t.Fatalf("Node mutations %d, want 1", got)
	}
	return d
}

// MARK: - Plan test

func TestReconnectStopsDirectSyncBeforeMirrorAndSettlesThenDispatches(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	h.node.SetHealthy(false)
	h.advance(60 * s)
	wantModes(t, h, ModeFallback)
	wantStatus(t, h, StatusConnectedDirectly)
	h.node.SetHealthy(true)
	h.advance(40 * s)
	wantEvents(t, h, "mode:0:fallback", "dispatchPending", "mode:0:node", "reroute", "settle", "dispatchPending", "mirrorPass")
	wantStatus(t, h, StatusConnected)
	// Each flip is announced once (P6-e's announceSourceWrites): the return's sourceChanged carries endDirectWork.
	wantFlipAnnouncements(t, h, ModeFallback, ModeNode)
}

// wantFlipAnnouncements: account 0's flips were each announced once, in order, at a seq whose log holds that flip's
// sourceChanged (the return's ends direct work).
func wantFlipAnnouncements(t *testing.T, h *harness, modes ...Mode) {
	t.Helper()
	got := h.announcements()
	if len(got) != len(modes) {
		t.Fatalf("MailboxChanged announcements %+v, want one per flip (%d)", got, len(modes))
	}
	changes, err := h.db.ChangesSince(h.ctx, 0, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	previous := int64(0)
	for index, mode := range modes {
		a := got[index]
		if a.account != h.accountIDs[0] || a.seq <= previous {
			t.Fatalf("announcement %d is %+v, want account %s after seq %d", index, a, h.accountIDs[0], previous)
		}
		var flip *store.Change
		for i := range changes {
			c := changes[i]
			if c.Seq > previous && c.Seq <= a.seq && c.Kind == "sourceChanged" && c.Source != nil && c.Source.To == string(mode) {
				flip = &changes[i]
			}
		}
		if flip == nil {
			t.Fatalf("announcement %d at seq %d: no sourceChanged to %s in the log up to it", index, a.seq, mode)
		}
		if want := mode == ModeNode; flip.Source.EndDirectWork != want {
			t.Fatalf("the flip to %s says endDirectWork %v, want %v", mode, flip.Source.EndDirectWork, want)
		}
		previous = a.seq
	}
}

// MARK: - Fallback entry and exit

func TestFallbackNeedsASustainedUnhealthyWindow(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	h.node.SetHealthy(false)
	h.advance(50 * s) // unhealthy since t=10: 40 s so far
	wantModes(t, h, ModeNode)
	wantEvents(t, h)
	if _, ok := h.sup.ReachableSession(h.ctx, sessionNode); ok {
		t.Fatal("an unhealthy Node hands out no client, so intents stay pending")
	}
	h.node.SetHealthy(true)
	h.advance(10 * s) // one healthy probe resets the window
	h.node.SetHealthy(false)
	h.advance(50 * s) // unhealthy since t=70: 40 s
	wantModes(t, h, ModeNode)
	h.advance(10 * s) // 50 s
	wantModes(t, h, ModeFallback)
}

func TestReconnectWaitsForTheDwellTimeAndAFlapRestartsIt(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	h.node.SetHealthy(false)
	h.advance(60 * s)
	wantModes(t, h, ModeFallback)
	h.log.clear()
	h.node.SetHealthy(true)
	h.advance(30 * s) // healthy at 70, 80, 90: 20 s
	h.node.SetHealthy(false)
	h.advance(10 * s) // one unhealthy probe at 100
	h.node.SetHealthy(true)
	h.advance(30 * s)             // healthy at 110, 120, 130: 20 s
	wantModes(t, h, ModeFallback) // a Node that flaps is not trusted before 30 s of unbroken health
	wantEvents(t, h)
	if _, ok := h.sup.ReachableSession(h.ctx, sessionNode); ok {
		t.Fatal("no Node client while the accounts are in fallback")
	}
	h.advance(10 * s) // 140: 30 s
	wantModes(t, h, ModeNode)
	if events := h.log.all(); events[len(events)-1] != "mirrorPass" {
		t.Fatalf("events %v", events)
	}
}

func TestAFlappingNodeIsHeldInFallbackLongerOnItsNextFallback(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	h.node.SetHealthy(false)
	h.advance(60 * s)
	h.node.SetHealthy(true)
	h.advance(40 * s)
	wantModes(t, h, ModeNode)
	// It fails again right away: the next return needs 60 s of health.
	h.node.SetHealthy(false)
	h.advance(60 * s)
	wantModes(t, h, ModeFallback)
	h.node.SetHealthy(true)
	h.advance(40 * s)
	wantModes(t, h, ModeFallback)
	h.advance(30 * s)
	wantModes(t, h, ModeNode)
}

// From an iPhone, 2026-10-23 (cc2b0097c): both accounts stayed in fallback for over an hour with the Node
// answering. Fallback runs direct sync jobs, and Smart Inbox queues work shared by every account; each refused the
// return, every tick.
func TestOnAPhoneTheFirstAnswerEndsFallbackWhileDirectSyncAndSmartInboxWorkRun(t *testing.T) {
	h := newHarness(t, harnessOptions{modes: []Mode{ModeFallback}})
	h.insertJob("ai-operation", "running", 0)
	h.insertJob("ai-operation", "queued", -1)
	h.restart(Device)
	wantModes(t, h, ModeNode)
	if events := h.log.all(); len(events) == 0 || events[len(events)-1] != "mirrorPass" {
		t.Fatalf("events %v", events)
	}
}

func TestAChangeOnItsWayToTheProviderHoldsTheReturnUntilItEnds(t *testing.T) {
	h := newHarness(t, harnessOptions{modes: []Mode{ModeFallback}})
	delivery := h.insertJob("approved-delivery", "running", 0)
	h.restart(Device)
	wantModes(t, h, ModeFallback)
	h.finishJob(delivery)
	h.advance(10 * s)
	wantModes(t, h, ModeNode)
}

// Adapted: the Swift test's change is a send held on the wire (P6-r2's send paths); the rule (an uncertain Node
// change settles through the Node alone, never Direct, while the return waits) is the same for a message change.
func TestAnUncertainNodeChangeSettlesOnceTheNodeAnswersEvenWhileTheReturnWaits(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	d := loseAnAnswer(t, h, h.seedMessage("m1", true))
	h.node.SetHealthy(false)
	h.advance(60 * s)
	wantModes(t, h, ModeFallback)
	wantIntent(t, h, d.OperationID, sqlite.MailIntentUncertain)
	// The transport's memory goes with the session the Node's absence ended: settling replays the exact bytes.
	h.transport.Forget()

	delivery := h.insertJob("approved-delivery", "running", 0)
	h.node.SetHealthy(true)
	h.advance(40 * s)
	wantModes(t, h, ModeFallback)
	wantIntent(t, h, d.OperationID, sqlite.MailIntentConfirmed) // settling needs only the Node
	wantNoDirect(t, h, "an uncertain Node change is never sent directly")
	if posts, decided := h.node.MutationPostCount(), h.node.AcceptedIdempotencyKeys(); posts != 2 || joined(decided) != d.OperationID {
		t.Fatalf("settled by one exact replay: posts %d, decided %v", posts, decided)
	}
	h.finishJob(delivery)
	h.advance(10 * s)
	wantModes(t, h, ModeNode)
}

func TestASessionThatCannotBeOpenedCountsAsUnhealthy(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	h.sessionAvailable.Store(false)
	h.advance(60 * s)
	wantModes(t, h, ModeFallback)
	h.sessionAvailable.Store(true)
	h.advance(40 * s)
	wantModes(t, h, ModeNode)
}

func TestANodeThatNeedsAnUpdateIsReportedAndFallsBack(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	h.node.SetServesMailMode(false)
	h.start()
	wantStatus(t, h, StatusUpdateRequired)
	h.advance(50 * s)
	wantModes(t, h, ModeFallback)
	wantStatus(t, h, StatusUpdateRequired)
	if rows := joined(h.statusRows()); rows != "917:updateRequired:1" {
		t.Fatalf("persisted %s", rows)
	}
}

// The version handshake: a Node that answers client_update_required asks for a newer app. That is
// appUpdateRequired, persisted as such, and never unavailable: the accounts stay with the Node instead of falling
// back to Direct, and the next healthy probe clears it.
func TestAClientUpdateRequiredAnswerReportsAppUpdateAndNeverFallsBack(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	h.node.FailRoute("/v1/status", nodetest.ProblemAnswer(nodetest.ProblemInvalidRequest, "client_update_required"), 8)
	h.advance(10 * s)
	wantStatus(t, h, StatusAppUpdateRequired)
	h.advance(50 * s)
	wantModes(t, h, ModeNode)
	wantStatus(t, h, StatusAppUpdateRequired)
	if rows := joined(h.statusRows()); rows != "917:appUpdateRequired:1" {
		t.Fatalf("persisted %s", rows)
	}
	h.advance(40 * s) // the refusals are used up: an updated app
	wantStatus(t, h, StatusConnected)
}

// MARK: - Unauthorized

func TestUnauthorizedInvalidatesTheSessionOnceAndReportsReconnectRequired(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	h.failStatus(nodetest.ProblemUnauthorized, 6)
	h.advance(30 * s)
	if got := h.invalidations.Load(); got != 1 {
		t.Fatalf("a persistent unauthorized answer invalidates the session once, got %d", got)
	}
	wantStatus(t, h, StatusReconnectRequired)
	if rows := joined(h.statusRows()); rows != "917:reconnectRequired:1" {
		t.Fatalf("persisted %s", rows)
	}
	h.advance(30 * s)
	wantModes(t, h, ModeFallback) // unauthorized counts as unhealthy
	wantStatus(t, h, StatusReconnectRequired)
	if got := h.invalidations.Load(); got != 1 {
		t.Fatal(got)
	}
	h.advance(10 * s) // the failures are used up: healthy again
	wantStatus(t, h, StatusConnectedDirectly)
	h.failStatus(nodetest.ProblemUnauthorized, 1)
	h.advance(10 * s)
	if got := h.invalidations.Load(); got != 2 {
		t.Fatalf("a new unauthorized episode invalidates again, got %d", got)
	}
}

// ENG-4: a Node that refuses the device's signatures because the device clock is off reports clockWrong, not
// reconnectRequired: the session isn't invalidated as an unauthorized episode, the persisted row says clockWrong for
// the status line on both apps, and a corrected clock clears it on the next healthy probe.
func TestAWrongDeviceClockReportsClockWrongNotReconnectRequired(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	wantStatus(t, h, StatusConnected)
	h.node.SetClockOffset(-10 * time.Minute) // the device clock is 10 minutes ahead of the Node's
	h.advance(10 * s)
	wantStatus(t, h, StatusClockWrong)
	if got := h.invalidations.Load(); got != 0 {
		t.Fatalf("a wrong clock invalidated the session %d times", got)
	}
	if rows := joined(h.statusRows()); rows != "917:clockWrong:1" {
		t.Fatalf("persisted %s", rows)
	}
	stored, err := h.db.NodeClientStatus(h.ctx)
	if err != nil || len(stored) != 1 || stored[0].LastProbe != sqlite.NodeProbeClockWrong {
		t.Fatalf("stored %+v %v", stored, err)
	}
	h.advance(50 * s)
	wantModes(t, h, ModeFallback) // the Node can't be reached with this clock: the accounts sync directly
	wantStatus(t, h, StatusClockWrong)

	h.node.SetClockOffset(0)
	h.advance(10 * s)
	if status := h.sup.Status(); status == StatusClockWrong || status == StatusReconnectRequired {
		t.Fatalf("a corrected clock still reports %s", status)
	}
	if got := h.invalidations.Load(); got != 0 {
		t.Fatalf("invalidations %d", got)
	}
}

// MARK: - Lifecycle

func TestStopCancelsProbesAndPendingMirrorWakes(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	h.node.SetHealthy(false)
	h.advance(60 * s)
	wantModes(t, h, ModeFallback)
	h.node.SetHealthy(true)
	release, arrived := h.router.holdNextSettle()
	h.advance(30 * s)
	h.clock.Advance(10 * s) // 100: the return starts and holds in settle
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the return never settled")
	}
	stopped := make(chan struct{})
	go func() { h.sup.Stop(); close(stopped) }()
	time.Sleep(20 * time.Millisecond)
	close(release)
	<-stopped
	for _, event := range h.log.all() {
		if event == "mirrorPass" {
			t.Fatal("a stopped supervisor never wakes the mirror")
		}
	}
	h.node.ClearRequests()
	h.clock.Advance(120 * s)
	time.Sleep(50 * time.Millisecond)
	if got := h.statusCount(); got != 0 {
		t.Fatalf("no probe after stop, got %d", got)
	}
	if _, ok := h.sup.ReachableSession(h.ctx, sessionNode); ok {
		t.Fatal("a stopped supervisor hands out no client")
	}
}

func TestStopCancelsAProbeInFlight(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	gate := h.node.Hold("/v1/status")
	h.clock.Advance(10 * s)
	select {
	case <-gate.Arrived():
	case <-time.After(10 * time.Second):
		t.Fatal("the probe never reached the Node")
	}
	h.sup.Stop() // returns although the probe never answers
	gate.Release()
}

func TestARestartRestoresThePersistedMode(t *testing.T) {
	h := newHarness(t, harnessOptions{modes: []Mode{ModeFallback}})
	h.start()
	wantModes(t, h, ModeFallback) // a healthy first probe does not end fallback at once
	wantStatus(t, h, StatusConnectedDirectly)
	h.advance(20 * s)
	wantModes(t, h, ModeFallback)
	h.restart(Production) // the dwell starts again after a restart
	h.advance(20 * s)
	wantModes(t, h, ModeFallback)
	h.advance(10 * s)
	wantModes(t, h, ModeNode)

	h.restart(Production)
	h.log.clear()
	h.advance(30 * s)
	wantModes(t, h, ModeNode) // a persisted node mode resumes as node
	wantEvents(t, h)
}

// MARK: - Scope

func TestDirectAccountsAreNeverModified(t *testing.T) {
	h := newHarness(t, harnessOptions{modes: []Mode{ModeNode, ""}, start: true})
	h.node.SetHealthy(false)
	h.advance(60 * s)
	h.node.SetHealthy(true)
	h.advance(40 * s)
	wantModes(t, h, ModeNode, "")
	if h.source(1) != nil {
		t.Fatal("the Direct account gained a source row")
	}
	if got := h.log.count("dispatchPending"); got != 2 {
		t.Fatalf("only the Node-backed account is drained, got %d", got)
	}
}

func TestNoNodeBackedAccountMeansNoNodeTraffic(t *testing.T) {
	h := newHarness(t, harnessOptions{modes: []Mode{""}, start: true})
	h.advance(120 * s)
	if got := h.node.Requests(); len(got) != 0 {
		t.Fatalf("requests %v", got)
	}
	wantStatus(t, h, StatusNoNode)
	if got := h.sup.NodeBackedAccountCount(); got != 0 {
		t.Fatal(got)
	}
	if rows := h.statusRows(); len(rows) != 0 {
		t.Fatalf("persisted %v", rows)
	}
}

func TestTheAccountsSignalIsPostedExactlyOncePerTransition(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	accountChanges := func() int {
		rows, err := h.db.DumpRows(h.ctx, `SELECT COUNT(*) AS n FROM core_changes WHERE kind = 'accounts'`)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		fmt.Sscan(fmt.Sprint(rows[0]["n"]), &n)
		return n
	}
	base := accountChanges()
	want := func(n int64, why string) {
		t.Helper()
		if got := h.accountSignals.Load(); got != n {
			t.Fatalf("%s: %d signals, want %d", why, got, n)
		}
		if got := accountChanges() - base; got != int(n) {
			t.Fatalf("%s: %d accounts changes, want %d", why, got, n)
		}
	}
	h.advance(60 * s)
	want(0, "healthy ticks post nothing")
	h.node.SetHealthy(false)
	h.advance(60 * s)
	want(1, "the fallback")
	h.advance(60 * s)
	want(1, "fallback ticks post nothing")
	h.node.SetHealthy(true)
	h.advance(40 * s)
	want(2, "the return")
	h.advance(60 * s)
	want(2, "node ticks post nothing")
}

func TestProbesNeverOverlapAndAProbeThatNeverAnswersIsUnhealthy(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	h.node.ClearRequests()
	gate := h.node.Hold("/v1/status")
	h.probeMayHang.Store(true)
	h.advance(70 * s)
	if got := h.statusCount(); got != 1 {
		t.Fatalf("no probe starts while one is still running, got %d", got)
	}
	wantModes(t, h, ModeFallback) // timed-out probes count as unhealthy
	gate.Release()
	time.Sleep(20 * time.Millisecond)
	h.probeMayHang.Store(false)
	h.advance(20 * s)
	if got := h.statusCount(); got <= 1 {
		t.Fatalf("probing resumes once the stuck probe ends, got %d", got)
	}
}

func TestTheSupervisorNeverConstructsANodeMailMirror(t *testing.T) {
	// The supervisor holds no mirror: only the waker its host gives it (the loop owns the mirror). Every type the
	// Supervisor reaches (its Config and collaborators' signatures included) is checked, and the package's
	// production files may not import the mirror package (so it can't construct one).
	if path := mirrorTypeIn(reflect.TypeOf(Supervisor{}), "Supervisor", map[reflect.Type]bool{}); path != "" {
		t.Fatalf("the supervisor reaches a mirror: %s", path)
	}
	if imports := mirrorImports(t); len(imports) > 0 {
		t.Fatalf("reach imports the mirror package: %v", imports)
	}
	h := newHarness(t, harnessOptions{start: true})
	h.node.SetHealthy(false)
	h.advance(60 * s)
	wantModes(t, h, ModeFallback)
	h.node.SetHealthy(true)
	h.advance(40 * s)
	wantModes(t, h, ModeNode)
	if got := h.log.count("mirrorPass"); got != 1 {
		t.Fatalf("the supervisor only wakes the loop, once per return; got %d", got)
	}
}

// MARK: - Dispatch

func TestFallbackDispatchesQueuedIntentsDirectlyOnlyWhileTheVaultIsOpen(t *testing.T) {
	h := newHarness(t, harnessOptions{vaultClosed: true, start: true})
	message := h.seedMessage("m1", false) // not on the Node yet: the change waits for the mirror
	h.node.SetHealthy(false)
	h.advance(10 * s)
	d := perform(t, h, sqlite.MailIntentMarkRead, message)
	if d.Outcome != router.OutcomeWaitingForNode || d.State != sqlite.MailIntentPending || d.Route != nil {
		t.Fatalf("queued: %+v", d)
	}
	h.advance(50 * s)
	wantModes(t, h, ModeFallback)
	if h.log.count("dispatchPending") != 0 {
		t.Fatal("no dispatch while the vault is locked")
	}
	wantIntent(t, h, d.OperationID, sqlite.MailIntentPending)
	wantNoDirect(t, h, "the vault is locked")
	h.setVault(true)
	h.advance(10 * s)
	if got := h.log.count("dispatchPending"); got != 1 {
		t.Fatalf("dispatches %d", got)
	}
	if got := joined(h.direct.all()); got != "mark_read" {
		t.Fatal(got)
	}
	wantIntent(t, h, d.OperationID, sqlite.MailIntentConfirmed)
	if route := h.intentRoute(d.OperationID); route != "direct" {
		t.Fatalf("route %q", route)
	}
	h.advance(30 * s)
	if got := h.log.count("dispatchPending"); got != 1 {
		t.Fatalf("nothing left to drain, got %d", got)
	}
}

func TestReconnectWithTheVaultLockedDefersDispatchToTheNextOpenTick(t *testing.T) {
	h := newHarness(t, harnessOptions{modes: []Mode{ModeFallback}, vaultClosed: true, start: true})
	h.advance(30 * s)
	wantModes(t, h, ModeNode)
	wantEvents(t, h, "mode:0:node", "reroute", "mirrorPass")
}

func TestPendingRowsAreRedrainedOnTheNextTick(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	message := h.seedMessage("m1", true)
	h.node.SetHealthy(false)
	h.advance(10 * s)
	d := perform(t, h, sqlite.MailIntentArchive, message) // a briefly unhealthy Node keeps the change pending
	if d.Outcome != router.OutcomeWaitingForNode || d.State != sqlite.MailIntentPending || d.Route != nil {
		t.Fatalf("queued: %+v", d)
	}
	h.node.SetHealthy(true)
	h.advance(10 * s)
	wantModes(t, h, ModeNode)
	wantEvents(t, h, "dispatchPending")
	wantIntent(t, h, d.OperationID, sqlite.MailIntentConfirmed)
	wantNoDirect(t, h, "redrained through the Node")
	if route := h.intentRoute(d.OperationID); route != "node" || h.node.MutationCount() != 1 {
		t.Fatalf("route %q, Node mutations %d", route, h.node.MutationCount())
	}
}

// Adapted: the Swift test's change is a send dispatching when the Node goes away (P6-r2's send paths); the rule (an
// uncertain Node change is never sent Direct in fallback and settles once the Node answers) is the same for a
// message change whose answer was lost.
func TestFallbackWhileANodeSendIsDispatchingLeavesItUncertainUntilTheNodeSettlesIt(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	d := loseAnAnswer(t, h, h.seedMessage("m1", true))
	h.transport.Forget() // its answer is lost for good: only an exact replay settles it
	h.node.SetHealthy(false)
	h.advance(60 * s)
	wantModes(t, h, ModeFallback)
	wantNoDirect(t, h, "an in-flight Node change is never sent directly")
	h.advance(30 * s)
	wantIntent(t, h, d.OperationID, sqlite.MailIntentUncertain)
	wantNoDirect(t, h, "still uncertain in fallback")
	h.node.SetHealthy(true)
	h.advance(40 * s)
	wantModes(t, h, ModeNode)
	wantIntent(t, h, d.OperationID, sqlite.MailIntentConfirmed)
	wantNoDirect(t, h, "settled through the Node")
	if posts := h.node.MutationPostCount(); posts != 2 || h.node.MutationCount() != 1 {
		t.Fatalf("one exact replay: posts %d, mutations %d", posts, h.node.MutationCount())
	}
}

// MARK: - Status

func TestStatusUpdatesAndTheWireStatusFollowTransitions(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	updates, cancel := h.sup.StatusUpdates()
	defer cancel()
	if first := <-updates; first != StatusConnected {
		t.Fatal(first)
	}
	h.node.SetHealthy(false)
	h.advance(60 * s)
	select {
	case second := <-updates:
		if second != StatusConnectedDirectly {
			t.Fatal(second)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no status update")
	}
	if got := h.sup.NodeBackedAccountCount(); got != 1 {
		t.Fatal(got)
	}
	if rows := joined(h.statusRows()); rows != "917:connectedDirectly:1" {
		t.Fatalf("persisted %s", rows)
	}
	h.sup.Stop()
	if _, open := <-updates; open {
		t.Fatal("updates stay open after Stop")
	}
}

// MARK: - Fix round 1

func TestABrokerThatRefusesAdmissionReadsReconnectSyncNode(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	h.setSessionError(&nodeclient.CustodyRefusal{Refusal: nodeclient.RefusalNotAdmitted})
	h.advance(30 * s)
	wantStatus(t, h, StatusReconnectRequired)
	if got := h.invalidations.Load(); got != 1 {
		t.Fatal(got)
	}
}

func TestEachProbeIsScheduledFromThePreviousProbesStart(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	h.node.ClearRequests()
	h.probeMayHang.Store(true)
	h.probeDelay.Store(int64(8 * s))
	h.advance(60 * s)
	// Probes start at 10, 20, …, 60 and answer 8 s later: 18 … 58.
	if got := h.statusCount(); got != 5 {
		t.Fatalf("status probes %d, want 5", got)
	}
}

func TestABusyLaneThatAnswersOtherRequestsKeepsTheNodeHealthy(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	h.node.SetHealthy(false)
	h.setActivity(&LaneActivity{SinceLastResponse: 2 * s, Answered: true})
	h.advance(90 * s)
	wantModes(t, h, ModeNode) // the lane answered within the interval: busy, not down
	h.setActivity(nil)
	h.advance(60 * s)
	wantModes(t, h, ModeFallback)
}

func TestAProbeWaitingBehindALongLaneRequestIsInconclusive(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	gate := h.node.Hold("/v1/status")
	defer gate.Release()
	h.probeMayHang.Store(true)
	h.setActivity(&LaneActivity{HeldFor: 3 * s, Held: true})
	h.advance(90 * s)
	wantModes(t, h, ModeNode) // the probe never had its full timeout on the wire
	h.setActivity(&LaneActivity{HeldFor: 30 * s, Held: true})
	h.advance(60 * s)
	wantModes(t, h, ModeFallback) // a lane held past the timeout is a hung Node
}

func TestAccountsBoundToAnotherNodeFallBackAloneAndNeverMoveTheOthers(t *testing.T) {
	h := newHarness(t, harnessOptions{modes: []Mode{ModeNode, ModeNode}, boundTo: []string{"", "other"}, start: true})
	h.advance(60 * s)
	wantModes(t, h, ModeNode, ModeFallback) // its Node is not the session's: direct sync handles it
	h.advance(120 * s)
	wantModes(t, h, ModeNode) // the healthy account never flips because of the other
	if _, ok := h.sup.ReachableSession(h.ctx, sessionNode); !ok {
		t.Fatal("the session's Node is reachable")
	}
	if _, ok := h.sup.ReachableSession(h.ctx, otherNode); ok {
		t.Fatal("the other Node is not")
	}
	wantStatus(t, h, StatusConnectedDirectly)
	if got := h.ticks.Load(); got < 18 {
		t.Fatalf("every tick runs the after-tick hook, got %d", got)
	}
	if rows := joined(h.statusRows()); rows != "917:connected:1,999:connectedDirectly:1" {
		t.Fatalf("persisted %s", rows)
	}
}

// Without its provider sign-in on this device an account can't sync directly: it stays with its Node, its changes
// waiting, while the others on the Node fall back.
func TestOnlyAnAccountThatMaySyncDirectlyFallsBack(t *testing.T) {
	h := newHarness(t, harnessOptions{modes: []Mode{ModeNode, ModeNode}, mayFallBack: []int{1}, start: true})
	h.node.SetHealthy(false)
	h.advance(60 * s)
	wantModes(t, h, ModeNode, ModeFallback)
	if _, ok := h.sup.ReachableSession(h.ctx, sessionNode); ok {
		t.Fatal("the account left with its Node gets no client while the Node is away")
	}
	h.node.SetHealthy(true)
	h.advance(40 * s)
	wantModes(t, h, ModeNode, ModeNode)
}

func TestTheBrokerLaneRecordsWhenItIsHeldAndWhenTheNodeAnswered(t *testing.T) {
	h := newHarness(t, harnessOptions{modes: []Mode{""}})
	activity := NewActivityRecorder(h.clock)
	if a, _ := activity.Snapshot(); a.Answered {
		t.Fatal("answered before any request")
	}
	session := trackActivity(activity, h.session)
	gate := h.node.Hold("/v1/status")
	done := make(chan error, 1)
	go func() {
		_, err := session.Send(context.Background(), nodeclient.Request{Method: "GET", Path: "/v1/status"})
		done <- err
	}()
	<-gate.Arrived()
	if a, _ := activity.Snapshot(); !a.Held {
		t.Fatal("the lane is held while the request is on the wire")
	}
	gate.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if a, _ := activity.Snapshot(); a.Held || !a.Answered {
		t.Fatalf("after the answer %+v", a)
	}
}

func TestAFailedCapabilityCheckConfirmsNothing(t *testing.T) {
	h := newHarness(t, harnessOptions{})
	h.node.FailRoute("/v1/mail/capabilities", nodetest.ProblemAnswer(nodetest.ProblemUnavailable, ""), 3)
	h.start()
	h.advance(20 * s)
	h.advance(20 * s)
	// The client retries an unavailable answer once: the check fails at t = 0 (two requests) and confirms at
	// t = 10 (a failure, then the answer). Only that answer records compatibility, so no later probe checks again.
	if got := h.capabilityCount(); got != 4 {
		t.Fatalf("capability reads %d, want 4", got)
	}
	h.advance(20 * s)
	if got := h.capabilityCount(); got != 4 {
		t.Fatalf("capability reads %d, want 4", got)
	}
}

func TestOnlyASuccessfulAnswerCountsAsTheNodeAnswering(t *testing.T) {
	activity := NewActivityRecorder(newTestClock())
	for _, status := range []int{429, 404, 503} {
		activity.Response(status)
	}
	if a, _ := activity.Snapshot(); a.Answered {
		t.Fatal("a relay can answer 4xx and 5xx on its own")
	}
	activity.Response(200)
	if a, _ := activity.Snapshot(); !a.Answered {
		t.Fatal("a 2xx is the Node answering")
	}
}

// mirrorPackage is the Node mail mirror's package (NodeMailMirror).
const mirrorPackage = "github.com/allhappy-labs/plainpost/services/core/nodeclient/mirror"

// mirrorTypeIn walks typ (fields, elements, func and method signatures) and names the first path to a type from the
// mirror package, or a type named like a mirror other than the MirrorWaker port. "" when none.
func mirrorTypeIn(typ reflect.Type, path string, seen map[reflect.Type]bool) string {
	if typ == nil || seen[typ] {
		return ""
	}
	seen[typ] = true
	if typ.PkgPath() == mirrorPackage {
		return path + " (" + typ.String() + ")"
	}
	if typ != reflect.TypeOf((*MirrorWaker)(nil)).Elem() && typ.Name() != "" && strings.Contains(strings.ToLower(typ.Name()), "mirror") {
		return path + " (" + typ.String() + ")"
	}
	switch typ.Kind() {
	case reflect.Struct:
		for index := range typ.NumField() {
			field := typ.Field(index)
			if found := mirrorTypeIn(field.Type, path+"."+field.Name, seen); found != "" {
				return found
			}
		}
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Chan:
		return mirrorTypeIn(typ.Elem(), path+"[]", seen)
	case reflect.Map:
		if found := mirrorTypeIn(typ.Key(), path+"{key}", seen); found != "" {
			return found
		}
		return mirrorTypeIn(typ.Elem(), path+"{}", seen)
	case reflect.Func:
		for index := range typ.NumIn() {
			if found := mirrorTypeIn(typ.In(index), path+"(in)", seen); found != "" {
				return found
			}
		}
		for index := range typ.NumOut() {
			if found := mirrorTypeIn(typ.Out(index), path+"(out)", seen); found != "" {
				return found
			}
		}
	case reflect.Interface:
		for index := range typ.NumMethod() {
			method := typ.Method(index)
			if found := mirrorTypeIn(method.Type, path+"."+method.Name, seen); found != "" {
				return found
			}
		}
	}
	return ""
}

// mirrorImports are the package's production files that import the mirror package.
func mirrorImports(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range file.Imports {
			if strings.Trim(spec.Path.Value, `"`) == mirrorPackage {
				found = append(found, name)
			}
		}
	}
	return found
}

// Issue #22: a Node that serves no client at this app's protocol level (client_update_required) reports
// appUpdateRequired. The person has to update Plainpost: the session is not invalidated, and the accounts do not fall
// back to Direct, since the Node is there and answering. A Node that serves the app again clears it.
func TestANodeThatRefusesTheAppsLevelReportsAppUpdateRequired(t *testing.T) {
	h := newHarness(t, harnessOptions{start: true})
	wantStatus(t, h, StatusConnected)
	h.node.FailRoute("/v1/status", nodetest.ProblemAnswer("invalid_request", "client_update_required"), 8)
	h.advance(10 * s)
	wantStatus(t, h, StatusAppUpdateRequired)
	if got := h.invalidations.Load(); got != 0 {
		t.Fatalf("an app that is too old invalidated the session %d times", got)
	}
	if rows := joined(h.statusRows()); rows != "917:appUpdateRequired:1" {
		t.Fatalf("persisted %s", rows)
	}
	stored, err := h.db.NodeClientStatus(h.ctx)
	if err != nil || len(stored) != 1 || stored[0].LastProbe != sqlite.NodeProbeAppUpdateRequired {
		t.Fatalf("stored %+v %v", stored, err)
	}
	h.advance(50 * s)
	wantModes(t, h, ModeNode) // no Direct fallback: the Node answered
	wantStatus(t, h, StatusAppUpdateRequired)

	// The scripted refusals run out: the Node serves the app again.
	h.advance(60 * s)
	if status := h.sup.Status(); status != StatusConnected {
		t.Fatalf("a Node that serves the app again still reports %s", status)
	}
}
