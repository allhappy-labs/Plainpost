package safego

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func indexPanic() error {
	var items []int
	return fmt.Errorf("%d", items[2])
}

func TestCallTurnsAPanicIntoAPanicError(t *testing.T) {
	before := Count(Actions)
	err := Call(Actions, indexPanic)
	var panicked *PanicError
	if !errors.As(err, &panicked) || !IsPanic(err) {
		t.Fatalf("Call = %v, want a *PanicError", err)
	}
	if panicked.Worker != Actions || panicked.Class != "runtime_error" || !strings.Contains(panicked.Error(), "index out of range") {
		t.Fatalf("panic = %#v (%v)", panicked, panicked)
	}
	if !strings.Contains(panicked.Site, "safego.indexPanic") || !strings.Contains(panicked.Site, "safego/safego_test.go:") {
		t.Fatalf("site = %q, want the panicking function and its file", panicked.Site)
	}
	if Count(Actions)-before != 1 {
		t.Fatalf("count = %d", Count(Actions)-before)
	}
	if err := Call(Actions, func() error { return errors.New("plain") }); IsPanic(err) || err.Error() != "plain" {
		t.Fatalf("Call(no panic) = %v", err)
	}
}

// A panic's text other than a runtime error's (which may carry mail data) is left out:
// only its type is kept.
func TestPanicErrorKeepsOnlyTheTypeOfOtherValues(t *testing.T) {
	err := Call(Rules, func() error { panic("secret subject line") })
	if strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "string") {
		t.Fatalf("error = %q", err)
	}
	err = Call(Rules, func() error { panic(errors.New("secret body")) })
	var panicked *PanicError
	if !errors.As(err, &panicked) || panicked.Class != "error" || strings.Contains(err.Error(), "secret") {
		t.Fatalf("error = %q", err)
	}
}

func TestCatchWithoutAnErrorOnlyCounts(t *testing.T) {
	before := Count(Recovery)
	func() {
		defer Catch(Recovery, nil)
		panic("x")
	}()
	if Count(Recovery)-before != 1 {
		t.Fatal("not counted")
	}
}

// A pass that panics is recovered; the passes during its backoff do nothing and ask for a
// pass when it ends; the backoff doubles while passes keep panicking, and a pass that
// returns clears it.
func TestPassBacksOffAfterAPanic(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	var runs atomic.Int32
	failing := true
	pass := pacedPass(Lifecycle, func(context.Context) time.Duration {
		runs.Add(1)
		if failing {
			panic("pass bug")
		}
		return 0
	}, clock)
	if again := pass(context.Background()); again != firstBackoff || runs.Load() != 1 {
		t.Fatalf("first panic: again=%s runs=%d", again, runs.Load())
	}
	now = now.Add(time.Second)
	if again := pass(context.Background()); again != firstBackoff-time.Second || runs.Load() != 1 {
		t.Fatalf("during the backoff: again=%s runs=%d", again, runs.Load())
	}
	now = now.Add(firstBackoff)
	if again := pass(context.Background()); again != 2*firstBackoff || runs.Load() != 2 {
		t.Fatalf("second panic: again=%s runs=%d", again, runs.Load())
	}
	failing = false
	now = now.Add(2 * firstBackoff)
	if again := pass(context.Background()); again != 0 || runs.Load() != 3 {
		t.Fatalf("recovered: again=%s runs=%d", again, runs.Load())
	}
	failing = true
	if again := pass(context.Background()); again != firstBackoff {
		t.Fatalf("after a pass that returned, the streak starts over: again=%s", again)
	}
}

func TestBackoffIsCapped(t *testing.T) {
	if got := backoff(100, firstBackoff, maxBackoff); got != maxBackoff {
		t.Fatalf("backoff = %s", got)
	}
}

// Restart runs fn again after a panic until it returns, and stops with its context.
func TestRestartRunsALoopAgainAfterAPanic(t *testing.T) {
	var runs atomic.Int32
	restart(context.Background(), Leaser, func(context.Context) {
		if runs.Add(1) < 3 {
			panic("round bug")
		}
	}, time.Millisecond, 10*time.Millisecond)
	if runs.Load() != 3 {
		t.Fatalf("runs = %d, want 3", runs.Load())
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		restart(ctx, Leaser, func(context.Context) { panic("always") }, time.Millisecond, 10*time.Millisecond)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Restart did not stop with its context")
	}
}

// runtime.Goexit (t.FailNow in a test) is not a panic: Restart ends, nothing is counted.
func TestRestartEndsOnGoexit(t *testing.T) {
	before := Count(Dispatcher)
	done := make(chan struct{})
	go func() {
		defer close(done)
		Restart(context.Background(), Dispatcher, func(context.Context) { runtime.Goexit() })
	}()
	<-done
	if Count(Dispatcher) != before {
		t.Fatal("Goexit was counted as a panic")
	}
}

func TestStrikesParkAnItemAfterTheLimit(t *testing.T) {
	var strikes Strikes[string]
	panicked := Call(Actions, func() error { panic("x") })
	for i := 1; i < DefaultStrikes; i++ {
		if strikes.Record("a", panicked) {
			t.Fatalf("strike %d already out", i)
		}
	}
	if !strikes.Record("a", panicked) || !strikes.Out("a") || strikes.Out("b") {
		t.Fatal("not out after the limit")
	}
	if strikes.Record("a", errors.New("plain")) || strikes.Out("a") {
		t.Fatal("a run without a panic did not clear it")
	}
}

func TestMetricsListEveryWorkerTenantFree(t *testing.T) {
	_ = Call(EventDrain, func() error { panic("x") })
	text := string(Metrics())
	for _, worker := range workers {
		if !strings.Contains(text, fmt.Sprintf("plainpost_node_worker_panics_total{worker=%q} ", worker)) {
			t.Fatalf("metrics miss %s:\n%s", worker, text)
		}
	}
	if !strings.Contains(text, "# TYPE plainpost_node_worker_panics_total counter\n") {
		t.Fatalf("metrics = %s", text)
	}
	if want := fmt.Sprintf("plainpost_node_worker_panics_total{worker=%q} %d\n", EventDrain, Count(EventDrain)); !strings.Contains(text, want) {
		t.Fatalf("metrics miss %q:\n%s", want, text)
	}
}
