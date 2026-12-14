package scheduledmail

import (
	"context"

	policy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// FollowUpReplyHook satisfies follow-ups inside the ingest commit (spec §4.3 step 3). The
// Node sees every reply even when devices are off, so there are no spurious alerts. It runs
// in its own savepoint: an error here never blocks the mail page.
//
// It is idempotent per message: a follow-up moves out of pending or due at most once, and its
// job is cancelled only by the move, so a page committed again (or the same reply joining
// another mailbox) changes nothing more. It never pushes.
type FollowUpReplyHook struct {
	FollowUps FollowUpStore
	Jobs      FeatureJobs
}

var _ ingest.Hook = (*FollowUpReplyHook)(nil)

func (h *FollowUpReplyHook) Name() string { return "follow_up_replies" }

type replyScope struct {
	account identity.AccountID
	logical identity.LogicalMailboxID
}

// mailboxFacts is what the hook learns once per mailbox and page: whether any follow-up
// there still waits for a reply, and the addresses the user sends as from that mailbox.
type mailboxFacts struct {
	waiting bool
	own     map[string]bool
}

func (h *FollowUpReplyHook) OnInbound(ctx context.Context, tx ingest.Tx, messages []ingest.InboundMessage) (ingest.Effects, error) {
	facts := map[replyScope]mailboxFacts{}
	scope := func(message ingest.InboundMessage) (replyScope, mailboxFacts, error) {
		account, err := identity.ParseAccountID(message.AccountID)
		if err != nil {
			return replyScope{}, mailboxFacts{}, nil
		}
		logical, err := identity.ParseLogicalMailboxID(message.MailboxID)
		if err != nil {
			return replyScope{}, mailboxFacts{}, nil
		}
		key := replyScope{account: account, logical: logical}
		if known, asked := facts[key]; asked {
			return key, known, nil
		}
		var known mailboxFacts
		if known.waiting, err = h.FollowUps.OpenFollowUpsExist(ctx, tx, account, logical); err != nil {
			return replyScope{}, mailboxFacts{}, err
		}
		if known.waiting {
			addresses, err := h.FollowUps.FollowUpOwnAddresses(ctx, tx, account, logical)
			if err != nil {
				return replyScope{}, mailboxFacts{}, err
			}
			known.own = map[string]bool{}
			for _, address := range addresses {
				known.own[policy.NormalizedAddress(address)] = true
			}
		}
		facts[key] = known
		return key, known, nil
	}
	// Every Sent copy in the page is attached first, so a reply matched by thread is found
	// even when it is listed before its Sent copy. Only a copy in Sent counts: the provider's
	// Drafts copy shares the Message-ID but was never sent.
	for _, message := range messages {
		key, known, err := scope(message)
		if err != nil {
			return ingest.Effects{}, err
		}
		if !known.waiting || !message.InSent || message.RFCMessageID == "" {
			continue
		}
		if err := h.FollowUps.AttachFollowUpThread(ctx, tx, key.account, key.logical, message.RFCMessageID, message.ThreadID, message.MessageID, message.ReceivedAt); err != nil {
			return ingest.Effects{}, err
		}
	}
	for _, message := range messages {
		key, known, err := scope(message)
		if err != nil {
			return ingest.Effects{}, err
		}
		references := append(append([]string(nil), message.InReplyTo...), message.References...)
		if !known.waiting || (message.ThreadID == "" && len(references) == 0) {
			continue
		}
		matches, err := h.FollowUps.FollowUpsAnsweredBy(ctx, tx, key.account, postgres.FollowUpReply{
			LogicalMailbox: key.logical, RFCMessageID: message.RFCMessageID, ThreadID: message.ThreadID, References: references,
		})
		if err != nil {
			return ingest.Effects{}, err
		}
		for _, followUp := range matches {
			// Not sent yet, older mail or an auto-reply: nothing. The user's own message (in Sent,
			// or from the follow-up's From or an alias): nothing while waiting, dismissed once due.
			to := policy.ReplyTransition(policy.ReplyFacts{
				State: followUp.State, SentAt: followUp.SentAt, FollowUpFrom: followUp.FromAddress,
				ReceivedAt: message.ReceivedAt, InSent: message.InSent, From: message.From, OwnAddresses: known.own,
				AutoSubmitted: message.AutoSubmitted,
			})
			if to == "" {
				continue
			}
			moved, err := h.FollowUps.TransitionFollowUp(ctx, tx, key.account, followUp.FollowUpID, to, postgres.FollowUpPending, postgres.FollowUpDue)
			if err != nil {
				return ingest.Effects{}, err
			}
			if moved {
				// A job the worker is running right now is not cancelled here; its run finds
				// the follow-up answered and ends without a push.
				if _, err := h.Jobs.CancelScheduledJobInTx(ctx, tx, key.account, followUp.JobID); err != nil {
					return ingest.Effects{}, err
				}
			}
		}
	}
	return ingest.Effects{}, nil
}
