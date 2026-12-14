package lifecyclework

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type counters struct{ returned, settled atomic.Int32 }

func (c *counters) worker(active func(context.Context) (bool, error)) *Worker {
	return &Worker{
		Active: active,
		Return: func(context.Context) (int, error) { c.returned.Add(1); return 1, nil },
		Settle: func(context.Context) error { c.settled.Add(1); return nil },
		Every:  5 * time.Millisecond,
	}
}

func always(value bool) func(context.Context) (bool, error) {
	return func(context.Context) (bool, error) { return value, nil }
}

func runFor(t *testing.T, w *Worker, wait time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := w.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run = %v", err)
	}
}

func TestWorkerDoesNothingWhileActive(t *testing.T) {
	var c counters
	runFor(t, c.worker(always(true)), 40*time.Millisecond)
	if c.returned.Load() != 0 {
		t.Fatalf("returned %d times while active", c.returned.Load())
	}
	if c.settled.Load() == 0 {
		t.Fatal("a resumed tenant's failure notices are settled while active")
	}
}

func TestWorkerRunsWhenPaused(t *testing.T) {
	var c counters
	runFor(t, c.worker(always(false)), 40*time.Millisecond)
	if c.returned.Load() < 2 {
		t.Fatalf("returned %d times: it runs at start, so a takeover continues, and on each tick", c.returned.Load())
	}
}

func TestWorkerReturnsAtOnceInSingleMode(t *testing.T) {
	var c counters
	w := c.worker(nil)
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.returned.Load() != 0 || c.settled.Load() != 0 {
		t.Fatal("single mode did work")
	}
}

func TestWorkerSurvivesAReturnError(t *testing.T) {
	var calls atomic.Int32
	w := &Worker{Active: always(false), Every: 5 * time.Millisecond,
		Return: func(context.Context) (int, error) { calls.Add(1); return 0, errors.New("provider down") }}
	runFor(t, w, 40*time.Millisecond)
	if calls.Load() < 2 {
		t.Fatalf("a failed return ended the worker after %d calls", calls.Load())
	}
}

func TestWorkerDoesNoPauseWorkWhenLifecycleCannotBeRead(t *testing.T) {
	var c counters
	runFor(t, c.worker(func(context.Context) (bool, error) { return false, errors.New("directory down") }), 30*time.Millisecond)
	if c.returned.Load() != 0 {
		t.Fatal("returned without knowing the lifecycle")
	}
}
