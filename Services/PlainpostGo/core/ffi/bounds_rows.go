package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The Rows requests' schema bounds (P5-r1). Which members a filter or pick reads is checked by reads_rows.go.

func init() {
	registerBounds("messages", func(r api.Request, b *bounds) {
		if m := r.Messages; m != nil {
			stringsBounds(b, "ids", m.Ids, api.MessagesIdsMaxItems, api.MessagesIdsItemMaxLength)
			b.optionalNumber("maxBytes", m.MaxBytes, api.MessagesMaxBytesMinimum, api.MessagesMaxBytesMaximum)
			b.optionalText("after", m.After, api.MessagesAfterMinLength, api.MessagesAfterMaxLength)
		}
	})
	registerBounds("messagesQuery", func(r api.Request, b *bounds) {
		q := r.MessagesQuery
		if q == nil {
			return
		}
		b.number("limit", q.Limit, api.MessagesQueryLimitMinimum, api.MessagesQueryLimitMaximum)
		b.optionalText("after", q.After, api.MessagesQueryAfterMinLength, api.MessagesQueryAfterMaxLength)
		b.optionalNumber("maxBytes", q.MaxBytes, api.MessagesQueryMaxBytesMinimum, api.MessagesQueryMaxBytesMaximum)
		f := q.Filter
		b.optionalText("filter.accountID", f.AccountID, 0, api.MessagesFilterAccountIDMaxLength)
		b.optionalText("filter.threadID", f.ThreadID, 0, api.MessagesFilterThreadIDMaxLength)
		b.optionalText("filter.path", f.Path, 0, api.MessagesFilterPathMaxLength)
		b.optionalText("filter.rfcMessageID", f.RfcMessageID, 0, api.MessagesFilterRfcMessageIDMaxLength)
		b.optionalText("filter.conversationKey", f.ConversationKey, 0, api.MessagesFilterConversationKeyMaxLength)
		if f.Knowledge != nil {
			knowledgeBounds(b, "filter.knowledge", *f.Knowledge) // bounds_ai.go (P5-r6)
		}
		b.optionalText("filter.sender", f.Sender, 0, api.MessagesFilterSenderMaxLength) // P5-r2
		stringsBounds(b, "filter.accountIDs", f.AccountIDs, api.MessagesFilterAccountIDsMaxItems,
			api.MessagesFilterAccountIDsItemMaxLength)
	})
	registerBounds("memberships", func(r api.Request, b *bounds) {
		if m := r.Memberships; m != nil {
			b.optionalText("messageID", m.MessageID, 0, api.MembershipsMessageIDMaxLength)
			b.optionalText("accountID", m.AccountID, 0, api.MembershipsAccountIDMaxLength)
			b.optionalText("mailboxPath", m.MailboxPath, 0, api.MembershipsMailboxPathMaxLength)
		}
	})
	registerBounds("attachmentBytes", func(r api.Request, b *bounds) {
		if a := r.AttachmentBytes; a != nil {
			b.atMost("messageID", a.MessageID, api.AttachmentBytesMessageIDMaxLength)
			b.atMost("partPath", a.PartPath, api.AttachmentBytesPartPathMaxLength)
			b.number("offset", a.Offset, api.AttachmentBytesOffsetMinimum, api.AttachmentBytesOffsetMaximum)
			b.number("length", a.Length, api.AttachmentBytesLengthMinimum, api.AttachmentBytesLengthMaximum)
			b.optionalText("destination", a.Destination, api.AttachmentBytesDestinationMinLength,
				api.AttachmentBytesDestinationMaxLength)
		}
	})
	registerBounds("inlineImageParts", func(r api.Request, b *bounds) {
		if p := r.InlineImageParts; p != nil {
			b.atMost("messageID", p.MessageID, api.InlineImagePartsMessageIDMaxLength)
			b.number("maximumBytes", p.MaximumBytes, api.InlineImagePartsMaximumBytesMinimum,
				api.InlineImagePartsMaximumBytesMaximum)
		}
	})
	registerBounds("seenIntents", func(r api.Request, b *bounds) {
		if s := r.SeenIntents; s != nil {
			stringsBounds(b, "messageIDs", s.MessageIDs, api.SeenIntentsMessageIDsMaxItems, api.SeenIntentsMessageIDsItemMaxLength)
		}
	})
	registerBounds("messageCounts", func(r api.Request, b *bounds) {
		if c := r.MessageCounts; c != nil {
			stringsBounds(b, "accountIDs", c.AccountIDs, api.MessageCountsAccountIDsMaxItems,
				api.MessageCountsAccountIDsItemMaxLength)
		}
	})
	registerBounds("notificationMessages", func(r api.Request, b *bounds) {
		if n := r.NotificationMessages; n != nil {
			stringsBounds(b, "accounts.ids", n.Accounts.Ids, api.AccountFilterIdsMaxItems, api.AccountFilterIdsItemMaxLength)
			b.optionalText("after", n.After, 0, api.NotificationMessagesAfterMaxLength)
			b.number("limit", n.Limit, api.NotificationMessagesLimitMinimum, api.NotificationMessagesLimitMaximum)
		}
	})
	registerBounds("messageArrivals", func(r api.Request, b *bounds) {
		if a := r.MessageArrivals; a != nil {
			stringsBounds(b, "messageIDs", a.MessageIDs, api.MessageArrivalsMessageIDsMaxItems,
				api.MessageArrivalsMessageIDsItemMaxLength)
		}
	})
}
