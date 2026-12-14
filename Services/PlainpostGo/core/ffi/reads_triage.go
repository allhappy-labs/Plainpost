package ffi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/policy/notifyfilter"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The triage requests (P5-T1, plan decisions 8 and 13): the split tabs' counts and assignments, unknown-category
// mail, Auto Done's candidates, and the pure policy calls (split validation, the mute and block indexes and
// factories, the notification extension's record). The split list itself is MailboxPage{list: split}. Every request
// that reads splits takes the host's TriageContext: its account addresses, clock and zone, and since P6-u2 (plan
// decision 14) the splits, overrides and returns only when the host passes them (tests); one it leaves out is read from
// the core's stored definitions (core/store/sqlite/userrecord_defs.go).

func init() {
	registerRead(readSpec{
		Kind:     api.SplitCountsKind,
		Has:      func(r api.Request) bool { return r.SplitCounts != nil },
		Validate: func(r api.Request) error { return checkTriageContext(r.SplitCounts.Triage) },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			s := r.SplitCounts
			overlay := sqlite.SplitCountOverlay{Seen: map[string]bool{}}
			if s.Overlay != nil {
				overlay.Hidden = s.Overlay.Hidden
				for _, seen := range s.Overlay.Seen {
					overlay.Seen[seen.MessageID] = seen.Seen
				}
			}
			counts, err := db.SplitCounts(ctx, triageContext(s.Triage), accountFilter(s.Accounts), deref(s.Query), overlay)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.SplitCount, len(counts))
			for i, c := range counts {
				out[i] = api.SplitCount{SplitID: c.SplitID, Unread: int64(c.Unread)}
			}
			return api.Result{SplitCountsResult: &api.SplitCountsResult{Counts: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.SplitAssignmentsKind,
		Uncancelled: func(r api.Request) bool {
			return fewItems(len(r.SplitAssignments.MessageIDs)) && smallTriage(r.SplitAssignments.Triage)
		},
		Has:      func(r api.Request) bool { return r.SplitAssignments != nil },
		Validate: func(r api.Request) error { return checkTriageContext(r.SplitAssignments.Triage) },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			s := r.SplitAssignments
			assignments, err := db.SplitAssignments(ctx, triageContext(s.Triage), s.MessageIDs)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.SplitAssignment, len(assignments))
			for i, a := range assignments {
				out[i] = api.SplitAssignment(a)
			}
			return api.Result{SplitAssignmentsResult: &api.SplitAssignmentsResult{Assignments: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.UnknownCategoryMessagesKind,
		Uncancelled: func(r api.Request) bool {
			return fewItems(len(r.UnknownCategoryMessages.MessageIDs)) && smallTriage(r.UnknownCategoryMessages.Triage)
		},
		Has:      func(r api.Request) bool { return r.UnknownCategoryMessages != nil },
		Validate: func(r api.Request) error { return checkTriageContext(r.UnknownCategoryMessages.Triage) },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			u := r.UnknownCategoryMessages
			ids, err := db.UnknownCategoryMessages(ctx, triageContext(u.Triage), u.MessageIDs)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{UnknownCategoryMessagesResult: &api.UnknownCategoryMessagesResult{MessageIDs: ids}}, nil
		},
	})
	registerRead(readSpec{
		Kind:     api.AutoDoneCandidatesKind,
		Has:      func(r api.Request) bool { return r.AutoDoneCandidates != nil },
		Validate: func(r api.Request) error { return checkTriageContext(r.AutoDoneCandidates.Triage) },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			a := r.AutoDoneCandidates
			candidates, err := db.AutoDoneCandidates(ctx, triageContext(a.Triage), int(a.Limit), a.AccountIDs)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.AutoDoneCandidate, len(candidates))
			for i, c := range candidates {
				out[i] = api.AutoDoneCandidate(c)
			}
			return api.Result{AutoDoneCandidatesResult: &api.AutoDoneCandidatesResult{Candidates: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.ValidateInboxSplitKind,
		Has:  func(r api.Request) bool { return r.ValidateInboxSplit != nil },
		Validate: func(r api.Request) error {
			return checkSearchZone(r.ValidateInboxSplit.TimeZone, r.ValidateInboxSplit.Now)
		},
		Direct: func(_ *core, _ context.Context, r api.Request, _ bool) api.ResponseEnvelope {
			v := r.ValidateInboxSplit
			loc := searchLocation(v.TimeZone)
			split, err := triage.ValidateSplit(triageSplit(v.Split), queryCheck(timeFromSeconds(v.Now).In(loc), loc))
			result := &api.ValidateInboxSplitResult{}
			var invalid *triage.ValidationError
			switch {
			case err == nil:
				valid := apiSplit(split)
				result.Split = &valid
			case errors.As(err, &invalid):
				result.Error = &api.InboxSplitError{Code: api.InboxSplitErrorCode(invalid.Code)}
				if invalid.Field != "" {
					field := api.InboxSplitErrorField(invalid.Field)
					result.Error.Field = &field
				}
			default:
				return errorResponse(api.CoreErrorCodeInternal, err.Error())
			}
			return okResponse(api.Result{ValidateInboxSplitResult: result})
		},
	})
	registerRead(readSpec{
		Kind:     api.RuleIndexKind,
		Has:      func(r api.Request) bool { return r.RuleIndex != nil },
		Validate: func(r api.Request) error { return checkRuleLookups(r.RuleIndex.Lookups) },
		Direct: func(_ *core, _ context.Context, r api.Request, _ bool) api.ResponseEnvelope {
			return okResponse(api.Result{RuleIndexResult: ruleIndex(*r.RuleIndex)})
		},
	})
	registerRead(readSpec{
		Kind: api.MakeMuteRuleKind,
		Has:  func(r api.Request) bool { return r.MakeMuteRule != nil },
		Validate: func(r api.Request) error {
			m := r.MakeMuteRule
			if err := checkNow(m.Now); err != nil {
				return err
			}
			switch m.Target.Kind {
			case api.MuteTargetKindThread:
				if m.Target.AccountID == nil {
					return errors.New("a thread mute names its accountID")
				}
				if m.Target.RootMessageID == nil && len(m.Messages) == 0 {
					return errors.New("a thread mute names its rootMessageID or its messages")
				}
			case api.MuteTargetKindSender:
				if m.Target.Address == nil {
					return errors.New("a sender mute names its address")
				}
			}
			return nil
		},
		Direct: func(_ *core, _ context.Context, r api.Request, _ bool) api.ResponseEnvelope {
			m := r.MakeMuteRule
			target := muteTarget(m.Target)
			result := &api.MakeMuteRuleResult{}
			if target.Kind == triage.MuteThread && m.Target.RootMessageID == nil {
				root, ok := triage.MuteRootMessageID(messageIDs(m.Messages))
				if !ok {
					return okResponse(api.Result{MakeMuteRuleResult: result})
				}
				target.RootMessageID = root
			}
			rule := recordOf(triage.MakeMuteRule(target, timeFromSeconds(m.Now)))
			result.Rule = &rule
			return okResponse(api.Result{MakeMuteRuleResult: result})
		},
	})
	registerRead(readSpec{
		Kind:     api.MakeBlockRulesKind,
		Has:      func(r api.Request) bool { return r.MakeBlockRules != nil },
		Validate: func(r api.Request) error { return checkNow(r.MakeBlockRules.Now) },
		Direct: func(_ *core, _ context.Context, r api.Request, _ bool) api.ResponseEnvelope {
			m := r.MakeBlockRules
			now := timeFromSeconds(m.Now)
			out := make([]api.MailRuleRecord, len(m.Blocks))
			for i, block := range m.Blocks {
				scope := rules.Scope{Type: string(block.Scope.Type), AccountID: deref(block.Scope.AccountID)}
				target := triage.BlockTarget{Kind: triage.BlockTargetKind(block.Target.Kind), Value: block.Target.Value}
				out[i] = recordOf(triage.MakeBlockRule(target, scope, now))
			}
			return okResponse(api.Result{MakeBlockRulesResult: &api.MakeBlockRulesResult{Rules: out}})
		},
	})
	registerRead(readSpec{
		Kind:     api.NotificationFilterRecordKind,
		Has:      func(r api.Request) bool { return r.NotificationFilterRecord != nil },
		Validate: func(r api.Request) error { return checkTriageContext(r.NotificationFilterRecord.Triage) },
		Direct: func(c *core, ctx context.Context, r api.Request, submitted bool) api.ResponseEnvelope {
			n := *r.NotificationFilterRecord
			if n.Policies != nil && n.Triage.Splits != nil && n.Triage.Overrides != nil {
				return okResponse(api.Result{NotificationFilterRecordResult: notificationRecord(n, nil)})
			}
			// Pure no longer: what it leaves out is the stored definitions' (P6-u2).
			return c.answerOnReadStore(ctx, submitted, func(ctx context.Context, db *sqlite.DB) (api.Result, error) {
				stored, err := db.ReadDefinitions(ctx, []string{sqlite.DefinitionInboxSplits,
					sqlite.DefinitionSenderSplitOverrides, sqlite.DefinitionNotificationPolicies})
				if err != nil {
					return api.Result{}, err
				}
				return api.Result{NotificationFilterRecordResult: notificationRecord(n, &stored)}, nil
			})
		},
	})
}

// checkTriageContext refuses a context whose clock or zone the query: criteria can't use.
func checkTriageContext(t api.TriageContext) error {
	return checkSearchZone(t.TimeZone, t.Now)
}

func checkNow(now float64) error { return checkSearchZone("UTC", now) }

// queryCheck is InboxSplit.validatedCriterion's query check: the text parses at the host's now and zone.
func queryCheck(now time.Time, loc *time.Location) triage.QueryCheck {
	return func(query string) bool {
		_, err := searchquery.Parse(query, now, loc)
		return err == nil
	}
}

func triageSplit(s api.InboxSplit) triage.Split {
	source := triage.Source{Kind: string(s.Source.Kind), Categories: s.Source.Categories, LabelID: deref(s.Source.LabelID)}
	for _, c := range s.Source.Criteria {
		source.Criteria = append(source.Criteria, triage.Criterion{Field: triage.FilterField(c.Field), Value: c.Value})
	}
	return triage.Split{ID: s.ID, Title: s.Title, Source: source, Position: s.Position, AlsoShowInImportant: s.AlsoShowInImportant}
}

func apiSplit(s triage.Split) api.InboxSplit {
	source := api.InboxSplitSource{Kind: api.InboxSplitSourceKind(s.Source.Kind)}
	switch s.Source.Kind {
	case triage.SourceCategory:
		source.Categories = nonNil(s.Source.Categories)
	case triage.SourceLabel:
		label := s.Source.LabelID
		source.LabelID = &label
	case triage.SourceFilter:
		source.Criteria = make([]api.InboxSplitCriterion, len(s.Source.Criteria))
		for i, c := range s.Source.Criteria {
			source.Criteria[i] = api.InboxSplitCriterion{Field: api.InboxSplitCriterionField(c.Field), Value: c.Value}
		}
	}
	return api.InboxSplit{ID: s.ID, Title: s.Title, Source: source, Position: s.Position, AlsoShowInImportant: s.AlsoShowInImportant}
}

// triageContext is a validated context (checkTriageContext) for the store's queries. A member the host left out
// (nil; an empty list is one it passed) is read from the stored definitions.
func triageContext(t api.TriageContext) sqlite.TriageContext {
	loc := searchLocation(t.TimeZone)
	out := sqlite.TriageContext{SmartInboxEnabled: t.SmartInboxEnabled, Now: timeFromSeconds(t.Now).In(loc), Location: loc,
		Stored: sqlite.TriageParts{Splits: t.Splits == nil, Overrides: t.Overrides == nil, Returns: t.Returns == nil}}
	for _, s := range t.Splits {
		out.Splits = append(out.Splits, triageSplit(s))
	}
	for _, o := range t.Overrides {
		out.Overrides = append(out.Overrides, triage.Override{Address: o.Address, Target: o.Target, UpdatedAt: timeFromSeconds(o.UpdatedAt)})
	}
	for _, a := range t.Accounts {
		out.Accounts = append(out.Accounts, sqlite.TriageAccount{AccountID: a.AccountID, Address: a.Address})
	}
	for _, r := range t.Returns {
		for _, id := range r.RfcMessageIDs {
			out.Returns = append(out.Returns, sqlite.ReminderReturn{AccountID: r.AccountID, RFCMessageID: id, ReturnedAt: r.ReturnedAt})
		}
	}
	return out
}

// splitQuery is a MailboxQuery{list: split} for the store.
func splitQuery(q api.MailboxQuery) (sqlite.SplitQuery, error) {
	if q.SplitID == nil || q.Triage == nil {
		return sqlite.SplitQuery{}, invalidRead("a split list names its splitID and triage")
	}
	return sqlite.SplitQuery{Triage: triageContext(*q.Triage), Accounts: accountFilter(q.Accounts), Query: deref(q.Query),
		SplitID: *q.SplitID, Limit: int(q.Limit), UnreadOnly: q.UnreadOnly != nil && *q.UnreadOnly}, nil
}

// mailboxPageWithTriage answers MailboxPage for a split tab, or sets each row's reminder chip from the context for
// another list (Swift's withReminderReturns until P5-r2). It answers handled false for a list without a context.
func mailboxPageWithTriage(ctx context.Context, db *sqlite.DB, q api.MailboxQuery) (rows []store.MailboxListMessage, handled bool, err error) {
	if q.List == api.MailboxQueryListSplit {
		split, err := splitQuery(q)
		if err != nil {
			return nil, true, err
		}
		rows, err = db.SplitPage(ctx, split)
		return rows, true, err
	}
	if q.Triage == nil {
		return nil, false, nil
	}
	query, err := mailboxQuery(q)
	if err != nil {
		return nil, true, err
	}
	if rows, err = db.MailboxPage(ctx, query); err != nil {
		return nil, true, err
	}
	return rows, true, db.ReminderChips(ctx, triageContext(*q.Triage), rows)
}

// checkMailboxTriage is checkMailboxQuery's part for P5-T1's members.
func checkMailboxTriage(q api.MailboxQuery) error {
	var errs []error
	if q.SplitID != nil {
		errs = append(errs, checkReadLength("splitID", *q.SplitID, api.MailboxQuerySplitIDMaxLength))
	}
	if q.Triage != nil {
		b := &bounds{}
		triageBounds(b, "triage", *q.Triage)
		errs = append(errs, errors.Join(b.problems...), checkTriageContext(*q.Triage))
	}
	if q.List == api.MailboxQueryListSplit && (q.SplitID == nil || q.Triage == nil) {
		errs = append(errs, errors.New("a split list names its splitID and triage"))
	}
	return errors.Join(errs...)
}

func checkRuleLookups(lookups []api.RuleLookup) error {
	for i, l := range lookups {
		var missing string
		switch l.Kind {
		case api.RuleLookupKindMuteThread:
			if l.RootMessageID == nil {
				missing = "rootMessageID"
			}
		case api.RuleLookupKindMuteSender:
			if l.Address == nil {
				missing = "address"
			}
		case api.RuleLookupKindBlock:
			if l.Address == nil {
				missing = "address"
			} else if l.AccountID == nil {
				missing = "accountID"
			}
		case api.RuleLookupKindSameBlock:
			if l.RuleID == nil {
				missing = "ruleID"
			}
		}
		if missing != "" {
			return fmt.Errorf("lookups[%d] (%s) names no %s", i, l.Kind, missing)
		}
	}
	return nil
}

func messageIDs(messages []api.MessageIdentifiers) []triage.MessageIDs {
	out := make([]triage.MessageIDs, len(messages))
	for i, m := range messages {
		out[i] = triage.MessageIDs{RFCMessageID: m.RfcMessageID, InReplyTo: m.InReplyTo, References: m.References}
	}
	return out
}

func muteTarget(t api.MuteTarget) triage.MuteTarget {
	return triage.MuteTarget{Kind: triage.MuteTargetKind(t.Kind), RootMessageID: deref(t.RootMessageID),
		Subject: deref(t.Subject), AccountID: deref(t.AccountID), Address: deref(t.Address)}
}

func apiMuteTarget(t triage.MuteTarget) api.MuteTarget {
	out := api.MuteTarget{Kind: api.MuteTargetKind(t.Kind)}
	switch t.Kind {
	case triage.MuteThread:
		root, subject, account := t.RootMessageID, t.Subject, t.AccountID
		out.RootMessageID, out.Subject, out.AccountID = &root, &subject, &account
	case triage.MuteSender:
		address := t.Address
		out.Address = &address
	}
	return out
}

// recordOf is a rule as its mail_rule.v1 record.
func recordOf(rule rules.Rule) api.MailRuleRecord {
	record := api.MailRuleRecord{ID: rule.ID, Name: rule.Name, IsEnabled: rule.IsEnabled,
		Scope:      api.MailRuleScope{Type: api.MailRuleScopeType(rule.Scope.Type)},
		Conditions: make([]api.MailRuleCondition, len(rule.Conditions)),
		Actions:    make([]api.MailRuleAction, len(rule.Actions)),
		LabelIDs:   nonNil(rule.LabelIDs), CreatedAt: rule.CreatedAt, UpdatedAt: rule.UpdatedAt}
	if rule.Scope.Type == "account" {
		account := rule.Scope.AccountID
		record.Scope.AccountID = &account
	}
	for i, c := range rule.Conditions {
		record.Conditions[i] = api.MailRuleCondition{ID: c.ID, Field: api.MailRuleConditionField(c.Field),
			Operator: api.MailRuleConditionOperator(c.Operator), Value: c.Value}
	}
	for i, a := range rule.Actions {
		record.Actions[i] = api.MailRuleAction(a)
	}
	return record
}

// ruleIndex answers RuleIndex over the rules the core can read (as EvaluateRules, a record it can't is named in
// rejectedRules and left out).
func ruleIndex(request api.RuleIndex) *api.RuleIndexResult {
	result := &api.RuleIndexResult{Mutes: []api.IndexedMute{}, BlockRuleIDs: []string{},
		Answers: make([]api.RuleLookupAnswer, len(request.Lookups)), RejectedRules: []api.RejectedRule{}}
	valid := make([]rules.Rule, 0, len(request.Rules))
	for index, record := range request.Rules {
		rule, err := ruleFromRecord(record)
		if err != nil {
			result.RejectedRules = append(result.RejectedRules, api.RejectedRule{Index: int64(index), ID: record.ID})
			continue
		}
		valid = append(valid, rule)
	}
	mutes := triage.NewMuteIndex(valid)
	for _, rule := range mutes.Rules() {
		target, _ := triage.MuteTargetOf(rule)
		result.Mutes = append(result.Mutes, api.IndexedMute{RuleID: rule.ID, Target: apiMuteTarget(target)})
	}
	for _, rule := range valid {
		if triage.IsBlockRule(rule) {
			result.BlockRuleIDs = append(result.BlockRuleIDs, rule.ID)
		}
	}
	slices.Sort(result.BlockRuleIDs)
	var blocks *triage.BlockIndex
	for i, lookup := range request.Lookups {
		var rule rules.Rule
		var found bool
		switch lookup.Kind {
		case api.RuleLookupKindMuteThread:
			rule, found = mutes.ThreadRule(deref(lookup.RootMessageID), deref(lookup.AccountID))
		case api.RuleLookupKindMuteThreadMatching:
			rule, found = mutes.ThreadRuleMatching(messageIDs(lookup.Messages), deref(lookup.AccountID))
		case api.RuleLookupKindMuteSender:
			rule, found = mutes.SenderRule(deref(lookup.Address))
		case api.RuleLookupKindBlock:
			if blocks == nil {
				index := triage.NewBlockIndex(valid)
				blocks = &index
			}
			rule, found = blocks.RuleMatching(deref(lookup.Address), deref(lookup.AccountID))
		case api.RuleLookupKindSameBlock:
			result.Answers[i].RuleIDs = nonNil(triage.SameBlockRuleIDs(deref(lookup.RuleID), valid))
			continue
		}
		if found {
			id := rule.ID
			result.Answers[i].RuleID = &id
		}
	}
	return result
}

// notificationRecord answers NotificationFilterRecord: the record's accounts by address, each list sorted. stored
// holds the definitions the request leaves out (nil when it leaves none out): its splits, its overrides, and for
// absent policies each of the context's accounts at its stored policy (important without one).
func notificationRecord(request api.NotificationFilterRecord, stored *sqlite.Definitions) *api.NotificationFilterRecordResult {
	t := request.Triage
	var policies []triage.AccountPolicy
	if request.Policies != nil {
		for _, p := range request.Policies {
			policies = append(policies, triage.AccountPolicy{Address: p.Address, Policy: notifyfilter.Policy(p.Policy)})
		}
	} else {
		byAccount := map[string]string{}
		for _, p := range stored.NotificationPolicies {
			byAccount[p.AccountID] = p.Policy
		}
		for _, a := range t.Accounts {
			policy := byAccount[a.AccountID]
			if policy == "" {
				policy = "important"
			}
			policies = append(policies, triage.AccountPolicy{Address: a.Address, Policy: notifyfilter.Policy(policy)})
		}
	}
	var splits []triage.Split
	if t.Splits != nil {
		for _, s := range t.Splits {
			splits = append(splits, triageSplit(s))
		}
	} else {
		for _, s := range stored.InboxSplits {
			splits = append(splits, s.Split)
		}
	}
	var overrides []triage.Override
	if t.Overrides != nil {
		for _, o := range t.Overrides {
			overrides = append(overrides, triage.Override{Address: o.Address, Target: o.Target, UpdatedAt: timeFromSeconds(o.UpdatedAt)})
		}
	} else {
		for _, o := range stored.SenderSplitOverrides {
			overrides = append(overrides, triage.Override{Address: o.Address, Target: o.Target, UpdatedAt: timeFromSeconds(o.UpdatedAt)})
		}
	}
	record := triage.NotificationRecord(policies, splits, overrides, t.SmartInboxEnabled)
	result := &api.NotificationFilterRecordResult{Accounts: make([]api.NotificationFilterAccount, 0, len(record.Accounts))}
	for address, account := range record.Accounts {
		result.Accounts = append(result.Accounts, api.NotificationFilterAccount{
			Address: address, Policy: api.NotificationFilterAccountPolicy(account.Policy),
			ClaimingCategories: sortedSet(account.ClaimingCategories),
			PinnedImportant:    sortedSet(account.PinnedImportant), PinnedElsewhere: sortedSet(account.PinnedElsewhere),
		})
	}
	sort.Slice(result.Accounts, func(i, j int) bool { return result.Accounts[i].Address < result.Accounts[j].Address })
	return result
}

func sortedSet(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for value := range set {
		out = append(out, value)
	}
	slices.Sort(out)
	return out
}
