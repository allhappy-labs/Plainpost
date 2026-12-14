package ffi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// CR-9 (core-account-registry design §3, issue #30): the core says where each account's rules run (MailRuleRoutes,
// core/policy/rules Route) and previews a rule on existing mail with that routing (PreviewRuleOnExisting), so no shell
// branches on the account's mode. Both read only the store: a reader core answers them.
func init() {
	registerRead(readSpec{Kind: api.MailRuleRoutesKind, Has: func(r api.Request) bool { return r.MailRuleRoutes != nil },
		Uncancelled: always, // bounded by its 200 accounts, as FeatureAvailability
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			return mailRuleRoutes(ctx, db, *r.MailRuleRoutes)
		},
	})
	registerBounds("mailRuleRoutes", func(r api.Request, b *bounds) {
		m := r.MailRuleRoutes
		if m == nil {
			return
		}
		b.items("accountIDs", len(m.AccountIDs), api.MailRuleRoutesAccountIDsMinItems, api.MailRuleRoutesAccountIDsMaxItems)
		for _, id := range m.AccountIDs {
			b.text("accountIDs[]", id, api.MailRuleRoutesAccountIDsItemMinLength, api.MailRuleRoutesAccountIDsItemMaxLength)
		}
	})
	registerRead(readSpec{Kind: api.PreviewRuleOnExistingKind, Has: func(r api.Request) bool { return r.PreviewRuleOnExisting != nil },
		Validate: func(r api.Request) error {
			if _, err := ruleFromRecord(r.PreviewRuleOnExisting.Rule); err != nil {
				return invalidRead("the rule isn't a mail_rule.v1 record this version reads")
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			return previewRuleOnExisting(ctx, db, *r.PreviewRuleOnExisting)
		},
	})
}

func mailRuleRoutes(ctx context.Context, db *sqlite.DB, request api.MailRuleRoutes) (api.Result, error) {
	pass := rules.Pass(request.Pass)
	out := make([]api.MailRuleRoute, 0, len(request.AccountIDs))
	routings := make([]rules.Routing, 0, len(request.AccountIDs))
	for _, account := range request.AccountIDs {
		routing, source := db.MailRuleRoute(ctx, account, pass)
		routings = append(routings, routing)
		route := api.MailRuleRoute{AccountID: account, Route: api.MailRuleRouteKind(routing.Route)}
		if routing.Reason != "" {
			reason := api.FeatureReason(routing.Reason)
			route.Reason = &reason
		}
		if source.IsNodeBacked() && source.NodeID != nil && *source.NodeID != "" {
			node := *source.NodeID
			route.NodeID = &node
		}
		out = append(out, route)
	}
	if err := ctx.Err(); err != nil {
		return api.Result{}, err
	}
	// #82: the accounts' answer taken together, as Rules & Labels says it (a Node not read yet is connecting, never
	// "needs an update").
	located := rules.Locate(routings)
	location := &api.MailRuleLocation{Route: api.MailRuleLocationRoute(located.Route)}
	if located.Reason != "" {
		reason := api.FeatureReason(located.Reason)
		location.Reason = &reason
	}
	return api.Result{MailRuleRoutesResult: &api.MailRuleRoutesResult{Routes: out, Location: location}}, nil
}

func previewRuleOnExisting(ctx context.Context, db *sqlite.DB, request api.PreviewRuleOnExisting) (api.Result, error) {
	rule, err := ruleFromRecord(request.Rule)
	if err != nil {
		return api.Result{}, invalidRead("the rule isn't a mail_rule.v1 record this version reads")
	}
	preview, err := device.PreviewRule(ctx, db, rule, request.NodeAccounts)
	if err != nil {
		return api.Result{}, err
	}
	result := &api.PreviewRuleOnExistingResult{RuleID: preview.RuleID, Matches: make([]api.RuleExistingMatch, 0, len(preview.Matches)),
		Counts: make([]api.RuleExistingCounts, 0, len(preview.Counts)), NodeAccountIDs: preview.NodeAccountIDs}
	for _, m := range preview.Matches {
		actions := make([]api.MailRuleAction, 0, len(m.Actions))
		for _, action := range m.Actions {
			actions = append(actions, api.MailRuleAction(action))
		}
		result.Matches = append(result.Matches, api.RuleExistingMatch{MessageID: m.MessageID, AccountID: m.AccountID,
			Subject: m.Subject, Sender: m.Sender, Actions: actions, LabelIDs: nonNil(m.LabelIDs)})
	}
	for _, c := range preview.Counts {
		result.Counts = append(result.Counts, api.RuleExistingCounts{AccountID: c.AccountID, Archive: int64(c.Archive),
			MarkRead: int64(c.MarkRead), Junk: int64(c.Junk)})
	}
	return api.Result{PreviewRuleOnExistingResult: result}, nil
}
