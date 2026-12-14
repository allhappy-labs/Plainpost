package triage

import (
	"slices"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
)

// BlockTargetKind is what the message menu's Block entries block.
type BlockTargetKind string

const (
	BlockSender BlockTargetKind = "sender"
	BlockDomain BlockTargetKind = "domain"
)

// BlockTarget is one sender address or everyone at a domain.
type BlockTarget struct {
	Kind  BlockTargetKind `json:"kind"`
	Value string          `json:"value"`
}

// BlockActions are the actions a block rule has, exactly.
var BlockActions = []rules.Action{rules.ActionMoveToJunk, rules.ActionSuppressNotification}

// MakeBlockRule is BlockRuleFactory.rule(for:scope:now:): blocking is an ordinary mail rule, one From condition, Move
// to Junk and Suppress Notification, named "Blocked: <value>". Saving re-validates it, so an empty value is refused
// there, never here.
func MakeBlockRule(target BlockTarget, scope rules.Scope, now time.Time) rules.Rule {
	value := BlockValue(target)
	operator := "emailIs"
	if target.Kind == BlockDomain {
		operator = "domainIs"
	}
	return newRule(BlockNamePrefix+value, scope, rules.Condition{Field: "from", Operator: operator, Value: value},
		BlockActions, now)
}

// BlockValue is BlockRuleFactory.normalizedValue(of:): a sender is NormalizedAddress (as a sender mute stores it, so
// the rule's emailIs matches the sender's address); a domain is NormalizedDomain.
func BlockValue(target BlockTarget) string {
	if target.Kind == BlockDomain {
		return NormalizedDomain(target.Value)
	}
	return NormalizedAddress(target.Value)
}

// IsBlockRule is BlockRuleFactory.isBlockRule: a rule Block made, or one shaped exactly like it: enabled, a single From
// email or domain condition, exactly Move to Junk and Suppress Notification, and no labels. A richer rule is the
// user's own and is never offered for Unblock, which would delete it.
func IsBlockRule(rule rules.Rule) bool {
	if !rule.IsEnabled || !sameActions(rule.Actions, BlockActions) || len(rule.LabelIDs) != 0 || len(rule.Conditions) != 1 {
		return false
	}
	condition := rule.Conditions[0]
	return condition.Field == "from" && (condition.Operator == "emailIs" || condition.Operator == "domainIs")
}

// blockKey is BlockRuleFactory.duplicateKey(of:): what makes two block rules the same block, the From address or
// domain (normalised) and the scope. False for a rule that isn't a block rule.
func blockKey(rule rules.Rule) (string, bool) {
	if !IsBlockRule(rule) {
		return "", false
	}
	condition := rule.Conditions[0]
	kind := BlockSender
	if condition.Operator == "domainIs" {
		kind = BlockDomain
	}
	value := BlockValue(BlockTarget{Kind: kind, Value: condition.Value})
	if value == "" {
		return "", false
	}
	scope := "*"
	if rule.Scope.Type == "account" {
		scope = "account:" + rule.Scope.AccountID
	}
	return key(condition.Operator + "\x00" + value + "\x00" + scope), true
}

// SameBlockRuleIDs is BlockRuleFactory.sameBlockRuleIDs(as:in:): ruleID and every other block rule that blocks the
// same target in the same scope (two devices that blocked one sender before syncing), sorted. Just ruleID otherwise.
func SameBlockRuleIDs(ruleID string, ruleList []rules.Rule) []string {
	index := slices.IndexFunc(ruleList, func(rule rules.Rule) bool { return rule.ID == ruleID })
	if index < 0 {
		return []string{ruleID}
	}
	wanted, ok := blockKey(ruleList[index])
	if !ok {
		return []string{ruleID}
	}
	var ids []string
	for _, rule := range ruleList {
		if candidate, ok := blockKey(rule); ok && candidate == wanted {
			ids = append(ids, rule.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

type blockEntry struct {
	rule rules.Rule
}

// BlockIndex is BlockRuleIndex: the block rules of a rules list by address and by domain, so asking whether a sender
// is blocked costs a few map lookups however many rules exist. Matching is case-insensitive and follows the rule
// evaluator: a domain rule for x.com catches a@x.com and a@mail.x.com, never a@notx.com.
type BlockIndex struct {
	bySender map[string][]blockEntry
	byDomain map[string][]blockEntry
}

// NewBlockIndex indexes the blocks among ruleList.
func NewBlockIndex(ruleList []rules.Rule) BlockIndex {
	index := BlockIndex{bySender: map[string][]blockEntry{}, byDomain: map[string][]blockEntry{}}
	for _, rule := range ruleList {
		if !IsBlockRule(rule) {
			continue
		}
		condition := rule.Conditions[0]
		switch condition.Operator {
		case "emailIs":
			if value := key(BlockValue(BlockTarget{Kind: BlockSender, Value: condition.Value})); value != "" {
				index.bySender[value] = append(index.bySender[value], blockEntry{rule: rule})
			}
		case "domainIs":
			if value := key(BlockValue(BlockTarget{Kind: BlockDomain, Value: condition.Value})); value != "" {
				index.byDomain[value] = append(index.byDomain[value], blockEntry{rule: rule})
			}
		}
	}
	return index
}

// IsEmpty reports whether the index holds no block.
func (index BlockIndex) IsEmpty() bool { return len(index.bySender) == 0 && len(index.byDomain) == 0 }

// RuleMatching is the block rule catching sender in accountID: a sender rule before a domain rule, then the lowest
// rule ID, so the answer never depends on list order. A domain rule matches the sender's domain or any parent of it
// ("a.b.x.com" tries a.b.x.com, b.x.com, x.com, com); among those the lowest ID wins, whichever is more specific.
func (index BlockIndex) RuleMatching(sender, accountID string) (rules.Rule, bool) {
	if index.IsEmpty() {
		return rules.Rule{}, false
	}
	address := key(BlockValue(BlockTarget{Kind: BlockSender, Value: sender}))
	if address == "" {
		return rules.Rule{}, false
	}
	if entry, ok := lowestBlock(index.bySender[address], accountID); ok {
		return entry.rule, true
	}
	if len(index.byDomain) == 0 {
		return rules.Rule{}, false
	}
	clusters := characters(address)
	at := lastCharacter(clusters, "@")
	if at < 0 || at == len(clusters)-1 {
		return rules.Rule{}, false
	}
	suffix := clusters[at+1:]
	var best *blockEntry
	for {
		if candidate, ok := lowestBlock(index.byDomain[strings.Join(suffix, "")], accountID); ok {
			if best == nil || candidate.rule.ID < best.rule.ID {
				best = &candidate
			}
		}
		dot := firstCharacter(suffix, 0, ".")
		if dot < 0 {
			break
		}
		suffix = suffix[dot+1:]
	}
	if best == nil {
		return rules.Rule{}, false
	}
	return best.rule, true
}

func lowestBlock(entries []blockEntry, accountID string) (blockEntry, bool) {
	var lowest *blockEntry
	for i := range entries {
		if !rules.ScopeIncludes(entries[i].rule, accountID) {
			continue
		}
		if lowest == nil || entries[i].rule.ID < lowest.rule.ID {
			lowest = &entries[i]
		}
	}
	if lowest == nil {
		return blockEntry{}, false
	}
	return *lowest, true
}
