//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The triage requests through the ABI (P5-T1): the Swift-captured split fixture
// (core/store/sqlite/testdata/query-fixture-split-expected.json) through Call, and the rule factories, whose rule IDs
// are random, so calls-triage.json can't pin them.

func TestSplitReadsMatchSwiftStoreThroughTheABI(t *testing.T) { splitReadsThroughTheABI(t, false) }

// TestSplitReadsFromStoredDefinitionsThroughTheABI (P6-u2): the fixture's splits, overrides and returns written with
// DefinitionWrite, and every request's context leaving them out, answer as Swift's inline context did.
func TestSplitReadsFromStoredDefinitionsThroughTheABI(t *testing.T) { splitReadsThroughTheABI(t, true) }

func splitReadsThroughTheABI(t *testing.T, stored bool) {
	text, err := os.ReadFile("../store/sqlite/testdata/query-fixture-split-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Context api.TriageContext `json:"context"`
		Cases   []struct {
			Name       string                `json:"name"`
			Op         string                `json:"op"`
			Legacy     bool                  `json:"legacy"`
			SplitID    string                `json:"splitID"`
			Accounts   fixtureFilter         `json:"accounts"`
			Query      string                `json:"query"`
			Limit      int64                 `json:"limit"`
			Path       string                `json:"path"`
			MessageIDs []string              `json:"messageIDs"`
			AccountIDs *[]string             `json:"accountIDs"`
			Overlay    api.SplitCountOverlay `json:"overlay"`
			Result     json.RawMessage       `json:"result"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(text, &fixture); err != nil {
		t.Fatal(err)
	}
	handle, _ := openCore(t, nil, Host{})
	seed, err := os.ReadFile("../store/sqlite/testdata/query-fixture-split-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := lookup(handle).sync.store.ExecAppScript(context.Background(), string(seed)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	triage := fixture.Context
	if stored {
		var ops []api.DefinitionOp
		for i, s := range triage.Splits {
			ops = append(ops, api.DefinitionOp{PutInboxSplit: &api.PutInboxSplit{Split: s, UpdatedAt: float64(1_700_000_000 + i)}})
		}
		for _, o := range triage.Overrides {
			ops = append(ops, api.DefinitionOp{SetSenderSplitOverride: &api.SetSenderSplitOverride{Address: o.Address, Target: o.Target,
				UpdatedAt: o.UpdatedAt}})
		}
		for i, r := range triage.Returns {
			ops = append(ops, api.DefinitionOp{PutReminderReturn: &api.PutReminderReturn{JobID: "job-" + string(rune('a'+i)),
				AccountID: r.AccountID, RfcMessageIDs: r.RfcMessageIDs, Subject: "S", Sender: "s", ReturnedAt: r.ReturnedAt}})
		}
		body, err := json.Marshal(api.Request{DefinitionWrite: &api.DefinitionWrite{Ops: ops}})
		if err != nil {
			t.Fatal(err)
		}
		written := readOK(t, handle, string(body)).DefinitionWriteResult
		if written == nil || len(written.Changed) != len(ops) || written.Seq == 0 {
			t.Fatalf("DefinitionWrite = %+v", written)
		}
		triage.Splits, triage.Overrides, triage.Returns = nil, nil, nil
	}
	ran := 0
	for _, c := range fixture.Cases {
		if c.Legacy {
			break // the legacy cases need the memberships gone: core/store/sqlite runs them
		}
		var request api.Request
		var answer func(api.Result) any
		query := api.MailboxQuery{List: api.MailboxQueryListSplit, Accounts: c.Accounts.api(), Limit: c.Limit,
			SplitID: &c.SplitID, Triage: &triage}
		if c.Query != "" {
			query.Query = &c.Query
		}
		switch c.Op {
		case "splitPage":
			request.MailboxPage = &api.MailboxPage{Query: query}
			answer = func(r api.Result) any { return r.MailboxPageResult.Messages }
		case "splitCount":
			request.MailboxCount = &api.MailboxCount{Query: query}
			answer = func(r api.Result) any { return r.MailboxCountResult.Count }
		case "splitCounts":
			overlay := c.Overlay
			request.SplitCounts = &api.SplitCounts{Accounts: c.Accounts.api(), Query: query.Query, Overlay: &overlay, Triage: triage}
			// The Swift dump predates the All tab's count, which comes last (the store's tests pin it).
			answer = func(r api.Result) any {
				counts := r.SplitCountsResult.Counts
				if len(counts) == 0 || counts[len(counts)-1].SplitID != "all" {
					t.Fatalf("%s: All isn't last in %v", c.Name, counts)
				}
				return counts[:len(counts)-1]
			}
		case "splitAssignments":
			request.SplitAssignments = &api.SplitAssignments{MessageIDs: c.MessageIDs, Triage: triage}
			answer = func(r api.Result) any { return r.SplitAssignmentsResult.Assignments }
		case "unknownCategoryMessages":
			request.UnknownCategoryMessages = &api.UnknownCategoryMessages{MessageIDs: c.MessageIDs, Triage: triage}
			answer = func(r api.Result) any { return r.UnknownCategoryMessagesResult.MessageIDs }
		case "autoDoneCandidates":
			request.AutoDoneCandidates = &api.AutoDoneCandidates{Limit: c.Limit, Triage: triage}
			if c.AccountIDs != nil {
				request.AutoDoneCandidates.AccountIDs = nonNil(*c.AccountIDs)
			}
			answer = func(r api.Result) any { return r.AutoDoneCandidatesResult.Candidates }
		case "mailboxPageChips":
			request.MailboxPage = &api.MailboxPage{Query: api.MailboxQuery{List: api.MailboxQueryListMailbox, Path: &c.Path,
				Accounts: c.Accounts.api(), Limit: c.Limit, Triage: &triage}}
			answer = func(r api.Result) any { return r.MailboxPageResult.Messages }
		default:
			t.Fatalf("%s: unknown op %q", c.Name, c.Op)
		}
		body, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		result := readOK(t, handle, string(body))
		got, _ := json.Marshal(answer(result))
		var left, right any
		_ = json.Unmarshal(got, &left)
		_ = json.Unmarshal(c.Result, &right)
		if !jsonEqual(withoutNulls(left), withoutNulls(right)) {
			t.Errorf("%s differs from Swift:\nswift: %s\ncore:  %s", c.Name, c.Result, got)
		}
		ran++
	}
	if ran < 50 {
		t.Fatalf("ran %d cases", ran)
	}
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

var ruleID = regexp.MustCompile(`^rule_[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// TestRuleFactoriesThroughTheABI: the rules MakeMuteRule and MakeBlockRules make are Swift's factories' (names,
// one condition, the actions, the scope, whole-second UTC stamps, a rule_ UUID), and each passes the core's own
// record checks, so a RuleIndex of them indexes them.
func TestRuleFactoriesThroughTheABI(t *testing.T) {
	handle, _ := openCore(t, nil, Host{})
	mute := readOK(t, handle, `{"kind":"MakeMuteRule","target":{"kind":"thread","subject":"  Lunch  ","accountID":"acc"},
        "messages":[{"rfcMessageID":"<First@X>","references":[]},{"references":["<other@x>"]}],"now":1794304800.75}`).MakeMuteRuleResult.Rule
	sender := readOK(t, handle, `{"kind":"MakeMuteRule","target":{"kind":"sender","address":" Ann <Ann@Example.TEST> "},"now":1794304800}`).MakeMuteRuleResult.Rule
	blocks := readOK(t, handle, `{"kind":"MakeBlockRules","blocks":[
        {"target":{"kind":"sender","value":"Bad@Sender.TEST"},"scope":{"type":"allAccounts"}},
        {"target":{"kind":"domain","value":"@@Ads.Example"},"scope":{"type":"account","accountID":"acc"}}],"now":1794304800}`).MakeBlockRulesResult.Rules
	if mute == nil || sender == nil || len(blocks) != 2 {
		t.Fatalf("mute %v, sender %v, blocks %v", mute, sender, blocks)
	}
	check := func(rule api.MailRuleRecord, name, field, operator, value string, actions []api.MailRuleAction, scope string) {
		t.Helper()
		if !ruleID.MatchString(rule.ID) || rule.Name != name || !rule.IsEnabled || len(rule.LabelIDs) != 0 ||
			rule.CreatedAt != "2026-11-10T10:00:00Z" || rule.UpdatedAt != rule.CreatedAt {
			t.Errorf("rule %+v", rule)
		}
		if len(rule.Conditions) != 1 || string(rule.Conditions[0].Field) != field ||
			string(rule.Conditions[0].Operator) != operator || rule.Conditions[0].Value != value || rule.Conditions[0].ID == "" {
			t.Errorf("conditions %+v", rule.Conditions)
		}
		if got, _ := json.Marshal(rule.Actions); string(got) != mustMarshal(actions) {
			t.Errorf("actions %s", got)
		}
		gotScope := string(rule.Scope.Type)
		if rule.Scope.AccountID != nil {
			gotScope += ":" + *rule.Scope.AccountID
		}
		if gotScope != scope {
			t.Errorf("scope %s, want %s", gotScope, scope)
		}
	}
	muteActions := []api.MailRuleAction{"skipInbox", "suppressNotification"}
	blockActions := []api.MailRuleAction{"moveToJunk", "suppressNotification"}
	check(*mute, "Muted: Lunch", "thread", "threadIs", "first@x", muteActions, "account:acc")
	check(*sender, "Muted: ann@example.test", "from", "emailIs", "ann@example.test", muteActions, "allAccounts")
	check(blocks[0], "Blocked: bad@sender.test", "from", "emailIs", "bad@sender.test", blockActions, "allAccounts")
	check(blocks[1], "Blocked: ads.example", "from", "domainIs", "ads.example", blockActions, "account:acc")

	index, _ := json.Marshal(api.Request{RuleIndex: &api.RuleIndex{
		Rules: []api.MailRuleRecord{*mute, *sender, blocks[0], blocks[1]},
		Lookups: []api.RuleLookup{
			{Kind: api.RuleLookupKindMuteThread, RootMessageID: ptr("<first@x>"), AccountID: ptr("acc")},
			{Kind: api.RuleLookupKindMuteSender, Address: ptr("ANN@example.test")},
			{Kind: api.RuleLookupKindBlock, Address: ptr("x@mail.ads.example"), AccountID: ptr("acc")},
		},
	}})
	result := readOK(t, handle, string(index)).RuleIndexResult
	if len(result.RejectedRules) != 0 || len(result.Mutes) != 2 || len(result.BlockRuleIDs) != 2 {
		t.Fatalf("index %+v", result)
	}
	for i, want := range []string{mute.ID, sender.ID, blocks[1].ID} {
		if result.Answers[i].RuleID == nil || *result.Answers[i].RuleID != want {
			t.Errorf("lookup %d answered %+v, want %s", i, result.Answers[i], want)
		}
	}
}

func ptr(s string) *string { return &s }

func mustMarshal(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}
