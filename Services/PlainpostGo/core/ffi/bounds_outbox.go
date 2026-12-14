package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The outbox and ownership requests' schema bounds (P5-r4). Which selectors a request names is reads_outbox.go's
// Validate.

func init() {
	registerBounds("drafts", func(r api.Request, b *bounds) {
		d := r.Drafts
		if d == nil {
			return
		}
		stringsBounds(b, "ids", d.Ids, api.DraftsIdsMaxItems, api.DraftsIdsItemMaxLength)
		if s := d.Scope; s != nil {
			b.atMost("scope.idPrefix", s.IDPrefix, api.DraftScopeIDPrefixMaxLength)
			b.atMost("scope.createdBy", s.CreatedBy, api.DraftScopeCreatedByMaxLength)
			b.atMost("scope.accountID", s.AccountID, api.DraftScopeAccountIDMaxLength)
			b.number("scope.limit", s.Limit, api.DraftScopeLimitMinimum, api.DraftScopeLimitMaximum)
		}
		b.optionalText("ownedBy", d.OwnedBy, api.DraftsOwnedByMinLength, api.DraftsOwnedByMaxLength)
	})
	registerBounds("replyDraftThreads", func(r api.Request, b *bounds) {
		t := r.ReplyDraftThreads
		if t == nil {
			return
		}
		b.atMost("idPrefix", t.IDPrefix, api.ReplyDraftThreadsIDPrefixMaxLength)
		b.atMost("createdBy", t.CreatedBy, api.ReplyDraftThreadsCreatedByMaxLength)
	})
	registerBounds("sendRequests", func(r api.Request, b *bounds) {
		s := r.SendRequests
		if s == nil {
			return
		}
		stringsBounds(b, "ids", s.Ids, api.SendRequestsIdsMaxItems, api.SendRequestsIdsItemMaxLength)
		b.optionalText("ownedBy", s.OwnedBy, api.SendRequestsOwnedByMinLength, api.SendRequestsOwnedByMaxLength)
	})
	registerBounds("directSendIntents", func(r api.Request, b *bounds) {
		d := r.DirectSendIntents
		if d == nil {
			return
		}
		b.optionalText("draftID", d.DraftID, 0, api.DirectSendIntentsDraftIDMaxLength)
		b.optionalText("contentHash", d.ContentHash, 0, api.DirectSendIntentsContentHashMaxLength)
		b.optionalText("unsettledAccountID", d.UnsettledAccountID, 0, api.DirectSendIntentsUnsettledAccountIDMaxLength)
	})
	registerBounds("messageOwners", func(r api.Request, b *bounds) {
		m := r.MessageOwners
		if m == nil {
			return
		}
		stringsBounds(b, "messageIDs", m.MessageIDs, api.MessageOwnersMessageIDsMaxItems, api.MessageOwnersMessageIDsItemMaxLength)
		stringsBounds(b, "threadIDs", m.ThreadIDs, api.MessageOwnersThreadIDsMaxItems, api.MessageOwnersThreadIDsItemMaxLength)
		stringsBounds(b, "labelIDs", m.LabelIDs, api.MessageOwnersLabelIDsMaxItems, api.MessageOwnersLabelIDsItemMaxLength)
		b.items("conversations", len(m.Conversations), 0, api.MessageOwnersConversationsMaxItems)
		for _, c := range m.Conversations {
			b.atMost("conversations[].key", c.Key, api.ConversationQueryKeyMaxLength)
			b.optionalText("conversations[].accountID", c.AccountID, 0, api.ConversationQueryAccountIDMaxLength)
		}
	})
	registerBounds("accountDeletionFacts", func(r api.Request, b *bounds) {
		if a := r.AccountDeletionFacts; a != nil {
			b.text("accountID", a.AccountID, api.AccountDeletionFactsAccountIDMinLength, api.AccountDeletionFactsAccountIDMaxLength)
		}
	})
}
