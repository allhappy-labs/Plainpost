package wake

import (
	"context"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
)

// Task runs a worker's passes one at a time without a goroutine of its own
// between them. A pass runs on a goroutine started for it (or on the timer's
// or a waker's callback goroutine); in between, the task is a runtime timer
// and the callbacks that may move it closer (DueBy). A process holding
// hundreds of idle tenants then parks no goroutine per worker.
//
// Passes never overlap. A DueBy during a pass is kept and decides, with the
// pass's own wish, when the next one runs, so no request is lost.
type Task struct {
	ctx  context.Context
	pass func(context.Context) time.Time

	mu      sync.Mutex
	running bool
	// next is when the idle task's timer fires (zero: never); during a pass,
	// the earliest DueBy since the pass started (zero: none).
	next  time.Time
	timer *time.Timer
	// gen invalidates a timer callback that a later arm or stop replaced.
	gen     uint64
	stopped bool

	done chan struct{}
	once sync.Once
	// panics counts the passes in a row that panicked (only the running pass
	// touches it: passes never overlap).
	panics int
}

// StartTask runs pass at once, then again at the time each pass returns (a
// zero time: only when DueBy asks), until ctx ends. Done is closed once ctx
// ended and no pass runs.
func StartTask(ctx context.Context, pass func(context.Context) time.Time) *Task {
	t := NewTask(ctx, pass)
	t.Start()
	return t
}

// NewTask is StartTask without its first pass, for a caller that must hand
// the task to its wakers first: Start runs it. Until then DueBy is kept for
// the first pass.
func NewTask(ctx context.Context, pass func(context.Context) time.Time) *Task {
	return &Task{ctx: ctx, pass: pass, done: make(chan struct{}), running: true}
}

// Start runs NewTask's first pass; call it once.
func (t *Task) Start() {
	if t.ctx.Err() != nil {
		t.finish()
		return
	}
	context.AfterFunc(t.ctx, t.stop)
	go t.run()
}

// StartAt is Start with the first pass at at instead of at once (a DueBy
// before at still moves it closer); call it, or Start, once.
func (t *Task) StartAt(at time.Time) {
	if t.ctx.Err() != nil {
		t.finish()
		return
	}
	t.mu.Lock()
	t.running = false
	requested := t.next
	t.next = time.Time{}
	if !requested.IsZero() && requested.Before(at) {
		at = requested
	}
	t.armLocked(at)
	t.mu.Unlock()
	context.AfterFunc(t.ctx, t.stop)
}

// Done is closed once the task has stopped: its context ended and no pass
// runs any more.
func (t *Task) Done() <-chan struct{} { return t.done }

// DueBy asks for a pass no later than at (at once when at has passed). During
// a pass it is kept for the next one. It never blocks, so a dispatcher or a
// writer may call it inline.
func (t *Task) DueBy(at time.Time) {
	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		return
	}
	if t.running {
		if t.next.IsZero() || at.Before(t.next) {
			t.next = at
		}
		t.mu.Unlock()
		return
	}
	if !t.next.IsZero() && !at.Before(t.next) {
		t.mu.Unlock()
		return
	}
	if !at.After(time.Now()) {
		t.startLocked()
		t.mu.Unlock()
		go t.run()
		return
	}
	t.armLocked(at)
	t.mu.Unlock()
}

// Wake asks for a pass at once (DueBy now).
func (t *Task) Wake() { t.DueBy(time.Now()) }

// startLocked marks a pass running and disarms the timer.
func (t *Task) startLocked() {
	t.running = true
	t.next = time.Time{}
	t.gen++
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
}

// armLocked sets the idle task's timer to at.
func (t *Task) armLocked(at time.Time) {
	t.gen++
	if t.timer != nil {
		t.timer.Stop()
	}
	t.next = at
	gen := t.gen
	t.timer = time.AfterFunc(time.Until(at), func() { t.fire(gen) })
}

// fire is the timer's callback; it runs the pass on the timer's goroutine.
func (t *Task) fire(gen uint64) {
	t.mu.Lock()
	if t.stopped || t.running || gen != t.gen {
		t.mu.Unlock()
		return
	}
	t.startLocked()
	t.mu.Unlock()
	t.run()
}

// run runs passes until none is due now, then arms the timer for the next.
func (t *Task) run() {
	for {
		if t.ctx.Err() != nil {
			t.finish()
			return
		}
		at := t.guardedPass()
		t.mu.Lock()
		if t.ctx.Err() != nil {
			t.mu.Unlock()
			t.finish()
			return
		}
		if requested := t.next; !requested.IsZero() && (at.IsZero() || requested.Before(at)) {
			at = requested
		}
		if !at.IsZero() && !at.After(time.Now()) {
			t.next = time.Time{}
			t.mu.Unlock()
			continue
		}
		t.running = false
		t.next = time.Time{}
		if !at.IsZero() {
			t.armLocked(at)
		}
		t.mu.Unlock()
		return
	}
}

// guardedPass runs one pass; a panic ends just that pass (FFI-1, CAL-1),
// reported to the Fault t's context carries (safego.WithFault; none: a log
// line), and the next pass runs after safego.Backoff. Without it a panicking
// pass would end the process, or, recovered further up, leave the task
// running for good.
func (t *Task) guardedPass() (at time.Time) {
	err := safego.Run("wake: task pass", func() error {
		at = t.pass(t.ctx)
		return nil
	})
	if panicErr, ok := safego.As(err); ok {
		safego.Report(t.ctx, panicErr)
		t.panics++
		return time.Now().Add(safego.Backoff(t.panics))
	}
	t.panics = 0
	return at
}

// stop is ctx's AfterFunc: it disarms the timer and, unless a pass runs (which
// then finishes), closes done.
func (t *Task) stop() {
	t.mu.Lock()
	t.stopped = true
	t.gen++
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	running := t.running
	t.mu.Unlock()
	if !running {
		t.once.Do(func() { close(t.done) })
	}
}

// JoinDone is closed once ctx ended and every one of dones is closed. Until
// ctx ends it holds no goroutine: one waits for dones only after.
func JoinDone(ctx context.Context, dones ...<-chan struct{}) <-chan struct{} {
	joined := make(chan struct{})
	context.AfterFunc(ctx, func() {
		for _, done := range dones {
			if done != nil {
				<-done
			}
		}
		close(joined)
	})
	return joined
}

// finish ends a pass that saw ctx end.
func (t *Task) finish() {
	t.mu.Lock()
	t.running = false
	t.stopped = true
	t.gen++
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.mu.Unlock()
	t.once.Do(func() { close(t.done) })
}
