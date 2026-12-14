package rules

import (
	"slices"
	"strings"
)

// Message is what a rule can see of one incoming message: bare addresses, and the
// Message-ID headers a thread rule matches.
type Message struct {
	From         string
	To           []string
	CC           []string
	Subject      string
	RFCMessageID string   // the Message-ID header; "" when the message has none
	InReplyTo    []string // In-Reply-To message IDs
	References   []string // References message IDs
}

type Result struct {
	Actions        []Action // sorted
	MatchedRuleIDs []string // sorted
}

// Evaluate unions the actions of every matching rule, then applies D9: Move to
// Junk wins over Skip Inbox.
func Evaluate(message Message, accountID string, rules []Rule) Result {
	set := map[Action]bool{}
	matched := []string{}
	candidate := newCandidate(message)
	for _, rule := range rules {
		if !candidate.matches(accountID, rule) {
			continue
		}
		matched = append(matched, rule.ID)
		for _, action := range rule.Actions {
			set[action] = true
		}
	}
	if set[ActionMoveToJunk] {
		delete(set, ActionSkipInbox)
	}
	actions := make([]Action, 0, len(set))
	for action := range set {
		actions = append(actions, action)
	}
	slices.Sort(actions)
	slices.Sort(matched)
	return Result{Actions: actions, MatchedRuleIDs: matched}
}

func Matches(message Message, accountID string, rule Rule) bool {
	return newCandidate(message).matches(accountID, rule)
}

// candidate is one message under evaluation. Its subject is folded at most once,
// however many rules test it.
type candidate struct {
	message Message
	subject *foldedText
}

func newCandidate(message Message) *candidate { return &candidate{message: message} }

// ScopeIncludes reports whether rule's scope covers the account with stable ID accountID:
// every account, or the one it names (compared as Swift's String == does).
func ScopeIncludes(rule Rule, accountID string) bool {
	return rule.Scope.Type != "account" || equalCanonical(rule.Scope.AccountID, accountID)
}

func (c *candidate) matches(accountID string, rule Rule) bool {
	if !rule.IsEnabled || !ScopeIncludes(rule, accountID) {
		return false
	}
	for _, condition := range rule.Conditions {
		if !c.matchesCondition(condition) {
			return false
		}
	}
	return true
}

func (c *candidate) matchesCondition(condition Condition) bool {
	switch condition.Field {
	case "from":
		return matchesAddress(condition, c.message.From)
	case "recipients":
		for _, address := range slices.Concat(c.message.To, c.message.CC) {
			if matchesAddress(condition, address) {
				return true
			}
		}
		return false
	case "subject":
		if condition.Operator != "contains" {
			return false
		}
		if c.subject == nil {
			folded := foldText(c.message.Subject)
			c.subject = &folded
		}
		return c.subject.contains(condition.Value)
	case "thread":
		// The root itself, a reply naming it in In-Reply-To, or any message whose
		// References carry it (rules-v1 thread vectors).
		if condition.Operator != "threadIs" {
			return false
		}
		for _, id := range slices.Concat([]string{c.message.RFCMessageID}, c.message.InReplyTo, c.message.References) {
			if id != "" && equalCanonical(normalizedMessageID(id), condition.Value) {
				return true
			}
		}
		return false
	}
	return false
}

// normalizedMessageID is a Message-ID as thread rules compare it, as Swift's
// MailRule.normalizedMessageID: trimmed, without its angle brackets (every enclosing
// pair, by scalar, so a mark after "<" stays with the ID), lowercased ("<Root@X.com>"
// and "<<root@x.com>>" are "root@x.com"). Normalizing it again changes nothing, so a
// record's value reads the same after a round trip. Thread values compare
// canonically, as Swift's String == does.
func normalizedMessageID(value string) string {
	id := trim(value)
	for len(id) >= 2 && strings.HasPrefix(id, "<") && strings.HasSuffix(id, ">") {
		id = trim(id[1 : len(id)-1])
	}
	return swiftLower(id)
}

func matchesAddress(condition Condition, address string) bool {
	candidate := swiftLower(trim(address))
	switch condition.Operator {
	case "emailIs":
		return equalCanonical(candidate, condition.Value)
	case "domainIs":
		at := strings.LastIndex(candidate, "@")
		if at < 0 || at == len(candidate)-1 {
			return false
		}
		domain := candidate[at+1:]
		return equalCanonical(domain, condition.Value) || hasSuffixCanonical(domain, "."+condition.Value)
	}
	return false
}
