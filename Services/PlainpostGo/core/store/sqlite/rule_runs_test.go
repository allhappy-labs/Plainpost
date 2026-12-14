package sqlite

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// #82: the store half of Apply to Existing in the core that apply-v1 (core/engine/device) doesn't reach: the Undo
// hold on the user-record outbox, mail_rule_apply.v1 as a core kind over an older build's host registration, a
// released Node's requests, and the app DB's hand-over.

func startNodeRun(t *testing.T, db *DB, runID, node string, availableAt float64) {
	t.Helper()
	if _, existing, err := db.StartRuleRun(context.Background(), RuleRunStart{RunID: runID, RuleID: "r1", RuleRevision: "rev-" + runID,
		Now: 100, AvailableAt: availableAt, NodeID: node, Request: []byte(`{"kind":"mail_rule_apply.v1"}`)}); err != nil || existing {
		t.Fatalf("StartRuleRun = %v, %v", existing, err)
	}
}

func pendingApplyIDs(t *testing.T, db *DB, node string) []string {
	t.Helper()
	changes, err := db.UserRecordPendingChanges(context.Background(), UserRecordNode{ID: node, Personal: true}, rules.ApplyRecordKind)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range changes {
		ids = append(ids, c.RecordID)
	}
	return ids
}

func TestAHeldApplyRequestWaitsForItsUndoWindow(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	defer func(previous func() float64) { userRecordNow = previous }(userRecordNow)
	userRecordNow = func() float64 { return 105 }
	startNodeRun(t, db, "run-held", "node-a", 110)
	startNodeRun(t, db, "run-now", "node-a", 0)
	if got := pendingApplyIDs(t, db, "node-a"); !slices.Equal(got, []string{"run-now"}) {
		t.Fatalf("pending inside the window = %v, want only the unheld request", got)
	}
	if end, ok, err := db.HeldUserRecordChangeEnd(context.Background(), 105); err != nil || !ok || end != 110 {
		t.Fatalf("HeldUserRecordChangeEnd = %v, %v, %v; want 110", end, ok, err)
	}
	userRecordNow = func() float64 { return 110 }
	if got := pendingApplyIDs(t, db, "node-a"); !slices.Equal(got, []string{"run-held", "run-now"}) {
		t.Fatalf("pending once the window ended = %v", got)
	}
	// Another Node's requests are its own.
	if got := pendingApplyIDs(t, db, "node-b"); len(got) != 0 {
		t.Fatalf("node-b's pending = %v", got)
	}
}

func TestApplyRequestsAreTheCoresWhateverAnOlderBuildRegistered(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	// An older build registered the kind as the host's and queued a request itself.
	if err := db.ExecForTest(ctx, `INSERT INTO core_user_record_kinds (kind, active, host) VALUES (?, 1, 1)`, rules.ApplyRecordKind); err != nil {
		t.Fatal(err)
	}
	if err := db.PutHostUserRecordChange(ctx, rules.ApplyRecordKind, "run-old", "op-old", []byte(`{}`), ""); err == nil {
		t.Fatal("a host change of a core kind was taken")
	}
	startNodeRun(t, db, "run-1", "node-a", 0)
	// Pulled requests (another device's) are never applied or handed to the host.
	if changed, err := db.ApplyRemoteUserRecords(ctx, UserRecordNode{ID: "node-a", Personal: true}, rules.ApplyRecordKind,
		[]RemoteUserRecord{{RecordID: "run-other", Revision: 3, Payload: []byte(`{}`)}}); err != nil || changed {
		t.Fatalf("ApplyRemoteUserRecords = %v, %v", changed, err)
	}
	entries, _, err := db.HostUserRecordEntries(ctx, []string{rules.ApplyRecordKind}, 10)
	if err != nil || len(entries) != 0 {
		t.Fatalf("host entries = %v, %v", entries, err)
	}
	// Nothing to upload at first, ready at once.
	if prepared, ready, err := db.PrepareUserRecordInitialUpload(ctx, UserRecordNode{ID: "node-a", Personal: true}, rules.ApplyRecordKind); err != nil || !ready || len(prepared) != 0 {
		t.Fatalf("initial upload = %v, %v, %v", prepared, ready, err)
	}
	// The Node's acknowledgement goes to no host inbox.
	changes := pendingApplyIDs(t, db, "node-a")
	if !slices.Equal(changes, []string{"run-1"}) {
		t.Fatalf("pending = %v", changes)
	}
	rows, _ := db.DumpRows(ctx, `SELECT operation_id FROM core_user_record_outbox WHERE record_id = 'run-1'`)
	if err := db.AcknowledgeUserRecordChanges(ctx, UserRecordNode{ID: "node-a", Personal: true}, rules.ApplyRecordKind,
		[]string{rows[0]["operation_id"].(string)}); err != nil {
		t.Fatal(err)
	}
	if entries, _, _ := db.HostUserRecordEntries(ctx, []string{rules.ApplyRecordKind}, 10); len(entries) != 0 {
		t.Fatalf("an acknowledgement reached the host: %v", entries)
	}
	if got := pendingApplyIDs(t, db, "node-a"); len(got) != 0 {
		t.Fatalf("pending after the acknowledgement = %v", got)
	}
}

func TestAReleasedNodesApplyRequestsGoWithIt(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	startNodeRun(t, db, "run-a", "node-a", 0)
	startNodeRun(t, db, "run-b", "node-b", 0)
	// A personal membership's other waiting changes move to the next personal Node; its existing-mail requests are
	// about its own Node's mail and go.
	if _, err := db.ReleaseUserRecordsOfNode(ctx, "node-a", false); err != nil {
		t.Fatal(err)
	}
	rows, err := db.DumpRows(ctx, `SELECT record_id, node_id FROM core_user_record_outbox WHERE kind = ? ORDER BY record_id`, rules.ApplyRecordKind)
	if err != nil || len(rows) != 1 || rows[0]["record_id"] != "run-b" || rows[0]["node_id"] != "node-b" {
		t.Fatalf("outbox after the release = %v, %v", rows, err)
	}
}

func TestTheAppDBsRunsAreHandedOverOnce(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	if err := db.ExecForTest(ctx, `INSERT INTO core_user_record_kinds (kind, active, host) VALUES (?, 1, 1)`, rules.ApplyRecordKind); err != nil {
		t.Fatal(err)
	}
	runs := []RuleRunImport{
		{RunID: "run-held", RuleID: "r1", CreatedAt: 10, Total: 2, NodeID: "Node-A", Request: []byte(`{"kind":"mail_rule_apply.v1"}`),
			OperationID: "op-held", AvailableAt: 1e12},
		{RunID: "run-undone", RuleID: "r1", CreatedAt: 11, Total: 1, NodeID: "node-a", Delete: true, OperationID: "op-del"},
		{RunID: "run-done", RuleID: "r2", CreatedAt: 12, Total: 3, Enqueued: 3},
	}
	imported, err := db.ImportRuleRuns(ctx, runs)
	if err != nil || !slices.Equal(imported, []bool{true, true, true}) {
		t.Fatalf("ImportRuleRuns = %v, %v", imported, err)
	}
	rows, _ := db.DumpRows(ctx, `SELECT record_id, operation_id, node_id, payload IS NULL AS deleted, available_at FROM core_user_record_outbox
        WHERE kind = ? ORDER BY record_id`, rules.ApplyRecordKind)
	if len(rows) != 2 || rows[0]["operation_id"] != "op-held" || rows[0]["node_id"] != "node-a" || rows[0]["available_at"] != 1e12 ||
		rows[1]["operation_id"] != "op-del" || rows[1]["deleted"] != int64(1) || rows[1]["available_at"] != nil {
		t.Fatalf("outbox = %v", rows)
	}
	if kinds, _ := db.DumpRows(ctx, `SELECT kind FROM core_user_record_kinds WHERE kind = ?`, rules.ApplyRecordKind); len(kinds) != 0 {
		t.Fatalf("the host's registration stayed: %v", kinds)
	}
	run, err := db.ReadRuleRun(ctx, "run-done")
	if err != nil || run.State != RuleRunApplied || run.Total != 3 || run.Enqueued != 3 || run.RuleRevision != "imported:run-done" {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if again, err := db.ImportRuleRuns(ctx, runs); err != nil || !slices.Equal(again, []bool{false, false, false}) {
		t.Fatalf("a repeat = %v, %v", again, err)
	}
	// An imported run never answers an apply: its revision is unknown.
	if id, existing, err := db.StartRuleRun(ctx, RuleRunStart{RunID: "run-new", RuleID: "r2", RuleRevision: "rev", Now: 20}); err != nil || existing || id != "run-new" {
		t.Fatalf("StartRuleRun = %v, %v, %v", id, existing, err)
	}
}

// An account's purge does the rule-run surgery for the core's runs: a mixed run loses the account's items from its
// counts; a run of only that account's mail goes, with its Node request.
func TestAnAccountsPurgeFixesItsRuns(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	seedPurge(t, db)
	start := func(runID string, items []RuleRunItem, node string) {
		t.Helper()
		s := RuleRunStart{RunID: runID, RuleID: "r1", RuleRevision: "rev-" + runID, Now: 1, Items: items}
		if node != "" {
			s.NodeID, s.Request = node, []byte(`{}`)
		}
		if _, _, err := db.StartRuleRun(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	start("run-mixed", []RuleRunItem{{Ordinal: 0, MessageID: "m1", AccountID: "acc", State: "pending"},
		{Ordinal: 1, MessageID: "m4", AccountID: "keep", State: "pending"}}, "")
	start("run-acc", []RuleRunItem{{Ordinal: 0, MessageID: "m2", AccountID: "acc", State: "node"}}, "node-a")
	if err := applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": "acc", "expectedDirectGeneration": 3}, nil); err != nil {
		t.Fatal(err)
	}
	if run, err := db.ReadRuleRun(ctx, "run-mixed"); err != nil || run.Total != 1 {
		t.Fatalf("the mixed run = %+v, %v; want 1 item left", run, err)
	}
	if _, err := db.ReadRuleRun(ctx, "run-acc"); err != ErrRuleRunNotFound {
		t.Fatalf("the account's own run: %v, want gone", err)
	}
	if rows, _ := db.DumpRows(ctx, `SELECT record_id FROM core_user_record_outbox WHERE kind = ?`, rules.ApplyRecordKind); len(rows) != 0 {
		t.Fatalf("its request stayed: %v", rows)
	}
}

// The Node took a run's request: ShowNodeMailRuleRun moves its linked Junk items out of the Inbox in its own write
// and answers the change log entry, so the core can tell the views (#82: the host's acknowledgeMailRuleSyncChanges
// did this, and posted the change itself).
func TestShowingANodeRunAnswersItsChange(t *testing.T) {
	ctx := context.Background()
	db := cqOpen(t)
	cqExec(t, db, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
		VALUES (?, 'node_backed', 'node', 'node-1', ?, 'p', 1, 0)`, cqAccount, strings.Repeat("a", 43))
	cqExec(t, db, `INSERT INTO mail_rule_run_items (run_id, ordinal, message_id, account_id, actions_json, state) VALUES
		('run-1', 0, ?, ?, '["moveToJunk"]', 'node')`, cqMessage, cqAccount)
	cqExec(t, db, `INSERT INTO node_mirror_message_links (account_id, node_message_id, message_id, hydration_state, audit_retry_at)
		VALUES (?, 'n-1', ?, 'complete', NULL)`, cqAccount, cqMessage)
	shown, seq, err := db.ShowNodeMailRuleRun(ctx, "run-1", map[string]string{cqAccount: "Junk"}, time.Unix(1000, 0))
	if err != nil || !shown || seq == 0 {
		t.Fatalf("ShowNodeMailRuleRun = %v, %v, %v", shown, seq, err)
	}
	if got := cqMemberships(t, db, cqMessage); !reflect.DeepEqual(got, []string{`Junk|0|-1|\Seen`}) {
		t.Fatalf("memberships = %v", got)
	}
	// Again: nothing moves, no entry.
	if shown, seq, err := db.ShowNodeMailRuleRun(ctx, "run-1", map[string]string{cqAccount: "Junk"}, time.Unix(1001, 0)); err != nil || shown || seq != 0 {
		t.Fatalf("again = %v, %v, %v", shown, seq, err)
	}
}
