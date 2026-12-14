package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The AI-input requests' schema bounds (P5-r6). Which members a request or filter reads is checked by reads_ai.go.

func init() {
	registerBounds("smartInboxInputs", func(r api.Request, b *bounds) {
		if s := r.SmartInboxInputs; s != nil {
			b.optionalText("accountID", s.AccountID, 0, api.SmartInboxInputsAccountIDMaxLength)
			b.optionalText("messageID", s.MessageID, 0, api.SmartInboxInputsMessageIDMaxLength)
			b.optionalText("after", s.After, 0, api.SmartInboxInputsAfterMaxLength)
			b.optionalNumber("limit", s.Limit, api.SmartInboxInputsLimitMinimum, api.SmartInboxInputsLimitMaximum)
		}
	})
	registerBounds("smartInboxLabelState", func(r api.Request, b *bounds) {
		if s := r.SmartInboxLabelState; s != nil {
			stringsBounds(b, "labelIDs", s.LabelIDs, api.SmartInboxLabelStateLabelIDsMaxItems,
				api.SmartInboxLabelStateLabelIDsItemMaxLength)
			b.optionalText("messageID", s.MessageID, 0, api.SmartInboxLabelStateMessageIDMaxLength)
		}
	})
	registerBounds("conversationReference", func(r api.Request, b *bounds) {
		if c := r.ConversationReference; c != nil {
			b.optionalText("messageID", c.MessageID, 0, api.ConversationReferenceMessageIDMaxLength)
			b.optionalText("threadID", c.ThreadID, 0, api.ConversationReferenceThreadIDMaxLength)
		}
	})
	registerBounds("knowledgeMailboxes", func(r api.Request, b *bounds) {
		if k := r.KnowledgeMailboxes; k != nil {
			b.optionalText("accountID", k.AccountID, 0, api.KnowledgeMailboxesAccountIDMaxLength)
		}
	})
	registerBounds("knowledgeCounts", func(r api.Request, b *bounds) {
		if k := r.KnowledgeCounts; k != nil {
			b.optionalText("accountID", k.AccountID, 0, api.KnowledgeCountsAccountIDMaxLength)
			knowledgeBounds(b, "knowledge", k.Knowledge)
		}
	})
	registerBounds("autoDraftFacts", func(r api.Request, b *bounds) {
		if f := r.AutoDraftFacts; f != nil {
			b.atMost("messageID", f.MessageID, api.AutoDraftFactsMessageIDMaxLength)
		}
	})
	registerBounds("autoDraftMarkers", func(r api.Request, b *bounds) {
		if m := r.AutoDraftMarkers; m != nil {
			b.items("drafts", len(m.Drafts), 0, api.AutoDraftMarkersDraftsMaxItems)
			for _, d := range m.Drafts {
				b.atMost("drafts.messageID", d.MessageID, api.AutoDraftRowMessageIDMaxLength)
				b.atMost("drafts.accountID", d.AccountID, api.AutoDraftRowAccountIDMaxLength)
				b.atMost("drafts.threadKey", d.ThreadKey, api.AutoDraftRowThreadKeyMaxLength)
			}
		}
	})
}

func knowledgeBounds(b *bounds, name string, k api.KnowledgeSelection) {
	b.optionalText(name+".filter.senderContains", k.Filter.SenderContains, 0, api.KnowledgeFilterSenderContainsMaxLength)
	stringsBounds(b, name+".filter.categories", k.Filter.Categories, api.KnowledgeFilterCategoriesMaxItems,
		api.KnowledgeFilterCategoriesItemMaxLength)
	b.items(name+".excludedMailboxes", len(k.ExcludedMailboxes), 0, api.KnowledgeSelectionExcludedMailboxesMaxItems)
	for _, pair := range k.ExcludedMailboxes {
		b.atMost(name+".excludedMailboxes.accountID", pair.AccountID, api.KnowledgeMailboxAccountIDMaxLength)
		b.atMost(name+".excludedMailboxes.path", pair.Path, api.KnowledgeMailboxPathMaxLength)
	}
	b.items(name+".excludedLegacyMailboxes", len(k.ExcludedLegacyMailboxes), 0,
		api.KnowledgeSelectionExcludedLegacyMailboxesMaxItems)
	for _, pair := range k.ExcludedLegacyMailboxes {
		b.optionalText(name+".excludedLegacyMailboxes.accountID", pair.AccountID, 0,
			api.KnowledgeLegacyMailboxAccountIDMaxLength)
		b.atMost(name+".excludedLegacyMailboxes.path", pair.Path, api.KnowledgeLegacyMailboxPathMaxLength)
	}
}
