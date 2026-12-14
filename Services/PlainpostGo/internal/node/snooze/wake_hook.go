package snooze

import (
	"context"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	policy "github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/rules"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// WakeHookName is the wake hook's name in the ingest registry.
const WakeHookName = "snooze_wake"

var errWakeHookUnconfigured = errors.New("snooze: the wake hook has no sender checks")

// WakeHook brings a snoozed conversation back as soon as a reply arrives on it (D4). It only
// makes the job due now and marks the snooze woken by a reply; the return runs in the scheduler and
// doesn't push, because the reply's own new-mail notification is the alert.
//
// A regardless snooze never wakes. What counts as a reply: a new Inbox message of the snooze's mailbox, on its thread or naming
// one of its messages in In-Reply-To or References, that is
//   - not one of the snooze's own messages (a copy the Node moves back, or the user moves back,
//     carries the same Message-ID; a snooze already returning is not active anyway);
//   - not the user's own (in Sent, or from an address the mailbox sends as: the follow-up
//     hook's own-address set);
//   - not from a sender a mail rule silences or junks (Block Sender): the rules hook junks it,
//     and it must not bring the conversation back.
//
// It runs in its own savepoint, once per new membership (a Gmail message joins Inbox, All Mail
// and labels; mail moved back is a new membership too), so it is idempotent per message and
// per snooze: a snooze already woken is skipped. When it can't tell who sent a reply (the
// rules or own addresses can't be read), it fails closed: the error rolls its savepoint back,
// nothing wakes, and the snooze returns at its time.
type WakeHook struct {
	Snoozes SnoozeStore
	Jobs    FeatureJobs
	Senders SenderChecks
	Now     func() time.Time
}

var _ ingest.Hook = (*WakeHook)(nil)

func (h *WakeHook) Name() string { return WakeHookName }

type wakeScope struct {
	account identity.AccountID
	logical identity.LogicalMailboxID
}

// wakeFacts is what the hook reads once per mailbox and page, and only when a message there
// matches a snooze: the addresses the user sends as, and the account's enabled rules.
type wakeFacts struct {
	own       map[string]bool
	rules     []rules.Rule
	accountID string // the rules' stable account ID of the mailbox's provider address
}

func (h *WakeHook) OnInbound(ctx context.Context, tx ingest.Tx, messages []ingest.InboundMessage) (ingest.Effects, error) {
	facts := map[wakeScope]*wakeFacts{}
	woken := map[string]bool{} // job ID → woken on this page
	for _, message := range messages {
		if !message.InInbox || message.InSent {
			continue
		}
		account, err := identity.ParseAccountID(message.AccountID)
		if err != nil {
			continue
		}
		logical, err := identity.ParseLogicalMailboxID(message.MailboxID)
		if err != nil {
			continue
		}
		references := append(append([]string(nil), message.InReplyTo...), message.References...)
		if message.ThreadID == "" && len(references) == 0 {
			continue
		}
		snoozes, err := h.Snoozes.WakeableSnoozes(ctx, tx, account, message.ThreadID, references)
		if err != nil {
			return ingest.Effects{}, err
		}
		reply := replyMessage(message)
		var candidates []postgres.Snooze
		for _, snooze := range snoozes {
			// A regardless snooze is no candidate: the reply stays in the Inbox, the snoozed
			// messages return at their time.
			if policy.ReplyCandidate(policy.ReplyWake{Snooze: snooze, Message: reply, Mailbox: logical, AlreadyWoken: woken[snooze.JobID]}) {
				candidates = append(candidates, snooze)
			}
		}
		if len(candidates) == 0 {
			continue
		}
		scope := wakeScope{account: account, logical: logical}
		known := facts[scope]
		if known == nil {
			if known, err = h.readFacts(ctx, tx, scope); err != nil {
				return ingest.Effects{}, err
			}
			facts[scope] = known
		}
		// The rules are evaluated only for a message that isn't the user's own (which is no reply
		// anyway): a blocked sender's reply is junked, and wakes nothing.
		silenced := !known.own[policy.NormalizedAddress(message.From)] && len(known.rules) > 0 &&
			rules.Silences(rules.Evaluate(rules.InboundRuleMessage(message), known.accountID, known.rules))
		for _, snooze := range candidates {
			if !policy.DecideReplyWake(policy.ReplyWake{Snooze: snooze, Message: reply, Mailbox: logical, AlreadyWoken: woken[snooze.JobID],
				Own: known.own, SenderSilenced: silenced}) {
				continue
			}
			if err := h.Snoozes.MarkReplyWake(ctx, tx, account, snooze.JobID); errors.Is(err, mail.ErrNotFound) {
				continue // no longer active
			} else if err != nil {
				return ingest.Effects{}, err
			}
			if _, err := h.Jobs.MakeScheduledJobDueInTx(ctx, tx, account, snooze.JobID, h.now()); err != nil {
				return ingest.Effects{}, err
			}
			woken[snooze.JobID] = true
		}
	}
	return ingest.Effects{}, nil
}

func (h *WakeHook) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// readFacts reads the mailbox's own addresses and the account's enabled rules, the way the
// rules hook does: a record this Node can't decode is skipped, an error is returned.
func (h *WakeHook) readFacts(ctx context.Context, tx ingest.Tx, scope wakeScope) (*wakeFacts, error) {
	if h.Senders == nil {
		return nil, errWakeHookUnconfigured
	}
	addresses, err := h.Senders.FollowUpOwnAddresses(ctx, tx, scope.account, scope.logical)
	if err != nil {
		return nil, err
	}
	known := &wakeFacts{own: policy.OwnAddressSet(addresses)}
	records, err := h.Senders.RuleRecordsTx(ctx, tx, scope.account)
	if err != nil {
		return nil, err
	}
	for _, record := range records {
		if rule, err := rules.DecodeRecord(record); err == nil && rule.IsEnabled {
			known.rules = append(known.rules, rule)
		}
	}
	if len(known.rules) == 0 {
		return known, nil
	}
	address, err := h.Senders.ProviderIdentityTx(ctx, tx, scope.account, scope.logical)
	if err != nil {
		return nil, err
	}
	if address != "" {
		known.accountID = rules.StableAccountID(address)
	}
	return known, nil
}

// replyMessage is what the core's reply-wake decision reads of an ingested message: every field
// of policy.ReplyMessage, copied.
func replyMessage(message ingest.InboundMessage) policy.ReplyMessage {
	return policy.ReplyMessage{MessageID: message.MessageID, RFCMessageID: message.RFCMessageID, From: message.From,
		InInbox: message.InInbox, InSent: message.InSent, AutoSubmitted: message.AutoSubmitted}
}
