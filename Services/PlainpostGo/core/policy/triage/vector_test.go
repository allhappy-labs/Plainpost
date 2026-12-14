package triage

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/notifyfilter"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go readers of Protocol/smart-inbox-rules-v1's triage files, captured from Swift
// (Tests/PlainpostCoreTests/SmartInboxRulesVectorTests.swift reads the same files through the Swift types). Each case's
// result is built in the family's neutral JSON and compared with its expect. category-v1.json is notifyfilter's.

const family = "smart-inbox-rules-v1"

var epoch = time.Unix(0, 0).UTC()

func run(t *testing.T, file string, answer func(t *testing.T, c contracttest.Case) any) {
	t.Helper()
	result := contracttest.Run(t, family, file, func(t *testing.T, c contracttest.Case) {
		got := answer(t, c)
		if t.Skipped() || t.Failed() {
			return
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		var actual, expect any
		if err := json.Unmarshal(raw, &actual); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(c.Expect, &expect); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(actual, expect) {
			t.Errorf("[%s] got %s, want %s", c.ID, raw, c.Expect)
		}
	})
	if result.Ran == 0 {
		t.Fatalf("no %s cases ran", file)
	}
	if result.Skipped != 0 {
		t.Errorf("%s: %d case(s) pending on Go %v; triage meets them all", file, result.Skipped, result.PendingIDs)
	}
}

type vectorSplit struct {
	ID                  string  `json:"id"`
	Title               string  `json:"title"`
	Source              Source  `json:"source"`
	Position            float64 `json:"position"`
	AlsoShowInImportant bool    `json:"alsoShowInImportant"`
}

func (split vectorSplit) split() Split {
	return Split{
		ID: split.ID, Title: split.Title, Source: split.Source, Position: split.Position,
		AlsoShowInImportant: split.AlsoShowInImportant,
	}
}

func splitsOf(list []vectorSplit) []Split {
	splits := make([]Split, 0, len(list))
	for _, split := range list {
		splits = append(splits, split.split())
	}
	return splits
}

// sourceJSON is a source as the vectors write it: only its kind's members.
func sourceJSON(source Source) map[string]any {
	switch source.Kind {
	case SourceCategory:
		categories := slices.Clone(source.Categories)
		slices.Sort(categories)
		return map[string]any{"kind": source.Kind, "categories": slices.Compact(categories)}
	case SourceLabel:
		return map[string]any{"kind": source.Kind, "labelID": source.LabelID}
	}
	criteria := make([]any, 0, len(source.Criteria))
	for _, criterion := range source.Criteria {
		criteria = append(criteria, map[string]any{"field": criterion.Field, "value": criterion.Value})
	}
	return map[string]any{"kind": source.Kind, "criteria": criteria}
}

// TestVectorSmartInboxSplitValidation reads split-validation-v1.json: ValidateSplit.
func TestVectorSmartInboxSplitValidation(t *testing.T) {
	type input struct {
		ID     string `json:"id"`
		Title  string `json:"title"`
		Source Source `json:"source"`
	}
	run(t, "split-validation-v1.json", func(t *testing.T, c contracttest.Case) any {
		var in input
		c.DecodeInput(t, &in)
		split, err := ValidateSplit(Split{ID: in.ID, Title: in.Title, Source: in.Source}, vectorQueryCheck(t))
		if err != nil {
			validation, ok := err.(*ValidationError)
			if !ok {
				t.Fatalf("[%s] %v", c.ID, err)
			}
			body := map[string]any{"code": validation.Code}
			if validation.Field != "" {
				body["field"] = validation.Field
			}
			return map[string]any{"error": body}
		}
		return map[string]any{"split": map[string]any{"id": split.ID, "title": split.Title, "source": sourceJSON(split.Source)}}
	})
}

// TestVectorSmartInboxSplitAssignment reads split-assignment-v1.json: Plan with ReferenceFacts.
func TestVectorSmartInboxSplitAssignment(t *testing.T) {
	type message struct {
		Sender           string   `json:"sender"`
		To               []string `json:"to"`
		CC               []string `json:"cc"`
		Subject          string   `json:"subject"`
		Category         string   `json:"category"`
		LabelIDs         []string `json:"labelIDs"`
		WrittenIn        bool     `json:"writtenIn"`
		ReturnedReminder bool     `json:"returnedReminder"`
	}
	type input struct {
		Splits    []vectorSplit `json:"splits"`
		Overrides []struct {
			Address string `json:"address"`
			Target  string `json:"target"`
		} `json:"overrides"`
		Message message `json:"message"`
	}
	run(t, "split-assignment-v1.json", func(t *testing.T, c contracttest.Case) any {
		var in input
		c.DecodeInput(t, &in)
		var overrides []Override
		for _, override := range in.Overrides {
			overrides = append(overrides, Override{Address: override.Address, Target: override.Target, UpdatedAt: epoch})
		}
		plan := NewPlan(splitsOf(in.Splits), overrides)
		m := in.Message
		facts := ReferenceFacts(m.Sender, slices.Concat(m.To, m.CC), m.Subject, KnownCategory(m.Category), m.LabelIDs,
			m.WrittenIn, m.ReturnedReminder, nil)
		assignment := plan.Assignment(facts)
		return map[string]any{
			"tabs": plan.Tabs(), "assignment": assignment, "shownInImportant": plan.ImportantTabIncludes(assignment),
		}
	})
}

type vectorScope struct {
	Kind      string `json:"kind"`
	AccountID string `json:"accountID,omitempty"`
}

func (scope vectorScope) scope() rules.Scope {
	return rules.Scope{Type: scope.Kind, AccountID: scope.AccountID}
}

type vectorRule struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	IsEnabled  bool        `json:"isEnabled"`
	Scope      vectorScope `json:"scope"`
	Conditions []struct {
		Field    string `json:"field"`
		Operator string `json:"operator"`
		Value    string `json:"value"`
	} `json:"conditions"`
	Actions  []rules.Action `json:"actions"`
	LabelIDs []string       `json:"labelIDs"`
}

// rule builds the rule as Swift's reader does, with MailRule's memberwise init: nothing is validated, but
// MailRuleCondition trims each value.
func (rule vectorRule) rule() rules.Rule {
	built := rules.Rule{
		Kind: rules.RecordKind, ID: rule.ID, Name: rule.Name, IsEnabled: rule.IsEnabled, Scope: rule.Scope.scope(),
		Actions: rule.Actions, LabelIDs: rule.LabelIDs,
	}
	for _, condition := range rule.Conditions {
		built.Conditions = append(built.Conditions, rules.Condition{Field: condition.Field, Operator: condition.Operator, Value: trim(condition.Value)})
	}
	return built
}

func rulesOf(list []vectorRule) []rules.Rule {
	built := make([]rules.Rule, 0, len(list))
	for _, rule := range list {
		built = append(built, rule.rule())
	}
	return built
}

// ruleJSON is a rule as the vectors write it: no id (the factories' are random) and no timestamps.
func ruleJSON(rule rules.Rule) map[string]any {
	scope := map[string]any{"kind": rule.Scope.Type}
	if rule.Scope.Type == "account" {
		scope["accountID"] = rule.Scope.AccountID
	}
	conditions := []any{}
	for _, condition := range rule.Conditions {
		conditions = append(conditions, map[string]any{"field": condition.Field, "operator": condition.Operator, "value": condition.Value})
	}
	actions := slices.Clone(rule.Actions)
	slices.Sort(actions)
	return map[string]any{
		"name": rule.Name, "isEnabled": rule.IsEnabled, "scope": scope, "conditions": conditions,
		"actions": slices.Compact(actions), "labelIDs": append([]string{}, rule.LabelIDs...),
	}
}

func ruleIDs(list []rules.Rule) []string {
	ids := []string{}
	for _, rule := range list {
		ids = append(ids, rule.ID)
	}
	return ids
}

func ruleID(rule rules.Rule, ok bool) any {
	if !ok {
		return nil
	}
	return rule.ID
}

type rulesInput struct {
	Op     string `json:"op"`
	Target *struct {
		Kind          string `json:"kind"`
		RootMessageID string `json:"rootMessageID"`
		Subject       string `json:"subject"`
		AccountID     string `json:"accountID"`
		Address       string `json:"address"`
		Value         string `json:"value"`
	} `json:"target"`
	Scope         *vectorScope `json:"scope"`
	Rule          *vectorRule  `json:"rule"`
	Rules         []vectorRule `json:"rules"`
	Messages      []MessageIDs `json:"messages"`
	AccountID     string       `json:"accountID"`
	Address       string       `json:"address"`
	Sender        string       `json:"sender"`
	RuleID        string       `json:"ruleID"`
	RootMessageID string       `json:"rootMessageID"`
}

// TestVectorSmartInboxMute reads mute-v1.json: MakeMuteRule, MuteTargetOf, MuteRootMessageID and MuteIndex.
func TestVectorSmartInboxMute(t *testing.T) {
	run(t, "mute-v1.json", func(t *testing.T, c contracttest.Case) any {
		var in rulesInput
		c.DecodeInput(t, &in)
		switch in.Op {
		case "rule":
			target := in.Target
			return map[string]any{"rule": ruleJSON(MakeMuteRule(MuteTarget{
				Kind: MuteTargetKind(target.Kind), RootMessageID: target.RootMessageID, Subject: target.Subject,
				AccountID: target.AccountID, Address: target.Address,
			}, epoch))}
		case "target":
			target, ok := MuteTargetOf(in.Rule.rule())
			if !ok {
				return map[string]any{"target": nil}
			}
			if target.Kind == MuteThread {
				return map[string]any{"target": map[string]any{
					"kind": "thread", "rootMessageID": target.RootMessageID, "subject": target.Subject, "accountID": target.AccountID,
				}}
			}
			return map[string]any{"target": map[string]any{"kind": "sender", "address": target.Address}}
		case "root":
			root, ok := MuteRootMessageID(in.Messages)
			if !ok {
				return map[string]any{"rootMessageID": nil}
			}
			return map[string]any{"rootMessageID": root}
		case "index":
			return map[string]any{"ruleIDs": ruleIDs(NewMuteIndex(rulesOf(in.Rules)).Rules())}
		case "threadRule":
			return map[string]any{"ruleID": ruleID(NewMuteIndex(rulesOf(in.Rules)).ThreadRuleMatching(in.Messages, in.AccountID))}
		case "rootRule":
			return map[string]any{"ruleID": ruleID(NewMuteIndex(rulesOf(in.Rules)).ThreadRule(in.RootMessageID, in.AccountID))}
		case "senderRule":
			return map[string]any{"ruleID": ruleID(NewMuteIndex(rulesOf(in.Rules)).SenderRule(in.Address))}
		}
		t.Fatalf("[%s] unknown op %q", c.ID, in.Op)
		return nil
	})
}

// TestVectorSmartInboxBlock reads block-v1.json: MakeBlockRule, IsBlockRule, SameBlockRuleIDs and BlockIndex.
func TestVectorSmartInboxBlock(t *testing.T) {
	run(t, "block-v1.json", func(t *testing.T, c contracttest.Case) any {
		var in rulesInput
		c.DecodeInput(t, &in)
		switch in.Op {
		case "rule":
			target := BlockTarget{Kind: BlockTargetKind(in.Target.Kind), Value: in.Target.Value}
			return map[string]any{"rule": ruleJSON(MakeBlockRule(target, in.Scope.scope(), epoch))}
		case "isBlockRule":
			return map[string]any{"isBlockRule": IsBlockRule(in.Rule.rule())}
		case "sameRules":
			return map[string]any{"ruleIDs": SameBlockRuleIDs(in.RuleID, rulesOf(in.Rules))}
		case "match":
			return map[string]any{"ruleID": ruleID(NewBlockIndex(rulesOf(in.Rules)).RuleMatching(in.Sender, in.AccountID))}
		}
		t.Fatalf("[%s] unknown op %q", c.ID, in.Op)
		return nil
	})
}

// TestVectorSmartInboxNotificationRecord reads notification-record-v1.json: NotificationRecord.
func TestVectorSmartInboxNotificationRecord(t *testing.T) {
	type input struct {
		Policies  []AccountPolicy `json:"policies"`
		Splits    []vectorSplit   `json:"splits"`
		Overrides []struct {
			Address   string    `json:"address"`
			Target    string    `json:"target"`
			UpdatedAt time.Time `json:"updatedAt"`
		} `json:"overrides"`
		SmartInboxEnabled bool `json:"smartInboxEnabled"`
	}
	run(t, "notification-record-v1.json", func(t *testing.T, c contracttest.Case) any {
		var in input
		c.DecodeInput(t, &in)
		var overrides []Override
		for _, override := range in.Overrides {
			overrides = append(overrides, Override{Address: override.Address, Target: override.Target, UpdatedAt: override.UpdatedAt})
		}
		return recordJSON(NotificationRecord(in.Policies, splitsOf(in.Splits), overrides, in.SmartInboxEnabled))
	})
}

// recordJSON is a record as the vectors write it, NotificationMailFilterRecord's JSON with each set sorted.
func recordJSON(record notifyfilter.Record) map[string]any {
	accounts := map[string]any{}
	for address, account := range record.Accounts {
		accounts[address] = map[string]any{
			"policy":             account.Policy,
			"claimingCategories": sortedSet(account.ClaimingCategories),
			"pinnedImportant":    sortedSet(account.PinnedImportant),
			"pinnedElsewhere":    sortedSet(account.PinnedElsewhere),
		}
	}
	return map[string]any{"accounts": accounts}
}

func sortedSet(set map[string]struct{}) []string {
	values := []string{}
	for value := range set {
		values = append(values, value)
	}
	slices.Sort(values)
	return values
}
