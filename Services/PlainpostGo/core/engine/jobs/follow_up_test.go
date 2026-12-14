package jobs

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// directFollowUp on a fake clock and a real store (CR-11's gate): a reply completes it before its time with no
// alert, at its time with no reply it comes due and alerts (Alert Me), it waits for the send holding its draft, a
// message never sent ends it quietly, and Dismiss ends it. The facts are rows a sync, a send or the Node mirror
// writes, put in directly.

const followUpAccount = "acc_follow"

var allDeviceJobs = []string{schedule.DeviceJobSendLater, schedule.DeviceJobFollowUp}

type followUpFixture struct {
	t       *testing.T
	store   *sqlite.DB
	clock   *fakeClock
	runner  *Runner
	mu      sync.Mutex
	due     []Due
	late    []Late
	draftID string
}

// noSendOutbox is an outbox the follow-up runs never reach.
type noSendOutbox struct{}

func (noSendOutbox) SendDraft(context.Context, device.SendRequest) (device.SendResult, error) {
	return device.SendResult{}, errors.New("no send here")
}

func newFollowUpFixture(t *testing.T, now time.Time, deviceJobs []string) *followUpFixture {
	t.Helper()
	db, err := sqlite.Open(context.Background(), t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.ExecScript(context.Background(), `
        INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES
            ('mbi', 'acc_follow', 'INBOX', 'INBOX', '\Inbox'), ('mbs', 'acc_follow', 'Sent', 'Sent', '\Sent');`); err != nil {
		t.Fatal(err)
	}
	f := &followUpFixture{t: t, store: db, clock: &fakeClock{now: now}, draftID: "drf_follow"}
	f.runner = New(Config{Store: db, Outbox: noSendOutbox{}, Now: f.clock.Now, DeviceJobs: deviceJobs, Events: Events{
		Due:  func(d Due) { f.mu.Lock(); f.due = append(f.due, d); f.mu.Unlock() },
		Late: func(l Late) { f.mu.Lock(); f.late = append(f.late, l); f.mu.Unlock() },
	}})
	if _, _, err := db.SaveDraft(context.Background(), sqlite.DraftRecord{ID: f.draftID, AccountID: followUpAccount, From: testEmail,
		To: []string{"ada@example.test"}, Subject: "Plans", BodyPlain: "Hi!", CreatedBy: "user"}, nil); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *followUpFixture) exec(query string, args ...any) {
	f.t.Helper()
	if err := f.store.ExecForTest(context.Background(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

// sent records the draft's message as gone out at: its sent intent and its Sent copy (thread t1).
func (f *followUpFixture) sent(at time.Time) {
	f.t.Helper()
	f.exec(`INSERT INTO direct_send_intents (draft_id, content_hash, account_id, state, created_at, updated_at)
        VALUES (?, 'h', ?, 'sent', ?, ?)`, f.draftID, followUpAccount, sqlite.TimeSeconds(at), sqlite.TimeSeconds(at))
	f.exec(`INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, sent_at, rfc_message_id)
        VALUES ('m_sent', ?, 't1', ?, 'Plans', 'p', 'primary', 'Sent', ?, ?)`, followUpAccount, testEmail, sqlite.TimeSeconds(at),
		sqlite.SentRFCMessageID(f.draftID))
	f.exec(`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, internal_date)
        VALUES (?, 'Sent', 1, 1, 'm_sent', ?)`, followUpAccount, sqlite.TimeSeconds(at))
}

// message stores a message of thread t1 received at (in Sent when inSent).
func (f *followUpFixture) message(id, from string, at time.Time, inSent, auto bool) {
	f.t.Helper()
	mailbox := "INBOX"
	if inSent {
		mailbox = "Sent"
	}
	f.exec(`INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, sent_at,
            rfc_message_id, in_reply_to, auto_submitted) VALUES (?, ?, 't1', ?, 'Re: Plans', 'p', 'primary', ?, ?, ?, ?, ?)`,
		id, followUpAccount, from, mailbox, sqlite.TimeSeconds(at), "<"+id+"@x.test>", sqlite.SentRFCMessageID(f.draftID), auto)
	f.exec(`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, internal_date)
        VALUES (?, ?, 2, (SELECT count(*) + 10 FROM mailbox_messages), ?, ?)`, followUpAccount, mailbox, id, sqlite.TimeSeconds(at))
}

func (f *followUpFixture) schedule(id string, due time.Time, p sqlite.FollowUpPayload) (sqlite.Job, error) {
	if p.DraftID == "" {
		p.DraftID = f.draftID
	}
	job, _, err := f.runner.Schedule(context.Background(), ScheduleRequest{ID: id, Kind: sqlite.JobKindDirectFollowUp,
		AccountID: followUpAccount, DueAt: due, FollowUp: &p})
	return job, err
}

func (f *followUpFixture) job(id string) sqlite.Job {
	f.t.Helper()
	job, found, err := f.store.LoadJob(context.Background(), id)
	if err != nil || !found {
		f.t.Fatalf("job %s: %v %v", id, found, err)
	}
	return job
}

func (f *followUpFixture) dues() []Due {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.due)
}

func standardFollowUp() sqlite.FollowUpPayload {
	return sqlite.FollowUpPayload{From: testEmail, To: []string{"ada@example.test"}, Subject: "Plans", Alerts: true}
}

func TestAReplyCompletesAFollowUpBeforeItsTimeWithoutAnAlert(t *testing.T) {
	f := newFollowUpFixture(t, epoch, allDeviceJobs)
	ctx := context.Background()
	f.sent(epoch.Add(-time.Hour))
	if _, err := f.schedule("fu-reply", epoch.Add(72*time.Hour), standardFollowUp()); err != nil {
		t.Fatal(err)
	}
	// An auto-reply and the user's own note answer nothing.
	f.message("auto", "ada@example.test", epoch.Add(time.Minute), false, true)
	f.message("mine", testEmail, epoch.Add(2*time.Minute), true, false)
	f.runner.CheckFollowUps(ctx, followUpAccount)
	if f.job("fu-reply").State != sqlite.JobScheduled || len(f.dues()) != 0 {
		t.Fatalf("an auto-reply or the user's own message completed it: %+v %+v", f.job("fu-reply"), f.dues())
	}
	f.message("reply", "ada@example.test", epoch.Add(time.Hour), false, false)
	f.runner.CheckFollowUps(ctx, followUpAccount)
	if job := f.job("fu-reply"); job.State != sqlite.JobDone {
		t.Fatalf("job = %+v, want done by the reply", job)
	}
	dues := f.dues()
	if len(dues) != 1 || dues[0].End != "reply" || dues[0].Notify || dues[0].MessageID != "m_sent" || dues[0].Sender != "ada@example.test" {
		t.Fatalf("JobDue = %+v, want one reply without an alert", dues)
	}
	// At its time nothing more happens: no alert for a message someone answered.
	f.clock.advance(72 * time.Hour)
	f.runner.Pass(ctx)
	if len(f.dues()) != 1 {
		t.Fatalf("JobDue after its time = %+v", f.dues())
	}
}

func TestAFollowUpWithNoReplyComesDueAndAlerts(t *testing.T) {
	f := newFollowUpFixture(t, epoch, allDeviceJobs)
	ctx := context.Background()
	f.sent(epoch.Add(-time.Hour))
	if _, err := f.schedule("fu-due", epoch.Add(time.Hour), standardFollowUp()); err != nil {
		t.Fatal(err)
	}
	f.runner.Pass(ctx)
	if len(f.dues()) != 0 {
		t.Fatal("it came due early")
	}
	f.clock.advance(5 * time.Hour) // the Mac slept past its time
	f.runner.Pass(ctx)
	dues := f.dues()
	if len(dues) != 1 || dues[0].End != "due" || !dues[0].Notify || dues[0].Preview != "No reply from ada@example.test yet" ||
		dues[0].Subject != "Plans" {
		t.Fatalf("JobDue = %+v", dues)
	}
	// Parked for Follow-ups (#96): still scheduled, marked due, never run again.
	if job := f.job("fu-due"); job.State != sqlite.JobScheduled || !job.RunAt.Equal(sqlite.FollowUpParkedRunAt) || !strings.Contains(string(job.Payload), `"due":true`) || len(f.late) != 1 {
		t.Fatalf("job %+v, late %v (hours late is JobLate too)", job, f.late)
	}
	// Alert Me off: it comes due quietly.
	quiet := standardFollowUp()
	quiet.Alerts = false
	if _, err := f.schedule("fu-quiet", f.clock.Now().Add(time.Hour), quiet); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(time.Hour)
	f.runner.Pass(ctx)
	if dues := f.dues(); len(dues) != 2 || dues[1].End != "due" || dues[1].Notify {
		t.Fatalf("JobDue = %+v", dues)
	}
}

func TestAFollowUpWaitsForTheSendHoldingItsDraft(t *testing.T) {
	f := newFollowUpFixture(t, epoch, allDeviceJobs)
	ctx := context.Background()
	// A Send Later holds the draft: the reminder must come after it.
	f.exec(`INSERT INTO core_jobs (id, kind, account_id, due_at, run_at, payload_json, state, attempts, expected_source_generation, created_at)
        VALUES ('send', 'directSendLater', ?, ?, ?, json_object('draftID', ?, 'expectedHash', 'h'), 'scheduled', 0, 1, ?)`,
		followUpAccount, sqlite.TimeSeconds(epoch.Add(2*time.Hour)), sqlite.TimeSeconds(epoch.Add(30*time.Hour)), f.draftID, sqlite.TimeSeconds(epoch))
	var refusal *Refusal
	if _, err := f.schedule("fu-early", epoch.Add(time.Hour), standardFollowUp()); !errors.As(err, &refusal) || refusal.Message != schedule.AfterSendReminder {
		t.Fatalf("a reminder before its send = %v", err)
	}
	if _, err := f.schedule("fu-wait", epoch.Add(3*time.Hour), standardFollowUp()); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(3 * time.Hour)
	f.runner.Pass(ctx)
	job := f.job("fu-wait")
	if job.State != sqlite.JobScheduled || !job.RunAt.Equal(epoch.Add(30*time.Hour+sqlite.FollowUpWait)) || len(f.dues()) != 0 {
		t.Fatalf("job = %+v, dues %+v: it should wait past the send's run time", job, f.dues())
	}
	// The send went out (late) and nobody replied: it comes due at its next run.
	f.exec(`UPDATE core_jobs SET state = 'done', finished_at = 1 WHERE id = 'send'`)
	f.sent(epoch.Add(30 * time.Hour))
	f.clock.advance(28 * time.Hour)
	f.runner.Pass(ctx)
	if dues := f.dues(); len(dues) != 1 || dues[0].End != "due" || !dues[0].Notify {
		t.Fatalf("JobDue = %+v", dues)
	}
}

func TestAFollowUpWhoseMessageNeverWentOutEndsQuietly(t *testing.T) {
	f := newFollowUpFixture(t, epoch, allDeviceJobs)
	ctx := context.Background()
	if _, err := f.schedule("fu-never", epoch.Add(time.Hour), standardFollowUp()); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(time.Hour)
	f.runner.Pass(ctx)
	if dues := f.dues(); len(dues) != 1 || dues[0].End != EndDismissed || dues[0].Notify {
		t.Fatalf("JobDue = %+v", dues)
	}
	if job := f.job("fu-never"); job.State != sqlite.JobDone {
		t.Fatalf("job = %+v", job)
	}
}

func TestDismissingAFollowUpRemovesItsAlert(t *testing.T) {
	f := newFollowUpFixture(t, epoch, allDeviceJobs)
	f.sent(epoch.Add(-time.Hour))
	if _, err := f.schedule("fu-dismiss", epoch.Add(time.Hour), standardFollowUp()); err != nil {
		t.Fatal(err)
	}
	if cancelled, _, err := f.runner.Cancel(context.Background(), "fu-dismiss"); err != nil || !cancelled {
		t.Fatalf("cancel = %v %v", cancelled, err)
	}
	if dues := f.dues(); len(dues) != 1 || dues[0].End != "cancel" || dues[0].Notify {
		t.Fatalf("JobDue = %+v", dues)
	}
}

func TestFollowUpScheduleChecks(t *testing.T) {
	ctx := context.Background()
	// The iPhone declares no device jobs: needsSync, whatever the request.
	iPhone := newFollowUpFixture(t, epoch, nil)
	if _, err := iPhone.schedule("fu-phone", epoch.Add(time.Hour), standardFollowUp()); !errors.Is(err, ErrNeedsSync) {
		t.Fatalf("iPhone = %v, want ErrNeedsSync", err)
	}
	f := newFollowUpFixture(t, epoch, allDeviceJobs)
	if _, err := f.schedule("fu-past", epoch, standardFollowUp()); err == nil {
		t.Fatal("a follow-up due now was taken")
	}
	missing := standardFollowUp()
	missing.DraftID = "drf_nowhere"
	if _, err := f.schedule("fu-missing", epoch.Add(time.Hour), missing); !errors.Is(err, sqlite.ErrDraftNotFound) {
		t.Fatalf("a follow-up of no draft and no sent message = %v", err)
	}
	if _, _, err := f.runner.Schedule(ctx, ScheduleRequest{ID: "fu-bad", Kind: sqlite.JobKindDirectFollowUp, AccountID: followUpAccount,
		DueAt: epoch.Add(time.Hour)}); !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("a follow-up without its payload = %v", err)
	}
	// Its message went out and the draft is gone (a Direct send deletes it): still taken.
	f.sent(epoch.Add(-time.Minute))
	f.exec(`DELETE FROM drafts WHERE id = ?`, f.draftID)
	if _, err := f.schedule("fu-after-send", epoch.Add(time.Hour), standardFollowUp()); err != nil {
		t.Fatalf("a follow-up of a sent message = %v", err)
	}
}

// The device sync pass's check: a reply the pass stores completes the follow-up through device.Config.FollowUps
// (here a real sync from a fixture IMAP server, the runner's CheckFollowUps as the hook).
func TestTheSyncPassCompletesAFollowUpARepliedTo(t *testing.T) {
	f := newFixture(t)
	// The server stamps a delivery with the wall clock: the follow-up's clock starts before it.
	f.clock.now = time.Now().UTC().Add(-time.Hour)
	var due []Due
	runner := New(Config{Store: f.store, Outbox: f.outbox, Now: f.clock.Now, DeviceJobs: allDeviceJobs,
		Events: Events{Due: func(d Due) { due = append(due, d) }}, TrustAnchorsDER: [][]byte{f.server.CertificateDER()}})
	f.runner = runner
	ctx := context.Background()
	// The draft goes out through the device outbox: its Sent copy and intent are the store's.
	if _, err := f.engine.SendDraft(ctx, device.SendRequest{DraftID: f.draftID, ExpectedHash: f.hash, AccountID: testAccount,
		TrustAnchorsDER: [][]byte{f.server.CertificateDER()}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runner.Schedule(ctx, ScheduleRequest{ID: "fu-sync", Kind: sqlite.JobKindDirectFollowUp, AccountID: testAccount,
		DueAt: f.clock.Now().Add(72 * time.Hour), FollowUp: &sqlite.FollowUpPayload{DraftID: f.draftID, From: testEmail,
			To: []string{"friend@example.test"}, Subject: "Undo me", Alerts: true}}); err != nil {
		t.Fatal(err)
	}
	var checked []string
	syncing := device.New(device.Config{Store: f.store, Accounts: f.accounts, FollowUps: func(ctx context.Context, account string) {
		checked = append(checked, account)
		runner.CheckFollowUps(ctx, account)
	}})
	t.Cleanup(syncing.Close)
	reply := "Message-ID: <reply@example.test>\r\nFrom: Friend <friend@example.test>\r\nTo: " + testEmail + "\r\nSubject: Re: Undo me\r\n" +
		"Date: Mon, 1 Jan 2035 10:00:00 +0000\r\nIn-Reply-To: " + sqlite.SentRFCMessageID(f.draftID) + "\r\nReferences: " +
		sqlite.SentRFCMessageID(f.draftID) + "\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nSure.\r\n"
	f.server.Deliver("INBOX", []byte(reply))
	if err := syncing.SyncNow(ctx, device.Request{AccountID: testAccount}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(checked, []string{testAccount}) {
		t.Fatalf("the hook ran for %v", checked)
	}
	if job := f.job("fu-sync"); job.State != sqlite.JobDone || len(due) != 1 || due[0].End != "reply" || due[0].Notify {
		t.Fatalf("job %+v, JobDue %+v: the synced reply should complete it", job, due)
	}
}

// #96: a follow-up that came due is parked for Follow-ups until a reply, Dismiss or Remind Again; a schedule can't
// write one parked.
func TestAParkedFollowUpEndsByAReplyDismissOrRemindAgain(t *testing.T) {
	f := newFollowUpFixture(t, epoch, allDeviceJobs)
	ctx := context.Background()
	f.sent(epoch.Add(-time.Hour))
	parkedPayload := standardFollowUp()
	parkedPayload.Due = true // a request's due is ignored
	for _, id := range []string{"fu-reply", "fu-dismiss", "fu-again"} {
		if _, err := f.schedule(id, epoch.Add(time.Hour), parkedPayload); err != nil {
			t.Fatal(err)
		}
		if p, _ := sqlite.DecodeFollowUpPayload(f.job(id).Payload); p.Due {
			t.Fatalf("%s scheduled parked", id)
		}
	}
	f.clock.advance(2 * time.Hour)
	f.runner.Pass(ctx)
	if len(f.dues()) != 3 {
		t.Fatalf("JobDue = %+v, want three due", f.dues())
	}
	for _, id := range []string{"fu-reply", "fu-dismiss", "fu-again"} {
		if p, _ := sqlite.DecodeFollowUpPayload(f.job(id).Payload); f.job(id).State != sqlite.JobScheduled || !p.Due {
			t.Fatalf("%s not parked: %+v", id, f.job(id))
		}
	}
	listed, err := f.runner.DeviceJobsOf(ctx, followUpAccount, sqlite.JobKindDirectFollowUp)
	if err != nil || len(listed) != 3 {
		t.Fatalf("listed %d parked follow-ups, %v", len(listed), err)
	}

	// Dismiss ends one.
	if cancelled, _, err := f.runner.Cancel(ctx, "fu-dismiss"); err != nil || !cancelled {
		t.Fatalf("dismiss: %v %v", cancelled, err)
	}
	if dues := f.dues(); dues[len(dues)-1].End != "cancel" || dues[len(dues)-1].JobID != "fu-dismiss" {
		t.Fatalf("JobDue = %+v", dues)
	}

	// Remind Again makes one pending: at its new time it comes due (and is parked) again.
	job, changed, err := f.runner.Reschedule(ctx, followUpAccount, "fu-again", f.clock.Now().Add(3*time.Hour))
	if p, _ := sqlite.DecodeFollowUpPayload(job.Payload); err != nil || !changed || p.Due || !job.RunAt.Equal(job.DueAt) {
		t.Fatalf("remind again: %+v changed %v, %v", job, changed, err)
	}

	// A reply ends the others still watching, parked or pending, with no alert.
	f.message("reply", "ada@example.test", f.clock.Now(), false, false)
	f.runner.CheckFollowUps(ctx, followUpAccount)
	for _, id := range []string{"fu-reply", "fu-again"} {
		if f.job(id).State != sqlite.JobDone {
			t.Fatalf("%s after the reply: %+v", id, f.job(id))
		}
	}
	if dues := f.dues(); len(dues) != 6 || dues[4].End != "reply" || dues[5].End != "reply" || dues[4].Notify || dues[5].Notify {
		t.Fatalf("JobDue = %+v", dues)
	}
}

func TestARemindAgainComesDueAgain(t *testing.T) {
	f := newFollowUpFixture(t, epoch, allDeviceJobs)
	ctx := context.Background()
	f.sent(epoch.Add(-time.Hour))
	if _, err := f.schedule("fu", epoch.Add(time.Hour), standardFollowUp()); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(time.Hour)
	f.runner.Pass(ctx)
	if _, changed, err := f.runner.Reschedule(ctx, followUpAccount, "fu", f.clock.Now().Add(time.Hour)); err != nil || !changed {
		t.Fatalf("remind again: %v %v", changed, err)
	}
	f.clock.advance(time.Hour)
	f.runner.Pass(ctx)
	dues := f.dues()
	if p, _ := sqlite.DecodeFollowUpPayload(f.job("fu").Payload); len(dues) != 2 || dues[1].End != "due" || !dues[1].Notify || !p.Due {
		t.Fatalf("JobDue = %+v, job %+v", dues, f.job("fu"))
	}
}
