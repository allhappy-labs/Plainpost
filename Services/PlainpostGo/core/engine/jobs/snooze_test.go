package jobs

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// directSnooze and directRemind on a fake clock (P6-d1g's gate): the conversation leaves the Inbox when the job is
// scheduled and comes back at its time with a recorded return and JobDue (late: JobLate too), on a reply (no record,
// no alert), on a cancel, and through the switcher's port.

const snoozeTestAccount = "acc_snooze"

type snoozeEvents struct {
	mu      sync.Mutex
	due     []Due
	late    []Late
	changed []int64
}

type snoozeFixture struct {
	t      *testing.T
	store  *sqlite.DB
	clock  *fakeClock
	events *snoozeEvents
	runner *Runner
	nudges int
	queued int // QueueSeenPushes calls
}

// seenOutbox is the device engine's QueueSeenPushes (the outbox's send is never asked here).
type seenOutbox struct{ f *snoozeFixture }

func (o seenOutbox) SendDraft(context.Context, device.SendRequest) (device.SendResult, error) {
	return device.SendResult{}, errors.New("no send here")
}

func (o seenOutbox) QueueSeenPushes(context.Context) error { o.f.queued++; return nil }

func boolCount(b bool) int {
	if b {
		return 1
	}
	return 0
}

func newSnoozeFixture(t *testing.T) *snoozeFixture {
	t.Helper()
	db, err := sqlite.Open(context.Background(), t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.ExecScript(context.Background(), `
        INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES ('mb2', 'acc_snooze', 'Sent', 'Sent', '\Sent');
        INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, sent_at, rfc_message_id) VALUES
            ('m1', 'acc_snooze', 't1', 'ada@example.test', 'Plans', 'p', 'primary', 'INBOX', 100, '<a@x.test>'),
            ('m2', 'acc_snooze', 't1', 'bob@example.test', 'Re: Plans', 'p', 'primary', 'INBOX', 200, '<b@x.test>'),
            ('m3', 'acc_snooze', 't2', 'cy@example.test', 'Other', 'p', 'primary', 'INBOX', 300, '<c@x.test>');
        INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES
            ('acc_snooze', 'INBOX', 1, 1, 'm1'), ('acc_snooze', 'INBOX', 1, 2, 'm2'), ('acc_snooze', 'INBOX', 1, 3, 'm3');`); err != nil {
		t.Fatal(err)
	}
	f := &snoozeFixture{t: t, store: db, clock: &fakeClock{now: epoch}, events: &snoozeEvents{}}
	f.runner = New(Config{Store: db, Outbox: seenOutbox{f}, Now: f.clock.Now, Nudge: func() { f.nudges++ }, Events: Events{
		Due:  func(d Due) { f.events.mu.Lock(); f.events.due = append(f.events.due, d); f.events.mu.Unlock() },
		Late: func(l Late) { f.events.mu.Lock(); f.events.late = append(f.events.late, l); f.events.mu.Unlock() },
		Changed: func(_ string, seq int64) {
			f.events.mu.Lock()
			f.events.changed = append(f.events.changed, seq)
			f.events.mu.Unlock()
		},
	}})
	return f
}

func (f *snoozeFixture) schedule(id, kind, messageID, mode string, in time.Duration) (sqlite.Job, error) {
	job, _, err := f.runner.Schedule(context.Background(), ScheduleRequest{ID: id, Kind: kind, AccountID: snoozeTestAccount,
		DueAt: f.clock.Now().Add(in), Snooze: &SnoozeRequest{MessageID: messageID, Subject: "Plans", Sender: "Ada", Mode: mode,
			OwnAddresses: []string{testEmail}}})
	return job, err
}

func (f *snoozeFixture) inbox() []string {
	f.t.Helper()
	rows, err := f.store.MailboxPage(context.Background(), store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts(), Limit: 50})
	if err != nil {
		f.t.Fatal(err)
	}
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	slices.Sort(ids)
	return ids
}

func (f *snoozeFixture) returns() int {
	f.t.Helper()
	rows, err := f.store.DumpRows(context.Background(), `SELECT job_id FROM core_reminder_returns`)
	if err != nil {
		f.t.Fatal(err)
	}
	return len(rows)
}

func (f *snoozeFixture) dues() []Due {
	f.events.mu.Lock()
	defer f.events.mu.Unlock()
	return slices.Clone(f.events.due)
}

func TestASnoozeReturnsAtItsTime(t *testing.T) {
	f := newSnoozeFixture(t)
	ctx := context.Background()
	job, err := f.schedule("job-1", sqlite.JobKindDirectSnooze, "m2", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if job.Kind != sqlite.JobKindDirectSnooze || f.nudges != 1 || len(f.events.changed) != 1 {
		t.Fatalf("scheduled %+v, nudges %d, changes %v", job, f.nudges, f.events.changed)
	}
	if got := f.inbox(); !slices.Equal(got, []string{"m3"}) {
		t.Fatalf("inbox while snoozed: %v", got)
	}
	if wait := f.runner.Pass(ctx); wait != time.Hour {
		t.Fatalf("waits %v", wait)
	}
	if len(f.dues()) != 0 || len(f.inbox()) != 1 {
		t.Fatal("returned early")
	}
	f.clock.advance(time.Hour)
	f.runner.Pass(ctx)
	dues := f.dues()
	if len(dues) != 1 || dues[0].End != string(snooze.LocalEndDue) || !dues[0].Notify || !dues[0].Recorded || dues[0].MessageID != "m2" ||
		dues[0].Subject != "Plans" || dues[0].Kind != sqlite.JobKindDirectSnooze {
		t.Fatalf("due %+v", dues)
	}
	if got := f.inbox(); !slices.Equal(got, []string{"m1", "m2", "m3"}) {
		t.Fatalf("inbox after: %v", got)
	}
	if f.returns() != 1 || len(f.events.late) != 0 {
		t.Fatalf("returns %d, late %v", f.returns(), f.events.late)
	}
	stored, _, _ := f.store.LoadJob(ctx, "job-1")
	if stored.State != sqlite.JobDone {
		t.Fatalf("state %s", stored.State)
	}
}

func TestASnoozeDueWhileTheDeviceWasOffReturnsLate(t *testing.T) {
	f := newSnoozeFixture(t)
	if _, err := f.schedule("job-1", sqlite.JobKindDirectRemind, "m1", snooze.SnoozeModeRegardless, time.Minute); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(5 * time.Hour)
	f.runner.Pass(context.Background())
	if dues := f.dues(); len(dues) != 1 || !dues[0].Notify || dues[0].Kind != sqlite.JobKindDirectRemind {
		t.Fatalf("due %+v", dues)
	}
	if len(f.events.late) != 1 || f.events.late[0].By < 4*time.Hour {
		t.Fatalf("late %+v", f.events.late)
	}
}

func TestAReplyEndsASnoozeWithoutAnAlert(t *testing.T) {
	f := newSnoozeFixture(t)
	ctx := context.Background()
	if _, err := f.schedule("job-1", sqlite.JobKindDirectRemind, "m1", snooze.SnoozeModeIfNoReply, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ExecScript(ctx, `
        INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, sent_at, rfc_message_id)
            VALUES ('r1', 'acc_snooze', 't1', 'bob@example.test', 'Re: Plans', 'p', 'primary', 'INBOX', 400, '<r@x.test>');
        INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES ('acc_snooze', 'INBOX', 1, 4, 'r1');`); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(time.Minute)
	f.runner.Pass(ctx)
	dues := f.dues()
	if len(dues) != 1 || dues[0].End != string(snooze.LocalEndReply) || dues[0].Notify || dues[0].Recorded {
		t.Fatalf("due %+v", dues)
	}
	if f.returns() != 0 || !slices.Equal(f.inbox(), []string{"m1", "m2", "m3", "r1"}) {
		t.Fatalf("returns %d inbox %v", f.returns(), f.inbox())
	}
}

func TestCancellingASnoozeShowsItsMail(t *testing.T) {
	f := newSnoozeFixture(t)
	ctx := context.Background()
	if _, err := f.schedule("job-1", sqlite.JobKindDirectSnooze, "m1", snooze.SnoozeModeStandard, time.Hour); err != nil {
		t.Fatal(err)
	}
	cancelled, state, err := f.runner.Cancel(ctx, "job-1")
	if err != nil || !cancelled || state != "" {
		t.Fatalf("cancel: %v %q %v", cancelled, state, err)
	}
	if dues := f.dues(); len(dues) != 1 || dues[0].End != string(snooze.LocalEndCancel) || dues[0].Notify {
		t.Fatalf("due %+v", dues)
	}
	if len(f.inbox()) != 3 || f.returns() != 0 {
		t.Fatal("cancel didn't show the mail, or recorded")
	}
	if cancelled, state, err := f.runner.Cancel(ctx, "job-1"); err != nil || cancelled || state != "" {
		t.Fatalf("cancel again: %v %q %v", cancelled, state, err)
	}
}

func TestSnoozeScheduleChecks(t *testing.T) {
	f := newSnoozeFixture(t)
	var refusal *Refusal
	if _, err := f.schedule("job-past", sqlite.JobKindDirectSnooze, "m1", "", 0); !errors.As(err, &refusal) || refusal.Message != snooze.ErrTimePassed.Error() {
		t.Fatalf("due now: %v", err)
	}
	if _, err := f.schedule("job-mode", sqlite.JobKindDirectSnooze, "m1", snooze.SnoozeModeRegardless, time.Hour); !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("directSnooze regardless: %v", err)
	}
	if _, err := f.schedule("job-mode2", sqlite.JobKindDirectRemind, "m1", snooze.SnoozeModeStandard, time.Hour); !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("directRemind standard: %v", err)
	}
	if _, err := f.schedule("job-none", sqlite.JobKindDirectSnooze, "nope", "", time.Hour); !errors.Is(err, sqlite.ErrSnoozeMessageNotFound) {
		t.Fatalf("unknown message: %v", err)
	}
	if _, err := f.schedule("job-nul", sqlite.JobKindDirectSnooze, "m\x001", "", time.Hour); !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("NUL in the message ID: %v", err)
	}
	if _, err := f.schedule("job-ok", sqlite.JobKindDirectSnooze, "m1", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	// A replay answers the stored job, whatever its state; another job under the ID is a conflict.
	if _, err := f.schedule("job-ok", sqlite.JobKindDirectSnooze, "m1", "", time.Hour); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if _, err := f.schedule("job-ok", sqlite.JobKindDirectSnooze, "m3", "", time.Hour); !errors.Is(err, sqlite.ErrJobConflict) {
		t.Fatalf("conflict: %v", err)
	}
}

func TestTheSwitchersSnoozePort(t *testing.T) {
	f := newSnoozeFixture(t)
	ctx := context.Background()
	if _, err := f.schedule("job-1", sqlite.JobKindDirectSnooze, "m1", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := f.schedule("job-2", sqlite.JobKindDirectRemind, "m3", snooze.SnoozeModeIfNoReply, 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	pending, err := f.runner.PendingSnoozes(ctx, snoozeTestAccount)
	if err != nil || len(pending) != 2 || pending[0].JobID != "job-1" || pending[1].Kind != sqlite.JobKindDirectRemind {
		t.Fatalf("pending %+v %v", pending, err)
	}
	if decoded, err := snooze.DecodeReturnPayload(pending[1].Payload); err != nil || decoded.Mode != snooze.SnoozeModeIfNoReply || decoded.MessageID != "m3" {
		t.Fatalf("payload %s: %+v %v", pending[1].Payload, decoded, err)
	}
	if err := f.runner.RemoveSnooze(ctx, "acc_other", "job-1"); !errors.Is(err, ErrNotTheAccounts) {
		t.Fatalf("another account's job: %v", err)
	}
	// Handed to the Node: shown here again, no alert.
	if err := f.runner.RemoveSnooze(ctx, snoozeTestAccount, "job-1"); err != nil {
		t.Fatal(err)
	}
	// Refused by the Node: back now with its reminder.
	if err := f.runner.ReturnSnoozeNow(ctx, snoozeTestAccount, pending[1]); err != nil {
		t.Fatal(err)
	}
	dues := f.dues()
	if len(dues) != 2 || dues[0].End != string(snooze.LocalEndHandedOff) || dues[0].Notify || dues[1].End != string(snooze.LocalEndReturnedNow) || !dues[1].Notify {
		t.Fatalf("dues %+v", dues)
	}
	if left, _ := f.runner.PendingSnoozes(ctx, snoozeTestAccount); len(left) != 0 || len(f.inbox()) != 3 || f.returns() != 1 {
		t.Fatalf("left %+v inbox %v returns %d", left, f.inbox(), f.returns())
	}

	// A pull-back adopts a Node job idempotently, before its mail is here; it binds once the mail arrives and returns
	// at its time.
	payload, _ := snooze.EncodeReturnPayload(snooze.ReturnPayload{MessageID: "n9", Subject: "Node", Sender: "Ned", Mode: snooze.SnoozeModeStandard}, nil)
	adopted := LocalSnooze{JobID: "pb-1", Kind: sqlite.JobKindDirectSnooze, DueAt: f.clock.Now().Add(time.Hour), Payload: payload}
	for range 2 {
		if err := f.runner.AdoptSnooze(ctx, snoozeTestAccount, adopted); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.runner.AdoptSnooze(ctx, snoozeTestAccount, LocalSnooze{JobID: "pb-2", Kind: sqlite.JobKindUndoSend, Payload: payload}); !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("adopt an undoSend: %v", err)
	}
	if err := f.store.ExecScript(ctx, `
        INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, sent_at, rfc_message_id)
            VALUES ('n9', 'acc_snooze', 't9', 'ned@example.test', 'Node', 'p', 'primary', 'INBOX', 500, '<n@x.test>');
        INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES ('acc_snooze', 'INBOX', 1, 9, 'n9');`); err != nil {
		t.Fatal(err)
	}
	f.runner.Pass(ctx)
	if slices.Contains(f.inbox(), "n9") {
		t.Fatal("the adopted snooze didn't bind")
	}
	f.clock.advance(time.Hour)
	f.runner.Pass(ctx)
	if !slices.Contains(f.inbox(), "n9") || f.returns() != 2 {
		t.Fatalf("adopted return: inbox %v returns %d", f.inbox(), f.returns())
	}
}

// TestVectorLocalSnoozeDecisions reads snooze-v1 decision-v1's local-end cases through the runner on a real store:
// each end is driven as the device drives it, then the Inbox, the recorded returns and JobDue are checked against
// the case.
func TestVectorLocalSnoozeDecisions(t *testing.T) {
	read := 0
	contracttest.Run(t, "snooze-v1", "decision-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Op         string `json:"op"`
			End        string `json:"end"`
			EarlyWake  bool   `json:"earlyWake"`
			WakeReason string `json:"wakeReason"`
			Silenced   bool   `json:"silenced"`
		}
		decodeLoose(t, c, c.Input, &in)
		if in.Op != "local-end" {
			return
		}
		read++
		var want struct {
			Unhide     bool `json:"unhide"`
			Record     bool `json:"record"`
			Notify     bool `json:"notify"`
			MarkUnread bool `json:"markUnread"`
		}
		c.DecodeExpect(t, &want)
		f := newSnoozeFixture(t)
		ctx := context.Background()
		job, err := f.schedule("job-v", sqlite.JobKindDirectSnooze, "m1", "", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if in.WakeReason == snooze.SnoozeWakeReply {
			// A reply woke it: the store's mark, as DirectSnoozePass writes it.
			if err := f.store.ExecForTest(ctx, `UPDATE core_direct_snoozes SET early_wake = 1, wake_reason = 'reply'`); err != nil {
				t.Fatal(err)
			}
		}
		if in.Silenced {
			// The user blocked the sender while it was snoozed: the rule run's action on the newest message.
			if err := f.store.ExecForTest(ctx, `INSERT INTO mail_rule_message_actions (message_id, account_id, action,
                source_rule_ids_json, created_at) VALUES ('m2', 'acc_snooze', 'suppressNotification', '["r1"]', 1)`); err != nil {
				t.Fatal(err)
			}
		}
		switch snooze.LocalEnd(in.End) {
		case snooze.LocalEndDue, snooze.LocalEndReply:
			f.clock.advance(time.Hour)
			f.runner.Pass(ctx)
		case snooze.LocalEndCancel:
			if cancelled, _, err := f.runner.Cancel(ctx, job.ID); err != nil || !cancelled {
				t.Fatalf("[%s] cancel: %v %v", c.ID, cancelled, err)
			}
		case snooze.LocalEndHandedOff:
			if err := f.runner.RemoveSnooze(ctx, snoozeTestAccount, job.ID); err != nil {
				t.Fatal(err)
			}
		case snooze.LocalEndReturnedNow:
			if err := f.runner.ReturnSnoozeNow(ctx, snoozeTestAccount, LocalSnooze{JobID: job.ID, Kind: job.Kind, DueAt: job.DueAt, Payload: job.Payload}); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("[%s] unknown end %q", c.ID, in.End)
		}
		dues := f.dues()
		if len(dues) != 1 {
			t.Fatalf("[%s] JobDue %+v", c.ID, dues)
		}
		if shown := len(f.inbox()) == 3; shown != want.Unhide || (f.returns() == 1) != want.Record || dues[0].Notify != want.Notify {
			t.Fatalf("[%s] unhide %v record %d notify %v, want %+v", c.ID, shown, f.returns(), dues[0].Notify, want)
		}
		// The snooze held t1 (m1, m2): its newest, m2, is marked unread.
		if desired, ok, err := f.store.DesiredSeen(ctx, "m2"); err != nil || ok != want.MarkUnread || desired {
			t.Fatalf("[%s] m2's seen intent %v/%v %v, want unread %v", c.ID, ok, desired, err, want.MarkUnread)
		}
		if f.queued != boolCount(want.MarkUnread) {
			t.Fatalf("[%s] unread pushes queued %d, want unread %v", c.ID, f.queued, want.MarkUnread)
		}
	})
	if read != 9 {
		t.Fatalf("read %d local-end cases, want 9", read)
	}
}
