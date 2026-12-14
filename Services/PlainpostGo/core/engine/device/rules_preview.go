package device

import (
	"context"
	"slices"
	"sort"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// RuleMatch is one message a rule would act on now, with the actions still to do there.
type RuleMatch struct {
	MessageID, AccountID, Subject, Sender string
	Actions                               []rules.Action // sorted
	LabelIDs                              []string
}

// RuleCounts are one account's matches by action.
type RuleCounts struct {
	AccountID               string
	Archive, MarkRead, Junk int
}

// RulePreview is PreviewRule's answer.
type RulePreview struct {
	RuleID  string
	Matches []RuleMatch
	// Counts are per account with a match, by account ID.
	Counts []RuleCounts
	// NodeAccountIDs are the node-routed accounts counted (sorted): their matches go to their Node.
	NodeAccountIDs []string
}

// previewPage is how many candidates one read takes.
const previewPage = 1000

// PreviewRule is the mail rule would act on now (MailRuleProcessor.previewExisting, moved into the core with its
// routing, CR-9). It reads only db, so a reader core answers it. Each candidate's account is routed for existing
// mail (rules.Route): a device-routed account counts; a node-routed one only with nodeAccounts (Block's existing
// mail, which its Node moves: no labels, its Junk folder the Node's to find); a none-routed one never. A match keeps
// the actions still to do: Skip Inbox and Move to Junk only for mail in the Inbox that no rule already moved that
// way, Move to Junk on the device only where the account has one Junk folder, Mark as Read only for unread mail,
// Suppress Notification never; a match with nothing to do is left out.
func PreviewRule(ctx context.Context, db *sqlite.DB, rule rules.Rule, nodeAccounts bool) (RulePreview, error) {
	preview := RulePreview{RuleID: rule.ID, Matches: []RuleMatch{}, Counts: []RuleCounts{}, NodeAccountIDs: []string{}}
	var scoped *string
	if rule.Scope.Type == "account" {
		account := rule.Scope.AccountID
		scoped = &account
	}
	type eligible struct {
		candidate sqlite.RuleCandidate
		node      bool
	}
	routes := map[string]rules.Routing{}
	var matched []eligible
	var after *sqlite.RuleCandidateCursor
	for {
		page, err := db.RuleCandidates(ctx, scoped, after, previewPage)
		if err != nil {
			return RulePreview{}, err
		}
		for _, candidate := range page {
			routing, known := routes[candidate.AccountID]
			if !known {
				routing, _ = db.MailRuleRoute(ctx, candidate.AccountID, rules.PassExistingMail)
				routes[candidate.AccountID] = routing
			}
			node := routing.Route == rules.RouteNode
			if routing.Route != rules.RouteDevice && !(node && nodeAccounts) {
				continue
			}
			outcome := rules.Evaluate(summaryRuleMessage(candidate.Message), candidate.AccountID, []rules.Rule{rule})
			if !slices.Contains(outcome.MatchedRuleIDs, rule.ID) {
				continue
			}
			matched = append(matched, eligible{candidate: candidate, node: node})
		}
		if len(page) < previewPage {
			break
		}
		last := page[len(page)-1].Message
		sentAt := 0.0
		if last.SentAt != nil {
			sentAt = *last.SentAt
		}
		after = &sqlite.RuleCandidateCursor{SentAt: sentAt, ID: last.ID}
		if err := ctx.Err(); err != nil {
			return RulePreview{}, err
		}
	}
	if nodeAccounts {
		for account, routing := range routes {
			if routing.Route == rules.RouteNode {
				preview.NodeAccountIDs = append(preview.NodeAccountIDs, account)
			}
		}
		slices.Sort(preview.NodeAccountIDs)
	}
	moves := slices.ContainsFunc(rule.Actions, func(a rules.Action) bool { return a == rules.ActionSkipInbox || a == rules.ActionMoveToJunk })
	recorded := map[string]map[string]bool{}
	if moves && len(matched) > 0 {
		ids := make([]string, len(matched))
		for i, m := range matched {
			ids[i] = m.candidate.Message.ID
		}
		rows, err := db.RuleActions(ctx, ids)
		if err != nil {
			return RulePreview{}, err
		}
		for _, row := range rows {
			if recorded[row.MessageID] == nil {
				recorded[row.MessageID] = map[string]bool{}
			}
			recorded[row.MessageID][row.Action] = true
		}
	}
	junkFolder := map[string]bool{}
	counts := map[string]*RuleCounts{}
	actions := ruleActions(rule)
	for _, m := range matched {
		message, account := m.candidate.Message, m.candidate.AccountID
		todo := slices.Clone(actions)
		inInbox := func() (bool, error) {
			rows, err := db.Memberships(ctx, sqlite.MembershipQuery{Pick: sqlite.PickInbox, MessageID: message.ID, AccountID: account})
			return len(rows) > 0, err
		}
		if slices.Contains(todo, rules.ActionSkipInbox) {
			in, err := inInbox()
			if err != nil {
				return RulePreview{}, err
			}
			if !in || recorded[message.ID][string(rules.ActionSkipInbox)] {
				todo = remove(todo, rules.ActionSkipInbox)
			}
		}
		if slices.Contains(todo, rules.ActionMoveToJunk) {
			in, err := inInbox()
			if err != nil {
				return RulePreview{}, err
			}
			has, known := junkFolder[account]
			if !known && !m.node {
				cached, err := db.CachedMailboxes(ctx, account)
				if err != nil {
					return RulePreview{}, err
				}
				has = RolesFrom(cached).Junk != ""
				junkFolder[account] = has
			}
			// A Node account's Junk folder is the Node's to find.
			if !in || recorded[message.ID][string(rules.ActionMoveToJunk)] || (!m.node && !has) {
				todo = remove(todo, rules.ActionMoveToJunk)
			}
		}
		if message.IsSeen {
			todo = remove(todo, rules.ActionMarkAsRead)
		}
		// Plainpost labels are device-local: the Node applies none.
		labels := []string{}
		if !m.node {
			labels = append(labels, rule.LabelIDs...)
		}
		if len(todo) == 0 && len(labels) == 0 {
			continue
		}
		preview.Matches = append(preview.Matches, RuleMatch{MessageID: message.ID, AccountID: account, Subject: message.Subject,
			Sender: message.From, Actions: todo, LabelIDs: labels})
		c := counts[account]
		if c == nil {
			c = &RuleCounts{AccountID: account}
			counts[account] = c
		}
		if slices.Contains(todo, rules.ActionSkipInbox) {
			c.Archive++
		}
		if slices.Contains(todo, rules.ActionMarkAsRead) {
			c.MarkRead++
		}
		if slices.Contains(todo, rules.ActionMoveToJunk) {
			c.Junk++
		}
	}
	for _, c := range counts {
		preview.Counts = append(preview.Counts, *c)
	}
	sort.Slice(preview.Counts, func(i, j int) bool { return preview.Counts[i].AccountID < preview.Counts[j].AccountID })
	return preview, nil
}

// ruleActions are the rule's actions as one evaluation unions them (D9: Junk wins over Skip Inbox), sorted, without
// Suppress Notification (existing mail raises no alert).
func ruleActions(rule rules.Rule) []rules.Action {
	set := map[rules.Action]bool{}
	for _, action := range rule.Actions {
		set[action] = true
	}
	if set[rules.ActionMoveToJunk] {
		delete(set, rules.ActionSkipInbox)
	}
	delete(set, rules.ActionSuppressNotification)
	out := make([]rules.Action, 0, len(set))
	for action := range set {
		out = append(out, action)
	}
	slices.Sort(out)
	return out
}

func remove(actions []rules.Action, action rules.Action) []rules.Action {
	return slices.DeleteFunc(actions, func(a rules.Action) bool { return a == action })
}

// summaryRuleMessage is what a rule sees of a stored message (PlainpostCoreMailRuleEvaluator.message).
func summaryRuleMessage(m store.MessageSummary) rules.Message {
	message := rules.Message{From: m.From, To: m.To, CC: m.Cc, Subject: m.Subject, References: m.References}
	if m.RFCMessageID != nil {
		message.RFCMessageID = *m.RFCMessageID
	}
	if m.InReplyTo != nil && *m.InReplyTo != "" {
		message.InReplyTo = []string{*m.InReplyTo}
	}
	return message
}
