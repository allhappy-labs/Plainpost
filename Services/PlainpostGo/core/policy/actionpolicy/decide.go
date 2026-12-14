package actionpolicy

import (
	"slices"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// Decide is the one policy decision for an action (design, sections 4.1 and 4.2; owner decision O1 B, scoped). In
// order:
//
//  1. A shell action is never performed by the core: deny shell_effect.
//  2. An origin this build doesn't know: deny unknown_origin.
//  3. An external actor needs a grant (grant_required). A grant, whoever brings it, must be in force (not revoked,
//     notBefore ≤ now < expiresAt), cover every target's mailbox, and hold the action's capability class.
//  4. The actor's row of the default matrix (decideHuman, decideAgent, decideRule, decideExternal).
//  5. An entry with confirm "always" turns allow into confirm (confirm_always).
//  6. A confirm nobody can answer now (an external actor, or an unattended run) becomes queue, same reason.
//
// Confirm and queue carry a card.
func Decide(in Input) Decision {
	if in.Entry.Effect != mailactionsv1.ActionEffectCore {
		return deny(ReasonShellEffect)
	}
	switch in.Actor.Origin {
	case OriginHuman, OriginAgent, OriginRule:
	default:
		return deny(ReasonUnknownOrigin)
	}
	external := in.Actor.External()
	if external && in.Grant == nil {
		return deny(ReasonGrantRequired)
	}
	if in.Grant != nil {
		if reason := checkGrant(*in.Grant, in.Entry.Capability, in.Facts, in.Now); reason != "" {
			return deny(reason)
		}
	}

	var verdict Verdict
	var reason Reason
	switch {
	case external:
		verdict, reason = decideExternal(in)
	case in.Actor.Origin == OriginHuman:
		verdict, reason = decideHuman(in)
	case in.Actor.Origin == OriginAgent:
		verdict, reason = decideAgent(in)
	default:
		verdict, reason = decideRule(in)
	}
	if verdict == Allow && in.Entry.Confirm == mailactionsv1.ActionConfirmAlways {
		verdict, reason = Confirm, ReasonConfirmAlways
	}
	if verdict == Confirm && (external || !in.Context.Attended) {
		verdict = Queue
	}
	switch verdict {
	case Allow:
		return Decision{Verdict: Allow}
	case Deny:
		return deny(reason)
	}
	return Decision{Verdict: verdict, Reason: reason, Card: card(in)}
}

func deny(reason Reason) Decision { return Decision{Verdict: Deny, Reason: reason} }

func checkGrant(grant Grant, capability mailactionsv1.ActionCapability, facts Facts, now time.Time) Reason {
	switch {
	case grant.Revoked:
		return ReasonGrantRevoked
	case !now.Before(grant.ExpiresAt):
		return ReasonGrantExpired
	case now.Before(grant.NotBefore):
		return ReasonGrantNotYetValid
	}
	if grant.LogicalMailboxIDs != nil {
		for _, mailbox := range facts.LogicalMailboxIDs {
			if !slices.Contains(grant.LogicalMailboxIDs, mailbox) {
				return ReasonGrantMailbox
			}
		}
	}
	if !slices.Contains(grant.Capabilities, capability) {
		return ReasonCapabilityNotGranted
	}
	return ""
}

// trashes: the action moves its targets to Trash. mail.trash always does; a move does when the core found the
// destination is the account's Trash.
func trashes(in Input) bool {
	return in.Entry.ID == "mail.trash" || in.Facts.DestinationIsTrash
}

// unscoped: some target wasn't read or shown in this run.
func unscoped(in Input) bool {
	for _, id := range in.Facts.TargetIDs {
		if !slices.Contains(in.Context.ScopeMessageIDs, id) {
			return true
		}
	}
	return false
}

func newRecipients(in Input) []string {
	var addresses []string
	for _, recipient := range in.Facts.Recipients {
		if !recipient.InConversation {
			addresses = append(addresses, recipient.Address)
		}
	}
	return addresses
}

// decideHuman: a person in the UI or at a terminal. Their own Send is its own confirmation (Undo Send covers it);
// erase asks.
func decideHuman(in Input) (Verdict, Reason) {
	switch in.Entry.Capability {
	case mailactionsv1.ActionCapabilityRead, mailactionsv1.ActionCapabilityDraft, mailactionsv1.ActionCapabilityChange,
		mailactionsv1.ActionCapabilitySend:
		return Allow, ""
	case mailactionsv1.ActionCapabilityErase:
		return Confirm, ReasonErase
	}
	return Deny, ReasonNotPermitted
}

// decideAgent: the in-app agent (Ask Mail) or the app's own runner, attended or not, clean or tainted.
func decideAgent(in Input) (Verdict, Reason) {
	attended, tainted := in.Context.Attended, in.Context.Tainted
	switch in.Entry.Capability {
	case mailactionsv1.ActionCapabilityRead:
		return Allow, ""
	case mailactionsv1.ActionCapabilityDraft:
		if !attended {
			return Queue, ReasonUnattended
		}
		if tainted && len(newRecipients(in)) > 0 {
			return Confirm, ReasonNewRecipients
		}
		return Allow, ""
	case mailactionsv1.ActionCapabilityChange:
		count := len(in.Facts.TargetIDs)
		switch {
		case trashes(in):
			return Confirm, ReasonTrash // queue when unattended (Decide, step 6)
		case !attended && tainted:
			return Queue, ReasonTaintedChange
		case tainted && count > 1:
			return Confirm, ReasonTaintedBulk
		case tainted && unscoped(in):
			return Confirm, ReasonTaintedUnscoped
		case count > BulkConfirmThreshold:
			return Confirm, ReasonBulkChange
		}
		return Allow, ""
	case mailactionsv1.ActionCapabilitySend:
		return Confirm, ReasonSend
	}
	return Deny, ReasonNotPermitted
}

// decideRule: a mail rule reads and changes; it never drafts, sends or erases.
func decideRule(in Input) (Verdict, Reason) {
	switch in.Entry.Capability {
	case mailactionsv1.ActionCapabilityRead, mailactionsv1.ActionCapabilityChange:
		return Allow, ""
	}
	return Deny, ReasonNotPermitted
}

// decideExternal: an agent outside the app under a grant (Decide checked the grant). It is always treated as
// tainted, and never gets a card: what a person must see waits in the approval queue.
func decideExternal(in Input) (Verdict, Reason) {
	switch in.Entry.Capability {
	case mailactionsv1.ActionCapabilityRead, mailactionsv1.ActionCapabilityDraft:
		return Allow, ""
	case mailactionsv1.ActionCapabilityChange:
		if len(in.Facts.TargetIDs) > BulkConfirmThreshold {
			return Queue, ReasonBulkChange
		}
		return Allow, ""
	case mailactionsv1.ActionCapabilitySend:
		return Queue, ReasonSend
	case mailactionsv1.ActionCapabilityErase:
		return Queue, ReasonErase
	}
	return Deny, ReasonNotPermitted
}

func card(in Input) *Card {
	return &Card{
		TargetCount:   len(in.Facts.TargetIDs),
		Destination:   in.Facts.Destination,
		Trash:         trashes(in),
		NewRecipients: newRecipients(in),
		ShowBody:      in.Entry.Capability == mailactionsv1.ActionCapabilitySend,
	}
}
