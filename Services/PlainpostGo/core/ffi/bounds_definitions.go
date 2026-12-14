package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The definition requests' schema bounds (P6-u2): DefinitionWrite's ops, Definitions and ImportUserRecords.

func init() {
	registerBounds("definitionWrite", func(r api.Request, b *bounds) {
		w := r.DefinitionWrite
		if w == nil {
			return
		}
		b.items("ops", len(w.Ops), api.DefinitionWriteOpsMinItems, api.DefinitionWriteOpsMaxItems)
		for _, op := range w.Ops {
			definitionOpBounds(b, op)
		}
	})
	registerBounds("definitions", func(r api.Request, b *bounds) {
		if d := r.Definitions; d != nil {
			b.items("parts", len(d.Parts), api.DefinitionsPartsMinItems, api.DefinitionsPartsMaxItems)
		}
	})
	registerBounds("importUserRecords", func(r api.Request, b *bounds) {
		i := r.ImportUserRecords
		if i == nil {
			return
		}
		b.items("records", len(i.Records), 0, api.ImportUserRecordsRecordsMaxItems)
		for _, record := range i.Records {
			b.text("records[].recordKind", record.RecordKind, api.UserRecordImportRecordKindMinLength, api.UserRecordImportRecordKindMaxLength)
			b.text("records[].recordID", record.RecordID, api.UserRecordImportRecordIDMinLength, api.UserRecordImportRecordIDMaxLength)
			b.atMost("records[].payloadJSON", record.PayloadJSON, api.UserRecordImportPayloadJSONMaxLength)
			b.optionalText("records[].accountID", record.AccountID, api.UserRecordImportAccountIDMinLength, api.UserRecordImportAccountIDMaxLength)
		}
		b.items("pendingChanges", len(i.PendingChanges), 0, api.ImportUserRecordsPendingChangesMaxItems)
		for _, c := range i.PendingChanges {
			b.text("pendingChanges[].recordKind", c.RecordKind, api.UserRecordPendingImportRecordKindMinLength,
				api.UserRecordPendingImportRecordKindMaxLength)
			b.text("pendingChanges[].recordID", c.RecordID, api.UserRecordPendingImportRecordIDMinLength,
				api.UserRecordPendingImportRecordIDMaxLength)
			b.text("pendingChanges[].operationID", c.OperationID, api.UserRecordPendingImportOperationIDMinLength,
				api.UserRecordPendingImportOperationIDMaxLength)
			b.optionalText("pendingChanges[].payloadJSON", c.PayloadJSON, api.UserRecordPendingImportPayloadJSONMinLength,
				api.UserRecordPendingImportPayloadJSONMaxLength)
		}
		b.items("notificationPolicies", len(i.NotificationPolicies), 0, api.ImportUserRecordsNotificationPoliciesMaxItems)
		for _, p := range i.NotificationPolicies {
			b.text("notificationPolicies[].accountID", p.AccountID, api.AccountNotificationPolicyAccountIDMinLength,
				api.AccountNotificationPolicyAccountIDMaxLength)
		}
	})
}

func definitionOpBounds(b *bounds, op api.DefinitionOp) {
	switch {
	case op.DeleteMailRule != nil:
		b.text("ops[].ruleID", op.DeleteMailRule.RuleID, api.DeleteMailRuleRuleIDMinLength, api.DeleteMailRuleRuleIDMaxLength)
	case op.PutMailRuleStatus != nil:
		s := op.PutMailRuleStatus
		b.text("ops[].ruleID", s.RuleID, api.PutMailRuleStatusRuleIDMinLength, api.PutMailRuleStatusRuleIDMaxLength)
		b.number("ops[].revision", s.Revision, api.PutMailRuleStatusRevisionMinimum, unboundedNumber)
		b.optionalText("ops[].payloadJSON", s.PayloadJSON, 0, api.PutMailRuleStatusPayloadJSONMaxLength)
	case op.PutInboxSplit != nil:
		inboxSplitBounds(b, "ops[].split", op.PutInboxSplit.Split)
	case op.DeleteInboxSplit != nil:
		b.text("ops[].splitID", op.DeleteInboxSplit.SplitID, api.DeleteInboxSplitSplitIDMinLength, api.DeleteInboxSplitSplitIDMaxLength)
	case op.MoveInboxSplit != nil:
		m := op.MoveInboxSplit
		b.text("ops[].splitID", m.SplitID, api.MoveInboxSplitSplitIDMinLength, api.MoveInboxSplitSplitIDMaxLength)
		b.number("ops[].toIndex", m.ToIndex, api.MoveInboxSplitToIndexMinimum, api.MoveInboxSplitToIndexMaximum)
	case op.SetSenderSplitOverride != nil:
		o := op.SetSenderSplitOverride
		b.text("ops[].address", o.Address, api.SetSenderSplitOverrideAddressMinLength, api.SetSenderSplitOverrideAddressMaxLength)
		b.text("ops[].target", o.Target, api.SetSenderSplitOverrideTargetMinLength, api.SetSenderSplitOverrideTargetMaxLength)
	case op.ClearSenderSplitOverride != nil:
		b.text("ops[].address", op.ClearSenderSplitOverride.Address, api.ClearSenderSplitOverrideAddressMinLength,
			api.ClearSenderSplitOverrideAddressMaxLength)
	case op.PutReminderReturn != nil:
		r := op.PutReminderReturn
		b.text("ops[].jobID", r.JobID, api.PutReminderReturnJobIDMinLength, api.PutReminderReturnJobIDMaxLength)
		b.text("ops[].accountID", r.AccountID, api.PutReminderReturnAccountIDMinLength, api.PutReminderReturnAccountIDMaxLength)
		b.items("ops[].rfcMessageIDs", len(r.RfcMessageIDs), api.PutReminderReturnRfcMessageIDsMinItems, api.PutReminderReturnRfcMessageIDsMaxItems)
		for _, id := range r.RfcMessageIDs {
			b.text("ops[].rfcMessageIDs[]", id, api.PutReminderReturnRfcMessageIDsItemMinLength, api.PutReminderReturnRfcMessageIDsItemMaxLength)
		}
		b.atMost("ops[].subject", r.Subject, api.PutReminderReturnSubjectMaxLength)
		b.atMost("ops[].sender", r.Sender, api.PutReminderReturnSenderMaxLength)
	case op.MarkReminderReturnSeen != nil:
		b.text("ops[].jobID", op.MarkReminderReturnSeen.JobID, api.MarkReminderReturnSeenJobIDMinLength, api.MarkReminderReturnSeenJobIDMaxLength)
	case op.SettleReminderAlerts != nil:
		jobs := op.SettleReminderAlerts.JobIDs
		b.items("ops[].jobIDs", len(jobs), api.SettleReminderAlertsJobIDsMinItems, api.SettleReminderAlertsJobIDsMaxItems)
		for _, id := range jobs {
			b.text("ops[].jobIDs[]", id, api.SettleReminderAlertsJobIDsItemMinLength, api.SettleReminderAlertsJobIDsItemMaxLength)
		}
	case op.SetNotificationPolicy != nil:
		b.text("ops[].accountID", op.SetNotificationPolicy.AccountID, api.SetNotificationPolicyAccountIDMinLength,
			api.SetNotificationPolicyAccountIDMaxLength)
	}
}
