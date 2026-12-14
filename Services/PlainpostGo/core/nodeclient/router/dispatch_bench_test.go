package router_test

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
)

// BenchmarkDispatch is phase 6's N2 (plan, "Performance gates"): one intent journaled and dispatched to its route,
// p50/p95 over PLAINPOST_N2_SAMPLES (default 200) changes per run. `node`: markRead → journal → the fake Node
// accepted (nodetest over loopback HTTPS, custody signing in process). `fallback`: the same account in fallback, the
// router's own cost over the scripted Direct route (the P6-0 baseline's RecordingDirectMailDispatcher gap: no IMAP).
// Each sample's message is seeded (linked, outside the timing) so no change waits on an earlier one.
func BenchmarkDispatch(b *testing.B) {
	samples := 200
	if value := os.Getenv("PLAINPOST_N2_SAMPLES"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed <= 0 {
			b.Fatalf("PLAINPOST_N2_SAMPLES=%q", value)
		}
		samples = parsed
	}
	for _, mode := range []string{"node", "fallback"} {
		b.Run(mode, func(b *testing.B) {
			for range b.N {
				b.StopTimer()
				// Seeded in node mode (the mirror links only there), then flipped to the mode measured.
				w := newWorld(b, worldSetup{Accounts: []string{"node"}})
				ids := make([]string, samples)
				for i := range ids {
					ids[i] = w.seed(fmt.Sprintf("n2-%d", i), 0, true)
				}
				w.mustFlip(0, mode)
				durations := make([]time.Duration, 0, samples)
				b.StartTimer()
				for _, id := range ids {
					start := time.Now()
					d, err := w.router.PerformIntent(w.ctx, markRead, id, nil, "")
					elapsed := time.Since(start)
					if err != nil || d.Outcome != router.OutcomeConfirmed {
						b.Fatalf("%s dispatch: %+v %v", mode, d, err)
					}
					durations = append(durations, elapsed)
				}
				b.StopTimer()
				sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
				p := func(q float64) float64 {
					return float64(durations[int(q*float64(len(durations)-1))].Microseconds()) / 1000
				}
				b.ReportMetric(p(0.50), "p50-ms")
				b.ReportMetric(p(0.95), "p95-ms")
				fmt.Printf("NODE_TIMING N2.%s p50_ms=%.3f p95_ms=%.3f samples=%d\n", mode, p(0.50), p(0.95), samples)
			}
		})
	}
}

// BenchmarkDirectJournalAndShow is the store-first write a Direct account's change costs before any provider call
// (client-runtime slice A2; G6 per call, ≤ 2 ms): an archive with an undo window journaled, shown and given its undo
// entry in one write, p50/p95 over PLAINPOST_N2_SAMPLES changes (the provider call waits out the window, so it isn't
// timed).
func BenchmarkDirectJournalAndShow(b *testing.B) {
	samples := 200
	if value := os.Getenv("PLAINPOST_N2_SAMPLES"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed <= 0 {
			b.Fatalf("PLAINPOST_N2_SAMPLES=%q", value)
		}
		samples = parsed
	}
	for range b.N {
		b.StopTimer()
		w := newWorld(b, worldSetup{Accounts: []string{"direct"}})
		ids := make([]string, samples)
		for i := range ids {
			ids[i] = w.seed(fmt.Sprintf("d-%d", i), 0, false)
		}
		durations := make([]time.Duration, 0, samples)
		b.StartTimer()
		for _, id := range ids {
			start := time.Now()
			d, err := w.router.PerformIntentWith(w.ctx, "archive", id, nil, router.IntentOptions{UndoWindow: 4 * time.Second, Undo: true})
			elapsed := time.Since(start)
			if err != nil || d.Outcome != router.OutcomeWaitingForNode || d.UndoEntryID == "" {
				b.Fatalf("direct journal and show: %+v %v", d, err)
			}
			durations = append(durations, elapsed)
		}
		b.StopTimer()
		sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
		p := func(q float64) float64 {
			return float64(durations[int(q*float64(len(durations)-1))].Microseconds()) / 1000
		}
		b.ReportMetric(p(0.50), "p50-ms")
		b.ReportMetric(p(0.95), "p95-ms")
		fmt.Printf("NODE_TIMING A2.direct-journal-show p50_ms=%.3f p95_ms=%.3f samples=%d\n", p(0.50), p(0.95), samples)
	}
}
