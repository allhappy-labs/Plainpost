package scheduler

import (
	"bytes"
	"fmt"
	"sync/atomic"
)

// Job run outcomes this process recorded, by kind (OPS-6). The label sets are
// closed: a kind the Node does not define counts as "other", so a job row
// cannot grow the label space, and no label names a tenant or account.
var (
	metricKinds    = []string{KindScheduledSend, KindFollowUp, KindSnoozeReturn, "other"}
	metricOutcomes = []string{"completed", "retried", "deferred", "failed", "released", "lease_lost"}
	runOutcomes    [4][6]atomic.Uint64
	runningJobs    [4]atomic.Int64
)

func metricKindIndex(kind string) int {
	for index, known := range metricKinds[:len(metricKinds)-1] {
		if kind == known {
			return index
		}
	}
	return len(metricKinds) - 1
}

func countOutcome(kind, outcome string) {
	for index, known := range metricOutcomes {
		if outcome == known {
			runOutcomes[metricKindIndex(kind)][index].Add(1)
			return
		}
	}
}

// Metrics is this process's scheduled-job counters in Prometheus text format:
// runs by kind and outcome since start, and the runs in progress by kind.
// Tenant-free; sum across processes.
func Metrics() []byte {
	var out bytes.Buffer
	out.WriteString("# HELP plainpost_node_scheduled_job_runs_total Scheduled job runs this process recorded, by kind and outcome; sum across processes.\n# TYPE plainpost_node_scheduled_job_runs_total counter\n")
	for kindIndex, kind := range metricKinds {
		for outcomeIndex, outcome := range metricOutcomes {
			fmt.Fprintf(&out, "plainpost_node_scheduled_job_runs_total{kind=%q,outcome=%q} %d\n", kind, outcome, runOutcomes[kindIndex][outcomeIndex].Load())
		}
	}
	out.WriteString("# HELP plainpost_node_scheduled_jobs_in_progress Scheduled job runs in progress in this process, by kind.\n# TYPE plainpost_node_scheduled_jobs_in_progress gauge\n")
	for kindIndex, kind := range metricKinds {
		fmt.Fprintf(&out, "plainpost_node_scheduled_jobs_in_progress{kind=%q} %d\n", kind, runningJobs[kindIndex].Load())
	}
	return out.Bytes()
}
