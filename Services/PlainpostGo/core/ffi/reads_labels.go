package ffi

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The label and rule-bookkeeping reads (P5-r3): the label catalog, assignments and exclusions, the label sheets'
// counts, rule holds, rule runs' items, a rule run's candidates, Auto Done's log and a conversation's Auto Done
// checks, and which messages sit wholly in Trash or Junk. The app DB's rules, runs and user-record bookkeeping stay
// with the host, which joins them with these rows.

func init() {
	registerRead(readSpec{
		Kind:        api.LabelsKind,
		Uncancelled: func(r api.Request) bool { return fewItems(len(r.Labels.Ids)) },
		Has:         func(r api.Request) bool { return r.Labels != nil },
		Validate: func(r api.Request) error {
			if o := r.Labels.Order; o != nil && !o.Known() {
				return errors.New("order is scope or title")
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			l := r.Labels
			labels, err := db.Labels(ctx, sqlite.LabelsQuery{
				IDs: l.Ids, EffectiveFor: l.EffectiveFor, TitleOrder: l.Order != nil && *l.Order == api.LabelsOrderTitle,
			})
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.LabelRecord, len(labels))
			for i, label := range labels {
				out[i] = api.LabelRecord(label)
			}
			return api.Result{LabelsResult: &api.LabelsResult{Labels: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.LabelAssignmentsKind,
		Has:  func(r api.Request) bool { return r.LabelAssignments != nil },
		Validate: func(r api.Request) error {
			l := r.LabelAssignments
			if l.MessageIDs == nil && l.LabelID == nil && l.RuleID == nil {
				return errors.New("name messageIDs, labelID or ruleID")
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			l := r.LabelAssignments
			rows, err := db.LabelAssignments(ctx, sqlite.LabelAssignmentsQuery{MessageIDs: l.MessageIDs, LabelID: l.LabelID, RuleID: l.RuleID})
			if err != nil {
				return api.Result{}, err
			}
			result := &api.LabelAssignmentsResult{
				Assignments: make([]api.LabelAssignmentRow, len(rows.Assignments)),
				Exclusions:  make([]api.LabelExclusionRow, len(rows.Exclusions)),
				Accounts:    make([]api.LabelMessageAccount, len(rows.Accounts)),
			}
			for i, a := range rows.Assignments {
				result.Assignments[i] = api.LabelAssignmentRow(a)
			}
			for i, x := range rows.Exclusions {
				result.Exclusions[i] = api.LabelExclusionRow(x)
			}
			for i, a := range rows.Accounts {
				result.Accounts[i] = api.LabelMessageAccount(a)
			}
			return api.Result{LabelAssignmentsResult: result}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.LabelUsageKind,
		Has:  func(r api.Request) bool { return r.LabelUsage != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			l := r.LabelUsage
			usage, err := db.LabelUsage(ctx, l.LabelID, l.ScopeMessages != nil && *l.ScopeMessages)
			if err != nil {
				return api.Result{}, err
			}
			result := &api.LabelUsageResult{Found: usage.Found, ScopeAccountID: usage.ScopeAccountID, Messages: int64(usage.Messages)}
			if usage.ScopeMessages != nil {
				n := int64(*usage.ScopeMessages)
				result.ScopeMessages = &n
			}
			return api.Result{LabelUsageResult: result}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.RuleActionsKind,
		Uncancelled: func(r api.Request) bool { return fewItems(len(r.RuleActions.MessageIDs)) },
		Has:         func(r api.Request) bool { return r.RuleActions != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			actions, err := db.RuleActions(ctx, r.RuleActions.MessageIDs)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.RuleActionRow, len(actions))
			for i, a := range actions {
				out[i] = api.RuleActionRow(a)
			}
			return api.Result{RuleActionsResult: &api.RuleActionsResult{Actions: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.RuleRunItemsKind,
		Has:  func(r api.Request) bool { return r.RuleRunItems != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			items, jobs, err := db.RuleRunItems(ctx, r.RuleRunItems.RunID, r.RuleRunItems.States)
			if err != nil {
				return api.Result{}, err
			}
			result := &api.RuleRunItemsResult{Items: make([]api.RuleRunItemEntry, len(items)), Jobs: make([]api.RuleRunJob, len(jobs))}
			for i, item := range items {
				result.Items[i] = api.RuleRunItemEntry(item)
			}
			for i, job := range jobs {
				result.Jobs[i] = api.RuleRunJob(job)
			}
			return api.Result{RuleRunItemsResult: result}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.RuleCandidatesKind,
		Has:  func(r api.Request) bool { return r.RuleCandidates != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			c := r.RuleCandidates
			var after *sqlite.RuleCandidateCursor
			if c.After != nil {
				after = &sqlite.RuleCandidateCursor{SentAt: c.After.SentAt, ID: c.After.ID}
			}
			candidates, err := db.RuleCandidates(ctx, c.AccountID, after, int(c.Limit))
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.RuleCandidate, len(candidates))
			for i, candidate := range candidates {
				out[i] = api.RuleCandidate{AccountID: candidate.AccountID, Message: messageSummary(candidate.Message)}
			}
			return api.Result{RuleCandidatesResult: &api.RuleCandidatesResult{Candidates: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.AutoDoneLogKind,
		Uncancelled: func(r api.Request) bool { return fewItems(len(r.AutoDoneLog.MessageIDs)) },
		Has:         func(r api.Request) bool { return r.AutoDoneLog != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			ids, err := db.AutoDoneLogged(ctx, r.AutoDoneLog.MessageIDs)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{AutoDoneLogResult: &api.AutoDoneLogResult{MessageIDs: ids}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.AutoDoneConversationKind,
		Uncancelled: func(r api.Request) bool {
			return fewItems(len(r.AutoDoneConversation.MessageIDs)) && smallTriage(r.AutoDoneConversation.Triage)
		},
		Has:      func(r api.Request) bool { return r.AutoDoneConversation != nil },
		Validate: func(r api.Request) error { return checkTriageContext(r.AutoDoneConversation.Triage) },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			a := r.AutoDoneConversation
			blocked, keys, err := db.AutoDoneConversation(ctx, triageContext(a.Triage), a.LabelID, a.MessageIDs)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{AutoDoneConversationResult: &api.AutoDoneConversationResult{Blocked: blocked, ConversationKeys: keys}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.MessagesInTrashOrSpamKind,
		Uncancelled: func(r api.Request) bool { return fewItems(len(r.MessagesInTrashOrSpam.MessageIDs)) },
		Has:         func(r api.Request) bool { return r.MessagesInTrashOrSpam != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			ids, err := db.MessagesInTrashOrSpam(ctx, r.MessagesInTrashOrSpam.MessageIDs)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{MessagesInTrashOrSpamResult: &api.MessagesInTrashOrSpamResult{MessageIDs: ids}}, nil
		},
	})
}
