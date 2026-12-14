//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The definitions in the core (P6-u2): DefinitionWrite's CRUD, ImportUserRecords from an app-DB export, the carry-over
// across a schema bump and account deletion. TestSplitQueriesAnswerTheSameFromStoredDefinitions (query_split_test.go)
// holds the triage reads over stored definitions to Swift's answers.

func mustRule(t *testing.T, record string) rules.Rule {
	t.Helper()
	rule, err := rules.DecodeRecord([]byte(record))
	if err != nil {
		t.Fatalf("rule %s: %v", record, err)
	}
	return rule
}

func applyDefs(t *testing.T, db *DB, ops ...DefinitionOp) ([]bool, int64) {
	t.Helper()
	changed, seq, err := db.ApplyDefinitionOps(context.Background(), ops)
	if err != nil {
		t.Fatal(err)
	}
	return changed, seq
}

func readDefs(t *testing.T, db *DB, parts ...string) Definitions {
	t.Helper()
	if len(parts) == 0 {
		parts = []string{DefinitionMailRules, DefinitionMailRuleStatuses, DefinitionInboxSplits, DefinitionSenderSplitOverrides,
			DefinitionReminderReturns, DefinitionNotificationPolicies}
	}
	out, err := db.ReadDefinitions(context.Background(), parts)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func lastChange(t *testing.T, db *DB) store.Change {
	t.Helper()
	changes, err := db.ChangesSince(context.Background(), 0, 10_000)
	if err != nil || len(changes) == 0 {
		t.Fatalf("changes = %v, %v", changes, err)
	}
	return changes[len(changes)-1]
}

const blockRule = `{"actions":["moveToJunk"],"conditions":[{"field":"from","id":"c1","operator":"domainIs","value":"spam.example"}],"createdAt":"2026-10-01T09:00:00Z","id":"rule_1","isEnabled":true,"kind":"mail_rule.v1","labelIDs":[],"name":"Block","scope":{"type":"allAccounts"},"updatedAt":"2026-10-01T09:00:00Z"}`

func TestDefinitionWritesRoundTrip(t *testing.T) {
	requireSQLite(t)
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()

	// Rules: stored canonical, the same record again is no change, an edit is, a delete takes the status along.
	rule := mustRule(t, blockRule)
	if changed, seq := applyDefs(t, db, DefinitionOp{PutRule: &rule}); !changed[0] || seq == 0 {
		t.Fatalf("put rule = %v, %d", changed, seq)
	}
	if change := lastChange(t, db); change.Kind != ChangeDefinitionsChanged || !reflect.DeepEqual(change.IDs, []string{DefinitionMailRules}) {
		t.Fatalf("change = %+v", change)
	}
	var stored string
	if err := db.db.QueryRowContext(ctx, `SELECT record_json FROM core_mail_rules WHERE id = 'rule_1'`).Scan(&stored); err != nil || stored != blockRule {
		t.Fatalf("stored = %s, %v", stored, err)
	}
	if changed, seq := applyDefs(t, db, DefinitionOp{PutRule: &rule}); changed[0] || seq != 0 {
		t.Fatalf("same rule = %v, %d", changed, seq)
	}
	edited := rule
	edited.Name, edited.UpdatedAt = "Block spam", "2026-10-02T09:00:00Z"
	payload := `{"x":1}`
	changed, _ := applyDefs(t, db, DefinitionOp{PutRule: &edited},
		DefinitionOp{PutRuleStatus: &RuleStatus{RuleID: "rule_1", Revision: 4, PayloadJSON: &payload}},
		DefinitionOp{PutRuleStatus: &RuleStatus{RuleID: "rule_1", Revision: 3}}, // older: no change
		DefinitionOp{PutRuleStatus: &RuleStatus{RuleID: "rule_1", Revision: 4, PayloadJSON: &payload}})
	if !reflect.DeepEqual(changed, []bool{true, true, false, false}) {
		t.Fatalf("changed = %v", changed)
	}
	defs := readDefs(t, db, DefinitionMailRules, DefinitionMailRuleStatuses)
	if len(defs.MailRules) != 1 || defs.MailRules[0].Name != "Block spam" || len(defs.MailRuleStatuses) != 1 ||
		*defs.MailRuleStatuses[0].PayloadJSON != payload {
		t.Fatalf("defs = %+v", defs)
	}
	if changed, _ := applyDefs(t, db, DefinitionOp{DeleteRule: "rule_1"}, DefinitionOp{DeleteRule: "rule_1"}); !reflect.DeepEqual(changed, []bool{true, false}) {
		t.Fatalf("delete = %v", changed)
	}
	if defs := readDefs(t, db, DefinitionMailRuleStatuses); len(defs.MailRuleStatuses) != 0 {
		t.Fatalf("status kept: %+v", defs.MailRuleStatuses)
	}

	// Splits, in order; Important and an unreadable split are refused.
	news := StoredSplit{Split: triage.Split{ID: "news", Title: "News", Position: 2,
		Source: triage.Source{Kind: triage.SourceCategory, Categories: []string{"newsletter"}}}, UpdatedAt: 10}
	trips := StoredSplit{Split: triage.Split{ID: "trips", Title: "Trips", Position: 1, AlsoShowInImportant: true,
		Source: triage.Source{Kind: triage.SourceLabel, LabelID: "lab"}}, UpdatedAt: 11}
	applyDefs(t, db, DefinitionOp{PutSplit: &news}, DefinitionOp{PutSplit: &trips})
	if got := readDefs(t, db, DefinitionInboxSplits).InboxSplits; !reflect.DeepEqual(got, []StoredSplit{trips, news}) {
		t.Fatalf("splits = %+v", got)
	}
	for _, bad := range []triage.Split{{ID: triage.ImportantID, Title: "I", Source: triage.Source{Kind: triage.SourceLabel, LabelID: "x"}},
		{ID: "odd", Title: "Odd", Source: triage.Source{Kind: "future"}}} {
		if _, _, err := db.ApplyDefinitionOps(ctx, []DefinitionOp{{PutSplit: &StoredSplit{Split: bad}}}); !errors.Is(err, ErrInvalidDefinition) {
			t.Errorf("%s: err = %v", bad.ID, err)
		}
	}
	if changed, _ := applyDefs(t, db, DefinitionOp{DeleteSplit: "trips"}, DefinitionOp{DeleteSplit: "trips"}); !reflect.DeepEqual(changed, []bool{true, false}) {
		t.Fatalf("delete split = %v", changed)
	}

	// Overrides: the address normalized, keyed ignoring case, with its record ID; cleared the same way.
	applyDefs(t, db, DefinitionOp{SetOverride: &StoredOverride{Address: " Anna <Anna@X.com>", Target: "news", UpdatedAt: 5}})
	if changed, _ := applyDefs(t, db, DefinitionOp{SetOverride: &StoredOverride{Address: "anna@x.com", Target: "news", UpdatedAt: 5}}); changed[0] {
		t.Fatal("the same pin changed")
	}
	applyDefs(t, db, DefinitionOp{SetOverride: &StoredOverride{Address: "ANNA@x.com", Target: triage.ImportantID, UpdatedAt: 6}})
	if got := readDefs(t, db, DefinitionSenderSplitOverrides).SenderSplitOverrides; !reflect.DeepEqual(got,
		[]StoredOverride{{Address: "anna@x.com", Target: triage.ImportantID, UpdatedAt: 6}}) {
		t.Fatalf("overrides = %+v", got)
	}
	var recordID string
	if err := db.db.QueryRowContext(ctx, `SELECT record_id FROM core_sender_split_overrides`).Scan(&recordID); err != nil ||
		recordID != "s_4d48014862873f4bedbe7a2110543007e54d2fac0d452b8be525b4268b3b1bf1" {
		t.Fatalf("record ID = %s, %v", recordID, err)
	}
	if _, _, err := db.ApplyDefinitionOps(ctx, []DefinitionOp{{SetOverride: &StoredOverride{Address: "not an address", Target: "news"}}}); !errors.Is(err, ErrInvalidDefinition) {
		t.Fatalf("bad address: %v", err)
	}
	if changed, _ := applyDefs(t, db, DefinitionOp{ClearOverride: "Anna@X.com"}); !changed[0] {
		t.Fatal("clear changed nothing")
	}

	// Reminder returns: an update keeps the seen and alert state; seen once; alerts settle once.
	r := StoredReminderReturn{JobID: "job-1", AccountID: "acc", RFCMessageIDs: []string{"<a@x>", "<b/c@x>", "<a@x>"},
		Subject: "Plans", Sender: "Ada", ReturnedAt: 100}
	applyDefs(t, db, DefinitionOp{PutReturn: &r})
	changed, _ = applyDefs(t, db, DefinitionOp{MarkSeen: &ReturnSeen{JobID: "job-1", SeenAt: 200}},
		DefinitionOp{MarkSeen: &ReturnSeen{JobID: "job-1", SeenAt: 300}},
		DefinitionOp{SettleAlerts: []string{"job-1", "job-x"}}, DefinitionOp{SettleAlerts: []string{"job-1"}})
	if !reflect.DeepEqual(changed, []bool{true, false, true, false}) {
		t.Fatalf("seen and settle = %v", changed)
	}
	r.Subject = "Plans again"
	applyDefs(t, db, DefinitionOp{PutReturn: &r})
	seen := 200.0
	want := StoredReminderReturn{JobID: "job-1", AccountID: "acc", RFCMessageIDs: []string{"<a@x>", "<b/c@x>", "<a@x>"},
		Subject: "Plans again", Sender: "Ada", ReturnedAt: 100, SeenAt: &seen, AlertSettled: true}
	if got := readDefs(t, db, DefinitionReminderReturns).ReminderReturns; !reflect.DeepEqual(got, []StoredReminderReturn{want}) {
		t.Fatalf("returns = %+v", got)
	}
	if n := count(t, db.db, `SELECT count(*) FROM core_reminder_return_messages WHERE job_id = 'job-1'`); n != 2 {
		t.Fatalf("return messages = %d", n)
	}

	// Policies: set, the same again, cleared.
	changed, _ = applyDefs(t, db, DefinitionOp{SetPolicy: &NotificationPolicy{AccountID: "acc", Policy: "none"}},
		DefinitionOp{SetPolicy: &NotificationPolicy{AccountID: "acc", Policy: "none"}},
		DefinitionOp{SetPolicy: &NotificationPolicy{AccountID: "b", Policy: "all"}},
		DefinitionOp{SetPolicy: &NotificationPolicy{AccountID: "b"}})
	if !reflect.DeepEqual(changed, []bool{true, false, true, true}) {
		t.Fatalf("policies = %v", changed)
	}
	if got := readDefs(t, db, DefinitionNotificationPolicies).NotificationPolicies; !reflect.DeepEqual(got,
		[]NotificationPolicy{{AccountID: "acc", Policy: "none"}}) {
		t.Fatalf("policies = %+v", got)
	}
	if _, _, err := db.ApplyDefinitionOps(ctx, []DefinitionOp{{SetPolicy: &NotificationPolicy{AccountID: "acc", Policy: "loud"}}}); !errors.Is(err, ErrInvalidDefinition) {
		t.Fatalf("bad policy: %v", err)
	}

	// All or nothing: a refused op rolls back the ops before it, and logs nothing.
	before := lastChange(t, db).Seq
	if _, _, err := db.ApplyDefinitionOps(ctx, []DefinitionOp{{PutRule: &rule}, {SetOverride: &StoredOverride{Address: "x", Target: "y"}}}); err == nil {
		t.Fatal("a bad op was applied")
	}
	if n := count(t, db.db, `SELECT count(*) FROM core_mail_rules`); n != 0 || lastChange(t, db).Seq != before {
		t.Fatalf("rules = %d, a change was logged", n)
	}
	// A reader reads them too, and can't write.
	reader := openStore(t, filepath.Dir(dbPath(t, db)), store.Reader)
	if got := readDefs(t, reader, DefinitionNotificationPolicies).NotificationPolicies; len(got) != 1 {
		t.Fatalf("reader policies = %+v", got)
	}
	if _, _, err := reader.ApplyDefinitionOps(ctx, []DefinitionOp{{DeleteRule: "x"}}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("reader write: %v", err)
	}
}

func dbPath(t *testing.T, db *DB) string {
	t.Helper()
	var seq int
	var name, file string
	if err := db.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestMoveInboxSplitTakesTheMidpointOfItsNewNeighbours(t *testing.T) {
	requireSQLite(t)
	db := openStore(t, t.TempDir(), store.Writer)
	split := func(id string, position float64) DefinitionOp {
		return DefinitionOp{PutSplit: &StoredSplit{Split: triage.Split{ID: id, Title: id, Position: position,
			Source: triage.Source{Kind: triage.SourceLabel, LabelID: id}}, UpdatedAt: 1}}
	}
	applyDefs(t, db, split("a", 1), split("b", 2), split("c", 3))
	order := func() (ids []string, positions []float64) {
		for _, s := range readDefs(t, db, DefinitionInboxSplits).InboxSplits {
			ids, positions = append(ids, s.Split.ID), append(positions, s.Split.Position)
		}
		return ids, positions
	}
	for _, step := range []struct {
		move      SplitMove
		changed   bool
		ids       string
		positions []float64
	}{
		{SplitMove{SplitID: "c", ToIndex: 0, Now: 50}, true, "c a b", []float64{0, 1, 2}},
		{SplitMove{SplitID: "c", ToIndex: 1, Now: 51}, true, "a c b", []float64{1, 1.5, 2}},
		{SplitMove{SplitID: "a", ToIndex: 99, Now: 52}, true, "c b a", []float64{1.5, 2, 3}},
		{SplitMove{SplitID: "missing", ToIndex: 0, Now: 53}, false, "c b a", []float64{1.5, 2, 3}},
	} {
		changed, _ := applyDefs(t, db, DefinitionOp{MoveSplit: &step.move})
		ids, positions := order()
		if changed[0] != step.changed || strings.Join(ids, " ") != step.ids || !reflect.DeepEqual(positions, step.positions) {
			t.Fatalf("%+v: changed %v, %v at %v", step.move, changed[0], ids, positions)
		}
	}
	for _, s := range readDefs(t, db, DefinitionInboxSplits).InboxSplits {
		if s.Split.ID == "a" && s.UpdatedAt != 52 {
			t.Fatalf("a's updatedAt = %v", s.UpdatedAt)
		}
	}
}

// appExport is testdata/definitions-app-export.json.
type appExport struct {
	Records []struct {
		RecordKind  string  `json:"recordKind"`
		RecordID    string  `json:"recordID"`
		PayloadJSON string  `json:"payloadJSON"`
		AccountID   *string `json:"accountID"`
		Expect      string  `json:"expect"`
		Canonical   bool    `json:"canonical"`
	} `json:"records"`
	NotificationPolicies []NotificationPolicy `json:"notificationPolicies"`
}

func loadAppExport(t *testing.T) (appExport, []UserRecord) {
	t.Helper()
	raw, err := os.ReadFile("testdata/definitions-app-export.json")
	if err != nil {
		t.Fatal(err)
	}
	var export appExport
	if err := json.Unmarshal(raw, &export); err != nil {
		t.Fatal(err)
	}
	records := make([]UserRecord, len(export.Records))
	for i, r := range export.Records {
		records[i] = UserRecord{Kind: r.RecordKind, RecordID: r.RecordID, Payload: []byte(r.PayloadJSON)}
		if r.AccountID != nil {
			records[i].AccountID = *r.AccountID
		}
	}
	return export, records
}

func TestImportUserRecordsFromAnAppExport(t *testing.T) {
	requireSQLite(t)
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()
	export, records := loadAppExport(t)
	if len(records) < 15 {
		t.Fatalf("the export has %d records", len(records))
	}
	result, err := db.ImportUserRecords(ctx, records, export.NotificationPolicies, true, 1_800_000_000)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range export.Records {
		if result.Outcomes[i] != r.Expect {
			t.Errorf("%s %s: %s, want %s", r.RecordKind, r.RecordID, result.Outcomes[i], r.Expect)
		}
	}
	if result.ImportedAt == nil || *result.ImportedAt != 1_800_000_000 || result.Seq == 0 {
		t.Fatalf("importedAt %v, seq %d", result.ImportedAt, result.Seq)
	}
	if change := lastChange(t, db); change.Kind != ChangeDefinitionsChanged || !reflect.DeepEqual(change.IDs,
		[]string{DefinitionInboxSplits, DefinitionMailRules, DefinitionNotificationPolicies, DefinitionReminderReturns, DefinitionSenderSplitOverrides}) {
		t.Fatalf("change = %+v", change)
	}

	// The canonical records are stored byte for byte as Swift wrote them: the core's encoders are Swift's.
	for _, r := range export.Records {
		if !r.Canonical || r.Expect != ImportImported {
			continue
		}
		table := map[string]string{rules.RecordKind: "core_mail_rules", triage.SplitRecordKind: "core_inbox_splits"}[r.RecordKind]
		if table == "" {
			continue
		}
		var stored string
		if err := db.db.QueryRowContext(ctx, `SELECT record_json FROM `+table+` WHERE id = ?`, r.RecordID).Scan(&stored); err != nil {
			t.Fatalf("%s: %v", r.RecordID, err)
		}
		if stored != r.PayloadJSON {
			t.Errorf("%s stored as\n%s\nnot\n%s", r.RecordID, stored, r.PayloadJSON)
		}
	}
	// The overrides' canonical records encode back to the payloads too.
	for _, r := range export.Records {
		if r.RecordKind != triage.OverrideRecordKind || r.Expect != ImportImported {
			continue
		}
		o, at, err := triage.DecodeOverrideRecord([]byte(r.PayloadJSON))
		if err != nil {
			t.Fatal(err)
		}
		if encoded, _ := triage.EncodeOverrideRecord(o.Address, o.Target, at); string(encoded) != r.PayloadJSON {
			t.Errorf("override re-encodes as %s", encoded)
		}
	}

	defs := readDefs(t, db)
	var ruleIDs, splitIDs []string
	for _, rule := range defs.MailRules {
		ruleIDs = append(ruleIDs, rule.ID)
	}
	for _, s := range defs.InboxSplits {
		splitIDs = append(splitIDs, s.Split.ID)
	}
	if strings.Join(ruleIDs, " ") != "rule_block_1 rule_label_2 rule_mute_3" || strings.Join(splitIDs, " ") != "f_1 label.trips f_2 f_3 newsletters" {
		t.Fatalf("rules %v, splits %v", ruleIDs, splitIDs)
	}
	// The rule keeps the label this device lacks; f_3's criteria are stored normalized.
	if !reflect.DeepEqual(defs.MailRules[1].LabelIDs, []string{"label.finance", "label.other-device"}) {
		t.Errorf("labels = %v", defs.MailRules[1].LabelIDs)
	}
	f3 := defs.InboxSplits[3].Split.Source.Criteria
	if len(f3) != 3 || f3[0].Value != "anna@x.com" || f3[1].Value != "shop.example" || f3[2].Value != "sale" {
		t.Errorf("f_3 = %+v", f3)
	}
	if !reflect.DeepEqual(defs.SenderSplitOverrides, []StoredOverride{{Address: "anna@x.com", Target: triage.ImportantID, UpdatedAt: 1_800_000_000},
		{Address: "bob@y.org", Target: "newsletters", UpdatedAt: 1_800_000_000}}) {
		t.Errorf("overrides = %+v", defs.SenderSplitOverrides)
	}
	// The return is in its account, seen (its seen record came first in the export), and won't alert.
	if len(defs.ReminderReturns) != 1 {
		t.Fatalf("returns = %+v", defs.ReminderReturns)
	}
	ret := defs.ReminderReturns[0]
	if ret.JobID != "job-1" || ret.AccountID != "acc-b" || ret.SeenAt == nil || *ret.SeenAt != 1_793_376_000 ||
		!ret.AlertSettled || !reflect.DeepEqual(ret.RFCMessageIDs, []string{"<a@x.test>", "<b/c@x.test>"}) {
		t.Errorf("return = %+v (seen %v)", ret, ret.SeenAt)
	}
	if !reflect.DeepEqual(defs.NotificationPolicies, export.NotificationPolicies) || defs.ImportedAt == nil {
		t.Errorf("policies %+v, importedAt %v", defs.NotificationPolicies, defs.ImportedAt)
	}

	// Again (a crash before the app saw the answer): nothing changes, the marker keeps its first time.
	again, err := db.ImportUserRecords(ctx, records, []NotificationPolicy{{AccountID: "acc-a", Policy: "all"}}, true, 1_900_000_000)
	if err != nil {
		t.Fatal(err)
	}
	for i, outcome := range again.Outcomes {
		want := export.Records[i].Expect
		if want == ImportImported {
			want = ImportUnchanged
		}
		if outcome != want {
			t.Errorf("again %s: %s, want %s", export.Records[i].RecordID, outcome, want)
		}
	}
	if again.Seq != 0 || *again.ImportedAt != 1_800_000_000 {
		t.Fatalf("again: seq %d, importedAt %v", again.Seq, *again.ImportedAt)
	}
	if got := readDefs(t, db, DefinitionNotificationPolicies).NotificationPolicies[0].Policy; got != "none" {
		t.Fatalf("the import replaced a stored policy: %s", got)
	}
	// A newer record replaces the stored one; an older one doesn't.
	newer := strings.Replace(blockRule, `"updatedAt":"2026-10-01T09:00:00Z"`, `"updatedAt":"2026-12-01T09:00:00Z"`, 1)
	newer = strings.Replace(newer, `"id":"rule_1"`, `"id":"rule_block_1"`, 1)
	older := strings.Replace(newer, `2026-12-01T09:00:00Z"}`, `2026-01-01T09:00:00Z"}`, 1)
	out, err := db.ImportUserRecords(ctx, []UserRecord{{Kind: rules.RecordKind, RecordID: "rule_block_1", Payload: []byte(older)},
		{Kind: rules.RecordKind, RecordID: "rule_block_1", Payload: []byte(newer)}}, nil, false, 0)
	if err != nil || !reflect.DeepEqual(out.Outcomes, []string{ImportUnchanged, ImportImported}) {
		t.Fatalf("newer/older = %v, %v", out.Outcomes, err)
	}
}

func TestImportedReturnFindsItsAccountByNodeMailbox(t *testing.T) {
	requireSQLite(t)
	db := openStore(t, t.TempDir(), store.Writer)
	mailbox := strings.Repeat("A", 43)
	mustExec(t, db.db, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
        VALUES ('acc-node', 'node_backed', 'node', 'n1', '`+mailbox+`', 'p', 1, 0)`)
	payload := `{"jobID":"job-n","kind":"reminder_return.v1","mailboxID":"` + mailbox + `","returnedAt":"2026-10-30T15:00:00Z","rfcMessageIDs":["<a@x>"],"sender":"A","subject":"S","threadID":"t"}`
	result, err := db.ImportUserRecords(context.Background(), []UserRecord{{Kind: triage.ReminderReturnRecordKind, RecordID: "job-n", Payload: []byte(payload)}}, nil, false, 0)
	if err != nil || result.Outcomes[0] != ImportImported {
		t.Fatalf("outcome %v, %v", result.Outcomes, err)
	}
	if got := readDefs(t, db, DefinitionReminderReturns).ReminderReturns; len(got) != 1 || got[0].AccountID != "acc-node" {
		t.Fatalf("returns = %+v", got)
	}
}

// TestSchema10FileGainsTheDefinitionTables is the migration from the previous version: a schema 10 file (no definition
// tables) with user content opens as schema 11 (or later) with the content carried over and the definition tables empty.
func TestSchema10FileGainsTheDefinitionTables(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	mustExec(t, db.db, `INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('d1', '{"body":"keep me"}', 'acc', 'account')`)
	for _, table := range []string{"core_reminder_return_messages", "core_reminder_returns", "core_mail_rules", "core_mail_rule_status",
		"core_inbox_splits", "core_sender_split_overrides", "core_inbox_notification_policies", "core_definitions_import"} {
		mustExec(t, db.db, `DROP TABLE `+table)
	}
	mustExec(t, db.db, `PRAGMA user_version = 10`)
	_ = db.Close()

	db = openStore(t, dir, store.Writer)
	if !db.WasReset() {
		t.Fatal("a schema 10 file wasn't started over")
	}
	if pending, err := db.CarryOverPending(); pending || err != nil {
		t.Fatalf("CarryOverPending = %v, %v", pending, err)
	}
	if v := pragma[int](t, db.db, "user_version"); v != SchemaVersion || SchemaVersion < 11 {
		t.Fatalf("user_version = %d, SchemaVersion = %d", v, SchemaVersion)
	}
	if n := count(t, db.db, `SELECT count(*) FROM drafts WHERE id = 'd1'`); n != 1 {
		t.Fatalf("drafts = %d", n)
	}
	defs := readDefs(t, db)
	if len(defs.MailRules)+len(defs.InboxSplits)+len(defs.SenderSplitOverrides)+len(defs.ReminderReturns)+len(defs.NotificationPolicies) != 0 ||
		defs.ImportedAt != nil {
		t.Fatalf("definitions = %+v", defs)
	}
	// The new tables take writes.
	rule := mustRule(t, blockRule)
	applyDefs(t, db, DefinitionOp{PutRule: &rule})
}

// TestDefinitionsCarryOverASchemaBump: the definitions and the import marker are user content, so the next bump
// carries them, and the app never imports again.
func TestDefinitionsCarryOverASchemaBump(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	export, records := loadAppExport(t)
	if _, err := db.ImportUserRecords(context.Background(), records, export.NotificationPolicies, true, 1_800_000_000); err != nil {
		t.Fatal(err)
	}
	before := readDefs(t, db)
	mustExec(t, db.db, `PRAGMA user_version = 999`)
	_ = db.Close()

	db = openStore(t, dir, store.Writer)
	if !db.WasReset() {
		t.Fatal("WasReset = false")
	}
	after := readDefs(t, db)
	if !reflect.DeepEqual(before, after) || after.ImportedAt == nil {
		t.Fatalf("carried\n%+v\nnot\n%+v", after, before)
	}
	if n := count(t, db.db, `SELECT count(*) FROM core_reminder_return_messages`); n != 2 {
		t.Fatalf("return messages = %d", n)
	}
}

func TestPurgeAccountMailRemovesTheAccountsDefinitions(t *testing.T) {
	db := journalStore(t)
	seedPurge(t, db)
	scoped := strings.Replace(blockRule, `"scope":{"type":"allAccounts"}`, `"scope":{"accountID":"acc","type":"account"}`, 1)
	scopedRule := mustRule(t, strings.Replace(scoped, `"id":"rule_1"`, `"id":"rule_acc"`, 1))
	keepRule := mustRule(t, strings.Replace(strings.Replace(scoped, `"accountID":"acc"`, `"accountID":"keep"`, 1), `"id":"rule_1"`, `"id":"rule_keep"`, 1))
	everywhere := mustRule(t, blockRule)
	applyDefs(t, db, DefinitionOp{PutRule: &scopedRule}, DefinitionOp{PutRule: &keepRule}, DefinitionOp{PutRule: &everywhere},
		DefinitionOp{PutReturn: &StoredReminderReturn{JobID: "j-acc", AccountID: "acc", RFCMessageIDs: []string{"<m1@x>"}, ReturnedAt: 1}},
		DefinitionOp{PutReturn: &StoredReminderReturn{JobID: "j-keep", AccountID: "keep", RFCMessageIDs: []string{"<m4@x>"}, ReturnedAt: 1}},
		DefinitionOp{SetPolicy: &NotificationPolicy{AccountID: "acc", Policy: "none"}},
		DefinitionOp{SetPolicy: &NotificationPolicy{AccountID: "keep", Policy: "all"}})
	if err := applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": "acc", "expectedDirectGeneration": 3}, nil); err != nil {
		t.Fatal(err)
	}
	defs := readDefs(t, db)
	var ruleIDs []string
	for _, r := range defs.MailRules {
		ruleIDs = append(ruleIDs, r.ID)
	}
	if strings.Join(ruleIDs, " ") != "rule_1 rule_keep" || len(defs.ReminderReturns) != 1 || defs.ReminderReturns[0].JobID != "j-keep" ||
		!reflect.DeepEqual(defs.NotificationPolicies, []NotificationPolicy{{AccountID: "keep", Policy: "all"}}) {
		t.Fatalf("after the purge: rules %v, returns %+v, policies %+v", ruleIDs, defs.ReminderReturns, defs.NotificationPolicies)
	}
	if n := count(t, db.db, `SELECT count(*) FROM core_reminder_return_messages WHERE account_id = 'acc'`); n != 0 {
		t.Fatalf("acc's return messages = %d", n)
	}
}

// TestPurgeAccountMailForgetsTheAccountsDefinitionSync (P6-u3, as the app DB's account deletion did): the account's
// rules' and its labels' splits' waiting changes, Node state and statuses go, with those splits (no tombstone) and
// every waiting change naming the account; another account's stay.
func TestPurgeAccountMailForgetsTheAccountsDefinitionSync(t *testing.T) {
	db := journalStore(t)
	seedPurge(t, db)
	// seedPurge holds lab_acc, the account's label.
	mustExec(t, db.db, `INSERT INTO mail_labels (id, title, normalized_title, scope_account_id, created_at, updated_at)
        VALUES ('lab_keep', 'Keep', 'keep', 'keep', 0, 0)`)
	scoped := strings.Replace(blockRule, `"scope":{"type":"allAccounts"}`, `"scope":{"accountID":"acc","type":"account"}`, 1)
	scopedRule := mustRule(t, strings.Replace(scoped, `"id":"rule_1"`, `"id":"rule_acc"`, 1))
	everywhere := mustRule(t, blockRule)
	split := func(id, label string) StoredSplit {
		return StoredSplit{Split: triage.Split{ID: id, Title: "T", Position: 1,
			Source: triage.Source{Kind: triage.SourceLabel, LabelID: label}}, UpdatedAt: 1}
	}
	accSplit, keepSplit := split("label.lab_acc", "lab_acc"), split("label.lab_keep", "lab_keep")
	status := `{"kind":"mail_rule_status.v1"}`
	namingStatus := `{"kind":"mail_rule_status.v1","noJunkFolderAccountIDs":["acc"]}`
	applyDefs(t, db, DefinitionOp{PutRule: &scopedRule}, DefinitionOp{PutRule: &everywhere},
		DefinitionOp{PutSplit: &accSplit}, DefinitionOp{PutSplit: &keepSplit},
		DefinitionOp{PutRuleStatus: &RuleStatus{RuleID: "rule_acc", Revision: 1, PayloadJSON: &status}},
		DefinitionOp{PutRuleStatus: &RuleStatus{RuleID: "rule_1", Revision: 1, PayloadJSON: &namingStatus}})
	mustExec(t, db.db, `INSERT INTO core_user_record_remote (kind, record_id, revision, deleted, parked_payload) VALUES
        ('mail_rule.v1', 'rule_acc', 3, 0, NULL), ('inbox_split.v1', 'label.lab_acc', 4, 0, NULL),
        ('mail_label.v1', 'parked', 5, 0, CAST('{"scope":{"accountID":"acc"}}' AS BLOB)),
        ('mail_rule.v1', 'rule_1', 6, 0, NULL)`)
	if err := applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": "acc", "expectedDirectGeneration": 3}, nil); err != nil {
		t.Fatal(err)
	}
	outbox := strings.Join(strings.Fields(rowsText(t, db, `SELECT kind || '/' || record_id FROM core_user_record_outbox ORDER BY kind, record_id`)), " ")
	if outbox != "inbox_split.v1/label.lab_keep mail_rule.v1/rule_1" {
		t.Fatalf("outbox = %q", outbox)
	}
	remote := strings.Join(strings.Fields(rowsText(t, db, `SELECT kind || '/' || record_id FROM core_user_record_remote ORDER BY kind, record_id`)), " ")
	if remote != "mail_rule.v1/rule_1" {
		t.Fatalf("remote = %q", remote)
	}
	if n := count(t, db.db, `SELECT count(*) FROM core_inbox_splits WHERE id = 'label.lab_acc'`); n != 0 {
		t.Fatalf("the purged label's split stayed")
	}
	if n := count(t, db.db, `SELECT count(*) FROM core_inbox_splits WHERE id = 'label.lab_keep'`); n != 1 {
		t.Fatalf("another account's label split went")
	}
	if n := count(t, db.db, `SELECT count(*) FROM core_mail_rule_status`); n != 0 {
		t.Fatalf("the purged rule's status stayed")
	}
}

// rowsText is a one-column query's values, one per line.
func rowsText(t *testing.T, db *DB, query string) string {
	t.Helper()
	rows, err := db.db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return strings.Join(out, "\n")
}

// TestImportCarriesTheAppDBsWaitingChanges (P6-u3): the app DB's waiting changes of the core kinds arrive in
// core_user_record_outbox under their own operation IDs, so a change the Node already took replays as the same
// operation; a record already waiting in the core keeps its change; the Node's own kinds, other host kinds, a
// malformed change and an operation ID another record holds are refused; a repeat changes nothing.
func TestImportCarriesTheAppDBsWaitingChanges(t *testing.T) {
	requireSQLite(t)
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()
	rule := `{"kind":"mail_rule.v1","id":"rule_a"}`
	pending := []PendingUserRecordChange{
		{Kind: rules.RecordKind, RecordID: "rule_a", OperationID: "op-rule-a", Payload: []byte(rule)},
		{Kind: rules.RecordKind, RecordID: "rule_gone", OperationID: "op-rule-gone"},
		{Kind: triage.SplitRecordKind, RecordID: "receipts", OperationID: "op-split", Payload: []byte(`{"id":"receipts"}`)},
		{Kind: triage.OverrideRecordKind, RecordID: "s_abc", OperationID: "op-override"},
		{Kind: triage.ReminderSeenRecordKind, RecordID: "job-1", OperationID: "op-seen", Payload: []byte(`{"jobID":"job-1"}`)},
		{Kind: triage.ReminderReturnRecordKind, RecordID: "job-2", OperationID: "op-return", Payload: []byte(`{}`)},
		{Kind: "mail_rule_apply.v1", RecordID: "run-1", OperationID: "op-apply", Payload: []byte(`{}`)},
		{Kind: triage.SplitRecordKind, RecordID: "bad", OperationID: "op-bad", Payload: []byte(`{`)},
		{Kind: triage.SplitRecordKind, RecordID: "other", OperationID: "op-split", Payload: []byte(`{}`)},
		{Kind: triage.SplitRecordKind, RecordID: "..", OperationID: "op-dots", Payload: []byte(`{}`)},
	}
	result, err := db.ImportUserRecordsWithPending(ctx, nil, nil, pending, true, 1_800_000_000)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{PendingQueued, PendingQueued, PendingQueued, PendingQueued, PendingQueued, PendingUnsupportedKind,
		PendingUnsupportedKind, PendingInvalid, PendingInvalid, PendingInvalid}
	if !slices.Equal(result.PendingOutcomes, want) {
		t.Fatalf("pending outcomes = %v, want %v", result.PendingOutcomes, want)
	}
	rulesWaiting, err := db.UserRecordPendingChanges(ctx, testURNode, rules.RecordKind)
	if err != nil {
		t.Fatal(err)
	}
	if len(rulesWaiting) != 2 || rulesWaiting[0].OperationID != "op-rule-a" || string(rulesWaiting[0].Payload) != rule ||
		rulesWaiting[1].OperationID != "op-rule-gone" || rulesWaiting[1].Payload != nil {
		t.Fatalf("waiting rules = %+v", rulesWaiting)
	}
	for kind, op := range map[string]string{triage.SplitRecordKind: "op-split", triage.OverrideRecordKind: "op-override",
		triage.ReminderSeenRecordKind: "op-seen"} {
		waiting, err := db.UserRecordPendingChanges(ctx, testURNode, kind)
		if err != nil || len(waiting) != 1 || waiting[0].OperationID != op {
			t.Fatalf("waiting %s = %+v, %v", kind, waiting, err)
		}
	}
	// A change made through the core since (or an earlier try's) is kept; the repeat queues nothing new.
	again, err := db.ImportUserRecordsWithPending(ctx, nil, nil, []PendingUserRecordChange{
		{Kind: rules.RecordKind, RecordID: "rule_a", OperationID: "op-rule-a-older", Payload: []byte(`{"old":true}`)},
		pending[2],
	}, true, 1_900_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(again.PendingOutcomes, []string{PendingUnchanged, PendingUnchanged}) {
		t.Fatalf("repeat outcomes = %v", again.PendingOutcomes)
	}
	if after, _ := db.UserRecordPendingChanges(ctx, testURNode, rules.RecordKind); after[0].OperationID != "op-rule-a" {
		t.Fatalf("the waiting rule change was replaced: %+v", after)
	}
	// A second importer after the core sent the change (the outbox row acknowledged) queues the stale one again
	// neither.
	if err := db.AcknowledgeUserRecordChanges(ctx, testURNode, rules.RecordKind, []string{"op-rule-a"}); err != nil {
		t.Fatal(err)
	}
	late, err := db.ImportUserRecordsWithPending(ctx, nil, nil, pending[:1], true, 1_900_000_000)
	if err != nil || !slices.Equal(late.PendingOutcomes, []string{PendingUnchanged}) {
		t.Fatalf("late import = %+v, %v", late, err)
	}
	if after, _ := db.UserRecordPendingChanges(ctx, testURNode, rules.RecordKind); len(after) != 1 || after[0].RecordID != "rule_gone" {
		t.Fatalf("a stale change was queued again: %+v", after)
	}
	// No pending changes sent: no outcomes.
	plain, err := db.ImportUserRecords(ctx, nil, nil, true, 1_900_000_000)
	if err != nil || plain.PendingOutcomes != nil {
		t.Fatalf("plain import = %+v, %v", plain, err)
	}
}
