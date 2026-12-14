package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The action contract requests' schema bounds (agent-actions slices 5 and 7). The action's own bounds are
// mail-actions-v1's, checked by the executor (actionpolicy.Validate: invalid_request with its reason and field).

func init() {
	actor := func(b *bounds, a api.ActionActor) { actionActorBounds(b, "actor", a) }
	// The retired grant object keeps its bounds; the executor refuses it whatever it holds.
	grant := func(b *bounds, g *api.ActionGrant) {
		if g == nil {
			return
		}
		b.text("grant.grantID", g.GrantID, api.ActionGrantGrantIDMinLength, api.ActionGrantGrantIDMaxLength)
		b.items("grant.capabilities", len(g.Capabilities), 0, api.ActionGrantCapabilitiesMaxItems)
		if !uniqueStrings(g.Capabilities) {
			b.problems = append(b.problems, errDuplicate("grant.capabilities"))
		}
		b.items("grant.logicalMailboxIDs", len(g.LogicalMailboxIDs), 0, api.ActionGrantLogicalMailboxIDsMaxItems)
		if !uniqueStrings(g.LogicalMailboxIDs) {
			b.problems = append(b.problems, errDuplicate("grant.logicalMailboxIDs"))
		}
		for _, id := range g.LogicalMailboxIDs {
			b.text("grant.logicalMailboxIDs[]", id, api.ActionGrantLogicalMailboxIDsItemMinLength, api.ActionGrantLogicalMailboxIDsItemMaxLength)
		}
	}
	context := func(b *bounds, c api.ActionContext) {
		b.items("context.scopeMessageIDs", len(c.ScopeMessageIDs), 0, api.ActionContextScopeMessageIDsMaxItems)
		for _, id := range c.ScopeMessageIDs {
			b.text("context.scopeMessageIDs[]", id, api.ActionContextScopeMessageIDsItemMinLength, api.ActionContextScopeMessageIDsItemMaxLength)
		}
	}
	// Undo names its actor and may name its context (agent-actions design 3.1: undo runs as whoever pressed it).
	registerBounds("undo", func(r api.Request, b *bounds) {
		u := r.Undo
		if u == nil {
			return
		}
		b.text("entryID", u.EntryID, api.UndoEntryIDMinLength, api.UndoEntryIDMaxLength)
		actor(b, u.Actor)
		if u.Context != nil {
			context(b, *u.Context)
		}
	})
	registerBounds("actionCatalog", func(r api.Request, b *bounds) {
		c := r.ActionCatalog
		if c == nil {
			return
		}
		b.items("accountIDs", len(c.AccountIDs), 0, api.ActionCatalogAccountIDsMaxItems)
		if !uniqueStrings(c.AccountIDs) {
			b.problems = append(b.problems, errDuplicate("accountIDs"))
		}
		for _, id := range c.AccountIDs {
			b.text("accountIDs[]", id, api.ActionCatalogAccountIDsItemMinLength, api.ActionCatalogAccountIDsItemMaxLength)
		}
	})
	registerBounds("readAction", func(r api.Request, b *bounds) {
		if a := r.ReadAction; a != nil {
			actor(b, a.Actor)
			grant(b, a.Grant)
			context(b, a.Context)
		}
	})
	registerBounds("performAction", func(r api.Request, b *bounds) {
		p := r.PerformAction
		if p == nil {
			return
		}
		actor(b, p.Actor)
		grant(b, p.Grant)
		context(b, p.Context)
		// A signed request's grant and signature (agent-actions slice 7); the executor checks what they say.
		b.optionalText("grantID", p.GrantID, api.PerformActionGrantIDMinLength, api.PerformActionGrantIDMaxLength)
		if s := p.Signature; s != nil {
			b.number("signature.sequence", s.Sequence, api.AgentRequestSignatureSequenceMinimum, api.AgentRequestSignatureSequenceMaximum)
			b.text("signature.issuedAt", s.IssuedAt, api.AgentRequestSignatureIssuedAtMinLength, api.AgentRequestSignatureIssuedAtMaxLength)
			b.text("signature.value", s.Value, api.AgentRequestSignatureValueMinLength, api.AgentRequestSignatureValueMaxLength)
		}
		if a := p.Approval; a != nil {
			b.text("approval.confirmationToken", a.ConfirmationToken, api.ActionApprovalConfirmationTokenMinLength,
				api.ActionApprovalConfirmationTokenMaxLength)
			if a.Selection != nil {
				b.items("approval.selection", len(a.Selection), api.ActionApprovalSelectionMinItems, api.ActionApprovalSelectionMaxItems)
			}
			if !uniqueStrings(a.Selection) {
				b.problems = append(b.problems, errDuplicate("approval.selection"))
			}
			for _, id := range a.Selection {
				b.text("approval.selection[]", id, api.ActionApprovalSelectionItemMinLength, api.ActionApprovalSelectionItemMaxLength)
			}
		}
		b.text("idempotencyKey", p.IdempotencyKey, api.PerformActionIdempotencyKeyMinLength, api.PerformActionIdempotencyKeyMaxLength)
		// The generations the caller read its targets' accounts at (#75): one per account.
		if p.ExpectedSources != nil {
			b.items("expectedSources", len(p.ExpectedSources), api.PerformActionExpectedSourcesMinItems, api.PerformActionExpectedSourcesMaxItems)
		}
		seenAccounts := map[string]bool{}
		for _, e := range p.ExpectedSources {
			b.text("expectedSources[].accountID", e.AccountID, api.ExpectedMailSourceAccountIDMinLength, api.ExpectedMailSourceAccountIDMaxLength)
			b.number("expectedSources[].generation", e.Generation, api.ExpectedMailSourceGenerationMinimum, unboundedNumber)
			if seenAccounts[e.AccountID] {
				b.problems = append(b.problems, errDuplicate("expectedSources"))
			}
			seenAccounts[e.AccountID] = true
		}
		b.optionalNumber("undoWindowMs", p.UndoWindowMs, api.PerformActionUndoWindowMsMinimum, api.PerformActionUndoWindowMsMaximum)
		b.optionalText("undoTitle", p.UndoTitle, api.PerformActionUndoTitleMinLength, api.PerformActionUndoTitleMaxLength)
	})
	registerBounds("debugMailActionVector", func(r api.Request, b *bounds) {
		if v := r.DebugMailActionVector; v != nil {
			b.atMost("input", v.Input, api.DebugMailActionVectorInputMaxLength)
		}
	})
	registerBounds("debugFeatureAvailabilityVector", func(r api.Request, b *bounds) {
		if v := r.DebugFeatureAvailabilityVector; v != nil {
			b.atMost("input", v.Input, api.DebugFeatureAvailabilityVectorInputMaxLength)
		}
	})
}

func uniqueStrings[T ~string](values []T) bool {
	seen := make(map[T]bool, len(values))
	for _, v := range values {
		if seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}

func errDuplicate(name string) error { return &duplicateError{name} }

type duplicateError struct{ name string }

func (e *duplicateError) Error() string { return e.name + " names one value twice" }
