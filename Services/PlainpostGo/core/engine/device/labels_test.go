package device

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// P4-f1b: the held rule actions a host records (Apply to existing mail, Block: RecordRuleActions) run once, on
// the core's journal, under the keys a sync pass would use; an Undo inside the window cancels them.

func moveCommands(f *fixture) int {
	n := 0
	for _, c := range f.server.Commands() {
		if strings.Contains(c, "MOVE") {
			n++
		}
	}
	return n
}

func TestRecordedRuleActionsRunOnceOnTheServer(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(
		rawMessage("<skip@example.test>", "news@example.test", "News", "x"),
		rawMessage("<junk@example.test>", "spam@example.test", "Spam", "x"),
		rawMessage("<read@example.test>", "fyi@example.test", "FYI", "x"))}, nil)
	ctx := context.Background()
	skip := identity.CanonicalMessageID(testAccount, "<skip@example.test>")
	junk := identity.CanonicalMessageID(testAccount, "<junk@example.test>")
	read := identity.CanonicalMessageID(testAccount, "<read@example.test>")
	record := func(id string, actions ...string) []sqlite.RecordedRuleAction {
		t.Helper()
		records, missing, seq, err := f.store.RecordRuleActions(ctx, sqlite.RuleActionsRequest{MessageID: id, AccountID: testAccount,
			Actions: actions, SourceRuleIDs: []string{"rule_1"}, JunkAvailable: true})
		if err != nil || missing {
			t.Fatalf("RecordRuleActions %v %v", err, missing)
		}
		if len(records) > 0 && seq == 0 {
			t.Fatal("no change logged")
		}
		return records
	}
	if r := record(skip, "skipInbox"); len(r) != 1 || len(r[0].JobIDs) != 1 {
		t.Fatalf("records %+v", r)
	}
	// Junk wins over Skip Inbox.
	if r := record(junk, "skipInbox", "moveToJunk"); len(r) != 1 || r[0].Action != "moveToJunk" {
		t.Fatalf("records %+v", r)
	}
	if r := record(read, "markAsRead", "suppressNotification"); len(r) != 2 || len(r[1].JobIDs) != 0 {
		t.Fatalf("records %+v", r)
	}
	if f.count(`SELECT is_seen FROM messages WHERE id = ?`, read) != 1 || f.count(`SELECT count(*) FROM message_seen_intents WHERE message_id = ?`, read) != 1 {
		t.Fatal("Mark as Read not written locally")
	}
	// Recorded again: nothing new (the first time only).
	if r := record(skip, "skipInbox"); len(r) != 0 {
		t.Fatalf("recorded twice: %+v", r)
	}
	// A sync pass before the journal ran queues nothing more: the pass uses the same keys.
	f.sync(Request{})
	f.engine.afterPass(ctx, testAccount)
	if n := f.count(`SELECT count(*) FROM core_mutations`); n != 3 {
		t.Fatalf("jobs = %d, want 3 (two moves, one seen)", n)
	}
	f.engine.RunJournal()
	if serverHas(f, "Archive", "<skip@example.test>") != 1 || serverHas(f, "INBOX", "<skip@example.test>") != 0 {
		t.Fatal("Skip Inbox didn't archive")
	}
	if serverHas(f, "Junk", "<junk@example.test>") != 1 {
		t.Fatal("Move to Junk didn't move")
	}
	if !slices.Contains(serverFlags(f, "INBOX", "<read@example.test>"), `\Seen`) {
		t.Fatal("Mark as Read didn't reach the server")
	}
	moves := moveCommands(f)
	if moves != 2 {
		t.Fatalf("MOVE commands = %d, want 2", moves)
	}
	f.sync(Request{})
	f.engine.afterPass(ctx, testAccount)
	f.engine.RunJournal()
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE state = 'completed'`); n != 3 {
		t.Fatalf("completed jobs = %d", n)
	}
	if moveCommands(f) != moves {
		t.Fatal("a move ran twice")
	}
}

func TestRecordedJunkWithoutJunkFolderIsDropped(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<j@example.test>", "spam@example.test", "Spam", "x"))}, nil)
	id := identity.CanonicalMessageID(testAccount, "<j@example.test>")
	records, missing, _, err := f.store.RecordRuleActions(context.Background(), sqlite.RuleActionsRequest{MessageID: id, AccountID: testAccount,
		Actions: []string{"moveToJunk"}, SourceRuleIDs: []string{"r"}, JunkAvailable: false})
	if err != nil || !missing || len(records) != 0 {
		t.Fatalf("%v %v %+v", err, missing, records)
	}
	if f.count(`SELECT count(*) FROM mail_rule_message_actions`) != 0 || f.count(`SELECT count(*) FROM core_mutations`) != 0 {
		t.Fatal("a Junk move was kept")
	}
}

func TestUndoInsideTheWindowCancelsRecordedMoves(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<u@example.test>", "news@example.test", "News", "x"))}, nil)
	ctx := context.Background()
	id := identity.CanonicalMessageID(testAccount, "<u@example.test>")
	if _, _, _, err := f.store.ApplyRuleRunOps(ctx, []sqlite.RuleRunOp{{Insert: &sqlite.RuleRunInsert{RunID: "run1",
		Items: []sqlite.RuleRunItem{{Ordinal: 0, MessageID: id, AccountID: testAccount, Actions: []string{"skipInbox"}, State: "pending"}}}}}); err != nil {
		t.Fatal(err)
	}
	later := float64(time.Now().Add(time.Hour).UnixNano()) / 1e9
	records, _, _, err := f.store.RecordRuleActions(ctx, sqlite.RuleActionsRequest{MessageID: id, AccountID: testAccount,
		Actions: []string{"skipInbox"}, SourceRuleIDs: []string{"r"}, JunkAvailable: true, AvailableAt: later})
	if err != nil || len(records) != 1 {
		t.Fatal(err)
	}
	changed, _, _, err := f.store.ApplyRuleRunOps(ctx, []sqlite.RuleRunOp{{Finish: &sqlite.RuleRunFinish{RunID: "run1", MessageID: id,
		State: "enqueued", JobIDs: records[0].JobIDs}}, {Finish: &sqlite.RuleRunFinish{RunID: "run1", MessageID: id, State: "enqueued"}}})
	if err != nil || !changed[0] || changed[1] {
		t.Fatalf("finish %v %v", changed, err)
	}
	f.engine.RunJournal()
	if serverHas(f, "INBOX", "<u@example.test>") != 1 {
		t.Fatal("moved inside the Undo window")
	}
	now := float64(time.Now().UnixNano()) / 1e9
	changed, accounts, seq, err := f.store.ApplyRuleRunOps(ctx, []sqlite.RuleRunOp{{Cancel: &sqlite.RuleRunCancel{RunID: "run1", MessageID: id,
		Actions: []string{"skipInbox"}, JobIDs: records[0].JobIDs, Now: now}}})
	if err != nil || !changed[0] || len(accounts) != 1 || seq == 0 {
		t.Fatalf("cancel %v %v %v %v", changed, accounts, seq, err)
	}
	if f.count(`SELECT count(*) FROM mail_rule_message_actions`) != 0 ||
		f.rows(`SELECT state FROM mail_rule_run_items`)[0]["state"] != "cancelled" ||
		f.rows(`SELECT state FROM core_mutations`)[0]["state"] != "cancelled" {
		t.Fatal("cancel left the hold, the item or the job")
	}
	// The hold is gone, so a pass queues nothing; recording it again is a new hold with a fresh job.
	f.engine.afterPass(ctx, testAccount)
	f.engine.RunJournal()
	if serverHas(f, "INBOX", "<u@example.test>") != 1 {
		t.Fatal("a cancelled move ran")
	}
	again, _, _, err := f.store.RecordRuleActions(ctx, sqlite.RuleActionsRequest{MessageID: id, AccountID: testAccount,
		Actions: []string{"skipInbox"}, SourceRuleIDs: []string{"r"}, JunkAvailable: true})
	if err != nil || len(again) != 1 || again[0].JobIDs[0] == records[0].JobIDs[0] {
		t.Fatalf("again %+v %v", again, err)
	}
	f.engine.RunJournal()
	if serverHas(f, "Archive", "<u@example.test>") != 1 {
		t.Fatal("the new hold didn't move")
	}
}

func TestLabelOpsKeepLabelsJSON(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<l1@example.test>", "a@example.test", "x", "x"),
		rawMessage("<l2@example.test>", "a@example.test", "y", "y"))}, nil)
	ctx := context.Background()
	m1 := identity.CanonicalMessageID(testAccount, "<l1@example.test>")
	m2 := identity.CanonicalMessageID(testAccount, "<l2@example.test>")
	labels := func(id string) any {
		return f.rows(`SELECT labels_json FROM messages WHERE id = ?`, id)[0]["labels_json"]
	}
	apply := func(ops ...sqlite.LabelOp) sqlite.LabelWriteResult {
		t.Helper()
		result, err := f.store.ApplyLabelOps(ctx, ops)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	travel := sqlite.LabelRow{ID: "travel", Title: "Travel", NormalizedTitle: "travel", CreatedAt: 1, UpdatedAt: 1}
	trips := sqlite.LabelRow{ID: "trips", Title: "Trips", NormalizedTitle: "trips", ScopeAccountID: testAccount, CreatedAt: 1, UpdatedAt: 1}
	other := sqlite.LabelRow{ID: "other", Title: "Other", NormalizedTitle: "other", ScopeAccountID: "acc_other", CreatedAt: 1, UpdatedAt: 1}
	apply(sqlite.LabelOp{Upsert: &travel}, sqlite.LabelOp{Upsert: &trips}, sqlite.LabelOp{Upsert: &other})
	if f.count(`SELECT synced FROM mail_labels WHERE id = 'travel'`) != 1 {
		t.Fatal("upsert isn't synced")
	}
	// A rule's labels: an out-of-scope or unknown label is skipped.
	result := apply(sqlite.LabelOp{ReplaceRule: &sqlite.RuleLabelReplace{RuleID: "r1", MessageID: m1, LabelIDs: []string{"travel", "other", "nope"}}},
		sqlite.LabelOp{ReplaceRule: &sqlite.RuleLabelReplace{RuleID: "r2", MessageID: m2, LabelIDs: []string{"trips"}}})
	if labels(m1) != `["Travel"]` || labels(m2) != `["Trips"]` || !slices.Equal(result.AccountIDs, []string{testAccount}) || result.Seq == 0 {
		t.Fatalf("after replace: %v %v %+v", labels(m1), labels(m2), result)
	}
	// A rename rebuilds; a save with the same title touches no message.
	renamed := travel
	renamed.Title, renamed.NormalizedTitle = "Voyages", "voyages"
	apply(sqlite.LabelOp{Upsert: &renamed})
	if labels(m1) != `["Voyages"]` {
		t.Fatalf("rename: %v", labels(m1))
	}
	renamed.SmartInboxEnabled, renamed.AutoDone = true, true
	if r := apply(sqlite.LabelOp{Upsert: &renamed}); len(r.AccountIDs) != 0 || r.Seq != 0 {
		t.Fatalf("a same-title save touched messages: %+v", r)
	}
	if f.rows(`SELECT auto_done_since FROM mail_labels WHERE id = 'travel'`)[0]["auto_done_since"] == nil {
		t.Fatal("the Auto Done trigger didn't run")
	}
	// Merge: trips' assignments go to travel, trips goes and is logged.
	apply(sqlite.LabelOp{Merge: &[2]string{"trips", "travel"}})
	if labels(m2) != `["Voyages"]` || f.count(`SELECT count(*) FROM mail_labels WHERE id = 'trips'`) != 0 {
		t.Fatalf("merge: %v", labels(m2))
	}
	if f.count(`SELECT count(*) FROM message_label_assignments WHERE label_id = 'travel' AND source_kind = 'rule' AND source_id = 'r2'`) != 1 {
		t.Fatal("merge lost the rule assignment")
	}
	// Drop one rule's labels, then delete the label.
	apply(sqlite.LabelOp{DropRule: &sqlite.RuleLabelDrop{RuleID: "r2", AllLabels: true}})
	if labels(m2) != `[]` || labels(m1) != `["Voyages"]` {
		t.Fatalf("drop: %v %v", labels(m1), labels(m2))
	}
	apply(sqlite.LabelOp{DropRule: &sqlite.RuleLabelDrop{RuleID: "r1", LabelIDs: []string{"other"}}})
	if labels(m1) != `["Voyages"]` {
		t.Fatal("dropping another label removed this one")
	}
	apply(sqlite.LabelOp{DeleteID: "travel"}, sqlite.LabelOp{DeleteID: "never-there"})
	if labels(m1) != `[]` || f.count(`SELECT count(*) FROM message_label_assignments`) != 0 {
		t.Fatalf("delete: %v", labels(m1))
	}
	deleted := f.rows(`SELECT ids FROM core_changes WHERE kind = 'labelDeleted' ORDER BY seq`)
	if len(deleted) != 2 || deleted[0]["ids"] != `["trips"]` || deleted[1]["ids"] != `["travel"]` {
		t.Fatalf("labelDeleted log %v", deleted)
	}
	// All or nothing: a refused op rolls the batch back.
	fresh := sqlite.LabelRow{ID: "fresh", Title: "Fresh", NormalizedTitle: "fresh", CreatedAt: 1, UpdatedAt: 1}
	if _, err := f.store.ApplyLabelOps(ctx, []sqlite.LabelOp{{Upsert: &fresh}, {Merge: &[2]string{"fresh", "missing"}}}); err == nil {
		t.Fatal("merge into a missing label accepted")
	}
	if f.count(`SELECT count(*) FROM mail_labels WHERE id = 'fresh'`) != 0 {
		t.Fatal("the refused batch kept its first op")
	}
}
