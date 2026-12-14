package calendar

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	duework "github.com/allhappy-labs/plainpost/services/core/engine/wake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	// MaxReconcileAttempts is how many reads an uncertain write gets; it is never
	// claimed after that.
	MaxReconcileAttempts = 12
	// ConfirmationAbandonedCode is persisted only after the final read-back
	// completed without proof. Claims increment the attempt count before the read.
	ConfirmationAbandonedCode = "confirmation_abandoned"

	workerName        = "calendar-delivery"
	workerInterval    = time.Second
	workerClaimsLimit = 32
	// An admitted phase transition is always recorded, even during shutdown.
	workerRecordTimeout = 5 * time.Second
	workerOpTimeout     = 60 * time.Second
	// createRedispatchAfterReads is how many reads must miss an uncertain create
	// before it is written again. Leases back off, so these span minutes: well past
	// any request still on its way. The derived identity makes the write safe: if the
	// first one landed after all, the provider refuses this one and the event is read.
	createRedispatchAfterReads = 3
)

// Worker owns pending calendar operations: leases, generation and authority
// checks, reconciliation, and external dispatch. Calendar writes and SMTP
// submissions are separate durable phases. Only CanDispatch states are ever
// sent; in-flight or uncertain phases are reconciled, never retransmitted.
type Worker struct {
	Service *ResponseService
	Mail    MailSubmitter
	// Reconcile proves from a provider read-back that the frozen write applied.
	Reconcile func(Resource, OperationRecord) bool
	// InspectCreate reads a created event's projected ID and any conference
	// failure from the provider's copy.
	InspectCreate CreateInspector
	// RefreshCreate publishes a confirmed create to the projection, best effort:
	// the next sync would find it anyway.
	RefreshCreate func(context.Context, OperationRecord) error
	// Checkpoint is a crash-injection seam at each external boundary.
	Checkpoint func(string) error
	// Now is the lease clock; nil uses wall time.
	Now func() time.Time
	// ErrorLog receives bounded failure codes; never provider bodies.
	ErrorLog func(phase, code string)
	// GaveUp hears, once, of an operation this worker stops reading back for good
	// (GivenUp): its outcome stays unknown, and nothing writes it again.
	GaveUp func(OperationRecord)
	// Wake, in multi mode, is the tenant's calendar wake from the due-work
	// dispatcher: Run passes at start, on each wake (at most every second) and at
	// the safety interval. Nil: a pass every second.
	Wake *duework.Signal

	// paused keeps RunOnce from claiming (a hand-over's drain) and inFlight
	// counts the passes under way; see Pause and InFlight. Plain integers used
	// atomically, not atomic types: a restart's tests copy a Worker, and the copy
	// starts as this one stands.
	paused   int32
	inFlight int32
}

// Pause keeps the worker from claiming more operations, or lets it again. The
// operation being processed goes on: cancelling an SMTP submission records it as
// uncertain. Pending operations wait, durably.
func (w *Worker) Pause(paused bool) {
	if w != nil {
		var value int32
		if paused {
			value = 1
		}
		atomic.StoreInt32(&w.paused, value)
	}
}

// InFlight counts the passes under way, each of which may hold an operation. A
// pass counts itself before it looks at the gate, so once Pause(true) has
// returned, a zero here stays zero.
func (w *Worker) InFlight() int64 {
	if w == nil {
		return 0
	}
	return int64(atomic.LoadInt32(&w.inFlight))
}

// logRunError reports each failure of one worker pass as a bounded code.
func (w *Worker) logRunError(err error) {
	logCalendarErrors(w.ErrorLog, "delivery", err)
}

func logCalendarErrors(log func(string, string), phase string, err error) {
	if log == nil || err == nil {
		return
	}
	errs := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs = joined.Unwrap()
	}
	seen := map[string]bool{}
	for _, e := range errs {
		code := CalendarErrorCode(e)
		if !seen[code] {
			seen[code] = true
			log(phase, code)
		}
	}
}

// CalendarErrorCode maps an error to a bounded, provider-free code for logs.
func CalendarErrorCode(err error) string {
	var retry RetryableError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "cancelled"
	case errors.Is(err, ErrTrustChanged):
		return "trust_changed"
	case errors.Is(err, ErrStaleGeneration):
		return "stale_generation"
	case errors.Is(err, ErrRemapRequired):
		return "remap_required"
	case errors.Is(err, ErrConflict):
		return "conflict"
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ErrInvalid):
		return "invalid"
	case errors.Is(err, ErrSchedulingUnavailable):
		return "scheduling_unavailable"
	case errors.As(err, &retry):
		return "provider_backoff"
	}
	return "provider_unavailable"
}

func (w *Worker) checkpoint(at string) error {
	if w.Checkpoint != nil {
		return w.Checkpoint(at)
	}
	return nil
}

// Run processes durable work until ctx ends. It never abandons a started phase
// transition: results are recorded with a bounded, cancellation-free context.
func (w *Worker) Run(ctx context.Context) error {
	done, err := w.Start(ctx)
	if err != nil {
		return err
	}
	<-done
	return nil
}

// Start is Run on a duework.Loop: no goroutine waits between passes, and the
// channel is closed once the worker stopped.
func (w *Worker) Start(ctx context.Context) (<-chan struct{}, error) {
	if w == nil || w.Service == nil || w.Service.Store == nil {
		return nil, ErrInvalid
	}
	return duework.Loop{Wake: w.Wake, Gap: workerInterval}.Start(ctx, func(ctx context.Context) time.Duration {
		w.logRunError(w.RunOnce(ctx))
		return 0
	}), nil
}

// RunOnce claims and processes currently due work. One failing operation never
// prevents the others from making progress.
func (w *Worker) RunOnce(ctx context.Context) error {
	if w == nil || w.Service == nil || w.Service.Store == nil {
		return ErrInvalid
	}
	atomic.AddInt32(&w.inFlight, 1)
	defer atomic.AddInt32(&w.inFlight, -1)
	var errs []error
	for claimed := 0; claimed < workerClaimsLimit && ctx.Err() == nil && atomic.LoadInt32(&w.paused) == 0; {
		now := time.Now()
		if w.Now != nil {
			now = w.Now()
		}
		ops, e := w.Service.Store.ClaimPending(ctx, workerName, now)
		if e != nil {
			errs = append(errs, e)
			break
		}
		if len(ops) == 0 {
			break
		}
		for _, o := range ops {
			claimed++
			if ctx.Err() != nil {
				break
			}
			attempt, cancel := context.WithTimeout(ctx, workerOpTimeout)
			if e := w.process(attempt, o); e != nil {
				errs = append(errs, e)
			}
			cancel()
		}
	}
	return errors.Join(errs...)
}

func (w *Worker) process(ctx context.Context, o OperationRecord) error {
	if o.Frozen == nil || o.Account.IsZero() || o.Generation != o.Command.Generation {
		return ErrInvalid
	}
	wasConfirmed := o.Receipt.Calendar == "confirmed"
	switch {
	case CanDispatch(o.Receipt.Calendar):
		if e := w.dispatchCalendar(ctx, &o); e != nil {
			return e
		}
	case o.Receipt.Calendar == "in_flight" || o.Receipt.Calendar == "uncertain":
		// An expired in-flight lease is reconciliation work, never permission to
		// write again: the original request may still reach the provider.
		e := w.reconcileCalendar(ctx, &o)
		if GivenUp(o) && o.Receipt.Code == ConfirmationAbandonedCode && w.GaveUp != nil {
			// This was its last read-back: the claim never returns it.
			w.GaveUp(o)
		}
		if e != nil {
			return e
		}
	}
	if o.Command.Create != nil && !wasConfirmed && o.Receipt.Calendar == "confirmed" && w.RefreshCreate != nil {
		logCalendarErrors(w.ErrorLog, "create_refresh", w.RefreshCreate(ctx, o))
	}
	if o.Receipt.Calendar != "confirmed" || o.Receipt.Owner != "email" {
		return nil
	}
	switch {
	case CanDispatch(o.Receipt.Delivery):
		return w.dispatchMail(ctx, &o)
	case o.Receipt.Delivery == "in_flight":
		// SMTP acceptance cannot be read back. Unknown stays uncertain.
		next := o.Receipt
		next.Delivery, next.Code, next.SentCopy = "uncertain", "acceptance_unknown", "unknown"
		return w.advance(ctx, &o, next)
	}
	return nil
}

// fence rechecks account/trust, connection generation, target collection and
// owner, invitation revision, and (for mail) the mapped mailbox authority.
func (w *Worker) fence(ctx context.Context, o OperationRecord, mail bool) (Connection, error) {
	s := w.Service
	if e := ctx.Err(); e != nil {
		return Connection{}, e
	}
	f := o.Frozen
	c, e := s.connection(ctx, o.Account, o.Command)
	if e != nil {
		return c, e
	}
	if c.AttendeeAddress != f.Attendee {
		return c, ErrConflict
	}
	if mailOwned(o) && c.SendingMailbox != f.SendingMailbox {
		// Removing the sending provider account clears the connection's
		// mailbox: frozen mail waits for a remap rather than failing.
		if c.SendingMailbox == (identity.LogicalMailboxID{}) {
			return c, ErrRemapRequired
		}
		return c, ErrConflict
	}
	if s.Authority == nil || f.TrustEpoch == 0 {
		return c, ErrSchedulingUnavailable
	}
	if e = s.Authority(WithTrustEpoch(ctx, f.TrustEpoch), o.Account, f.TrustEpoch, c, mail); e != nil {
		return c, e
	}
	cols, e := s.Store.Collections(ctx, o.Account, []CalendarID{f.Target.ID})
	if e != nil {
		return c, e
	}
	if len(cols) != 1 || cols[0].Connection != c.ID || !cols[0].Writable || cols[0].ProviderID != f.Target.ProviderID || deliveryOwner(c, cols[0]) != o.Receipt.Owner {
		return c, ErrConflict
	}
	if o.Command.Response != nil && o.Command.Invitation == "" {
		// A Google attendee's own answer: the provider owns delivery and the prepared write names its attendee.
		if o.Receipt.Owner != "google" || !strings.EqualFold(f.Attendee, c.AttendeeAddress) {
			return c, ErrConflict
		}
	} else if o.Command.Response != nil {
		v, e := s.invitation(ctx, o.Account, o.Command)
		if e != nil {
			return c, e
		}
		if v.Revision != f.InvitationRevision || v.AttendeeAddress != f.Attendee {
			return c, ErrConflict
		}
	}
	return c, nil
}

// dispatchFence is the final in-lane check: the durable receipt must still be
// the exact in-flight claim this worker recorded.
func (w *Worker) dispatchFence(o *OperationRecord, mail bool) func(context.Context) error {
	return func(ctx context.Context) error {
		if _, e := w.fence(ctx, *o, mail); e != nil {
			return e
		}
		latest, e := w.Service.Store.Operation(ctx, o.Account, o.Command.OperationID)
		if e != nil {
			return e
		}
		if latest.Receipt != o.Receipt {
			return ErrConflict
		}
		return nil
	}
}

func (w *Worker) advance(ctx context.Context, o *OperationRecord, next Receipt) error {
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), workerRecordTimeout)
	defer cancel()
	if e := w.Service.Store.AdvanceOperation(save, o.Account, o.Command.OperationID, o.Receipt, next); e != nil {
		return e
	}
	o.Receipt = next
	return nil
}

// settle records a dispatch result. If a concurrent claim already marked the
// same in-flight phase for reconciliation, a definitive result is applied from
// that uncertain state; it can never return to pending.
func (w *Worker) settle(ctx context.Context, o *OperationRecord, next Receipt) error {
	e := w.advance(ctx, o, next)
	if !errors.Is(e, ErrConflict) {
		return e
	}
	read, cancel := context.WithTimeout(context.WithoutCancel(ctx), workerRecordTimeout)
	latest, readErr := w.Service.Store.Operation(read, o.Account, o.Command.OperationID)
	cancel()
	if readErr != nil {
		return e
	}
	calendarRace := o.Receipt.Calendar == "in_flight" && latest.Receipt.Calendar == "uncertain" && next.Calendar != "pending"
	deliveryRace := o.Receipt.Delivery == "in_flight" && latest.Receipt.Delivery == "uncertain" && (next.Delivery == "confirmed" || next.Delivery == "failed")
	o.Receipt = latest.Receipt
	if !calendarRace && !deliveryRace {
		return e
	}
	return w.advance(ctx, o, next)
}

// blocked records why a phase was not dispatched. A missing mailbox mapping
// keeps the phase pending as remap-required; lost trust, generation, or a stale
// intent fails it. Transient causes return a known-undispatched claim to pending.
func (w *Worker) blocked(ctx context.Context, o *OperationRecord, mail bool, cause error) error {
	phase := o.Receipt.Calendar
	if mail {
		phase = o.Receipt.Delivery
	}
	state, code, transient := StepState("pending"), "", false
	switch {
	case errors.Is(cause, ErrRemapRequired):
		code = "remap_required"
	case errors.Is(cause, ErrRecipientLimit):
		state, code = "failed", "recipient_limit"
	case errors.Is(cause, ErrTrustChanged):
		state, code = "failed", "trust_changed"
	case errors.Is(cause, ErrStaleGeneration):
		state, code = "failed", "stale_generation"
	case errors.Is(cause, ErrConflict), errors.Is(cause, ErrNotFound):
		state, code = "failed", "conflict"
	default:
		// Transient (cancellation, readiness, storage): retry after the lease.
		if phase != "in_flight" {
			return cause
		}
		code, transient = o.Receipt.Code, true
	}
	next := o.Receipt
	if mail {
		next.Delivery = state
	} else {
		next.Calendar = state
		if state == "failed" && next.Delivery == "pending" {
			next.Delivery = "not_needed"
		}
	}
	next.Code = code
	if next != o.Receipt {
		if e := w.settle(ctx, o, next); e != nil {
			return e
		}
	}
	if transient {
		return cause
	}
	return nil
}

func (w *Worker) dispatchCalendar(ctx context.Context, o *OperationRecord) error {
	if !CanDispatch(o.Receipt.Calendar) {
		return ErrConflict
	}
	f := o.Frozen
	mail := mailOwned(*o)
	c, e := w.fence(ctx, *o, mail)
	if e != nil {
		return w.blocked(ctx, o, false, e)
	}
	p, e := w.Service.ProviderFactory(ctx, c)
	if e != nil {
		return e
	}
	col, e := currentCollection(ctx, p, f.Target)
	if errors.Is(e, ErrConflict) || e == nil && deliveryOwner(c, col) != o.Receipt.Owner {
		// Never switch delivery owner mid-command.
		return w.blocked(ctx, o, false, ErrConflict)
	}
	if e != nil {
		return e
	}
	current, e := p.Get(ctx, col, f.Source.ProviderID)
	landed := false
	switch {
	case f.Source.Revision == "" && errors.Is(e, ErrNotFound):
	case e != nil:
		return e
	case o.Command.Create != nil:
		// A create being written again whose first write landed late: read it.
		landed = true
	case f.Source.Revision == "" || current.Deleted || current.Revision != f.Source.Revision:
		return w.blocked(ctx, o, false, ErrConflict)
	}
	next := o.Receipt
	next.Calendar, next.Code = "in_flight", ""
	if e = w.advance(ctx, o, next); e != nil {
		return e
	}
	if landed {
		return w.reconcileCreate(ctx, o, o.ReconcileAttempts == 0)
	}
	if e = w.checkpoint("before_provider"); e != nil {
		return e
	}
	dispatch := WithDispatchFence(WithTrustEpoch(ctx, f.TrustEpoch), w.dispatchFence(o, mail))
	var written Resource
	// earlier: this life's first write found the event there, so an earlier life,
	// pruned from the journal, made it and already invited its guests.
	earlier := false
	if o.Command.Create != nil {
		creator, ok := p.(EventCreator)
		if !ok {
			e = &NotDispatchedError{Err: ErrSchedulingUnavailable}
		} else {
			written, e = creator.Create(dispatch, f.Target, f.Prepared)
			if errors.Is(e, ErrAlreadyCreated) {
				e, earlier = nil, o.ReconcileAttempts == 0
			}
		}
	} else if o.Command.Response != nil && o.Receipt.Owner != "email" {
		owned, ok := p.(PreparedResponseProvider)
		if !ok {
			e = &NotDispatchedError{Err: ErrSchedulingUnavailable}
		} else {
			written, e = owned.RespondPrepared(dispatch, f.Target, f.Source, f.Prepared, f.Attendee, *o.Command.Response)
		}
	} else {
		written, e = p.Put(dispatch, f.Target, f.Prepared, f.Source.Revision)
	}
	if crash := w.checkpoint("after_provider"); crash != nil {
		return crash
	}
	next = o.Receipt
	if e == nil && written.ProviderID == f.Prepared.ProviderID && written.Revision != "" {
		next.Calendar, next.Revision, next.Code = "confirmed", written.Revision, ""
		if next, ok := w.createdReceipt(ctx, c, col, written, *o, next, earlier); ok {
			return w.settle(ctx, o, next)
		}
		// The provider's reply isn't provably this create: read it back.
		return w.reconcileCreate(ctx, o, earlier)
	}
	if cause, ok := undispatched(e); ok {
		return w.blocked(ctx, o, false, cause)
	}
	if errors.Is(e, ErrConflict) {
		// A rejected precondition is definitive: nothing was applied.
		next.Calendar, next.Code = "failed", "conflict"
		if next.Delivery == "pending" {
			next.Delivery = "not_needed"
		}
		return w.settle(ctx, o, next)
	}
	// A lost acknowledgement or ambiguous result requires read-back.
	return w.reconcileCalendar(ctx, o)
}

// GivenUp reports an uncertain write with its reconciliation claims exhausted.
// Claims count before the read: callers exposing abandonment must also wait for
// ConfirmationAbandonedCode or the final lease to expire.
func GivenUp(o OperationRecord) bool {
	return o.Receipt.Calendar == "uncertain" && o.ReconcileAttempts >= MaxReconcileAttempts
}

func (w *Worker) reconcileCalendar(ctx context.Context, o *OperationRecord) error {
	return w.reconcileCreate(ctx, o, false)
}

func (w *Worker) reconcileCreate(ctx context.Context, o *OperationRecord, earlier bool) error {
	f := o.Frozen
	next := o.Receipt
	next.Calendar, next.Code = "uncertain", "confirmation_pending"
	c, e := w.Service.connection(ctx, o.Account, o.Command)
	if e == nil {
		var p Provider
		if p, e = w.Service.ProviderFactory(ctx, c); e == nil {
			var current Resource
			current, e = p.Get(ctx, f.Target, f.Prepared.ProviderID)
			if errors.Is(e, ErrNotFound) && o.Command.Create != nil && o.Receipt.Calendar == "uncertain" && o.ReconcileAttempts >= createRedispatchAfterReads {
				retry := o.Receipt
				retry.Calendar, retry.Code = "pending", ""
				if err := w.advance(ctx, o, retry); err != nil {
					return err
				}
				return w.dispatchCalendar(ctx, o)
			}
			if e == nil && !current.Deleted && current.ProviderID == f.Prepared.ProviderID && current.Revision != "" && current.Revision != f.Source.Revision && w.Reconcile != nil && w.Reconcile(current, *o) {
				confirmed := next
				confirmed.Calendar, confirmed.Revision, confirmed.Code = "confirmed", current.Revision, ""
				if confirmed, ok := w.createdReceipt(ctx, c, f.Target, current, *o, confirmed, earlier); ok {
					next = confirmed
				}
			}
		}
	}
	if next.Calendar == "uncertain" && o.ReconcileAttempts >= MaxReconcileAttempts {
		next.Code = ConfirmationAbandonedCode
	}
	if o.Command.Create != nil && next.Calendar == "uncertain" && next.Delivery == "pending" && o.ReconcileAttempts >= MaxReconcileAttempts {
		// Nothing will read this again, so the invitation can never go: say so, which
		// also lets retention drop its guests and frozen mail.
		next.Delivery = "failed"
	}
	if next == o.Receipt {
		return e
	}
	if err := w.settle(ctx, o, next); err != nil {
		return err
	}
	return e
}

// mailOwned reports that Plainpost mail is part of this operation. A basic CalDAV
// event without guests has the email owner and nothing to send.
func mailOwned(o OperationRecord) bool {
	return o.Receipt.Owner == "email" && o.Receipt.Delivery != "not_needed"
}

// createdReceipt names a created event as its provider copy projects it, and any
// conference failure. Other operations pass through.
func (w *Worker) createdReceipt(ctx context.Context, c Connection, col Collection, r Resource, o OperationRecord, next Receipt, earlier bool) (Receipt, bool) {
	if o.Command.Create == nil || w.InspectCreate == nil {
		return next, true
	}
	created, ok := w.InspectCreate(ctx, c, col, r, o)
	if !ok {
		return next, false
	}
	if created.ID != "" {
		next.Event = created.ID
	}
	next.Code = created.Code
	if earlier && next.Delivery == "pending" {
		next.Delivery, next.Code = "not_needed", CreateCodeInvitationEarlier
	}
	return next, true
}

// createEnded reports a one-off new event already over: a late invitation to it is
// noise, and the event itself stands.
func (w *Worker) createEnded(o OperationRecord) bool {
	if o.Command.Create == nil || o.Command.Create.Repeat != "none" {
		return false
	}
	end, err := CalendarInstant(o.Command.Create.End)
	if err != nil {
		return false
	}
	now := time.Now()
	if w.Now != nil {
		now = w.Now()
	}
	return end.Before(now)
}

func (w *Worker) dispatchMail(ctx context.Context, o *OperationRecord) error {
	if !CanDispatch(o.Receipt.Delivery) {
		return ErrConflict
	}
	f := o.Frozen
	c, e := w.fence(ctx, *o, true)
	if e != nil {
		return w.blocked(ctx, o, true, e)
	}
	if w.Mail == nil {
		return ErrSchedulingUnavailable
	}
	// A later provider change (update, cancellation) must never receive this
	// operation's older frozen message.
	p, e := w.Service.ProviderFactory(ctx, c)
	if e != nil {
		return e
	}
	fresh, e := p.Get(ctx, f.Target, f.Prepared.ProviderID)
	if e != nil && !errors.Is(e, ErrNotFound) {
		return e
	}
	if e != nil || fresh.Deleted || fresh.Revision != o.Receipt.Revision && (w.Reconcile == nil || !w.Reconcile(fresh, *o)) {
		next := o.Receipt
		next.Delivery, next.Code = "failed", "stale_revision"
		return w.settle(ctx, o, next)
	}
	if w.createEnded(*o) {
		next := o.Receipt
		next.Delivery, next.Code = "not_needed", CreateCodeInvitationPast
		return w.settle(ctx, o, next)
	}
	if queue, ok := w.Mail.(MailQueue); ok {
		// The device outbox (decision 8): the message is enqueued, never sent from here (mail_queue.go).
		return w.queueMail(ctx, o, queue)
	}
	next := o.Receipt
	next.Delivery, next.Code = "in_flight", ""
	if e = w.advance(ctx, o, next); e != nil {
		return e
	}
	if e = w.checkpoint("before_mail"); e != nil {
		return e
	}
	dispatch := WithDispatchFence(WithTrustEpoch(ctx, f.TrustEpoch), w.dispatchFence(o, true))
	outcome, submitErr := w.Mail.Submit(dispatch, o.Account, f.SendingMailbox, f.Mail)
	if e = w.checkpoint("after_mail"); e != nil {
		return e
	}
	if cause, ok := undispatched(submitErr); ok {
		return w.blocked(ctx, o, true, cause)
	}
	next = o.Receipt
	next.Delivery, next.Code, next.SentCopy = submissionResult(outcome, submitErr)
	if next.Delivery == "pending" {
		next.SentCopy = o.Receipt.SentCopy
	}
	return w.settle(ctx, o, next)
}
