package router

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Restart recovery (decision 4, router-v1): a `dispatching(node)` row last written before the writer core opened
// was interrupted after its request may have left, so it becomes `uncertain` and settles by replay; it is never
// dispatched Direct. The cutoff is the core's open time (Config.OpenedAt), the comparison strict (`updated_at <
// cutoff`), and it runs once per core process before the router's first dispatch, settle or drain: never per
// NodeClientStart, so the iPhone's foreground-only stop and start doesn't mark a dispatch still on the wire.
// An interrupted `dispatching(direct)` row is left as it is (ambiguous, never resent).

// ensureRecovered runs recovery the first time; false while it can't be written (the caller does nothing, and
// the next call tries again).
func (r *Router) ensureRecovered(ctx context.Context) bool {
	r.mu.Lock()
	done := r.recovered
	r.mu.Unlock()
	if done {
		return true
	}
	var out sqlite.MailIntentCountResult
	err := r.apply(ctx, sqlite.FamilyJournal, journalOp("RecoverInterruptedMailIntentDispatches", sqlite.RecoverInterruptedMailIntentDispatchesOp{
		DispatchedBefore: sqlite.TimeSeconds(r.cfg.OpenedAt), Now: r.seconds()}), &out)
	if err != nil {
		return false
	}
	if out.Count > 0 {
		r.changed()
	}
	r.mu.Lock()
	r.recovered = true
	r.mu.Unlock()
	return true
}

// Recover runs restart recovery now (at core open, before any client starts); later calls do nothing.
func (r *Router) Recover(ctx context.Context) bool { return r.ensureRecovered(ctx) }
