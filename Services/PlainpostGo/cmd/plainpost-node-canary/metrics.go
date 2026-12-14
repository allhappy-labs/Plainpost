package main

import (
	"bytes"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// buckets are the lateness histograms' upper bounds in seconds.
var buckets = []float64{5, 10, 15, 30, 45, 60, 90, 120, 180, 300}

// histogram is a fixed-bucket Prometheus histogram.
type histogram struct {
	counts []uint64 // per bucket, not cumulative; the last is +Inf
	sum    float64
	count  uint64
}

func newHistogram() *histogram { return &histogram{counts: make([]uint64, len(buckets)+1)} }

// observeNever counts a check that never fired: in _count and the +Inf
// bucket, and not in _sum (which has no finite value for it).
func (h *histogram) observeNever() {
	h.counts[len(buckets)]++
	h.count++
}

func (h *histogram) observe(seconds float64) {
	i := 0
	for i < len(buckets) && seconds > buckets[i] {
		i++
	}
	h.counts[i]++
	h.sum += seconds
	h.count++
}

// gauge is a value that is absent until first set, so alerts that watch for
// "never succeeded" can see the difference.
type gauge struct {
	value float64
	set   bool
}

// metrics is one canary's registry. Its labels are canary, outcome, check
// and le only.
type metrics struct {
	name string

	mu                    sync.Mutex
	cycles                map[cycleOutcome]uint64
	send                  *histogram
	remind                *histogram
	lastLate, lastSuccess [2]gauge // send_later, remind_me
}

var checks = [2]string{"send_later", "remind_me"}

func newMetrics(name string) *metrics {
	return &metrics{name: name, cycles: map[cycleOutcome]uint64{}, send: newHistogram(), remind: newHistogram()}
}

// record adds a finished cycle. A measured check goes into its histogram and
// both gauges. A check that never fired counts as never fired in its
// histogram and sets last_late to the longest the cycle waited for it, which
// is over any alert threshold; it leaves last_success alone.
func (m *metrics) record(result cycleResult, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cycles[result.Outcome]++
	m.recordCheck(0, m.send, result.Send, result.SendLate, sendDelay+grace, at)
	m.recordCheck(1, m.remind, result.Remind, result.RemindLate, remindDelay+grace, at)
}

func (m *metrics) recordCheck(i int, h *histogram, state checkState, late, waited time.Duration, at time.Time) {
	switch state {
	case checkMeasured:
		h.observe(late.Seconds())
		m.lastLate[i] = gauge{late.Seconds(), true}
		m.lastSuccess[i] = gauge{float64(at.Unix()), true}
	case checkMissed:
		h.observeNever()
		m.lastLate[i] = gauge{waited.Seconds(), true}
	}
}

func number(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// exposition is the Prometheus text format (version 0.0.4).
func (m *metrics) exposition() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out bytes.Buffer
	fmt.Fprintf(&out, "# HELP plainpost_canary_cycles_total Canary cycles by outcome.\n# TYPE plainpost_canary_cycles_total counter\n")
	for _, outcome := range allOutcomes {
		fmt.Fprintf(&out, "plainpost_canary_cycles_total{canary=%q,outcome=%q} %d\n", m.name, outcome, m.cycles[outcome])
	}
	m.writeHistogram(&out, "plainpost_canary_send_later_late_seconds", "How late Send Later fired.", m.send)
	m.writeHistogram(&out, "plainpost_canary_remind_me_late_seconds", "How late a reminder returned.", m.remind)
	m.writeGauge(&out, "plainpost_canary_last_late_seconds", "Lateness of the last completed check.", m.lastLate)
	m.writeGauge(&out, "plainpost_canary_last_success_timestamp_seconds", "Unix time of the last completed check.", m.lastSuccess)
	return out.Bytes()
}

func (m *metrics) writeHistogram(out *bytes.Buffer, name, help string, h *histogram) {
	fmt.Fprintf(out, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	var cumulative uint64
	for i, bound := range buckets {
		cumulative += h.counts[i]
		fmt.Fprintf(out, "%s_bucket{canary=%q,le=%q} %d\n", name, m.name, number(bound), cumulative)
	}
	cumulative += h.counts[len(buckets)]
	fmt.Fprintf(out, "%s_bucket{canary=%q,le=\"+Inf\"} %d\n", name, m.name, cumulative)
	fmt.Fprintf(out, "%s_sum{canary=%q} %s\n%s_count{canary=%q} %d\n", name, m.name, number(h.sum), name, m.name, h.count)
}

func (m *metrics) writeGauge(out *bytes.Buffer, name, help string, values [2]gauge) {
	fmt.Fprintf(out, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
	for i, g := range values {
		if g.set {
			fmt.Fprintf(out, "%s{canary=%q,check=%q} %s\n", name, m.name, checks[i], number(g.value))
		}
	}
}

// handler serves GET /metrics only.
func (m *metrics) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = w.Write(m.exposition())
	})
}
