package httpserver

import (
	"fmt"
	"math"
	"runtime/metrics"
	"strconv"
)

// runtimeGauge is one runtime/metrics value exposed as a Prometheus gauge or
// counter.
type runtimeGauge struct {
	source, name, kind, help string
}

var runtimeGauges = []runtimeGauge{
	{"/sched/goroutines:goroutines", "go_goroutines", "gauge", "Live goroutines."},
	{"/sched/goroutines/runnable:goroutines", "go_goroutines_runnable", "gauge", "Goroutines ready to run but not running."},
	{"/sched/gomaxprocs:threads", "go_gomaxprocs", "gauge", "GOMAXPROCS: the CPUs Go code runs on at once."},
	{"/sched/threads/total:threads", "go_threads", "gauge", "Operating-system threads the runtime owns."},
	{"/memory/classes/total:bytes", "go_memory_mapped_bytes", "gauge", "Memory the Go runtime has mapped (an upper bound of its resident set)."},
	{"/memory/classes/heap/objects:bytes", "go_heap_objects_bytes", "gauge", "Heap memory held by live objects and objects not yet swept."},
	{"/gc/heap/live:bytes", "go_heap_live_bytes", "gauge", "Heap memory the last GC marked live."},
	{"/gc/heap/goal:bytes", "go_heap_goal_bytes", "gauge", "Heap size the next GC cycle aims to finish under."},
	{"/gc/heap/allocs:bytes", "go_heap_allocs_bytes_total", "counter", "Bytes allocated on the heap."},
	{"/gc/heap/allocs:objects", "go_heap_allocs_objects_total", "counter", "Objects allocated on the heap."},
	{"/gc/cycles/total:gc-cycles", "go_gc_cycles_total", "counter", "Completed GC cycles."},
	{"/cpu/classes/gc/total:cpu-seconds", "go_gc_cpu_seconds_total", "counter", "Estimated CPU time spent on GC."},
	{"/cpu/classes/total:cpu-seconds", "go_cpu_seconds_total", "counter", "Estimated CPU time available to Go (GOMAXPROCS times wall time)."},
}

// runtimeHistogram is one runtime/metrics histogram, re-bucketed onto
// bounds (seconds) as a Prometheus histogram. The runtime's buckets are
// finer; each of its buckets counts toward the first bound at or above its
// upper edge. _sum is estimated from the runtime buckets' midpoints.
type runtimeHistogram struct {
	source, name, help string
}

var runtimeHistograms = []runtimeHistogram{
	{"/sched/pauses/total/gc:seconds", "go_gc_pause_seconds", "Stop-the-world GC pauses (approximate sum)."},
	{"/sched/latencies:seconds", "go_sched_latency_seconds", "Time goroutines spent runnable before running (approximate sum)."},
}

var runtimeHistogramBounds = []float64{10e-6, 50e-6, 100e-6, 500e-6, 1e-3, 5e-3, 10e-3, 50e-3, 100e-3, 500e-3, 1}

// runtimeSamples is every sample the metrics listener reads, in one
// metrics.Read per scrape.
func runtimeSamples() []metrics.Sample {
	samples := make([]metrics.Sample, 0, len(runtimeGauges)+len(runtimeHistograms))
	for _, gauge := range runtimeGauges {
		samples = append(samples, metrics.Sample{Name: gauge.source})
	}
	for _, histogram := range runtimeHistograms {
		samples = append(samples, metrics.Sample{Name: histogram.source})
	}
	return samples
}

// RuntimeMetrics is the Go runtime's state in Prometheus text format:
// goroutines, threads, memory, GC work and pauses, scheduler latency.
func RuntimeMetrics() []byte {
	samples := runtimeSamples()
	metrics.Read(samples)
	var out []byte
	for index, gauge := range runtimeGauges {
		value, ok := sampleNumber(samples[index].Value)
		if !ok {
			continue
		}
		out = fmt.Appendf(out, "# HELP %s %s\n# TYPE %s %s\n%s %s\n", gauge.name, gauge.help, gauge.name, gauge.kind, gauge.name, formatFloat(value))
	}
	for index, histogram := range runtimeHistograms {
		value := samples[len(runtimeGauges)+index].Value
		if value.Kind() != metrics.KindFloat64Histogram {
			continue
		}
		out = appendHistogram(out, histogram, value.Float64Histogram())
	}
	return out
}

func sampleNumber(value metrics.Value) (float64, bool) {
	switch value.Kind() {
	case metrics.KindUint64:
		return float64(value.Uint64()), true
	case metrics.KindFloat64:
		return value.Float64(), true
	default:
		return 0, false
	}
}

func appendHistogram(out []byte, histogram runtimeHistogram, source *metrics.Float64Histogram) []byte {
	counts := make([]uint64, len(runtimeHistogramBounds)+1)
	var total uint64
	var sum float64
	for index, count := range source.Counts {
		if count == 0 {
			continue
		}
		low, high := source.Buckets[index], source.Buckets[index+1]
		bucket := len(runtimeHistogramBounds)
		for bound, limit := range runtimeHistogramBounds {
			if high <= limit {
				bucket = bound
				break
			}
		}
		counts[bucket] += count
		total += count
		sum += float64(count) * bucketMidpoint(low, high)
	}
	out = fmt.Appendf(out, "# HELP %s %s\n# TYPE %s histogram\n", histogram.name, histogram.help, histogram.name)
	var cumulative uint64
	for bound, limit := range runtimeHistogramBounds {
		cumulative += counts[bound]
		out = fmt.Appendf(out, "%s_bucket{le=\"%s\"} %d\n", histogram.name, formatFloat(limit), cumulative)
	}
	out = fmt.Appendf(out, "%s_bucket{le=\"+Inf\"} %d\n", histogram.name, total)
	return fmt.Appendf(out, "%s_sum %s\n%s_count %d\n", histogram.name, formatFloat(sum), histogram.name, total)
}

// bucketMidpoint is the representative value of a runtime bucket; an
// unbounded edge counts as the finite one.
func bucketMidpoint(low, high float64) float64 {
	switch {
	case math.IsInf(low, -1) && math.IsInf(high, 1):
		return 0
	case math.IsInf(low, -1):
		return high
	case math.IsInf(high, 1):
		return low
	default:
		return (low + high) / 2
	}
}

func formatFloat(value float64) string { return strconv.FormatFloat(value, 'g', -1, 64) }
