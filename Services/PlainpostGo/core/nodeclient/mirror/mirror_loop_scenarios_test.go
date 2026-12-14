package mirror

// Ports of the "Loop" scenarios of Tests/PlainpostNodeMailModeTests/NodeMailMirrorTests.swift: the loop runs on the
// scenario's nodetest.Clock, so its tick and back-off waits move only when a test advances the clock.

import (
	"context"
	"errors"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
)

// parked waits until the loop is parked on n of the clock's timers (its tick or back-off wait).
func (s *scenario) parked(n int) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if err := s.clock.WaitForTimers(ctx, n); err != nil {
		s.t.Fatalf("the loop never parked on the clock: %v", err)
	}
}

// pumpUntil advances the clock by step whenever a timer waits, until cond holds: the loop's back-off waits pass
// on the injected clock.
func (s *scenario) pumpUntil(step time.Duration, cond func() bool) {
	s.t.Helper()
	waitUntil(s.t, func() bool {
		if cond() {
			return true
		}
		if s.clock.Pending() > 0 {
			s.clock.Advance(step)
		}
		return cond()
	})
}

// failingFirst is Swift's FailingFirstMirrorSessions: the first failures session asks fail (transport), then next.
func failingFirst(failures int, next SessionSource) SessionSource {
	var mu sync.Mutex
	remaining := failures
	return func(ctx context.Context) (string, nodeclient.Session, error) {
		mu.Lock()
		fail := remaining > 0
		if fail {
			remaining--
		}
		mu.Unlock()
		if fail {
			return "", nil, &ClientError{Kind: ErrorTransport}
		}
		return next(ctx)
	}
}

// statusLog records the loop's StatusChanged calls (Swift observes the .mailbox change signal it posts).
type statusLog struct {
	mu     sync.Mutex
	values []bool
}

func (l *statusLog) record(value bool) {
	l.mu.Lock()
	l.values = append(l.values, value)
	l.mu.Unlock()
}

func (l *statusLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.values)
}

func (l *statusLog) sawUnreachable() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.values, true)
}

func reports(l *Loop) *bool { return l.ReportsUnreachable() }

func TestLoopKeepsMirroringInTheServiceWithoutAnyAppProcess(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	// Service-only composition: the store, the session source and the loop.
	loop := NewLoop(LoopConfig{Store: s.db, Sessions: s.sessions(), Clock: s.clock})
	t.Cleanup(loop.Stop)
	loop.Start(context.Background())
	waitUntil(t, func() bool { return s.linked(0, "m1") != "" })
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	loop.Wake(false)
	waitUntil(t, func() bool { return s.linked(0, "m2") != "" })
	loop.Stop()
}

func TestLoopOwnsOneMirrorPerNodeAndAWakeDuringAPassQueuesOneFollowUp(t *testing.T) {
	s := newScenario(t, scenarioOptions{accounts: 2})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	probe := &loopProbe{}
	loop := s.newLoop(loopOptions{probe: probe})
	loop.Start(context.Background())
	waitUntil(t, func() bool { return loopOutcome(loop) == OutcomeCaughtUp })
	s.parked(1)
	owned := ownedMirror(loop, s.nodeID)
	if owned == nil {
		t.Fatal("no owned mirror")
	}
	cyclesBefore := loopCycles(loop)

	gate := s.node.Hold("/v1/mail/deltas")
	loop.Wake(false)
	waitGate(t, gate)
	loop.Wake(false)
	loop.Wake(false)
	loop.Wake(false)
	gate.Release()
	waitUntil(t, func() bool { return loopCycles(loop) >= cyclesBefore+2 })
	s.parked(1)
	eq(t, loopCycles(loop), cyclesBefore+2, "three wakes during a pass queue exactly one follow-up")
	eq(t, probe.count(), 1, "mirrors created")
	if ownedMirror(loop, s.nodeID) != owned {
		t.Fatal("the loop replaced its mirror")
	}

	// The handover seeds through the same mirror, before the flip.
	if err := loop.SeedCursor(s.ctx, strings.ToUpper(s.nodeID), s.accounts[1], s.logical(1)); err != nil {
		t.Fatal(err)
	}
	eq(t, probe.count(), 1, "mirrors created after the seed")
	eq(t, s.mustBootstrap(1).Complete, false, "seeded bootstrap complete")
	loop.Stop()
}

// Sync now and a notification open wait on the pass: it ends once its mail is committed, not after the bodies
// hydrated behind it.
func TestAPassEndsBeforeTheHydrationAfterIt(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.addSpec(nodetest.MessageSpec{ID: "m1", RFCMessageID: rfc("<m1@example.test>"), Memberships: []nodetest.Membership{mb("INBOX", 7, 1)},
		Text: "Body", HTML: rfc("<p>Body</p>"), OmitBodiesInPages: true})
	gate := s.node.Hold("/v1/mail/messages")
	loop := s.newLoop(loopOptions{})
	loop.Start(context.Background())
	waitGate(t, gate)

	inFlight, finished, lastSucceeded := loop.Passes()
	eq(t, finished, 1, "finished passes")
	eq(t, inFlight, false, "in flight")
	if lastSucceeded.IsZero() {
		t.Fatal("no last success")
	}
	// Saved for the account page, which on the Mac runs in another process.
	rows := s.rows(`SELECT last_succeeded_at FROM node_mirror_pass_state WHERE node_id = ?`, s.nodeID)
	if len(rows) != 1 || rows[0]["last_succeeded_at"] == nil {
		t.Fatalf("pass state %v", rows)
	}
	gate.Release()
	loop.Stop()
}

func TestLoopRecoveringWithoutNewMailStillTellsAccountRowsTheNodeIsBack(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	signals := &statusLog{}
	loop := s.newLoop(loopOptions{sessions: failingFirst(UnreachableAfterFailures, s.sessions()),
		backoff: Backoff{Base: 10 * time.Millisecond, Maximum: 20 * time.Millisecond, Random: func() float64 { return 1 }},
		status:  signals.record})

	loop.Start(context.Background())
	s.pumpUntil(20*time.Millisecond, func() bool { r := reports(loop); return r != nil && *r })
	afterFailing := signals.count()
	if afterFailing < 1 {
		t.Fatal("going unreachable reloads the rows")
	}
	s.pumpUntil(20*time.Millisecond, func() bool { return loopOutcome(loop) == OutcomeCaughtUp })
	waitUntil(t, func() bool { return signals.count() > afterFailing })
	r := reports(loop)
	if r == nil || *r {
		t.Fatalf("reports unreachable %v, want false", r)
	}
	loop.Stop()
}

// A phone's network waking up, or one dropped connection, fails a pass: the rows don't say the Node is unreachable
// for that.
func TestOneFailedPassIsNotUnreachable(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	signals := &statusLog{}
	loop := s.newLoop(loopOptions{sessions: failingFirst(UnreachableAfterFailures-1, s.sessions()),
		backoff: Backoff{Base: 10 * time.Millisecond, Maximum: 20 * time.Millisecond, Random: func() float64 { return 1 }},
		status:  signals.record})

	loop.Start(context.Background())
	s.pumpUntil(20*time.Millisecond, func() bool { return loopOutcome(loop) == OutcomeCaughtUp })
	eq(t, signals.sawUnreachable(), false, "reported unreachable")
	r := reports(loop)
	if r == nil || *r {
		t.Fatalf("reports unreachable %v, want false", r)
	}
	loop.Stop()
}

func TestLoopOwnWritesDoNotWakeIt(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	loop := s.newLoop(loopOptions{})
	loop.Start(context.Background())
	waitUntil(t, func() bool { return loopOutcome(loop) == OutcomeCaughtUp })
	s.parked(1)
	cycles := loopCycles(loop)
	// Swift posts MailStoreChangeSignal .mailbox and .operations here and checks they don't wake the loop. The Go
	// loop observes no store signal at all (a host wakes it with Wake), so its own writes (the pass's core_changes)
	// can't wake it: it stays parked on its tick.
	if len(s.rows(`SELECT seq FROM core_changes`)) == 0 {
		t.Fatal("the pass logged no change")
	}
	s.parked(1)
	eq(t, loopCycles(loop), cycles, "cycles")
	loop.Stop()
}

func TestLoopStopsMirroringWhenTheAccountFlipsToDirect(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	loop := s.newLoop(loopOptions{})
	loop.Start(context.Background())
	waitUntil(t, func() bool { return loopOutcome(loop) == OutcomeCaughtUp })

	s.flipToDirect(0)
	// Swift's flip posts .accounts, which wakes the loop; the Go host wakes it.
	loop.Wake(false)
	waitUntil(t, func() bool { return loopOutcome(loop) == OutcomeIdle })
	if ownedMirror(loop, s.nodeID) != nil {
		t.Fatal("the loop still owns a mirror")
	}
	s.node.ClearRequests()
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	before := loopCycles(loop)
	loop.Wake(false)
	waitUntil(t, func() bool { return loopCycles(loop) > before })
	sameList(t, s.node.Requests(), nil, "no Node request without a Node-backed account")
	eq(t, s.linked(0, "m2"), "", "m2 link")
	loop.Stop()
}

func TestLoopStopsMirroringWhenTheNodeBindingChanges(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	var mu sync.Mutex
	currentNode := s.nodeID
	current := func() string {
		mu.Lock()
		defer mu.Unlock()
		return currentNode
	}
	loop := s.newLoop(loopOptions{sessions: func(context.Context) (string, nodeclient.Session, error) {
		return current(), s.session, nil
	}})
	loop.Start(context.Background())
	waitUntil(t, func() bool { return loopOutcome(loop) == OutcomeCaughtUp })

	// The session source now reaches a replacement Node the accounts are not bound to.
	mu.Lock()
	currentNode = "50000000-0000-4000-8000-000000000999"
	mu.Unlock()
	s.parked(1)
	s.node.ClearRequests()
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	before := loopCycles(loop)
	loop.Wake(false)
	waitUntil(t, func() bool { return loopCycles(loop) > before })
	s.parked(1)
	if ownedMirror(loop, s.nodeID) != nil {
		t.Fatal("the loop still owns the old Node's mirror")
	}
	if ownedMirror(loop, current()) != nil {
		t.Fatal("no mirror for a Node no account is bound to")
	}
	if s.anyRequest(func(r string) bool { return strings.Contains(r, "/v1/mail/") }) {
		t.Fatalf("mail requests %v", s.node.Requests())
	}
	eq(t, s.linked(0, "m2"), "", "m2 link")
	loop.Stop()
}

func TestLoopBacksOffWithJitterWhenTheBrokerRefusesAdmission(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.node.ClearRequests()
	notAdmitted := errors.New("not admitted")
	loop := s.newLoop(loopOptions{
		sessions: func(context.Context) (string, nodeclient.Session, error) { return "", nil, notAdmitted },
		backoff:  Backoff{Base: 20 * time.Millisecond, Maximum: 80 * time.Millisecond, Random: func() float64 { return 0.5 }}})
	loop.Start(context.Background())
	// Swift sleeps 400 ms of wall time; here each back-off wait passes on the clock.
	for range 5 {
		s.parked(1)
		_, _, delays, _ := loop.Stats()
		s.clock.Advance(delays[len(delays)-1])
	}
	s.parked(1)
	loop.Stop()

	cycles, _, delays, _ := loop.Stats()
	if cycles < 2 || cycles >= 15 {
		t.Fatalf("%d cycles: a refused admission must not spin", cycles)
	}
	sameList(t, delays[:4], []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 40 * time.Millisecond}, "delays")
	sameList(t, s.node.Requests(), nil, "no Node request without admission")
	if s.cursor() != nil {
		t.Fatal("a cursor without admission")
	}
}

func TestLoopRetriesAfterTransientNodeErrorsAndRecovers(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.node.FailRoute("/v1/mail/deltas", nodetest.ProblemAnswer(ProblemUnavailable, ""), 6)
	loop := s.newLoop(loopOptions{
		backoff: Backoff{Base: 5 * time.Millisecond, Maximum: 20 * time.Millisecond, Random: func() float64 { return 1 }}})
	loop.Start(context.Background())
	s.pumpUntil(5*time.Millisecond, func() bool { return s.linked(0, "m1") != "" })
	_, _, delays, _ := loop.Stats()
	if len(delays) < 3 {
		t.Fatalf("delays %v", delays)
	}
	sameList(t, delays[:3], []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond}, "delays")
	loop.Stop()
}

func TestBoundedPassReportsMoreWorkAndTheLoopFinishesIt(t *testing.T) {
	limits := limitsWith(func(l *Limits) { l.MaximumPagesPerPass = 1 })
	s := newScenario(t, scenarioOptions{pageSize: 1, limits: limits})
	s.flipToNode(0)
	for index, id := range []string{"m1", "m2", "m3"} {
		s.add(id, rfc("<"+id+"@example.test>"), mb("INBOX", 7, uint32(index+1)))
	}
	first := s.pass()
	eq(t, first.HasMore, true, "has more")
	eq(t, first.Complete, false, "complete")

	loop := s.newLoop(loopOptions{limits: limits, pageSize: 1})
	loop.Start(context.Background())
	waitUntil(t, func() bool { return loopOutcome(loop) == OutcomeCaughtUp })
	eq(t, s.messageCount(), 3, "messages")
	eq(t, s.mustCursor().Complete, true, "cursor complete")
	loop.Stop()
}

func TestLoopDoesNotSpinOnAConflictingMessageOrAnUnlistedAccount(t *testing.T) {
	s := newScenario(t, scenarioOptions{accounts: 2})
	s.flipToNode(0)
	s.flipToNode(1)
	s.node.SetListedAccounts(nodetest.AccountA)
	s.add("m1", rfc("<m1@example.test>"), mb("Archive", 7, 9), mb("INBOX", 7, 1))
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	s.pass()
	// A removal asks for an audit, and one linked message keeps conflicting: it must be retried slowly, not on every
	// pass.
	s.node.SetConflicting("m2")
	s.node.RemoveMembership("m1", "INBOX")
	loop := s.newLoop(loopOptions{})
	loop.Start(context.Background())
	waitUntil(t, func() bool { return loopOutcome(loop) == OutcomeCaughtUp })
	s.parked(1)
	cycles := loopCycles(loop)
	s.parked(1)
	eq(t, loopCycles(loop), cycles, "work only a later change can unblock waits for the tick")
	_, _, delays, _ := loop.Stats()
	eq(t, delays[len(delays)-1], time.Hour, "the wait")
	eq(t, s.mustBootstrap(1).Complete, false, "unlisted account complete")
	// The audit is done; the conflicting ID waits for its slow retry.
	eq(t, s.mustBootstrap(0).ReconcileState, "none", "reconcile state")
	m1 := s.mustLinked(0, "m1")
	sameList(t, s.memberships(m1), []string{"Archive|7|9"}, "the audit still applied what it could")
	loop.Stop()
}

func TestBackoffIsExponentialCappedAndJittered(t *testing.T) {
	low := Backoff{Base: 2 * time.Second, Maximum: 300 * time.Second, Random: func() float64 { return 0.5 }}
	high := Backoff{Base: 2 * time.Second, Maximum: 300 * time.Second, Random: func() float64 { return 1 }}
	eq(t, high.Delay(1), 2*time.Second, "high 1")
	eq(t, high.Delay(4), 16*time.Second, "high 4")
	eq(t, high.Delay(40), 300*time.Second, "high 40")
	eq(t, low.Delay(4), 8*time.Second, "low 4")
	clamped := DefaultBackoff()
	clamped.Random = func() float64 { return 7 }
	eq(t, clamped.Delay(1), 2*time.Second, "clamped draw")
}

// MR-3: a message the Node holds as two messages (an unread Inbox copy and a read Sent copy of mail to yourself) has
// one read state on the device, the Inbox copy's, whichever of the two the mirror committed last.
func TestReadStateOfAMessageWithSeveralNodeCopiesFollowsTheInboxCopy(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("sentcopy", rfc("<self@example.test>"), mb("Sent", 8, 1, "seen"))
	s.add("inboxcopy", rfc("<self@example.test>"), mb("INBOX", 7, 1))
	s.pass()
	id := s.mustLinked(0, "inboxcopy")
	eq(t, s.mustLinked(0, "sentcopy"), id, "both copies are one local message")
	eq(t, s.seen(id), false, "after the bootstrap")
	for _, touched := range []string{"inboxcopy", "sentcopy", "inboxcopy", "sentcopy"} {
		s.node.Touch(touched)
		s.pass()
		eq(t, s.seen(id), false, "after an upsert of "+touched)
	}
}

// MR-4: a Gmail archive on another device reaches the mirror as a removal without a message ID. The audit it asks for
// moves the message out of the Inbox, and the pass counts neither a commit nor a removal: the loop must announce it
// all the same, or an open list keeps the message. A pass that changed nothing announces nothing.
func TestAPassThatOnlyMovedAMessageIsAnnouncedAndAnIdlePassIsNot(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("[Gmail]/All Mail", 8, 1), mb("INBOX", 7, 1))
	s.pass()
	id := s.mustLinked(0, "m1")
	commits := 0
	loop := s.newLoop(loopOptions{committed: func(string, []string, []CalendarMail) { commits++ }})
	if outcome := loop.cycle(s.ctx, false); outcome != OutcomeCaughtUp {
		t.Fatalf("first cycle = %s", outcome)
	}
	settled := commits

	s.node.RemoveMembership("m1", "INBOX")
	if outcome := loop.cycle(s.ctx, false); outcome != OutcomeCaughtUp {
		t.Fatalf("cycle after the removal = %s", outcome)
	}
	sameList(t, s.memberships(id), []string{"[Gmail]/All Mail|8|1"}, "the audit moved the message")
	if commits != settled+1 {
		t.Fatalf("the move was announced %d times, want once", commits-settled)
	}
	if outcome := loop.cycle(s.ctx, false); outcome != OutcomeCaughtUp {
		t.Fatalf("idle cycle = %s", outcome)
	}
	if commits != settled+1 {
		t.Fatalf("an idle pass was announced")
	}
}

// MR-6: a message this device can't read is that message's failure. The other changes of the page are applied, the
// cursor moves on and the other accounts keep mirroring; the pass used to fail on the same page for good.
func TestOneUnreadableMessageDoesNotStopThePass(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.pass()
	before := s.mustCursor().DeltaCursor
	s.add("bad", rfc("<bad@example.test>"), mb("INBOX", 7, 2))
	s.add("m3", rfc("<m3@example.test>"), mb("INBOX", 7, 3))
	path, _ := mailmode.MailMessagePath(logicalKey(nodetest.AccountA), "bad")
	s.node.FailRoute(path, nodetest.ProblemAnswer(ProblemInvalidRequest, ""), 10)
	s.pass()
	if s.linked(0, "m3") == "" {
		t.Fatal("the message after the unreadable one was not mirrored")
	}
	if s.linked(0, "bad") != "" {
		t.Fatal("the unreadable message was mirrored")
	}
	if s.mustCursor().DeltaCursor == before {
		t.Fatal("the cursor did not move past the page")
	}
}

// MR-6: a change whose coordinates still conflict is skipped while the cursor moves on, so it gets an audit retry,
// as the audit's own conflicts do. Without one it was lost until the message changed again.
func TestAChangeWhoseCoordinatesConflictGetsAnAuditRetry(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.pass()
	retryAt := func() any {
		return s.rows(`SELECT audit_retry_at FROM node_mirror_message_links WHERE node_message_id = 'm1'`)[0]["audit_retry_at"]
	}
	if at := retryAt(); at != nil {
		t.Fatalf("a retry was scheduled before any conflict: %v", at)
	}
	s.node.SetConflicting("m1")
	s.node.Touch("m1")
	s.pass()
	at, ok := retryAt().(float64)
	if !ok || at <= seconds(s.clock.Now()) {
		t.Fatalf("no audit retry after the conflict: %v", retryAt())
	}
}

// NA-1, the device's half: the Node answers the snapshot of an account whose import is not done as unavailable. That
// account waits; the pass goes on and mirrors the other accounts. It used to fail the whole pass, so one account's
// first import, or the import of a folder it had just gained, stalled every other account on the Node.
func TestAnAccountWhoseSnapshotIsHeldBackDoesNotStopTheOthers(t *testing.T) {
	s := newScenario(t, scenarioOptions{accounts: 2})
	s.flipToNode(0)
	s.flipToNode(1)
	s.addOn(0, "a1", rfc("<a1@example.test>"), mb("INBOX", 7, 1))
	s.addOn(1, "b1", rfc("<b1@example.test>"), mb("INBOX", 7, 1))
	// Account A's snapshot (asked first, with the client's one retry) is held back; account B's is served.
	s.node.FailRoute("/v1/mail/snapshot", nodetest.ProblemAnswer(ProblemUnavailable, ""), maximumAttempts)
	s.pass()
	if s.linked(1, "b1") == "" {
		t.Fatal("the other account was not mirrored")
	}
	if s.linked(0, "a1") != "" || s.mustBootstrap(0).Complete {
		t.Fatal("the held-back account reads as bootstrapped")
	}
	s.pass()
	if s.linked(0, "a1") == "" || !s.mustBootstrap(0).Complete {
		t.Fatal("the held-back account was not mirrored once the Node served it")
	}
}

// MR-P4: once the mirror has caught up, a pass that finds nothing new is one request and no write. Before, every
// idle pass read the deltas twice and wrote four or five times: the excluded accounts, the cursor (twice) and the
// unread counts' clear, each its own transaction on the writer.
func TestAnIdlePassIsOneRequestAndNoWrite(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.add("n1", rfc("<m1@example.test>"), mb("INBOX", 1, 1))
	s.flipToNode(0)
	s.untilBootstrapped(0)
	if result := s.pass(); !result.Complete || result.HasMore {
		t.Fatalf("setup: the mirror has caught up: %+v", result)
	}
	var applied []string
	s.mirror.applied = func(kind string) { applied = append(applied, kind) }
	for range 3 {
		s.node.ClearRequests()
		// The loop hands the mirror a new client for every pass.
		s.mirror.Use(NewClient(s.session))
		if result := s.pass(); !result.Complete || result.Committed != 0 {
			t.Fatalf("an idle pass: %+v", result)
		}
		if requests := s.node.Requests(); len(requests) != 1 || requests[0] != "POST /v1/mail/deltas" {
			t.Fatalf("an idle pass asked the Node %v", requests)
		}
	}
	if len(applied) != 0 {
		t.Fatalf("idle passes applied %v", applied)
	}
	// New mail is still mirrored, and its cursor saved.
	s.add("n2", rfc("<m2@example.test>"), mb("INBOX", 1, 2))
	if result := s.pass(); result.Committed != 1 {
		t.Fatalf("a pass with new mail: %+v", result)
	}
	if !slices.Contains(applied, "SaveNodeMirrorCursor") {
		t.Fatalf("the pass with new mail applied %v", applied)
	}
}
