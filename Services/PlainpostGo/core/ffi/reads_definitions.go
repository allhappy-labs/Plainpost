package ffi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The Definitions read (P6-u2): the stored mail definitions the apps' Settings and the sync read (DefinitionWrite and
// ImportUserRecords write them, submit_definitions.go). Call or submit, reader or writer, never network.

func init() {
	registerRead(readSpec{
		Kind: api.DefinitionsKind,
		Has:  func(r api.Request) bool { return r.Definitions != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			parts := make([]string, len(r.Definitions.Parts))
			for i, part := range r.Definitions.Parts {
				parts[i] = string(part)
			}
			stored, err := db.ReadDefinitions(ctx, parts)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{DefinitionsResult: apiDefinitions(stored)}, nil
		},
	})
}

func apiDefinitions(d sqlite.Definitions) *api.DefinitionsResult {
	out := &api.DefinitionsResult{ImportedAt: d.ImportedAt}
	if d.MailRules != nil {
		out.MailRules = make([]api.MailRuleRecord, len(d.MailRules))
		for i, rule := range d.MailRules {
			out.MailRules[i] = recordOf(rule)
		}
	}
	if d.MailRuleStatuses != nil {
		out.MailRuleStatuses = make([]api.StoredMailRuleStatus, len(d.MailRuleStatuses))
		for i, s := range d.MailRuleStatuses {
			out.MailRuleStatuses[i] = api.StoredMailRuleStatus{RuleID: s.RuleID, Revision: s.Revision, PayloadJSON: s.PayloadJSON}
		}
	}
	if d.InboxSplits != nil {
		out.InboxSplits = make([]api.StoredInboxSplit, len(d.InboxSplits))
		for i, s := range d.InboxSplits {
			out.InboxSplits[i] = api.StoredInboxSplit{Split: apiSplit(s.Split), UpdatedAt: s.UpdatedAt}
		}
	}
	if d.SenderSplitOverrides != nil {
		out.SenderSplitOverrides = make([]api.SenderSplitOverride, len(d.SenderSplitOverrides))
		for i, o := range d.SenderSplitOverrides {
			out.SenderSplitOverrides[i] = api.SenderSplitOverride{Address: o.Address, Target: o.Target, UpdatedAt: o.UpdatedAt}
		}
	}
	if d.ReminderReturns != nil {
		out.ReminderReturns = make([]api.StoredReminderReturn, len(d.ReminderReturns))
		for i, r := range d.ReminderReturns {
			out.ReminderReturns[i] = api.StoredReminderReturn{JobID: r.JobID, AccountID: r.AccountID, RfcMessageIDs: nonNil(r.RFCMessageIDs),
				Subject: r.Subject, Sender: r.Sender, ReturnedAt: r.ReturnedAt, SeenAt: r.SeenAt, AlertSettled: r.AlertSettled}
		}
	}
	if d.NotificationPolicies != nil {
		out.NotificationPolicies = make([]api.AccountNotificationPolicy, len(d.NotificationPolicies))
		for i, p := range d.NotificationPolicies {
			out.NotificationPolicies[i] = api.AccountNotificationPolicy{AccountID: p.AccountID, Policy: api.AccountNotificationPolicyPolicy(p.Policy)}
		}
	}
	return out
}
