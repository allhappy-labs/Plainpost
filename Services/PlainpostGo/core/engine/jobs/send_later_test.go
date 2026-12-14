package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// directSendLater on a fake clock through a real device outbox and a fixture SMTP server (CR-11's gate): it sends at
// its time, at most once across a crash, late but less than a day late it still sends (JobLate), a day late or more
// it is missed (not sent, the draft kept, JobFailed), and the switcher's port hands it over or fails it.

func newSendLaterFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.deviceJobs = allDeviceJobs
	f.runner = f.newRunner()
	return f
}

func (f *fixture) sendLater(id string, in time.Duration) ScheduleRequest {
	request := f.undoSend(id, in)
	request.Kind = sqlite.JobKindDirectSendLater
	return request
}

func (f *fixture) scheduleSendLater(id string, in time.Duration) sqlite.Job {
	f.t.Helper()
	job, created, err := f.runner.Schedule(context.Background(), f.sendLater(id, in))
	if err != nil || !created {
		f.t.Fatalf("schedule %s: created %v, %v", id, created, err)
	}
	return job
}

func TestSendLaterSendsAtItsTime(t *testing.T) {
	f := newSendLaterFixture(t)
	ctx := context.Background()
	f.scheduleSendLater("sl-1", 3*time.Hour)
	if again := f.runner.Pass(ctx); again != 3*time.Hour || f.submissions() != 0 {
		t.Fatalf("again %v, submissions %d before its time", again, f.submissions())
	}
	f.clock.advance(3 * time.Hour)
	f.runner.Pass(ctx)
	if job := f.job("sl-1"); job.State != sqlite.JobDone || f.submissions() != 1 || f.draftKept() || f.intent() != sqlite.SendSent {
		t.Fatalf("job %+v, submissions %d, draft kept %v, intent %q", job, f.submissions(), f.draftKept(), f.intent())
	}
	if len(f.events.late) != 0 || len(f.events.failed) != 0 {
		t.Fatalf("events %+v %+v", f.events.late, f.events.failed)
	}
}

// The Mac slept through its time: on wake, less than a day late, it sends and is reported late.
func TestSendLaterHoursLateSendsOnWake(t *testing.T) {
	f := newSendLaterFixture(t)
	f.scheduleSendLater("sl-late", time.Hour)
	f.clock.advance(time.Hour + 23*time.Hour + 59*time.Minute)
	f.runner.Pass(context.Background())
	if f.job("sl-late").State != sqlite.JobDone || f.submissions() != 1 {
		t.Fatal("a Send Later less than a day late did not send")
	}
	if len(f.events.late) != 1 || f.events.late[0].By != 23*time.Hour+59*time.Minute || f.events.late[0].Kind != sqlite.JobKindDirectSendLater {
		t.Fatalf("late = %+v", f.events.late)
	}
}

// A day late or more it is missed: not sent, the draft kept, the user told.
func TestSendLaterADayLateIsMissedAndKeepsTheDraft(t *testing.T) {
	f := newSendLaterFixture(t)
	f.scheduleSendLater("sl-missed", time.Hour)
	f.clock.advance(time.Hour + 24*time.Hour)
	f.runner.Pass(context.Background())
	job := f.job("sl-missed")
	if job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedMissed || f.submissions() != 0 || !f.draftKept() || f.intent() != "" {
		t.Fatalf("job %+v, submissions %d, draft kept %v, intent %q", job, f.submissions(), f.draftKept(), f.intent())
	}
	if len(f.events.failed) != 1 || f.events.failed[0].Reason != sqlite.JobFailedMissed || f.events.failed[0].JobID != "sl-missed" {
		t.Fatalf("failed = %+v", f.events.failed)
	}
}

// A crash between the claim and the send: the next process sends it once.
func TestSendLaterCrashBetweenClaimAndSendSendsOnce(t *testing.T) {
	f := newSendLaterFixture(t)
	ctx := context.Background()
	f.scheduleSendLater("sl-crash", time.Minute)
	f.clock.advance(time.Minute)
	if claim, err := f.store.ClaimUndoSend(ctx, "sl-crash", f.clock.Now()); err != nil || !claim.Claimed {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	f.clock.advance(time.Minute)
	f.runner = f.newRunner()
	f.runner.Pass(ctx)
	f.runner.Pass(ctx)
	if job := f.job("sl-crash"); job.State != sqlite.JobDone || job.Attempts != 2 || f.submissions() != 1 || f.intent() != sqlite.SendSent {
		t.Fatalf("job %+v, submissions %d, intent %q", job, f.submissions(), f.intent())
	}
}

// A crash after the outbox marked the intent submitting: it may have gone out, so it is never sent again, even
// when the next process starts more than a day later.
func TestSendLaterCrashAfterSubmittingIsNeverResent(t *testing.T) {
	f := newSendLaterFixture(t)
	ctx := context.Background()
	f.scheduleSendLater("sl-submitting", time.Minute)
	f.clock.advance(time.Minute)
	if claim, err := f.store.ClaimUndoSend(ctx, "sl-submitting", f.clock.Now()); err != nil || !claim.Claimed {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	if err := f.store.MarkSendSubmittingFenced(ctx, f.draftID, f.hash, testAccount, generation(1)); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(48 * time.Hour)
	f.runner = f.newRunner()
	f.runner.Pass(ctx)
	if job := f.job("sl-submitting"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedSendUncertain || f.submissions() != 0 {
		t.Fatalf("job %+v, submissions %d", job, f.submissions())
	}
}

// A crash after the claim, then the Mac off for a day: the reserved send is not resumed a day late; the
// reservation goes with the job, so the kept draft can be sent again.
func TestSendLaterClaimedThenOffForADayIsMissed(t *testing.T) {
	f := newSendLaterFixture(t)
	ctx := context.Background()
	f.scheduleSendLater("sl-claimed", time.Minute)
	f.clock.advance(time.Minute)
	if claim, err := f.store.ClaimUndoSend(ctx, "sl-claimed", f.clock.Now()); err != nil || !claim.Claimed {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	f.clock.advance(25 * time.Hour)
	f.runner = f.newRunner()
	f.runner.Pass(ctx)
	if job := f.job("sl-claimed"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedMissed || f.submissions() != 0 || f.intent() != "" || !f.draftKept() {
		t.Fatalf("job %+v, submissions %d, intent %q", job, f.submissions(), f.intent())
	}
}

// The account joined a Node and the job wasn't handed over before its time: it fails sourceChanged, the draft kept.
func TestSendLaterAfterTheAccountJoinedANodeFails(t *testing.T) {
	f := newSendLaterFixture(t)
	f.scheduleSendLater("sl-moved", time.Hour)
	f.flipToNode()
	f.clock.advance(time.Hour)
	f.runner.Pass(context.Background())
	if job := f.job("sl-moved"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedSourceChanged || f.submissions() != 0 || !f.draftKept() {
		t.Fatalf("job %+v, submissions %d", job, f.submissions())
	}
}

func TestSendLaterScheduleChecks(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t) // declares no device jobs: the iPhone
	if _, _, err := f.runner.Schedule(ctx, f.sendLater("sl-phone", time.Hour)); !errors.Is(err, ErrNeedsSync) {
		t.Fatalf("iPhone = %v, want ErrNeedsSync", err)
	}
	f = newSendLaterFixture(t)
	if _, _, err := f.runner.Schedule(ctx, f.sendLater("sl-now", 0)); err == nil {
		t.Fatal("a Send Later due now was taken")
	}
	wrongHash := f.sendLater("sl-hash", time.Hour)
	wrongHash.UndoSend.ExpectedHash = "0000000000000000000000000000000000000000000000000000000000000000"
	if _, _, err := f.runner.Schedule(ctx, wrongHash); !errors.Is(err, sqlite.ErrDraftConflict) {
		t.Fatalf("a changed draft = %v", err)
	}
	noFence := f.sendLater("sl-fence", time.Hour)
	noFence.ExpectedSourceGeneration = nil
	if _, _, err := f.runner.Schedule(ctx, noFence); !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("a Send Later without its generation = %v", err)
	}
	f.scheduleSendLater("sl-first", 2*time.Hour)
	var refusal *Refusal
	if _, _, err := f.runner.Schedule(ctx, f.sendLater("sl-second", 3*time.Hour)); !errors.As(err, &refusal) || refusal.Message != AlreadyScheduledReason {
		t.Fatalf("a second Send Later of the draft = %v", err)
	}
	// A replay of the first answers it unchanged.
	if job, created, err := f.runner.Schedule(ctx, f.sendLater("sl-first", 2*time.Hour)); err != nil || created || job.ID != "sl-first" {
		t.Fatalf("replay = %+v %v %v", job, created, err)
	}
	// A reminder waits on the send; moving the send to or past the reminder is refused.
	if _, _, err := f.runner.Schedule(ctx, ScheduleRequest{ID: "fu-1", Kind: sqlite.JobKindDirectFollowUp, AccountID: testAccount,
		DueAt: f.clock.Now().Add(5 * time.Hour), FollowUp: &sqlite.FollowUpPayload{DraftID: f.draftID, Alerts: true}}); err != nil {
		t.Fatal(err)
	}
	if cancelled, _, err := f.runner.Cancel(ctx, "sl-first"); err != nil || !cancelled {
		t.Fatalf("cancel = %v %v", cancelled, err)
	}
	if _, _, err := f.runner.Schedule(ctx, f.sendLater("sl-after", 5*time.Hour)); !errors.As(err, &refusal) || refusal.Message != "Pick a send time before its reminder." {
		t.Fatalf("a send at its reminder = %v", err)
	}
}

// The switcher's port (DeviceJobs, through core/ffi): pending jobs, a hand-off, a refusal, and a pull-back.
func TestTheSwitchersDeviceJobPort(t *testing.T) {
	f := newSendLaterFixture(t)
	ctx := context.Background()
	f.scheduleSendLater("sl-port", 2*time.Hour)
	if _, _, err := f.runner.Schedule(ctx, ScheduleRequest{ID: "fu-port", Kind: sqlite.JobKindDirectFollowUp, AccountID: testAccount,
		DueAt: f.clock.Now().Add(5 * time.Hour), FollowUp: &sqlite.FollowUpPayload{DraftID: f.draftID, To: []string{"friend@example.test"},
			Subject: "Undo me", Alerts: true}}); err != nil {
		t.Fatal(err)
	}
	pending, err := f.runner.PendingDeviceJobs(ctx, testAccount)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	send, followUp := pending[0], pending[1]
	if send.Kind != sqlite.JobKindDirectSendLater || send.DraftID != f.draftID || send.Subject != "Undo me" || len(send.To) != 1 ||
		followUp.Kind != sqlite.JobKindDirectFollowUp || followUp.Sent || !followUp.HeldLocally || !followUp.Alerts {
		t.Fatalf("pending = %+v", pending)
	}
	if err := f.runner.HandedOffDeviceJob(ctx, "acc_other", "sl-port"); !errors.Is(err, ErrNotTheAccounts) {
		t.Fatalf("another account's hand-off = %v", err)
	}
	if err := f.runner.HandedOffDeviceJob(ctx, testAccount, "sl-port"); err != nil {
		t.Fatal(err)
	}
	if job := f.job("sl-port"); job.State != sqlite.JobDone {
		t.Fatalf("handed-off job = %+v", job)
	}
	// With the send gone to the Node the follow-up no longer waits on a local send.
	if pending, _ := f.runner.PendingDeviceJobs(ctx, testAccount); len(pending) != 1 || pending[0].HeldLocally {
		t.Fatalf("pending = %+v", pending)
	}
	// A refused one fails, the draft kept, the user told; a follow-up's refusal leaves it here.
	f.scheduleSendLater("sl-refused", 3*time.Hour)
	if err := f.runner.NotHandedOffDeviceJob(ctx, testAccount, "sl-refused", ""); err != nil {
		t.Fatal(err)
	}
	if job := f.job("sl-refused"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedNotHandedOff || !f.draftKept() {
		t.Fatalf("refused job = %+v", job)
	}
	if len(f.events.failed) != 1 || f.events.failed[0].Reason != sqlite.JobFailedNotHandedOff {
		t.Fatalf("failed = %+v", f.events.failed)
	}
	if err := f.runner.NotHandedOffDeviceJob(ctx, testAccount, "fu-port", ""); err != nil || f.job("fu-port").State != sqlite.JobScheduled {
		t.Fatalf("a follow-up the Node refused: %+v %v", f.job("fu-port"), err)
	}
	// A pull-back adopts the Node's Send Later of a draft stored here, fenced on the release's generation, and is
	// idempotent; one of a draft this device doesn't hold is refused.
	adopted := AdoptedDeviceJob{JobID: "pbj-1", Kind: sqlite.JobKindDirectSendLater, DueAt: f.clock.Now().Add(4 * time.Hour), DraftID: f.draftID,
		ExpectedSourceGeneration: 3}
	for range 2 {
		if err := f.runner.AdoptDeviceJob(ctx, testAccount, adopted); err != nil {
			t.Fatal(err)
		}
	}
	if job := f.job("pbj-1"); job.Kind != sqlite.JobKindDirectSendLater || job.ExpectedSourceGeneration == nil || *job.ExpectedSourceGeneration != 3 {
		t.Fatalf("adopted = %+v", job)
	}
	elsewhere := adopted
	elsewhere.JobID, elsewhere.DraftID = "pbj-2", "drf_elsewhere"
	if err := f.runner.AdoptDeviceJob(ctx, testAccount, elsewhere); !errors.Is(err, ErrDeviceJobNotAdopted) {
		t.Fatalf("a draft this device doesn't hold = %v", err)
	}
	if err := f.runner.RemoveDeviceJob(ctx, testAccount, "pbj-1"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := f.store.LoadJob(ctx, "pbj-1"); found {
		t.Fatal("the removed adoption stayed")
	}
	// Without the capability a pull-back adopts nothing.
	phone := newFixture(t)
	if err := phone.runner.AdoptDeviceJob(ctx, testAccount, adopted); !errors.Is(err, ErrDeviceJobNotAdopted) {
		t.Fatalf("an iPhone's adoption = %v", err)
	}
}

// nodeSource is the account's source after flipToNode, as a release names it.
var nodeSource = map[string]any{"accountID": testAccount, "kind": "node_backed", "mode": "node",
	"nodeID": "6f1c2a8e-4b7d-4c1e-9a3f-2d5e8b9c0a1f", "logicalMailboxID": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	"providerIdentity": "imap:me@example.test", "generation": 2}

// SW-6: a release pulls the Node's Send Later back (fenced at the release's generation) and then fails before its
// source write. The job comes due while the account is still Node-backed one generation behind: it waits for the
// release the switcher's next pass runs, and sends then.
func TestAPulledBackSendLaterWaitsForAReleaseThatFailedOnce(t *testing.T) {
	ctx := context.Background()
	f := newSendLaterFixture(t)
	f.flipToNode()
	adopted := AdoptedDeviceJob{JobID: "pbj-wait", Kind: sqlite.JobKindDirectSendLater, DueAt: f.clock.Now().Add(time.Minute), DraftID: f.draftID,
		ExpectedSourceGeneration: 3}
	if err := f.runner.AdoptDeviceJob(ctx, testAccount, adopted); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(2 * time.Minute)
	f.runner.Pass(ctx)
	if job := f.job("pbj-wait"); job.State != sqlite.JobScheduled || f.submissions() != 0 || f.intent() != "" || len(f.events.failed) != 0 {
		t.Fatalf("before the release: job %+v, submissions %d, intent %q, failed %+v", job, f.submissions(), f.intent(), f.events.failed)
	}
	f.journal("ReleaseNodeBackedAccountToDirect", map[string]any{"source": nodeSource, "deletionPending": false})
	f.clock.advance(time.Minute)
	f.runner.Pass(ctx)
	if job := f.job("pbj-wait"); job.State != sqlite.JobDone || f.submissions() != 1 {
		t.Fatalf("after the release: job %+v, submissions %d", job, f.submissions())
	}
}

// The release never lands (the account stays on its Node): the wait is bounded, then the job fails as any other
// whose source moved, the draft kept.
func TestAPulledBackSendLaterStopsWaitingForARelease(t *testing.T) {
	ctx := context.Background()
	f := newSendLaterFixture(t)
	f.flipToNode()
	adopted := AdoptedDeviceJob{JobID: "pbj-never", Kind: sqlite.JobKindDirectSendLater, DueAt: f.clock.Now().Add(time.Minute), DraftID: f.draftID,
		ExpectedSourceGeneration: 3}
	if err := f.runner.AdoptDeviceJob(ctx, testAccount, adopted); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(time.Minute + sqlite.ReleasePendingWait)
	f.runner.Pass(ctx)
	if job := f.job("pbj-never"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedSourceChanged || f.submissions() != 0 || !f.draftKept() {
		t.Fatalf("job %+v, submissions %d", job, f.submissions())
	}
}

// The host registers its accounts after Open: a Send Later due at the first pass (the Mac was off, or a crash
// interrupted its claim) waits for its account, unclaimed and not failed, and sends once AccountRegistered names it.
func TestSendLaterWaitsForItsAccountToBeRegistered(t *testing.T) {
	f := newSendLaterFixture(t)
	ctx := context.Background()
	f.scheduleSendLater("sl-wait", time.Minute)
	f.clock.advance(2 * time.Minute)
	registered := false
	runner := New(Config{Store: f.store, Outbox: f.outbox, Now: f.clock.Now, Events: f.events.all(),
		Nudge: func() { f.nudges++ }, TrustAnchorsDER: [][]byte{f.server.CertificateDER()}, DeviceJobs: f.deviceJobs,
		AccountReady: func(id string) bool { return registered && id == testAccount }})
	if again := runner.Pass(ctx); again != AccountWait {
		t.Fatalf("pass asks again in %v, want the account wait", again)
	}
	job := f.job("sl-wait")
	if job.State != sqlite.JobScheduled || job.Attempts != 0 || !job.RunAt.Equal(f.clock.Now().Add(AccountWait)) || f.submissions() != 0 ||
		len(f.events.failed) != 0 {
		t.Fatalf("job %+v, submissions %d, failed %+v: it should wait unclaimed", job, f.submissions(), f.events.failed)
	}
	registered = true
	nudges := f.nudges
	runner.AccountRegistered(testAccount)
	if f.nudges != nudges+1 {
		t.Fatal("AccountRegistered didn't ask for a pass")
	}
	runner.Pass(ctx)
	if job := f.job("sl-wait"); job.State != sqlite.JobDone || job.Attempts != 1 || f.submissions() != 1 {
		t.Fatalf("job %+v, submissions %d after the registration", job, f.submissions())
	}
}

// A wait doesn't move the due time, and it ends: an account still not registered a day after the send time (the
// host removed it) lets the claim decide, and the Send Later is missed, its draft kept.
func TestSendLaterWaitingADayForItsAccountIsMissed(t *testing.T) {
	f := newSendLaterFixture(t)
	ctx := context.Background()
	f.scheduleSendLater("sl-wait-day", time.Minute)
	f.clock.advance(2 * time.Minute)
	runner := New(Config{Store: f.store, Outbox: f.outbox, Now: f.clock.Now, Events: f.events.all(),
		TrustAnchorsDER: [][]byte{f.server.CertificateDER()}, DeviceJobs: f.deviceJobs,
		AccountReady: func(string) bool { return false }})
	runner.Pass(ctx)
	if job := f.job("sl-wait-day"); job.State != sqlite.JobScheduled {
		t.Fatalf("job %+v, want it waiting", job)
	}
	f.clock.advance(24 * time.Hour)
	runner.Pass(ctx)
	if job := f.job("sl-wait-day"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedMissed || f.submissions() != 0 || !f.draftKept() {
		t.Fatalf("job %+v, submissions %d", job, f.submissions())
	}
	if len(f.events.failed) != 1 || f.events.failed[0].Reason != sqlite.JobFailedMissed {
		t.Fatalf("failed = %+v", f.events.failed)
	}
}
