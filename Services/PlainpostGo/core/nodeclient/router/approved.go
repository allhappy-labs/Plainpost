package router

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Approved sends of Node-backed accounts (ServiceApprovedSendRouting.swift's routing; plan decision 5, owner
// decision 9: approved delivery is Mac-only, the core routes it). The host keeps the claim: its approval policy
// validates the approval, its claimSendRequestForDelivery moves the request pending/approved → sending with a fresh
// operation ID (deliveryOperationID) and its audit row is appended; then it submits ApprovedSendRoute. The core sends
// the approved content through the router, like the user's own sends: to the Node, or Direct in fallback.
//   - One approval, one intent: the request's deliveryOperationID is the row's operation ID, so a retried or
//     lease-recovered job finds its own intent and never sends twice.
//   - A request already `sending` without an operation ID was claimed by an attempt that didn't route (direct SMTP
//     before the account became Node-backed): it may have been sent, so it becomes deliveryUncertain.
//   - A terminal outcome is written to the request at once; a queued or admitted send leaves it `sending`, and the
//     reconciler (reconcile.go, the host's afterTick when approvedDelivery is set) moves it when the row settles.

// The approved-send errors.
var (
	// ErrSendRequestNotFound: no send request has the ID.
	ErrSendRequestNotFound = errors.New("sendRequestNotFound")
	// ErrSendRequestNotClaimed: the request is pending or approved; the host claims it before routing it.
	ErrSendRequestNotClaimed = errors.New("sendRequestNotClaimed")
	// ErrApprovedSendInProgress: another send of the draft is queued, in flight or done (sendInProgress).
	ErrApprovedSendInProgress = errors.New("approvedSendInProgress")
	// ErrApprovedHashMismatch: the caller's approvedContentHash isn't the one the request's approval recorded; only
	// the approved content may go out.
	ErrApprovedHashMismatch = errors.New("approvedHashMismatch")
)

// ApprovedSendInProgressMessage is the copy for ErrApprovedSendInProgress.
const ApprovedSendInProgressMessage = "This message is already being sent. Check Sent before sending it again."

// ApprovedRoute is what routing an approved send did: the row's dispatch (nil when nothing was routed) and the
// request's status afterwards.
type ApprovedRoute struct {
	Dispatch      *Dispatch
	RequestStatus string
}

// RouteApprovedSend routes the send request requestID the host claimed. approvedContentHash is the content the
// approval covers ("" reads the request's approvedDraftHash, else the draft's current content); one that
// contradicts the request's approvedDraftHash is ErrApprovedHashMismatch, nothing journaled.
func (r *Router) RouteApprovedSend(ctx context.Context, requestID, approvedContentHash string) (ApprovedRoute, error) {
	request, found, err := r.cfg.Store.LoadSendRequest(ctx, requestID)
	if err != nil {
		return ApprovedRoute{}, err
	}
	if !found {
		return ApprovedRoute{}, ErrSendRequestNotFound
	}
	switch request.Status {
	case sqlite.RequestPending, sqlite.RequestApproved:
		return ApprovedRoute{}, ErrSendRequestNotClaimed
	case sqlite.RequestSending:
	default:
		return ApprovedRoute{RequestStatus: request.Status}, nil
	}
	if request.DeliveryOperationID == "" {
		// Claimed by an attempt that didn't route: it may have sent.
		if _, err := r.cfg.Store.SetSendRequestStatus(ctx, requestID, sqlite.RequestDeliveryUncertain, ""); err != nil {
			return ApprovedRoute{}, err
		}
		r.changed()
		return ApprovedRoute{RequestStatus: sqlite.RequestDeliveryUncertain}, nil
	}
	draft, found, err := r.cfg.Store.LoadDraft(ctx, request.DraftID)
	if err != nil {
		return ApprovedRoute{}, err
	}
	if !found {
		return ApprovedRoute{}, sqlite.ErrDraftNotFound
	}
	if approvedContentHash != "" && request.ApprovedDraftHash != "" && approvedContentHash != request.ApprovedDraftHash {
		return ApprovedRoute{}, ErrApprovedHashMismatch
	}
	hash := approvedContentHash
	if hash == "" {
		hash = request.ApprovedDraftHash
	}
	if hash == "" {
		hash = draft.ContentHash()
	}
	dispatch, err := r.SendIntent(ctx, draft.ID, &hash, request.DeliveryOperationID)
	if errors.Is(err, ErrSendInProgress) {
		return ApprovedRoute{}, ErrApprovedSendInProgress
	}
	if err != nil {
		// Not journaled (notNodeBacked and the like): nothing was sent; the host's job fails.
		return ApprovedRoute{}, err
	}
	status := r.applyApproved(ctx, dispatch.State, dispatch.Route, request.DeliveryOperationID, requestID, nil)
	if status == "" {
		status = sqlite.RequestSending
	}
	return ApprovedRoute{Dispatch: &dispatch, RequestStatus: status}, nil
}

// ApprovedRequestStatus is requestStatus(for:route:heldByRouter:): the send request status an intent state settles
// to; "" while the send is queued, admitted or on the wire.
func ApprovedRequestStatus(state sqlite.MailIntentState, route *sqlite.MailIntentRoute, heldByRouter bool) string {
	switch state {
	case sqlite.MailIntentConfirmed:
		return sqlite.RequestSent
	case sqlite.MailIntentFailed:
		return sqlite.RequestFailed
	case sqlite.MailIntentUncertain, sqlite.MailIntentUnconfirmed, sqlite.MailIntentUnconfirmedAfterRemoval:
		return sqlite.RequestDeliveryUncertain
	case sqlite.MailIntentDispatching:
		// A Direct send the router no longer holds ended ambiguously (or an earlier process left it); while held it
		// is still on the wire.
		if route != nil && *route == sqlite.MailIntentRouteDirect && !heldByRouter {
			return sqlite.RequestDeliveryUncertain
		}
	}
	return ""
}

// applyApproved settles the request by its row, once, for this approval's operation only; it returns the status
// written ("" when none). heldByRouter nil asks the router now and, when it no longer holds a dispatching(direct)
// row, re-reads it, so a send that just finished is read in its final state.
func (r *Router) applyApproved(ctx context.Context, state sqlite.MailIntentState, route *sqlite.MailIntentRoute, operationID, requestID string,
	heldByRouter *bool) string {
	held := false
	if heldByRouter != nil {
		held = *heldByRouter
	} else if state == sqlite.MailIntentDispatching && route != nil && *route == sqlite.MailIntentRouteDirect {
		held = r.holding(operationID)
		if !held {
			if fresh, err := r.cfg.Store.MailIntent(ctx, operationID); err == nil && fresh != nil {
				state, route = fresh.State, fresh.Route
			}
		}
	}
	status := ApprovedRequestStatus(state, route, held)
	if status == "" {
		return ""
	}
	moved, _, err := r.cfg.Store.SettleRoutedSendRequest(ctx, requestID, status, operationID)
	if err != nil || !moved {
		return ""
	}
	// The local Sent copy of a Node send was written when its row was confirmed (recordNodeSentCopy); a Direct send
	// recorded its own.
	r.changed()
	return status
}

// sentMailbox is the Node account's Sent folder: the one the mirror shows, else the host's facts', else "Sent"
// (recordDirectSentMessage's).
func (r *Router) sentMailbox(ctx context.Context, account string) string {
	if path, err := r.cfg.Store.NodeSentMailbox(ctx, account); err == nil && path != "" {
		return path
	}
	if r.cfg.Facts != nil {
		if facts, err := r.cfg.Facts.NodeHostFacts(ctx, account); err == nil && facts.SentMailbox != "" {
			return facts.SentMailbox
		}
	}
	return "Sent"
}
