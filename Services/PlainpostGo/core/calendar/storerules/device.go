package storerules

import (
	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The device's queued delivery (phase 7 plan, decision 8; P7-e1). On the device an iMIP message isn't sent by the
// calendar worker: it is enqueued in the device outbox (core/engine/device SubmitPreparedMIME), which sends it in its
// own lane and reports the outcome. The delivery step records that hand-over as queued, a state only the device
// store admits: the Sync Node's submitter is synchronous and never queues, so its store keeps refusing it (StepValid,
// StepTransition, ReceiptTransition and AdvanceValid are the Node's rules, unchanged).
//
// A queued step is never dispatched again (calendar.CanDispatch is pending only, and the claim never returns one):
// the outbox's outcome settles it, sent → confirmed, failed → failed, uncertain → uncertain. A delivery goes to queued
// from pending only, never from in_flight: the enqueue is idempotent by the submission's ID, so a crash between the
// enqueue and this transition leaves the step pending, and the next claim's enqueue finds the row it made.

// Queued is the device's queued delivery state.
const Queued = calendar.StepQueued

// DeviceStepValid is StepValid plus queued.
func DeviceStepValid(state calendar.StepState) bool {
	return state == Queued || StepValid(state)
}

// DeviceStepTransition is StepTransition plus pending → queued and queued → confirmed | failed | uncertain.
func DeviceStepTransition(from, to calendar.StepState) bool {
	switch {
	case from == to:
		return true
	case from == "pending" && to == Queued:
		return true
	case from == Queued:
		return to == "confirmed" || to == "failed" || to == "uncertain"
	}
	return StepTransition(from, to)
}

// DeviceReceiptTransition is ReceiptTransition over DeviceStepTransition. Only the delivery step queues; a calendar
// write never does.
func DeviceReceiptTransition(op calendar.OperationRecord, prior, next calendar.Receipt) bool {
	if next.Calendar == Queued || prior.Calendar == Queued {
		return false
	}
	retry := op.Command.Create != nil && prior.Calendar == "uncertain" && next.Calendar == "pending"
	return (retry || StepTransition(prior.Calendar, next.Calendar)) && DeviceStepTransition(prior.Delivery, next.Delivery)
}

// DeviceAdvanceValid is AdvanceValid with the delivery step's queued state.
func DeviceAdvanceValid(account identity.AccountID, id string, prior, next calendar.Receipt) bool {
	return !account.IsZero() && id != "" && prior.OperationID == id && next.OperationID == id && prior.Owner == next.Owner &&
		OwnerValid(next.Owner) && StepValid(next.Calendar) && DeviceStepValid(next.Delivery) && SentCopyValid(next.SentCopy)
}
