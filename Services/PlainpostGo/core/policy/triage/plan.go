package triage

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"
)

// Override is SenderSplitOverride: a sender pinned to Important (Target ImportantID) or to one split, in every
// account. Address is compared as NormalizedAddress. UpdatedAt orders the notification record's pins (newest first).
type Override struct {
	Address   string    `json:"address"`
	Target    string    `json:"target"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// RuleKind is the kind of one step of a Plan.
type RuleKind string

const (
	RuleReturnedReminder RuleKind = "returnedReminder"
	RuleSender           RuleKind = "sender"
	RuleWrittenIn        RuleKind = "writtenIn"
	RuleSplit            RuleKind = "split"
)

// Rule is InboxSplitRule: a returned reminder (→ Important), a sender override (Address → Target), "written in"
// (→ Important), or a split.
type Rule struct {
	Kind    RuleKind
	Address string
	Target  string
	Split   Split
}

// Plan is InboxSplitPlan, the precedence of split membership: a returned reminder → Important, sender overrides,
// then "written in" → Important, then the first matching split in order, else Important. The store's split SQL must
// agree with it (split-assignment-v1).
type Plan struct {
	// Splits sorted by (position, id), so equal positions order the same on every device.
	Splits []Split
	// Rules: the returned reminder, the overrides to live targets sorted by address, written-in, then the splits.
	Rules []Rule
}

// NewPlan orders the splits and builds the rules. A split this build can't read (Readable) is left out, and an
// override to a split that isn't in the plan is no override.
func NewPlan(splits []Split, overrides []Override) Plan {
	ordered := make([]Split, 0, len(splits))
	for _, split := range splits {
		if Readable(split) {
			ordered = append(ordered, split)
		}
	}
	slices.SortStableFunc(ordered, compareSplits)
	live := map[string]bool{}
	for _, split := range ordered {
		live[split.ID] = true
	}
	var pins []Rule
	for _, override := range overrides {
		if override.Target == ImportantID || live[override.Target] {
			pins = append(pins, Rule{Kind: RuleSender, Address: NormalizedAddress(override.Address), Target: override.Target})
		}
	}
	slices.SortStableFunc(pins, func(a, b Rule) int { return strings.Compare(a.Address, b.Address) })
	rules := make([]Rule, 0, len(pins)+len(ordered)+2)
	rules = append(rules, Rule{Kind: RuleReturnedReminder})
	rules = append(rules, pins...)
	rules = append(rules, Rule{Kind: RuleWrittenIn})
	for _, split := range ordered {
		rules = append(rules, Rule{Kind: RuleSplit, Split: split})
	}
	return Plan{Splits: ordered, Rules: rules}
}

// compareSplits is InboxSplitPlan.order: position, then id.
func compareSplits(a, b Split) int {
	if a.Position != b.Position {
		return cmp.Compare(a.Position, b.Position)
	}
	return strings.Compare(a.ID, b.ID)
}

// Tabs are Important, then each split's ID in order.
func (plan Plan) Tabs() []string {
	tabs := make([]string, 0, len(plan.Splits)+1)
	tabs = append(tabs, ImportantID)
	for _, split := range plan.Splits {
		tabs = append(tabs, split.ID)
	}
	return tabs
}

// MessageFacts is InboxSplitMessageFacts, what the plan needs to know about one Inbox message. WrittenIn is true
// when the account's own address sent a live message in its thread; ReturnedReminder when a reminder on its
// conversation came back and hasn't been seen. MatchesCriterion answers a filter criterion (ReferenceFacts gives the
// reference matching).
type MessageFacts struct {
	Sender           string
	Category         string
	LabelIDs         map[string]bool
	WrittenIn        bool
	ReturnedReminder bool
	MatchesCriterion func(Criterion) bool
}

// Assignment is the tab the message is in: Important or a split's ID.
func (plan Plan) Assignment(facts MessageFacts) string {
	sender := NormalizedAddress(facts.Sender)
	for _, rule := range plan.Rules {
		switch rule.Kind {
		case RuleReturnedReminder:
			if facts.ReturnedReminder {
				return ImportantID
			}
		case RuleSender:
			if same(rule.Address, sender) {
				return rule.Target
			}
		case RuleWrittenIn:
			if facts.WrittenIn {
				return ImportantID
			}
		case RuleSplit:
			if splitMatches(rule.Split, facts) {
				return rule.Split.ID
			}
		}
	}
	return ImportantID
}

// ImportantTabIncludes reports whether the Important tab lists mail assigned to assignment.
func (plan Plan) ImportantTabIncludes(assignment string) bool {
	if assignment == ImportantID {
		return true
	}
	return slices.ContainsFunc(plan.Splits, func(split Split) bool {
		return split.ID == assignment && split.AlsoShowInImportant
	})
}

func splitMatches(split Split, facts MessageFacts) bool {
	switch split.Source.Kind {
	case SourceCategory:
		return split.Source.hasCategory(facts.Category)
	case SourceLabel:
		return facts.LabelIDs[split.Source.LabelID]
	case SourceFilter:
		// An empty filter (only possible from an unvalidated record) matches nothing.
		if len(split.Source.Criteria) == 0 || facts.MatchesCriterion == nil {
			return false
		}
		for _, criterion := range split.Source.Criteria {
			if !facts.MatchesCriterion(criterion) {
				return false
			}
		}
		return true
	}
	return false
}

// ReferenceFacts is the facts whose filter criteria match as the store compiles them, the reference its split SQL is
// held to (and split-assignment-v1's):
//   - sender: NormalizedAddress(sender) equals the criterion's normalised address;
//   - domain: the normalised sender ends in "@" + the domain, so x.com doesn't catch a@mail.x.com;
//   - recipient: one To or Cc address equals it, ignoring case;
//   - subjectContains: the subject contains it literally, ignoring case;
//   - label: labelIDs holds it;
//   - query: matchesQuery, since the search index answers it (nil matches nothing).
//
// The store folds case in ASCII only (SQLite lower and LIKE); this folds all of Unicode, as Swift does.
func ReferenceFacts(sender string, recipients []string, subject, category string, labelIDs []string, writtenIn,
	returnedReminder bool, matchesQuery func(string) bool) MessageFacts {
	normalizedSender := NormalizedAddress(sender)
	recipientSet := map[string]bool{}
	for _, recipient := range recipients {
		recipientSet[norm.NFC.String(lowercased(recipient))] = true
	}
	lowerSubject := norm.NFC.String(lowercased(subject))
	labels := map[string]bool{}
	for _, id := range labelIDs {
		labels[id] = true
	}
	return MessageFacts{
		Sender: sender, Category: category, LabelIDs: labels, WrittenIn: writtenIn, ReturnedReminder: returnedReminder,
		MatchesCriterion: func(criterion Criterion) bool {
			switch criterion.Field {
			case FieldSender:
				return same(normalizedSender, NormalizedAddress(criterion.Value))
			case FieldDomain:
				return hasSuffix(normalizedSender, "@"+lowercased(criterion.Value))
			case FieldRecipient:
				return recipientSet[norm.NFC.String(lowercased(criterion.Value))]
			case FieldSubjectContains:
				return criterion.Value == "" || strings.Contains(lowerSubject, norm.NFC.String(lowercased(criterion.Value)))
			case FieldLabel:
				return labels[criterion.Value]
			case FieldQuery:
				return matchesQuery != nil && matchesQuery(criterion.Value)
			}
			return false
		},
	}
}

// Categories are SmartCategory's raw values. A category this build doesn't know reads as CategoryUnknown
// (KnownCategory), as the store reads one.
var Categories = []string{
	"personal", "notification", "newsletter", "receipt", "security", "finance", "travel", "support", "social", "system",
	"invitation", "invitation_response", "unknown",
}

// CategoryUnknown is the category of mail the rules can't place.
const CategoryUnknown = "unknown"

// KnownCategory is raw if it's a SmartCategory, else CategoryUnknown.
func KnownCategory(raw string) string {
	if slices.Contains(Categories, raw) {
		return raw
	}
	return CategoryUnknown
}
