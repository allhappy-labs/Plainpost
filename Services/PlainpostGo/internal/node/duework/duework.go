// Package duework wakes a multi-mode process's per-tenant background workers
// only when they have work. One Dispatcher per process asks the database, in
// one statement, which of the tenants the process holds have work due and of
// which kinds, and wakes each tenant's workers of those kinds. A worker runs
// a Loop: a pass at start, then a pass on each wake (no closer than its gap)
// and a slow safety pass, instead of a pass on a fixed short tick. An idle
// tenant then costs no statement at all between safety passes.
//
// Single mode (one installation, no dispatcher) passes no wake signal, and
// every Loop ticks at its gap as the workers always did.
//
// A Loop runs on a Task: between passes it is a runtime timer and a wake
// listener, not a parked goroutine, so a held idle tenant costs its workers
// no goroutine at all.
//
// Signal, Loop and Task are the core's (core/engine/wake), aliased here; the
// tenant-keyed Dispatcher, Wakes and the kinds of work are the Node's.
package duework

import (
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/wake"
)

// Work is a set of kinds of a tenant's background work.
type Work uint32

// The kinds, one bit each. The values are the database's (plainpost_due_work_tenants).
const (
	// Jobs are scheduled jobs (scheduler.Worker), and failure notices owed.
	Jobs Work = 1 << iota
	// Calendar is calendar operations to dispatch or reconcile (calendar.Worker).
	Calendar
	// Rules is mail rule actions, existing-mail apply requests and Junk moves
	// that can be requeued (rules.Worker).
	Rules
	// Actions is foreground ingest actions (ingest.ActionWorker).
	Actions
	// BulkActions is bulk mail moves (ingest.BulkActionWorker).
	BulkActions
	// Events is notification events not relayed yet.
	Events
	// Snoozes is first snoozes waiting for their folder, and snoozes ended
	// within the folder sweep's window (snooze.FolderWorker).
	Snoozes
	// Invitations is calendar invitation jobs to reconcile
	// (calendar.InvitationReconciler).
	Invitations
	// Lifecycle is failure notices owed, and live snoozes of a paused or
	// suspended tenant to return (lifecyclework.Worker).
	Lifecycle
	// Recorded is a mailbox whose head receipt is a recorded mutation the
	// Node can drive now (the client API's recorded-mutation driver).
	Recorded
	// Trust is join offers whose MAC key or row is due to be pruned (the
	// trust watch, accounttrust.LocalAuthority).
	Trust
	// SearchRebuild is queued search rebuilds (search.Rebuilder).
	SearchRebuild
	// Attachments is attachment lifecycle work whose time came: a claim or
	// a publish whose lease expired, a blob due to be deleted (the
	// attachment repository's maintenance pass).
	Attachments
	// IngestHookRetries is ingest hooks that failed inside a page's commit
	// and wait to run again (NS-6; the ingest hook retry worker). The
	// database's function does not report this bit yet: adding it there is
	// a migration. A retry is written by the commit of the process that
	// holds the tenant, which wakes this kind itself (the repository's
	// OnIngestHookRetry), and the worker times its next pass to the
	// earliest retry due.
	IngestHookRetries

	kinds = iota
)

// All is every kind.
const All Work = 1<<kinds - 1

// Signal is one kind's wake for one tenant (wake.Signal). A nil *Signal never
// notifies (single mode).
type Signal = wake.Signal

// Loop paces one worker's passes (wake.Loop).
type Loop = wake.Loop

// DefaultSafety is a woken worker's safety interval (wake.DefaultSafety).
const DefaultSafety = wake.DefaultSafety

// Jitter spreads d over [0.75 d, 1.25 d) (wake.Jitter).
func Jitter(d time.Duration) time.Duration { return wake.Jitter(d) }

// Wakes are one tenant's wake signals, one per kind. A nil *Wakes has none
// (single mode).
type Wakes struct {
	signals [kinds]Signal
}

// NewWakes returns a tenant's wake signals.
func NewWakes() *Wakes {
	return &Wakes{}
}

// Wake notifies the worker of every kind in work.
func (w *Wakes) Wake(work Work) {
	if w == nil {
		return
	}
	for i := range w.signals {
		if work&(1<<i) != 0 {
			w.signals[i].Notify()
		}
	}
}

// Signal is the wake signal of kind, one of the kinds; nil for a nil *Wakes,
// so a Loop ticks.
func (w *Wakes) Signal(kind Work) *Signal {
	if w == nil {
		return nil
	}
	for i := range w.signals {
		if kind == 1<<i {
			return &w.signals[i]
		}
	}
	return nil
}
