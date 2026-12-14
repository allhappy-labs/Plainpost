package mirror

// Ports of Tests/PlainpostNodeMailModeTests/NodeMailMirrorLongPollTests.swift and
// NodeMailMirrorLoopUrgencyTests.swift. The Node holds a delta read on the scenario's nodetest.Clock, so a held poll
// ends only on a change, a stop, or a clock advance.

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
)

// slowToEndSession is a session whose held reads take a while to return after their context ends, as a held
// request still settling on the lane does; inHeld counts the held reads still inside Send.
type slowToEndSession struct {
	nodeclient.Session
	inHeld atomic.Int32
}

func (s *slowToEndSession) Send(ctx context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	if request.LongPoll == 0 {
		return s.Session.Send(ctx, request)
	}
	s.inHeld.Add(1)
	defer s.inHeld.Add(-1)
	response, err := s.Session.Send(ctx, request)
	if ctx.Err() != nil {
		time.Sleep(100 * time.Millisecond)
	}
	return response, err
}

func countDelays(l *Loop, delay time.Duration) int {
	_, _, delays, _ := l.Stats()
	n := 0
	for _, d := range delays {
		if d == delay {
			n++
		}
	}
	return n
}

func loopPolls(l *Loop) int {
	_, _, _, polls := l.Stats()
	return polls
}

// MARK: - NodeMailMirrorLongPollTests

func TestNewMailArrivingDuringAPollIsMirroredAtOnceNotAtTheTick(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.node.SetDeltaWait(true)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	loop := s.newLoop(loopOptions{changeWait: ChangeWaitMilliseconds * time.Millisecond})
	loop.Start(context.Background())
	waitUntil(t, func() bool { return s.linked(0, "m1") != "" })
	waitUntil(t, func() bool { return s.node.HeldDeltaReads() == 1 })
	cursorWhileHeld := s.cursor()

	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	// Swift bounds this at 5 s of wall time; the tick (an hour on the clock, which never moves here) can't be what
	// mirrors it.
	if cursorWhileHeld == nil {
		t.Fatal("no cursor while the poll was held")
	}
	// The page commit links m2 before the pass saves the cursor past it: wait for both.
	waitUntil(t, func() bool {
		return s.linked(0, "m2") != "" && s.mustCursor().DeltaCursor != cursorWhileHeld.DeltaCursor
	})
	eq(t, s.node.MaxHeldDeltaReads(), 1, "never two polls in flight")
	loop.Stop()
	waitUntil(t, func() bool { return s.node.HeldDeltaReads() == 0 }) // stop ends the poll
}

// ENG-1: the Node binds a delta cursor to the limit it was minted with, so a held read at another limit than the
// pass's page size is answered stale_cursor before it holds. A caught-up loop must hold the read, not run
// pass after pass.
func TestACaughtUpLoopHoldsTheReadInsteadOfRunningPassAfterPass(t *testing.T) {
	for _, pageSize := range []int{50, 7} {
		s := newScenario(t, scenarioOptions{pageSize: pageSize})
		s.flipToNode(0)
		s.node.SetDeltaWait(true)
		s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
		loop := s.newLoop(loopOptions{pageSize: pageSize, changeWait: ChangeWaitMilliseconds * time.Millisecond})
		loop.Start(context.Background())
		waitUntil(t, func() bool { return s.node.HeldDeltaReads() == 1 })
		_, finished, _ := loop.Passes()
		polls := loopPolls(loop)
		// The held read stays held: no pass and no poll starts until the Node answers it.
		s.parked(1)
		_, finishedLater, _ := loop.Passes()
		eq(t, finishedLater, finished, "passes while the read is held")
		eq(t, loopPolls(loop), polls, "polls while the read is held")
		eq(t, s.node.HeldDeltaReads(), 1, "still held")
		loop.Stop()
	}
}

// ENG-1, defence in depth: a stale answer to the held read right after a pass that succeeded on the same cursor
// backs off before the pass that recovers it, growing with each such answer, instead of making the loop spin.
func TestAStaleHeldReadBacksOffBeforeThePass(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.node.SetDeltaWait(true)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.node.FailNextHeldDeltasWithStaleCursor(2)
	backoff := Backoff{Base: 2 * time.Second, Maximum: 300 * time.Second, Random: func() float64 { return 1 }}
	loop := s.newLoop(loopOptions{changeWait: ChangeWaitMilliseconds * time.Millisecond, backoff: backoff})
	loop.Start(context.Background())
	waitUntil(t, func() bool { return countDelays(loop, 2*time.Second) == 1 })
	s.parked(1)
	_, finished, _ := loop.Passes()
	eq(t, finished, 1, "no pass before the back-off ends")
	s.clock.Advance(2 * time.Second)
	waitUntil(t, func() bool { return countDelays(loop, 4*time.Second) == 1 })
	s.parked(1)
	_, finished, _ = loop.Passes()
	eq(t, finished, 2, "one pass per back-off")
	s.clock.Advance(4 * time.Second)
	// The Node holds the next read: the back-off ended with the stale answers.
	waitUntil(t, func() bool { return s.node.HeldDeltaReads() == 1 })
	_, finished, _ = loop.Passes()
	eq(t, finished, 3, "passes")
	loop.Stop()
}

// ENG-7: Stop ends the loop and waits for it, the held read it had in flight included.
func TestStopWaitsForTheHeldRead(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.node.SetDeltaWait(true)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	session := &slowToEndSession{Session: s.session}
	loop := s.newLoop(loopOptions{changeWait: ChangeWaitMilliseconds * time.Millisecond,
		sessions: func(context.Context) (string, nodeclient.Session, error) { return s.nodeID, session, nil }})
	loop.Start(context.Background())
	waitUntil(t, func() bool { return s.node.HeldDeltaReads() == 1 })
	eq(t, session.inHeld.Load(), int32(1), "held reads in flight")
	loop.Stop()
	eq(t, session.inHeld.Load(), int32(0), "held reads in flight after Stop")
}

func TestThePollNeverMovesTheCursor(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.node.SetDeltaWait(true)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.pass()
	s.pass()
	// The loop reads the capability first; only then does the poll ask the Node to wait.
	if supported, err := s.mirror.SupportsChangeWait(s.ctx); err != nil || !supported {
		t.Fatalf("change wait supported %v, %v", supported, err)
	}
	before := s.mustCursor()
	eq(t, before.Complete, true, "cursor complete")

	type waited struct {
		outcome ChangeWait
		err     error
	}
	done := make(chan waited, 1)
	go func() {
		outcome, err := s.mirror.WaitForChange(s.ctx, 5_000)
		done <- waited{outcome, err}
	}()
	waitUntil(t, func() bool { return s.node.HeldDeltaReads() == 1 })
	s.add("m2", rfc("<m2@example.test>"), mb("INBOX", 7, 2))
	var result waited
	select {
	case result = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the poll never ended")
	}
	if result.err != nil {
		t.Fatal(result.err)
	}

	eq(t, result.outcome, ChangeWaitChanged, "outcome")
	eq(t, s.mustCursor(), before, "cursor")
	eq(t, s.linked(0, "m2"), "", "the poll mirrors nothing itself")
	s.pass()
	if s.linked(0, "m2") == "" {
		t.Fatal("the pass after it reads the change from the unmoved cursor")
	}
}

// An account the Node names to snapshot again (resetAccounts, #84) ends a held read as a change does, and the pass
// after it reopens that account.
func TestAnAccountResetEndsTheHeldRead(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.node.SetDeltaWait(true)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.pass()
	s.pass()
	if supported, err := s.mirror.SupportsChangeWait(s.ctx); err != nil || !supported {
		t.Fatalf("change wait supported %v, %v", supported, err)
	}
	done := make(chan ChangeWait, 1)
	go func() {
		outcome, err := s.mirror.WaitForChange(s.ctx, 5_000)
		if err != nil {
			t.Error(err)
		}
		done <- outcome
	}()
	waitUntil(t, func() bool { return s.node.HeldDeltaReads() == 1 })
	s.node.ResetAccount(nodetest.AccountA)
	select {
	case outcome := <-done:
		eq(t, outcome, ChangeWaitChanged, "outcome")
	case <-time.After(10 * time.Second):
		t.Fatal("the reset never ended the held read")
	}
	before := s.node.SnapshotCalls()
	s.pass()
	if s.node.SnapshotCalls() == before {
		t.Fatal("the pass after the reset did not snapshot the account again")
	}
}

func TestANodeWithoutTheCapabilityIsNeverSentTheFieldAndTheTickApplies(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	loop := s.newLoop(loopOptions{changeWait: ChangeWaitMilliseconds * time.Millisecond})
	loop.Start(context.Background())
	waitUntil(t, func() bool { return countDelays(loop, time.Hour) == 1 })
	loop.Wake(false)
	waitUntil(t, func() bool { return countDelays(loop, time.Hour) == 2 })
	loop.Stop()

	eq(t, s.node.DeltaWaitRequests(), 0, "delta wait requests")
	eq(t, s.count("GET /v1/capabilities"), 1, "asked once for the session")
	eq(t, loopPolls(loop), 0, "polls")
}

// A Node that lists the wait but refuses the field is broken: the poll fails (and the loop backs off like any failed
// poll) instead of being asked again without the field; the capability check replaced that retry.
func TestARefusedWaitFailsThePollWithoutARetryWithoutTheField(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.node.SetDeltaWait(true)
	s.node.SetRefusesDeltaWaitField(true)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	s.pass()
	s.pass()
	if supported, err := s.mirror.SupportsChangeWait(s.ctx); err != nil || !supported {
		t.Fatalf("change wait supported %v, %v", supported, err)
	}
	if outcome, err := s.mirror.WaitForChange(s.ctx, 5_000); !IsProblem(err, ProblemInvalidRequest) {
		t.Fatalf("poll %s, %v; want the Node's invalid_request", outcome, err)
	}
	eq(t, s.node.DeltaWaitRequests(), 1, "one refused poll")
	eq(t, s.mirror.currentClient().WaitRefused(), false, "the capability still says the Node holds")
}

func TestWakeDuringAPollRunsAPassPromptly(t *testing.T) {
	t.Skip("the pass's requests preempting a held poll is the lane's (P6-t): nodetest's Lane runs one request at a " +
		"time with no yield, so the woken pass waits behind the held read, whose wait is on the clock")
}

func TestPollsThatComeBackEmptyAtOnceBackOff(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.node.SetDeltaWait(true)
	// A 1 ms wait comes back empty at once, as the Node's per-device cap does.
	loop := s.newLoop(loopOptions{changeWait: time.Millisecond,
		backoff: Backoff{Base: 300 * time.Millisecond, Maximum: 5 * time.Second, Random: func() float64 { return 1 }}})
	loop.Start(context.Background())
	waitUntil(t, func() bool { return loopPolls(loop) >= 1 })
	// Swift sleeps one second of wall time; here one second passes on the clock, a millisecond at a time, each
	// step once the loop (or the Node's held read) waits on it.
	for elapsed := time.Duration(0); elapsed < time.Second; elapsed += time.Millisecond {
		s.parked(1)
		s.clock.Advance(time.Millisecond)
	}
	polls := loopPolls(loop)
	loop.Stop()
	if polls > 4 {
		t.Fatalf("%d polls: polls back off instead of spinning", polls)
	}
}

// MARK: - NodeMailMirrorLoopUrgencyTests

func TestAnUrgentWakesPassIsUrgentAndAPlainWakesPassIsNot(t *testing.T) {
	t.Skip("lane priority is P6-t's: the Go loop takes Wake(urgent) but its pass doesn't mark its requests urgent " +
		"(loop.go's `_ = urgent`), and nodetest records no urgent requests (Swift's urgentRequests)")
}

// A tap that launched the app asks for its pass before the mirror starts.
func TestAnUrgentWakeBeforeStartMakesTheFirstPassUrgent(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
	loop := s.newLoop(loopOptions{})
	s.node.ClearRequests()

	loop.Wake(true)
	sameList(t, s.node.Requests(), nil, "a wake before start runs nothing")
	loop.Start(context.Background())
	waitUntil(t, func() bool { return s.linked(0, "m1") != "" })
	loop.Stop()
	t.Skip("ported up to the urgency check: the first pass's snapshot read being urgent is the lane's priority " +
		"(P6-t), and nodetest records no urgent requests")
}

// Hydration fetches bodies one message at a time; a tap's pass waiting behind it would wait for all of them. It
// runs after the urgent pass instead, and never urgently itself.
func TestHydrationWaitsForAPendingUrgentPass(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	s.flipToNode(0)
	s.addSpec(nodetest.MessageSpec{ID: "m1", RFCMessageID: rfc("<m1@example.test>"), Memberships: []nodetest.Membership{mb("INBOX", 7, 1)},
		OmitBodiesInPages: true})
	gate := s.node.Hold("/v1/mail/snapshot")
	hydration := s.node.Hold("/v1/mail/messages/")
	loop := s.newLoop(loopOptions{})
	loop.Start(context.Background())
	waitGate(t, gate)

	loop.Wake(true)
	gate.Release()
	waitGate(t, hydration)
	// The first hydration request arrives only after the woken pass ended: two passes, not one.
	_, finished, _ := loop.Passes()
	hydration.Release()
	loop.Stop()
	eq(t, finished, 2, "passes finished before the first hydration request")
	t.Log("not ported: the woken pass being urgent, and hydration never being urgent, are the lane's priority " +
		"(P6-t); nodetest records no urgent requests")
}

// MR-1: a bootstrap that only a later change or a retry time can unblock leaves the cursor incomplete. With the Node
// holding reads, the caught-up loop must hold one too, not run pass after pass.
func TestABlockedBootstrapHoldsTheReadInsteadOfSpinning(t *testing.T) {
	cases := map[string]func(s *scenario){
		"an account the Node does not list": func(s *scenario) {
			s.node.SetListedAccounts(nodetest.AccountA)
		},
		"a snapshot the Node cannot page": func(s *scenario) {
			s.node.MakeUnfittable("m1", true)
		},
	}
	for name, block := range cases {
		t.Run(name, func(t *testing.T) {
			s := newScenario(t, scenarioOptions{accounts: 2})
			s.flipToNode(0)
			s.flipToNode(1)
			s.node.SetDeltaWait(true)
			s.add("m1", rfc("<m1@example.test>"), mb("INBOX", 7, 1))
			block(s)
			loop := s.newLoop(loopOptions{changeWait: ChangeWaitMilliseconds * time.Millisecond})
			loop.Start(context.Background())
			defer loop.Stop()
			waitUntil(t, func() bool { return s.node.HeldDeltaReads() == 1 })
			_, finished, _ := loop.Passes()
			s.parked(1)
			time.Sleep(200 * time.Millisecond)
			_, finishedLater, _ := loop.Passes()
			eq(t, finishedLater, finished, "passes while the read is held")
			eq(t, s.node.HeldDeltaReads(), 1, "still held")
		})
	}
}
