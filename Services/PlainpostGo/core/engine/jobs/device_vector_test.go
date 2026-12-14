package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The job runner's reader of Protocol/scheduled-mail-v1/fixtures/device-v1.json (CR-11): every case through the
// runner on a real store, so the device jobs decide as core/policy/schedule's deciders (device.go) say.
//
//   - device-schedule → Schedule of a directSendLater or directFollowUp on a runner with the case's deviceJobs:
//     created (device), ErrNeedsSync (needsSync) or a Refusal with the copy (refused);
//   - device-send → a directSendLater due at the case's due, run at its now, through the device outbox to a fixture
//     SMTP server: sent (late: JobLate by lateSeconds) or missed (failed, nothing submitted, the draft kept);
//   - device-credentials-unreadable → the same job when the host can't read the account's credentials at its now: a wait
//     (no attempt counted, nothing reported) or, a day late, missed;
//   - device-source-moved → the same job with the account moved to a Node, the Node's copy as the case says: handed over
//     (done, no JobFailed), failed sourceChanged, or a wait;
//   - device-follow-up-reply → a sent message and the case's message in its conversation, then CheckFollowUps: the
//     follow-up done (JobDue reply) or still scheduled;
//   - device-follow-up-due → the case's facts as rows, then a pass at the due time: JobDue as the action says
//     (due with notify and preview; reply; dismissed), or a wait (still scheduled, no JobDue); a due one is parked
//     (still scheduled, marked due, never run again), the others done;
//   - device-edit → a Send Later in the case's job state (retryWaiting: its first attempt failed and it waits to
//     retry, the attempt's reservation left), then SaveDraft of an edit naming it (sendLaterJobID): saved
//     (the pin moved, and at its time the edit is what goes out) or refused with the copy (the draft and job as they were);
//   - device-reschedule → a Send Later in the case's job state (retryMaybeSent: waiting to retry with its content's intent
//     past reserved), then the runner's Reschedule to a new time (#110): applied (due and run time there, attempts kept,
//     nothing sent before it, sent at it) or rejected (changed false, the job as it was).

type deviceCaseInput struct {
	Decision      string   `json:"decision"`
	Kind          string   `json:"kind"`
	DeviceJobs    []string `json:"deviceJobs"`
	Due           string   `json:"due"`
	Now           string   `json:"now"`
	SentAt        *string  `json:"sentAt"`
	ReceivedAt    string   `json:"receivedAt"`
	From          string   `json:"from"`
	FollowUpFrom  string   `json:"followUpFrom"`
	InSent        bool     `json:"inSent"`
	OwnAddresses  []string `json:"ownAddresses"`
	AutoSubmitted bool     `json:"autoSubmitted"`
	Sent          bool     `json:"sent"`
	HeldBySend    bool     `json:"heldBySend"`
	Answered      bool     `json:"answered"`
	Alerts        bool     `json:"alerts"`
	Recipient     string   `json:"recipient"`
	NodeHolds     string   `json:"nodeHolds"`
	JobState      string   `json:"jobState"`
}

type deviceCaseExpect struct {
	Outcome     *string `json:"outcome,omitempty"`
	Refusal     *string `json:"refusal,omitempty"`
	Action      *string `json:"action,omitempty"`
	Late        *bool   `json:"late,omitempty"`
	LateSeconds *int64  `json:"lateSeconds,omitempty"`
	Completes   *bool   `json:"completes,omitempty"`
	Notify      *bool   `json:"notify,omitempty"`
	Preview     *string `json:"preview,omitempty"`
	Parked      *bool   `json:"parked,omitempty"`
	Edit        *string `json:"edit,omitempty"`
	Reschedule  *string `json:"reschedule,omitempty"`
}

func TestVectorDeviceJobsOnTheRunner(t *testing.T) {
	seen := map[string]int{}
	contracttest.Run(t, "scheduled-mail-v1", "device-v1.json", func(t *testing.T, c contracttest.Case) {
		var in deviceCaseInput
		var want deviceCaseExpect
		c.DecodeInput(t, &in)
		c.DecodeExpect(t, &want)
		seen[in.Decision]++
		switch in.Decision {
		case "device-schedule":
			deviceScheduleCase(t, c, in, want)
		case "device-send":
			deviceSendCase(t, c, in, want)
		case "device-credentials-unreadable":
			deviceCredentialsCase(t, c, in, want)
		case "device-source-moved":
			deviceSourceMovedCase(t, c, in, want)
		case "device-follow-up-reply":
			deviceReplyCase(t, c, in, want)
		case "device-follow-up-due":
			deviceDueCase(t, c, in, want)
		case "device-edit":
			deviceEditCase(t, c, in, want)
		case "device-reschedule":
			deviceRescheduleCase(t, c, in, want)
		default:
			t.Fatalf("[%s] unknown decision %q", c.ID, in.Decision)
		}
	})
	for _, decision := range []string{"device-schedule", "device-send", "device-credentials-unreadable", "device-source-moved", "device-follow-up-reply", "device-follow-up-due", "device-edit", "device-reschedule"} {
		if seen[decision] == 0 {
			t.Fatalf("no %s case ran", decision)
		}
	}
}

func deviceScheduleCase(t *testing.T, c contracttest.Case, in deviceCaseInput, want deviceCaseExpect) {
	f := newFixture(t)
	f.deviceJobs = in.DeviceJobs
	f.runner = f.newRunner()
	f.clock.now = vectorTime(t, in.Now)
	due := vectorTime(t, in.Due)
	request := ScheduleRequest{ID: "job-" + c.ID, AccountID: testAccount, DueAt: due}
	switch in.Kind {
	case "sendLater":
		request.Kind, request.ExpectedSourceGeneration = sqlite.JobKindDirectSendLater, generation(1)
		request.UndoSend = &sqlite.UndoSendPayload{DraftID: f.draftID, ExpectedHash: f.hash}
	case "followUp":
		request.Kind = sqlite.JobKindDirectFollowUp
		request.FollowUp = &sqlite.FollowUpPayload{DraftID: f.draftID, From: testEmail, To: []string{"friend@example.test"}, Alerts: true}
	default:
		t.Fatalf("[%s] kind %q", c.ID, in.Kind)
	}
	_, _, err := f.runner.Schedule(context.Background(), request)
	var refusal *Refusal
	outcome, message := "device", ""
	switch {
	case err == nil:
	case errors.Is(err, ErrNeedsSync):
		outcome = "needsSync"
	case errors.As(err, &refusal):
		outcome, message = "refused", refusal.Message
	default:
		t.Fatalf("[%s] schedule: %v", c.ID, err)
	}
	if outcome != *want.Outcome || message != *want.Refusal {
		t.Fatalf("[%s] = %s %q, want %s %q", c.ID, outcome, message, *want.Outcome, *want.Refusal)
	}
}

func deviceSendCase(t *testing.T, c contracttest.Case, in deviceCaseInput, want deviceCaseExpect) {
	f := newSendLaterFixture(t)
	due, now := vectorTime(t, in.Due), vectorTime(t, in.Now)
	f.clock.now = due.Add(-time.Minute)
	f.scheduleSendLater("job-send", time.Minute)
	f.clock.now = now
	f.runner.Pass(context.Background())
	job := f.job("job-send")
	switch *want.Action {
	case "send":
		if job.State != sqlite.JobDone || f.submissions() != 1 {
			t.Fatalf("[%s] job %+v, submissions %d: want sent", c.ID, job, f.submissions())
		}
		late := len(f.events.late) == 1
		if late != *want.Late || (late && int64(f.events.late[0].By/time.Second) != *want.LateSeconds) {
			t.Fatalf("[%s] late %+v, want %v by %ds", c.ID, f.events.late, *want.Late, *want.LateSeconds)
		}
	case "missed":
		if job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedMissed || f.submissions() != 0 || !f.draftKept() {
			t.Fatalf("[%s] job %+v, submissions %d, draft kept %v: want missed", c.ID, job, f.submissions(), f.draftKept())
		}
		if len(f.events.failed) != 1 || f.events.failed[0].Reason != sqlite.JobFailedMissed {
			t.Fatalf("[%s] failed %+v", c.ID, f.events.failed)
		}
	default:
		t.Fatalf("[%s] action %q", c.ID, *want.Action)
	}
}

func deviceReplyCase(t *testing.T, c contracttest.Case, in deviceCaseInput, want deviceCaseExpect) {
	received := vectorTime(t, in.ReceivedAt)
	now := received.Add(time.Hour)
	f := newFollowUpFixture(t, now, allDeviceJobs)
	if in.SentAt != nil {
		f.sent(vectorTime(t, *in.SentAt))
	}
	if _, err := f.schedule("job-reply", now.Add(72*time.Hour), sqlite.FollowUpPayload{From: in.FollowUpFrom, OwnAddresses: in.OwnAddresses,
		To: []string{"ada@example.test"}, Subject: "Plans", Alerts: true}); err != nil {
		t.Fatalf("[%s] schedule: %v", c.ID, err)
	}
	f.message("m_case", in.From, received, in.InSent, in.AutoSubmitted)
	f.runner.CheckFollowUps(context.Background(), followUpAccount)
	completed := f.job("job-reply").State == sqlite.JobDone
	if completed != *want.Completes {
		t.Fatalf("[%s] completed %v, want %v", c.ID, completed, *want.Completes)
	}
	if dues := f.dues(); completed && (len(dues) != 1 || dues[0].End != "reply" || dues[0].Notify) {
		t.Fatalf("[%s] JobDue %+v", c.ID, dues)
	}
}

func deviceDueCase(t *testing.T, c contracttest.Case, in deviceCaseInput, want deviceCaseExpect) {
	f := newFollowUpFixture(t, epoch, allDeviceJobs)
	if in.Sent {
		f.sent(epoch.Add(-time.Hour))
	}
	if in.Answered {
		f.message("m_reply", "ada@example.test", epoch.Add(-30*time.Minute), false, false)
	}
	if _, err := f.schedule("job-due", epoch.Add(time.Hour), sqlite.FollowUpPayload{From: testEmail, To: []string{in.Recipient},
		Subject: "Plans", Alerts: in.Alerts}); err != nil {
		t.Fatalf("[%s] schedule: %v", c.ID, err)
	}
	if in.HeldBySend {
		// A send of the draft still holds it at the reminder's time (a retry waiting): written as the runner leaves it.
		f.exec(`INSERT INTO core_jobs (id, kind, account_id, due_at, run_at, payload_json, state, attempts, expected_source_generation, created_at)
            VALUES ('send', 'directSendLater', ?, ?, ?, json_object('draftID', ?, 'expectedHash', 'h'), 'scheduled', 1, 1, ?)`,
			followUpAccount, sqlite.TimeSeconds(epoch.Add(30*time.Minute)), sqlite.TimeSeconds(epoch.Add(10*time.Hour)), f.draftID,
			sqlite.TimeSeconds(epoch))
	}
	f.clock.advance(time.Hour)
	f.runner.Pass(context.Background())
	dues := f.dues()
	if *want.Action == "wait" {
		if job := f.job("job-due"); job.State != sqlite.JobScheduled || len(dues) != 0 {
			t.Fatalf("[%s] job %+v, JobDue %+v: want a wait", c.ID, job, dues)
		}
		return
	}
	end := map[string]string{"due": "due", "satisfy": "reply", "dismiss": EndDismissed}[*want.Action]
	if len(dues) != 1 || dues[0].End != end || dues[0].Notify != *want.Notify || dues[0].Preview != *want.Preview {
		t.Fatalf("[%s] JobDue %+v, want end %q notify %v preview %q", c.ID, dues, end, *want.Notify, *want.Preview)
	}
	job := f.job("job-due")
	p, _ := sqlite.DecodeFollowUpPayload(job.Payload)
	parked := job.State == sqlite.JobScheduled && p.Due && job.RunAt.Equal(sqlite.FollowUpParkedRunAt)
	if parked != *want.Parked || (!parked && job.State != sqlite.JobDone) {
		t.Fatalf("[%s] job %+v (due %v), want parked %v", c.ID, job, p.Due, *want.Parked)
	}
	if parked {
		// Never run again: a later pass leaves it parked and reports nothing more.
		f.clock.advance(48 * time.Hour)
		f.runner.Pass(context.Background())
		if again := f.job("job-due"); again.State != sqlite.JobScheduled || len(f.dues()) != 1 {
			t.Fatalf("[%s] after another pass: job %+v, JobDue %+v", c.ID, again, f.dues())
		}
	}
}

// deviceEditCase: a Send Later of the fixture's draft in the case's job state, then an edit saved naming it.
func deviceEditCase(t *testing.T, c contracttest.Case, in deviceCaseInput, want deviceCaseExpect) {
	f := newSendLaterFixture(t)
	ctx := context.Background()
	f.scheduleSendLater("job-edit", time.Hour)
	switch in.JobState {
	case "scheduled":
	case "retryWaiting":
		// Its time comes and the attempt fails before the server took it: the claim's reservation is left and the
		// job waits to retry.
		f.clock.advance(time.Hour)
		f.outbox.errs = []error{errors.New("connection reset")}
		f.runner.Pass(ctx)
		if job := f.job("job-edit"); job.State != sqlite.JobScheduled || job.Attempts != 1 || f.submissions() != 0 {
			t.Fatalf("[%s] job %+v after a failed attempt, want it waiting to retry", c.ID, job)
		}
		if state, err := f.store.SendIntentState(ctx, f.draftID, f.hash); err != nil || state != sqlite.SendReserved {
			t.Fatalf("[%s] the failed attempt's intent = %q %v, want reserved", c.ID, state, err)
		}
	case "claimed":
		if err := f.store.ExecForTest(ctx, `UPDATE core_jobs SET state = 'running', attempts = 1 WHERE id = 'job-edit'`); err != nil {
			t.Fatal(err)
		}
	case "cancelled":
		if cancelled, _, err := f.runner.Cancel(ctx, "job-edit"); err != nil || !cancelled {
			t.Fatalf("[%s] cancel: %v %v", c.ID, cancelled, err)
		}
	default:
		t.Fatalf("[%s] job state %q", c.ID, in.JobState)
	}
	before, _, err := f.store.LoadJob(ctx, "job-edit") // a cancelled one is gone
	if err != nil {
		t.Fatal(err)
	}
	edited := sqlite.DraftRecord{ID: f.draftID, AccountID: testAccount, From: testEmail, To: []string{"friend@example.test"},
		Subject: "Undo me", BodyPlain: "Edited at the last minute.", CreatedBy: "user"}
	saved, err := f.store.SaveDraftChecked(ctx, edited, sqlite.DraftSaveCheck{SendLaterJobID: "job-edit"})
	var refusal *sqlite.ActionRefusal
	switch {
	case err == nil:
		if *want.Edit != "saved" {
			t.Fatalf("[%s] saved, want %s %q", c.ID, *want.Edit, *want.Refusal)
		}
	case errors.As(err, &refusal):
		if *want.Edit != "refused" || refusal.Message != *want.Refusal {
			t.Fatalf("[%s] refused %q, want %s %q", c.ID, refusal.Message, *want.Edit, *want.Refusal)
		}
		if draft, _, _ := f.store.LoadDraft(ctx, f.draftID); draft.ContentHash() != f.hash {
			t.Fatalf("[%s] a refused edit wrote the draft", c.ID)
		}
		if after, _, _ := f.store.LoadJob(ctx, "job-edit"); string(after.Payload) != string(before.Payload) || after.State != before.State {
			t.Fatalf("[%s] a refused edit changed the job: %+v", c.ID, after)
		}
		return
	default:
		t.Fatalf("[%s] save: %v", c.ID, err)
	}
	job := f.job("job-edit")
	var p sqlite.UndoSendPayload
	if json.Unmarshal(job.Payload, &p) != nil || p.ExpectedHash != saved.Hash || !job.DueAt.Equal(before.DueAt) || !job.RunAt.Equal(before.RunAt) ||
		job.Attempts != before.Attempts || job.State != sqlite.JobScheduled {
		t.Fatalf("[%s] job %+v after the edit, want its pin at %s and its time, retry time and attempts kept", c.ID, job, saved.Hash)
	}
	if state, err := f.store.SendIntentState(ctx, f.draftID, f.hash); err != nil || state != "" {
		t.Fatalf("[%s] the earlier content's intent = %q %v after the edit, want none", c.ID, state, err)
	}
	f.clock.now = job.RunAt
	f.runner.Pass(ctx)
	submissions := f.server.Submissions()
	if job := f.job("job-edit"); job.State != sqlite.JobDone || len(submissions) != 1 ||
		!strings.Contains(string(submissions[0].Message), "Edited at the last minute.") {
		t.Fatalf("[%s] job %+v, %d submissions: want the edit sent", c.ID, job, len(submissions))
	}
}

// deviceRescheduleCase: a Send Later of the fixture's draft in the case's job state, then Change Time to a later time.
func deviceRescheduleCase(t *testing.T, c contracttest.Case, in deviceCaseInput, want deviceCaseExpect) {
	f := newSendLaterFixture(t)
	ctx := context.Background()
	f.scheduleSendLater("job-move", time.Hour)
	switch in.JobState {
	case "scheduled":
	case "retryWaiting", "retryMaybeSent":
		// Its time comes and the attempt fails before the server took it: the claim's reservation is left and the
		// job waits to retry.
		f.clock.advance(time.Hour)
		f.outbox.errs = []error{errors.New("connection reset")}
		f.runner.Pass(ctx)
		if job := f.job("job-move"); job.State != sqlite.JobScheduled || job.Attempts != 1 || f.submissions() != 0 {
			t.Fatalf("[%s] job %+v after a failed attempt, want it waiting to retry", c.ID, job)
		}
		if in.JobState == "retryMaybeSent" {
			if err := f.store.ExecForTest(ctx, `UPDATE direct_send_intents SET state = 'uncertain' WHERE draft_id = ? AND content_hash = ?`,
				f.draftID, f.hash); err != nil {
				t.Fatal(err)
			}
		}
	case "claimed":
		if err := f.store.ExecForTest(ctx, `UPDATE core_jobs SET state = 'running', attempts = 1 WHERE id = 'job-move'`); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("[%s] job state %q", c.ID, in.JobState)
	}
	before := f.job("job-move")
	due := f.clock.Now().Add(3 * time.Hour)
	job, changed, err := f.runner.Reschedule(ctx, testAccount, "job-move", due)
	if err != nil {
		t.Fatalf("[%s] reschedule: %v", c.ID, err)
	}
	if *want.Reschedule == "rejected" {
		after := f.job("job-move")
		if changed || !after.DueAt.Equal(before.DueAt) || !after.RunAt.Equal(before.RunAt) || after.State != before.State || after.Attempts != before.Attempts ||
			!job.DueAt.Equal(before.DueAt) {
			t.Fatalf("[%s] changed %v, job %+v (answered %+v), want it rejected and as it was %+v", c.ID, changed, after, job, before)
		}
		return
	}
	if !changed || !job.DueAt.Equal(time.Unix(due.Unix(), 0)) || !job.RunAt.Equal(job.DueAt) || job.Attempts != before.Attempts ||
		job.State != sqlite.JobScheduled {
		t.Fatalf("[%s] changed %v, job %+v, want due and run time at %s with %d attempts", c.ID, changed, job, due, before.Attempts)
	}
	// Not at its old time (or the old retry time): the new time replaced it.
	f.clock.now = before.RunAt.Add(time.Minute)
	f.runner.Pass(ctx)
	if f.submissions() != 0 || f.job("job-move").State != sqlite.JobScheduled {
		t.Fatalf("[%s] sent before its new time", c.ID)
	}
	f.clock.now = job.RunAt
	f.runner.Pass(ctx)
	if after := f.job("job-move"); after.State != sqlite.JobDone || f.submissions() != 1 {
		t.Fatalf("[%s] job %+v, %d submissions at its new time: want it sent", c.ID, after, f.submissions())
	}
}

// deviceCredentialsCase: a Send Later due at the case's due whose account credentials the host can't read at its now:
// it waits (scheduled, no attempt counted, nothing sent, no JobFailed) or, 24 hours late, is missed.
func deviceCredentialsCase(t *testing.T, c contracttest.Case, in deviceCaseInput, want deviceCaseExpect) {
	f := newSendLaterFixture(t)
	due, now := vectorTime(t, in.Due), vectorTime(t, in.Now)
	f.clock.now = due.Add(-time.Minute)
	f.scheduleSendLater("job-locked", time.Minute)
	f.clock.now = now
	f.outbox.errs = []error{&accounts.CredentialError{Err: errors.New("the host answered an error: keychain locked")}}
	f.runner.Pass(context.Background())
	job := f.job("job-locked")
	switch *want.Action {
	case "wait":
		if job.State != sqlite.JobScheduled || job.Attempts != 0 || !job.DueAt.Equal(due) || f.submissions() != 0 || len(f.events.failed) != 0 || !f.draftKept() {
			t.Fatalf("[%s] job %+v, submissions %d, failed %+v: want a wait", c.ID, job, f.submissions(), f.events.failed)
		}
	case "missed":
		if job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedMissed || f.submissions() != 0 || !f.draftKept() {
			t.Fatalf("[%s] job %+v, submissions %d: want missed", c.ID, job, f.submissions())
		}
	default:
		t.Fatalf("[%s] action %q", c.ID, *want.Action)
	}
}

// deviceSourceMovedCase: a Send Later whose source moved under it (the account joined a Node) at the case's now, with
// the Node's copy as the case says: handedOver (done, no JobFailed, nothing sent here), failed (sourceChanged, the
// draft kept) or wait (scheduled, no attempt counted, nothing reported).
func deviceSourceMovedCase(t *testing.T, c contracttest.Case, in deviceCaseInput, want deviceCaseExpect) {
	f := newSendLaterFixture(t)
	f.holding(schedule.NodeHold(in.NodeHolds))
	due, now := vectorTime(t, in.Due), vectorTime(t, in.Now)
	f.clock.now = due.Add(-time.Minute)
	f.scheduleSendLater("job-moved", time.Minute)
	f.flipToNode()
	f.clock.now = now
	f.runner.Pass(context.Background())
	job := f.job("job-moved")
	switch *want.Outcome {
	case "handedOver":
		if job.State != sqlite.JobDone || job.FailureReason != "" || f.submissions() != 0 || len(f.events.failed) != 0 {
			t.Fatalf("[%s] job %+v, submissions %d, failed %+v: want handed over", c.ID, job, f.submissions(), f.events.failed)
		}
	case "failed":
		if job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedSourceChanged || f.submissions() != 0 || !f.draftKept() ||
			len(f.events.failed) != 1 {
			t.Fatalf("[%s] job %+v, failed %+v: want sourceChanged", c.ID, job, f.events.failed)
		}
	case "wait":
		if job.State != sqlite.JobScheduled || job.Attempts != 0 || len(f.events.failed) != 0 || f.submissions() != 0 {
			t.Fatalf("[%s] job %+v, failed %+v: want a wait", c.ID, job, f.events.failed)
		}
	default:
		t.Fatalf("[%s] outcome %q", c.ID, *want.Outcome)
	}
}
