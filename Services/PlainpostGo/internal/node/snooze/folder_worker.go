package snooze

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	policy "github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	// awaitingBatch is how many first snoozes one pass takes up.
	awaitingBatch = 16
	// sweepWindow is how long after a snooze ends the sweep still looks for its mail in the
	// folder. ReturnedBySnooze keeps the rules away from that mail for the same day.
	sweepWindow = 24 * time.Hour
	// sweepBatch is how many ended snoozes one pass sweeps, newest first: mail lands late in
	// the folder right after its snooze ended (a move still running), not hours later.
	sweepBatch = 32
	// slowSweepEvery and slowSweepBatch are the slow sweep: once an hour it rescues mail
	// still in the folder of a snooze that ended before the window (moves that ran out of
	// time in a long outage), a batch at a time, walking on from where the last pass stopped.
	slowSweepEvery = time.Hour
	slowSweepBatch = 64
)

type folderEnsuring interface {
	Ensure(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (string, error)
}

// errFolderWorkerSkip rolls back a pass's transaction for a snooze that changed meanwhile.
var errFolderWorkerSkip = errors.New("snooze: the snooze changed while the folder worker ran")

// FolderWorker finishes an account's first snooze: it creates and syncs the Snoozed folder
// (provider I/O, outside any transaction), then queues the moves. A refusal fails the job
// with the reason, which every device shows. Its sweep moves mail that landed in the folder
// after its snooze ended back to the Inbox.
//
// An account that never snoozes costs two indexed queries per pass and no provider work.
type FolderWorker struct {
	Snoozes SnoozeStore
	Ensurer folderEnsuring
	Actions Actions
	Jobs    FeatureJobs
	Tx      TxRunner
	Status  ActionStatus     // the sweep's in-flight check; nil turns the sweep off
	Now     func() time.Time // the sweep's window; nil turns the sweep off
	// wake is the nudge; a running Start listens on it.
	wake duework.Signal

	// The slow sweep's walk (passes only, never two at once): where it stopped, and when it last ran.
	slowCursor postgres.SnoozeCursor
	slowLast   time.Time
	// ensurePanics counts each mailbox's folder setups that panicked in a row,
	// and sweepPanics each ended snooze's sweeps: after safego.DefaultStrikes
	// the snooze is refused, or the ended snooze left out of the sweeps, so a
	// poison item never loops (OPS-2).
	ensurePanics safego.Strikes[panicKey]
	sweepPanics  safego.Strikes[panicKey]
	// sweeping is whether the last sweep found a snooze within its window
	// (passes only): the worker then keeps passing every FolderPass on its
	// own until the window has passed, as the dispatcher wakes it only when a
	// snooze has just ended.
	sweeping bool
}

func NewFolderWorker(snoozes SnoozeStore, ensurer folderEnsuring, actions Actions, jobs FeatureJobs, tx TxRunner) *FolderWorker {
	return &FolderWorker{Snoozes: snoozes, Ensurer: ensurer, Actions: actions, Jobs: jobs, Tx: tx}
}

// panicKey is a mail account's mailbox, or an ended snooze (job set), for the panic counts.
type panicKey struct {
	account identity.AccountID
	logical identity.LogicalMailboxID
	job     string
}

// ensure is Ensurer.Ensure, with a panic as a failure worth retrying, until the mailbox's
// setups panicked safego.DefaultStrikes times in a row: then a refusal, which fails the
// snooze with the ordinary refusal reason.
func (w *FolderWorker) ensure(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (string, error) {
	var folder string
	err := safego.Call(safego.SnoozeFolders, func() error {
		var err error
		folder, err = w.Ensurer.Ensure(ctx, account, logical)
		return err
	})
	if w.ensurePanics.Record(panicKey{account: account, logical: logical}, err) {
		return "", ErrFolderRefused
	}
	return folder, err
}

// sweep runs sweepOne for snooze unless its sweeps panicked safego.DefaultStrikes times in a
// row; a panic is its failure.
func (w *FolderWorker) sweep(snooze postgres.Snooze, sweepOne func() error) error {
	key := panicKey{account: snooze.AccountID, job: snooze.JobID}
	if w.sweepPanics.Out(key) {
		return nil
	}
	err := safego.Call(safego.SnoozeFolders, sweepOne)
	w.sweepPanics.Record(key, err)
	return err
}

// Nudge asks for a pass now (OnScheduled calls it after its transaction's work is queued).
func (w *FolderWorker) Nudge() { w.wake.Notify() }

// RunOnce takes up the first snoozes waiting for their folder. A folder still syncing, or
// trouble worth retrying, waits for the next pass; a refusal fails the snooze and its job
// with the reason, with nothing moved. Each mail account's folder is ensured once per pass
// (the ensurer can wait up to its timeout for a first sync), and its answer serves every
// snooze of that account, so one slow mailbox costs one wait. One snooze's trouble doesn't
// hold back the others; the errors are joined.
func (w *FolderWorker) RunOnce(ctx context.Context) error {
	waiting, err := w.Snoozes.AwaitingFolderSnoozes(ctx, awaitingBatch)
	if err != nil {
		return err
	}
	type mailbox struct {
		account identity.AccountID
		logical identity.LogicalMailboxID
	}
	type ensured struct {
		folder string
		err    error
	}
	answers := map[mailbox]ensured{}
	var errs []error
	for _, snooze := range waiting {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := mailbox{account: snooze.AccountID, logical: snooze.LogicalMailbox}
		answer, asked := answers[key]
		if !asked {
			answer.folder, answer.err = w.ensure(ctx, snooze.AccountID, snooze.LogicalMailbox)
			answers[key] = answer
		}
		switch policy.DecideFirstSnooze(answer.err) {
		case policy.FirstSnoozeRefuse:
			if err := w.refuse(ctx, snooze, answer.err.Error()); err != nil {
				errs = append(errs, err)
			}
		case policy.FirstSnoozeWait:
			continue // not ready yet, or transient: the next pass tries again
		case policy.FirstSnoozeStart:
			if err := w.start(ctx, snooze, answer.folder); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// refuse fails the snooze and its job with the reason. A job no longer scheduled (it came due,
// or was cancelled) keeps its own course: the return of a snooze that never got its folder
// ends with nothing moved.
func (w *FolderWorker) refuse(ctx context.Context, snooze postgres.Snooze, reason string) error {
	err := w.Tx.Transact(ctx, func(tx pgx.Tx) error {
		moved, err := w.Snoozes.SetSnoozeState(ctx, tx, snooze.AccountID, snooze.JobID, postgres.SnoozeFailed, postgres.SnoozeAwaitingFolder)
		if err != nil {
			return err
		}
		if !moved {
			return errFolderWorkerSkip
		}
		failed, err := w.Jobs.FailScheduledJobInTx(ctx, tx, snooze.AccountID, snooze.JobID, reason)
		if err != nil {
			return err
		}
		if !failed {
			return errFolderWorkerSkip
		}
		return nil
	})
	if errors.Is(err, errFolderWorkerSkip) {
		return nil
	}
	return err
}

// start makes the snooze active in its folder and queues the moves, in one transaction.
func (w *FolderWorker) start(ctx context.Context, snooze postgres.Snooze, folder string) error {
	err := w.Tx.Transact(ctx, func(tx pgx.Tx) error {
		moved, err := w.Snoozes.SetSnoozeState(ctx, tx, snooze.AccountID, snooze.JobID, postgres.SnoozeActive, postgres.SnoozeAwaitingFolder)
		if err != nil {
			return err
		}
		if !moved {
			return errFolderWorkerSkip
		}
		if err := w.Snoozes.SetSnoozeFolder(ctx, tx, snooze.AccountID, snooze.JobID, folder); err != nil {
			return err
		}
		snooze.FolderPath = folder
		return enqueueSnoozeMoves(ctx, tx, w.Actions, snooze, folder)
	})
	if errors.Is(err, errFolderWorkerSkip) {
		return nil
	}
	return err
}

// RescueOnce sweeps the snoozes that ended in the last day, newest first: mail the projection
// now shows in the folder goes back to the Inbox (sweepSnooze). A snooze-in move already
// running when a rescue ran can land there afterwards, and a return or rescue can have read a
// folder not yet synced. Nothing is queued while any of a snooze's own actions is in flight.
// One snooze's trouble doesn't hold back the others; the errors are joined.
func (w *FolderWorker) RescueOnce(ctx context.Context) error {
	if w.Status == nil || w.Now == nil {
		return nil
	}
	finished, err := w.Snoozes.RecentlyFinishedSnoozes(ctx, w.Now().Add(-sweepWindow), sweepBatch)
	if err != nil {
		return err
	}
	w.sweeping = len(finished) > 0
	var errs []error
	for _, snooze := range finished {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := w.sweep(snooze, func() error {
			_, err := sweepSnooze(ctx, w.Tx, w.Snoozes, w.Status, w.Actions, snooze, w.Now())
			return err
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// SlowRescueOnce sweeps a batch of the snoozes that ended before the sweep's window and still
// have mail in their folder (StrandedSnoozes), going on from where the last pass stopped and
// starting over from the newest once it reached the oldest. A snooze it queues a rescue for
// is touched, back into the window: the rules and new-mail pushes leave that mail alone as
// for any return, and RescueOnce follows it up. A copy whose rescues keep failing is spaced
// and capped by queueRescue, so it never holds the walk.
func (w *FolderWorker) SlowRescueOnce(ctx context.Context) error {
	if w.Status == nil || w.Now == nil {
		return nil
	}
	stranded, err := w.Snoozes.StrandedSnoozes(ctx, w.Now().Add(-sweepWindow), w.slowCursor, slowSweepBatch)
	if err != nil {
		return err
	}
	if len(stranded) < slowSweepBatch {
		w.slowCursor = postgres.SnoozeCursor{} // the walk reached the oldest: start over
	} else {
		last := stranded[len(stranded)-1]
		w.slowCursor = postgres.SnoozeCursor{UpdatedAt: last.UpdatedAt, AccountID: last.AccountID, JobID: last.JobID}
	}
	var errs []error
	for _, snooze := range stranded {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := w.sweep(snooze, func() error { return w.rescueStranded(ctx, snooze) }); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (w *FolderWorker) rescueStranded(ctx context.Context, s postgres.Snooze) error {
	_, err := sweepSnoozeThen(ctx, w.Tx, w.Snoozes, w.Status, w.Actions, s, w.Now(), func(tx pgx.Tx) error {
		return w.Snoozes.TouchEndedSnoozeInTx(ctx, tx, s.AccountID, s.JobID)
	})
	return err
}

// slowRescueDue reports whether the slow sweep is due, and marks it run.
func (w *FolderWorker) slowRescueDue() bool {
	if w.Now == nil {
		return false
	}
	now := w.Now()
	if !w.slowLast.IsZero() && now.Sub(w.slowLast) < slowSweepEvery {
		return false
	}
	w.slowLast = now
	return true
}

// Run is Start that returns once the worker stopped.
func (w *FolderWorker) Run(ctx context.Context, wake *duework.Signal) {
	<-w.Start(ctx, wake)
}

// Start passes at once, then on every nudge (at once) until ctx ends, on a
// duework.Loop: no goroutine waits between passes. Without wake (single mode)
// it also passes every FolderPass. With it (multi mode) it passes when the
// dispatcher finds a first snooze waiting for its folder or a snooze that has
// just ended (duework.Snoozes), no sooner than FolderPass after the last
// pass; every FolderPass while a snooze is within the sweep's window; and at
// FolderSafety (jittered), which also paces the hourly slow sweep. The
// channel is closed once it stopped.
func (w *FolderWorker) Start(ctx context.Context, wake *duework.Signal) <-chan struct{} {
	return duework.Loop{Wake: wake, Nudge: &w.wake, Gap: FolderPass, Safety: FolderSafety}.Start(ctx, safego.Pass(safego.SnoozeFolders, func(ctx context.Context) time.Duration {
		if err := w.RunOnce(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("node snooze folder worker", "error_class", "first_snooze_pass_failed")
		}
		if err := w.RescueOnce(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("node snooze folder worker", "error_class", "sweep_failed")
		}
		if w.slowRescueDue() {
			if err := w.SlowRescueOnce(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("node snooze folder worker", "error_class", "slow_sweep_failed")
			}
		}
		if w.sweeping {
			return FolderPass
		}
		return 0
	}))
}
