package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// The operational metrics (OPS-6). Every label set is closed and tenant-free.

// operationalStateTTL bounds how often a scrape queries the database: scrapes in
// between reuse the last counts.
const operationalStateTTL = 15 * time.Second

// cellOperationalStateTTL is operationalStateTTL for the multi-mode cell-wide
// read, which every process of the cell runs over every tenant's rows.
const cellOperationalStateTTL = time.Minute

// operationalStateTimeout bounds one refresh, so a slow database never holds a scrape.
const operationalStateTimeout = 2 * time.Second

// stuckRunningAfter is how long past its lease a running job counts as stuck.
const stuckRunningAfter = 5 * time.Minute

// operationalSource is single mode's: the installation's rows, under RLS.
type operationalSource interface {
	OperationalCounts(ctx context.Context, stuckBefore time.Time) (nodepostgres.OperationalCounts, error)
	MailboxSyncSummary(ctx context.Context) (nodepostgres.MailboxSyncSummary, error)
}

// cellOperationalSource is multi mode's: every tenant's rows, summed by the
// SECURITY DEFINER aggregate (nodepostgres.Repository.CellOperationalCounts).
type cellOperationalSource interface {
	CellOperationalCounts(ctx context.Context, stuckBefore time.Time) (nodepostgres.OperationalCounts, nodepostgres.MailboxSyncSummary, error)
}

// operationalReader reads the counts both gauges render.
type operationalReader func(ctx context.Context, stuckBefore time.Time) (nodepostgres.OperationalCounts, nodepostgres.MailboxSyncSummary, error)

type operationalState struct {
	jobs          nodepostgres.OperationalCounts
	mailboxes     nodepostgres.MailboxSyncSummary
	readAt        time.Time
	readSucceeded bool
}

// nodeOperationalMetrics reads the database-state gauges. Single mode observes
// its repository (the installation's rows); multi mode observes the cell
// (observeCell), whose counts cover every tenant of the database, so every
// process of a cell reports the same values: aggregate them with max, not sum.
// Labels are tenant-free in both.
type nodeOperationalMetrics struct {
	read atomic.Pointer[operationalReader]
	ttl  atomic.Int64 // time.Duration; 0 is operationalStateTTL
	// base is the observing lifetime's context, detached: a refresh reads under
	// its values (the installation's tenant), never under its cancellation.
	base atomic.Pointer[context.Context]
	now  func() time.Time

	mu    sync.Mutex
	state operationalState
}

var operationalMetrics = &nodeOperationalMetrics{}

func (metrics *nodeOperationalMetrics) observe(ctx context.Context, source operationalSource) {
	if source == nil || ctx == nil {
		return
	}
	metrics.start(ctx, operationalStateTTL, func(ctx context.Context, stuckBefore time.Time) (nodepostgres.OperationalCounts, nodepostgres.MailboxSyncSummary, error) {
		jobs, jobsErr := source.OperationalCounts(ctx, stuckBefore)
		mailboxes, mailboxErr := source.MailboxSyncSummary(ctx)
		return jobs, mailboxes, errors.Join(jobsErr, mailboxErr)
	})
}

// observeCell is multi mode's observe: the cell-wide counts, read with no
// tenant set.
func (metrics *nodeOperationalMetrics) observeCell(ctx context.Context, source cellOperationalSource) {
	if source == nil || ctx == nil {
		return
	}
	metrics.start(ctx, cellOperationalStateTTL, source.CellOperationalCounts)
}

func (metrics *nodeOperationalMetrics) start(ctx context.Context, ttl time.Duration, read operationalReader) {
	base := context.WithoutCancel(ctx)
	metrics.mu.Lock()
	metrics.state = operationalState{}
	metrics.mu.Unlock()
	metrics.ttl.Store(int64(ttl))
	metrics.base.Store(&base)
	metrics.read.Store(&read)
}

func (metrics *nodeOperationalMetrics) clock() time.Time {
	if metrics.now != nil {
		return metrics.now()
	}
	return time.Now()
}

func (metrics *nodeOperationalMetrics) current() (operationalState, bool) {
	read, base := metrics.read.Load(), metrics.base.Load()
	if read == nil || base == nil {
		return operationalState{}, false
	}
	ttl := time.Duration(metrics.ttl.Load())
	if ttl <= 0 {
		ttl = operationalStateTTL
	}
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	now := metrics.clock()
	if !metrics.state.readAt.IsZero() && now.Sub(metrics.state.readAt) < ttl {
		return metrics.state, metrics.state.readSucceeded
	}
	ctx, cancel := context.WithTimeout(*base, operationalStateTimeout)
	defer cancel()
	jobs, mailboxes, err := (*read)(ctx, now.Add(-stuckRunningAfter))
	metrics.state = operationalState{jobs: jobs, mailboxes: mailboxes, readAt: now, readSucceeded: err == nil}
	return metrics.state, metrics.state.readSucceeded
}

var (
	metricJobStates = []string{"scheduled", "running", "failed"}
	metricJobKinds  = []string{scheduler.KindScheduledSend, scheduler.KindFollowUp, scheduler.KindSnoozeReturn}
)

// lines renders the database-state gauges, or a read-failure gauge when the
// last read failed; nothing before a source is observed.
func (metrics *nodeOperationalMetrics) lines() []byte {
	state, ok := metrics.current()
	if metrics.read.Load() == nil {
		return nil
	}
	var out bytes.Buffer
	failed := 0
	if !ok {
		failed = 1
	}
	fmt.Fprintf(&out, "# HELP plainpost_node_operational_state_read_failed The last read of the scheduled-job, mailbox and outbox counts failed (1).\n# TYPE plainpost_node_operational_state_read_failed gauge\nplainpost_node_operational_state_read_failed %d\n", failed)
	if !ok {
		return out.Bytes()
	}
	out.WriteString("# HELP plainpost_node_scheduled_jobs Scheduled jobs by state and kind.\n# TYPE plainpost_node_scheduled_jobs gauge\n")
	for _, jobState := range metricJobStates {
		other := 0
		for key, count := range state.jobs.ScheduledJobs {
			if key[0] == jobState && !knownJobKind(key[1]) {
				other += count
			}
		}
		for _, kind := range metricJobKinds {
			fmt.Fprintf(&out, "plainpost_node_scheduled_jobs{state=%q,kind=%q} %d\n", jobState, kind, state.jobs.ScheduledJobs[[2]string{jobState, kind}])
		}
		fmt.Fprintf(&out, "plainpost_node_scheduled_jobs{state=%q,kind=\"other\"} %d\n", jobState, other)
	}
	fmt.Fprintf(&out, "# HELP plainpost_node_scheduled_jobs_stuck_running Running scheduled jobs whose lease ended more than 5 minutes ago.\n# TYPE plainpost_node_scheduled_jobs_stuck_running gauge\nplainpost_node_scheduled_jobs_stuck_running %d\n", state.jobs.StuckRunning)
	fmt.Fprintf(&out, "# HELP plainpost_node_notification_outbox_pending Notification envelopes waiting for the relay.\n# TYPE plainpost_node_notification_outbox_pending gauge\nplainpost_node_notification_outbox_pending %d\n", state.jobs.OutboxPending)
	blocked, retrying := 0, 0
	for _, count := range state.mailboxes.Blocked {
		blocked += count
	}
	for _, count := range state.mailboxes.Retrying {
		retrying += count
	}
	ready := max(state.mailboxes.Total-blocked-retrying, 0)
	out.WriteString("# HELP plainpost_node_sync_mailboxes Active provider mailboxes by sync state.\n# TYPE plainpost_node_sync_mailboxes gauge\n")
	fmt.Fprintf(&out, "plainpost_node_sync_mailboxes{state=\"current\"} %d\nplainpost_node_sync_mailboxes{state=\"retrying\"} %d\nplainpost_node_sync_mailboxes{state=\"blocked\"} %d\nplainpost_node_sync_mailboxes{state=\"baseline_incomplete\"} %d\n", ready, retrying, blocked, state.mailboxes.BaselineIncomplete)
	return out.Bytes()
}

func knownJobKind(kind string) bool {
	for _, known := range metricJobKinds {
		if kind == known {
			return true
		}
	}
	return false
}

// HTTP request counts by listener and status class.
var (
	metricListeners   = []string{"client", "admin", "metrics", "other"}
	metricCodeClasses = []string{"1xx", "2xx", "3xx", "4xx", "5xx"}
	httpRequests      [4][5]atomic.Uint64
)

func listenerIndex(name string) int {
	for index, known := range metricListeners {
		if name == known {
			return index
		}
	}
	return len(metricListeners) - 1
}

// listenerName is the metrics label of the listener at address: the client,
// admin and metrics listeners by name, any other (the multi-mode cell
// listener) "other".
func listenerName(address string, cfg config.Config) string {
	switch address {
	case cfg.ClientAddress:
		return "client"
	case cfg.AdminAddress:
		return "admin"
	case cfg.MetricsAddress:
		return "metrics"
	}
	return "other"
}

// statusRecorder keeps the first status a handler wrote.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (recorder *statusRecorder) WriteHeader(status int) {
	if recorder.status == 0 {
		recorder.status = status
	}
	recorder.ResponseWriter.WriteHeader(status)
}

func (recorder *statusRecorder) Write(value []byte) (int, error) {
	if recorder.status == 0 {
		recorder.status = http.StatusOK
	}
	return recorder.ResponseWriter.Write(value)
}

// Flush and Unwrap keep streaming and http.ResponseController working.
func (recorder *statusRecorder) Flush() {
	if flusher, ok := recorder.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (recorder *statusRecorder) Unwrap() http.ResponseWriter { return recorder.ResponseWriter }

// countRequests counts each answered request of listener by status class.
func countRequests(listener string, next http.Handler) http.Handler {
	counters := &httpRequests[listenerIndex(listener)]
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		recorder := &statusRecorder{ResponseWriter: writer}
		defer func() {
			status := recorder.status
			if status == 0 {
				status = http.StatusOK
			}
			if class := status/100 - 1; class >= 0 && class < len(metricCodeClasses) {
				counters[class].Add(1)
			}
		}()
		next.ServeHTTP(recorder, request)
	})
}

func httpRequestMetrics() []byte {
	var out bytes.Buffer
	out.WriteString("# HELP plainpost_node_http_requests_total HTTP requests answered, by listener and status class.\n# TYPE plainpost_node_http_requests_total counter\n")
	for listenerIndex, listener := range metricListeners {
		for classIndex, class := range metricCodeClasses {
			fmt.Fprintf(&out, "plainpost_node_http_requests_total{listener=%q,code_class=%q} %d\n", listener, class, httpRequests[listenerIndex][classIndex].Load())
		}
	}
	return out.Bytes()
}

// operationalMetricLines is every OPS-6, SEC-4 and SEC-7 metric, in a stable order.
func operationalMetricLines() []byte {
	parts := [][]byte{httpRequestMetrics(), scheduler.Metrics(), tenantkeys.KeyMemoryMetrics(), attachment.AttachmentWorkMetrics(), operationalMetrics.lines()}
	return bytes.Join(parts, nil)
}
