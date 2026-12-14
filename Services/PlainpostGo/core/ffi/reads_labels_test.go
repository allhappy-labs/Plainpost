//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The label and rule-bookkeeping reads through the ABI (P5-r3): every case of the Swift-captured label fixture
// (core/store/sqlite/testdata/query-fixture-labels-expected.json, written by CoreLabelQueryFixtureTests) through
// Call, over the same rows, answered as Swift's store answered it.

type labelFixtureCase struct {
	Name         string          `json:"name"`
	Op           string          `json:"op"`
	IDs          []string        `json:"ids"`
	EffectiveFor *string         `json:"effectiveFor"`
	MessageID    string          `json:"messageID"`
	MessageIDs   []string        `json:"messageIDs"`
	LabelID      string          `json:"labelID"`
	RuleID       string          `json:"ruleID"`
	Action       string          `json:"action"`
	RunID        string          `json:"runID"`
	States       []string        `json:"states"`
	AccountID    *string         `json:"accountID"`
	Result       json.RawMessage `json:"result"`
	Error        string          `json:"error"`
}

func loadLabelFixture(t *testing.T) (api.TriageContext, []labelFixtureCase) {
	t.Helper()
	text, err := os.ReadFile("../store/sqlite/testdata/query-fixture-labels-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Context api.TriageContext  `json:"context"`
		Cases   []labelFixtureCase `json:"cases"`
	}
	if err := json.Unmarshal(text, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture.Context, fixture.Cases
}

// labelSeededCore is a writer core with the label fixture's core rows and the core jobs the run items name. The
// queued job is due in 2100, so the writer's runner leaves it queued.
func labelSeededCore(t *testing.T) int64 {
	t.Helper()
	handle, _ := openCore(t, nil, Host{})
	seed, err := os.ReadFile("../store/sqlite/testdata/query-fixture-labels-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	jobs := `INSERT INTO core_mutations (id, kind, account_id, message_id, idempotency_key, payload_json, state, available_at,
        created_at, updated_at) VALUES
        ('job-1', 'ruleMove', 'acc-a', 'm01', 'k1', '{}', 'queued', 4102444800, 0, 0),
        ('job-2', 'ruleMove', 'acc-a', 'm03', 'k2', '{}', 'completed', 0, 0, 0),
        ('job-3', 'seen', 'acc-a', 'm03', 'k3', '{}', 'running', 0, 0, 0),
        ('job-4', 'ruleMove', 'acc-a', 'm05', 'k4', '{}', 'completed', 0, 0, 0),
        ('job-5', 'ruleMove', 'acc-a', 'm09', 'k5', '{}', 'cancelled', 0, 0, 0),
        ('job-6', 'ruleMove', 'acc-b', 'n03', 'k6', '{}', 'uncertain', 0, 0, 0);`
	if err := lookup(handle).sync.store.ExecScript(context.Background(), string(seed)+"\n"+jobs); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return handle
}

func TestLabelReadsMatchSwiftStoreThroughTheABI(t *testing.T) {
	triage, cases := loadLabelFixture(t)
	handle := labelSeededCore(t)
	call := func(request api.Request) (api.Result, bool) {
		t.Helper()
		body, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		return readOK(t, handle, string(body)), true
	}
	// labelJSON is a labelRecord as Swift's MailLabelDefinition carries it.
	labelJSON := func(labels []api.LabelRecord) []map[string]any {
		out := []map[string]any{}
		for _, l := range labels {
			row := map[string]any{"id": l.ID, "title": l.Title, "description": l.Description,
				"smartInboxEnabled": l.SmartInboxEnabled, "autoDone": l.AutoDone, "createdAt": l.CreatedAt, "updatedAt": l.UpdatedAt}
			if l.ScopeAccountID != nil {
				row["scopeAccountID"] = *l.ScopeAccountID
			}
			out = append(out, row)
		}
		return out
	}
	ops := map[string]int{}
	for _, c := range cases {
		var got any
		failed := false
		switch c.Op {
		case "labels":
			r, _ := call(api.Request{Labels: &api.Labels{Ids: c.IDs, EffectiveFor: c.EffectiveFor}})
			got = labelJSON(r.LabelsResult.Labels)
		case "syncedLabels":
			r, _ := call(api.Request{Labels: &api.Labels{}})
			ids := []string{}
			for _, l := range r.LabelsResult.Labels {
				if l.Synced {
					ids = append(ids, l.ID)
				}
			}
			sort.Strings(ids)
			got = ids
		case "messageLabels":
			r, _ := call(api.Request{LabelAssignments: &api.LabelAssignments{MessageIDs: []string{c.MessageID}}})
			rows := r.LabelAssignmentsResult
			if len(rows.Accounts) == 0 {
				failed = true // Swift: "Message not found."
				break
			}
			snapshot := map[string]any{"labels": []any{}, "assignments": []any{}, "exclusions": []any{}}
			if account := rows.Accounts[0].AccountID; account != nil {
				order := api.LabelsOrderTitle
				labels, _ := call(api.Request{Labels: &api.Labels{EffectiveFor: account, Order: &order}})
				snapshot = map[string]any{"accountID": *account, "labels": labelJSON(labels.LabelsResult.Labels),
					"assignments": rows.Assignments, "exclusions": rows.Exclusions}
			}
			got = snapshot
		case "labelAssignments":
			r, _ := call(api.Request{LabelAssignments: &api.LabelAssignments{MessageIDs: c.MessageIDs}})
			got = map[string]any{"assignments": r.LabelAssignmentsResult.Assignments, "exclusions": r.LabelAssignmentsResult.Exclusions}
		case "labelMessages":
			r, _ := call(api.Request{LabelAssignments: &api.LabelAssignments{LabelID: &c.LabelID}})
			ids := []string{}
			for _, a := range r.LabelAssignmentsResult.Assignments {
				if len(ids) == 0 || ids[len(ids)-1] != a.MessageID {
					ids = append(ids, a.MessageID)
				}
			}
			got = ids
		case "ruleAssignments":
			r, _ := call(api.Request{LabelAssignments: &api.LabelAssignments{RuleID: &c.RuleID}})
			pairs := []map[string]string{}
			for _, a := range r.LabelAssignmentsResult.Assignments {
				pairs = append(pairs, map[string]string{"messageID": a.MessageID, "labelID": a.LabelID})
			}
			if len(r.LabelAssignmentsResult.Exclusions) != 0 {
				t.Errorf("%s: a rule's read has no exclusions", c.Name)
			}
			got = pairs
		case "labelUsage":
			yes := true
			r, _ := call(api.Request{LabelUsage: &api.LabelUsage{LabelID: c.LabelID, ScopeMessages: &yes}})
			u := r.LabelUsageResult
			if !u.Found {
				failed = true // Swift: unknownLabel
				break
			}
			row := map[string]any{"messages": u.Messages, "scopeMessages": *u.ScopeMessages}
			if u.ScopeAccountID != nil {
				row["scopeAccountID"] = *u.ScopeAccountID
			}
			got = row
		case "ruleHold":
			r, _ := call(api.Request{RuleActions: &api.RuleActions{MessageIDs: []string{c.MessageID}}})
			has, active := false, false
			for _, a := range r.RuleActionsResult.Actions {
				if a.Action == c.Action {
					has, active = true, !a.Released
				}
			}
			got = map[string]bool{"has": has, "active": active}
		case "ruleRunItems":
			r, _ := call(api.Request{RuleRunItems: &api.RuleRunItems{RunID: c.RunID, States: c.States}})
			got = r.RuleRunItemsResult.Items
		case "ruleCandidates":
			// A page at a time, as the store reads them.
			all := []api.RuleCandidate{}
			var after *api.RuleCandidateCursor
			for {
				r, _ := call(api.Request{RuleCandidates: &api.RuleCandidates{AccountID: c.AccountID, After: after, Limit: 3}})
				page := r.RuleCandidatesResult.Candidates
				all = append(all, page...)
				if len(page) < 3 {
					break
				}
				last := page[len(page)-1].Message
				sentAt := 0.0
				if last.SentAt != nil {
					sentAt = *last.SentAt
				}
				after = &api.RuleCandidateCursor{SentAt: sentAt, ID: last.ID}
			}
			got = all
		case "autoDoneLog":
			r, _ := call(api.Request{AutoDoneLog: &api.AutoDoneLog{MessageIDs: c.MessageIDs}})
			ids := append([]string{}, r.AutoDoneLogResult.MessageIDs...)
			sort.Strings(ids)
			got = ids
		case "autoDoneConversation":
			r, _ := call(api.Request{AutoDoneConversation: &api.AutoDoneConversation{LabelID: c.LabelID, MessageIDs: c.MessageIDs, Triage: triage}})
			got = map[string]any{"blocked": r.AutoDoneConversationResult.Blocked, "conversationKeys": r.AutoDoneConversationResult.ConversationKeys}
		case "trashOrSpam":
			r, _ := call(api.Request{MessagesInTrashOrSpam: &api.MessagesInTrashOrSpam{MessageIDs: []string{c.MessageID}}})
			got = len(r.MessagesInTrashOrSpamResult.MessageIDs) == 1
		default:
			t.Fatalf("%s: unknown op %q", c.Name, c.Op)
		}
		ops[c.Op]++
		if failed || c.Error != "" {
			if failed != (c.Error != "") {
				t.Errorf("%s: core failed %v, Swift error %q", c.Name, failed, c.Error)
			}
			continue
		}
		body, _ := json.Marshal(got)
		var left, right any
		_ = json.Unmarshal(body, &left)
		_ = json.Unmarshal(c.Result, &right)
		if !jsonEqual(withoutNulls(left), withoutNulls(right)) {
			t.Errorf("%s differs from Swift:\nswift: %s\ncore:  %s", c.Name, c.Result, body)
		}
	}
	if len(cases) < 150 || len(ops) != 13 {
		t.Fatalf("ran %d cases over %d ops: %v", len(cases), len(ops), ops)
	}
}

// TestRuleRunItemsAnswerTheCoreJobsStates: a run's items come with the state of each core job they queued that the
// core still has (a job it no longer has is left out), by ID, once each.
func TestRuleRunItemsAnswerTheCoreJobsStates(t *testing.T) {
	handle := labelSeededCore(t)
	result := readOK(t, handle, `{"kind":"RuleRunItems","runID":"run-1"}`).RuleRunItemsResult
	got, _ := json.Marshal(result.Jobs)
	want := `[{"id":"job-1","state":"queued"},{"id":"job-2","state":"completed"},{"id":"job-3","state":"running"},` +
		`{"id":"job-4","state":"completed"},{"id":"job-5","state":"cancelled"},{"id":"job-6","state":"uncertain"}]`
	if string(got) != want {
		t.Errorf("jobs %s", got)
	}
	if len(result.Items) != 7 || result.Items[6].JobIDs[1] != "job-gone" {
		t.Errorf("items %+v", result.Items)
	}
	empty := readOK(t, handle, `{"kind":"RuleRunItems","runID":"run-1","states":["node"]}`).RuleRunItemsResult
	if len(empty.Items) != 1 || len(empty.Jobs) != 0 {
		t.Errorf("node items %+v", empty)
	}
}

// TestLabelAssignmentsNeedAFilter: an unfiltered assignment read would read every row; the core refuses it.
func TestLabelAssignmentsNeedAFilter(t *testing.T) {
	handle, _ := openCore(t, nil, Host{})
	response := readCall(t, handle, `{"kind":"LabelAssignments"}`)
	if response.Ok || response.Error == nil || response.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("%+v", response)
	}
}
