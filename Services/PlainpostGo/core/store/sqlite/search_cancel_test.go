//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"
)

// P5-S1's cancellation gate (plan decision 3): a cancelled Search over 100k messages stops within 50 ms, wherever the
// cancel lands, including the window mattn loses (a cancel within about 100 µs of a statement's first step: SQLite
// clears an interrupt when a statement starts on a connection with nothing else running, P5-r0a as built). The
// engine keeps a guard statement running on the search's connection (search_run.go), so the interrupt is never
// cleared.
//
// On a machine running several times more threads than it has cores, any cancel waits for the interrupted thread to
// get a CPU again, a few tens of milliseconds at worst; that delay doesn't repeat. A slow stop that was the search
// itself would: a lost interrupt, or one SQLite step the interrupt can't cut. So a cancel slower than the bound is
// measured again at the same point of the same search, and only a stop that stays slow fails.

const cancelBound = 50 * time.Millisecond

func TestCancelledSearchOver100kStopsWithin50ms(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 100k messages")
	}
	_, reader := seedSyntheticSearchStore(t, 100_000)
	stops, slowest := cancelProbe(t, reader, cancelProbeWorkloads(t, reader))
	t.Logf("%d cancels stopped a running search; the slowest %v after its cancel (first tries)", stops, slowest)
}

type cancelWorkload struct {
	request SearchRequest
	alone   time.Duration
}

// cancelProbeWorkloads are the searches the gate cancels, each with how long it takes alone.
func cancelProbeWorkloads(t *testing.T, reader *DB) []cancelWorkload {
	t.Helper()
	var workloads []cancelWorkload
	for _, request := range []SearchRequest{
		timingRequest("project", SearchConversations, 50),
		timingRequest("from:sender017@example.com project", SearchMessages, 50),
		// Plain message searches finish in 30–65 ms on a quiet machine, too fast to tell a lost interrupt from a
		// finished search, so the second messages-shaped probe is fielded and grouped.
		timingRequest("from:sender017@example.com project", SearchConversations, 100),
		timingRequest("is:read", SearchConversations, 100),
	} {
		start := time.Now()
		if _, err := reader.Search(context.Background(), request); err != nil {
			t.Fatalf("%q alone: %v", request.Query, err)
		}
		alone := time.Since(start)
		// A lost interrupt lets the search run to its end, so it stops about `alone` after an early cancel. Above
		// 1.5× the bound, that overshoots the bound by at least half of it every time, which the retries don't excuse.
		// A search that fast is left out, not failed: since the ranking carries narrow rows (ST-2) a plain word
		// over 100k messages finishes in about the bound. The gate needs searches slow enough to cancel, and
		// fails only when too few are left to probe.
		if alone < 3*cancelBound/2 {
			t.Logf("%q (%s) took %v alone: too fast to show a cancel, left out", request.Query, request.Mode, alone)
			continue
		}
		t.Logf("%q (%s) alone: %v", request.Query, request.Mode, alone)
		workloads = append(workloads, cancelWorkload{request: request, alone: alone})
	}
	if len(workloads) < 2 {
		t.Fatalf("only %d of the searches are slow enough to show a cancel: the gate needs heavier ones", len(workloads))
	}
	return workloads
}

// cancelProbe cancels each workload 30 times in its first 290 µs (the window mattn loses) and 15 times spread over
// its whole run, and fails on a stop slower than the bound that is slow again on each of three more tries at the
// same point.
func cancelProbe(t *testing.T, reader *DB, workloads []cancelWorkload) (stops int, slowest time.Duration) {
	t.Helper()
	type point struct {
		workload cancelWorkload
		delay    time.Duration
	}
	var points []point
	for i := range 120 {
		points = append(points, point{workloads[i%len(workloads)], time.Duration(i/len(workloads)) * 10 * time.Microsecond})
	}
	for _, w := range workloads {
		for i := range 15 {
			points = append(points, point{w, w.alone * time.Duration(i) / 15})
		}
	}
	for _, p := range points {
		took, stopped := cancelOnce(t, reader, p.workload.request, p.delay)
		if !stopped {
			continue
		}
		stops++
		slowest = max(slowest, took)
		if took <= cancelBound {
			continue
		}
		best := took
		for range 3 {
			if again, stopped := cancelOnce(t, reader, p.workload.request, p.delay); stopped {
				best = min(best, again)
			}
		}
		if best > cancelBound {
			t.Errorf("a cancel %v into %q (%s, %v alone) stops %v later every time, want ≤ %v", p.delay,
				p.workload.request.Query, p.workload.request.Mode, p.workload.alone, best, cancelBound)
		} else {
			t.Logf("a cancel %v into %q (%s) took %v once, %v at best on retries", p.delay,
				p.workload.request.Query, p.workload.request.Mode, took, best)
		}
	}
	if stops < len(points)/2 {
		t.Fatalf("only %d of %d searches were still running at their cancel", stops, len(points))
	}
	return stops, slowest
}

// cancelOnce starts request, cancels it after delay, and returns how long after the cancel it stopped (stopped is
// false when it finished first).
func cancelOnce(t *testing.T, reader *DB, request SearchRequest, delay time.Duration) (time.Duration, bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := reader.Search(ctx, request)
		done <- err
	}()
	spin(delay)
	cancelled := time.Now()
	cancel()
	err := <-done
	took := time.Since(cancelled)
	if err == nil {
		return 0, false
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancel %v into %q: %v, want context.Canceled", delay, request.Query, err)
	}
	return took, true
}

// spin waits d precisely (a sleep's resolution is coarser than the window under test).
func spin(d time.Duration) {
	if d <= 0 {
		return
	}
	end := time.Now().Add(d)
	for time.Now().Before(end) {
	}
}
