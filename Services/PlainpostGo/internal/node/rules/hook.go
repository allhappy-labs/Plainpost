package rules

import (
	"context"
	"log/slog"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// HookName is the rules hook's name in the ingest registry.
const HookName = "rules"

// HookStore is what the rules hook reads and writes inside the projection commit.
type HookStore interface {
	RuleRecordsTx(ctx context.Context, tx pgx.Tx, account identity.AccountID) ([][]byte, error)
	ProviderIdentityTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) (string, error)
	DecidedRuleMessagesTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, keys []DecisionKey) (map[string]bool, error)
	InsertRuleActionsTx(ctx context.Context, tx pgx.Tx, rows []ActionRow) error
}

// Hook evaluates the account's enabled rules for new Inbox mail inside the
// projection commit, records the decisions in the same transaction, and asks
// notification publication to skip junked and suppressed messages, so a blocked
// message can never notify first.
//
// A message is decided once. The hook runs for every new membership (a Gmail
// message joins Inbox and All Mail; mail moved back to the Inbox is a new
// membership, and on generic IMAP a new message ID), so it skips any message a
// rule already acted on, by message ID or by Message-ID header: mail the user
// rescued from Junk is never junked again. It is deterministic, so a retried
// serializable transaction writes the same rows.
//
// Mail that snooze brings back to the Inbox is a new membership too; rules leave
// it alone (Snoozed), because the user already saw and kept it.
type Hook struct {
	Store HookStore
	// Snoozed reports the mail snooze is bringing back; optional (the Node sets the
	// repository), nil evaluates every message.
	Snoozed SnoozeReturns
	// Active says whether rules run for the tenant in ctx: false while it is paused or
	// suspended. The registry is shared by every tenant, so it reads the tenant from ctx. Nil
	// is always (single mode). A read error fails the hook, and ingest retries the batch.
	Active func(context.Context) (bool, error)
}

// RunsForLifecycle says whether rules run for a hosted tenant in this lifecycle: in every
// one but paused and suspended (an erasing tenant's mail still runs them). The multi-mode
// Active gate asks it (rules-v1 nodeTenantGates vectors).
func RunsForLifecycle(state tenant.Lifecycle) bool {
	return state != tenant.Paused && state != tenant.Suspended
}

// SnoozeReturns reports which messages, by Message-ID, a snooze is moving back to the
// Inbox, or did in the last day (Repository.ReturnedBySnooze). Rules don't run on those
// (snooze spec §4.4). A message without a Message-ID can't be told apart and is evaluated.
type SnoozeReturns interface {
	ReturnedBySnooze(ctx context.Context, tx pgx.Tx, account identity.AccountID, rfcMessageIDs []string) (map[string]bool, error)
}

func (Hook) Name() string { return HookName }

func (h Hook) OnInbound(ctx context.Context, tx pgx.Tx, messages []ingest.InboundMessage) (ingest.Effects, error) {
	effects := ingest.Effects{SuppressNotification: map[string]bool{}}
	if h.Active != nil {
		active, err := h.Active(ctx)
		if err != nil {
			return ingest.Effects{}, err
		}
		if !active {
			return effects, nil
		}
	}
	byAccount := map[string]map[string][]ingest.InboundMessage{}
	for _, message := range messages {
		if !message.InInbox {
			continue
		}
		if byAccount[message.AccountID] == nil {
			byAccount[message.AccountID] = map[string][]ingest.InboundMessage{}
		}
		byAccount[message.AccountID][message.MailboxID] = append(byAccount[message.AccountID][message.MailboxID], message)
	}
	for _, accountText := range sortedKeys(byAccount) {
		account, err := identity.ParseAccountID(accountText)
		if err != nil {
			return ingest.Effects{}, err
		}
		rules, err := h.loadRules(ctx, tx, account)
		if err != nil {
			return ingest.Effects{}, err
		}
		if len(rules) == 0 {
			continue
		}
		mailboxes, err := h.withoutSnoozeReturns(ctx, tx, account, byAccount[accountText])
		if err != nil {
			return ingest.Effects{}, err
		}
		for _, mailboxText := range sortedKeys(mailboxes) {
			logical, err := identity.ParseLogicalMailboxID(mailboxText)
			if err != nil {
				return ingest.Effects{}, err
			}
			rows, err := h.decide(ctx, tx, account, logical, mailboxes[mailboxText], rules, effects)
			if err != nil {
				return ingest.Effects{}, err
			}
			if len(rows) == 0 {
				continue
			}
			if err := h.Store.InsertRuleActionsTx(ctx, tx, rows); err != nil {
				return ingest.Effects{}, err
			}
		}
	}
	return effects, nil
}

// withoutSnoozeReturns drops the messages snooze is bringing back, asking once per
// account and page.
func (h Hook) withoutSnoozeReturns(ctx context.Context, tx pgx.Tx, account identity.AccountID, mailboxes map[string][]ingest.InboundMessage) (map[string][]ingest.InboundMessage, error) {
	if h.Snoozed == nil {
		return mailboxes, nil
	}
	var rfcIDs []string
	for _, messages := range mailboxes {
		for _, message := range messages {
			if message.RFCMessageID != "" {
				rfcIDs = append(rfcIDs, message.RFCMessageID)
			}
		}
	}
	if len(rfcIDs) == 0 {
		return mailboxes, nil
	}
	slices.Sort(rfcIDs)
	returned, err := h.Snoozed.ReturnedBySnooze(ctx, tx, account, slices.Compact(rfcIDs))
	if err != nil {
		return nil, err
	}
	if len(returned) == 0 {
		return mailboxes, nil
	}
	kept := make(map[string][]ingest.InboundMessage, len(mailboxes))
	for mailbox, messages := range mailboxes {
		for _, message := range messages {
			if message.RFCMessageID == "" || !returned[message.RFCMessageID] {
				kept[mailbox] = append(kept[mailbox], message)
			}
		}
	}
	return kept, nil
}

// loadRules decodes the account's rule records. A record this Node can't read (made
// by a newer version, or damaged) is skipped and logged: it never blocks the others.
func (h Hook) loadRules(ctx context.Context, tx pgx.Tx, account identity.AccountID) ([]Rule, error) {
	raws, err := h.Store.RuleRecordsTx(ctx, tx, account)
	if err != nil {
		return nil, err
	}
	rules := make([]Rule, 0, len(raws))
	skipped := 0
	for _, raw := range raws {
		rule, err := DecodeRecord(raw)
		if err != nil {
			skipped++
			continue
		}
		if rule.IsEnabled {
			rules = append(rules, rule)
		}
	}
	if skipped > 0 {
		slog.Warn("node rules skipped unreadable rule records", "count", skipped)
	}
	return rules, nil
}

func (h Hook) decide(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, messages []ingest.InboundMessage, rules []Rule, effects ingest.Effects) ([]ActionRow, error) {
	keys := make([]DecisionKey, 0, len(messages))
	for _, message := range messages {
		keys = append(keys, DecisionKey{MessageID: message.MessageID, RFCMessageID: message.RFCMessageID})
	}
	decided, err := h.Store.DecidedRuleMessagesTx(ctx, tx, account, logical, keys)
	if err != nil {
		return nil, err
	}
	providerIdentity, err := h.Store.ProviderIdentityTx(ctx, tx, account, logical)
	if err != nil {
		return nil, err
	}
	accountID := ""
	if providerIdentity != "" {
		accountID = StableAccountID(providerIdentity)
	}
	var rows []ActionRow
	seen := map[string]bool{}
	for _, message := range messages {
		if seen[message.MessageID] {
			continue
		}
		seen[message.MessageID] = true
		result := Evaluate(InboundRuleMessage(message), accountID, rules)
		if Silences(result) {
			// Even mail a rule already acted on never notifies again: a copy the
			// user rescued, or a duplicate of a message already junked.
			effects.SuppressNotification[message.MessageID] = true
		}
		if decided[message.MessageID] {
			continue // never acted on twice
		}
		for _, action := range result.Actions {
			state := StatePending
			if action == ActionSuppressNotification {
				state = StateDone // nothing to do at the provider: the decision itself silences it
			}
			rows = append(rows, ActionRow{
				Account: account, Logical: logical, MessageID: message.MessageID, RFCMessageID: message.RFCMessageID,
				Action: action, RuleIDs: slices.Clone(result.MatchedRuleIDs), State: state,
			})
		}
	}
	return rows, nil
}

// Silences reports whether a result keeps the message from notifying: a rule
// silences it or moves it to Junk.
func Silences(result Result) bool {
	return slices.Contains(result.Actions, ActionSuppressNotification) || slices.Contains(result.Actions, ActionMoveToJunk)
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// InboundRuleMessage is what a rule sees of an inbound message: its addresses, subject
// and the Message-ID headers a thread rule matches.
func InboundRuleMessage(message ingest.InboundMessage) Message {
	return Message{
		From: message.From, To: message.To, CC: message.CC, Subject: message.Subject,
		RFCMessageID: message.RFCMessageID, InReplyTo: message.InReplyTo, References: message.References,
	}
}
