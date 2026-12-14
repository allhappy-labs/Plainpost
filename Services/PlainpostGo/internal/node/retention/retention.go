// Package retention removes Node records that are finished and older than the retention
// window: finished scheduled jobs and their journals, ended snoozes and follow-ups, settled
// Node actions, rule decisions for mail that is gone, relayed notifications, and expired
// draft uploads, finished calendar event creations. Only the
// Postgres store knows what "finished" means for each table and which rows another record
// still depends on; this package owns the schedule and the batching.
//
// Nothing a device syncs by cursor is removed here: user records (with their tombstones),
// the projection change feed and the idempotency records of signed device operations stay.
// Reminder records end as tombstones after their month, which devices sync like any other.
package retention

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
)

const (
	// DefaultRetention is how long a finished record is kept unless the operator sets a
	// shorter window (PLAINPOST_NODE_FINISHED_RECORD_RETENTION_DAYS).
	DefaultRetention = 7 * 24 * time.Hour
	// MinRetention is the shortest window accepted. Feature code still reads ended
	// records for a day (the snooze rescue sweep and the rules hook's guard for mail a
	// snooze brought back), so the window must stay well beyond that.
	MinRetention = 2 * 24 * time.Hour
	// MaxRetention bounds an operator's window: finished records are kept 7 days at most
	// (user ruling, 2026-10-17).
	MaxRetention = 7 * 24 * time.Hour

	// Interval is how often a pass runs (jittered, duework.Jitter). Records expire by the
	// day; an hourly pass keeps each pass to about an hour's worth of newly expired rows, so
	// a pass stays short.
	Interval = time.Hour
	// StartDelay keeps the first pass out of the way of the runtime's startup work. The
	// first pass is drawn in [StartDelay, StartDelay+Interval), so the passes of the
	// tenants a multi-mode process activated together are spread over the hour instead
	// of all running in the same minute of every hour.
	StartDelay = 2 * time.Minute

	// ReminderRecordRetention is how long a reminder_return.v1, reminder_seen.v1 or auto_done.v1
	// record stays live (auto_done.v1: long enough for every device to pull it; each keeps its
	// row). Its own window, not the operator's: it is what a device shows, not a finished row.
	ReminderRecordRetention = 30 * 24 * time.Hour

	// ActivityRetention is how long an activity log entry is kept: a rolling 400 days,
	// erased with the tenant (team-foundations design, owner decision Q3 a). Its own
	// window, not the operator's: the log is an audit record, not a finished row.
	ActivityRetention = 400 * 24 * time.Hour

	// DefaultBatch is how many rows one delete removes, each batch in its own short
	// transaction, so a large backlog never holds locks for long.
	DefaultBatch = 500
	// publicationBatch is smaller: deleting a publication also deletes its recipients and
	// envelopes (a few per device).
	publicationBatch = 100
	// draftUploadBatch is smaller still: one upload deletes up to 70 chunks of 512 KiB.
	draftUploadBatch = 8
	// DefaultMaxBatches bounds one kind's work in one pass; a larger backlog continues on
	// the next pass.
	DefaultMaxBatches = 200
)

// Kind names one group of finished records.
type Kind string

const (
	KindSnoozes                  Kind = "snoozes"
	KindFollowUps                Kind = "follow_ups"
	KindScheduledSends           Kind = "scheduled_sends"
	KindScheduledJobs            Kind = "scheduled_jobs"
	KindIngestActions            Kind = "ingest_actions"
	KindNotificationSuppressions Kind = "notification_suppressions"
	KindRuleActions              Kind = "rule_actions"
	KindRuleRuns                 Kind = "rule_runs"
	KindNotificationPublications Kind = "notification_publications"
	KindNotificationEvents       Kind = "notification_events"
	// KindDraftUploads are draft uploads past their 24-hour lifetime. Nothing reads one
	// after that (a replayed save reads its stored draft), so the retention window does not
	// apply: they go on the first pass after they expire.
	KindDraftUploads Kind = "draft_uploads"
	// KindReminderRecords are reminder (and auto_done.v1) records past ReminderRecordRetention. They are tombstoned,
	// not deleted: devices sync them by cursor and must hear they ended.
	KindReminderRecords Kind = "reminder_records"
	// KindCalendarCreates are finished event-creation journal rows: a guest list, notes
	// and frozen invitation mail have no use once nothing can act on them.
	KindCalendarCreates Kind = "calendar_creates"
	// KindActivity is activity log entries (node_activity) past ActivityRetention. The log
	// is append-only; this purge and tenant erase are the only deletes it allows.
	KindActivity Kind = "activity"
)

// Kinds is the order of a pass. A snooze goes before the jobs and Node actions it names,
// so once it is gone they can go in the same pass.
var Kinds = []Kind{
	KindSnoozes,
	KindFollowUps,
	KindScheduledSends,
	KindScheduledJobs,
	KindIngestActions,
	KindNotificationSuppressions,
	KindRuleActions,
	KindRuleRuns,
	KindCalendarCreates,
	KindNotificationPublications,
	KindNotificationEvents,
	KindDraftUploads,
	KindReminderRecords,
	KindActivity,
}

// Store deletes finished records.
type Store interface {
	// PruneFinished deletes at most limit records of kind that finished before cutoff and
	// that nothing still needs, and reports how many it deleted.
	PruneFinished(ctx context.Context, kind Kind, cutoff time.Time, limit int) (int, error)
}

// ValidRetention reports whether a configured window is within bounds.
func ValidRetention(value time.Duration) bool {
	return value >= MinRetention && value <= MaxRetention
}

// Result is what one pass deleted, by kind.
type Result struct {
	Deleted map[Kind]int
}

func (r Result) Total() int {
	total := 0
	for _, count := range r.Deleted {
		total += count
	}
	return total
}

// Worker runs the cleanup on its schedule.
type Worker struct {
	Store Store
	// Retention is how long finished records are kept; zero means DefaultRetention.
	Retention time.Duration
	Now       func() time.Time
	// Log reports a pass: what it deleted, or that a kind failed.
	Log func(result Result, err error)

	// Test seams; zero means the package constants.
	interval   time.Duration
	startDelay time.Duration
	batch      int
	maxBatches int
}

func (w *Worker) retention() time.Duration {
	if w.Retention == 0 {
		return DefaultRetention
	}
	return w.Retention
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now().UTC()
	}
	return time.Now().UTC()
}

func (w *Worker) batchFor(kind Kind) int {
	if w.batch > 0 {
		return w.batch
	}
	if kind == KindNotificationPublications {
		return publicationBatch
	}
	if kind == KindDraftUploads {
		return draftUploadBatch
	}
	return DefaultBatch
}

func (w *Worker) batchBudget() int {
	if w.maxBatches > 0 {
		return w.maxBatches
	}
	return DefaultMaxBatches
}

// RunOnce runs one pass over every kind, in Kinds order. A kind that fails is reported
// and the pass goes on with the next one.
func (w *Worker) RunOnce(ctx context.Context) (Result, error) {
	result := Result{Deleted: map[Kind]int{}}
	if w == nil || w.Store == nil {
		return result, errors.New("retention worker is not configured")
	}
	retention := w.retention()
	if !ValidRetention(retention) {
		return result, fmt.Errorf("retention %v is outside %v to %v", retention, MinRetention, MaxRetention)
	}
	now := w.now()
	cutoff := now.Add(-retention)
	var errs []error
	for _, kind := range Kinds {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		kindCutoff := cutoff
		if kind == KindDraftUploads {
			kindCutoff = now
		}
		if kind == KindReminderRecords {
			kindCutoff = now.Add(-ReminderRecordRetention)
		}
		if kind == KindActivity {
			kindCutoff = now.Add(-ActivityRetention)
		}
		deleted, err := w.prune(ctx, kind, kindCutoff)
		if deleted > 0 {
			result.Deleted[kind] = deleted
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", kind, err))
		}
	}
	return result, errors.Join(errs...)
}

// prune deletes one kind's expired records a batch at a time until a batch comes back
// short or the pass's budget for the kind is spent.
func (w *Worker) prune(ctx context.Context, kind Kind, cutoff time.Time) (int, error) {
	limit := w.batchFor(kind)
	total := 0
	for range w.batchBudget() {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		deleted, err := w.Store.PruneFinished(ctx, kind, cutoff, limit)
		total += deleted
		if err != nil || deleted < limit {
			return total, err
		}
	}
	return total, nil
}

// Run waits StartDelay (plus up to an Interval, drawn), then passes about every Interval
// (jittered) until ctx ends.
func (w *Worker) Run(ctx context.Context) {
	<-w.Start(ctx)
}

// Start is Run on a duework.Task: between passes no goroutine waits. The
// channel is closed once ctx ended and no pass runs.
func (w *Worker) Start(ctx context.Context) <-chan struct{} {
	delay := StartDelay + rand.N(Interval)
	next := func() time.Duration { return duework.Jitter(Interval) }
	if w.startDelay > 0 {
		delay = w.startDelay
	}
	if w.interval > 0 {
		interval := w.interval
		next = func() time.Duration { return interval }
	}
	task := duework.NewTask(ctx, func(ctx context.Context) time.Time {
		started := time.Now()
		result, err := w.RunOnce(ctx)
		if ctx.Err() == nil && w.Log != nil && (err != nil || result.Total() > 0) {
			w.Log(result, err)
		}
		return started.Add(next())
	})
	task.StartAt(time.Now().Add(delay))
	return task.Done()
}
