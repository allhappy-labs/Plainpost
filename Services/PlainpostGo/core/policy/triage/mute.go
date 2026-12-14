package triage

import (
	"slices"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"
)

// MuteTargetKind is what Mute mutes.
type MuteTargetKind string

const (
	MuteThread MuteTargetKind = "thread"
	MuteSender MuteTargetKind = "sender"
)

// MuteTarget is one conversation (Kind thread: its root's Message-ID, in the account it is in, with its subject for
// the rule's name) or every future message from one address (Kind sender).
type MuteTarget struct {
	Kind          MuteTargetKind `json:"kind"`
	RootMessageID string         `json:"rootMessageID,omitempty"`
	Subject       string         `json:"subject,omitempty"`
	AccountID     string         `json:"accountID,omitempty"`
	Address       string         `json:"address,omitempty"`
}

// Mute rule shape (MuteRuleFactory): muting is an ordinary mail rule, one thread or From condition, Skip Inbox and
// Suppress Notification, named "Muted: <subject>" or "Muted: <address>". Muted mail isn't marked read.
const (
	MuteNamePrefix  = "Muted: "
	noSubjectTitle  = "(No subject)"
	BlockNamePrefix = "Blocked: "
)

// MuteActions are the actions a mute rule has, exactly.
var MuteActions = []rules.Action{rules.ActionSkipInbox, rules.ActionSuppressNotification}

// MakeMuteRule is MuteRuleFactory.rule(for:now:): the thread's root in its account, or the sender's normalised
// address in every account. The rule ID is "rule_" + a lowercase UUID, as Swift makes it; now is written at whole
// seconds in UTC, as mail_rule.v1 stores it.
func MakeMuteRule(target MuteTarget, now time.Time) rules.Rule {
	var name, value string
	var scope rules.Scope
	var condition rules.Condition
	switch target.Kind {
	case MuteThread:
		title := trim(target.Subject)
		if title == "" {
			title = noSubjectTitle
		}
		name = MuteNamePrefix + title
		scope = rules.Scope{Type: "account", AccountID: target.AccountID}
		value = NormalizedMessageID(target.RootMessageID)
		condition = rules.Condition{Field: "thread", Operator: "threadIs", Value: value}
	default:
		value = NormalizedAddress(target.Address)
		name = MuteNamePrefix + value
		scope = rules.Scope{Type: "allAccounts"}
		condition = rules.Condition{Field: "from", Operator: "emailIs", Value: value}
	}
	return newRule(name, scope, condition, MuteActions, now)
}

func newRule(name string, scope rules.Scope, condition rules.Condition, actions []rules.Action, now time.Time) rules.Rule {
	condition.ID = strings.ToLower(uuid.NewString())
	stamp := now.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05Z")
	return rules.Rule{
		Kind: rules.RecordKind, ID: "rule_" + strings.ToLower(uuid.NewString()), Name: name, IsEnabled: true,
		Scope: scope, Conditions: []rules.Condition{condition}, Actions: slices.Clone(actions), LabelIDs: []string{},
		CreatedAt: stamp, UpdatedAt: stamp,
	}
}

// MessageIDs are the identity headers of one message of a conversation; nil is a header the message lacks.
type MessageIDs struct {
	RFCMessageID *string  `json:"rfcMessageID"`
	InReplyTo    *string  `json:"inReplyTo"`
	References   []string `json:"references"`
}

// MuteRootMessageID is MuteRuleFactory.rootMessageID(of:): the conversation's first message's Message-ID, else the
// first References entry of its newest message, normalised. False when neither gives one: such a conversation can't
// be muted. messages are oldest first.
func MuteRootMessageID(messages []MessageIDs) (string, bool) {
	if len(messages) == 0 {
		return "", false
	}
	candidates := []*string{messages[0].RFCMessageID}
	if references := messages[len(messages)-1].References; len(references) > 0 {
		candidates = append(candidates, &references[0])
	}
	for _, candidate := range candidates {
		if candidate == nil {
			continue
		}
		if id := NormalizedMessageID(*candidate); id != "" {
			return id, true
		}
	}
	return "", false
}

// MuteTargetOf is MailRule.muteTarget: what a rule Mute made, or one shaped exactly like it, mutes. The rule is
// enabled, has one condition with a value (the thread in one account, or a From address across all accounts),
// exactly Skip Inbox and Suppress Notification, and no labels. A richer rule is the user's own and is never offered
// for Unmute, which would delete it. A thread's subject is read back from the rule's name.
func MuteTargetOf(rule rules.Rule) (MuteTarget, bool) {
	if !rule.IsEnabled || !sameActions(rule.Actions, MuteActions) || len(rule.LabelIDs) != 0 || len(rule.Conditions) != 1 {
		return MuteTarget{}, false
	}
	// Swift's MailRuleCondition trims its value as it's made; a value that trims to nothing names nothing.
	condition := rule.Conditions[0]
	if trim(condition.Value) == "" {
		return MuteTarget{}, false
	}
	switch {
	case condition.Field == "thread" && condition.Operator == "threadIs" && rule.Scope.Type == "account":
		subject := rule.Name
		if hasPrefix(subject, MuteNamePrefix) {
			subject = strings.Join(characters(subject)[characterCount(MuteNamePrefix):], "")
		}
		return MuteTarget{
			Kind: MuteThread, RootMessageID: NormalizedMessageID(condition.Value), Subject: subject,
			AccountID: rule.Scope.AccountID,
		}, true
	case condition.Field == "from" && condition.Operator == "emailIs" && rule.Scope.Type == "allAccounts":
		return MuteTarget{Kind: MuteSender, Address: NormalizedAddress(condition.Value)}, true
	}
	return MuteTarget{}, false
}

// IsMuteRule is MailRule.isMuteRule.
func IsMuteRule(rule rules.Rule) bool {
	_, ok := MuteTargetOf(rule)
	return ok
}

// sameActions compares two action sets (Swift's Set ==).
func sameActions(actions, want []rules.Action) bool {
	for _, action := range actions {
		if !slices.Contains(want, action) {
			return false
		}
	}
	for _, action := range want {
		if !slices.Contains(actions, action) {
			return false
		}
	}
	return true
}

type threadKey struct{ accountID, root string }

// key is a map key that hashes as Swift's String does: canonical equivalents are one key.
func key(value string) string { return norm.NFC.String(value) }

// MuteIndex is MuteRuleIndex: the mute rules of a rules list by account and root Message-ID and by sender address,
// so asking whether a conversation or a sender is muted costs a map lookup. The lowest rule ID wins, so the answer
// never depends on list order.
type MuteIndex struct {
	// One conversation muted in two accounts (mail to both addresses) is two mutes, one per account.
	byThread map[threadKey]rules.Rule
	// The lowest-id mute of each root in any account, for lookups that name no account.
	byRoot   map[string]rules.Rule
	bySender map[string]rules.Rule
}

// NewMuteIndex indexes the mutes among ruleList.
func NewMuteIndex(ruleList []rules.Rule) MuteIndex {
	index := MuteIndex{byThread: map[threadKey]rules.Rule{}, byRoot: map[string]rules.Rule{}, bySender: map[string]rules.Rule{}}
	sorted := slices.Clone(ruleList)
	slices.SortStableFunc(sorted, func(a, b rules.Rule) int { return strings.Compare(a.ID, b.ID) })
	for _, rule := range sorted {
		target, ok := MuteTargetOf(rule)
		if !ok {
			continue
		}
		switch target.Kind {
		case MuteThread:
			thread := threadKey{accountID: key(target.AccountID), root: key(target.RootMessageID)}
			if _, taken := index.byThread[thread]; !taken {
				index.byThread[thread] = rule
			}
			if _, taken := index.byRoot[thread.root]; !taken {
				index.byRoot[thread.root] = rule
			}
		case MuteSender:
			if _, taken := index.bySender[key(target.Address)]; !taken {
				index.bySender[key(target.Address)] = rule
			}
		}
	}
	return index
}

// Rules are every indexed mute: threads, then senders, each by rule ID.
func (index MuteIndex) Rules() []rules.Rule {
	threads := sortedRules(index.byThread)
	senders := sortedRules(index.bySender)
	return append(threads, senders...)
}

func sortedRules[K comparable](byKey map[K]rules.Rule) []rules.Rule {
	list := make([]rules.Rule, 0, len(byKey))
	for _, rule := range byKey {
		list = append(list, rule)
	}
	slices.SortFunc(list, func(a, b rules.Rule) int { return strings.Compare(a.ID, b.ID) })
	return list
}

// ThreadRule is the mute of the conversation rooted at rootMessageID in accountID; with no account (""), the
// lowest-id one in any account.
func (index MuteIndex) ThreadRule(rootMessageID, accountID string) (rules.Rule, bool) {
	root := key(NormalizedMessageID(rootMessageID))
	if accountID == "" {
		rule, ok := index.byRoot[root]
		return rule, ok
	}
	rule, ok := index.byThread[threadKey{accountID: key(accountID), root: root}]
	return rule, ok
}

// ThreadRuleMatching is the thread mute a conversation falls under: the first of its messages (in order) carrying a
// muted root in its Message-ID, In-Reply-To or References, in accountID's mail when it is given.
func (index MuteIndex) ThreadRuleMatching(messages []MessageIDs, accountID string) (rules.Rule, bool) {
	for _, message := range messages {
		var ids []string
		if message.RFCMessageID != nil {
			ids = append(ids, *message.RFCMessageID)
		}
		if message.InReplyTo != nil {
			ids = append(ids, *message.InReplyTo)
		}
		ids = append(ids, message.References...)
		for _, id := range ids {
			if rule, ok := index.ThreadRule(id, accountID); ok {
				return rule, true
			}
		}
	}
	return rules.Rule{}, false
}

// SenderRule is the mute of address (compared as NormalizedAddress).
func (index MuteIndex) SenderRule(address string) (rules.Rule, bool) {
	rule, ok := index.bySender[key(NormalizedAddress(address))]
	return rule, ok
}
