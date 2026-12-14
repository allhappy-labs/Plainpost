package ffi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The SnoozedMessages read (P6-d1g): the live local snoozes on this device (a Direct account's Snoozed mailbox), on
// the read connections of a reader or a writer.

func init() {
	registerRead(readSpec{
		Kind:        api.SnoozedMessagesKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.SnoozedMessages != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			live, err := db.DirectSnoozes(ctx, sqlite.DirectSnoozeFilter{AccountID: deref(r.SnoozedMessages.AccountID)})
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.CoreDirectSnooze, 0, len(live))
			for _, s := range live {
				row := api.CoreDirectSnooze{JobID: s.Job.ID, JobKind: api.CoreJobKind(s.Job.Kind), AccountID: s.Job.AccountID,
					DueAt: sqlite.TimeSeconds(s.Job.DueAt), State: api.CoreJobState(s.Job.State),
					Snooze: *apiSnooze(s.Payload, snooze.ConversationKeyOf(s.Job.Payload)), MessageIDs: []string{},
					EarlyWake: s.EarlyWake, SnoozedAt: sqlite.TimeSeconds(s.SnoozedAt)}
				if s.ConversationKey != "" {
					key := s.ConversationKey
					row.ConversationKey = &key
				}
				for _, ref := range s.Refs {
					row.MessageIDs = append(row.MessageIDs, ref.MessageID)
				}
				out = append(out, row)
			}
			return api.Result{SnoozedMessagesResult: &api.SnoozedMessagesResult{Snoozes: out}}, nil
		},
	})
	registerBounds("snoozedMessages", func(r api.Request, b *bounds) {
		if s := r.SnoozedMessages; s != nil {
			b.optionalText("accountID", s.AccountID, api.SnoozedMessagesAccountIDMinLength, api.SnoozedMessagesAccountIDMaxLength)
		}
	})
}

// snoozeJobBounds checks ScheduleJob's snooze (bounds_jobs.go's scheduleJob calls it).
func snoozeJobBounds(s *api.SnoozeJob, b *bounds) {
	if s == nil {
		return
	}
	b.text("snooze.messageID", s.MessageID, api.SnoozeJobMessageIDMinLength, api.SnoozeJobMessageIDMaxLength)
	b.text("snooze.subject", s.Subject, 0, api.SnoozeJobSubjectMaxLength)
	b.text("snooze.sender", s.Sender, 0, api.SnoozeJobSenderMaxLength)
	b.optionalText("snooze.conversationKey", s.ConversationKey, api.SnoozeJobConversationKeyMinLength, api.SnoozeJobConversationKeyMaxLength)
	if s.OwnAddresses != nil {
		b.items("snooze.ownAddresses", len(s.OwnAddresses), 0, api.SnoozeJobOwnAddressesMaxItems)
		for _, address := range s.OwnAddresses {
			b.text("snooze.ownAddresses[]", address, api.SnoozeJobOwnAddressesItemMinLength, api.SnoozeJobOwnAddressesItemMaxLength)
		}
	}
}
