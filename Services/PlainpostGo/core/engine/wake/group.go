package wake

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
)

// StopBudget is how long a writer core's suspend may wait for its loops'
// passes to end (the lifecycle's 1 s suspend budget, phase 7 decision 2).
const StopBudget = time.Second

// ErrStopBudget is StopWithin's answer when a pass was still running at the
// end of its budget: the loops are stopped (no new pass starts), but that pass
// ignores its context.
var ErrStopBudget = errors.New("wake: a pass outlived the stop budget")

// Group is the one lifecycle-owned set of loops a writer core runs (phase 7
// decision 2): the calendar's coordinator and worker, the local job runner,
// and whatever registers next. The loops run while a holder holds the group:
// the foreground (Start until Stop) or a RunFor window (an iPhone BGTask, a
// push wake). Without a holder they are stopped, and between passes a running
// loop parks no goroutine (Loop, Task).
//
// A loop's passes never overlap, also across a Stop and the next Start: a run
// starts only once every pass of the run before it has ended.
//
// The zero Group is ready to use.
type Group struct {
	mu      sync.Mutex
	members []*member
	// foreground is the Start/Stop holder.
	foreground bool
	// windows are the open RunFor windows.
	windows []*window
	// run is the loops' current run; nil while they are stopped.
	run *groupRun
	// last is the latest stopped run's done; a new run waits for it.
	last <-chan struct{}
	// fault hears a pass that panicked (SetFault); nil: a log line.
	fault safego.Fault
}

type member struct {
	name string
	loop Loop
	pass func(context.Context) time.Duration
	// kick is the group's own wake of the loop: a RunFor window opened while
	// the loops already run notifies it, so the window gets a pass of its own.
	kick Signal
	// panics counts the loop's passes in a row that panicked (its passes
	// never overlap, so only the running pass touches it).
	panics int
}

// groupRun is one start-to-stop span of the loops.
type groupRun struct {
	ctx    context.Context
	cancel context.CancelFunc
	// started: the run's loops started (it waited for the previous run's
	// passes to end first); closed once that happened or the run was stopped.
	started     chan struct{}
	startedFlag bool
	dones       []<-chan struct{}
	done        <-chan struct{}
}

// window is one RunFor's wait: the loops it still waits for, by member.
type window struct {
	opened   time.Time
	deadline time.Time
	pending  map[*member]bool
	settled  chan struct{}
}

// Add registers a loop under a unique name. pass is a Loop pass: it returns
// how soon it wants the next one, zero for no wish. A loop added while the
// group runs starts at once. It panics on an empty name, a nil pass or a name
// already added.
func (g *Group) Add(name string, loop Loop, pass func(context.Context) time.Duration) {
	if name == "" || pass == nil {
		panic("wake.Group.Add: a loop needs a name and a pass")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, existing := range g.members {
		if existing.name == name {
			panic("wake.Group.Add: " + name + " is added twice")
		}
	}
	m := &member{name: name, loop: loop, pass: pass}
	g.members = append(g.members, m)
	for _, w := range g.windows {
		// A settled window stays settled: its RunFor is about to return, and
		// m's pass would close settled a second time.
		if !isClosed(w.settled) {
			w.pending[m] = true
		}
	}
	if g.run != nil && g.run.startedFlag {
		g.startLocked(g.run, m)
	}
}

// SetFault sets who hears a loop's pass that panicked (FFI-1, CAL-1): the
// pass ends there, the loop runs again after a back-off, and the process
// keeps running.
func (g *Group) SetFault(fault safego.Fault) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fault = fault
}

// Running reports whether the loops run (or are about to, once the previous
// run's passes end).
func (g *Group) Running() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.run != nil
}

// Start holds the group for the foreground: the loops run until Stop. A
// second Start is a no-op.
func (g *Group) Start() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.foreground = true
	g.ensureRunningLocked()
}

// Stop releases the foreground's hold. When no RunFor window holds the group
// either, the loops stop: no new pass starts, and the answer is closed once
// every running pass has ended. Otherwise, or when nothing ran, the answer is
// already closed. Stop never blocks.
func (g *Group) Stop() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.foreground = false
	return g.releaseLocked()
}

// StopWithin is Stop that waits up to budget for the running passes to end:
// ErrStopBudget if one has not (the suspend proceeds; that pass ends later).
func (g *Group) StopWithin(budget time.Duration) error {
	return waitDone(g.Stop(), budget)
}

// RunFor holds the group for one window (an iPhone BGTask, a push wake) and
// returns when the window's work is done: once every loop has had a pass that
// started inside the window and wanted no next pass before deadline, or at
// deadline, or when ctx ends, whichever is first. Then the window's hold ends,
// and if nothing else holds the group, its loops stop within StopBudget.
//
// A window opened while a window already runs the loops wakes every loop for a
// pass at once (no sooner than a pass already running ends): a loop idling on
// a long timer would otherwise leave the window waiting to its deadline
// (P6-j). While the foreground holds the group the loops already run, and
// RunFor returns nil at once. It answers ctx's error when ctx ended the window, and
// ErrStopBudget when a pass outlived the stop.
func (g *Group) RunFor(ctx context.Context, deadline time.Time) error {
	g.mu.Lock()
	if g.foreground {
		g.mu.Unlock()
		return nil
	}
	w := &window{opened: time.Now(), deadline: deadline, pending: map[*member]bool{}, settled: make(chan struct{})}
	for _, m := range g.members {
		w.pending[m] = true
	}
	if len(w.pending) == 0 {
		close(w.settled)
	}
	g.windows = append(g.windows, w)
	// Loops already started need a wake; a run that starts now (or once the
	// previous run's passes end) passes at once anyway.
	var kicks []*Signal
	if g.run != nil && g.run.startedFlag {
		for _, m := range g.members {
			kicks = append(kicks, &m.kick)
		}
	}
	g.ensureRunningLocked()
	g.mu.Unlock()
	for _, kick := range kicks {
		kick.Notify()
	}

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	var err error
	select {
	case <-w.settled:
	case <-timer.C:
	case <-ctx.Done():
		err = ctx.Err()
	}

	g.mu.Lock()
	for i, open := range g.windows {
		if open == w {
			g.windows = append(g.windows[:i], g.windows[i+1:]...)
			break
		}
	}
	done := g.releaseLocked()
	g.mu.Unlock()
	if stopErr := waitDone(done, StopBudget); err == nil {
		err = stopErr
	}
	return err
}

// ensureRunningLocked starts a run if none runs. The run's loops start once
// the previous run's passes have ended.
func (g *Group) ensureRunningLocked() {
	if g.run != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := &groupRun{ctx: ctx, cancel: cancel, started: make(chan struct{})}
	g.run = run
	previous := g.last
	begin := func() {
		if run.ctx.Err() == nil {
			run.startedFlag = true
			for _, m := range g.members {
				g.startLocked(run, m)
			}
		}
		close(run.started)
	}
	if previous == nil || isClosed(previous) {
		begin()
		return
	}
	go func() {
		<-previous
		g.mu.Lock()
		defer g.mu.Unlock()
		begin()
	}()
}

// startLocked starts m's loop in run.
func (g *Group) startLocked(run *groupRun, m *member) {
	pass := func(ctx context.Context) time.Duration {
		started := time.Now()
		g.mu.Lock()
		fault := g.fault
		g.mu.Unlock()
		again := m.guardedPass(safego.WithFault(ctx, fault), fault)
		g.passed(m, started, again)
		return again
	}
	run.dones = append(run.dones, m.loop.start(run.ctx, pass, &m.kick))
}

// guardedPass runs one pass of m; a panic ends just that pass (reported to
// fault), and the loop asks for its next pass after safego.Backoff, so a pass
// that panics every time (a hostile calendar event) never spins.
func (m *member) guardedPass(ctx context.Context, fault safego.Fault) (again time.Duration) {
	err := safego.Guard("wake: "+m.name, fault, func() error {
		again = m.pass(ctx)
		return nil
	})
	if err != nil {
		m.panics++
		return safego.Backoff(m.panics)
	}
	m.panics = 0
	return again
}

// passed settles m in every window it opened before and whose deadline its
// next wish falls after.
func (g *Group) passed(m *member, started time.Time, again time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	for _, w := range g.windows {
		if !w.pending[m] || started.Before(w.opened) {
			continue
		}
		if again > 0 && now.Add(again).Before(w.deadline) && (m.loop.Holds == nil || m.loop.Holds()) {
			continue
		}
		delete(w.pending, m)
		if len(w.pending) == 0 {
			close(w.settled)
		}
	}
}

// releaseLocked stops the run when no holder is left, and answers the
// stopped run's done (closed when there was nothing to stop).
func (g *Group) releaseLocked() <-chan struct{} {
	if g.foreground || len(g.windows) > 0 || g.run == nil {
		return closedChannel
	}
	run := g.run
	g.run = nil
	run.cancel()
	done := make(chan struct{})
	run.done = done
	g.last = done
	go func() {
		<-run.started
		g.mu.Lock()
		dones := append([]<-chan struct{}(nil), run.dones...)
		g.mu.Unlock()
		for _, d := range dones {
			<-d
		}
		close(done)
	}()
	return done
}

var closedChannel = func() <-chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func waitDone(done <-chan struct{}, budget time.Duration) error {
	if isClosed(done) {
		return nil
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return ErrStopBudget
	}
}
