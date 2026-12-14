package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The triage requests' schema bounds (P5-T1). A MailboxQuery's context is checked by checkMailboxQuery.

func stringsBounds(b *bounds, name string, values []string, maxItems, itemMax int) {
	b.items(name, len(values), 0, maxItems)
	for _, v := range values {
		b.atMost(name+"[]", v, itemMax)
	}
}

func inboxSplitBounds(b *bounds, prefix string, s api.InboxSplit) {
	b.text(prefix+".id", s.ID, api.InboxSplitIDMinLength, api.InboxSplitIDMaxLength)
	b.atMost(prefix+".title", s.Title, api.InboxSplitTitleMaxLength)
	stringsBounds(b, prefix+".source.categories", s.Source.Categories, api.InboxSplitSourceCategoriesMaxItems,
		api.InboxSplitSourceCategoriesItemMaxLength)
	b.optionalText(prefix+".source.labelID", s.Source.LabelID, 0, api.InboxSplitSourceLabelIDMaxLength)
	b.items(prefix+".source.criteria", len(s.Source.Criteria), 0, api.InboxSplitSourceCriteriaMaxItems)
	for _, c := range s.Source.Criteria {
		b.atMost(prefix+".source.criteria[].value", c.Value, api.InboxSplitCriterionValueMaxLength)
	}
}

func triageBounds(b *bounds, prefix string, t api.TriageContext) {
	b.items(prefix+".splits", len(t.Splits), 0, api.TriageContextSplitsMaxItems)
	for _, s := range t.Splits {
		inboxSplitBounds(b, prefix+".splits[]", s)
	}
	b.items(prefix+".overrides", len(t.Overrides), 0, api.TriageContextOverridesMaxItems)
	for _, o := range t.Overrides {
		b.atMost(prefix+".overrides[].address", o.Address, api.SenderSplitOverrideAddressMaxLength)
		b.atMost(prefix+".overrides[].target", o.Target, api.SenderSplitOverrideTargetMaxLength)
	}
	b.items(prefix+".accounts", len(t.Accounts), 0, api.TriageContextAccountsMaxItems)
	for _, a := range t.Accounts {
		b.atMost(prefix+".accounts[].accountID", a.AccountID, api.TriageAccountAccountIDMaxLength)
		b.atMost(prefix+".accounts[].address", a.Address, api.TriageAccountAddressMaxLength)
	}
	b.items(prefix+".returns", len(t.Returns), 0, api.TriageContextReturnsMaxItems)
	for _, r := range t.Returns {
		b.atMost(prefix+".returns[].accountID", r.AccountID, api.TriageReminderReturnAccountIDMaxLength)
		stringsBounds(b, prefix+".returns[].rfcMessageIDs", r.RfcMessageIDs, api.TriageReminderReturnRfcMessageIDsMaxItems,
			api.TriageReminderReturnRfcMessageIDsItemMaxLength)
	}
	b.text(prefix+".timeZone", t.TimeZone, api.TriageContextTimeZoneMinLength, api.TriageContextTimeZoneMaxLength)
}

func messageIdentifiersBounds(b *bounds, name string, messages []api.MessageIdentifiers, maxItems int) {
	b.items(name, len(messages), 0, maxItems)
	for _, m := range messages {
		b.optionalText(name+"[].rfcMessageID", m.RfcMessageID, 0, api.MessageIdentifiersRfcMessageIDMaxLength)
		b.optionalText(name+"[].inReplyTo", m.InReplyTo, 0, api.MessageIdentifiersInReplyToMaxLength)
		stringsBounds(b, name+"[].references", m.References, api.MessageIdentifiersReferencesMaxItems,
			api.MessageIdentifiersReferencesItemMaxLength)
	}
}

func init() {
	registerBounds("splitCounts", func(r api.Request, b *bounds) {
		s := r.SplitCounts
		if s == nil {
			return
		}
		b.items("accounts.ids", len(s.Accounts.Ids), 0, api.AccountFilterIdsMaxItems)
		for _, id := range s.Accounts.Ids {
			b.atMost("accounts.ids[]", id, api.AccountFilterIdsItemMaxLength)
		}
		b.optionalText("query", s.Query, 0, api.SplitCountsQueryMaxLength)
		if o := s.Overlay; o != nil {
			stringsBounds(b, "overlay.hidden", o.Hidden, api.SplitCountOverlayHiddenMaxItems, api.SplitCountOverlayHiddenItemMaxLength)
			b.items("overlay.seen", len(o.Seen), 0, api.SplitCountOverlaySeenMaxItems)
			for _, seen := range o.Seen {
				b.atMost("overlay.seen[].messageID", seen.MessageID, api.SeenOverlayMessageIDMaxLength)
			}
		}
		triageBounds(b, "triage", s.Triage)
	})
	registerBounds("splitAssignments", func(r api.Request, b *bounds) {
		if s := r.SplitAssignments; s != nil {
			stringsBounds(b, "messageIDs", s.MessageIDs, api.SplitAssignmentsMessageIDsMaxItems,
				api.SplitAssignmentsMessageIDsItemMaxLength)
			triageBounds(b, "triage", s.Triage)
		}
	})
	registerBounds("validateInboxSplit", func(r api.Request, b *bounds) {
		if v := r.ValidateInboxSplit; v != nil {
			inboxSplitBounds(b, "split", v.Split)
			b.text("timeZone", v.TimeZone, api.ValidateInboxSplitTimeZoneMinLength, api.ValidateInboxSplitTimeZoneMaxLength)
		}
	})
	registerBounds("ruleIndex", func(r api.Request, b *bounds) {
		x := r.RuleIndex
		if x == nil {
			return
		}
		b.items("rules", len(x.Rules), 0, api.RuleIndexRulesMaxItems)
		b.items("lookups", len(x.Lookups), 0, api.RuleIndexLookupsMaxItems)
		for _, l := range x.Lookups {
			b.optionalText("lookups[].rootMessageID", l.RootMessageID, 0, api.RuleLookupRootMessageIDMaxLength)
			b.optionalText("lookups[].accountID", l.AccountID, 0, api.RuleLookupAccountIDMaxLength)
			messageIdentifiersBounds(b, "lookups[].messages", l.Messages, api.RuleLookupMessagesMaxItems)
			b.optionalText("lookups[].address", l.Address, 0, api.RuleLookupAddressMaxLength)
			b.optionalText("lookups[].ruleID", l.RuleID, 0, api.RuleLookupRuleIDMaxLength)
		}
	})
	registerBounds("makeMuteRule", func(r api.Request, b *bounds) {
		m := r.MakeMuteRule
		if m == nil {
			return
		}
		b.optionalText("target.rootMessageID", m.Target.RootMessageID, 0, api.MuteTargetRootMessageIDMaxLength)
		b.optionalText("target.subject", m.Target.Subject, 0, api.MuteTargetSubjectMaxLength)
		b.optionalText("target.accountID", m.Target.AccountID, 0, api.MuteTargetAccountIDMaxLength)
		b.optionalText("target.address", m.Target.Address, 0, api.MuteTargetAddressMaxLength)
		messageIdentifiersBounds(b, "messages", m.Messages, api.MakeMuteRuleMessagesMaxItems)
	})
	registerBounds("makeBlockRules", func(r api.Request, b *bounds) {
		if m := r.MakeBlockRules; m != nil {
			b.items("blocks", len(m.Blocks), 0, api.MakeBlockRulesBlocksMaxItems)
			for _, block := range m.Blocks {
				b.atMost("blocks[].target.value", block.Target.Value, api.BlockTargetValueMaxLength)
			}
		}
	})
	registerBounds("unknownCategoryMessages", func(r api.Request, b *bounds) {
		if u := r.UnknownCategoryMessages; u != nil {
			stringsBounds(b, "messageIDs", u.MessageIDs, api.UnknownCategoryMessagesMessageIDsMaxItems,
				api.UnknownCategoryMessagesMessageIDsItemMaxLength)
			triageBounds(b, "triage", u.Triage)
		}
	})
	registerBounds("autoDoneCandidates", func(r api.Request, b *bounds) {
		if a := r.AutoDoneCandidates; a != nil {
			b.number("limit", a.Limit, api.AutoDoneCandidatesLimitMinimum, api.AutoDoneCandidatesLimitMaximum)
			stringsBounds(b, "accountIDs", a.AccountIDs, api.AutoDoneCandidatesAccountIDsMaxItems,
				api.AutoDoneCandidatesAccountIDsItemMaxLength)
			triageBounds(b, "triage", a.Triage)
		}
	})
	registerBounds("notificationFilterRecord", func(r api.Request, b *bounds) {
		if n := r.NotificationFilterRecord; n != nil {
			b.items("policies", len(n.Policies), 0, api.NotificationFilterRecordPoliciesMaxItems)
			for _, p := range n.Policies {
				b.atMost("policies[].address", p.Address, api.NotificationPolicyAddressMaxLength)
				b.atMost("policies[].policy", p.Policy, api.NotificationPolicyPolicyMaxLength)
			}
			triageBounds(b, "triage", n.Triage)
		}
	})
}
