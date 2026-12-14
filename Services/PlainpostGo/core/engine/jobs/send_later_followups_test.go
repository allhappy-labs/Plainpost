package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Follow-ups of CR-11 (issue 85): a due Send Later that races a Direct→Node switch is handed over, not failed, when
// the Node holds it; a send whose account credentials the host can't read waits without counting an attempt.

// holds is a NodeHold answering the scripted holds in turn (the last one repeats) and counting its asks.
type holds struct {
	answers []schedule.NodeHold
	asked   int
}

func (h *holds) hold(context.Context, string, string) schedule.NodeHold {
	i := min(h.asked, len(h.answers)-1)
	h.asked++
	return h.answers[i]
}

func (f *fixture) holding(answers ...schedule.NodeHold) *holds {
	h := &holds{answers: answers}
	f.nodeHold = h.hold
	f.runner = f.newRunner()
	return h
}

// The account joined a Node and the switcher's hand-off gave the Node the job (its answer was lost, so the local end
// didn't happen), then the job came due here: the fence stops the local send, the Node sends it. The device ends the
// job as handed over: no JobFailed, no JobLate, nothing sent here, the draft kept for the Node.
func TestSendLaterRacingASwitchIsHandedOverWhenTheNodeHoldsIt(t *testing.T) {
	f := newSendLaterFixture(t)
	asked := f.holding(schedule.NodeHoldHeld)
	ctx := context.Background()
	f.scheduleSendLater("sl-race", time.Minute)
	f.flipToNode()
	f.clock.advance(time.Minute)
	f.runner.Pass(ctx)
	job := f.job("sl-race")
	if job.State != sqlite.JobDone || job.FailureReason != "" || f.submissions() != 0 || !f.draftKept() || f.intent() != "" {
		t.Fatalf("job %+v, submissions %d, draft kept %v, intent %q", job, f.submissions(), f.draftKept(), f.intent())
	}
	if len(f.events.failed) != 0 || len(f.events.late) != 0 || asked.asked != 1 {
		t.Fatalf("failed %+v, late %+v, asked %d", f.events.failed, f.events.late, asked.asked)
	}
	// The switcher's own hand-off end, arriving after the race, leaves the finished job as it is.
	if err := f.runner.HandedOffDeviceJob(ctx, testAccount, "sl-race"); err != nil || f.job("sl-race").State != sqlite.JobDone {
		t.Fatalf("hand-off after the race: %v, %+v", err, f.job("sl-race"))
	}
	f.runner.Pass(ctx)
	if f.submissions() != 0 || len(f.events.failed) != 0 {
		t.Fatalf("submissions %d, failed %+v after another pass", f.submissions(), f.events.failed)
	}
}

// The same race, seen at the send instead of the claim: the claim's fence held, the outbox's fence didn't.
func TestSendLaterStoppedByTheOutboxFenceIsHandedOverWhenTheNodeHolds(t *testing.T) {
	f := newSendLaterFixture(t)
	f.holding(schedule.NodeHoldHeld)
	f.outbox.errs = []error{sqlite.ErrSourceChanged}
	f.scheduleSendLater("sl-outbox", time.Minute)
	f.clock.advance(time.Minute)
	f.runner.Pass(context.Background())
	if job := f.job("sl-outbox"); job.State != sqlite.JobDone || job.FailureReason != "" || f.submissions() != 0 || len(f.events.failed) != 0 {
		t.Fatalf("job %+v, submissions %d, failed %+v", job, f.submissions(), f.events.failed)
	}
}

// A Node with no copy of the job never sends it: the job fails sourceChanged as before, and the user is told.
func TestSendLaterSourceMovedWithoutANodeCopyStillFails(t *testing.T) {
	for _, hold := range []schedule.NodeHold{schedule.NodeHoldAbsent, ""} {
		f := newSendLaterFixture(t)
		if hold != "" {
			f.holding(hold)
		}
		f.scheduleSendLater("sl-none", time.Minute)
		f.flipToNode()
		f.clock.advance(time.Minute)
		f.runner.Pass(context.Background())
		job := f.job("sl-none")
		if job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedSourceChanged || f.submissions() != 0 || !f.draftKept() {
			t.Fatalf("[%q] job %+v, submissions %d, draft kept %v", hold, job, f.submissions(), f.draftKept())
		}
		if len(f.events.failed) != 1 || f.events.failed[0].Reason != sqlite.JobFailedSourceChanged {
			t.Fatalf("[%q] failed %+v", hold, f.events.failed)
		}
	}
}

// A Node that can't be asked yet: the job waits (no attempt counted, not failed) and asks again, then is handed over.
func TestSendLaterSourceMovedWaitsForANodeThatCantBeAsked(t *testing.T) {
	f := newSendLaterFixture(t)
	asked := f.holding(schedule.NodeHoldUnknown, schedule.NodeHoldHeld)
	ctx := context.Background()
	f.scheduleSendLater("sl-unknown", time.Minute)
	f.flipToNode()
	f.clock.advance(time.Minute)
	f.runner.Pass(ctx)
	job := f.job("sl-unknown")
	if job.State != sqlite.JobScheduled || job.Attempts != 0 || !job.RunAt.Equal(f.clock.Now().Add(SourceMovedWait)) || len(f.events.failed) != 0 {
		t.Fatalf("job %+v, failed %+v", job, f.events.failed)
	}
	f.clock.advance(SourceMovedWait)
	f.runner.Pass(ctx)
	if job := f.job("sl-unknown"); job.State != sqlite.JobDone || len(f.events.failed) != 0 || f.submissions() != 0 || asked.asked != 2 {
		t.Fatalf("job %+v, failed %+v, submissions %d, asked %d", job, f.events.failed, f.submissions(), asked.asked)
	}
}

// A Node that stays unreadable for schedule.HandOffSettleWait past the time: the job fails as one the Node never took.
func TestSendLaterSourceMovedGivesUpOnANodeThatStaysUnreadable(t *testing.T) {
	f := newSendLaterFixture(t)
	f.holding(schedule.NodeHoldUnknown)
	ctx := context.Background()
	f.scheduleSendLater("sl-gone", time.Minute)
	f.flipToNode()
	f.clock.advance(time.Minute)
	for f.clock.Now().Sub(epoch.Add(time.Minute)) < schedule.HandOffSettleWait {
		f.runner.Pass(ctx)
		if job := f.job("sl-gone"); job.State != sqlite.JobScheduled || len(f.events.failed) != 0 {
			t.Fatalf("at %v: job %+v, failed %+v", f.clock.Now(), job, f.events.failed)
		}
		f.clock.advance(SourceMovedWait)
	}
	f.runner.Pass(ctx)
	if job := f.job("sl-gone"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedSourceChanged || !f.draftKept() {
		t.Fatalf("job %+v, draft kept %v", job, f.draftKept())
	}
	if len(f.events.failed) != 1 {
		t.Fatalf("failed %+v", f.events.failed)
	}
}

// An Undo Send is never handed to a Node (its window is seconds): it fails sourceChanged whatever the Node holds.
func TestUndoSendSourceMovedIsNeverHandedOver(t *testing.T) {
	f := newSendLaterFixture(t)
	asked := f.holding(schedule.NodeHoldHeld)
	f.schedule("us-moved", 10*time.Second)
	f.flipToNode()
	f.clock.advance(10 * time.Second)
	f.runner.Pass(context.Background())
	if job := f.job("us-moved"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedSourceChanged || asked.asked != 0 {
		t.Fatalf("job %+v, asked %d", job, asked.asked)
	}
}

// unreadable is what the account engine answers when the host's vault read fails (a locked Mac keychain): a
// CredentialError whose cause isn't "not found".
func unreadable() error {
	return &accounts.CredentialError{Err: errors.New("the host answered an error: keychain locked")}
}

// The credentials can't be read at the send time: the job waits, no attempt counted and its due time kept, however
// many times; once they can be read, it sends once.
func TestSendLaterWaitsWhileTheCredentialsCantBeRead(t *testing.T) {
	f := newSendLaterFixture(t)
	ctx := context.Background()
	f.scheduleSendLater("sl-locked", time.Minute)
	due := f.job("sl-locked").DueAt
	f.clock.advance(time.Minute)
	for i := 0; i < MaxAttempts+2; i++ {
		f.outbox.errs = []error{unreadable()}
		f.runner.Pass(ctx)
		job := f.job("sl-locked")
		if job.State != sqlite.JobScheduled || job.Attempts != 0 || !job.DueAt.Equal(due) || !job.RunAt.Equal(f.clock.Now().Add(CredentialWait)) ||
			job.ClaimedAt != nil || len(f.events.failed) != 0 || f.submissions() != 0 {
			t.Fatalf("wait %d: job %+v, failed %+v, submissions %d", i, job, f.events.failed, f.submissions())
		}
		f.clock.advance(CredentialWait)
	}
	f.runner.Pass(ctx)
	job := f.job("sl-locked")
	if job.State != sqlite.JobDone || job.Attempts != 1 || f.submissions() != 1 || f.intent() != sqlite.SendSent || len(f.events.failed) != 0 {
		t.Fatalf("job %+v, submissions %d, intent %q, failed %+v", job, f.submissions(), f.intent(), f.events.failed)
	}
	if len(f.events.late) != 1 {
		t.Fatalf("the send that finally went out is late: %+v", f.events.late)
	}
}

// Unreadable for a day: the 24-hour rule decides as for any late Send Later: missed, the draft kept.
func TestSendLaterUnreadableCredentialsAreBoundedByTheMissedRule(t *testing.T) {
	f := newSendLaterFixture(t)
	ctx := context.Background()
	f.scheduleSendLater("sl-day", time.Minute)
	f.clock.advance(time.Minute)
	f.outbox.errs = []error{unreadable()}
	f.runner.Pass(ctx)
	f.clock.advance(schedule.MissedSendAfter) // 24 h past its time: the next claim is missed
	f.outbox.errs = []error{unreadable()}
	f.runner.Pass(ctx)
	if job := f.job("sl-day"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedMissed || f.submissions() != 0 || !f.draftKept() || f.intent() != "" {
		t.Fatalf("job %+v, submissions %d, draft kept %v, intent %q", job, f.submissions(), f.draftKept(), f.intent())
	}
	if len(f.events.failed) != 1 || f.events.failed[0].Reason != sqlite.JobFailedMissed {
		t.Fatalf("failed %+v", f.events.failed)
	}
}

// A secret the vault says it doesn't hold (not an unreadable one) needs a new sign-in: it is a failed attempt as before.
func TestSendLaterMissingCredentialsStayACountedAttempt(t *testing.T) {
	f := newSendLaterFixture(t)
	f.scheduleSendLater("sl-missing", time.Minute)
	f.clock.advance(time.Minute)
	f.outbox.errs = []error{&accounts.CredentialError{Err: host.ErrSecretNotFound}}
	f.runner.Pass(context.Background())
	if job := f.job("sl-missing"); job.State != sqlite.JobScheduled || job.Attempts != 1 || !job.RunAt.Equal(f.clock.Now().Add(Backoff(1))) {
		t.Fatalf("job %+v", job)
	}
}

// An Undo Send waits for unreadable credentials the same way, and past a day falls back to the counted retries.
func TestUndoSendWaitsWhileTheCredentialsCantBeRead(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.schedule("us-locked", 10*time.Second)
	f.clock.advance(10 * time.Second)
	f.outbox.errs = []error{unreadable()}
	f.runner.Pass(ctx)
	if job := f.job("us-locked"); job.State != sqlite.JobScheduled || job.Attempts != 0 || len(f.events.failed) != 0 {
		t.Fatalf("job %+v, failed %+v", job, f.events.failed)
	}
	f.clock.advance(schedule.MissedSendAfter)
	f.outbox.errs = []error{unreadable()}
	f.runner.Pass(ctx)
	if job := f.job("us-locked"); job.State != sqlite.JobScheduled || job.Attempts != 1 {
		t.Fatalf("a day on, a counted attempt: %+v", job)
	}
	f.clock.advance(time.Hour)
	f.runner.Pass(ctx)
	if job := f.job("us-locked"); job.State != sqlite.JobDone || f.submissions() != 1 {
		t.Fatalf("readable again: job %+v, submissions %d", job, f.submissions())
	}
}
