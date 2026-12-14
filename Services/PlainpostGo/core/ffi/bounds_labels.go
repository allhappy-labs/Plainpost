package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The label and rule-bookkeeping requests' schema bounds (P5-r3).

func init() {
	registerBounds("labels", func(r api.Request, b *bounds) {
		if l := r.Labels; l != nil {
			stringsBounds(b, "ids", l.Ids, api.LabelsIdsMaxItems, api.LabelsIdsItemMaxLength)
			b.optionalText("effectiveFor", l.EffectiveFor, api.LabelsEffectiveForMinLength, api.LabelsEffectiveForMaxLength)
		}
	})
	registerBounds("labelAssignments", func(r api.Request, b *bounds) {
		if l := r.LabelAssignments; l != nil {
			stringsBounds(b, "messageIDs", l.MessageIDs, api.LabelAssignmentsMessageIDsMaxItems, api.LabelAssignmentsMessageIDsItemMaxLength)
			b.optionalText("labelID", l.LabelID, api.LabelAssignmentsLabelIDMinLength, api.LabelAssignmentsLabelIDMaxLength)
			b.optionalText("ruleID", l.RuleID, api.LabelAssignmentsRuleIDMinLength, api.LabelAssignmentsRuleIDMaxLength)
		}
	})
	registerBounds("labelUsage", func(r api.Request, b *bounds) {
		if l := r.LabelUsage; l != nil {
			b.text("labelID", l.LabelID, api.LabelUsageLabelIDMinLength, api.LabelUsageLabelIDMaxLength)
		}
	})
	registerBounds("ruleActions", func(r api.Request, b *bounds) {
		if a := r.RuleActions; a != nil {
			stringsBounds(b, "messageIDs", a.MessageIDs, api.RuleActionsMessageIDsMaxItems, api.RuleActionsMessageIDsItemMaxLength)
		}
	})
	registerBounds("ruleRunItems", func(r api.Request, b *bounds) {
		if x := r.RuleRunItems; x != nil {
			b.text("runID", x.RunID, api.RuleRunItemsRunIDMinLength, api.RuleRunItemsRunIDMaxLength)
			stringsBounds(b, "states", x.States, api.RuleRunItemsStatesMaxItems, api.RuleRunItemsStatesItemMaxLength)
		}
	})
	registerBounds("ruleCandidates", func(r api.Request, b *bounds) {
		if c := r.RuleCandidates; c != nil {
			b.optionalText("accountID", c.AccountID, api.RuleCandidatesAccountIDMinLength, api.RuleCandidatesAccountIDMaxLength)
			if c.After != nil {
				b.atMost("after.id", c.After.ID, api.RuleCandidateCursorIDMaxLength)
			}
			b.number("limit", c.Limit, api.RuleCandidatesLimitMinimum, api.RuleCandidatesLimitMaximum)
		}
	})
	registerBounds("autoDoneLog", func(r api.Request, b *bounds) {
		if a := r.AutoDoneLog; a != nil {
			stringsBounds(b, "messageIDs", a.MessageIDs, api.AutoDoneLogMessageIDsMaxItems, api.AutoDoneLogMessageIDsItemMaxLength)
		}
	})
	registerBounds("autoDoneConversation", func(r api.Request, b *bounds) {
		if a := r.AutoDoneConversation; a != nil {
			b.atMost("labelID", a.LabelID, api.AutoDoneConversationLabelIDMaxLength)
			stringsBounds(b, "messageIDs", a.MessageIDs, api.AutoDoneConversationMessageIDsMaxItems,
				api.AutoDoneConversationMessageIDsItemMaxLength)
			triageBounds(b, "triage", a.Triage)
		}
	})
	registerBounds("messagesInTrashOrSpam", func(r api.Request, b *bounds) {
		if m := r.MessagesInTrashOrSpam; m != nil {
			stringsBounds(b, "messageIDs", m.MessageIDs, api.MessagesInTrashOrSpamMessageIDsMaxItems,
				api.MessagesInTrashOrSpamMessageIDsItemMaxLength)
		}
	})
}
