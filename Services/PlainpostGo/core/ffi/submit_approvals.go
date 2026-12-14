package ffi

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/actions"
	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The approval queue's requests (agent-actions #71; README, "The approval queue"; core/actions Hold and Answer):
//
//   - ActionApprovals (a read, any role): the held changes, newest first, each with its state at the core's clock.
//   - AnswerActionApproval (submit only, writer only): a person's answer. Deny drops the change; approve decides it
//     again now and runs it through the executor, or refuses it.
//
// Every queue write logs an approvalChanged change; the request that made it announces MailboxChanged for the held
// change's accounts (and the run's), so each host replays the log and both apps' queues follow without polling.
// Errors: the executor's InvalidError → invalid_request, ForbiddenError → forbidden, ErrApprovalNotFound → not_found,
// ErrGrantUnreadable → store_unavailable (the run couldn't read its client's grant: approve again). Each record is
// answered as its card (actions.ApprovalCard): the targets' subjects and senders, a label, a folder path.

// The list's default length.
const actionApprovalsDefaultLimit = 100

func init() {
	registerRead(readSpec{
		Kind:        api.ActionApprovalsKind,
		Uncancelled: func(api.Request) bool { return true },
		Has:         func(r api.Request) bool { return r.ActionApprovals != nil },
		AnswerFiles: func(c *core, ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			request := r.ActionApprovals
			limit := actionApprovalsDefaultLimit
			if request.Limit != nil {
				limit = int(*request.Limit)
			}
			states := make([]string, 0, len(request.States))
			for _, state := range request.States {
				states = append(states, string(state))
			}
			now := c.actionNow()
			records, err := db.ActionApprovals(ctx, request.ApprovalIDs, states, limit, float64(now.UnixNano())/1e9)
			if err != nil {
				return api.Result{}, err
			}
			out := api.ActionApprovalsResult{Approvals: make([]api.ActionApprovalRecord, 0, len(records))}
			for _, record := range records {
				approval, err := actions.ApprovalCard(ctx, db, record, now)
				if err != nil {
					return api.Result{}, err
				}
				out.Approvals = append(out.Approvals, approval)
			}
			return api.Result{ActionApprovalsResult: &out}, nil
		},
	})
	registerSubmit(submitSpec{Kind: api.AnswerActionApprovalKind, Has: func(r api.Request) bool { return r.AnswerActionApproval != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.answerActionApproval(ctx, *request.AnswerActionApproval, submitted)
		},
	})
	registerBounds("actionApprovals", func(r api.Request, b *bounds) {
		a := r.ActionApprovals
		if a == nil {
			return
		}
		if a.ApprovalIDs != nil {
			b.items("approvalIDs", len(a.ApprovalIDs), api.ActionApprovalsApprovalIDsMinItems, api.ActionApprovalsApprovalIDsMaxItems)
		}
		if !uniqueStrings(a.ApprovalIDs) {
			b.problems = append(b.problems, errDuplicate("approvalIDs"))
		}
		for _, id := range a.ApprovalIDs {
			b.text("approvalIDs[]", id, api.ActionApprovalsApprovalIDsItemMinLength, api.ActionApprovalsApprovalIDsItemMaxLength)
		}
		if a.States != nil {
			b.items("states", len(a.States), api.ActionApprovalsStatesMinItems, api.ActionApprovalsStatesMaxItems)
		}
		if !uniqueStrings(a.States) {
			b.problems = append(b.problems, errDuplicate("states"))
		}
		b.optionalNumber("limit", a.Limit, api.ActionApprovalsLimitMinimum, api.ActionApprovalsLimitMaximum)
	})
	registerBounds("answerActionApproval", func(r api.Request, b *bounds) {
		a := r.AnswerActionApproval
		if a == nil {
			return
		}
		b.text("approvalID", a.ApprovalID, api.AnswerActionApprovalApprovalIDMinLength, api.AnswerActionApprovalApprovalIDMaxLength)
		actionActorBounds(b, "answeredBy", a.AnsweredBy)
		if a.Selection != nil {
			b.items("selection", len(a.Selection), api.AnswerActionApprovalSelectionMinItems, api.AnswerActionApprovalSelectionMaxItems)
		}
		if !uniqueStrings(a.Selection) {
			b.problems = append(b.problems, errDuplicate("selection"))
		}
		for _, id := range a.Selection {
			b.text("selection[]", id, api.AnswerActionApprovalSelectionItemMinLength, api.AnswerActionApprovalSelectionItemMaxLength)
		}
	})
}

func (c *core) answerActionApproval(ctx context.Context, request api.AnswerActionApproval, submitted bool) api.ResponseEnvelope {
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, "AnswerActionApproval needs the writer core")
	}
	if !submitted {
		return errorResponse(api.CoreErrorCodeUnsupportedRequest, "AnswerActionApproval may run a change that reaches the network: submit only")
	}
	if ctx == nil {
		ctx = c.ctx
	}
	defer c.useStore()()
	executor, db := c.sync.actions, c.sync.store
	if executor == nil || db == nil {
		return errorResponse(api.CoreErrorCodeStoreUnavailable, "the core has no store open")
	}
	before := lastChangeSeq(ctx, db)
	answered, err := executor.Answer(ctx, request)
	if err != nil {
		var invalid *actions.InvalidError
		var forbidden *actions.ForbiddenError
		switch {
		case errors.As(err, &invalid):
			return errorResponse(api.CoreErrorCodeInvalidRequest, invalid.Message)
		case errors.As(err, &forbidden):
			return errorResponse(api.CoreErrorCodeForbidden, forbidden.Message)
		case errors.Is(err, actions.ErrApprovalNotFound):
			return errorResponse(api.CoreErrorCodeNotFound, err.Error())
		}
		// The approval may be written before the run failed: its change is announced.
		c.announceRouterWrite(ctx, db, before, answered.Record.AccountIDs...)
		if errors.Is(err, actions.ErrGrantUnreadable) {
			// Temporary: the record stays approved without a result, and the same answer again runs it.
			return errorResponse(api.CoreErrorCodeStoreUnavailable, actions.ErrGrantUnreadable.Error())
		}
		return intentErrorResponse(err)
	}
	touched := append([]string{}, answered.Record.AccountIDs...)
	if answered.Ran != nil {
		for _, target := range answered.Ran.Targets {
			if target.AccountID != nil {
				touched = append(touched, *target.AccountID)
			}
		}
	}
	c.announceRouterWrite(ctx, db, before, touched...)
	record, err := actions.ApprovalCard(ctx, db, answered.Record, c.actionNow())
	if err != nil {
		return errorResponse(api.CoreErrorCodeInternal, err.Error())
	}
	return okResponse(api.Result{ActionApprovalAnswerResult: &api.ActionApprovalAnswerResult{Approval: record}})
}
