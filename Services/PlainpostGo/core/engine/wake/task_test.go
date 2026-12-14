package wake

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A DueBy during a pass is kept: the pass that follows runs as soon as the
// running one returns, so no request is lost.
func TestTaskKeepsADueByDuringAPass(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	var passes atomic.Int32
	task := StartTask(ctx, func(context.Context) time.Time {
		if passes.Add(1) == 1 {
			close(entered)
			<-release
		}
		return time.Time{}
	})
	<-entered
	task.Wake()
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for passes.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := passes.Load(); got != 2 {
		t.Fatalf("%d passes, want 2", got)
	}
	time.Sleep(50 * time.Millisecond)
	if got := passes.Load(); got != 2 {
		t.Fatalf("%d passes without a request, want 2", got)
	}
}

// A pass's own time and an earlier DueBy: the earlier wins, and a later
// DueBy never postpones the timer.
func TestTaskRunsAtTheEarliestTime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	passed := make(chan time.Time, 8)
	task := StartTask(ctx, func(context.Context) time.Time {
		passed <- time.Now()
		return time.Now().Add(time.Hour)
	})
	<-passed
	start := time.Now()
	task.DueBy(start.Add(30 * time.Millisecond))
	task.DueBy(start.Add(time.Minute))
	select {
	case at := <-passed:
		if at.Sub(start) < 30*time.Millisecond {
			t.Fatalf("pass after %s, want at least 30ms", at.Sub(start))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no pass at the requested time")
	}
}

// Passes never overlap, however many wakes race them.
func TestTaskPassesNeverOverlap(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var inside, overlaps, passes atomic.Int32
	task := StartTask(ctx, func(context.Context) time.Time {
		if inside.Add(1) > 1 {
			overlaps.Add(1)
		}
		passes.Add(1)
		time.Sleep(100 * time.Microsecond)
		inside.Add(-1)
		return time.Time{}
	})
	var wakers sync.WaitGroup
	for range 8 {
		wakers.Add(1)
		go func() {
			defer wakers.Done()
			for range 200 {
				task.Wake()
			}
		}()
	}
	wakers.Wait()
	// The wakes can all land during the first pass and fold into one kept wake: wait for the
	// pass it runs before stopping, or a prompt cancel would end the task first.
	deadline := time.Now().Add(2 * time.Second)
	for passes.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-task.Done()
	if overlaps.Load() != 0 {
		t.Fatalf("%d overlapping passes", overlaps.Load())
	}
	if passes.Load() < 2 {
		t.Fatalf("%d passes, want the wakes to run more", passes.Load())
	}
}

// Done waits for a running pass; a stopped task runs nothing more.
func TestTaskDoneWaitsForTheRunningPass(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	entered, release := make(chan struct{}), make(chan struct{})
	var passes atomic.Int32
	task := StartTask(ctx, func(context.Context) time.Time {
		if passes.Add(1) == 1 {
			close(entered)
			<-release
		}
		return time.Now()
	})
	<-entered
	cancel()
	select {
	case <-task.Done():
		t.Fatal("done while a pass runs")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case <-task.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("not done after the pass returned")
	}
	task.Wake()
	time.Sleep(20 * time.Millisecond)
	if got := passes.Load(); got != 1 {
		t.Fatalf("%d passes, want 1", got)
	}
}

// A task whose context already ended runs nothing and is done.
func TestTaskWithEndedContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	task := StartTask(ctx, func(context.Context) time.Time {
		t.Error("pass ran")
		return time.Time{}
	})
	<-task.Done()
}

// Idle loops park no goroutine, and stopping them leaves none behind.
func TestIdleLoopsHoldNoGoroutine(t *testing.T) {
	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	const loops = 200
	var passes atomic.Int32
	dones := make([]<-chan struct{}, 0, 2*loops)
	signals := make([]*Signal, loops)
	for i := range loops {
		signals[i] = &Signal{}
		dones = append(dones,
			Loop{Wake: signals[i], Gap: time.Millisecond, Safety: time.Hour}.Start(ctx, func(context.Context) time.Duration { passes.Add(1); return 0 }),
			Loop{Gap: time.Hour}.Start(ctx, func(context.Context) time.Duration { passes.Add(1); return 0 }))
	}
	waitFor(t, func() bool { return passes.Load() == 2*loops })
	waitFor(t, func() bool { return runtime.NumGoroutine() <= before+2 })
	for _, signal := range signals {
		signal.Notify()
	}
	waitFor(t, func() bool { return passes.Load() == 3*loops })
	cancel()
	for _, done := range dones {
		<-done
	}
	waitFor(t, func() bool { return runtime.NumGoroutine() <= before+2 })
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in 5s")
		}
		time.Sleep(time.Millisecond)
	}
}

// StartAt holds the first pass until its time; a DueBy before then moves it.
func TestTaskStartAtWaitsForItsTime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	passed := make(chan struct{}, 4)
	task := NewTask(ctx, func(context.Context) time.Time {
		passed <- struct{}{}
		return time.Time{}
	})
	task.StartAt(time.Now().Add(time.Hour))
	select {
	case <-passed:
		t.Fatal("a pass ran before its time")
	case <-time.After(30 * time.Millisecond):
	}
	task.Wake()
	select {
	case <-passed:
	case <-time.After(2 * time.Second):
		t.Fatal("a wake did not move the first pass")
	}
	cancel()
	<-task.Done()
}
