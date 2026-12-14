package main

import (
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// recorder keeps every sample of every endpoint while it is on (the
// measured window); a 5-minute run at a few hundred requests a second is a
// few hundred thousand durations, which is cheap to keep and sort.
type recorder struct {
	on atomic.Bool
	// since is when the window began (Unix nanoseconds).
	since atomic.Int64

	mu        sync.Mutex
	endpoints map[string]*series
}

type series struct {
	durations []time.Duration
	errors    int
	statuses  map[string]int
}

func newRecorder() *recorder { return &recorder{endpoints: map[string]*series{}} }

// record adds one request: status 0 is a transport failure; an error is a
// failure or any status outside 2xx (a 404 for a message moved away is an
// answer, but still counted, by status, so it can be told apart).
func (r *recorder) record(endpoint string, elapsed time.Duration, status int) {
	if !r.on.Load() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.endpoints[endpoint]
	if s == nil {
		s = &series{statuses: map[string]int{}}
		r.endpoints[endpoint] = s
	}
	s.durations = append(s.durations, elapsed)
	key := strconv.Itoa(status)
	if status == 0 {
		key = "transport"
	}
	s.statuses[key]++
	if status < 200 || status > 299 {
		s.errors++
	}
}

// endpointReport is one endpoint's latency distribution, in milliseconds.
type endpointReport struct {
	Count    int            `json:"count"`
	Errors   int            `json:"errors"`
	PerSec   float64        `json:"perSecond"`
	MeanMS   float64        `json:"meanMs"`
	P50MS    float64        `json:"p50Ms"`
	P95MS    float64        `json:"p95Ms"`
	P99MS    float64        `json:"p99Ms"`
	MaxMS    float64        `json:"maxMs"`
	Statuses map[string]int `json:"statuses"`
}

func (r *recorder) report(window time.Duration) map[string]endpointReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]endpointReport{}
	for name, s := range r.endpoints {
		out[name] = summarize(s.durations, s.errors, s.statuses, window)
	}
	return out
}

func summarize(durations []time.Duration, errors int, statuses map[string]int, window time.Duration) endpointReport {
	sorted := slices.Clone(durations)
	slices.Sort(sorted)
	ms := func(d time.Duration) float64 { return math.Round(float64(d)/float64(time.Millisecond)*100) / 100 }
	quantile := func(q float64) float64 {
		if len(sorted) == 0 {
			return 0
		}
		return ms(sorted[min(len(sorted)-1, int(math.Ceil(q*float64(len(sorted))))-1)])
	}
	var total time.Duration
	for _, d := range sorted {
		total += d
	}
	report := endpointReport{Count: len(sorted), Errors: errors, Statuses: statuses, P50MS: quantile(0.50), P95MS: quantile(0.95), P99MS: quantile(0.99)}
	if len(sorted) > 0 {
		report.MeanMS = ms(total / time.Duration(len(sorted)))
		report.MaxMS = ms(sorted[len(sorted)-1])
	}
	if window > 0 {
		report.PerSec = math.Round(float64(len(sorted))/window.Seconds()*100) / 100
	}
	return report
}

// writeTable prints the endpoints sorted by name.
func writeTable(w io.Writer, endpoints map[string]endpointReport) {
	names := make([]string, 0, len(endpoints))
	for name := range endpoints {
		names = append(names, name)
	}
	sort.Strings(names)
	fmt.Fprintf(w, "%-22s %8s %7s %8s %9s %9s %9s %9s\n", "endpoint", "count", "errors", "req/s", "p50 ms", "p95 ms", "p99 ms", "max ms")
	for _, name := range names {
		e := endpoints[name]
		fmt.Fprintf(w, "%-22s %8d %7d %8.2f %9.1f %9.1f %9.1f %9.1f\n", name, e.Count, e.Errors, e.PerSec, e.P50MS, e.P95MS, e.P99MS, e.MaxMS)
	}
}
