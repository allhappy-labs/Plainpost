// Package wake paces background passes without a parked goroutine between
// them: a Task is a runtime timer plus the callbacks that may move it closer,
// a Signal is a wake a notifier hands to a running worker, a Loop runs a
// worker's passes on a Task (at a gap without a wake signal; on each wake,
// no closer than the gap, with a slow safety pass, with one), and a Group is
// the lifecycle-owned set of loops a writer core runs.
//
// It has no tenant and no database: the Sync Node's tenant-keyed dispatcher
// and its kinds of work stay in internal/node/duework, which aliases these
// types, so the comments below that speak of tenants and the dispatcher
// describe the Node's use. Moved from internal/node/duework unchanged (P7-x1,
// phase 7 plan decision 2).
package wake

import (
	"context"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

// Signal is one kind's wake for one tenant: Notify calls the listener its
// running worker registered (Loop.Start), on the notifier's goroutine and
// without blocking. A wake while no worker listens is dropped: a worker
// passes when it starts. A nil *Signal never notifies (single mode).
type Signal struct {
	mu       sync.Mutex
	listener func()
	// token identifies the current listener, so a stopped worker's late
	// release never removes its successor's.
	token uint64
}

// Notify calls the listener, if any.
func (s *Signal) Notify() {
	if s == nil {
		return
	}
	s.mu.Lock()
	listener := s.listener
	s.mu.Unlock()
	if listener != nil {
		listener()
	}
}

// Listen makes f the listener (a later Listen replaces it); release removes
// it unless another replaced it since. f must not block.
func (s *Signal) Listen(f func()) (release func()) {
	if s == nil {
		return func() {}
	}
	s.mu.Lock()
	s.token++
	token := s.token
	s.listener = f
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		if s.token == token {
			s.listener = nil
		}
		s.mu.Unlock()
	}
}

// DefaultSafety is a woken worker's safety interval: a pass at least this
// often (jittered) whatever the dispatcher says, so work the dispatcher's
// query cannot see (a bug, a failing dispatcher) is still found. Every kind's
// work, timed work included, is the dispatcher's question, so this is a
// backstop, not a poll: a held idle tenant's workers cost one pass each per
// interval.
const DefaultSafety = 30 * time.Minute

// Loop paces one worker's passes.
type Loop struct {
	// Wake, when set, is the worker's wake signal: a pass runs on each wake,
	// no sooner than Gap after the last pass started, and at the latest
	// Safety (jittered) after the last pass. Nil: a pass every Gap.
	Wake *Signal
	// Nudge, when set, is an in-process wake (a write in this process just
	// made work): a pass at once, without the gap. Either mode.
	Nudge *Signal
	// Gap is the pass interval without Wake, and the least time between the
	// starts of two passes with it.
	Gap time.Duration
	// Safety is the longest wait for a wake; zero is DefaultSafety.
	Safety time.Duration
	// Holds, when set, is asked after each pass whether that pass's wish keeps a Group's RunFor window open (nil:
	// every wish does). A loop whose next pass waits on work elsewhere (a Sync Node's) answers false: the window
	// settles on it, and its pass runs in the next window or the foreground.
	Holds func() bool
}

// Start runs pass at once and then as Loop says until ctx ends, on a Task:
// between passes no goroutine waits. A pass returns how soon it wants the
// next one (more work is waiting, a retry): zero for no wish, else at most
// that long after it returned, wake or not, and without the gap. The channel
// is closed once ctx ended and no pass runs.
func (l Loop) Start(ctx context.Context, pass func(context.Context) time.Duration) <-chan struct{} {
	return l.start(ctx, pass, nil)
}

// start is Start with kick, when set, as one more in-process wake: a Group's
// own, which a RunFor window opened while the loop runs notifies.
func (l Loop) start(ctx context.Context, pass func(context.Context) time.Duration, kick *Signal) <-chan struct{} {
	// lastStart is the last pass's start (Unix ns); a wake before the first
	// pass finds zero and asks for a pass at once.
	var lastStart atomic.Int64
	task := NewTask(ctx, func(ctx context.Context) time.Time {
		started := time.Now()
		lastStart.Store(started.UnixNano())
		again := pass(ctx)
		now := time.Now()
		var at time.Time
		if l.Wake == nil {
			at = started.Add(l.Gap)
		} else {
			at = now.Add(Jitter(l.safety()))
		}
		if again > 0 && now.Add(again).Before(at) {
			at = now.Add(again)
		}
		return at
	})
	if l.Wake != nil {
		release := l.Wake.Listen(func() {
			// Woken: start no sooner than the gap after the last pass started.
			task.DueBy(time.Unix(0, lastStart.Load()).Add(l.Gap))
		})
		context.AfterFunc(ctx, release)
	}
	if l.Nudge != nil {
		context.AfterFunc(ctx, l.Nudge.Listen(task.Wake))
	}
	if kick != nil {
		context.AfterFunc(ctx, kick.Listen(task.Wake))
	}
	task.Start()
	return task.Done()
}

// Run is Start that returns once the loop stopped.
func (l Loop) Run(ctx context.Context, pass func(context.Context) time.Duration) {
	<-l.Start(ctx, pass)
}

func (l Loop) safety() time.Duration {
	if l.Safety > 0 {
		return l.Safety
	}
	return DefaultSafety
}

// Jitter spreads d over [0.75 d, 1.25 d), so the safety passes of the tenants
// one process activated together do not stay in step.
func Jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	return d*3/4 + time.Duration(rand.Int64N(int64(d/2)+1))
}
