package ffi

import (
	"context"
	"crypto/rand"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/actions"
	"github.com/allhappy-labs/plainpost/services/core/agentgrants"
	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/policy/actionpolicy"
	"github.com/allhappy-labs/plainpost/services/core/policy/features"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The action contract's requests (agent-actions slice 5, #27, #28; design docs/plans/2026-11-19-agent-actions-design.md,
// sections 2, 3.1 and 4; core/actions):
//
//   - ActionCatalog (a read, any role): mail-actions-v1's catalogue and each asked account's route and unavailable
//     actions, from the store alone.
//   - ReadAction (a read, any role): this build has no read action, so every action is invalid_request before any
//     store is used.
//   - PerformAction (submit only, writer only): core/actions' executor over the writer's store, router and engine,
//     made with the router (startRouter) and dropped with it. Its confirmation key is the core's, made once at the
//     first executor, so a card issued before a ResetStore can still be answered after it.
//   - DebugMailActionVector (debugHooks; call or submit, either role): one mail-actions-v1 case through
//     actionpolicy.CaseExpect, for the family's Swift reader.
//   - DebugFeatureAvailabilityVector (debugHooks; call or submit, either role): one feature-availability-v1 case
//     through features.CaseExpect, for the family's Swift reader (CR-8).
//
// Errors: the executor's InvalidError → invalid_request; StaleSourceError (an expectedSources generation the account
// moved past, #75) → store_refused with generationConflict; agentgrants.RefusedError (a signed request the core doesn't
// accept as its grant's) → forbidden; ErrNoTargets → not_found; a store refusal → its code; the rest
// as mailErrorResponse. Every router write PerformAction makes is announced with MailboxChanged for its accounts, and
// each label write with its message's.

func init() {
	registerRead(readSpec{
		Kind:        api.ActionCatalogKind,
		Uncancelled: func(api.Request) bool { return true },
		Has:         func(r api.Request) bool { return r.ActionCatalog != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			result, err := actions.Catalog(ctx, db, r.ActionCatalog.AccountIDs)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{ActionCatalogResult: &result}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.ReadActionKind,
		Uncancelled: func(api.Request) bool { return true },
		Has:         func(r api.Request) bool { return r.ReadAction != nil },
		// ReadAction refuses every action of this build (none is read-class) before a store is needed.
		Validate: func(r api.Request) error { return actions.ReadRefusal(*r.ReadAction) },
		Answer: func(context.Context, *sqlite.DB, api.Request) (api.Result, error) {
			return api.Result{}, errors.New("ReadAction answers nothing in this build")
		},
	})
	registerSubmit(submitSpec{Kind: api.PerformActionKind, Has: func(r api.Request) bool { return r.PerformAction != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.performAction(ctx, *request.PerformAction, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugMailActionVectorKind, Has: func(r api.Request) bool { return r.DebugMailActionVector != nil },
		DebugOnly: true,
		Answer: func(_ *core, _ context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			v := request.DebugMailActionVector
			expect, err := actionpolicy.CaseExpect(string(v.File), []byte(v.Input))
			if err != nil {
				return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
			}
			return okResponse(api.Result{DebugMailActionVectorResult: &api.DebugMailActionVectorResult{Expect: string(expect)}})
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugFeatureAvailabilityVectorKind, Has: func(r api.Request) bool { return r.DebugFeatureAvailabilityVector != nil },
		DebugOnly: true,
		Answer: func(_ *core, _ context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			expect, err := features.CaseExpect([]byte(request.DebugFeatureAvailabilityVector.Input))
			if err != nil {
				return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
			}
			return okResponse(api.Result{DebugFeatureAvailabilityVectorResult: &api.DebugFeatureAvailabilityVectorResult{Expect: string(expect)}})
		},
	})
}

// newActionExecutor is the writer's executor over its store, router and engine (startRouter calls it).
func (c *core) newActionExecutor() *actions.Executor {
	if c.sync.actionKey == nil {
		c.sync.actionKey = make([]byte, 32)
		_, _ = rand.Read(c.sync.actionKey)
	}
	db := c.sync.store
	return actions.New(actions.Config{Store: db, Router: c.sync.router, Folders: c.sync.engine, Key: c.sync.actionKey, Now: c.actionNow,
		FailureText: func(err error) string {
			if response := intentErrorResponse(err); response.Error != nil {
				return response.Error.Message
			}
			return err.Error()
		},
		FailureCode: func(err error) api.CoreErrorCode {
			if response := intentErrorResponse(err); response.Error != nil {
				return response.Error.Code
			}
			return api.CoreErrorCodeMailRefused
		},
		LabelChanged: func(messageID string, seq int64) { c.mailChanged(c.ctx, messageID, seq) }})
}

func (c *core) performAction(ctx context.Context, request api.PerformAction, submitted bool) api.ResponseEnvelope {
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, "PerformAction needs the writer core")
	}
	if !submitted {
		return errorResponse(api.CoreErrorCodeUnsupportedRequest, "PerformAction may wait on the network: submit only")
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
	result, err := executor.Perform(ctx, request)
	if err != nil {
		var invalid *actions.InvalidError
		var refused *agentgrants.RefusedError
		switch {
		case errors.As(err, &invalid):
			return errorResponse(api.CoreErrorCodeInvalidRequest, invalid.Message)
		case errors.Is(err, actions.ErrNoTargets):
			return errorResponse(api.CoreErrorCodeNotFound, err.Error())
		case errors.As(err, &refused):
			response := errorResponse(api.CoreErrorCodeForbidden, refused.Message)
			if refused.Reason != "" {
				reason := refused.Reason
				response.Error.AgentRefusal = &reason
			}
			return response
		}
		return intentErrorResponse(err)
	}
	var touched []string
	for _, target := range result.Targets {
		if target.AccountID != nil && target.OperationID != nil {
			touched = append(touched, *target.AccountID)
		}
	}
	// A held change (#71) names its accounts on its approval: the queue's change is announced for them.
	if result.ApprovalID != nil {
		if held, err := db.ActionApproval(ctx, *result.ApprovalID); err == nil && held != nil {
			touched = append(touched, held.AccountIDs...)
		}
	}
	c.announceRouterWrite(ctx, db, before, touched...)
	return okResponse(api.Result{ActionResult: &result})
}
