package rules

import (
	"context"
	"encoding/json"
	policy "github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	// ApplyGrace is how long a device's existing-mail request waits on the Node after it
	// arrived before the Node acts on it. A device holds the request until its 8 s Undo
	// window ends, so this is slack for an Undo pressed at the very end: a request deleted
	// inside it is never applied.
	ApplyGrace = 15 * time.Second
	// MaxApplyMessages bounds one request's Inbox scan per logical mailbox.
	MaxApplyMessages = 5000
	// MissingRuleWait keeps a request for a rule this Node doesn't have yet open that
	// long after it arrived: a device may push the request before the rule (a failed
	// rule push, then a retry). After it, the request is closed with nothing to do.
	MissingRuleWait = 10 * time.Minute
	applyBatch      = 20
)

// ApplyRequest is one device's mail_rule_apply.v1 record ("also move existing mail").
type ApplyRequest struct {
	RunID     string
	Payload   []byte
	ArrivedAt time.Time // when the request reached this Node
}

// Envelope is one Inbox message as a rule sees it.
type Envelope struct {
	MessageID    string
	RFCMessageID string // the Message-ID header; "" when the message has none
	Message      Message
}

type ApplyStore interface {
	// PendingApplyRequests lists live requests that arrived no later than olderThan and
	// have no recorded run yet, oldest first.
	PendingApplyRequests(ctx context.Context, account identity.AccountID, olderThan time.Time, limit int) ([]ApplyRequest, error)
	RuleRecord(ctx context.Context, account identity.AccountID, ruleID string) ([]byte, bool, error)
	MailboxIdentities(ctx context.Context, account identity.AccountID) ([]MailboxIdentity, error)
	InboxEnvelopes(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, limit int) ([]Envelope, error)
	// RecordRuleRun queues the run's actions and closes its request, once. It leaves out
	// every message a rule already acted on (the Node's marker is per message), and
	// queues nothing for a request deleted meanwhile.
	RecordRuleRun(ctx context.Context, account identity.AccountID, runID, ruleID string, rows []ActionRow) error
}

// ProcessApplyRequests turns each due mail_rule_apply.v1 request into pending actions
// over the current Inbox of every Node mailbox in the rule's scope. Notification
// suppression never applies to existing mail. A request it can't act on (unreadable,
// for a rule it can't read, or for a rule still missing MissingRuleWait after the
// request arrived) is closed with nothing to do, so it is never retried.
func ProcessApplyRequests(ctx context.Context, account identity.AccountID, store ApplyStore, now time.Time) error {
	requests, err := store.PendingApplyRequests(ctx, account, now.Add(-ApplyGrace), applyBatch)
	if err != nil {
		return err
	}
	for _, request := range requests {
		var apply struct {
			Kind   string `json:"kind"`
			RunID  string `json:"runID"`
			RuleID string `json:"ruleID"`
		}
		if json.Unmarshal(request.Payload, &apply) != nil || apply.Kind != ApplyRecordKind || apply.RunID != request.RunID || apply.RuleID == "" {
			if err := store.RecordRuleRun(ctx, account, request.RunID, "", nil); err != nil {
				return err
			}
			continue
		}
		rows, found, err := applyRows(ctx, account, store, request.RunID, apply.RuleID)
		if err != nil {
			return err
		}
		if !found && now.Sub(request.ArrivedAt) < MissingRuleWait {
			continue // the rule may still be on its way
		}
		if err := store.RecordRuleRun(ctx, account, request.RunID, apply.RuleID, rows); err != nil {
			return err
		}
	}
	return nil
}

// applyRows evaluates the rule against each in-scope Inbox. found is false when the
// Node has no live record of the rule; an unreadable one gives no rows.
func applyRows(ctx context.Context, account identity.AccountID, store ApplyStore, runID, ruleID string) (rows []ActionRow, found bool, err error) {
	raw, found, err := store.RuleRecord(ctx, account, ruleID)
	if err != nil || !found {
		return nil, found, err
	}
	rule, err := DecodeRecord(raw)
	if err != nil {
		return nil, true, nil
	}
	mailboxes, err := store.MailboxIdentities(ctx, account)
	if err != nil {
		return nil, true, err
	}
	for _, mailbox := range mailboxes {
		accountID := StableAccountID(mailbox.ProviderIdentity)
		if !policy.ScopeIncludes(rule, accountID) {
			continue
		}
		envelopes, err := store.InboxEnvelopes(ctx, account, mailbox.Logical, MaxApplyMessages)
		if err != nil {
			return nil, true, err
		}
		for _, envelope := range envelopes {
			for _, action := range Evaluate(envelope.Message, accountID, []Rule{rule}).Actions {
				if action == ActionSuppressNotification {
					continue
				}
				rows = append(rows, ActionRow{
					Account: account, Logical: mailbox.Logical, MessageID: envelope.MessageID, RFCMessageID: envelope.RFCMessageID,
					Action: action, RuleIDs: []string{rule.ID}, RunID: runID, State: StatePending,
				})
			}
		}
	}
	return rows, true, nil
}
