package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// A Direct account's snoozes on the device (P6-d1g): a snoozed conversation is hidden from every Inbox list until
// its snooze ends, and each end shows it again, recording a return when the policy says so.

const snoozeAccount = "acc_snooze"

var snoozeNow = time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)

// seedSnoozeMail stores two conversations in the account's Inbox: t1 (m1, m2, and the user's reply s1 in Sent) and
// t2 (m3), plus another account's message in t1's thread ID (o1).
func seedSnoozeMail(t *testing.T, db *DB) {
	t.Helper()
	ctx := context.Background()
	if err := db.ExecScript(ctx, `
        INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES
            ('mb1', 'acc_snooze', 'Inbox', 'INBOX', NULL), ('mb2', 'acc_snooze', 'Sent', 'Sent', '\Sent');
        INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, sent_at, rfc_message_id) VALUES
            ('m1', 'acc_snooze', 't1', 'ada@example.test', 'Plans', 'p', 'primary', 'INBOX', 100, '<a@x.test>'),
            ('m2', 'acc_snooze', 't1', 'bob@example.test', 'Re: Plans', 'p', 'primary', 'INBOX', 200, 'b@x.test'),
            ('s1', 'acc_snooze', 't1', 'me@example.test', 'Re: Plans', 'p', 'primary', 'Sent', 150, '<s@x.test>'),
            ('m3', 'acc_snooze', 't2', 'cy@example.test', 'Other', 'p', 'primary', 'INBOX', 300, '<c@x.test>'),
            ('o1', 'acc_other', 't1', 'ada@example.test', 'Plans', 'p', 'primary', 'INBOX', 400, '<o@x.test>');
        INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES
            ('acc_snooze', 'INBOX', 1, 1, 'm1'), ('acc_snooze', 'INBOX', 1, 2, 'm2'), ('acc_snooze', 'Sent', 1, 1, 's1'),
            ('acc_snooze', 'INBOX', 1, 3, 'm3'), ('acc_other', 'INBOX', 1, 1, 'o1');`); err != nil {
		t.Fatal(err)
	}
}

func snoozeJob(t *testing.T, id, kind, messageID, mode string, due time.Time) Job {
	t.Helper()
	payload, err := snooze.EncodeReturnPayload(snooze.ReturnPayload{MessageID: messageID, Subject: "Plans", Sender: "Ada", Mode: mode}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return Job{ID: id, Kind: kind, AccountID: snoozeAccount, DueAt: due, Payload: payload}
}

func inboxIDs(t *testing.T, db *DB) []string {
	t.Helper()
	rows, err := db.MailboxPage(context.Background(), store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts(), Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	slices.Sort(ids)
	return ids
}

func TestADirectSnoozeHidesItsConversationFromTheInboxUntilItEnds(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	seedSnoozeMail(t, db)
	before, err := db.MailboxCount(ctx, store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts()})
	if err != nil {
		t.Fatal(err)
	}
	job := snoozeJob(t, "job-1", JobKindDirectSnooze, "m2", snooze.SnoozeModeStandard, snoozeNow.Add(time.Hour))
	stored, created, seq, err := db.ScheduleDirectSnooze(ctx, job, []string{" Me@Example.test "}, false, snoozeNow)
	if err != nil || !created || seq == 0 || stored.State != JobScheduled {
		t.Fatalf("schedule: %+v %v %d %v", stored, created, seq, err)
	}
	// The conversation (m1, m2 and the Sent reply) leaves the Inbox lists; t2 and the other account's t1 stay.
	if got := inboxIDs(t, db); !reflect.DeepEqual(got, []string{"m3", "o1"}) {
		t.Fatalf("inbox while snoozed: %v", got)
	}
	count, err := db.MailboxCount(ctx, store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts()})
	if err != nil || count != before-2 {
		t.Fatalf("count %d (was %d): %v", count, before, err)
	}
	unread, err := db.UnreadConversationCount(ctx, "INBOX", store.AllAccounts(), "")
	if err != nil || unread != 2 {
		t.Fatalf("unread conversations %d: %v", unread, err)
	}
	// Other folders still list it.
	sent, err := db.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListMailbox, Path: "Sent", Accounts: store.AllAccounts(), Limit: 10})
	if err != nil || len(sent) != 1 {
		t.Fatalf("sent: %v %v", sent, err)
	}
	live, err := db.DirectSnoozes(ctx, DirectSnoozeFilter{AccountID: snoozeAccount})
	if err != nil || len(live) != 1 || live[0].ConversationKey != "t1" || !reflect.DeepEqual(live[0].OwnAddresses, []string{"me@example.test"}) {
		t.Fatalf("live: %+v %v", live, err)
	}
	if refs := live[0].Refs; len(refs) != 3 || refs[0].MessageID != "m1" || refs[1].MessageID != "s1" || refs[2].MessageID != "m2" {
		t.Fatalf("refs oldest first: %+v", refs)
	}
	// A replay answers the stored job and changes nothing.
	if _, created, seq, err := db.ScheduleDirectSnooze(ctx, job, nil, false, snoozeNow.Add(time.Minute)); err != nil || created || seq != 0 {
		t.Fatalf("replay: %v %d %v", created, seq, err)
	}

	end, err := db.EndDirectSnooze(ctx, "job-1", snooze.LocalEndDue, nil, snoozeNow.Add(time.Hour+1500*time.Millisecond))
	if err != nil || !end.Ended || end.End != snooze.LocalEndDue || !end.Outcome.Notify || !end.Recorded || end.Seq == 0 {
		t.Fatalf("end: %+v %v", end, err)
	}
	if got := inboxIDs(t, db); !reflect.DeepEqual(got, []string{"m1", "m2", "m3", "o1"}) {
		t.Fatalf("inbox after the return: %v", got)
	}
	returns, err := storedReturns(ctx, db.db)
	if err != nil || len(returns) != 1 {
		t.Fatalf("returns: %+v %v", returns, err)
	}
	want := StoredReminderReturn{JobID: "job-1", AccountID: snoozeAccount, RFCMessageIDs: []string{"<a@x.test>", "<s@x.test>", "<b@x.test>"},
		Subject: "Plans", Sender: "Ada", ReturnedAt: TimeSeconds(snoozeNow.Add(time.Hour + time.Second))}
	if !reflect.DeepEqual(returns[0], want) {
		t.Fatalf("return %+v, want %+v", returns[0], want)
	}
	stored, _, _ = db.LoadJob(ctx, "job-1")
	if stored.State != JobDone {
		t.Fatalf("job %s", stored.State)
	}
	if live, _ := db.DirectSnoozes(ctx, DirectSnoozeFilter{}); len(live) != 0 {
		t.Fatalf("still live: %+v", live)
	}
	changes, err := db.ChangesSince(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, c := range changes {
		kinds = append(kinds, c.Kind)
	}
	for _, kind := range []string{store.ChangeMailboxChanged, ChangeDirectSnoozes, ChangeDefinitionsChanged} {
		if !slices.Contains(kinds, kind) {
			t.Fatalf("no %s change in %v", kind, kinds)
		}
	}
}

func TestADirectSnoozeOfAMessageTheStoreLacksIsRefusedUnlessPulledBack(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	seedSnoozeMail(t, db)
	job := snoozeJob(t, "job-x", JobKindDirectSnooze, "m-missing", "", snoozeNow.Add(time.Hour))
	if _, _, _, err := db.ScheduleDirectSnooze(ctx, job, nil, false, snoozeNow); !errors.Is(err, ErrSnoozeMessageNotFound) {
		t.Fatalf("missing message: %v", err)
	}
	if _, found, _ := db.LoadJob(ctx, "job-x"); found {
		t.Fatal("a refused snooze left its job")
	}
	// Another account's message isn't the account's.
	other := snoozeJob(t, "job-o", JobKindDirectSnooze, "o1", "", snoozeNow.Add(time.Hour))
	if _, _, _, err := db.ScheduleDirectSnooze(ctx, other, nil, false, snoozeNow); !errors.Is(err, ErrSnoozeMessageNotFound) {
		t.Fatalf("other account's message: %v", err)
	}
	// A pulled-back job is kept unbound, hides nothing, and binds once its mail arrives.
	if _, created, _, err := db.ScheduleDirectSnooze(ctx, job, nil, true, snoozeNow); err != nil || !created {
		t.Fatalf("adopt: %v %v", created, err)
	}
	if got := inboxIDs(t, db); len(got) != 4 {
		t.Fatalf("an unbound snooze hid %v", got)
	}
	if err := db.ExecScript(ctx, `
        INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, sent_at, rfc_message_id)
            VALUES ('m-missing', 'acc_snooze', 't9', 'dee@example.test', 'Late', 'p', 'primary', 'INBOX', 500, '<d@x.test>');
        INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES ('acc_snooze', 'INBOX', 1, 9, 'm-missing');`); err != nil {
		t.Fatal(err)
	}
	woken, bound, seq, err := db.DirectSnoozePass(ctx, snoozeNow)
	if err != nil || len(woken) != 0 || !reflect.DeepEqual(bound, []string{snoozeAccount}) || seq == 0 {
		t.Fatalf("pass: %v %v %d %v", woken, bound, seq, err)
	}
	if got := inboxIDs(t, db); slices.Contains(got, "m-missing") {
		t.Fatalf("bound snooze didn't hide: %v", got)
	}
}

func TestADirectSnoozeCancelledShowsItsMailWithoutARecord(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	seedSnoozeMail(t, db)
	if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, "job-1", JobKindDirectSnooze, "m1", "", snoozeNow.Add(time.Hour)), nil, false, snoozeNow); err != nil {
		t.Fatal(err)
	}
	// The same conversation snoozed again (Change Time as a new job before the old one's cancel): the cancel of
	// one leaves it hidden while the other holds it.
	if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, "job-2", JobKindDirectSnooze, "m1", "", snoozeNow.Add(2*time.Hour)), nil, false, snoozeNow); err != nil {
		t.Fatal(err)
	}
	end, err := db.EndDirectSnooze(ctx, "job-1", snooze.LocalEndCancel, nil, snoozeNow)
	if err != nil || !end.Ended || end.Recorded || end.Outcome.Notify {
		t.Fatalf("cancel: %+v %v", end, err)
	}
	if got := inboxIDs(t, db); !reflect.DeepEqual(got, []string{"m3", "o1"}) {
		t.Fatalf("job-2 still holds t1: %v", got)
	}
	if _, found, _ := db.LoadJob(ctx, "job-1"); found {
		t.Fatal("a cancelled snooze kept its job")
	}
	// The store's plain CancelJob ends a snooze's rows too.
	if cancelled, _, err := db.CancelJob(ctx, "job-2"); err != nil || !cancelled {
		t.Fatalf("CancelJob: %v %v", cancelled, err)
	}
	if got := inboxIDs(t, db); len(got) != 4 {
		t.Fatalf("after both cancels: %v", got)
	}
	if returns, _ := storedReturns(ctx, db.db); len(returns) != 0 {
		t.Fatalf("a cancel recorded %+v", returns)
	}
	// A running or finished job isn't cancelled.
	if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, "job-3", JobKindDirectSnooze, "m1", "", snoozeNow.Add(time.Hour)), nil, false, snoozeNow); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EndDirectSnooze(ctx, "job-3", snooze.LocalEndDue, nil, snoozeNow.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if end, err := db.EndDirectSnooze(ctx, "job-3", snooze.LocalEndCancel, nil, snoozeNow.Add(time.Hour)); err != nil || end.Ended || end.State != JobDone {
		t.Fatalf("cancel after the return: %+v %v", end, err)
	}
}

func TestADirectSnoozeSwitchEnds(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	seedSnoozeMail(t, db)
	if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, "job-1", JobKindDirectSnooze, "m1", "", snoozeNow.Add(time.Hour)), nil, false, snoozeNow); err != nil {
		t.Fatal(err)
	}
	handed, err := db.EndDirectSnooze(ctx, "job-1", snooze.LocalEndHandedOff, nil, snoozeNow)
	if err != nil || !handed.Ended || handed.Recorded || handed.Outcome.Notify || len(handed.Shown) != 3 {
		t.Fatalf("handed off: %+v %v", handed, err)
	}
	if _, found, _ := db.LoadJob(ctx, "job-1"); found {
		t.Fatal("a handed-off snooze kept its job")
	}
	// A Node job due at a pull-back returns here with no local job: its record comes from the payload.
	fallback := snoozeJob(t, "pb-1", JobKindDirectRemind, "m3", snooze.SnoozeModeIfNoReply, snoozeNow.Add(-time.Minute))
	now, err := db.EndDirectSnooze(ctx, "pb-1", snooze.LocalEndReturnedNow, &fallback, snoozeNow)
	if err != nil || !now.Ended || !now.Recorded || !now.Outcome.Notify {
		t.Fatalf("returned now: %+v %v", now, err)
	}
	returns, _ := storedReturns(ctx, db.db)
	if len(returns) != 1 || returns[0].JobID != "pb-1" || !reflect.DeepEqual(returns[0].RFCMessageIDs, []string{"<c@x.test>"}) {
		t.Fatalf("returns %+v", returns)
	}
}

func TestADirectSnoozeWakesOnAReplyAsTheNodeDoes(t *testing.T) {
	type arrival struct {
		name, from, folder string
		rfc                string
		held               bool
		auto               bool
		mode               string
		wakes              bool
	}
	for _, c := range []arrival{
		{name: "reply", from: "bob@example.test", folder: "INBOX", rfc: "<r@x.test>", mode: snooze.SnoozeModeStandard, wakes: true},
		{name: "if_no_reply", from: "bob@example.test", folder: "INBOX", rfc: "<r@x.test>", mode: snooze.SnoozeModeIfNoReply, wakes: true},
		{name: "regardless", from: "bob@example.test", folder: "INBOX", rfc: "<r@x.test>", mode: snooze.SnoozeModeRegardless},
		{name: "own address", from: "ME@example.test", folder: "INBOX", rfc: "<r@x.test>", mode: snooze.SnoozeModeStandard},
		{name: "in Sent", from: "bob@example.test", folder: "Sent", rfc: "<r@x.test>", mode: snooze.SnoozeModeStandard},
		{name: "rule-held", from: "bob@example.test", folder: "INBOX", rfc: "<r@x.test>", held: true, mode: snooze.SnoozeModeStandard},
		{name: "a copy of a snoozed message", from: "ada@example.test", folder: "INBOX", rfc: "<a@x.test>", mode: snooze.SnoozeModeStandard},
		{name: "no Message-ID", from: "bob@example.test", folder: "INBOX", rfc: "", mode: snooze.SnoozeModeStandard, wakes: true},
		// CAL-7: an out-of-office reply is no reply.
		{name: "auto-submitted", from: "bob@example.test", folder: "INBOX", rfc: "<r@x.test>", auto: true, mode: snooze.SnoozeModeStandard},
		{name: "auto-submitted if_no_reply", from: "bob@example.test", folder: "INBOX", rfc: "<r@x.test>", auto: true, mode: snooze.SnoozeModeIfNoReply},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			db := openStore(t, t.TempDir(), store.Writer)
			seedSnoozeMail(t, db)
			kind := JobKindDirectSnooze
			if c.mode != snooze.SnoozeModeStandard {
				kind = JobKindDirectRemind
			}
			if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, "job-1", kind, "m1", c.mode, snoozeNow.Add(time.Hour)),
				[]string{"me@example.test"}, false, snoozeNow); err != nil {
				t.Fatal(err)
			}
			var rfc any
			if c.rfc != "" {
				rfc = c.rfc
			}
			if err := db.ExecForTest(ctx, `INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category,
                mailbox_path, sent_at, rfc_message_id) VALUES ('r1', 'acc_snooze', 't1', ?, 'Re: Plans', 'p', 'primary', ?, 600, ?)`,
				c.from, c.folder, rfc); err != nil {
				t.Fatal(err)
			}
			if err := db.ExecForTest(ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
                VALUES ('acc_snooze', ?, 1, 60, 'r1')`, c.folder); err != nil {
				t.Fatal(err)
			}
			if c.auto {
				if err := db.ExecForTest(ctx, `UPDATE messages SET auto_submitted = 1 WHERE id = 'r1'`); err != nil {
					t.Fatal(err)
				}
			}
			if c.held {
				if err := db.ExecForTest(ctx, `INSERT INTO mail_rule_message_actions (account_id, message_id, source_rule_ids_json, action, created_at)
                    VALUES ('acc_snooze', 'r1', '["rule-1"]', 'moveToJunk', 1)`); err != nil {
					t.Fatal(err)
				}
			}
			woken, _, _, err := db.DirectSnoozePass(ctx, snoozeNow.Add(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			if got := len(woken) == 1; got != c.wakes {
				t.Fatalf("woken %v, want wakes %v", woken, c.wakes)
			}
			job, _, _ := db.LoadJob(ctx, "job-1")
			if c.wakes != job.RunAt.Equal(snoozeNow.Add(time.Minute)) {
				t.Fatalf("run at %v", job.RunAt)
			}
			if !c.wakes {
				return
			}
			end, err := db.EndDirectSnooze(ctx, "job-1", snooze.LocalEndDue, nil, snoozeNow.Add(time.Minute))
			if err != nil || end.End != snooze.LocalEndReply || end.Recorded || end.Outcome.Notify {
				t.Fatalf("a woken snooze's run: %+v %v", end, err)
			}
			// A second pass wakes nothing more.
			if woken, _, _, _ := db.DirectSnoozePass(ctx, snoozeNow.Add(2*time.Minute)); len(woken) != 0 {
				t.Fatalf("woken again: %v", woken)
			}
		})
	}
}

func TestADirectSnoozeOfAConversationTooLongIsRefused(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	if err := db.ExecScript(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 501)
        INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, sent_at)
        SELECT 'm' || i, 'acc_snooze', 'long', 'a@example.test', 'Long', 'p', 'primary', 'INBOX', i FROM n;`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, "job-1", JobKindDirectSnooze, "m1", "", snoozeNow.Add(time.Hour)), nil, false, snoozeNow); !errors.Is(err, ErrSnoozeTooLong) {
		t.Fatalf("501 messages: %v", err)
	}
}

func TestDirectSnoozesGoWithTheirAccount(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	seedSnoozeMail(t, db)
	if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, "job-1", JobKindDirectSnooze, "m1", "", snoozeNow.Add(time.Hour)), nil, false, snoozeNow); err != nil {
		t.Fatal(err)
	}
	if err := applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": snoozeAccount}, nil); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"core_direct_snoozes", "core_direct_snoozed_messages", "core_jobs"} {
		var n int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s: %d %v", table, n, err)
		}
	}
}

func TestDirectSnoozesAreCarriedOverASchemaBump(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	seedSnoozeMail(t, db)
	if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, "job-1", JobKindDirectSnooze, "m1", "", snoozeNow.Add(time.Hour)), nil, false, snoozeNow); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db.db, `PRAGMA user_version = 13`)
	_ = db.Close()

	db = openStore(t, dir, store.Writer)
	if !db.WasReset() {
		t.Fatal("a schema 13 file wasn't started over")
	}
	live, err := db.DirectSnoozes(ctx, DirectSnoozeFilter{})
	if err != nil || len(live) != 1 || live[0].ConversationKey != "t1" || len(live[0].Refs) != 3 {
		t.Fatalf("carried snoozes = %+v %v", live, err)
	}
	// The messages resync; the snooze still holds them out of the Inbox once they are back.
	seedSnoozeMail(t, db)
	if got := inboxIDs(t, db); !reflect.DeepEqual(got, []string{"m3", "o1"}) {
		t.Fatalf("inbox after the bump: %v", got)
	}
}

// A schema 13 file (P6-j's, before these tables) carries its jobs into 14; its snoozes table is simply absent.
func TestASchema13FileCarriesOverWithoutSnoozeTables(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	mustExec(t, db.db, `INSERT INTO core_jobs (id, kind, account_id, due_at, run_at, payload_json, state, attempts, created_at)
        VALUES ('job-1', 'undoSend', 'acc', 100, 100, '{}', 'scheduled', 0, 90)`)
	mustExec(t, db.db, `DROP TABLE core_direct_snoozed_messages`)
	mustExec(t, db.db, `DROP TABLE core_direct_snoozes`)
	mustExec(t, db.db, `PRAGMA user_version = 13`)
	_ = db.Close()

	db = openStore(t, dir, store.Writer)
	if _, found, err := db.LoadJob(ctx, "job-1"); err != nil || !found {
		t.Fatalf("job: %v %v", found, err)
	}
	if live, err := db.DirectSnoozes(ctx, DirectSnoozeFilter{}); err != nil || len(live) != 0 {
		t.Fatalf("snoozes: %+v %v", live, err)
	}
}

// The Inbox's unread badge (FolderUnreadCounts) leaves a snoozed conversation out as the Inbox lists do; other
// folders still count it.
func TestADirectSnoozeLeavesTheInboxUnreadBadge(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	seedSnoozeMail(t, db)
	before, err := db.FolderUnreadCounts(ctx, snoozeAccount)
	if err != nil || before["INBOX"] != 3 || before["Sent"] != 1 {
		t.Fatalf("before: %v %v", before, err)
	}
	if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, "job-1", JobKindDirectSnooze, "m2", "", snoozeNow.Add(time.Hour)), nil, false, snoozeNow); err != nil {
		t.Fatal(err)
	}
	during, err := db.FolderUnreadCounts(ctx, snoozeAccount)
	if err != nil || during["INBOX"] != 1 || during["Sent"] != 1 {
		t.Fatalf("while snoozed: %v %v", during, err)
	}
	if _, err := db.EndDirectSnooze(ctx, "job-1", snooze.LocalEndDue, nil, snoozeNow.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if after, err := db.FolderUnreadCounts(ctx, snoozeAccount); err != nil || after["INBOX"] != 3 {
		t.Fatalf("after: %v %v", after, err)
	}
}

// A return at its time asks the rules first, as the Node's does (SnoozeReturnSilenced): a rule that silences or
// junks the conversation's newest message keeps the reminder silent, and the return is still recorded.
func TestADirectSnoozeReturnABlockRuleSilencesIsRecordedWithoutAnAlert(t *testing.T) {
	for _, action := range []string{"suppressNotification", "moveToJunk"} {
		t.Run(action, func(t *testing.T) {
			ctx := context.Background()
			db := openStore(t, t.TempDir(), store.Writer)
			seedSnoozeMail(t, db)
			for _, id := range []string{"job-1", "job-2"} {
				if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, id, JobKindDirectSnooze, "m2", "", snoozeNow.Add(time.Hour)), nil, false, snoozeNow); err != nil {
					t.Fatal(err)
				}
			}
			// The user blocks Bob while it is snoozed (a rule run records the action on m2).
			if err := db.ExecScript(ctx, `INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at)
                VALUES ('m2', 'acc_snooze', '`+action+`', '["r1"]', 1)`); err != nil {
				t.Fatal(err)
			}
			end, err := db.EndDirectSnooze(ctx, "job-1", snooze.LocalEndDue, nil, snoozeNow.Add(time.Hour))
			if err != nil || !end.Ended || end.Outcome.Notify || !end.Recorded {
				t.Fatalf("silenced return: %+v %v", end, err)
			}
			// A released hold silences nothing.
			if _, err := db.db.ExecContext(ctx, `UPDATE mail_rule_message_actions SET released_at = 2`); err != nil {
				t.Fatal(err)
			}
			if end, err := db.EndDirectSnooze(ctx, "job-2", snooze.LocalEndReturnedNow, nil, snoozeNow.Add(time.Hour)); err != nil || !end.Outcome.Notify {
				t.Fatalf("released: %+v %v", end, err)
			}
		})
	}
}

// A snooze whose messages were all deleted meanwhile ends silently with no record, as a Node return whose folder
// holds none of them does.
func TestADirectSnoozeOfDeletedMailEndsSilently(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	seedSnoozeMail(t, db)
	if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, "job-1", JobKindDirectSnooze, "m3", "", snoozeNow.Add(time.Hour)), nil, false, snoozeNow); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `UPDATE messages SET is_deleted = 1 WHERE id = 'm3'`); err != nil {
		t.Fatal(err)
	}
	end, err := db.EndDirectSnooze(ctx, "job-1", snooze.LocalEndDue, nil, snoozeNow.Add(time.Hour))
	if err != nil || !end.Ended || end.Outcome.Notify || end.Recorded {
		t.Fatalf("end: %+v %v", end, err)
	}
	if returns, _ := storedReturns(ctx, db.db); len(returns) != 0 {
		t.Fatalf("recorded %+v", returns)
	}
	if job, _, _ := db.LoadJob(ctx, "job-1"); job.State != JobDone {
		t.Fatalf("job: %+v", job)
	}
}

// Every return marks the conversation's newest message in the Inbox unread, as the Node's markNewestUnread does: at
// its time, a reply's wake, Unsnooze or Remove Reminder, a switch's return now, and a return a block rule silences.
// A hand-off leaves the flags to the Node, and a snooze whose mail is gone marks nothing.
func TestADirectSnoozeReturnMarksTheNewestInboxMessageUnread(t *testing.T) {
	cases := []struct {
		name    string
		end     snooze.LocalEnd
		prepare string
		want    string
	}{
		{name: "due", end: snooze.LocalEndDue, want: "m2"},
		{name: "reply", end: snooze.LocalEndDue, prepare: `UPDATE core_direct_snoozes SET early_wake = 1, wake_reason = 'reply'`, want: "m2"},
		{name: "cancel", end: snooze.LocalEndCancel, want: "m2"},
		{name: "returnedNow", end: snooze.LocalEndReturnedNow, want: "m2"},
		{name: "silenced", end: snooze.LocalEndDue, prepare: `INSERT INTO mail_rule_message_actions (message_id, account_id, action,
            source_rule_ids_json, created_at) VALUES ('m2', 'acc_snooze', 'suppressNotification', '["r1"]', 1)`, want: "m2"},
		{name: "newest deleted", end: snooze.LocalEndDue, prepare: `UPDATE messages SET is_deleted = 1 WHERE id = 'm2'`, want: "m1"},
		{name: "all deleted", end: snooze.LocalEndDue, prepare: `UPDATE messages SET is_deleted = 1 WHERE id IN ('m1', 'm2', 's1')`},
		{name: "handed off", end: snooze.LocalEndHandedOff},
		{name: "account on a Node", end: snooze.LocalEndDue, prepare: `INSERT INTO account_mail_sources (account_id, kind, mode, node_id,
            logical_mailbox_id, provider_identity, generation, mode_changed_at)
            VALUES ('acc_snooze', 'node_backed', 'node', 'node1', 'lm_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'p', 2, 1)`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := openStore(t, t.TempDir(), store.Writer)
			seedSnoozeMail(t, db)
			if err := db.ExecScript(ctx, `UPDATE messages SET is_seen = 1`); err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, "job-1", JobKindDirectSnooze, "m1", "", snoozeNow.Add(time.Hour)), nil, false, snoozeNow); err != nil {
				t.Fatal(err)
			}
			if tc.prepare != "" {
				if err := db.ExecScript(ctx, tc.prepare); err != nil {
					t.Fatal(err)
				}
			}
			end, err := db.EndDirectSnooze(ctx, "job-1", tc.end, nil, snoozeNow.Add(time.Hour))
			if err != nil || !end.Ended || end.MarkedUnread != tc.want {
				t.Fatalf("end: %+v %v (want unread %q)", end, err, tc.want)
			}
			for _, id := range []string{"m1", "m2", "s1"} {
				var seen bool
				if err := db.db.QueryRowContext(ctx, `SELECT is_seen FROM messages WHERE id = ?`, id).Scan(&seen); err != nil {
					t.Fatal(err)
				}
				desired, ok, err := db.DesiredSeen(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if marked := id == tc.want; seen == marked || ok != marked || (ok && desired) {
					t.Fatalf("%s: seen %v, intent %v/%v", id, seen, ok, desired)
				}
			}
			if tc.want != "" {
				intents, err := db.PendingSeenIntents(ctx)
				if err != nil || len(intents) != 1 || intents[0].UpdatedAt != TimeSeconds(snoozeNow.Add(time.Hour)) {
					t.Fatalf("intents %+v %v", intents, err)
				}
				if !slices.Contains(end.Shown, tc.want) {
					t.Fatalf("shown %v lacks %s", end.Shown, tc.want)
				}
			}
		})
	}
}

// Inbox-scoped search (in:inbox) finds what the Inbox shows: a snoozed conversation and mail a rule holds out of the
// Inbox are left out, as the Inbox list leaves them out, and found again once the hold ends.
func TestInboxSearchLeavesOutSnoozedAndRuleHeldMail(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	seedSnoozeMail(t, db)
	if err := db.Update(ctx, func(tx *sql.Tx) error {
		for _, id := range []string{"m1", "m2", "s1", "m3", "o1"} {
			if err := refreshSearchIfIndexable(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	search := func(query string) []string {
		t.Helper()
		page, err := db.Search(ctx, SearchRequest{Query: query, Mode: SearchMessages, Limit: 50, Now: TimeSeconds(snoozeNow)})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, hit := range page.Hits {
			ids = append(ids, hit.Message.MessageID)
		}
		slices.Sort(ids)
		return ids
	}
	if got := search("in:inbox"); !reflect.DeepEqual(got, []string{"m1", "m2", "m3", "o1"}) {
		t.Fatalf("before: %v", got)
	}
	if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, "job-1", JobKindDirectSnooze, "m1", "", snoozeNow.Add(time.Hour)), nil, false, snoozeNow); err != nil {
		t.Fatal(err)
	}
	if err := db.ExecScript(ctx, `INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at)
        VALUES ('m3', 'acc_snooze', 'skipInbox', '["r1"]', 1)`); err != nil {
		t.Fatal(err)
	}
	if got := search("in:inbox"); !reflect.DeepEqual(got, []string{"o1"}) {
		t.Fatalf("snoozed and held: %v", got)
	}
	// Other searches still find them; NOT in:inbox finds what the Inbox leaves out.
	if got := search("plans"); !slices.Contains(got, "m1") {
		t.Fatalf("plans: %v", got)
	}
	if got := search("-in:inbox"); !reflect.DeepEqual(got, []string{"m1", "m2", "m3", "s1"}) {
		t.Fatalf("-in:inbox: %v", got)
	}
	if _, err := db.EndDirectSnooze(ctx, "job-1", snooze.LocalEndCancel, nil, snoozeNow); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `UPDATE mail_rule_message_actions SET released_at = 2`); err != nil {
		t.Fatal(err)
	}
	if got := search("in:inbox"); !reflect.DeepEqual(got, []string{"m1", "m2", "m3", "o1"}) {
		t.Fatalf("after: %v", got)
	}
}

// The Inbox picked as the mailbox chip (a scope naming the account's Inbox) finds what the Inbox shows, as in:inbox
// does: a live Direct snooze and an unreleased rule hold are left out of it, while another mailbox's chip over the
// same message still finds it.
func TestInboxChipScopeLeavesOutSnoozedAndRuleHeldMail(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	seedSnoozeMail(t, db)
	if err := db.ExecScript(ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
        VALUES ('acc_snooze', 'Sent', 1, 2, 'm3'), ('acc_snooze', 'Sent', 1, 3, 'm1')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(ctx, func(tx *sql.Tx) error {
		for _, id := range []string{"m1", "m2", "s1", "m3", "o1"} {
			if err := refreshSearchIfIndexable(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	search := func(mailboxID string) []string {
		t.Helper()
		page, err := db.Search(ctx, SearchRequest{Query: "", Scope: SearchScope{MailboxIDs: []string{mailboxID}},
			Mode: SearchMessages, Limit: 50, Now: TimeSeconds(snoozeNow)})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, hit := range page.Hits {
			ids = append(ids, hit.Message.MessageID)
		}
		slices.Sort(ids)
		return ids
	}
	if got := search("mb1"); !reflect.DeepEqual(got, []string{"m1", "m2", "m3"}) {
		t.Fatalf("before: %v", got)
	}
	if _, _, _, err := db.ScheduleDirectSnooze(ctx, snoozeJob(t, "job-1", JobKindDirectSnooze, "m1", "", snoozeNow.Add(time.Hour)), nil, false, snoozeNow); err != nil {
		t.Fatal(err)
	}
	if err := db.ExecScript(ctx, `INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at)
        VALUES ('m3', 'acc_snooze', 'moveToJunk', '["r1"]', 1)`); err != nil {
		t.Fatal(err)
	}
	if got := search("mb1"); len(got) != 0 {
		t.Fatalf("Inbox chip, snoozed and held: %v", got)
	}
	if got := search("mb2"); !reflect.DeepEqual(got, []string{"m1", "m3", "s1"}) {
		t.Fatalf("Sent chip: %v", got)
	}
	if _, err := db.EndDirectSnooze(ctx, "job-1", snooze.LocalEndCancel, nil, snoozeNow); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, `UPDATE mail_rule_message_actions SET released_at = 2`); err != nil {
		t.Fatal(err)
	}
	if got := search("mb1"); !reflect.DeepEqual(got, []string{"m1", "m2", "m3"}) {
		t.Fatalf("after: %v", got)
	}
}
