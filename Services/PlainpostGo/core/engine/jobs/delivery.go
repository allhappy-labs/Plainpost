package jobs

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// approvedDelivery and denySend (core-account-registry design §2.2, CR-4): a send request's approval decision as a
// core job, replacing Swift's approved-delivery and deny-send durable jobs (LocalOperationRuntime, with
// ServiceCoreMail.approvalDecision and ServiceApprovedSendRouting), so the account's unfinished delivery jobs are a
// fact the core reads itself (sqlite.deliveryJobsUnresolved, in the switch's transaction).
//
// Both run at their dueAt, which the host gives as the decision's time (so at once): a past one is never refused,
// and neither is reported late. The approver's
// permission is the host's (ApprovalPolicy), checked before it schedules the job, as it was before it queued one.
//
// approvedDelivery runs once (Swift's maxAttempts 1):
//   - A Sync Node account's request (or one whose delivery is already journaled) goes through the router
//     (ServiceApprovedSendRouting's handoff): a pending or approved request is claimed for a fresh operation ID
//     (ClaimRoutedSend, the draft's current hash), then routed (RouteApprovedSend). A request already sending is
//     routed as it is: the router finds that approval's intent (a resumed job never sends twice) or marks one
//     claimed without an operation deliveryUncertain.
//   - A Direct account's is DeliverApprovedSend, carrying the job ID into its outbox row. A resumed job (a crash or
//     a stop after its claim) first looks for that row (sqlite.ApprovedDeliveryOfJob): completed is done, anything
//     else that started is sendUncertain or refused, and only a job that never reached the outbox delivers.
//   - A send that may have gone out fails sendUncertain and is never resent; it keeps holding the account's source
//     switch and a new request for the draft (not trimmed). Any other failure fails the job and leaves the request
//     failed, so the user may approve again.
//
// denySend is DenySend: the pending request becomes denied; a request no longer pending fails it (refused).

// Delivery is the device engine's approval half (device.Engine).
type Delivery interface {
	DeliverApprovedSend(ctx context.Context, request device.ApprovedSend) (device.SendResult, error)
	DenySend(ctx context.Context, requestID, actorID string) error
	ClaimRoutedSend(ctx context.Context, requestID, actorID, currentHash, operationID string) error
	SettleRoutedSend(ctx context.Context, requestID, status, operationID string) (bool, error)
}

// ApprovedRouter routes a claimed request (router.Router).
type ApprovedRouter interface {
	RouteApprovedSend(ctx context.Context, requestID, approvedContentHash string) (router.ApprovedRoute, error)
}

// ErrSendRequestNotFound is an approval decision for a send request the store doesn't have.
var ErrSendRequestNotFound = errors.New("jobs: no send request has this ID")

// noRouteMessage is a Sync Node account's approved send in a core without a router (NodeModeApprovedSendUnroutable).
const noRouteMessage = "This message can't be sent from here now. Approve it again."

func init() {
	register(sqlite.JobKindApprovedDelivery, handler{build: buildApprovedDelivery, check: checkDeliveryRequest, run: runApprovedDelivery})
	register(sqlite.JobKindDenySend, handler{build: buildDenySend, check: checkDeliveryRequest, run: runDenySend})
}

// onlyPayload reports whether request carries no payload but the one its kind takes (want).
func onlyPayload(request ScheduleRequest, want string) bool {
	carried := map[string]bool{
		"undoSend": request.UndoSend != nil, "snooze": request.Snooze != nil, "followUp": request.FollowUp != nil,
		sqlite.JobKindApprovedDelivery: request.ApprovedDelivery != nil, sqlite.JobKindDenySend: request.DenySend != nil,
	}
	for name, has := range carried {
		if has && name != want {
			return false
		}
	}
	return carried[want]
}

func buildApprovedDelivery(request ScheduleRequest) (sqlite.Job, error) {
	p := request.ApprovedDelivery
	if !onlyPayload(request, sqlite.JobKindApprovedDelivery) || p.RequestID == "" || p.ActorID == "" || request.ID == "" ||
		request.AccountID == "" {
		return sqlite.Job{}, ErrInvalidJob
	}
	return deliveryJob(request, sqlite.JobKindApprovedDelivery, p)
}

func buildDenySend(request ScheduleRequest) (sqlite.Job, error) {
	p := request.DenySend
	if !onlyPayload(request, sqlite.JobKindDenySend) || p.RequestID == "" || p.ActorID == "" || request.ID == "" || request.AccountID == "" {
		return sqlite.Job{}, ErrInvalidJob
	}
	return deliveryJob(request, sqlite.JobKindDenySend, p)
}

func deliveryJob(request ScheduleRequest, kind string, payload any) (sqlite.Job, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return sqlite.Job{}, err
	}
	return sqlite.Job{ID: request.ID, Kind: kind, AccountID: request.AccountID, DueAt: request.DueAt, Payload: raw,
		ExpectedSourceGeneration: request.ExpectedSourceGeneration}, nil
}

// deliveryRequestID is a delivery job's request ID (both payloads carry it first).
func deliveryRequestID(request ScheduleRequest) string {
	if request.ApprovedDelivery != nil {
		return request.ApprovedDelivery.RequestID
	}
	return request.DenySend.RequestID
}

// checkDeliveryRequest refuses a decision for a request the store doesn't have, or one another account owns.
func checkDeliveryRequest(ctx context.Context, r *Runner, request ScheduleRequest) error {
	sendRequest, found, err := r.cfg.Store.LoadSendRequest(ctx, deliveryRequestID(request))
	switch {
	case err != nil:
		return err
	case !found:
		return ErrSendRequestNotFound
	}
	owner := sendRequest.OwnerAccountID
	if owner == "" {
		if draft, found, err := r.cfg.Store.LoadDraft(ctx, sendRequest.DraftID); err != nil {
			return err
		} else if found {
			owner = draft.AccountID
		}
	}
	if owner != request.AccountID {
		return device.ErrWrongAccount
	}
	return nil
}

// claimDelivery claims a delivery job, or answers the outcome that ends the run.
func claimDelivery(ctx context.Context, r *Runner, job sqlite.Job) (sqlite.Job, *outcome) {
	claimed, ok, err := r.cfg.Store.ClaimDeliveryJob(ctx, job.ID, r.cfg.Now())
	switch {
	case err != nil && ctx.Err() != nil:
		return sqlite.Job{}, &outcome{interrupted: true}
	case err != nil:
		return sqlite.Job{}, &outcome{retry: true, retryMessage: err.Error(), claimFailed: true}
	case !ok:
		return sqlite.Job{}, &outcome{skip: true}
	}
	return claimed, nil
}

func runDenySend(ctx context.Context, r *Runner, job sqlite.Job) outcome {
	claimed, end := claimDelivery(ctx, r, job)
	if end != nil {
		return *end
	}
	var p sqlite.DenySendPayload
	if err := json.Unmarshal(claimed.Payload, &p); err != nil || r.cfg.Delivery == nil {
		return outcome{failReason: sqlite.JobFailedRefused, failMessage: "the deny can't be run here"}
	}
	err := r.cfg.Delivery.DenySend(context.WithoutCancel(ctx), p.RequestID, p.ActorID)
	if err == nil {
		return outcome{done: true}
	}
	if errors.Is(err, device.ErrClosed) {
		return outcome{interrupted: true}
	}
	return outcome{failReason: sqlite.JobFailedRefused, failMessage: err.Error()}
}

func runApprovedDelivery(ctx context.Context, r *Runner, job sqlite.Job) outcome {
	claimed, end := claimDelivery(ctx, r, job)
	if end != nil {
		return *end
	}
	var p sqlite.ApprovedDeliveryPayload
	if err := json.Unmarshal(claimed.Payload, &p); err != nil || r.cfg.Delivery == nil {
		return outcome{failReason: sqlite.JobFailedRefused, failMessage: "the delivery can't be run here"}
	}
	// A delivery a crash or a stop interrupted finds its own outbox row first: it never starts a second one.
	if row, found, err := r.cfg.Store.ApprovedDeliveryOfJob(ctx, claimed.ID); err != nil {
		return storeRetry(ctx, err)
	} else if found {
		return deliveryEvidence(row)
	}
	request, found, err := r.cfg.Store.LoadSendRequest(ctx, p.RequestID)
	if err != nil {
		return storeRetry(ctx, err)
	}
	if !found {
		return outcome{failReason: sqlite.JobFailedRefused, failMessage: "Send request was not found."}
	}
	routed, err := routesThroughRouter(ctx, r, request)
	if err != nil {
		return storeRetry(ctx, err)
	}
	if routed {
		return routeApproved(ctx, r, claimed, p, request)
	}
	_, err = r.cfg.Delivery.DeliverApprovedSend(context.WithoutCancel(ctx), device.ApprovedSend{RequestID: p.RequestID, ActorID: p.ActorID,
		IdempotencyKey: p.IdempotencyKey, SentMailbox: p.SentMailbox, TrustAnchorsDER: r.cfg.TrustAnchorsDER, JobID: claimed.ID})
	return directDeliveryOutcome(ctx, err)
}

// storeRetry is a store read that failed before anything was sent: the next pass runs the job again.
func storeRetry(ctx context.Context, err error) outcome {
	if ctx.Err() != nil {
		return outcome{interrupted: true}
	}
	return outcome{retry: true, retryMessage: err.Error()}
}

// routesThroughRouter is the handoff's choice: a Sync Node account's request, or one whose delivery is journaled.
func routesThroughRouter(ctx context.Context, r *Runner, request sqlite.SendRequest) (bool, error) {
	if request.DeliveryOperationID != "" {
		intent, err := r.cfg.Store.MailIntent(ctx, request.DeliveryOperationID)
		if err != nil {
			return false, err
		}
		if intent != nil {
			return true, nil
		}
	}
	account := request.OwnerAccountID
	if account == "" {
		draft, found, err := r.cfg.Store.LoadDraft(ctx, request.DraftID)
		if err != nil || !found {
			return false, err
		}
		account = draft.AccountID
	}
	source, err := r.cfg.Store.AccountDirectSource(ctx, account)
	if err != nil {
		return false, err
	}
	return source.Present && source.Kind == "node_backed", nil
}

// deliveryEvidence is a resumed job's outcome from the outbox row it started.
func deliveryEvidence(row sqlite.Mutation) outcome {
	switch row.State {
	case sqlite.MutationCompleted:
		return outcome{done: true}
	case sqlite.MutationFailed, sqlite.MutationCancelled:
		message := row.LastError
		if message == "" {
			message = "the approved send failed"
		}
		return outcome{failReason: sqlite.JobFailedRefused, failMessage: message}
	}
	// Running, queued or uncertain: it may have reached the server.
	return outcome{failReason: sqlite.JobFailedSendUncertain, failMessage: "the approved send may have gone out; it is not sent again"}
}

// directDeliveryOutcome classifies DeliverApprovedSend's answer.
func directDeliveryOutcome(ctx context.Context, err error) outcome {
	var refusal *sqlite.ActionRefusal
	var transition *sqlite.ErrRequestTransition
	var providerErr *accounts.ProviderError
	switch {
	case err == nil:
		return outcome{done: true}
	case errors.Is(err, device.ErrSendUncertain), errors.Is(err, device.ErrLocalPersistence):
		// It may have gone out (or went out and its local copy wasn't written): never resent.
		return outcome{failReason: sqlite.JobFailedSendUncertain, failMessage: err.Error()}
	case errors.Is(err, sqlite.ErrSourceChanged):
		// The account joined its Node before the outbox took it: nothing was sent; the next attempt routes it.
		return outcome{retry: true, retryMessage: err.Error()}
	case errors.Is(err, sqlite.ErrDraftNotFound):
		return outcome{failReason: sqlite.JobFailedDraftMissing, failMessage: "the draft is gone"}
	case errors.Is(err, device.ErrClosed):
		// The engine closed (a reset, the core's close): the outbox row, if one started, is the next pass's evidence.
		return outcome{interrupted: true}
	case errors.As(err, &refusal), errors.As(err, &transition), errors.Is(err, accounts.ErrUnknownAccount),
		errors.Is(err, device.ErrWrongAccount):
		return outcome{failReason: sqlite.JobFailedRefused, failMessage: err.Error()}
	case errors.As(err, &providerErr) && providerErr.Failure != nil && !retryable(providerErr.Failure.Kind):
		return outcome{failReason: sqlite.JobFailedRefused, failMessage: err.Error()}
	}
	// Failed before it reached the server: the request is failed, so the user approves again (no retry here).
	return outcome{failReason: sqlite.JobFailedSendFailed, failMessage: err.Error()}
}

// routeApproved is ServiceApprovedSendRouting's handoff on the core: claim a new approval, then route it.
func routeApproved(ctx context.Context, r *Runner, job sqlite.Job, p sqlite.ApprovedDeliveryPayload, request sqlite.SendRequest) outcome {
	if r.cfg.Router == nil {
		return outcome{failReason: sqlite.JobFailedRefused, failMessage: noRouteMessage}
	}
	persist := context.WithoutCancel(ctx)
	switch request.Status {
	case sqlite.RequestPending, sqlite.RequestApproved:
		draft, found, err := r.cfg.Store.LoadDraft(ctx, request.DraftID)
		if err != nil {
			return storeRetry(ctx, err)
		}
		if !found {
			return outcome{failReason: sqlite.JobFailedDraftMissing, failMessage: "the draft is gone"}
		}
		operationID := router.NewOperationID()
		if err := r.cfg.Delivery.ClaimRoutedSend(persist, p.RequestID, p.ActorID, draft.ContentHash(), operationID); err != nil {
			if errors.Is(err, device.ErrClosed) {
				return outcome{interrupted: true}
			}
			return outcome{failReason: sqlite.JobFailedRefused, failMessage: err.Error()}
		}
		request.Status, request.DeliveryOperationID = sqlite.RequestSending, operationID
	case sqlite.RequestSending:
		// This approval's claim (a resumed job), or one that didn't route: the router tells them apart.
	case sqlite.RequestSent:
		return outcome{done: true}
	case sqlite.RequestDeliveryUncertain:
		return outcome{failReason: sqlite.JobFailedSendUncertain, failMessage: "the approved send may have gone out; it is not sent again"}
	default:
		return outcome{failReason: sqlite.JobFailedRefused, failMessage: "Send request is already being processed or is no longer pending."}
	}
	route, err := r.cfg.Router.RouteApprovedSend(persist, p.RequestID, "")
	switch {
	case errors.Is(err, router.ErrApprovedSendInProgress):
		return outcome{failReason: sqlite.JobFailedRefused, failMessage: router.ApprovedSendInProgressMessage}
	case err != nil:
		// Not journaled: nothing was sent. The claim goes back to failed so the user may approve again.
		if request.DeliveryOperationID != "" {
			_, _ = r.cfg.Delivery.SettleRoutedSend(persist, p.RequestID, sqlite.RequestFailed, request.DeliveryOperationID)
		}
		return outcome{failReason: sqlite.JobFailedRefused, failMessage: err.Error()}
	}
	switch route.RequestStatus {
	case sqlite.RequestDeliveryUncertain:
		return outcome{failReason: sqlite.JobFailedSendUncertain, failMessage: "the approved send may have gone out; it is not sent again"}
	case sqlite.RequestFailed:
		message := "the approved send failed"
		if route.Dispatch != nil && route.Dispatch.Failure != "" {
			message = route.Dispatch.Failure
		}
		return outcome{failReason: sqlite.JobFailedRefused, failMessage: message}
	}
	// Sent, or queued or admitted (the router's reconciler settles the request when its intent does).
	return outcome{done: true}
}
