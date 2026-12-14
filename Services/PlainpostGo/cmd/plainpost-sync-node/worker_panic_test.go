package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A backfill run that panics is a failure retried after the usual delay; after
// maxContentBackfillPanics in a row the backfill stops instead of looping, and
// the process goes on.
func TestRunContentBackfillStopsAfterRunsKeepPanicking(t *testing.T) {
	before := safego.Count(safego.ContentBackfill)
	runs, waits := 0, 0
	runContentBackfillLoop(context.Background(), func(context.Context) error {
		runs++
		var rows []contentseal.SkippedRow
		_ = rows[runs] // index out of range
		return nil
	}, func(context.Context, time.Duration) error { waits++; return nil }, nil)
	if runs != maxContentBackfillPanics || waits != maxContentBackfillPanics-1 {
		t.Fatalf("runs=%d waits=%d, want %d runs", runs, waits, maxContentBackfillPanics)
	}
	if got := safego.Count(safego.ContentBackfill) - before; got != uint64(maxContentBackfillPanics) {
		t.Fatalf("panics counted = %d", got)
	}
	// One panic, then a run that completes: the backfill finishes.
	runs = 0
	runContentBackfillLoop(context.Background(), func(context.Context) error {
		runs++
		if runs == 1 {
			panic("seal bug")
		}
		return nil
	}, func(context.Context, time.Duration) error { return nil }, nil)
	if runs != 2 {
		t.Fatalf("runs = %d, want the retry to complete", runs)
	}
}

type panickingDrainer struct{ calls chan struct{} }

func (d panickingDrainer) PublishEvents(context.Context, identity.AccountID) error {
	select {
	case d.calls <- struct{}{}:
	default:
	}
	var events map[string]*int
	return toError(*events["x"]) // nil dereference
}

func toError(int) error { return nil }

// A drain pass that panics is recovered: the drain goes on and stops with its context.
func TestEventDrainSurvivesAPanickingPass(t *testing.T) {
	before := safego.Count(safego.EventDrain)
	ctx, cancel := context.WithCancel(context.Background())
	drainer := panickingDrainer{calls: make(chan struct{}, 1)}
	done := startNotificationEventDrain(ctx, drainer, identity.AccountID{}, duework.Loop{Gap: time.Millisecond})
	select {
	case <-drainer.calls:
	case <-time.After(5 * time.Second):
		t.Fatal("the drain never passed")
	}
	deadline := time.Now().Add(5 * time.Second)
	for safego.Count(safego.EventDrain) == before && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if safego.Count(safego.EventDrain) == before {
		t.Fatal("the panic was not counted")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the drain did not stop")
	}
}

// /metrics carries the workers' panic counter, by worker, in both modes.
func TestNodeMetricsCarryWorkerPanics(t *testing.T) {
	text := string(nodeMetrics(func() []byte { return []byte("extra 1\n") })())
	if !strings.Contains(text, "extra 1\n") || !strings.Contains(text, `plainpost_node_worker_panics_total{worker="sync"} `) || !strings.Contains(text, `plainpost_node_worker_panics_total{worker="leaser"} `) {
		t.Fatalf("metrics = %s", text)
	}
}
