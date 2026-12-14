package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go reader of Protocol/mail-rules-v1's apply-v1.json: each case's accounts and mail seeded in a core store, its
// rule stored, then its steps through ApplyRule, ResumeRuleRun (what the writer's open does), CancelRuleRun, the
// Node's acknowledgement and ShowNodeRuleRuns, each step's outcome compared with expect. The Swift reader is pending
// (the Swift half of #82: the core's ApplyRuleToExisting through the C ABI).

type applyVectorAccount struct {
	AccountID        string    `json:"accountID"`
	Source           string    `json:"source"`
	Mode             string    `json:"mode"`
	NodeID           string    `json:"nodeID"`
	NodeCapabilities *[]string `json:"nodeCapabilities"`
	JunkFolder       bool      `json:"junkFolder"`
}

type applyVectorMessage struct {
	ID        string   `json:"id"`
	AccountID string   `json:"accountID"`
	From      string   `json:"from"`
	Subject   string   `json:"subject"`
	InInbox   bool     `json:"inInbox"`
	Seen      bool     `json:"seen"`
	Held      []string `json:"held"`
}

type applyVectorStep struct {
	Do           string `json:"do"`
	AtSeconds    int    `json:"atSeconds"`
	NodeAccounts bool   `json:"nodeAccounts"`
	UndoSeconds  int    `json:"undoSeconds"`
	MaxItems     *int   `json:"maxItems"`
	Stale        bool   `json:"stale"`
	Run          string `json:"run"`
	AccountID    string `json:"accountID"`
	NodeID       string `json:"nodeID"`
}

type applyVectorItem struct {
	MessageID string   `json:"messageID"`
	State     string   `json:"state"`
	Actions   []string `json:"actions"`
	LabelIDs  []string `json:"labelIDs"`
}

type applyVectorOutbox struct {
	Run    string `json:"run"`
	NodeID string `json:"nodeID"`
	Change string `json:"change"`
	Held   bool   `json:"held"`
}

type applyVectorSkipped struct {
	AccountID string `json:"accountID"`
	Reason    string `json:"reason"`
}

type applyVectorResult struct {
	Outcome      *string               `json:"outcome"`
	Refusal      *string               `json:"refusal"`
	Run          *string               `json:"run"`
	RunState     *string               `json:"runState"`
	Items        *[]applyVectorItem    `json:"items"`
	Skipped      *[]applyVectorSkipped `json:"skipped"`
	Restored     *int                  `json:"restored"`
	AlreadyMoved *int                  `json:"alreadyMoved"`
	MayHaveMoved *int                  `json:"mayHaveMoved"`
	Outbox       []applyVectorOutbox   `json:"outbox"`
}

func TestVectorApplyRuleToExisting(t *testing.T) {
	result := contracttest.Run(t, "mail-rules-v1", "apply-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Now      string               `json:"now"`
			Accounts []applyVectorAccount `json:"accounts"`
			Messages []applyVectorMessage `json:"messages"`
			Rule     json.RawMessage      `json:"rule"`
			Steps    []applyVectorStep    `json:"steps"`
		}
		c.DecodeInput(t, &in)
		var want struct {
			Steps []applyVectorResult `json:"steps"`
		}
		c.DecodeExpect(t, &want)
		if len(want.Steps) != len(in.Steps) {
			t.Fatalf("[%s] %d steps, %d results", c.ID, len(in.Steps), len(want.Steps))
		}
		now, err := time.Parse(time.RFC3339, in.Now)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		db, err := sqlite.Open(ctx, t.TempDir(), store.Writer)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		seedApplyVector(t, db, in.Accounts, in.Messages)
		original, err := rules.DecodeRecord(in.Rule)
		if err != nil {
			t.Fatalf("[%s] rule: %v", c.ID, err)
		}
		setRules(t, db, []rules.Rule{original})
		current := original

		names := map[string]string{} // run ID → r1, r2, …
		ids := map[string]string{}   // r1 → run ID
		name := func(id string) string {
			if n, ok := names[id]; ok {
				return n
			}
			n := fmt.Sprintf("r%d", len(names)+1)
			names[id], ids[n] = n, id
			return n
		}
		for i, step := range in.Steps {
			at := now.Add(time.Duration(step.AtSeconds) * time.Second)
			got := applyVectorResult{}
			runID := ""
			switch step.Do {
			case "apply":
				request := ApplyRequest{Rule: current, NodeAccounts: step.NodeAccounts, Now: at}
				if step.Stale {
					request.Rule = original
				}
				if step.UndoSeconds > 0 {
					request.AvailableAt = at.Add(time.Duration(step.UndoSeconds) * time.Second)
				}
				if step.MaxItems != nil {
					request.Limit = *step.MaxItems
				}
				outcome, err := ApplyRule(ctx, db, request)
				var refusal string
				switch {
				case errors.Is(err, ErrRuleChanged):
					refusal = "ruleChanged"
				case errors.Is(err, ErrDifferentNodes):
					refusal = "differentNodes"
				case err != nil:
					t.Fatalf("[%s] step %d: %v", c.ID, i, err)
				}
				if refusal != "" {
					got.Outcome, got.Refusal = ptr("refused"), &refusal
					break
				}
				kind := "started"
				if outcome.Existing {
					kind = "existing"
				}
				got.Outcome = &kind
				runID = outcome.RunID
				skipped := []applyVectorSkipped{}
				for _, s := range outcome.Skipped {
					skipped = append(skipped, applyVectorSkipped{AccountID: s.AccountID, Reason: string(s.Reason)})
				}
				got.Skipped = &skipped
			case "resume":
				unfinished, err := db.UnfinishedRuleRuns(ctx)
				if err != nil {
					t.Fatal(err)
				}
				for _, id := range unfinished {
					if _, err := ResumeRuleRun(ctx, db, id); err != nil {
						t.Fatalf("[%s] resume: %v", c.ID, err)
					}
				}
				if want.Steps[i].Run != nil {
					runID = ids[*want.Steps[i].Run]
				}
			case "undo":
				runID = ids[step.Run]
				cancelled, err := db.CancelRuleRun(ctx, runID, unix(at))
				if err != nil {
					t.Fatalf("[%s] undo: %v", c.ID, err)
				}
				got.Restored, got.AlreadyMoved, got.MayHaveMoved = &cancelled.Restored, &cancelled.AlreadyMoved, &cancelled.MayHaveMoved
			case "nodeTakes":
				runID = ids[step.Run]
				nodeTakes(t, db, runID, at)
			case "editRule":
				updated, _ := time.Parse(time.RFC3339, current.UpdatedAt)
				current.UpdatedAt = updated.Add(time.Second).UTC().Format("2006-01-02T15:04:05Z")
				setRules(t, db, []rules.Rule{current})
			case "moveToNode":
				moveAccountToNode(t, db, step.AccountID, step.NodeID)
			default:
				t.Fatalf("[%s] unknown step %q", c.ID, step.Do)
			}
			if runID != "" {
				n := name(runID)
				got.Run = &n
				run, err := db.ReadRuleRun(ctx, runID)
				if err != nil {
					t.Fatal(err)
				}
				got.RunState = &run.State
				items := applyVectorItems(t, db, run)
				got.Items = &items
			}
			got.Outbox = applyVectorOutboxAt(t, db, unix(at), name)
			compareApplyResult(t, c.ID, i, got, want.Steps[i])
		}
	})
	// Pending for Swift only: Go runs every case.
	if result.Ran != 21 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 21 run and none pending on Go", result)
	}
}

func ptr[T any](v T) *T { return &v }

func unix(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

func seedApplyVector(t *testing.T, db *sqlite.DB, accounts []applyVectorAccount, messages []applyVectorMessage) {
	t.Helper()
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if err := db.ExecForTest(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT INTO mail_labels (id, title, normalized_title, created_at, updated_at) VALUES ('lbl_news', 'News', 'news', 0, 0)`)
	for _, a := range accounts {
		exec(`INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES (?, ?, 'Inbox', 'INBOX', '\Inbox'),
            (?, ?, 'Archive', 'Archive', '\Archive')`, a.AccountID+"/inbox", a.AccountID, a.AccountID+"/archive", a.AccountID)
		if a.JunkFolder {
			exec(`INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES (?, ?, 'Junk', 'Junk', '\Junk')`,
				a.AccountID+"/junk", a.AccountID)
		}
		switch a.Source {
		case "direct":
			exec(`INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES (?, 'direct', 1, 0)`, a.AccountID)
		case "unknown":
			exec(`INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES (?, 'direct', 'unreadable', 0)`, a.AccountID)
		case "nodeBacked":
			exec(`INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation,
                mode_changed_at) VALUES (?, 'node_backed', ?, ?, ?, 'imap:me', 1, 0)`, a.AccountID, a.Mode, a.NodeID,
				strings.Repeat(string(a.AccountID[len(a.AccountID)-1]), 43))
			if a.NodeCapabilities != nil {
				if _, err := db.SetNodeFeatures(ctx, a.NodeID, *a.NodeCapabilities); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for i, m := range messages {
		path := "INBOX"
		if !m.InInbox {
			path = "Archive"
		}
		exec(`INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, sent_at,
            rfc_message_id, is_seen) VALUES (?, ?, ?, ?, ?, '', 'primary', ?, ?, ?, ?)`, m.ID, m.AccountID, "t-"+m.ID, m.From,
			m.Subject, path, 100+i, "<"+m.ID+"@example.test>", m.Seen)
		exec(`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, ?, 1, ?, ?)`,
			m.AccountID, path, i+1, m.ID)
		for _, action := range m.Held {
			exec(`INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at)
                VALUES (?, ?, ?, '["earlier"]', 0)`, m.ID, m.AccountID, action)
		}
	}
}

func moveAccountToNode(t *testing.T, db *sqlite.DB, account, node string) {
	t.Helper()
	ctx := context.Background()
	if err := db.ExecForTest(ctx, `UPDATE account_mail_sources SET kind = 'node_backed', mode = 'node', node_id = ?,
        logical_mailbox_id = ?, provider_identity = 'imap:me', generation = generation + 1 WHERE account_id = ?`,
		node, strings.Repeat("z", 43), account); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SetNodeFeatures(ctx, node, []string{"mail.v1", "rules.v1"}); err != nil {
		t.Fatal(err)
	}
}

// nodeTakes acknowledges the run's waiting request as the Node's answer would, then shows its Junk moves (what the
// core's user-record store does on the Node's acknowledgement).
func nodeTakes(t *testing.T, db *sqlite.DB, runID string, at time.Time) {
	t.Helper()
	ctx := context.Background()
	rows, err := db.DumpRows(ctx, `SELECT operation_id, node_id FROM core_user_record_outbox WHERE kind = ? AND record_id = ?`,
		rules.ApplyRecordKind, runID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("the run's request: %v, %v", rows, err)
	}
	operation, node := rows[0]["operation_id"].(string), rows[0]["node_id"].(string)
	taken, err := db.RuleApplyRequestsOf(ctx, []string{operation})
	if err != nil || !slices.Equal(taken, []string{runID}) {
		t.Fatalf("RuleApplyRequestsOf = %v, %v", taken, err)
	}
	if err := db.AcknowledgeUserRecordChanges(ctx, sqlite.UserRecordNode{ID: node, Personal: true}, rules.ApplyRecordKind,
		[]string{operation}); err != nil {
		t.Fatal(err)
	}
	if _, err := ShowNodeRuleRuns(ctx, db, taken, at); err != nil {
		t.Fatal(err)
	}
}

func applyVectorItems(t *testing.T, db *sqlite.DB, run sqlite.RuleRun) []applyVectorItem {
	t.Helper()
	ctx := context.Background()
	stored, _, err := db.RuleRunItems(ctx, run.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]applyVectorItem, 0, len(stored))
	for _, item := range stored {
		labels := []string{}
		if _, device := run.Fences[item.AccountID]; device {
			labels = append(labels, run.LabelIDs...)
		}
		actions := append([]string{}, item.Actions...)
		sort.Strings(actions)
		out = append(out, applyVectorItem{MessageID: item.MessageID, State: item.State, Actions: actions, LabelIDs: labels})
		// A device item that ran has the run's labels on its message.
		if (item.State == "enqueued" || item.State == "completed") && len(run.LabelIDs) > 0 {
			rows, err := db.DumpRows(ctx, `SELECT label_id FROM message_label_assignments WHERE message_id = ? AND source_kind = 'rule'
                AND source_id = ?`, item.MessageID, run.RuleID)
			if err != nil || len(rows) != len(run.LabelIDs) {
				t.Fatalf("%s's rule labels = %v, %v; want %v", item.MessageID, rows, err, run.LabelIDs)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MessageID < out[j].MessageID })
	return out
}

func applyVectorOutboxAt(t *testing.T, db *sqlite.DB, now float64, name func(string) string) []applyVectorOutbox {
	t.Helper()
	rows, err := db.DumpRows(context.Background(), `SELECT record_id, node_id, payload IS NULL AS deleted, available_at
        FROM core_user_record_outbox WHERE kind = ? ORDER BY record_id`, rules.ApplyRecordKind)
	if err != nil {
		t.Fatal(err)
	}
	out := []applyVectorOutbox{}
	for _, row := range rows {
		change := "put"
		if row["deleted"].(int64) == 1 {
			change = "delete"
		}
		held := false
		if available, ok := row["available_at"].(float64); ok {
			held = now < available
		}
		out = append(out, applyVectorOutbox{Run: name(row["record_id"].(string)), NodeID: row["node_id"].(string), Change: change, Held: held})
	}
	return out
}

func compareApplyResult(t *testing.T, id string, step int, got, want applyVectorResult) {
	t.Helper()
	fail := func(field string, g, w any) {
		t.Helper()
		gj, _ := json.Marshal(g)
		wj, _ := json.Marshal(w)
		t.Fatalf("[%s] step %d: %s = %s, want %s", id, step, field, gj, wj)
	}
	if want.Outcome != nil && (got.Outcome == nil || *got.Outcome != *want.Outcome) {
		fail("outcome", got.Outcome, want.Outcome)
	}
	if want.Refusal != nil && (got.Refusal == nil || *got.Refusal != *want.Refusal) {
		fail("refusal", got.Refusal, want.Refusal)
	}
	if want.Run != nil && (got.Run == nil || *got.Run != *want.Run) {
		fail("run", got.Run, want.Run)
	}
	if want.RunState != nil && (got.RunState == nil || *got.RunState != *want.RunState) {
		fail("runState", got.RunState, want.RunState)
	}
	if want.Items != nil {
		gj, _ := json.Marshal(got.Items)
		wj, _ := json.Marshal(want.Items)
		if string(gj) != string(wj) {
			fail("items", got.Items, want.Items)
		}
	}
	if want.Skipped != nil {
		gj, _ := json.Marshal(got.Skipped)
		wj, _ := json.Marshal(want.Skipped)
		if string(gj) != string(wj) {
			fail("skipped", got.Skipped, want.Skipped)
		}
	}
	for _, pair := range []struct {
		field string
		g, w  *int
	}{{"restored", got.Restored, want.Restored}, {"alreadyMoved", got.AlreadyMoved, want.AlreadyMoved},
		{"mayHaveMoved", got.MayHaveMoved, want.MayHaveMoved}} {
		if pair.w != nil && (pair.g == nil || *pair.g != *pair.w) {
			fail(pair.field, pair.g, pair.w)
		}
	}
	gj, _ := json.Marshal(got.Outbox)
	wj, _ := json.Marshal(want.Outbox)
	if string(gj) != string(wj) {
		fail("outbox", got.Outbox, want.Outbox)
	}
}
