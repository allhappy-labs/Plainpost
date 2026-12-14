//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package userrecords

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The sync over the core's own file (StoreConsumers, StoreState): the mail kinds through the definition tables
// (StoreUserRecordConsumer / MailRuleRecordConsumer's tests, as the Go store sees them), and a host kind through its
// inbox.

const (
	ruleRecord     = `{"actions":["moveToJunk"],"conditions":[{"field":"from","id":"cond_1","operator":"domainIs","value":"spam.example"}],"createdAt":"2026-10-01T09:00:00Z","id":"rule_block_1","isEnabled":true,"kind":"mail_rule.v1","labelIDs":[],"name":"Block spam.example","scope":{"type":"allAccounts"},"updatedAt":"2026-10-01T09:00:00Z"}`
	splitRecord    = `{"alsoShowInImportant":false,"id":"newsletters","kind":"inbox_split.v1","position":2,"source":{"categories":["finance","newsletter"],"type":"category"},"title":"Newsletters","updatedAt":"2027-01-15T08:00:00Z"}`
	overrideRecord = `{"address":"anna@x.com","kind":"sender_split.v1","target":{"type":"important"},"updatedAt":"2027-01-15T08:00:00Z"}`
	overrideID     = "s_4d48014862873f4bedbe7a2110543007e54d2fac0d452b8be525b4268b3b1bf1"
)

type device struct {
	db     *sqlite.DB
	engine *Engine
}

func openDevice(t *testing.T) device {
	t.Helper()
	db, err := sqlite.Open(context.Background(), t.TempDir(), store.Writer)
	if err != nil {
		if strings.Contains(err.Error(), "cgo") {
			t.Skip("needs SQLite")
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	engine := New(Config{State: StoreState{Store: db}, Clock: clock(), Consumers: storeConsumers(db)})
	return device{db: db, engine: engine}
}

func (d device) write(t *testing.T, ops ...sqlite.DefinitionOp) {
	t.Helper()
	if _, _, err := d.db.ApplyDefinitionOps(context.Background(), ops); err != nil {
		t.Fatal(err)
	}
}

func (d device) defs(t *testing.T) sqlite.Definitions {
	t.Helper()
	out, err := d.db.ReadDefinitions(context.Background(), []string{sqlite.DefinitionMailRules, sqlite.DefinitionInboxSplits,
		sqlite.DefinitionSenderSplitOverrides, sqlite.DefinitionReminderReturns, sqlite.DefinitionMailRuleStatuses})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (d device) exec(t *testing.T, script string) {
	t.Helper()
	if err := d.db.ExecScript(context.Background(), script); err != nil {
		t.Fatal(err)
	}
}

func (d device) pending(t *testing.T, kind string) []sqlite.UserRecordChange {
	t.Helper()
	out, err := d.db.UserRecordPendingChanges(context.Background(), testURNode, kind)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func mustRule(t *testing.T, record string) rules.Rule {
	t.Helper()
	rule, err := rules.DecodeRecord([]byte(record))
	if err != nil {
		t.Fatal(err)
	}
	return rule
}

func mustSplit(t *testing.T, record string) sqlite.StoredSplit {
	t.Helper()
	split, at, err := triage.DecodeSplitRecord([]byte(record))
	if err != nil {
		t.Fatal(err)
	}
	return sqlite.StoredSplit{Split: split, UpdatedAt: at}
}

func TestDefinitionsTravelBetweenTwoCoresThroughTheNode(t *testing.T) {
	server := newFakeServer()
	mac, phone := openDevice(t), openDevice(t)
	rule, split := mustRule(t, ruleRecord), mustSplit(t, splitRecord)
	updated := float64(time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC).Unix())
	mac.write(t, sqlite.DefinitionOp{PutRule: &rule}, sqlite.DefinitionOp{PutSplit: &split},
		sqlite.DefinitionOp{SetOverride: &sqlite.StoredOverride{Address: "Anna@X.com", Target: triage.ImportantID, UpdatedAt: updated}})
	if got := mac.pending(t, triage.OverrideRecordKind); len(got) != 1 || got[0].RecordID != overrideID || string(got[0].Payload) != overrideRecord {
		t.Fatalf("queued override %+v", got)
	}
	if got := mac.pending(t, rules.RecordKind); len(got) != 1 || string(got[0].Payload) != ruleRecord {
		t.Fatalf("queued rule %+v", got)
	}

	if report := mac.engine.Sync(ctx, target(server)); report.Failed || len(report.FailedKinds) > 0 {
		t.Fatalf("mac %+v", report)
	}
	for _, kind := range []string{rules.RecordKind, triage.SplitRecordKind, triage.OverrideRecordKind} {
		if pending := mac.pending(t, kind); len(pending) != 0 {
			t.Fatalf("%s still waits: %+v", kind, pending)
		}
	}
	if r, _ := server.record(rules.RecordKind, "rule_block_1"); string(r.Payload) != ruleRecord {
		t.Fatalf("the Node has %s", r.Payload)
	}
	if r, _ := server.record(triage.SplitRecordKind, "newsletters"); string(r.Payload) != splitRecord {
		t.Fatalf("the Node has %s", r.Payload)
	}

	phone.engine.Sync(ctx, target(server))
	defs := phone.defs(t)
	if len(defs.MailRules) != 1 || defs.MailRules[0].ID != "rule_block_1" || len(defs.InboxSplits) != 1 ||
		len(defs.SenderSplitOverrides) != 1 || defs.SenderSplitOverrides[0].Address != "anna@x.com" {
		t.Fatalf("the phone has %+v", defs)
	}
	// Pulls are never pushed back.
	head := server.Head()
	phone.engine.RequestSync()
	phone.engine.Sync(ctx, target(server))
	if server.Head() != head {
		t.Fatalf("the phone pushed back what it pulled: head %d → %d", head, server.Head())
	}

	// A delete on the phone travels as a tombstone.
	phone.write(t, sqlite.DefinitionOp{DeleteRule: "rule_block_1"}, sqlite.DefinitionOp{ClearOverride: "anna@x.com"})
	phone.engine.Sync(ctx, target(server))
	mac.engine.Sync(ctx, target(server))
	if defs := mac.defs(t); len(defs.MailRules) != 0 || len(defs.SenderSplitOverrides) != 0 || len(defs.InboxSplits) != 1 {
		t.Fatalf("the Mac has %+v", defs)
	}
}

func TestAPullNeverOverwritesALocalChangeStillWaiting(t *testing.T) {
	server := newFakeServer()
	mac, phone := openDevice(t), openDevice(t)
	rule := mustRule(t, ruleRecord)
	mac.write(t, sqlite.DefinitionOp{PutRule: &rule})
	mac.engine.Sync(ctx, target(server))
	phone.engine.Sync(ctx, target(server))

	macEdit := rule
	macEdit.Name, macEdit.UpdatedAt = "From the Mac", "2026-10-02T09:00:00Z"
	phoneEdit := rule
	phoneEdit.Name, phoneEdit.UpdatedAt = "From the phone", "2026-10-03T09:00:00Z"
	mac.write(t, sqlite.DefinitionOp{PutRule: &macEdit})
	phone.write(t, sqlite.DefinitionOp{PutRule: &phoneEdit})
	phone.engine.Sync(ctx, target(server)) // the phone arrives first
	mac.engine.Sync(ctx, target(server))   // the Mac's waiting edit isn't overwritten by the phone's; it goes last and wins
	phone.engine.Sync(ctx, target(server))
	for name, d := range map[string]device{"mac": mac, "phone": phone} {
		if got := d.defs(t).MailRules; len(got) != 1 || got[0].Name != "From the Mac" {
			t.Fatalf("%s has %+v", name, got)
		}
	}
}

func TestAReturnWaitsForItsAccountAndASeenRecordForItsReturn(t *testing.T) {
	server := newFakeServer()
	mailbox := strings.Repeat("A", 43)
	returned := `{"jobID":"job-1","kind":"reminder_return.v1","mailboxID":"` + mailbox + `","returnedAt":"2026-10-30T15:00:00Z","rfcMessageIDs":["<a@x.test>"],"sender":"Ada","subject":"Plans","threadID":"t1"}`
	seen := `{"jobID":"job-1","kind":"reminder_seen.v1","seenAt":"2026-10-30T16:00:00Z"}`
	if _, err := server.putAsOther(ctx, triage.ReminderSeenRecordKind, "job-1", "op-seen", []byte(seen)); err != nil {
		t.Fatal(err)
	}
	if _, err := server.putAsOther(ctx, triage.ReminderReturnRecordKind, "job-1", "op-return", []byte(returned)); err != nil {
		t.Fatal(err)
	}
	phone := openDevice(t)
	phone.engine.Sync(ctx, target(server))
	if got := phone.defs(t).ReminderReturns; len(got) != 0 {
		t.Fatalf("applied without its account: %+v", got)
	}
	phone.exec(t, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
        VALUES ('acc-node', 'node_backed', 'node', '`+node+`', '`+mailbox+`', 'p', 1, 0)`)
	phone.engine.RequestSync()
	phone.engine.Sync(ctx, target(server)) // nothing new on the Node: the parked records apply anyway
	got := phone.defs(t).ReminderReturns
	if len(got) != 1 || got[0].AccountID != "acc-node" || got[0].SeenAt == nil || got[0].AlertSettled {
		t.Fatalf("returns %+v", got)
	}
	// Marking it seen here travels to the Node as reminder_seen.v1.
	phone.write(t, sqlite.DefinitionOp{SettleAlerts: []string{"job-1"}})
	if pending := phone.pending(t, triage.ReminderSeenRecordKind); len(pending) != 0 {
		t.Fatalf("an alert's state isn't a record: %+v", pending)
	}
}

func TestASeenMarkHereIsQueuedForTheNode(t *testing.T) {
	d := openDevice(t)
	d.exec(t, `INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc', 'direct', 1, 0)`)
	d.write(t, sqlite.DefinitionOp{PutReturn: &sqlite.StoredReminderReturn{JobID: "job-2", AccountID: "acc", RFCMessageIDs: []string{"<x@y>"},
		Subject: "S", Sender: "A", ReturnedAt: 1}})
	if pending := d.pending(t, triage.ReminderReturnRecordKind); len(pending) != 0 {
		t.Fatalf("returns are the Node's: %+v", pending)
	}
	d.write(t, sqlite.DefinitionOp{MarkSeen: &sqlite.ReturnSeen{JobID: "job-2", SeenAt: float64(time.Date(2026, 10, 30, 16, 0, 0, 0, time.UTC).Unix())}})
	pending := d.pending(t, triage.ReminderSeenRecordKind)
	if len(pending) != 1 || string(pending[0].Payload) != `{"jobID":"job-2","kind":"reminder_seen.v1","seenAt":"2026-10-30T16:00:00Z"}` {
		t.Fatalf("pending %+v", pending)
	}
}

func TestTheFirstUploadSendsOnlyWhatTheNodeLacks(t *testing.T) {
	server := newFakeServer()
	// The Node has the split already (another device); this device has it too, and a rule only it has.
	if _, err := server.putAsOther(ctx, triage.SplitRecordKind, "newsletters", "op-split", []byte(splitRecord)); err != nil {
		t.Fatal(err)
	}
	d := openDevice(t)
	rule, split := mustRule(t, ruleRecord), mustSplit(t, splitRecord)
	d.exec(t, `DELETE FROM core_user_record_outbox`) // as an imported Direct device: nothing waiting
	d.write(t, sqlite.DefinitionOp{PutRule: &rule}, sqlite.DefinitionOp{PutSplit: &split})
	d.exec(t, `DELETE FROM core_user_record_outbox`)
	report := d.engine.Sync(ctx, target(server))
	if report.Pushed != 1 || server.Head() != 2 {
		t.Fatalf("report %+v head %d: only the rule goes up", report, server.Head())
	}
	if r, ok := server.record(rules.RecordKind, "rule_block_1"); !ok || string(r.Payload) != ruleRecord {
		t.Fatalf("the Node has %+v", r)
	}
}

func TestAnAccountAddedAfterARemovalPullsTheRulesAgain(t *testing.T) {
	server := newFakeServer()
	scoped := strings.Replace(ruleRecord, `{"type":"allAccounts"}`, `{"accountID":"acc","type":"account"}`, 1)
	if _, err := server.putAsOther(ctx, rules.RecordKind, "rule_block_1", "op-rule", []byte(scoped)); err != nil {
		t.Fatal(err)
	}
	d := openDevice(t)
	d.exec(t, `INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc', 'direct', 1, 0)`)
	d.engine.Sync(ctx, target(server))
	if got := d.defs(t).MailRules; len(got) != 1 {
		t.Fatalf("rules %+v", got)
	}
	purge, _ := json.Marshal(map[string]any{"kind": "PurgeAccountMail", "accountID": "acc", "expectedDirectGeneration": 1})
	if _, err := d.db.ApplyOps(ctx, sqlite.FamilyJournal, []json.RawMessage{purge}, func() time.Time { return time.Unix(5000, 0) }); err != nil {
		t.Fatal(err)
	}
	d.exec(t, `DELETE FROM account_mail_sources WHERE account_id = 'acc'`)
	if got := d.defs(t).MailRules; len(got) != 0 {
		t.Fatalf("the account's rule stayed: %+v", got)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server)) // nothing new: the rule stays gone
	if got := d.defs(t).MailRules; len(got) != 0 {
		t.Fatalf("rules %+v", got)
	}
	d.exec(t, `INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc', 'direct', 1, 0)`)
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server)) // the kind reads inactive once
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server)) // active again: reset and pulled from 0
	if got := d.defs(t).MailRules; len(got) != 1 || got[0].ID != "rule_block_1" {
		t.Fatalf("the returning account's rule wasn't pulled again: %+v", got)
	}
}

func TestAHostKindIsDeliveredThroughItsInbox(t *testing.T) {
	server := newFakeServer()
	if _, err := server.putAsOther(ctx, "template.v1", "from-other", "op-other", payload("theirs")); err != nil {
		t.Fatal(err)
	}
	d := openDevice(t)
	if _, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: "template.v1", Active: true}}); err != nil {
		t.Fatal(err)
	}
	report := d.engine.Sync(ctx, target(server))
	if !reflect.DeepEqual(report.WaitingKinds, []string{"template.v1"}) || report.Failed || len(report.FailedKinds) > 0 {
		t.Fatalf("report %+v: the first upload waits for the host", report)
	}
	entries, more, err := d.db.HostUserRecordEntries(ctx, nil, 100)
	if err != nil || more {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range entries {
		kinds = append(kinds, e.Entry)
	}
	if !reflect.DeepEqual(kinds, []string{"reset", "record", "initialUpload"}) || !bytes.Equal(entries[1].Payload, payload("theirs")) {
		t.Fatalf("entries %v %+v", kinds, entries)
	}
	// A second pass before the host answers asks nothing new.
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server))
	if again, _, _ := d.db.HostUserRecordEntries(ctx, nil, 100); len(again) != 3 {
		t.Fatalf("entries %+v", again)
	}

	// The host answers: its local-only record, then the acknowledgement through the request.
	if err := d.db.PutHostUserRecordChange(ctx, "template.v1", "mine", "op-mine", payload("mine"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.AckHostUserRecordEntries(ctx, "template.v1", entries[2].Seq); err != nil {
		t.Fatal(err)
	}
	d.engine.RequestSync()
	report = d.engine.Sync(ctx, target(server))
	if report.Pushed != 1 || len(report.WaitingKinds) != 0 {
		t.Fatalf("report %+v", report)
	}
	if r, ok := server.record("template.v1", "mine"); !ok || !bytes.Equal(r.Payload, payload("mine")) {
		t.Fatalf("the Node has %+v", r)
	}
	// The host hears the Node took its change (and, as any consumer, gets the records pulled again since its first
	// upload wasn't done, its own write included: it skips revisions it applied).
	after, _, _ := d.db.HostUserRecordEntries(ctx, []string{"template.v1"}, 100)
	acknowledged := slices.IndexFunc(after, func(e sqlite.HostUserRecordEntry) bool { return e.Entry == "acknowledged" })
	if acknowledged < 0 || !slices.Equal(after[acknowledged].OperationIDs, []string{"op-mine"}) {
		t.Fatalf("entries %+v", after)
	}
	// Later passes don't ask again.
	d.engine.RequestSync()
	if report := d.engine.Sync(ctx, target(server)); len(report.WaitingKinds) != 0 {
		t.Fatalf("report %+v", report)
	}
	// A core kind can't be sent as a host change; nor an unregistered kind.
	if err := d.db.PutHostUserRecordChange(ctx, rules.RecordKind, "r", "op-r", payload("x"), ""); err == nil {
		t.Fatal("a core kind went through the host outbox")
	}
	if err := d.db.PutHostUserRecordChange(ctx, "never.v1", "r", "op-n", payload("x"), ""); err == nil {
		t.Fatal("an unregistered kind was queued")
	}
}

func TestAnInactiveCoreKindIsLeftOut(t *testing.T) {
	server := newFakeServer()
	d := openDevice(t)
	rule := mustRule(t, ruleRecord)
	d.write(t, sqlite.DefinitionOp{PutRule: &rule})
	if _, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: rules.RecordKind, Active: false}}); err != nil {
		t.Fatal(err)
	}
	d.engine.Sync(ctx, target(server))
	if _, ok := server.record(rules.RecordKind, "rule_block_1"); ok {
		t.Fatal("an inactive kind was uploaded")
	}
	if _, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: rules.RecordKind, Active: true}}); err != nil {
		t.Fatal(err)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server))
	if _, ok := server.record(rules.RecordKind, "rule_block_1"); !ok {
		t.Fatal("not uploaded once active")
	}
}

// The re-pull gap through the core's own tables: a rule deleted elsewhere, on a Node restored without its tombstone,
// comes back (decision 14; TestARecordDeletedOnANodeWithoutItsTombstoneIsUploadedAgain is the engine's).
func TestARuleDeletedOnARestoredNodeIsUploadedAgainFromTheCore(t *testing.T) {
	server := newFakeServer()
	mac, phone := openDevice(t), openDevice(t)
	rule := mustRule(t, ruleRecord)
	mac.write(t, sqlite.DefinitionOp{PutRule: &rule})
	mac.engine.Sync(ctx, target(server))
	phone.engine.Sync(ctx, target(server))
	phone.write(t, sqlite.DefinitionOp{DeleteRule: "rule_block_1"})
	phone.engine.Sync(ctx, target(server))
	server.restoreToEmpty()
	mac.engine.Sync(ctx, target(server))
	if r, ok := server.record(rules.RecordKind, "rule_block_1"); !ok || r.Deleted {
		t.Fatalf("today the Mac uploads the deleted rule again; the Node has %+v (%v)", r, ok)
	}
}

// A return for a removed account's Node mailbox keeps no text, as in the app DB (reminder_removed_mailboxes): the purge
// records the mailbox and drops its parked returns, and a later one is remembered as unchanged rather than parked.
func TestAReturnForARemovedAccountsMailboxKeepsNoText(t *testing.T) {
	server := newFakeServer()
	mailbox, other := strings.Repeat("A", 43), strings.Repeat("B", 43)
	returnFor := func(job, mailbox string) string {
		return `{"jobID":"` + job + `","kind":"reminder_return.v1","mailboxID":"` + mailbox + `","returnedAt":"2026-10-30T15:00:00Z","rfcMessageIDs":["<a@x.test>"],"sender":"Ada","subject":"Plans","threadID":"t1"}`
	}
	d := openDevice(t)
	d.exec(t, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
        VALUES ('acc-node', 'node_backed', 'node', '`+node+`', '`+mailbox+`', 'p', 1, 0)`)
	// Parked returns: one for the account's mailbox (the shape this build can't hold), one for another device's.
	d.exec(t, `INSERT INTO core_user_record_remote (kind, record_id, revision, deleted, parked_payload) VALUES
        ('reminder_return.v1', 'job-parked', 1, 0, CAST('`+strings.Replace(returnFor("job-parked", mailbox), `"jobID"`, `"future":1,"jobID"`, 1)+`' AS BLOB)),
        ('reminder_return.v1', 'job-other', 2, 0, CAST('`+returnFor("job-other", other)+`' AS BLOB))`)
	purge, _ := json.Marshal(map[string]any{"kind": "PurgeAccountMail", "accountID": "acc-node", "expectedNodeGeneration": 1})
	if _, err := d.db.ApplyOps(ctx, sqlite.FamilyJournal, []json.RawMessage{purge}, func() time.Time { return time.Unix(5000, 0) }); err != nil {
		t.Fatal(err)
	}
	d.exec(t, `DELETE FROM account_mail_sources WHERE account_id = 'acc-node'`)
	row := func(query string) map[string]any {
		t.Helper()
		rows, err := d.db.DumpRows(ctx, query)
		if err != nil || len(rows) != 1 {
			t.Fatalf("%v, %v", rows, err)
		}
		return rows[0]
	}
	got := row(`SELECT
            (SELECT COUNT(*) FROM core_reminder_removed_mailboxes WHERE logical_mailbox_id = '` + mailbox + `') AS removed,
            (SELECT COUNT(*) FROM core_user_record_remote WHERE record_id = 'job-parked') AS here,
            (SELECT COUNT(*) FROM core_user_record_remote WHERE record_id = 'job-other' AND parked_payload IS NOT NULL) AS other`)
	if got["removed"] != int64(1) || got["here"] != int64(0) || got["other"] != int64(1) {
		t.Fatalf("removed mailbox, its parked return, another mailbox's: %v", got)
	}

	if _, err := server.putAsOther(ctx, triage.ReminderReturnRecordKind, "job-1", "op-return", []byte(returnFor("job-1", mailbox))); err != nil {
		t.Fatal(err)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server))
	if got := row(`SELECT revision, parked_payload FROM core_user_record_remote
            WHERE kind = 'reminder_return.v1' AND record_id = 'job-1'`); got["revision"] != int64(1) || got["parked_payload"] != nil {
		t.Fatalf("the removed mailbox's return was kept with its text: %v", got)
	}
	if got := d.defs(t).ReminderReturns; len(got) != 0 {
		t.Fatalf("returns %+v", got)
	}
}

// While the host hasn't answered a first-upload request, the passes don't pull the whole history again: the shared
// cursor is rewound once, by the pass that asks.
func TestAnUnansweredHostRequestRewindsTheCursorOnce(t *testing.T) {
	server := newFakeServer()
	if _, err := server.putAsOther(ctx, "template.v1", "from-other", "op-other", payload("theirs")); err != nil {
		t.Fatal(err)
	}
	d := openDevice(t)
	if report := d.engine.Sync(ctx, target(server)); report.Failed {
		t.Fatalf("report %+v", report)
	}
	before := server.pullsFromStart()
	// The host registers its kind after the cursor moved past the record.
	if _, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: "template.v1", Active: true}}); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		d.engine.RequestSync()
		report := d.engine.Sync(ctx, target(server))
		if report.Failed || !slices.Equal(report.WaitingKinds, []string{"template.v1"}) {
			t.Fatalf("report %+v", report)
		}
	}
	if rewinds := server.pullsFromStart() - before; rewinds != 1 {
		t.Fatalf("5 passes with the host's answer outstanding pulled from the start %d times", rewinds)
	}
	entries, _, _ := d.db.HostUserRecordEntries(ctx, []string{"template.v1"}, 100)
	var kinds []string
	for _, e := range entries {
		kinds = append(kinds, e.Entry)
	}
	if !slices.Equal(kinds, []string{"record", "initialUpload"}) {
		t.Fatalf("entries %v", kinds)
	}
}

// #82: mail_rule_apply.v1 is the core's: one consumer whatever an older build registered as the host's, active
// exactly when mail_rule.v1 is.
func TestApplyRequestsFollowTheRulesKind(t *testing.T) {
	ctx := context.Background()
	db := openDevice(t).db
	if err := db.ExecForTest(ctx, `INSERT INTO core_user_record_kinds (kind, active, host) VALUES (?, 1, 1)`, rules.ApplyRecordKind); err != nil {
		t.Fatal(err)
	}
	activity := func() (bool, int) {
		t.Helper()
		consumers, err := StoreConsumers(ctx, db, sqlite.UserRecordNode{ID: "node-a", Personal: true})
		if err != nil {
			t.Fatal(err)
		}
		count, active := 0, false
		for _, c := range consumers {
			if c.Kind() == rules.ApplyRecordKind {
				count++
				active = c.(StoreConsumer).active
			}
		}
		return active, count
	}
	if active, count := activity(); !active || count != 1 {
		t.Fatalf("apply consumers = %d, active %v; want one, active", count, active)
	}
	if _, err := db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: rules.RecordKind, Active: false}}); err != nil {
		t.Fatal(err)
	}
	if active, count := activity(); active || count != 1 {
		t.Fatalf("with rules off: apply consumers = %d, active %v; want one, inactive", count, active)
	}
}
