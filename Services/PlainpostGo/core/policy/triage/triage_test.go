package triage

import (
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/notifyfilter"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
)

// The behaviour the vectors leave out: random factory IDs and timestamps, the record's sender limit, and refusals of
// malformed input Swift's types can't express.

var ruleIDPattern = regexp.MustCompile(`^rule_[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func TestFactoryRulesAreValidMailRuleRecords(t *testing.T) {
	now := time.Date(2026, 11, 10, 9, 30, 15, 750_000_000, time.FixedZone("CET", 3600))
	made := []rules.Rule{
		MakeMuteRule(MuteTarget{Kind: MuteThread, RootMessageID: "<Root@X.com>", Subject: "Plans", AccountID: "acc-work"}, now),
		MakeMuteRule(MuteTarget{Kind: MuteSender, Address: "Anna <Anna@X.com>"}, now),
		MakeBlockRule(BlockTarget{Kind: BlockSender, Value: "Bob@X.com"}, rules.Scope{Type: "allAccounts"}, now),
		MakeBlockRule(BlockTarget{Kind: BlockDomain, Value: "@X.com"}, rules.Scope{Type: "account", AccountID: "acc-work"}, now),
	}
	ids := map[string]bool{}
	for _, rule := range made {
		if !ruleIDPattern.MatchString(rule.ID) {
			t.Errorf("rule id %q isn't rule_ + a lowercase UUID", rule.ID)
		}
		if ids[rule.ID] || rule.Conditions[0].ID == "" {
			t.Errorf("rule %q: ids must be fresh and every condition needs one", rule.ID)
		}
		ids[rule.ID] = true
		if rule.CreatedAt != "2026-11-10T08:30:15Z" || rule.UpdatedAt != rule.CreatedAt {
			t.Errorf("rule %q stamped %s/%s, want whole seconds in UTC", rule.ID, rule.CreatedAt, rule.UpdatedAt)
		}
		validated, err := rules.Validate(rule)
		if err != nil {
			t.Fatalf("rule %q: %v", rule.ID, err)
		}
		if validated.Conditions[0].Value != rule.Conditions[0].Value {
			t.Errorf("rule %q: validation changed the value %q to %q", rule.ID, rule.Conditions[0].Value, validated.Conditions[0].Value)
		}
		if IsMuteRule(rule) == IsBlockRule(rule) {
			t.Errorf("rule %q is a mute (%v) and a block (%v)", rule.ID, IsMuteRule(rule), IsBlockRule(rule))
		}
	}
}

func TestNotificationRecordKeepsTheNewestPinsUpToTheLimit(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var overrides []Override
	for i := range SenderLimit + 5 {
		overrides = append(overrides, Override{
			Address: fmt.Sprintf("s%05d@x.test", i), Target: ImportantID, UpdatedAt: base.Add(time.Duration(i) * time.Minute),
		})
	}
	record := NotificationRecord([]AccountPolicy{{Address: "me@x.test", Policy: notifyfilter.PolicyImportant}}, nil, overrides, true)
	pinned := record.Accounts["me@x.test"].PinnedImportant
	if len(pinned) != SenderLimit {
		t.Fatalf("%d pins, want %d", len(pinned), SenderLimit)
	}
	for i := range 5 {
		if _, ok := pinned[fmt.Sprintf("s%05d@x.test", i)]; ok {
			t.Errorf("the oldest pin s%05d was kept", i)
		}
	}
	if _, ok := pinned[fmt.Sprintf("s%05d@x.test", SenderLimit+4)]; !ok {
		t.Error("the newest pin was dropped")
	}
}

func TestNotificationRecordReadsAnUnknownPolicyAsImportant(t *testing.T) {
	record := NotificationRecord([]AccountPolicy{{Address: "Me@X.test", Policy: "loud"}}, nil, nil, true)
	if got := record.Accounts["me@x.test"].Policy; got != notifyfilter.PolicyImportant {
		t.Errorf("policy %q, want important", got)
	}
}

func TestValidateSplitRefusesMalformedInput(t *testing.T) {
	for name, split := range map[string]Split{
		"unknown source": {ID: "a", Title: "A", Source: Source{Kind: "smart"}},
		"unknown field":  {ID: "a", Title: "A", Source: Source{Kind: SourceFilter, Criteria: []Criterion{{Field: "body", Value: "x"}}}},
	} {
		if _, err := ValidateSplit(split, nil); err == nil || !IsValidationError(err) {
			t.Errorf("%s: %v, want a validation error", name, err)
		}
	}
	if _, err := ValidateSplit(Split{ID: "q", Title: "Q", Source: Source{Kind: SourceFilter, Criteria: []Criterion{{Field: FieldQuery, Value: "from:a"}}}}, nil); err == nil {
		t.Error("a query criterion without a query check must be refused")
	}
	split, err := ValidateSplit(Split{ID: "q", Title: "Q", Source: Source{Kind: SourceFilter, Criteria: []Criterion{{Field: FieldQuery, Value: " from:a "}}}},
		func(query string) bool { return query == "from:a" })
	if err != nil || split.Source.Criteria[0].Value != "from:a" {
		t.Errorf("query criterion: %+v, %v", split, err)
	}
}

func TestMuteIndexComparesCanonically(t *testing.T) {
	rule := MakeMuteRule(MuteTarget{Kind: MuteSender, Address: "josé@x.test"}, time.Unix(0, 0))
	index := NewMuteIndex([]rules.Rule{rule})
	if _, ok := index.SenderRule("josé@x.test"); !ok {
		t.Error("a precomposed é must find the mute of a decomposed one, as Swift's String does")
	}
}

func TestBlockIndexIgnoresAnAddressWithoutDomain(t *testing.T) {
	index := NewBlockIndex([]rules.Rule{MakeBlockRule(BlockTarget{Kind: BlockDomain, Value: "x.com"}, rules.Scope{Type: "allAccounts"}, time.Unix(0, 0))})
	for _, sender := range []string{"amy@", "@", "x.com"} {
		if rule, ok := index.RuleMatching(sender, "acc"); ok {
			t.Errorf("%q matched %q", sender, rule.ID)
		}
	}
}

// TestUnreadableSplitsAreAbsent: a split naming a filter field, category or source kind this build doesn't know is
// left out of the plan, so a pin to it is no pin (P5-T2a; the vectors cover categories and kinds).
func TestUnreadableSplitsAreAbsent(t *testing.T) {
	readable := Split{ID: "news", Title: "News", Source: Source{Kind: SourceCategory, Categories: []string{"newsletter"}}, Position: 2}
	unreadable := []Split{
		{ID: "f", Title: "F", Source: Source{Kind: SourceFilter, Criteria: []Criterion{{Field: "attachmentType", Value: "pdf"}}}, Position: 1},
		{ID: "c", Title: "C", Source: Source{Kind: SourceCategory, Categories: []string{"newsletter", "shipment"}}, Position: 1},
		{ID: "k", Title: "K", Source: Source{Kind: "smartFolder"}, Position: 1},
	}
	for _, split := range unreadable {
		if Readable(split) {
			t.Fatalf("%s: readable", split.ID)
		}
		plan := NewPlan([]Split{split, readable}, []Override{{Address: "a@example.test", Target: split.ID}})
		if got := plan.Tabs(); len(got) != 2 || got[1] != "news" {
			t.Fatalf("%s: tabs %v", split.ID, got)
		}
		facts := ReferenceFacts("a@example.test", nil, "", "newsletter", nil, false, false, nil)
		if got := plan.Assignment(facts); got != "news" {
			t.Fatalf("%s: assignment %q, want news", split.ID, got)
		}
	}
	if !Readable(readable) || !Readable(Split{Source: Source{Kind: SourceFilter}}) || !Readable(Split{Source: Source{Kind: SourceLabel}}) {
		t.Fatal("a readable split reads as unreadable")
	}
}
