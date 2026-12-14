package mirror

import (
	"context"
	"errors"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The loop's timing (NodeMailMirrorLoop's constants; backoff-v1's constants case).
const (
	// Tick: a pass runs at least this often while caught up.
	Tick = 60 * time.Second
	// HydrationBatch is how many messages a cycle hydrates at most, in chunks of HydrationChunk; a wake between
	// chunks stops it.
	HydrationBatch = 50
	HydrationChunk = 5
	// ChangeWaitMilliseconds is how long the Node may hold one delta read.
	ChangeWaitMilliseconds = 25_000
	// MinimumQuietPoll: a held read that answers empty sooner than this didn't wait.
	MinimumQuietPoll = time.Second
	// UnreachableAfterFailures: consecutive failed passes before the rows say the Node is unreachable.
	UnreachableAfterFailures = 3
	// passSuccessRecordInterval: the pass time is written at most this often.
	passSuccessRecordInterval = 30 * time.Second
)

// Backoff is NodeMailMirrorBackoff: base · 2^(n−1), capped at Maximum, then scaled by a draw clamped to [0.5, 1].
type Backoff struct {
	Base    time.Duration
	Maximum time.Duration
	// Random is the jitter draw (nil: uniform in [0.5, 1]).
	Random func() float64
}

// DefaultBackoff is 2 s doubling to 300 s.
func DefaultBackoff() Backoff { return Backoff{Base: 2 * time.Second, Maximum: 300 * time.Second} }

// Delay is the wait after failures consecutive failures.
func (b Backoff) Delay(failures int) time.Duration {
	exponent := min(max(failures-1, 0), 30)
	raw := min(b.Base*time.Duration(1<<exponent), b.Maximum)
	draw := 0.5 + rand.Float64()*0.5
	if b.Random != nil {
		draw = b.Random()
	}
	draw = min(max(draw, 0.5), 1)
	return time.Duration(float64(raw) * draw)
}

// SessionSource is where the loop gets the Node session (Swift's NodeMailMirrorSessionProviding over the broker):
// the lane's current Node and the session the mirror reads through. An error is a failed cycle.
type SessionSource func(ctx context.Context) (nodeID string, session nodeclient.Session, err error)

// LoopConfig configures a Loop.
type LoopConfig struct {
	Store    *sqlite.DB
	Sessions SessionSource
	// MakeMirror builds the mirror for a Node (nil: New with Store, the client and Clock).
	MakeMirror func(nodeID string, client *Client) *Mirror
	// AfterMirroring runs after a pass that committed mail, with the Node's accounts in node mode: a change
	// waiting for the mirror to link its message can go now.
	AfterMirroring func(ctx context.Context, accounts []string)
	// StatusChanged runs when what the rows report changes (reportsUnreachable): the rows' status signal.
	StatusChanged func(reportsUnreachable bool)
	// Committed runs after a pass that committed or removed mail (NodeMirrorCommitted), with the new calendar mail
	// the pass committed (PassResult.CalendarMail).
	Committed func(nodeID string, accounts []string, calendarMail []CalendarMail)
	Clock     nodeclient.Clock
	// Tick zero is Tick; Backoff zero is DefaultBackoff.
	Tick    time.Duration
	Backoff Backoff
	// NoLongPoll turns the long-poll off (changeWaitMilliseconds 0): a caught-up loop waits Tick.
	NoLongPoll bool
	// ChangeWait zero is ChangeWaitMilliseconds.
	ChangeWait time.Duration
}

// Outcome is what one cycle did.
type Outcome string

const (
	// OutcomeIdle: no account in node mode; wait for a wake.
	OutcomeIdle     Outcome = "idle"
	OutcomeCaughtUp Outcome = "caughtUp"
	OutcomeMore     Outcome = "more"
	OutcomeFailed   Outcome = "failed"
	OutcomeStopped  Outcome = "stopped"
)

// Loop is the writer core's owner of the one Mirror per Node (a port of NodeMailMirrorLoop.swift). It waits for a
// wake or the tick, takes the lane's current session, and runs a pass, then hydration. Once caught up on a Node that
// holds delta reads it long-polls instead of sleeping. A refused admission, an unavailable Node or a read error backs
// off with jitter; it never spins. A wake during a pass queues exactly one follow-up pass, and passes for one Node
// never overlap. Without any account in node mode it makes no Node request.
type Loop struct {
	config LoopConfig

	mu       sync.Mutex
	running  bool
	cancel   context.CancelFunc
	done     chan struct{}
	wakeCh   chan struct{}
	wake     bool
	urgent   bool
	inFlight bool
	finished int
	// What tests observe (Swift's cycles, lastOutcome, requestedDelays, polls).
	cycles          int
	lastOutcome     Outcome
	requestedDelays []time.Duration
	polls           int

	// Owned by the loop goroutine.
	mirrors            map[string]*Mirror
	failures           int
	reportsUnreachable *bool
	lastRecorded       time.Time
	lastSucceeded      time.Time
	changeWaitSupport  *bool
	pollDone           chan pollResult
	pollCancel         context.CancelFunc
	quickQuietPolls    int
	pollFailures       int
	lastPassAt         time.Time
}

type pollResult struct {
	wait ChangeWait
	err  error
}

// NewLoop makes a stopped Loop.
func NewLoop(config LoopConfig) *Loop {
	if config.Tick == 0 {
		config.Tick = Tick
	}
	if config.Backoff.Base == 0 && config.Backoff.Maximum == 0 {
		random := config.Backoff.Random
		config.Backoff = DefaultBackoff()
		config.Backoff.Random = random
	}
	if config.ChangeWait == 0 {
		config.ChangeWait = ChangeWaitMilliseconds * time.Millisecond
	}
	if config.MakeMirror == nil {
		store, clock := config.Store, config.Clock
		config.MakeMirror = func(nodeID string, client *Client) *Mirror {
			return New(Config{Store: store, NodeID: nodeID, Client: client, Clock: clock})
		}
	}
	return &Loop{config: config, mirrors: map[string]*Mirror{}, wakeCh: make(chan struct{}, 1)}
}

// Start runs the loop until Stop, on a context detached from parent (the writer core's; its values, such as the
// tenant, are kept, its cancellation is not: Stop ends the loop).
func (l *Loop) Start(parent context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running {
		return
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	l.running, l.cancel, l.done = true, cancel, make(chan struct{})
	done := l.done
	safego.Go("node mirror: loop", safego.FaultFrom(ctx), func() { l.run(ctx, done) })
}

// Stop ends the loop and waits for it.
func (l *Loop) Stop() {
	l.mu.Lock()
	if !l.running {
		l.mu.Unlock()
		return
	}
	l.running = false
	cancel, done := l.cancel, l.done
	l.mu.Unlock()
	cancel()
	<-done
}

// Wake asks for a pass now; during a pass, exactly one follow-up pass. An urgent pass (a notification tap waits on
// it) skips the hydration that would otherwise run before it.
func (l *Loop) Wake(urgent bool) {
	l.mu.Lock()
	if urgent {
		l.urgent = true
	}
	if l.running {
		l.wake = true
		// Under the lock, so the run loop's reset (which drains the channel) never leaves a stale token behind.
		select {
		case l.wakeCh <- struct{}{}:
		default:
		}
	}
	l.mu.Unlock()
}

// Passes is whether a pass runs now, how many have ended, and when one last succeeded.
func (l *Loop) Passes() (inFlight bool, finished int, lastSucceeded time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.running && l.inFlight, l.finished, l.lastSucceeded
}

// SeedCursor is the handover pass-through, before the flip: it seeds the account's target binding on the
// loop-owned mirror for nodeID, which must be the lane's current Node.
func (l *Loop) SeedCursor(ctx context.Context, nodeID, accountID, logicalMailboxID string) error {
	current, session, err := l.config.Sessions(ctx)
	if err != nil {
		return err
	}
	if !strings.EqualFold(current, nodeID) {
		return sqlite.Refuse(sqlite.RefusalMirrorScopeChanged, "another Node")
	}
	return l.mirror(strings.ToLower(current), NewClient(session)).SeedCursor(ctx, accountID, logicalMailboxID)
}

// MirrorSearchHits mirrors search hits on the loop-owned mirror of the lane's current Node.
func (l *Loop) MirrorSearchHits(ctx context.Context, nodeMessageIDs []string, accountID string) (map[string]string, error) {
	if len(nodeMessageIDs) == 0 {
		return map[string]string{}, nil
	}
	nodeID, session, err := l.config.Sessions(ctx)
	if err != nil {
		return nil, err
	}
	return l.mirror(strings.ToLower(nodeID), NewClient(session)).MirrorSearchHits(ctx, nodeMessageIDs, accountID)
}

// mirror is the loop-owned mirror for nodeID, handed client.
func (l *Loop) mirror(nodeID string, client *Client) *Mirror {
	l.mu.Lock()
	existing, ok := l.mirrors[nodeID]
	if !ok {
		created := l.config.MakeMirror(nodeID, client)
		l.mirrors[nodeID] = created
		l.mu.Unlock()
		return created
	}
	l.mu.Unlock()
	existing.Use(client)
	return existing
}

func (l *Loop) run(ctx context.Context, done chan struct{}) {
	defer close(done)
	// Stop waits for the loop, so it waits for a held read a stop or a wake left in flight too: once Stop returns,
	// no request of the loop is on the lane (ENG-7). Deferred after close(done), so it runs first.
	defer l.endPoll()
	for ctx.Err() == nil {
		l.mu.Lock()
		l.wake = false
		// A wake during the last cycle asked for this one: its token must not end this cycle's wait too (Swift's
		// wakePending = false; a wake resumes only a waiter that exists).
		select {
		case <-l.wakeCh:
		default:
		}
		urgent := l.urgent
		l.urgent = false
		l.mu.Unlock()
		outcome := l.guardedCycle(ctx, urgent) // loop_guard.go
		wait := l.settle(outcome)
		l.mu.Lock()
		l.cycles++
		l.lastOutcome = outcome
		l.mu.Unlock()
		if ctx.Err() != nil || outcome == OutcomeStopped {
			return
		}
		switch {
		case outcome == OutcomeCaughtUp && !l.config.NoLongPoll:
			l.awaitChange(ctx)
		case wait.forever:
			l.wait(ctx, 0, true)
		case wait.delay > 0:
			l.wait(ctx, wait.delay, false)
		}
	}
}

// loopWait is what a cycle asks the loop to wait for: nothing, a delay, or a wake.
type loopWait struct {
	delay   time.Duration
	forever bool
}

// settle updates the failure streak and what the rows report after outcome, and returns the wait the loop asks
// for (a caught-up loop without a long-poll waits Tick; the long-poll decides its own).
func (l *Loop) settle(outcome Outcome) loopWait {
	unreachable := outcome == OutcomeFailed && l.failures+1 >= UnreachableAfterFailures
	l.mu.Lock()
	changed := outcome != OutcomeStopped && (l.reportsUnreachable == nil || *l.reportsUnreachable != unreachable)
	if changed {
		l.reportsUnreachable = &unreachable
	}
	l.mu.Unlock()
	if changed {
		// A pass that recovers without new mail writes nothing, and neither does a new loop's first pass: say the
		// rows' status changed.
		if l.config.StatusChanged != nil {
			l.config.StatusChanged(unreachable)
		}
	}
	switch outcome {
	case OutcomeIdle:
		l.failures = 0
		return loopWait{forever: true}
	case OutcomeCaughtUp:
		l.failures = 0
		l.lastPassAt = l.config.Clock.Now()
		return loopWait{delay: l.config.Tick}
	case OutcomeMore:
		l.failures = 0
		return loopWait{}
	case OutcomeFailed:
		// A Node that failed may come back another build: ask again.
		l.changeWaitSupport = nil
		l.failures++
		return loopWait{delay: l.config.Backoff.Delay(l.failures)}
	}
	return loopWait{}
}

// Stats is what the loop did so far: cycles run, the last cycle's outcome, every delay it asked to wait (backoff,
// tick, poll back-off) and the long-polls it started (Swift's cycles, lastOutcome, requestedDelays, polls).
func (l *Loop) Stats() (cycles int, last Outcome, delays []time.Duration, polls int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cycles, l.lastOutcome, append([]time.Duration(nil), l.requestedDelays...), l.polls
}

// ReportsUnreachable is what the rows report (nil before the loop's first pass).
func (l *Loop) ReportsUnreachable() *bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.reportsUnreachable == nil {
		return nil
	}
	value := *l.reportsUnreachable
	return &value
}

func (l *Loop) wakePending() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.wake || l.urgent
}

// cycle is one pass and its hydration.
func (l *Loop) cycle(ctx context.Context, urgent bool) Outcome {
	scopes, err := l.config.Store.NodeModeMirrorScopes(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return OutcomeStopped
		}
		// A read error is not "no Node-backed account": retry.
		return OutcomeFailed
	}
	if len(scopes) == 0 {
		l.mu.Lock()
		l.mirrors = map[string]*Mirror{}
		l.mu.Unlock()
		return OutcomeIdle
	}
	nodeID, session, err := l.config.Sessions(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return OutcomeStopped
		}
		return OutcomeFailed
	}
	nodeID = strings.ToLower(nodeID)
	var accounts []string
	for _, scope := range scopes {
		if scope.NodeID == nodeID {
			accounts = append(accounts, scope.AccountID)
		}
	}
	l.mu.Lock()
	for key := range l.mirrors {
		if key != nodeID {
			delete(l.mirrors, key)
		}
	}
	l.mu.Unlock()
	if len(accounts) == 0 {
		// Accounts are bound to another Node than the session's: recheck on the next tick or wake.
		l.mu.Lock()
		l.mirrors = map[string]*Mirror{}
		l.mu.Unlock()
		return OutcomeCaughtUp
	}
	mirror := l.mirror(nodeID, NewClient(session))
	_ = urgent // the lane's priority is P6-t's: an urgent pass takes the lane ahead of other requests.
	l.mu.Lock()
	l.inFlight = true
	l.mu.Unlock()
	result, err := mirror.Pass(ctx)
	now := l.config.Clock.Now()
	l.mu.Lock()
	l.inFlight = false
	l.finished++
	if err == nil {
		l.lastSucceeded = now
	}
	l.mu.Unlock()
	// Announced for every pass that changed what the app shows, not only the ones that count a commit or a
	// removal: without it an open list kept a message the pass had moved until some other change came (MR-4).
	if (result.Changed || result.Committed+result.Removed > 0) && l.config.Committed != nil {
		l.config.Committed(nodeID, accounts, result.CalendarMail)
	}
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return OutcomeStopped
		}
		return OutcomeFailed
	}
	// Hydration writes bodies and previews after the announcement above: it gets its own.
	hydrationFrom := mirror.ChangeSeq(ctx)
	defer func() {
		if l.config.Committed != nil && mirror.ChangeSeq(context.WithoutCancel(ctx)) > hydrationFrom {
			l.config.Committed(nodeID, accounts, nil)
		}
	}()
	// Saved for the account page's "Synced …", at most every 30 s.
	if l.lastRecorded.IsZero() || now.Sub(l.lastRecorded) >= passSuccessRecordInterval {
		if _, err := mirror.apply(ctx, "RecordNodeMirrorPassSucceeded", sqlite.RecordNodeMirrorPassSucceededOp{NodeID: nodeID, At: seconds(now)}); err == nil {
			l.lastRecorded = now
		}
	}
	if ctx.Err() != nil {
		return OutcomeStopped
	}
	if result.Committed > 0 && l.config.AfterMirroring != nil {
		l.config.AfterMirroring(ctx, accounts)
		if ctx.Err() != nil {
			return OutcomeStopped
		}
	}
	// Hydration is never urgent, and it stops for any wake: the pass that wake asked for goes first.
	for hydrated := 0; hydrated < HydrationBatch && !l.wakePending() && ctx.Err() == nil; {
		chunk := min(HydrationChunk, HydrationBatch-hydrated)
		done, err := mirror.Hydrate(ctx, chunk)
		if err != nil {
			if ctx.Err() != nil {
				return OutcomeStopped
			}
			return OutcomeFailed
		}
		hydrated += chunk
		if done < chunk {
			break
		}
	}
	if result.HasMore {
		return OutcomeMore
	}
	return OutcomeCaughtUp
}

// awaitChange: after a caught-up pass, long-poll the Node until it has a change, then return so the loop runs a
// pass. It falls back to the tick when the Node can't hold reads, and returns early on a wake or a stop.
func (l *Loop) awaitChange(ctx context.Context) {
	for ctx.Err() == nil && !l.wakePending() {
		l.mu.Lock()
		var mirror *Mirror
		count := len(l.mirrors)
		for _, m := range l.mirrors {
			mirror = m
		}
		l.mu.Unlock()
		if count != 1 {
			l.wait(ctx, l.config.Tick, false)
			return
		}
		if l.changeWaitSupport == nil {
			if supported, err := mirror.SupportsChangeWait(ctx); err == nil {
				l.changeWaitSupport = &supported
			}
			if ctx.Err() != nil || l.wakePending() {
				return
			}
		}
		if l.changeWaitSupport == nil || !*l.changeWaitSupport {
			l.wait(ctx, l.config.Tick, false)
			return
		}
		started := l.config.Clock.Now()
		result, ok := l.longPoll(ctx, mirror)
		if !ok {
			return
		}
		switch {
		case result.err != nil:
			if errors.Is(result.err, context.Canceled) {
				return
			}
			l.pollFailures++
			l.wait(ctx, min(l.config.Backoff.Delay(l.pollFailures), l.config.Tick), false)
			return
		case result.wait == ChangeWaitChanged:
			l.quickQuietPolls, l.pollFailures = 0, 0
			return
		case result.wait == ChangeWaitStale:
			// The caught-up pass just succeeded on this cursor: back off like a failed poll before the pass that
			// recovers it, so a Node that keeps refusing the held read never makes the loop spin (ENG-1).
			l.pollFailures++
			l.wait(ctx, min(l.config.Backoff.Delay(l.pollFailures), l.config.Tick), false)
			return
		case result.wait == ChangeWaitRefused:
			no := false
			l.changeWaitSupport = &no
			return
		case result.wait == ChangeWaitYielded:
			// Another request had the lane; the poll is asked again behind it.
			continue
		case result.wait == ChangeWaitQuiet:
			l.pollFailures = 0
			if l.config.Clock.Now().Sub(started) < MinimumQuietPoll {
				l.quickQuietPolls++
				l.wait(ctx, min(l.config.Backoff.Delay(l.quickQuietPolls), l.config.Tick), false)
			} else {
				l.quickQuietPolls = 0
			}
			if !l.lastPassAt.IsZero() && l.config.Clock.Now().Sub(l.lastPassAt) >= l.config.Tick {
				return
			}
		}
	}
}

// longPoll runs one held delta read; false when a wake or a stop ended the wait first. A poll a wake left in flight
// isn't cancelled at the wake (the pass's own requests preempt it in the lane, and its answer is dropped), but the
// next poll cancels it and waits for it: never two polls in flight.
func (l *Loop) longPoll(ctx context.Context, mirror *Mirror) (pollResult, bool) {
	if l.pollDone != nil {
		// Never two polls in flight (the Node holds two per device): cancel the one a wake left, as Swift does
		// (NodeMailMirrorLoop :433-437), so a later wake doesn't wait out its held read.
		l.pollCancel()
		select {
		case <-l.pollDone:
		case <-ctx.Done():
			return pollResult{}, false
		}
		l.pollDone = nil
		if l.wakePending() {
			return pollResult{}, false
		}
	}
	done := make(chan pollResult, 1)
	l.pollDone = done
	l.mu.Lock()
	l.polls++
	l.mu.Unlock()
	wait := int(l.config.ChangeWait / time.Millisecond)
	pollCtx, cancel := context.WithCancel(ctx)
	l.pollCancel = cancel
	go func() {
		defer cancel()
		// A panic in the held read (the Node's answer) fails this poll alone (FFI-1), as an error would.
		var result pollResult
		result.err = safego.Guard("node mirror: change wait", safego.FaultFrom(pollCtx), func() error {
			var err error
			result.wait, err = mirror.WaitForChange(pollCtx, wait)
			return err
		})
		done <- result
	}()
	select {
	case result := <-done:
		l.pollDone = nil
		return result, true
	case <-l.wakeCh:
		return pollResult{}, false
	case <-ctx.Done():
		return pollResult{}, false
	}
}

// endPoll cancels the held read a stop or a wake left in flight and waits for it to end.
func (l *Loop) endPoll() {
	if l.pollDone == nil {
		return
	}
	l.pollCancel()
	<-l.pollDone
	l.pollDone, l.pollCancel = nil, nil
}

// wait blocks for delay on the loop's clock (forever: until a wake), a wake or a stop.
func (l *Loop) wait(ctx context.Context, delay time.Duration, forever bool) {
	if l.wakePending() || ctx.Err() != nil {
		return
	}
	if !forever {
		l.mu.Lock()
		l.requestedDelays = append(l.requestedDelays, delay)
		l.mu.Unlock()
	}
	var timer nodeclient.Timer
	var fired <-chan time.Time
	if !forever {
		timer = l.config.Clock.NewTimer(delay)
		defer timer.Stop()
		fired = timer.C()
	}
	select {
	case <-fired:
	case <-l.wakeCh:
	case <-ctx.Done():
	}
}
