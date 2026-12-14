package wake

import (
	"context"
	"sync"
	"testing"
	"time"
)

// A released listener hears nothing more, and a stale release leaves its
// successor in place.
func TestSignalReleaseKeepsALaterListener(t *testing.T) {
	var signal Signal
	first, second := 0, 0
	releaseFirst := signal.Listen(func() { first++ })
	signal.Notify()
	releaseSecond := signal.Listen(func() { second++ })
	releaseFirst()
	signal.Notify()
	releaseSecond()
	signal.Notify()
	if first != 1 || second != 1 {
		t.Fatalf("first %d, second %d, want 1 and 1", first, second)
	}
	var none *Signal
	none.Notify()
	none.Listen(func() {})()
}

// passCounter counts passes and reports each on passed.
type passCounter struct {
	mu     sync.Mutex
	starts []time.Time
	passed chan struct{}
	again  time.Duration
}

func newPassCounter() *passCounter { return &passCounter{passed: make(chan struct{}, 64)} }

func (p *passCounter) pass(context.Context) time.Duration {
	p.mu.Lock()
	p.starts = append(p.starts, time.Now())
	again := p.again
	p.mu.Unlock()
	p.passed <- struct{}{}
	return again
}

func (p *passCounter) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.starts)
}

func (p *passCounter) waitPass(t *testing.T, within time.Duration) {
	t.Helper()
	select {
	case <-p.passed:
	case <-time.After(within):
		t.Fatalf("no pass within %s", within)
	}
}

func (p *passCounter) noPass(t *testing.T, for_ time.Duration) {
	t.Helper()
	select {
	case <-p.passed:
		t.Fatalf("an unexpected pass within %s", for_)
	case <-time.After(for_):
	}
}

func runLoop(t *testing.T, loop Loop, pass func(context.Context) time.Duration) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		loop.Run(ctx, pass)
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Loop.Run did not return after cancel")
		}
	}
}

// Without a wake signal the loop ticks at its gap (single mode).
func TestLoopWithoutWakeTicksAtItsGap(t *testing.T) {
	p := newPassCounter()
	stop := runLoop(t, Loop{Gap: 20 * time.Millisecond}, p.pass)
	defer stop()
	for range 3 {
		p.waitPass(t, 2*time.Second)
	}
}

// With a wake signal the loop passes at start, then only on a wake (no
// sooner than the gap) or at the safety interval.
func TestLoopWithWakePassesOnlyWhenWoken(t *testing.T) {
	wake := &Signal{}
	p := newPassCounter()
	stop := runLoop(t, Loop{Wake: wake, Gap: 50 * time.Millisecond, Safety: time.Hour}, p.pass)
	defer stop()
	p.waitPass(t, 2*time.Second)
	p.noPass(t, 150*time.Millisecond)
	wake.Notify()
	p.waitPass(t, 2*time.Second)
	// A wake right after a pass waits out the gap.
	wake.Notify()
	p.noPass(t, 25*time.Millisecond)
	p.waitPass(t, 2*time.Second)
	p.mu.Lock()
	gap := p.starts[2].Sub(p.starts[1])
	p.mu.Unlock()
	if gap < 50*time.Millisecond {
		t.Fatalf("passes %s apart, want at least the 50ms gap", gap)
	}
	// Nothing more runs without a wake.
	p.noPass(t, 100*time.Millisecond)
	if n := p.count(); n != 3 {
		t.Fatalf("%d passes, want 3", n)
	}
}

// The safety interval passes without any wake.
func TestLoopSafetyPassesWithoutAWake(t *testing.T) {
	p := newPassCounter()
	stop := runLoop(t, Loop{Wake: &Signal{}, Gap: time.Millisecond, Safety: 40 * time.Millisecond}, p.pass)
	defer stop()
	p.waitPass(t, 2*time.Second)
	p.waitPass(t, 2*time.Second)
}

// A pass that asks for another gets it after that delay, without a wake.
func TestLoopPassAskingAgainRunsWithoutAWake(t *testing.T) {
	p := newPassCounter()
	p.again = 10 * time.Millisecond
	stop := runLoop(t, Loop{Wake: &Signal{}, Gap: time.Hour, Safety: time.Hour}, p.pass)
	defer stop()
	p.waitPass(t, 2*time.Second)
	p.waitPass(t, 2*time.Second)
	p.mu.Lock()
	p.again = 0
	p.mu.Unlock()
	p.waitPass(t, 2*time.Second)
	p.noPass(t, 100*time.Millisecond)
}

func TestJitterStaysWithinAQuarter(t *testing.T) {
	for range 1000 {
		got := Jitter(time.Minute)
		if got < 45*time.Second || got > 75*time.Second {
			t.Fatalf("Jitter(1m) = %s", got)
		}
	}
	if Jitter(0) != 0 {
		t.Fatal("Jitter(0) != 0")
	}
}

// A nudge (a write in this process) passes at once, inside the gap a
// dispatcher wake waits out, and the loop then waits for a wake again.
func TestLoopNudgePassesAtOnceInsideTheGap(t *testing.T) {
	wake, nudge := &Signal{}, &Signal{}
	p := newPassCounter()
	stop := runLoop(t, Loop{Wake: wake, Nudge: nudge, Gap: time.Hour, Safety: time.Hour}, p.pass)
	defer stop()
	p.waitPass(t, 2*time.Second)
	wake.Notify()
	p.noPass(t, 50*time.Millisecond)
	nudge.Notify()
	p.waitPass(t, 2*time.Second)
	p.noPass(t, 50*time.Millisecond)
	if n := p.count(); n != 2 {
		t.Fatalf("%d passes, want 2", n)
	}
}
