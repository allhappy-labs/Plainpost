package ffi

import (
	"context"
	"encoding/base64"
	"errors"
	"regexp"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
)

// The router's send paths (Spec A phase 6, P6-r2): SendMailIntent, the archive batch (JournalArchiveBatch,
// DispatchArchiveBatch), ApprovedSendRoute (the Mac's approved delivery behind its own claim) and
// SubmitScheduledJobOperation (the app's scheduler operations, signed through custody and submitted on the lane).
// All may reach the network or the host, so they are submit only; only the writer takes them. Errors as
// submit_intents.go's (intentErrorResponse), plus the approved-send ones and the lane's node_failure.

var contentHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func init() {
	for _, spec := range []struct {
		kind string
		has  func(api.Request) bool
	}{
		{api.SendMailIntentKind, func(r api.Request) bool { return r.SendMailIntent != nil }},
		{api.JournalArchiveBatchKind, func(r api.Request) bool { return r.JournalArchiveBatch != nil }},
		{api.DispatchArchiveBatchKind, func(r api.Request) bool { return r.DispatchArchiveBatch != nil }},
		{api.ApprovedSendRouteKind, func(r api.Request) bool { return r.ApprovedSendRoute != nil }},
	} {
		kind := spec.kind
		registerSubmit(submitSpec{Kind: kind, Has: spec.has,
			Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
				return c.dispatchSendIntent(ctx, request, kind, submitted)
			},
		})
	}
	registerSubmit(submitSpec{Kind: api.SubmitScheduledJobOperationKind, Has: func(r api.Request) bool { return r.SubmitScheduledJobOperation != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused := c.nodeLaneGate(submitted); refused != nil {
				return *refused
			}
			if ctx == nil {
				ctx = c.ctx
			}
			return c.submitScheduledJobOperation(ctx, *request.SubmitScheduledJobOperation)
		},
	})
	registerBounds("sendMailIntent", func(r api.Request, b *bounds) {
		s := r.SendMailIntent
		if s == nil {
			return
		}
		b.text("draftID", s.DraftID, api.SendMailIntentDraftIDMinLength, api.SendMailIntentDraftIDMaxLength)
		b.optionalText("approvedContentHash", s.ApprovedContentHash, api.SendMailIntentApprovedContentHashMinLength,
			api.SendMailIntentApprovedContentHashMaxLength)
		b.optionalText("operationID", s.OperationID, api.SendMailIntentOperationIDMinLength, api.SendMailIntentOperationIDMaxLength)
	})
	registerBounds("journalArchiveBatch", func(r api.Request, b *bounds) {
		j := r.JournalArchiveBatch
		if j == nil {
			return
		}
		b.items("messageIDs", len(j.MessageIDs), api.JournalArchiveBatchMessageIDsMinItems, api.JournalArchiveBatchMessageIDsMaxItems)
		for _, id := range j.MessageIDs {
			b.text("messageIDs[]", id, api.JournalArchiveBatchMessageIDsItemMinLength, api.JournalArchiveBatchMessageIDsItemMaxLength)
		}
		b.text("archiveMailbox", j.ArchiveMailbox, api.JournalArchiveBatchArchiveMailboxMinLength, api.JournalArchiveBatchArchiveMailboxMaxLength)
	})
	registerBounds("dispatchArchiveBatch", func(r api.Request, b *bounds) {
		d := r.DispatchArchiveBatch
		if d == nil {
			return
		}
		b.items("operationIDs", len(d.OperationIDs), api.DispatchArchiveBatchOperationIDsMinItems, api.DispatchArchiveBatchOperationIDsMaxItems)
		for _, id := range d.OperationIDs {
			b.text("operationIDs[]", id, api.DispatchArchiveBatchOperationIDsItemMinLength, api.DispatchArchiveBatchOperationIDsItemMaxLength)
		}
	})
	registerBounds("approvedSendRoute", func(r api.Request, b *bounds) {
		a := r.ApprovedSendRoute
		if a == nil {
			return
		}
		b.text("sendRequestID", a.SendRequestID, api.ApprovedSendRouteSendRequestIDMinLength, api.ApprovedSendRouteSendRequestIDMaxLength)
		b.optionalText("approvedContentHash", a.ApprovedContentHash, api.ApprovedSendRouteApprovedContentHashMinLength,
			api.ApprovedSendRouteApprovedContentHashMaxLength)
	})
	registerBounds("submitScheduledJobOperation", func(r api.Request, b *bounds) {
		s := r.SubmitScheduledJobOperation
		if s == nil {
			return
		}
		b.text("nodeAccountID", s.NodeAccountID, api.SubmitScheduledJobOperationNodeAccountIDMinLength,
			api.SubmitScheduledJobOperationNodeAccountIDMaxLength)
		b.text("body", s.Body, api.SubmitScheduledJobOperationBodyMinLength, api.SubmitScheduledJobOperationBodyMaxLength)
	})
}

func (c *core) dispatchSendIntent(ctx context.Context, request api.Request, kind string, submitted bool) api.ResponseEnvelope {
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, kind+" needs the writer core")
	}
	if !submitted {
		return errorResponse(api.CoreErrorCodeUnsupportedRequest, kind+" may wait on the network: submit only")
	}
	if ctx == nil {
		ctx = c.ctx
	}
	for _, hash := range []*string{hashOf(request.SendMailIntent), approvedHashOf(request.ApprovedSendRoute)} {
		if hash != nil && !contentHashPattern.MatchString(*hash) {
			return errorResponse(api.CoreErrorCodeInvalidRequest, "approvedContentHash must be 64 lower-case hex digits")
		}
	}
	defer c.useStore()()
	r := c.sync.router
	if r == nil {
		return errorResponse(api.CoreErrorCodeStoreUnavailable, "the core has no store open")
	}
	switch {
	case request.SendMailIntent != nil:
		s := *request.SendMailIntent
		dispatch, err := r.SendIntent(ctx, s.DraftID, s.ApprovedContentHash, deref(s.OperationID))
		if err != nil {
			return intentErrorResponse(err)
		}
		return okResponse(api.Result{MailIntentDispatch: mailIntentDispatch(dispatch)})
	case request.JournalArchiveBatch != nil:
		j := *request.JournalArchiveBatch
		journaled, err := r.JournalArchiveBatch(ctx, j.MessageIDs, j.ArchiveMailbox)
		if err != nil {
			return intentErrorResponse(err)
		}
		intents := make([]api.JournaledIntent, len(journaled))
		for i, entry := range journaled {
			intents[i] = api.JournaledIntent{MessageID: entry.MessageID, OperationID: entry.OperationID}
		}
		return okResponse(api.Result{JournalArchiveBatchResult: &api.JournalArchiveBatchResult{Intents: intents}})
	case request.DispatchArchiveBatch != nil:
		ids := request.DispatchArchiveBatch.OperationIDs
		results := r.DispatchArchiveBatch(ctx, ids)
		dispatches := make([]api.MailIntentDispatch, 0, len(results))
		seen := map[string]bool{}
		for _, id := range ids {
			if d, ok := results[id]; ok && !seen[id] {
				seen[id] = true
				dispatches = append(dispatches, *mailIntentDispatch(d))
			}
		}
		return okResponse(api.Result{DispatchArchiveBatchResult: &api.DispatchArchiveBatchResult{Dispatches: dispatches}})
	case request.ApprovedSendRoute != nil:
		a := *request.ApprovedSendRoute
		route, err := r.RouteApprovedSend(ctx, a.SendRequestID, deref(a.ApprovedContentHash))
		if err != nil {
			return approvedErrorResponse(err)
		}
		result := &api.ApprovedSendRouteResult{RequestStatus: route.RequestStatus}
		if route.Dispatch != nil {
			result.Dispatch = mailIntentDispatch(*route.Dispatch)
		}
		return okResponse(api.Result{ApprovedSendRouteResult: result})
	}
	return errorResponse(api.CoreErrorCodeInvalidRequest, "the request names no kind this core handles")
}

func hashOf(s *api.SendMailIntent) *string {
	if s == nil {
		return nil
	}
	return s.ApprovedContentHash
}

func approvedHashOf(a *api.ApprovedSendRoute) *string {
	if a == nil {
		return nil
	}
	return a.ApprovedContentHash
}

// approvedErrorResponse maps RouteApprovedSend's errors (this file's header), then the router's.
func approvedErrorResponse(err error) api.ResponseEnvelope {
	switch {
	case errors.Is(err, router.ErrSendRequestNotFound):
		return errorResponse(api.CoreErrorCodeNotFound, "No send request has this ID.")
	case errors.Is(err, router.ErrSendRequestNotClaimed):
		return errorResponse(api.CoreErrorCodeInvalidRequest, "sendRequestNotClaimed: claim the approval before routing it")
	case errors.Is(err, router.ErrApprovedHashMismatch):
		return errorResponse(api.CoreErrorCodeInvalidRequest, "approvedContentHash isn't the content this request's approval covers")
	case errors.Is(err, router.ErrApprovedSendInProgress):
		return errorResponse(api.CoreErrorCodeAlreadySubmitted, router.ApprovedSendInProgressMessage)
	}
	return intentErrorResponse(err)
}

// submitScheduledJobOperation signs and submits the app's scheduler operation on its Node account's lane.
func (c *core) submitScheduledJobOperation(ctx context.Context, request api.SubmitScheduledJobOperation) api.ResponseEnvelope {
	body, err := base64.StdEncoding.Strict().DecodeString(request.Body)
	if err != nil || len(body) > 64<<10 {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "body must be standard base64 of at most 64 KiB")
	}
	// Refused before anything is asked of the host (the broker's pathNotAllowed): only scheduler operations.
	if _, err := wire.DecodeAppScheduledJobOperation(body); err != nil {
		return nodeLaneErrorResponse(nodeclient.ErrPathNotAllowed)
	}
	sess, err := c.nodeSession(ctx, request.NodeAccountID)
	if err != nil {
		return nodeLaneErrorResponse(err)
	}
	relay, err := router.SubmitScheduledJobOperation(ctx, sess, sess.ScheduledJobs(), c.nodeLaneOptions().Clock, router.Wording{}, body)
	if err != nil {
		var response *wire.ResponseError
		var encode *wire.EncodeError
		switch {
		case errors.Is(err, wire.ErrInvalidScheduledJobOperation):
			return nodeLaneErrorResponse(nodeclient.ErrPathNotAllowed)
		case errors.As(err, &encode):
			return errorResponse(api.CoreErrorCodeInvalidRequest, encode.Message)
		case errors.As(err, &response):
			failure := api.NodeFailureUnavailable
			envelope := errorResponse(api.CoreErrorCodeNodeFailure, response.Error())
			envelope.Error.NodeFailure = &failure
			return envelope
		}
		return nodeLaneErrorResponse(err)
	}
	return okResponse(api.Result{ScheduledJobOperationResult: &api.ScheduledJobOperationResult{Status: int64(relay.Status),
		Body: base64.StdEncoding.EncodeToString(relay.Body)}})
}
