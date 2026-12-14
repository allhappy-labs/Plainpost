package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The search requests' schema bounds (P5-S1). They bound the transport only: the engine's own limits (64 accounts,
// 256 mailboxes, 256-byte identifiers, 2048-character queries, 4096-byte cursors) answer as Swift's MailSearchError
// did, so each schema bound is well above the engine's.

func searchScopeBounds(b *bounds, prefix string, s api.SearchScope) {
	b.items(prefix+".accountIDs", len(s.AccountIDs), 0, api.SearchScopeAccountIDsMaxItems)
	for _, id := range s.AccountIDs {
		b.atMost(prefix+".accountIDs[]", id, api.SearchScopeAccountIDsItemMaxLength)
	}
	b.items(prefix+".mailboxIDs", len(s.MailboxIDs), 0, api.SearchScopeMailboxIDsMaxItems)
	for _, id := range s.MailboxIDs {
		b.atMost(prefix+".mailboxIDs[]", id, api.SearchScopeMailboxIDsItemMaxLength)
	}
}

func init() {
	registerBounds("search", func(r api.Request, b *bounds) {
		s := r.Search
		if s == nil {
			return
		}
		b.atMost("query", s.Query, api.SearchQueryMaxLength)
		searchScopeBounds(b, "scope", s.Scope)
		b.number("limit", s.Limit, api.SearchLimitMinimum, api.SearchLimitMaximum)
		b.optionalText("cursor", s.Cursor, 0, api.SearchCursorMaxLength)
		b.text("timeZone", s.TimeZone, api.SearchTimeZoneMinLength, api.SearchTimeZoneMaxLength)
		b.optionalText("selectedAccountID", s.SelectedAccountID, 0, api.SearchSelectedAccountIDMaxLength)
		b.optionalText("snippetMarkerNonce", s.SnippetMarkerNonce, 0, api.SearchSnippetMarkerNonceMaxLength)
	})
	registerBounds("searchSuggestions", func(r api.Request, b *bounds) {
		s := r.SearchSuggestions
		if s == nil {
			return
		}
		b.atMost("query", s.Query, api.SearchSuggestionsQueryMaxLength)
		searchScopeBounds(b, "scope", s.Scope)
		b.items("recentQueries", len(s.RecentQueries), 0, api.SearchSuggestionsRecentQueriesMaxItems)
		for _, q := range s.RecentQueries {
			b.atMost("recentQueries[]", q, api.SearchSuggestionsRecentQueriesItemMaxLength)
		}
		b.optionalText("selectedAccountID", s.SelectedAccountID, 0, api.SearchSuggestionsSelectedAccountIDMaxLength)
	})
	registerBounds("searchIndexState", func(r api.Request, b *bounds) {
		if s := r.SearchIndexState; s != nil {
			b.optionalText("selectedAccountID", s.SelectedAccountID, 0, api.SearchIndexStateSelectedAccountIDMaxLength)
		}
	})
	registerBounds("parseSearchQuery", func(r api.Request, b *bounds) {
		s := r.ParseSearchQuery
		if s == nil {
			return
		}
		b.atMost("query", s.Query, api.ParseSearchQueryQueryMaxLength)
		b.text("timeZone", s.TimeZone, api.ParseSearchQueryTimeZoneMinLength, api.ParseSearchQueryTimeZoneMaxLength)
		if s.Scope != nil {
			searchScopeBounds(b, "scope", *s.Scope)
		}
	})
	registerBounds("searchRefinements", func(r api.Request, b *bounds) {
		s := r.SearchRefinements
		if s == nil {
			return
		}
		b.atMost("query", s.Query, api.SearchRefinementsQueryMaxLength)
		b.text("timeZone", s.TimeZone, api.SearchRefinementsTimeZoneMinLength, api.SearchRefinementsTimeZoneMaxLength)
		searchScopeBounds(b, "scope", s.Scope)
		b.items("accounts", len(s.Accounts), 0, api.SearchRefinementsAccountsMaxItems)
		for _, a := range s.Accounts {
			b.text("accounts[].accountID", a.AccountID, api.SearchRefinementAccountAccountIDMinLength, api.SearchRefinementAccountAccountIDMaxLength)
			b.atMost("accounts[].displayName", a.DisplayName, api.SearchRefinementAccountDisplayNameMaxLength)
		}
		b.items("senders", len(s.Senders), 0, api.SearchRefinementsSendersMaxItems)
		for _, sender := range s.Senders {
			b.atMost("senders[].name", sender.Name, api.SearchRefinementSenderNameMaxLength)
			b.atMost("senders[].address", sender.Address, api.SearchRefinementSenderAddressMaxLength)
		}
	})
	registerBounds("knowledgeSearch", func(r api.Request, b *bounds) {
		s := r.KnowledgeSearch
		if s == nil {
			return
		}
		if k := s.Ranked; k != nil {
			b.atMost("ranked.text", k.Text, api.KnowledgeRankedTextMaxLength)
			b.optionalText("ranked.activeConversationKey", k.ActiveConversationKey, 0, api.KnowledgeRankedActiveConversationKeyMaxLength)
			b.optionalText("ranked.accountID", k.AccountID, 0, api.KnowledgeRankedAccountIDMaxLength)
			b.number("ranked.limit", k.Limit, api.KnowledgeRankedLimitMinimum, api.KnowledgeRankedLimitMaximum)
			b.optionalNumber("ranked.bodyExcerptBytes", k.BodyExcerptBytes, api.KnowledgeRankedBodyExcerptBytesMinimum,
				api.KnowledgeRankedBodyExcerptBytesMaximum)
			b.optionalNumber("ranked.maxBytes", k.MaxBytes, api.KnowledgeRankedMaxBytesMinimum, api.KnowledgeRankedMaxBytesMaximum)
			b.optionalText("ranked.filter.senderContains", k.Filter.SenderContains, 0, api.KnowledgeFilterSenderContainsMaxLength)
			b.items("ranked.filter.categories", len(k.Filter.Categories), 0, api.KnowledgeFilterCategoriesMaxItems)
			for _, c := range k.Filter.Categories {
				b.atMost("ranked.filter.categories[]", c, api.KnowledgeFilterCategoriesItemMaxLength)
			}
		}
		if p := s.Phrase; p != nil {
			b.atMost("phrase.text", p.Text, api.KnowledgePhraseTextMaxLength)
			b.number("phrase.limit", p.Limit, api.KnowledgePhraseLimitMinimum, api.KnowledgePhraseLimitMaximum)
		}
	})
	registerBounds("parseReminderDate", func(r api.Request, b *bounds) {
		s := r.ParseReminderDate
		if s == nil {
			return
		}
		b.atMost("text", s.Text, api.ParseReminderDateTextMaxLength)
		b.text("timeZone", s.TimeZone, api.ParseReminderDateTimeZoneMinLength, api.ParseReminderDateTimeZoneMaxLength)
	})
}
