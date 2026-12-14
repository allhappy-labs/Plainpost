package rules

import (
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ActionState is where one rule decision's provider work stands.
type ActionState string

const (
	StatePending ActionState = "pending"
	StateRunning ActionState = "running"
	StateDone    ActionState = "done"
	StateFailed  ActionState = "failed"
	StateSkipped ActionState = "skipped"
)

// MaxAttempts bounds how often one decision's provider work is tried. An attempt
// the mailbox lane never started is given back.
const MaxAttempts = 6

// ErrTargetNotReady: the mailbox an action needs exists but has not been synced
// yet. Like an unavailable mailbox lane, nothing ran: the action waits. It is
// mail.ErrMailboxNotObserved, the one "not observed yet" every caller checks.
var ErrTargetNotReady = mail.ErrMailboxNotObserved

// ErrNoDestination: the account has no mailbox with the role a move needs (no
// Junk folder, no archive). The action ends as skipped; the message stays put.
var ErrNoDestination = errors.New("rules: the account has no destination mailbox for this action")

// ActionRow is one rule decision: an action for one message, from these rules.
type ActionRow struct {
	Account      identity.AccountID
	Logical      identity.LogicalMailboxID
	MessageID    string
	RFCMessageID string // the Message-ID header; "" when the message has none
	Action       Action
	RuleIDs      []string
	RunID        string // empty for ingest; the device's run ID for an existing-mail run
	State        ActionState
}

// ClaimedAction is a leased decision the rules worker runs now.
type ClaimedAction struct {
	Logical   identity.LogicalMailboxID
	MessageID string
	Action    Action
	RuleIDs   []string
	Attempts  int // including this one
	// DeferredSince is when the action first waited for a mailbox it could not
	// reach (zero when it has not); waiting is bounded from then.
	DeferredSince time.Time
}

// DecisionKey names a message the ingest hook may decide for.
type DecisionKey struct {
	MessageID    string
	RFCMessageID string
}

// MailboxIdentity is a logical mailbox and the provider address devices derive
// its account ID from.
type MailboxIdentity struct {
	Logical          identity.LogicalMailboxID
	ProviderIdentity string
}
