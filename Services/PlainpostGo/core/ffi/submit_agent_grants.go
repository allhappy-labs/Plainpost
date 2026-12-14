package ffi

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/agentgrants"
	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The local agent grants (agent-actions slice 7, #27, #28, #48; design §8, owner decision 2026-11-21;
// core/agentgrants; README, "Agent grants"):
//
//   - IssueAgentGrant (call or submit, writer only): a person approved an MCP client in Settings; the grant is stored
//     under the ID its idempotency key derives (a retry answers the same grant).
//   - RevokeAgentGrant (call or submit, writer only): the grant is void from now on.
//   - AgentGrants (a read, any role): every grant, for Settings, with its state at the core's clock.
//   - DebugActionClock (debugHooks; call or submit, either role): the clock the executor and the grants read.
//   - DebugSeedAgentGrantSequence (debugHooks; call or submit, writer only): a grant's last accepted sequence.
//
// The app alone sends the first three (appOnly admission); a signed PerformAction names a grant and the executor
// loads it (core/actions).

func init() {
	registerSubmit(submitSpec{Kind: api.IssueAgentGrantKind, Has: func(r api.Request) bool { return r.IssueAgentGrant != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			return c.issueAgentGrant(ctx, *request.IssueAgentGrant)
		},
	})
	registerSubmit(submitSpec{Kind: api.RevokeAgentGrantKind, Has: func(r api.Request) bool { return r.RevokeAgentGrant != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			return c.revokeAgentGrant(ctx, *request.RevokeAgentGrant)
		},
	})
	registerRead(readSpec{
		Kind:        api.AgentGrantsKind,
		Uncancelled: func(api.Request) bool { return true },
		Has:         func(r api.Request) bool { return r.AgentGrants != nil },
		AnswerFiles: func(c *core, ctx context.Context, db *sqlite.DB, _ api.Request) (api.Result, error) {
			records, err := db.AgentGrants(ctx)
			if err != nil {
				return api.Result{}, err
			}
			now := c.actionNow()
			out := api.AgentGrantsResult{Grants: make([]api.AgentGrant, 0, len(records))}
			for _, record := range records {
				grant, err := agentgrants.API(record, now)
				if err != nil {
					return api.Result{}, err
				}
				out.Grants = append(out.Grants, grant)
			}
			return api.Result{AgentGrantsResult: &out}, nil
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugActionClockKind, Has: func(r api.Request) bool { return r.DebugActionClock != nil },
		DebugOnly: true,
		Answer: func(c *core, _ context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			if now := request.DebugActionClock.Now; now != nil {
				whole := int64(*now)
				at := time.Unix(whole, int64((*now-float64(whole))*1e9)).UTC()
				c.actionClock.Store(&at)
			} else {
				c.actionClock.Store(nil)
			}
			return okResponse(api.Result{Accepted: &api.Accepted{}})
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugSeedAgentGrantSequenceKind, Has: func(r api.Request) bool { return r.DebugSeedAgentGrantSequence != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			if ctx == nil {
				ctx = c.ctx
			}
			defer c.useStore()()
			db, refusal := c.agentGrantWriter(api.DebugSeedAgentGrantSequenceKind)
			if refusal != nil {
				return *refusal
			}
			seed := request.DebugSeedAgentGrantSequence
			switch _, err := db.ClaimAgentGrantSequence(ctx, seed.GrantID, seed.LastSequence, secondsOf(c.actionNow())); {
			case errors.Is(err, sqlite.ErrAgentGrantNotFound):
				return errorResponse(api.CoreErrorCodeNotFound, "No agent grant has this grantID.")
			case err != nil && !errors.Is(err, sqlite.ErrAgentSequenceReplayed):
				return mailErrorResponse(err)
			}
			return okResponse(api.Result{Accepted: &api.Accepted{}})
		},
	})

	registerBounds("issueAgentGrant", func(r api.Request, b *bounds) {
		g := r.IssueAgentGrant
		if g == nil {
			return
		}
		b.text("idempotencyKey", g.IdempotencyKey, api.IssueAgentGrantIdempotencyKeyMinLength, api.IssueAgentGrantIdempotencyKeyMaxLength)
		b.text("label", g.Label, api.IssueAgentGrantLabelMinLength, api.IssueAgentGrantLabelMaxLength)
		b.text("clientName", g.ClientName, api.IssueAgentGrantClientNameMinLength, api.IssueAgentGrantClientNameMaxLength)
		b.text("agentKey", g.AgentKey, api.IssueAgentGrantAgentKeyMinLength, api.IssueAgentGrantAgentKeyMaxLength)
		b.items("capabilities", len(g.Capabilities), api.IssueAgentGrantCapabilitiesMinItems, api.IssueAgentGrantCapabilitiesMaxItems)
		if !uniqueStrings(g.Capabilities) {
			b.problems = append(b.problems, errDuplicate("capabilities"))
		}
		if g.LogicalMailboxIDs != nil {
			b.items("logicalMailboxIDs", len(g.LogicalMailboxIDs), api.IssueAgentGrantLogicalMailboxIDsMinItems, api.IssueAgentGrantLogicalMailboxIDsMaxItems)
		}
		if !uniqueStrings(g.LogicalMailboxIDs) {
			b.problems = append(b.problems, errDuplicate("logicalMailboxIDs"))
		}
		for _, id := range g.LogicalMailboxIDs {
			b.text("logicalMailboxIDs[]", id, api.IssueAgentGrantLogicalMailboxIDsItemMinLength, api.IssueAgentGrantLogicalMailboxIDsItemMaxLength)
		}
		actionActorBounds(b, "issuedBy", g.IssuedBy)
	})
	registerBounds("debugSeedAgentGrantSequence", func(r api.Request, b *bounds) {
		if s := r.DebugSeedAgentGrantSequence; s != nil {
			b.text("grantID", s.GrantID, api.DebugSeedAgentGrantSequenceGrantIDMinLength, api.DebugSeedAgentGrantSequenceGrantIDMaxLength)
			b.number("lastSequence", s.LastSequence, api.DebugSeedAgentGrantSequenceLastSequenceMinimum, api.DebugSeedAgentGrantSequenceLastSequenceMaximum)
		}
	})
	registerBounds("revokeAgentGrant", func(r api.Request, b *bounds) {
		g := r.RevokeAgentGrant
		if g == nil {
			return
		}
		b.text("grantID", g.GrantID, api.RevokeAgentGrantGrantIDMinLength, api.RevokeAgentGrantGrantIDMaxLength)
		actionActorBounds(b, "revokedBy", g.RevokedBy)
	})
}

// actionActorBounds checks an actor's members' lengths.
func actionActorBounds(b *bounds, name string, a api.ActionActor) {
	b.optionalText(name+".runID", a.RunID, api.ActionActorRunIDMinLength, api.ActionActorRunIDMaxLength)
	b.optionalText(name+".grantID", a.GrantID, api.ActionActorGrantIDMinLength, api.ActionActorGrantIDMaxLength)
}

// actionNow is the executor's and the grants' clock: DebugActionClock's time, else the wall clock.
func (c *core) actionNow() time.Time {
	if at := c.actionClock.Load(); at != nil {
		return *at
	}
	return time.Now()
}

// agentGrantWriter is the writer's store for an agent grant write, or the refusal: a reader, no store. The caller
// holds the store (useStore).
func (c *core) agentGrantWriter(kind string) (*sqlite.DB, *api.ResponseEnvelope) {
	switch {
	case c.config.Role != api.CoreRoleWriter:
		response := errorResponse(api.CoreErrorCodeForbidden, kind+" needs the writer core")
		return nil, &response
	case c.sync.store == nil:
		response := errorResponse(api.CoreErrorCodeStoreUnavailable, "the core has no store open")
		return nil, &response
	}
	return c.sync.store, nil
}

func (c *core) issueAgentGrant(ctx context.Context, request api.IssueAgentGrant) api.ResponseEnvelope {
	if ctx == nil {
		ctx = c.ctx
	}
	defer c.useStore()()
	db, refusal := c.agentGrantWriter(api.IssueAgentGrantKind)
	if refusal != nil {
		return *refusal
	}
	now := c.actionNow()
	// A retry of a stored grant's request answers it, even once the grant has expired.
	if fingerprint, err := agentgrants.Fingerprint(request); err == nil {
		if stored, err := db.AgentGrant(ctx, agentgrants.GrantIDFor(request.IdempotencyKey)); err != nil {
			return mailErrorResponse(err)
		} else if stored != nil && stored.IssueFingerprint == fingerprint {
			return agentGrantResponse(*stored, now)
		}
	}
	record, err := agentgrants.Issue(request, now)
	var invalid *agentgrants.InvalidError
	if errors.As(err, &invalid) {
		return errorResponse(api.CoreErrorCodeInvalidRequest, invalid.Message)
	}
	if err != nil {
		return errorResponse(api.CoreErrorCodeInternal, err.Error())
	}
	stored, err := db.IssueAgentGrant(ctx, sqlite.AgentGrantIssue{Grant: record, MaxInForce: agentgrants.MaxInForce,
		PruneBefore: secondsOf(now.Add(-agentgrants.KeptAfterEnd)), Now: secondsOf(now)})
	switch {
	case errors.Is(err, sqlite.ErrAgentGrantKeyReused):
		return errorResponse(api.CoreErrorCodeInvalidRequest, "idempotencyKey already issued another grant: use a new key")
	case errors.Is(err, sqlite.ErrAgentKeyHeld):
		return errorResponse(api.CoreErrorCodeInvalidRequest, "Another grant in force holds this agent key: revoke it first.")
	case errors.Is(err, sqlite.ErrAgentGrantLimit):
		return errorResponse(api.CoreErrorCodeInvalidRequest, "As many agent grants as allowed are in force: revoke one first.")
	case err != nil:
		return mailErrorResponse(err)
	}
	return agentGrantResponse(stored, now)
}

func (c *core) revokeAgentGrant(ctx context.Context, request api.RevokeAgentGrant) api.ResponseEnvelope {
	if ctx == nil {
		ctx = c.ctx
	}
	defer c.useStore()()
	db, refusal := c.agentGrantWriter(api.RevokeAgentGrantKind)
	if refusal != nil {
		return *refusal
	}
	if _, ok := agentgrants.ParseUUID(request.GrantID); !ok {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "grantID is not a canonical lowercase UUID")
	}
	if request.RevokedBy.Origin != api.ActionActorOriginHuman || request.RevokedBy.GrantID != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "revokedBy: a person (origin human, no grantID) revokes a grant")
	}
	by, err := json.Marshal(request.RevokedBy)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInternal, err.Error())
	}
	now := c.actionNow()
	stored, err := db.RevokeAgentGrant(ctx, request.GrantID, string(by), secondsOf(now))
	switch {
	case errors.Is(err, sqlite.ErrAgentGrantNotFound):
		return errorResponse(api.CoreErrorCodeNotFound, "No agent grant has this grantID.")
	case err != nil:
		return mailErrorResponse(err)
	}
	return agentGrantResponse(stored, now)
}

func agentGrantResponse(record sqlite.AgentGrantRecord, now time.Time) api.ResponseEnvelope {
	grant, err := agentgrants.API(record, now)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInternal, err.Error())
	}
	return okResponse(api.Result{AgentGrantResult: &api.AgentGrantResult{Grant: grant}})
}
