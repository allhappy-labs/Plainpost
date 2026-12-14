package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

type scriptedKeyFiller struct {
	answers []func() (int, bool, error)
	calls   int
}

func (f *scriptedKeyFiller) FillConversationKeys(context.Context, int) (int, bool, error) {
	answer := f.answers[f.calls]
	f.calls++
	return answer()
}

// The backfill fills batch after batch until one says done, waits a minute after a failed batch and tries it
// again, and stops for good after three panics in a row.
func TestConversationKeyBackfillRunsUntilDoneAndRetriesFailures(t *testing.T) {
	var slept []time.Duration
	sleep := func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	batch := func(filled int, done bool) func() (int, bool, error) {
		return func() (int, bool, error) { return filled, done, nil }
	}
	failed := func() (int, bool, error) { return 0, false, errors.New("database unreachable") }
	filler := &scriptedKeyFiller{answers: []func() (int, bool, error){batch(500, false), failed, batch(500, false), batch(3, true)}}
	runConversationKeyBackfill(context.Background(), filler, sleep)
	if filler.calls != 4 {
		t.Fatalf("%d batches, want 4", filler.calls)
	}
	want := []time.Duration{conversationKeyBackfillPause, conversationKeyBackfillRetryDelay, conversationKeyBackfillPause}
	if len(slept) != len(want) || slept[0] != want[0] || slept[1] != want[1] || slept[2] != want[2] {
		t.Fatalf("waits %v, want %v", slept, want)
	}

	panicking := func() (int, bool, error) { panic("poison row") }
	filler = &scriptedKeyFiller{answers: []func() (int, bool, error){panicking, panicking, panicking, batch(0, true)}}
	runConversationKeyBackfill(context.Background(), filler, sleep)
	if filler.calls != maxConversationKeyBackfillPanics {
		t.Fatalf("%d batches after panics, want %d", filler.calls, maxConversationKeyBackfillPanics)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	filler = &scriptedKeyFiller{}
	runConversationKeyBackfill(ctx, filler, sleep)
	if filler.calls != 0 {
		t.Fatalf("a cancelled backfill ran %d batches", filler.calls)
	}
	if done := startConversationKeyBackfill(ctx, nil); done == nil {
		t.Fatal("no done channel without a repository")
	} else {
		<-done
	}
}
