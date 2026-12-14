package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The Lists requests' schema bounds (P5-r2). MailboxQuery's new members are checked by checkMailboxLists, and
// MessagesQuery's attachmentsFrom members in bounds_rows.go.

func init() {
	registerBounds("mailboxMessageIDs", func(r api.Request, b *bounds) {
		if m := r.MailboxMessageIDs; m != nil {
			b.atMost("path", m.Path, api.MailboxMessageIDsPathMaxLength)
			b.optionalText("accountID", m.AccountID, 0, api.MailboxMessageIDsAccountIDMaxLength)
		}
	})
	registerBounds("inboxOlderThan", func(r api.Request, b *bounds) {
		if o := r.InboxOlderThan; o != nil {
			stringsBounds(b, "accounts.ids", o.Accounts.Ids, api.AccountFilterIdsMaxItems, api.AccountFilterIdsItemMaxLength)
		}
	})
	registerBounds("correspondents", func(r api.Request, b *bounds) {
		if c := r.Correspondents; c != nil {
			b.atMost("accountID", c.AccountID, api.CorrespondentsAccountIDMaxLength)
			b.number("scanLimit", c.ScanLimit, api.CorrespondentsScanLimitMinimum, api.CorrespondentsScanLimitMaximum)
		}
	})
	registerBounds("conversationSiblings", func(r api.Request, b *bounds) {
		s := r.ConversationSiblings
		if s == nil {
			return
		}
		stringsBounds(b, "messageIDs", s.MessageIDs, api.ConversationSiblingsMessageIDsMaxItems,
			api.ConversationSiblingsMessageIDsItemMaxLength)
		b.optionalText("copies.path", s.Copies.Path, 0, api.ConversationCopiesPathMaxLength)
		b.items("copies.done", len(s.Copies.Done), 0, api.ConversationCopiesDoneMaxItems)
		for _, d := range s.Copies.Done {
			b.atMost("copies.done[].accountID", d.AccountID, api.DonePathsAccountIDMaxLength)
			b.atMost("copies.done[].archive", d.Archive, api.DonePathsArchiveMaxLength)
			stringsBounds(b, "copies.done[].excluded", d.Excluded, api.DonePathsExcludedMaxItems, api.DonePathsExcludedItemMaxLength)
			b.optionalText("copies.done[].sent", d.Sent, 0, api.DonePathsSentMaxLength)
		}
		conversationLeftOutBounds(b, s.LeftOut)
	})
	registerBounds("unsubscribeCandidates", func(r api.Request, b *bounds) {
		if u := r.UnsubscribeCandidates; u != nil {
			b.atMost("address", u.Address, api.UnsubscribeCandidatesAddressMaxLength)
			stringsBounds(b, "accountIDs", u.AccountIDs, api.UnsubscribeCandidatesAccountIDsMaxItems,
				api.UnsubscribeCandidatesAccountIDsItemMaxLength)
		}
	})
}

// conversationLeftOutBounds are a ConversationLeftOut's (ConversationSiblings', ArmSendAndDone's).
func conversationLeftOutBounds(b *bounds, l *api.ConversationLeftOut) {
	if l == nil {
		return
	}
	b.items("leftOut.folders", len(l.Folders), 0, api.ConversationLeftOutFoldersMaxItems)
	for _, f := range l.Folders {
		b.atMost("leftOut.folders[].accountID", f.AccountID, api.AccountFoldersAccountIDMaxLength)
		stringsBounds(b, "leftOut.folders[].paths", f.Paths, api.AccountFoldersPathsMaxItems, api.AccountFoldersPathsItemMaxLength)
	}
	stringsBounds(b, "leftOut.ownAddresses", l.OwnAddresses, api.ConversationLeftOutOwnAddressesMaxItems,
		api.ConversationLeftOutOwnAddressesItemMaxLength)
}
