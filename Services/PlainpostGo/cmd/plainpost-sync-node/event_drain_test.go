package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The event drain runs every 2 s; a failure that goes on is logged once, then at most every
// eventDrainLogEvery with the passes that failed meanwhile, and starts over after a recovery.
func TestEventDrainLogIsRateLimited(t *testing.T) {
	log := eventDrainLog{every: 5 * time.Minute}
	start := time.Date(2026, 10, 17, 9, 0, 0, 0, time.UTC)
	if logged, failed := log.failed(start); !logged || failed != 1 {
		t.Fatalf("first failure: logged=%t failed=%d", logged, failed)
	}
	at, logs := start, 0
	for pass := 0; pass < 149; pass++ { // ~5 min of failed passes, 2 s apart
		at = at.Add(2 * time.Second)
		if logged, _ := log.failed(at); logged {
			logs++
		}
	}
	if logs != 0 {
		t.Fatalf("logged %d times within 5 min of the first warning", logs)
	}
	if logged, failed := log.failed(start.Add(5 * time.Minute)); !logged || failed != 150 {
		t.Fatalf("after 5 min: logged=%t failed=%d; want the 150 passes since the warning", logged, failed)
	}
	if !log.recovered() {
		t.Fatal("a working pass after failures is a recovery")
	}
	if log.recovered() {
		t.Fatal("a second working pass is not")
	}
	if logged, failed := log.failed(start.Add(5*time.Minute + 2*time.Second)); !logged || failed != 1 {
		t.Fatalf("a new failure after the recovery: logged=%t failed=%d", logged, failed)
	}
}

type countingDrainer struct{ calls chan struct{} }

func (d countingDrainer) PublishEvents(context.Context, identity.AccountID) error {
	select {
	case d.calls <- struct{}{}:
	default: // the test has seen enough
	}
	return errors.New("central unreachable")
}

// The drain keeps relaying on its tick through failures and stops with its context.
func TestDrainNotificationEventsRetriesUntilTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	drainer := countingDrainer{calls: make(chan struct{}, 16)}
	done := startNotificationEventDrain(ctx, drainer, identity.AccountID{}, duework.Loop{Gap: time.Millisecond})
	for range 3 {
		select {
		case <-drainer.calls:
		case <-time.After(5 * time.Second):
			t.Fatal("the drain stopped after a failure")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the drain didn't stop with its context")
	}
}
