package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type fakeHookRetries struct {
	mu     sync.Mutex
	passes int
	next   []time.Time
	err    error
}

func (f *fakeHookRetries) RetryIngestHooks(context.Context, identity.AccountID, time.Time) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.passes++
	var next time.Time
	if len(f.next) > 0 {
		next, f.next = f.next[0], f.next[1:]
	}
	return next, f.err
}

func (f *fakeHookRetries) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.passes
}

// NS-6: the next pass is when the earliest retry is due, never sooner than a
// second, the gap after a failed pass, and none while no retry waits.
func TestIngestHookRetryAgainFollowsTheEarliestRetry(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name   string
		next   time.Time
		failed bool
		want   time.Duration
	}{
		{"none waits", time.Time{}, false, 0},
		{"due in eight minutes", now.Add(8 * time.Minute), false, 8 * time.Minute},
		{"due now", now, false, time.Second},
		{"overdue (more than a batch)", now.Add(-time.Minute), false, time.Second},
		{"failed pass", now, true, ingestHookRetryEvery},
		{"failed pass, later retry", now.Add(time.Hour), true, time.Hour},
	} {
		if got := ingestHookRetryAgain(c.next, now, c.failed); got != c.want {
			t.Errorf("%s: again=%v, want %v", c.name, got, c.want)
		}
	}
}

// In multi mode the worker passes at start, then sleeps (no retry waits)
// until the page that recorded a retry wakes its kind: it no longer waits for
// the rules worker's next wake or safety pass.
func TestIngestHookRetriesWakeOnTheirOwnKind(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wakes := duework.NewWakes()
	repository := &fakeHookRetries{}
	loop := duework.Loop{Wake: wakes.Signal(duework.IngestHookRetries), Gap: 10 * time.Millisecond}
	done := startIngestHookRetries(ctx, repository, identity.AccountID{}, loop, nil, time.Now)
	waitForHookRetries(t, func() bool { return repository.count() == 1 })
	// Another kind's wake does not run it.
	wakes.Wake(duework.Rules)
	time.Sleep(100 * time.Millisecond)
	if repository.count() != 1 {
		t.Fatalf("passes=%d after a rules wake", repository.count())
	}
	// Its own wake does.
	wakes.Wake(duework.IngestHookRetries)
	waitForHookRetries(t, func() bool { return repository.count() == 2 })
	cancel()
	<-done
}

// A paused tenant's retries wait: no retry runs, and the worker looks again
// after the gap only while a retry was known to wait.
func TestIngestHookRetriesWaitWhilePaused(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repository := &fakeHookRetries{}
	var checks int
	var mu sync.Mutex
	paused := func(context.Context) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		checks++
		return false, nil
	}
	loop := duework.Loop{Wake: duework.NewWakes().Signal(duework.IngestHookRetries), Gap: 10 * time.Millisecond}
	done := startIngestHookRetries(ctx, repository, identity.AccountID{}, loop, paused, time.Now)
	waitForHookRetries(t, func() bool { mu.Lock(); defer mu.Unlock(); return checks == 1 })
	if repository.count() != 0 {
		t.Fatal("a paused tenant's hook retries ran")
	}
	cancel()
	<-done
}

// A failed read keeps the retries: the worker comes back after
// ingestHookRetryEvery, not at once (the loop's gap here is 10 ms).
func TestIngestHookRetryFailureDoesNotSpin(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repository := &fakeHookRetries{err: errors.New("database unavailable"), next: []time.Time{time.Now()}}
	loop := duework.Loop{Wake: duework.NewWakes().Signal(duework.IngestHookRetries), Gap: 10 * time.Millisecond}
	done := startIngestHookRetries(ctx, repository, identity.AccountID{}, loop, nil, time.Now)
	waitForHookRetries(t, func() bool { return repository.count() == 1 })
	time.Sleep(100 * time.Millisecond)
	if repository.count() != 1 {
		t.Fatalf("passes=%d: a failed pass ran again within the gap", repository.count())
	}
	cancel()
	<-done
}

func waitForHookRetries(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
