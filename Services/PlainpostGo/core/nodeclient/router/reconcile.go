package router

import (
	"context"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The approved-send reconciler (ServiceApprovedSendRouting.reconcile and ServiceApprovedSendReconciler; P6-r2).
// It runs on the host's afterTick only when the client's config sets approvedDelivery (the Mac; the iPhone never
// does). It moves every routed request whose row has settled:
//   - `sending` requests (only the few in flight) are read every time;
//   - `deliveryUncertain` requests (set by lease recovery on missing information) are found through their rows
//     instead: only send rows that became confirmed or failed after the watermark are looked at, so settled
//     history isn't re-read every tick. A possibly-sent request leaves deliveryUncertain only on its own
//     authoritative outcome.

// ApprovedSendReconciler remembers the newest send-row change it has seen. The first sweep of a process looks at
// all of them.
type ApprovedSendReconciler struct {
	router *Router

	mu        sync.Mutex
	watermark float64
}

// beforeAnyRow is the first sweep's watermark (Swift's .distantPast).
const beforeAnyRow = -1e18

// NewApprovedSendReconciler is a reconciler over r.
func NewApprovedSendReconciler(r *Router) *ApprovedSendReconciler {
	return &ApprovedSendReconciler{router: r, watermark: beforeAnyRow}
}

// Sweep runs one reconcile. The watermark is the newest row change actually seen, less a second of overlap (a row
// committed late with an earlier stamp is still read); it moves only when the read succeeded.
func (c *ApprovedSendReconciler) Sweep(ctx context.Context) {
	c.mu.Lock()
	after := c.watermark
	c.mu.Unlock()
	seen, ok := c.router.ReconcileApprovedSends(ctx, after)
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if seen > c.watermark {
		c.watermark = max(c.watermark, seen-1)
	}
}

// Watermark is the reconciler's current watermark (tests).
func (c *ApprovedSendReconciler) Watermark() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.watermark
}

// ReconcileApprovedSends is reconcile(store:router:changedAfter:): it moves every routed request whose row settled
// and returns the largest updated_at it saw (or changedAfter when none); ok false when the row read failed, so the
// caller keeps its watermark.
func (r *Router) ReconcileApprovedSends(ctx context.Context, changedAfter float64) (float64, bool) {
	if ids, err := r.cfg.Store.SendRequestIDsWithStatus(ctx, sqlite.RequestSending); err == nil {
		for _, id := range ids {
			r.ReconcileApprovedRequest(ctx, id)
		}
	}
	changed, err := r.cfg.Store.SendIntentsSettledAfter(ctx, changedAfter)
	if err != nil {
		return changedAfter, false
	}
	newest := changedAfter
	for _, record := range changed {
		newest = max(newest, record.UpdatedAt)
		id, err := r.cfg.Store.SendRequestIDForDelivery(ctx, record.OperationID)
		if err != nil || id == "" {
			continue
		}
		if request, found, err := r.cfg.Store.LoadSendRequest(ctx, id); err != nil || !found || request.Status != sqlite.RequestDeliveryUncertain {
			continue
		}
		r.ReconcileApprovedRequest(ctx, id)
	}
	return newest, true
}

// ReconcileApprovedRequest is reconcileRequest(id:): one routed request against its own row.
func (r *Router) ReconcileApprovedRequest(ctx context.Context, requestID string) {
	request, found, err := r.cfg.Store.LoadSendRequest(ctx, requestID)
	if err != nil || !found || request.DeliveryOperationID == "" ||
		(request.Status != sqlite.RequestSending && request.Status != sqlite.RequestDeliveryUncertain) {
		return
	}
	// Ask whether the router holds the row before reading it: a send that finishes in between is then read in its
	// final state.
	held := r.holding(request.DeliveryOperationID)
	record, err := r.cfg.Store.MailIntent(ctx, request.DeliveryOperationID)
	if err != nil || record == nil {
		return
	}
	if request.Status == sqlite.RequestDeliveryUncertain && record.State != sqlite.MailIntentConfirmed && record.State != sqlite.MailIntentFailed {
		return
	}
	r.applyApproved(ctx, record.State, record.Route, request.DeliveryOperationID, requestID, &held)
}
