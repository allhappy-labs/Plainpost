package wake

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGroupRunsItsLoopsOnlyWhileHeld(t *testing.T) {
	var g Group
	passes := newPassCounter()
	g.Add("calendar", Loop{Gap: time.Hour}, passes.pass)
	if g.Running() {
		t.Fatal("a group runs before Start")
	}
	passes.noPass(t, 50*time.Millisecond)

	g.Start()
	g.Start() // a second Start is a no-op
	passes.waitPass(t, time.Second)
	if !g.Running() {
		t.Fatal("a started group does not run")
	}
	if err := g.StopWithin(StopBudget); err != nil {
		t.Fatal(err)
	}
	if g.Running() {
		t.Fatal("a stopped group runs")
	}
	if got := passes.count(); got != 1 {
		t.Fatalf("passes = %d, want 1 (one at start, the gap is an hour)", got)
	}
	select {
	case <-g.Stop(): // nothing to stop: closed at once
	default:
		t.Fatal("Stop of a stopped group is not done at once")
	}
}

func TestGroupAddWhileRunningStartsTheLoop(t *testing.T) {
	var g Group
	g.Start()
	defer g.StopWithin(StopBudget)
	passes := newPassCounter()
	g.Add("jobs", Loop{Gap: time.Hour}, passes.pass)
	passes.waitPass(t, time.Second)
}

func TestGroupAddRefusesADuplicateOrEmptyLoop(t *testing.T) {
	var g Group
	g.Add("calendar", Loop{Gap: time.Hour}, func(context.Context) time.Duration { return 0 })
	for name, add := range map[string]func(){
		"duplicate": func() { g.Add("calendar", Loop{}, func(context.Context) time.Duration { return 0 }) },
		"no name":   func() { g.Add("", Loop{}, func(context.Context) time.Duration { return 0 }) },
		"no pass":   func() { g.Add("x", Loop{}, nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: Add did not panic", name)
				}
			}()
			add()
		}()
	}
}

// A stop waits for the running pass, and a restart begins only once the
// stopped run's passes ended, so a loop's passes never overlap.
func TestGroupRestartNeverOverlapsAStoppedPass(t *testing.T) {
	var g Group
	var running, overlaps, passes atomic.Int32
	release := make(chan struct{})
	entered := make(chan struct{}, 8)
	g.Add("slow", Loop{Gap: time.Hour}, func(ctx context.Context) time.Duration {
		if running.Add(1) > 1 {
			overlaps.Add(1)
		}
		passes.Add(1)
		entered <- struct{}{}
		if passes.Load() == 1 {
			<-release // the first pass ignores its context until released
		}
		running.Add(-1)
		return 0
	})
	g.Start()
	<-entered
	if err := g.StopWithin(20 * time.Millisecond); !errors.Is(err, ErrStopBudget) {
		t.Fatalf("StopWithin = %v, want ErrStopBudget while a pass runs", err)
	}
	g.Start()
	select {
	case <-entered:
		t.Fatal("the restarted loop passed while the stopped pass ran")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("the restarted loop never passed")
	}
	if err := g.StopWithin(StopBudget); err != nil {
		t.Fatal(err)
	}
	if overlaps.Load() != 0 {
		t.Fatalf("%d overlapping passes", overlaps.Load())
	}
}

// RunFor returns once every loop had a pass in the window that wants nothing
// before the deadline, and then stops the loops.
func TestGroupRunForReturnsWhenEveryLoopSettled(t *testing.T) {
	var g Group
	var calendarPasses atomic.Int32
	g.Add("calendar", Loop{Gap: 10 * time.Millisecond}, func(context.Context) time.Duration {
		if calendarPasses.Add(1) < 3 {
			return time.Millisecond // more work waiting
		}
		return 0
	})
	jobs := newPassCounter()
	g.Add("jobs", Loop{Wake: &Signal{}, Gap: time.Hour}, jobs.pass)

	start := time.Now()
	if err := g.RunFor(context.Background(), start.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("RunFor took %v, want it to return once settled", elapsed)
	}
	if got := calendarPasses.Load(); got < 3 {
		t.Fatalf("calendar passes = %d, want 3 (it asked again twice)", got)
	}
	if jobs.count() != 1 {
		t.Fatalf("jobs passes = %d, want 1", jobs.count())
	}
	if g.Running() {
		t.Fatal("the loops run after the window with no other holder")
	}
}

// A loop wanting its next pass beyond the deadline is settled; one that keeps
// asking holds the window to its deadline.
func TestGroupRunForEndsAtTheDeadline(t *testing.T) {
	var g Group
	g.Add("busy", Loop{Gap: time.Hour}, func(context.Context) time.Duration { return time.Millisecond })
	g.Add("later", Loop{Gap: time.Hour}, func(context.Context) time.Duration { return time.Hour })
	deadline := time.Now().Add(80 * time.Millisecond)
	if err := g.RunFor(context.Background(), deadline); err != nil {
		t.Fatal(err)
	}
	if now := time.Now(); now.Before(deadline.Add(-5*time.Millisecond)) || now.After(deadline.Add(time.Second)) {
		t.Fatalf("RunFor returned %v from its deadline, want at the deadline", now.Sub(deadline))
	}
	if g.Running() {
		t.Fatal("the loops run after the deadline")
	}
}

func TestGroupRunForEndsWithItsContext(t *testing.T) {
	var g Group
	g.Add("busy", Loop{Gap: time.Hour}, func(context.Context) time.Duration { return time.Millisecond })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := g.RunFor(ctx, time.Now().Add(time.Minute)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunFor = %v, want the context's error", err)
	}
	if g.Running() {
		t.Fatal("the loops run after the window")
	}
}

// The foreground and a window hold the group independently: the loops stop
// only when both let go.
func TestGroupHoldersOverlap(t *testing.T) {
	var g Group
	g.Add("busy", Loop{Gap: time.Hour}, func(context.Context) time.Duration { return time.Millisecond })

	// A window open when the foreground stops keeps the loops running.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = g.RunFor(context.Background(), time.Now().Add(150*time.Millisecond))
	}()
	waitFor(t, g.Running)
	g.Start()
	select {
	case <-g.Stop():
	default:
		t.Fatal("Stop with a window open is not done at once")
	}
	if !g.Running() {
		t.Fatal("Stop stopped the loops a window holds")
	}
	wg.Wait()
	if g.Running() {
		t.Fatal("the loops run after both holders let go")
	}

	// While the foreground holds the group, RunFor returns at once and
	// leaves the loops running.
	g.Start()
	if err := g.RunFor(context.Background(), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if !g.Running() {
		t.Fatal("RunFor in the foreground stopped the loops")
	}
	if err := g.StopWithin(StopBudget); err != nil {
		t.Fatal(err)
	}
}

func TestGroupRunForWithNoLoopsReturnsAtOnce(t *testing.T) {
	var g Group
	if err := g.RunFor(context.Background(), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if g.Running() {
		t.Fatal("an empty group runs after its window")
	}
}

// A window opened while another window runs the loops wakes them: a loop idling
// on a long timer gets a pass inside the new window, so the window settles
// instead of waiting to its deadline (P6-j).
func TestGroupRunForWindowOpenedWhileRunningWakesTheLoops(t *testing.T) {
	var g Group
	idle := newPassCounter()
	g.Add("idle", Loop{Gap: time.Hour}, idle.pass)
	release := make(chan struct{})
	var slowPasses atomic.Int32
	g.Add("slow", Loop{Gap: time.Hour}, func(context.Context) time.Duration {
		if slowPasses.Add(1) == 1 {
			<-release // holds the first window open
		}
		return 0
	})

	first := make(chan error, 1)
	go func() { first <- g.RunFor(context.Background(), time.Now().Add(10*time.Second)) }()
	idle.waitPass(t, time.Second)
	waitFor(t, func() bool { return slowPasses.Load() == 1 })

	second := make(chan error, 1)
	start := time.Now()
	go func() { second <- g.RunFor(context.Background(), start.Add(5*time.Second)) }()
	idle.waitPass(t, time.Second) // the kick: without it the idle loop waits an hour
	close(release)
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("the second window took %v, want it settled by the kicked passes", elapsed)
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if got := slowPasses.Load(); got != 2 {
		t.Fatalf("slow passes = %d, want 2 (the kick during its pass is kept)", got)
	}
	if g.Running() {
		t.Fatal("the loops run after both windows")
	}
}

// A loop whose wish waits on work elsewhere (Loop.Holds false) settles a RunFor window, though it asks again inside
// it; once it holds again, its wish keeps the window open.
func TestGroupRunForSettlesOnALoopThatDoesNotHold(t *testing.T) {
	var g Group
	var holds atomic.Bool
	g.Add("sendAndDone", Loop{Gap: time.Hour, Holds: holds.Load}, func(context.Context) time.Duration { return 20 * time.Millisecond })

	start := time.Now()
	if err := g.RunFor(context.Background(), start.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("RunFor took %v, want it to settle on a loop that doesn't hold", elapsed)
	}

	holds.Store(true)
	start = time.Now()
	if err := g.RunFor(context.Background(), start.Add(300*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Fatalf("RunFor returned after %v, want the holding loop to keep it to its deadline", elapsed)
	}
}
