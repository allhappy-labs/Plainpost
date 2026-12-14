// Package rules runs Plainpost mail rules on the Sync Node: the ingest hook, the
// apply worker and the rule status records. Decoding and evaluating a rule is the
// mail core's (core/policy/rules); this package re-exports the names its callers use
// so the Node's rule code reads as before.
package rules

import policy "github.com/allhappy-labs/plainpost/services/core/policy/rules"

const (
	RecordKind       = policy.RecordKind
	ApplyRecordKind  = policy.ApplyRecordKind
	StatusRecordKind = policy.StatusRecordKind
)

type (
	Action  = policy.Action
	Message = policy.Message
	Result  = policy.Result
	Rule    = policy.Rule
)

const (
	ActionSkipInbox            = policy.ActionSkipInbox
	ActionMarkAsRead           = policy.ActionMarkAsRead
	ActionSuppressNotification = policy.ActionSuppressNotification
	ActionMoveToJunk           = policy.ActionMoveToJunk
)

// DecodeRecord and Evaluate are the core's (core/policy/rules).
func DecodeRecord(raw []byte) (Rule, error) { return policy.DecodeRecord(raw) }

func Evaluate(message Message, accountID string, rules []Rule) Result {
	return policy.Evaluate(message, accountID, rules)
}

// StableAccountID is the account ID devices give the tenant's mailbox at email (core/policy/rules StableAccountID), in
// the personal scope: a Node tenant is a person's until team tenants exist (team-foundations design), and a team
// tenant's mailboxes will take its tenant ID as their scope.
func StableAccountID(email string) string { return policy.StableAccountID(policy.PersonalScope, email) }
