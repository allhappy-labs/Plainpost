package ffi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The reminder returns' lookups (P5-T2a): the reminder chip of rows the host holds, the mail a return names, and a
// message's conversation facts. The returns stay in the app DB (plan decision 8); the host passes them.

func init() {
	registerRead(readSpec{
		Kind: api.ReminderChipsKind,
		Uncancelled: func(r api.Request) bool {
			return fewItems(len(r.ReminderChips.MessageIDs)) && smallTriage(r.ReminderChips.Triage)
		},
		Has:      func(r api.Request) bool { return r.ReminderChips != nil },
		Validate: func(r api.Request) error { return checkTriageContext(r.ReminderChips.Triage) },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			c := r.ReminderChips
			chips, err := db.ReminderChipsOf(ctx, triageContext(c.Triage), c.MessageIDs)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.ReminderChip, len(chips))
			for i, chip := range chips {
				out[i] = api.ReminderChip{MessageID: chip.MessageID, ReturnedAt: chip.ReturnedAt}
			}
			return api.Result{ReminderChipsResult: &api.ReminderChipsResult{Chips: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.ReminderReturnMessagesKind,
		Uncancelled: reminderReturnMessagesUncancelled,
		Has:         func(r api.Request) bool { return r.ReminderReturnMessages != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			m := r.ReminderReturnMessages
			lookups := make([]sqlite.ReminderLookup, len(m.Returns))
			for i, ret := range m.Returns {
				lookups[i] = sqlite.ReminderLookup{Key: ret.Key, AccountID: ret.AccountID, RFCMessageIDs: ret.RfcMessageIDs}
			}
			matches, err := db.ReminderReturnMessages(ctx, lookups, deref(m.ConversationOf))
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.ReminderReturnMatch, len(matches))
			for i, match := range matches {
				live := make([]api.ReminderReturnMessage, len(match.LiveInbox))
				for j, message := range match.LiveInbox {
					live[j] = api.ReminderReturnMessage{MessageID: message.MessageID, FromEmail: message.FromEmail}
				}
				out[i] = api.ReminderReturnMatch{Key: match.Key, LiveInbox: live, InConversation: match.InConversation}
			}
			return api.Result{ReminderReturnMessagesResult: &api.ReminderReturnMessagesResult{Returns: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.ConversationFactsKind,
		Has:  func(r api.Request) bool { return r.ConversationFacts != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			c := r.ConversationFacts
			addresses := map[string]string{}
			for _, a := range c.Accounts {
				if _, seen := addresses[a.AccountID]; !seen { // the first row wins, as one accounts row per ID
					addresses[a.AccountID] = a.Address
				}
			}
			key, found, fromAccount, err := db.ConversationFacts(ctx, c.MessageID, addresses)
			if err != nil {
				return api.Result{}, err
			}
			result := &api.ConversationFactsResult{NewestLiveFromAccount: fromAccount}
			if found {
				result.ConversationKey = &key
			}
			return api.Result{ConversationFactsResult: result}, nil
		},
	})
}
