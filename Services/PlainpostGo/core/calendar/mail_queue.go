package calendar

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// StepQueued is the device's queued delivery (phase 7 plan, decision 8; P7-e1): the frozen iMIP message waits in the
// device outbox, which sends it in its own lane. Only the device store admits it (storerules.DeviceStepValid); the
// Node's submitter is synchronous and never queues. A queued step is never dispatched again (CanDispatch is pending
// only): the outbox's outcome settles it (SettleQueued).
const StepQueued StepState = "queued"

// MailQueue is a MailSubmitter that queues instead of sending: the device outbox (core/engine/device
// SubmitPreparedMIME). The worker hands it the frozen submission and records the step queued; the outbox's outcome
// settles the step later, through the host's hook or the worker's reconciliation (Worker.SettleQueued).
type MailQueue interface {
	MailSubmitter
	// Enqueue hands the frozen submission to the outbox, idempotent by m.ID: a second call answers the row the first
	// made and its state, never a second row. The answer is the row's state as a step: StepQueued while it waits or
	// runs; confirmed, failed or uncertain once it ended. An error is a NotDispatchedError when nothing was enqueued
	// (the fence refused it), any other error leaves the step pending for the next claim (an enqueue that may have
	// committed is found again by its ID).
	Enqueue(ctx context.Context, a identity.AccountID, box identity.LogicalMailboxID, m MailSubmission) (QueuedOutcome, error)
}

// QueuedOutcome is an outbox row's state as a delivery step.
type QueuedOutcome struct {
	State StepState
	// Code is the step's result code once it ended: submission_accepted, delivery_rejected, acceptance_unknown or
	// superseded (the outbox's pre-send fence cancelled the row).
	Code string
	// SentCopy is the Sent copy's state once sent.
	SentCopy string
}

// CodeSuperseded fails a queued delivery whose pre-send fence failed: its connection, generation or step is no
// longer the one it was queued under.
const CodeSuperseded = "superseded"

// queueMail is dispatchMail's device path: enqueue, then record the step queued. A crash between the two leaves the
// step pending; the next claim enqueues again and finds the row (one message).
func (w *Worker) queueMail(ctx context.Context, o *OperationRecord, q MailQueue) error {
	f := o.Frozen
	dispatch := WithDispatchFence(WithTrustEpoch(ctx, f.TrustEpoch), w.dispatchFence(o, true))
	if e := CheckDispatchFence(dispatch); e != nil {
		cause, _ := undispatched(e)
		return w.blocked(ctx, o, true, cause)
	}
	if e := w.checkpoint("before_enqueue"); e != nil {
		return e
	}
	outcome, e := q.Enqueue(dispatch, o.Account, f.SendingMailbox, f.Mail)
	if e != nil {
		if cause, ok := undispatched(e); ok {
			return w.blocked(ctx, o, true, cause)
		}
		return e
	}
	if e = w.checkpoint("after_enqueue"); e != nil {
		return e
	}
	next := o.Receipt
	next.Delivery, next.Code = StepQueued, ""
	if e = w.settle(ctx, o, next); e != nil {
		return e
	}
	if outcome.State == StepQueued {
		return nil
	}
	return w.SettleQueued(ctx, o.Account, o.Command.OperationID, outcome)
}

// SettleQueued records a queued delivery's outcome: the outbox's hook, or the worker's reconciliation against the
// outbox. A step that isn't queued (already settled, or not yet recorded queued) is left as it is, and a queued
// outcome changes nothing.
func (w *Worker) SettleQueued(ctx context.Context, a identity.AccountID, operationID string, outcome QueuedOutcome) error {
	if w == nil || w.Service == nil || w.Service.Store == nil {
		return ErrInvalid
	}
	if outcome.State == StepQueued {
		return nil
	}
	if outcome.State != "confirmed" && outcome.State != "failed" && outcome.State != "uncertain" {
		return ErrInvalid
	}
	read, cancel := context.WithTimeout(context.WithoutCancel(ctx), workerRecordTimeout)
	defer cancel()
	for range 3 {
		o, e := w.Service.Store.Operation(read, a, operationID)
		if e != nil {
			return e
		}
		if o.Receipt.Delivery != StepQueued {
			return nil
		}
		next := o.Receipt
		next.Delivery, next.Code = outcome.State, outcome.Code
		if outcome.SentCopy != "" {
			next.SentCopy = outcome.SentCopy
		}
		e = w.Service.Store.AdvanceOperation(read, a, operationID, o.Receipt, next)
		if !errors.Is(e, ErrConflict) {
			return e
		}
	}
	return ErrConflict
}
