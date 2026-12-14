package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
)

// errNodeStartupStalled marks a Node whose startup stayed failed, or whose
// Runtime stayed stopped, past the liveness threshold. Docker restarts a
// container only when its process exits, so the watchdog reports this as a
// restart-class failure (see requiresProcessRestart).
var errNodeStartupStalled = errors.New("node startup stayed failed past the liveness threshold")

// startupLivenessThreshold is how long the Node may stay continuously failed
// before /healthz reports 503 and the watchdog exits for a restart. Tests
// shorten it, and startupLivenessCheckInterval, the watchdog period.
var (
	startupLivenessThreshold     = 10 * time.Minute
	startupLivenessCheckInterval = 30 * time.Second
)

// runtimeHealthReporter is the Runtime's storage-free lifecycle snapshot.
// nodeRuntime does not require it so test runtimes stay small; a Runtime
// without it is judged only by recorded startup failures.
type runtimeHealthReporter interface {
	Health() nodesync.RuntimeHealth
}

var _ runtimeHealthReporter = (*nodesync.Runtime)(nil)

// nodeStartupStatus tracks the current failed startup stage, its error class
// and since when it has failed, plus the Runtime's lifecycle. It feeds the
// admin readiness detail, /healthz liveness and the restart watchdog. All
// methods are safe for concurrent use.
type nodeStartupStatus struct {
	mu        sync.Mutex
	now       func() time.Time
	threshold time.Duration

	failed bool
	stage  string
	class  string
	since  time.Time

	runtime          runtimeHealthReporter
	runtimeDownSince time.Time

	mailboxes mailboxSummarySource
	doctor    *startupDoctorReport
	// configuredDownloadBudget is PLAINPOST_NODE_IMAP_DAILY_DOWNLOAD_BUDGET_MB
	// in bytes; zero keeps each provider's default.
	configuredDownloadBudget uint64
}

func newNodeStartupStatus(now func() time.Time, threshold time.Duration) *nodeStartupStatus {
	if now == nil {
		now = time.Now
	}
	return &nodeStartupStatus{now: now, threshold: threshold}
}

// fail records a startup failure. The stage is the one most recently logged
// for this error by logStartupDiagnostic, else fallbackStage. A Node already
// failed keeps its original since-time: liveness counts continuous failure.
func (status *nodeStartupStatus) fail(fallbackStage string, err error) {
	if status == nil || err == nil {
		return
	}
	stage := recentStartupDiagnosticStage(err, fallbackStage)
	class := classifyStartupError(err)
	status.mu.Lock()
	defer status.mu.Unlock()
	if !status.failed {
		status.since = status.now()
	}
	status.failed, status.stage, status.class = true, stage, class
}

// clear records that the startup readiness was replaced by a published,
// non-failed check (a successful activation).
func (status *nodeStartupStatus) clear() {
	if status == nil {
		return
	}
	status.mu.Lock()
	defer status.mu.Unlock()
	status.failed, status.stage, status.class, status.since = false, "", "", time.Time{}
}

// observeRuntime starts judging liveness by the Runtime's own health as well.
func (status *nodeStartupStatus) observeRuntime(runtime nodeRuntime) {
	reporter, ok := runtime.(runtimeHealthReporter)
	if status == nil || !ok {
		return
	}
	status.mu.Lock()
	defer status.mu.Unlock()
	status.runtime, status.runtimeDownSince = reporter, time.Time{}
}

// nodeStartupSnapshot is one evaluation of the startup status.
type nodeStartupSnapshot struct {
	Failed          bool
	Stage           string
	Class           string
	Since           time.Time
	RuntimeObserved bool
	Runtime         nodesync.RuntimeHealth
	// UnhealthySince is when the Node became continuously unhealthy for
	// liveness; zero while it is healthy.
	UnhealthySince time.Time
	Stalled        bool
}

// snapshot evaluates liveness now. Unhealthy means a recorded startup
// failure that a restart could repair, or a Runtime that started but is not
// running and is neither blocked on durable recovery nor unconfigured.
// Waiting for first enrollment, a slow first sync, blocked or retrying
// mailboxes and recovery blocked are all healthy.
func (status *nodeStartupStatus) snapshot() nodeStartupSnapshot {
	if status == nil {
		return nodeStartupSnapshot{}
	}
	status.mu.Lock()
	runtime := status.runtime
	status.mu.Unlock()
	var health nodesync.RuntimeHealth
	if runtime != nil {
		health = runtime.Health()
	}
	runtimeDown := runtime != nil && health.Started && !health.Running && !health.RecoveryBlocked && !(health.Unconfigured && health.Fatal == nil)

	status.mu.Lock()
	defer status.mu.Unlock()
	now := status.now()
	if !runtimeDown {
		status.runtimeDownSince = time.Time{}
	} else if status.runtimeDownSince.IsZero() {
		status.runtimeDownSince = now
	}
	snapshot := nodeStartupSnapshot{
		Failed: status.failed, Stage: status.stage, Class: status.class, Since: status.since,
		RuntimeObserved: runtime != nil, Runtime: health,
	}
	if status.failed && restartCanRepairStartupClass(status.class) {
		snapshot.UnhealthySince = status.since
	}
	if !status.runtimeDownSince.IsZero() && (snapshot.UnhealthySince.IsZero() || status.runtimeDownSince.Before(snapshot.UnhealthySince)) {
		snapshot.UnhealthySince = status.runtimeDownSince
	}
	snapshot.Stalled = !snapshot.UnhealthySince.IsZero() && now.Sub(snapshot.UnhealthySince) >= status.threshold
	return snapshot
}

// restartCanRepairStartupClass excludes failures a new process cannot fix:
// an erased Node stays erased, and a canceled startup is the process
// stopping anyway.
func restartCanRepairStartupClass(class string) bool {
	return class != startupErrorErased && class != startupErrorCanceled
}

// Live is the /healthz liveness check: an error once the Node has been
// continuously unhealthy for the threshold.
func (status *nodeStartupStatus) Live(context.Context) error {
	snapshot := status.snapshot()
	if !snapshot.Stalled {
		return nil
	}
	stage, class := snapshot.Stage, snapshot.Class
	if !snapshot.Failed || !restartCanRepairStartupClass(class) {
		stage, class = "runtime", "runtime_stopped"
	}
	return fmt.Errorf("%w: stage %s, class %s", errNodeStartupStalled, stage, class)
}

// watch reports errNodeStartupStalled on restart once liveness has failed,
// so the process exits non-zero and Docker's restart policy starts a new one.
func (status *nodeStartupStatus) watch(ctx context.Context, restart processRestartSignal, interval time.Duration) {
	if status == nil || restart == nil || interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := status.Live(ctx); err != nil {
			snapshot := status.snapshot()
			slog.Error("node stayed unhealthy past the liveness threshold; exiting for a restart", "stage", snapshot.Stage, "error_class", snapshot.Class, "unhealthy_for", status.now().Sub(snapshot.UnhealthySince).Round(time.Second).String())
			restart.report(err)
			return
		}
	}
}

// recentStartupDiagnostics remembers the stages most recently logged by
// logStartupDiagnostic, so a failure published later through
// startupReadiness.Set is attributed to the stage that logged it. Matching
// is by error identity, never by text.
type startupDiagnosticRecord struct {
	stage string
	err   error
}

const recentStartupDiagnosticLimit = 32

var recentStartupDiagnostics struct {
	mu      sync.Mutex
	records []startupDiagnosticRecord
}

func recordStartupDiagnostic(stage string, err error) {
	if err == nil {
		return
	}
	recentStartupDiagnostics.mu.Lock()
	defer recentStartupDiagnostics.mu.Unlock()
	records := append(recentStartupDiagnostics.records, startupDiagnosticRecord{stage: stage, err: err})
	if len(records) > recentStartupDiagnosticLimit {
		records = records[len(records)-recentStartupDiagnosticLimit:]
	}
	recentStartupDiagnostics.records = records
}

func recentStartupDiagnosticStage(err error, fallback string) string {
	recentStartupDiagnostics.mu.Lock()
	defer recentStartupDiagnostics.mu.Unlock()
	for index := len(recentStartupDiagnostics.records) - 1; index >= 0; index-- {
		if record := recentStartupDiagnostics.records[index]; errors.Is(err, record.err) {
			return record.stage
		}
	}
	return fallback
}
