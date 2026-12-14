package calendar

import (
	"context"
	"errors"
	duework "github.com/allhappy-labs/plainpost/services/core/engine/wake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"sync/atomic"
	"time"
)

type InvitationTarget struct {
	Connection Connection
	Collection Collection
	Resource   Resource
}
type InvitationReconciliationStore interface {
	PendingInvitationJobs(context.Context, identity.AccountID) ([]Invitation, error)
	InvitationTarget(context.Context, identity.AccountID, Invitation) (InvitationTarget, error)
	ClaimInvitationJob(context.Context, identity.AccountID, string) (Invitation, bool, error)
	FinishInvitationJob(context.Context, identity.AccountID, string, string, *InvitationResult) error
}

// InvitationResult binds the returned provider representation to the exact
// generation and ETag that authorized the write.
type InvitationResult struct {
	Target   InvitationTarget
	Resource Resource
}
type InvitationReconciler struct {
	Authority func(context.Context, Connection) error
	Store     InvitationReconciliationStore
	Factory   ProviderFactory
	Apply     func(Resource, Invitation) ([]byte, error)
	// ErrorLog receives bounded failure codes; never provider bodies.
	ErrorLog func(phase, code string)
	// Wake, when set (multi mode), is the dispatcher's signal for a pending
	// job (duework.Invitations): the reconciler passes on it instead of every
	// 30 s.
	Wake *duework.Signal

	// paused keeps RunOnce from claiming (a hand-over's drain) and inFlight
	// counts the passes under way, as on Worker.
	paused   atomic.Bool
	inFlight atomic.Int64
}

// ReconcilableInvitation reports whether an invitation could ever be applied to
// a linked attendee copy. Untrusted, informational and superseded invitations
// are never reconciliation work; their response eligibility is unaffected.
func ReconcilableInvitation(v Invitation) bool {
	if !v.Trusted || !schedulingMethod(v.Method) || v.State == "superseded" || v.State == "informational" {
		return false
	}
	return v.State != "unresolved" || v.Method == "REPLY" && v.ReviewReason == "target_pending"
}

// errReconcileSkipped marks a claimed job that cannot be reconciled. It settles
// terminally as skipped and never changes the public invitation state.
var errReconcileSkipped = errors.New("calendar_reconcile_skipped")

// reconcileOutcome maps one reconciliation attempt to its durable job state.
// Only a genuine conflict of a trusted update against a linked copy, or an
// attempted write whose outcome is unknown, requires review. Work proven not
// dispatched returns to pending for a later tick.
func reconcileOutcome(err error) string {
	switch {
	case err == nil:
		return "done"
	case errors.Is(err, errReconcileSkipped):
		return "skipped"
	}
	if cause, ok := undispatched(err); ok {
		if errors.Is(cause, ErrConflict) || errors.Is(cause, ErrStaleGeneration) {
			return "review"
		}
		return "pending"
	}
	if errors.Is(err, errReconcileNotDispatched) {
		return "pending"
	}
	return "review"
}

// errReconcileNotDispatched wraps failures before any provider mutation.
var errReconcileNotDispatched = errors.New("calendar_reconcile_not_dispatched")

// RunOnce is a separate durable job executor. A job is fenced to uncertain
// before external I/O so an interrupted write cannot silently replay after a
// restart.
// Pause keeps the reconciler from claiming more jobs, or lets it again.
func (r *InvitationReconciler) Pause(paused bool) {
	if r != nil {
		r.paused.Store(paused)
	}
}

// InFlight counts the passes under way, as Worker.InFlight does.
func (r *InvitationReconciler) InFlight() int64 {
	if r == nil {
		return 0
	}
	return r.inFlight.Load()
}

func (r *InvitationReconciler) RunOnce(ctx context.Context, a identity.AccountID) error {
	if r == nil || r.Store == nil || r.Factory == nil || r.Apply == nil || a.IsZero() {
		return ErrInvalid
	}
	r.inFlight.Add(1)
	defer r.inFlight.Add(-1)
	if r.paused.Load() {
		return nil
	}
	rows, err := r.Store.PendingInvitationJobs(ctx, a)
	if err != nil {
		return err
	}
	for _, pending := range rows {
		if r.paused.Load() {
			return nil
		}
		v, claimed, err := r.Store.ClaimInvitationJob(ctx, a, string(pending.ID))
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		result, err := r.reconcile(ctx, a, v)
		state := reconcileOutcome(err)
		if state != "done" {
			result = nil
		}
		if err := r.Store.FinishInvitationJob(ctx, a, string(v.ID), state, result); err != nil {
			return err
		}
	}
	return nil
}
func (r *InvitationReconciler) reconcile(ctx context.Context, a identity.AccountID, v Invitation) (*InvitationResult, error) {
	if !ReconcilableInvitation(v) {
		return nil, errReconcileSkipped
	}
	target, err := r.Store.InvitationTarget(ctx, a, v)
	if errors.Is(err, ErrNotFound) {
		// No linked attendee copy: nothing to reconcile.
		return nil, errReconcileSkipped
	}
	if err != nil && !errors.Is(err, ErrConflict) {
		return nil, errors.Join(errReconcileNotDispatched, err)
	}
	if err != nil {
		return nil, err
	}
	if target.Connection.Account != a || !target.Connection.Enabled || target.Connection.Kind != "caldav" || target.Collection.Scheduling || !target.Collection.Writable || target.Resource.ProviderID == "" || target.Resource.Revision == "" || target.Resource.Deleted {
		// Provider- or server-owned scheduling and read-only copies are not
		// Plainpost reconciliation targets.
		return nil, errReconcileSkipped
	}
	p, err := r.Factory(ctx, target.Connection)
	if err != nil {
		return nil, errors.Join(errReconcileNotDispatched, err)
	}
	current, err := p.Get(ctx, target.Collection, target.Resource.ProviderID)
	if err != nil {
		return nil, errors.Join(errReconcileNotDispatched, err)
	}
	current, err = bindInvitationResource(current, target)
	if err != nil || current.Revision != target.Resource.Revision {
		return nil, ErrConflict
	}
	data, err := r.Apply(current, v)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalid) {
		// The linked copy has no matching component or attendee to update.
		return nil, errReconcileSkipped
	}
	if err != nil {
		return nil, err
	}
	current.Data = data
	ctx = WithDispatchFence(ctx, func(ctx context.Context) error {
		fresh, e := r.Store.InvitationTarget(ctx, a, v)
		if e != nil {
			return e
		}
		if fresh.Connection != target.Connection || fresh.Collection != target.Collection || fresh.Resource.ProviderID != target.Resource.ProviderID || fresh.Resource.Revision != target.Resource.Revision {
			return ErrConflict
		}
		if reader, ok := r.Store.(ResponseInvitationStore); ok {
			latest, e := reader.ResponseInvitation(ctx, a, v.ID)
			if e != nil {
				return e
			}
			// This job's own claim projects the invitation as unresolved; only a
			// changed revision, lost trust, or supersession blocks the write.
			if latest.Revision != v.Revision || !latest.Trusted || latest.State == "superseded" || latest.State == "informational" {
				return ErrConflict
			}
		}
		if r.Authority != nil {
			return r.Authority(ctx, fresh.Connection)
		}
		return nil
	})
	if e := CheckDispatchFence(ctx); e != nil {
		return nil, e
	}
	authoritative, err := p.Put(ctx, target.Collection, current, target.Resource.Revision)
	if err != nil {
		return nil, err
	}
	authoritative, err = bindInvitationResource(authoritative, target)
	if err != nil {
		return nil, err
	}
	return &InvitationResult{Target: target, Resource: authoritative}, nil
}
func bindInvitationResource(v Resource, target InvitationTarget) (Resource, error) {
	if v.Account.IsZero() {
		v.Account = target.Connection.Account
	}
	if v.Kind == "" {
		v.Kind = target.Connection.Kind
	}
	if v.Account != target.Connection.Account || v.Connection != target.Connection.ID || v.Calendar != target.Collection.ID || v.ProviderID != target.Resource.ProviderID || v.Kind != target.Connection.Kind || v.Revision == "" || v.Deleted || len(v.Data) > 2<<20 {
		return Resource{}, ErrConflict
	}
	return v, nil
}
func (r *InvitationReconciler) Run(ctx context.Context, a identity.AccountID) {
	<-r.Start(ctx, a)
}

// Start runs RunOnce at once and then every 30 s, or with Wake on each wake
// (no sooner than 30 s after the last pass, a job left pending is retried at
// that pace) and at the safety interval, until ctx ends, on a duework.Loop:
// no goroutine waits between passes. The channel is closed once it stopped.
func (r *InvitationReconciler) Start(ctx context.Context, a identity.AccountID) <-chan struct{} {
	return duework.Loop{Wake: r.Wake, Gap: 30 * time.Second}.Start(ctx, func(ctx context.Context) time.Duration {
		logCalendarErrors(r.ErrorLog, "reconcile", r.RunOnce(ctx, a))
		return 0
	})
}
