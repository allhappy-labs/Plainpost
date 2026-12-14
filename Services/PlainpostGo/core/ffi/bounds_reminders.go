package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The reminder lookups' schema bounds (P5-T2a).

func init() {
	registerBounds("reminderChips", func(r api.Request, b *bounds) {
		c := r.ReminderChips
		if c == nil {
			return
		}
		stringsBounds(b, "messageIDs", c.MessageIDs, api.ReminderChipsMessageIDsMaxItems, api.ReminderChipsMessageIDsItemMaxLength)
		triageBounds(b, "triage", c.Triage)
	})
	registerBounds("reminderReturnMessages", func(r api.Request, b *bounds) {
		m := r.ReminderReturnMessages
		if m == nil {
			return
		}
		b.items("returns", len(m.Returns), 0, api.ReminderReturnMessagesReturnsMaxItems)
		for _, ret := range m.Returns {
			b.atMost("returns[].key", ret.Key, api.ReminderReturnLookupKeyMaxLength)
			b.atMost("returns[].accountID", ret.AccountID, api.ReminderReturnLookupAccountIDMaxLength)
			stringsBounds(b, "returns[].rfcMessageIDs", ret.RfcMessageIDs, api.ReminderReturnLookupRfcMessageIDsMaxItems,
				api.ReminderReturnLookupRfcMessageIDsItemMaxLength)
		}
		b.optionalText("conversationOf", m.ConversationOf, 0, api.ReminderReturnMessagesConversationOfMaxLength)
	})
	registerBounds("conversationFacts", func(r api.Request, b *bounds) {
		c := r.ConversationFacts
		if c == nil {
			return
		}
		b.atMost("messageID", c.MessageID, api.ConversationFactsMessageIDMaxLength)
		b.items("accounts", len(c.Accounts), 0, api.ConversationFactsAccountsMaxItems)
		for _, a := range c.Accounts {
			b.atMost("accounts[].accountID", a.AccountID, api.TriageAccountAccountIDMaxLength)
			b.atMost("accounts[].address", a.Address, api.TriageAccountAddressMaxLength)
		}
	})
}
