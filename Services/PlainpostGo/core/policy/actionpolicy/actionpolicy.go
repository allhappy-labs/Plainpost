// Package actionpolicy is the action contract's one decision point and its pure rules (agent-actions design,
// docs/plans/2026-11-19-agent-actions-design.md, sections 2 and 4; Protocol/mail-actions-v1): Validate checks an
// action's arguments, Decide says whether an actor may perform it now, Inverse records how to undo it, and
// ResultUntrusted and RunTainted carry the taint of third-party mail through a run. Nothing here touches a store
// or a provider: core/actions (slice 5) calls these before it executes.
package actionpolicy

import (
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// Origin says whose decision an action is (team-foundations design, section 2.7).
type Origin string

const (
	OriginHuman Origin = "human"
	OriginAgent Origin = "agent"
	OriginRule  Origin = "rule"
)

// Surface is where an action came from (team-foundations design, section 2.7). It is forward-compatible: a value
// this build doesn't list is kept, and an agent on it is treated as external.
type Surface string

const (
	SurfaceUI        Surface = "ui"
	SurfaceShortcut  Surface = "shortcut"
	SurfaceAgentChat Surface = "agent_chat"
	SurfaceMCP       Surface = "mcp"
	SurfaceCLI       Surface = "cli"
	SurfaceLocalAPI  Surface = "local_api"
	SurfaceRule      Surface = "rule"
)

// Actor is the actor of an action: `{origin, runID?, surface?}` (team-foundations design, sections 2.7 and 7). The
// principal (device or grant) is never part of it: the core takes that from the verified request.
type Actor struct {
	Origin  Origin  `json:"origin"`
	RunID   string  `json:"runID,omitempty"`
	Surface Surface `json:"surface,omitempty"`
}

// External reports whether the actor is the agent-actions design's `external` kind: an agent outside the app (MCP,
// the CLI, the Local API, an outside agent) acting through a grant. The in-app agent is `agent_chat`, or no surface
// (a runner of the app's own); an agent on any other surface, including one this build doesn't know, is external.
func (a Actor) External() bool {
	return a.Origin == OriginAgent && a.Surface != "" && a.Surface != SurfaceAgentChat
}

// Grant is an agent grant as the policy needs it (team-foundations design, section 2.5: agent-grant.v1). Grants
// aren't built yet; the caller passes what the verified grant says.
type Grant struct {
	GrantID      string                           `json:"grantID"`
	Capabilities []mailactionsv1.ActionCapability `json:"capabilities"`
	// LogicalMailboxIDs limits the grant to these mailboxes; nil is every mailbox the person may use.
	LogicalMailboxIDs []string  `json:"logicalMailboxIDs,omitempty"`
	NotBefore         time.Time `json:"notBefore"`
	ExpiresAt         time.Time `json:"expiresAt"`
	Revoked           bool      `json:"revoked,omitempty"`
}

// Context is what the caller knows about the run (design, section 3.1: PerformAction's context).
type Context struct {
	// Attended: a person is there to answer a card now.
	Attended bool `json:"attended"`
	// Tainted: the run has read third-party mail (RunTainted).
	Tainted bool `json:"tainted"`
	// ScopeMessageIDs are the messages the run read or showed.
	ScopeMessageIDs []string `json:"scopeMessageIDs,omitempty"`
}

// Recipient is one recipient of a draft or a send, and whether they already take part in the source conversation.
type Recipient struct {
	Address        string `json:"address"`
	InConversation bool   `json:"inConversation"`
}

// Facts are what the core derives from the action and the store before it decides (design, section 4.1).
type Facts struct {
	TargetIDs          []string    `json:"targetIDs,omitempty"`
	Destination        string      `json:"destination,omitempty"`
	DestinationIsTrash bool        `json:"destinationIsTrash,omitempty"`
	Recipients         []Recipient `json:"recipients,omitempty"`
	// LogicalMailboxIDs are the mailboxes the targets are in, checked against a grant's.
	LogicalMailboxIDs []string `json:"logicalMailboxIDs,omitempty"`
}

// Input is everything Decide reads. Now is explicit: nothing here reads the clock.
type Input struct {
	Entry   mailactionsv1.ActionCatalogEntry
	Actor   Actor
	Grant   *Grant
	Context Context
	Facts   Facts
	Now     time.Time
}

// Verdict is Decide's answer (design, section 4.1).
type Verdict string

const (
	// Allow: perform it.
	Allow Verdict = "allow"
	// Confirm: a person answers a card now.
	Confirm Verdict = "confirm"
	// Queue: a person approves it later in the app (the approval queue).
	Queue Verdict = "queue"
	// Deny: refuse it.
	Deny Verdict = "deny"
)

// Reason says why a verdict isn't allow. The codes are stable: callers and vectors match on them.
type Reason string

const (
	// Deny reasons.
	ReasonShellEffect          Reason = "shell_effect"
	ReasonUnknownOrigin        Reason = "unknown_origin"
	ReasonGrantRequired        Reason = "grant_required"
	ReasonGrantRevoked         Reason = "grant_revoked"
	ReasonGrantExpired         Reason = "grant_expired"
	ReasonGrantNotYetValid     Reason = "grant_not_yet_valid"
	ReasonGrantMailbox         Reason = "grant_mailbox"
	ReasonCapabilityNotGranted Reason = "capability_not_granted"
	ReasonNotPermitted         Reason = "not_permitted"

	// Confirm and queue reasons.
	ReasonConfirmAlways   Reason = "confirm_always"
	ReasonTrash           Reason = "trash"
	ReasonBulkChange      Reason = "bulk_change"
	ReasonTaintedBulk     Reason = "tainted_bulk"
	ReasonTaintedUnscoped Reason = "tainted_unscoped"
	ReasonTaintedChange   Reason = "tainted_change"
	ReasonNewRecipients   Reason = "new_recipients"
	ReasonSend            Reason = "send"
	ReasonErase           Reason = "erase"
	ReasonUnattended      Reason = "unattended"
)

// Card is what a confirmation card or an approval-queue entry shows (design, sections 3.1 and 4.3).
type Card struct {
	TargetCount   int      `json:"targetCount"`
	Destination   string   `json:"destination,omitempty"`
	Trash         bool     `json:"trash,omitempty"`
	NewRecipients []string `json:"newRecipients,omitempty"`
	// ShowBody: the card shows the body (or its diff from the version the person last saw): every send.
	ShowBody bool `json:"showBody,omitempty"`
}

// Decision is Decide's result. Reason is empty and Card nil for allow; Card is set for confirm and queue.
type Decision struct {
	Verdict Verdict `json:"verdict"`
	Reason  Reason  `json:"reason,omitempty"`
	Card    *Card   `json:"card,omitempty"`
}

// BulkConfirmThreshold is the most targets an untainted agent change runs without a card (today's
// bulkConfirmThreshold, design section 4.2).
const BulkConfirmThreshold = 25

// Entry returns the catalogue entry of an action ID, and whether this build has it.
func Entry(id string) (mailactionsv1.ActionCatalogEntry, bool) {
	for _, entry := range mailactionsv1.Catalog() {
		if entry.ID == id {
			return entry, true
		}
	}
	return mailactionsv1.ActionCatalogEntry{}, false
}
