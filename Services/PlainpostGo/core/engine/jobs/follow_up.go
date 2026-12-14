package jobs

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// directFollowUp (core-account-registry design §3.1, CR-11): a Direct account's follow-up reminder ("remind me if
// nobody replies") on a device that declares it keeps jobs alive. It watches the conversation of the message its
// draft goes out as (sqlite's direct_follow_up.go finds it by the draft's Message-ID):
//   - a reply completes it before its time: the device sync pass asks (CheckFollowUps, through device.Config's
//     FollowUps hook) after each account's pass, and every runner pass looks again; JobDue (reply, no notify) lets
//     the host remove the alert it scheduled, so no alert fires for a message someone answered;
//   - at its due time the store decides in one transaction (schedule.DeviceFollowUpDue, the Node's DecideFollowUpRun):
//     no reply yet → parked (#96: still scheduled, marked due, never run again, listed in Follow-ups until Dismiss, a
//     reply or Remind Again), JobDue (due) notifying with Alert Me on ("No reply from … yet"); a reply already stored →
//     done quietly (reply); its message still held by a send on this device → it waits for that send; never sent →
//     done quietly (dismissed);
//   - CancelJob (Dismiss) ends it, pending or parked; JobDue (cancel) removes the alert. Reschedule (Remind Again)
//     makes a parked one a pending reminder again.
//
// A Direct→Node switch hands a follow-up waiting for a Send Later to the Node together with that send (switcher);
// one whose message already went out stays here, since the Node holds no draft of a message this device sent, and
// keeps watching the mirrored mail.

// The JobDue ends of a follow-up besides snooze.LocalEnd's due, reply, cancel and handedOff.
const (
	// EndDismissed: its message never went out (no send held it at its time).
	EndDismissed = "dismissed"
	// EndHandedOff: a Direct→Node switch gave it to the Node.
	EndHandedOff = "handedOff"
)

func init() {
	register(sqlite.JobKindDirectFollowUp, handler{build: buildFollowUp, check: checkFollowUp, run: runFollowUp, cancel: cancelFollowUp})
	passHooks = append(passHooks, func(ctx context.Context, r *Runner) { r.CheckFollowUps(ctx, "") })
}

func buildFollowUp(request ScheduleRequest) (sqlite.Job, error) {
	if request.FollowUp == nil {
		return sqlite.Job{}, ErrInvalidJob
	}
	p := *request.FollowUp
	if p.DraftID == "" || request.ID == "" || request.AccountID == "" || request.UndoSend != nil || request.Snooze != nil {
		return sqlite.Job{}, ErrInvalidJob
	}
	p.Due = false // only the due step parks one
	payload, err := json.Marshal(p)
	if err != nil {
		return sqlite.Job{}, err
	}
	return sqlite.Job{ID: request.ID, Kind: sqlite.JobKindDirectFollowUp, AccountID: request.AccountID, DueAt: request.DueAt,
		Payload: payload}, nil
}

// checkFollowUp refuses a follow-up the platform doesn't keep (ErrNeedsSync), one whose draft is neither stored for
// the account nor sent, and one due at or before the send that holds its draft (schedule.ReminderAfterSendRefusal).
func checkFollowUp(ctx context.Context, r *Runner, request ScheduleRequest) error {
	if !r.declares(sqlite.JobKindDirectFollowUp) {
		return ErrNeedsSync
	}
	draft, found, err := r.cfg.Store.LoadDraft(ctx, request.FollowUp.DraftID)
	switch {
	case err != nil:
		return err
	case found && draft.AccountID != request.AccountID:
		return device.ErrWrongAccount
	}
	facts, err := r.cfg.Store.DirectFollowUpFacts(ctx, request.AccountID, *request.FollowUp, r.cfg.Now())
	if err != nil {
		return err
	}
	if !found && !facts.Sent {
		return sqlite.ErrDraftNotFound
	}
	send, _, err := r.draftJobs(ctx, request.AccountID, request.FollowUp.DraftID)
	if err != nil {
		return err
	}
	if send != nil && !facts.Sent {
		if message := schedule.ReminderAfterSendRefusal(request.DueAt, send.DueAt, true); message != "" {
			return &Refusal{Message: message}
		}
	}
	return nil
}

func runFollowUp(ctx context.Context, r *Runner, job sqlite.Job) outcome {
	step, err := r.cfg.Store.StepDirectFollowUp(ctx, job.ID, r.cfg.Now())
	switch {
	case err != nil && ctx.Err() != nil:
		return outcome{interrupted: true}
	case err != nil:
		return outcome{retry: true, retryMessage: err.Error(), claimFailed: true}
	case !step.Ran:
		return outcome{skip: true}
	case step.FailedReason != "":
		return outcome{failReason: step.FailedReason, failMessage: "the follow-up's payload names no draft", failWritten: true}
	}
	switch step.Action {
	case schedule.FollowUpWait:
		return outcome{skip: true} // the step moved its run time past the send that holds the draft
	case schedule.FollowUpComeDue:
		r.reportStep(step, "due")
		return outcome{parked: true, began: r.cfg.Now()} // a reminder hours late is JobLate too
	case schedule.FollowUpSatisfy:
		r.reportStep(step, "reply")
	default:
		r.reportStep(step, EndDismissed)
	}
	return outcome{skip: true} // ended in the step's transaction, quietly
}

func cancelFollowUp(ctx context.Context, r *Runner, job sqlite.Job) (bool, string, error) {
	cancelled, state, err := r.cfg.Store.CancelJob(ctx, job.ID)
	if err != nil || !cancelled {
		return cancelled, state, err
	}
	r.reportFollowUp(job, "cancel", false, "", "")
	return true, "", nil
}

func (r *Runner) reportStep(step sqlite.FollowUpStep, end string) {
	r.reportFollowUp(step.Job, end, step.Notify, step.Preview, step.SentMessageID)
}

// reportFollowUp tells the host a follow-up ended (JobDue): notify says its alert fires now.
func (r *Runner) reportFollowUp(job sqlite.Job, end string, notify bool, preview, sentMessageID string) {
	if r.cfg.Events.Due == nil {
		return
	}
	p, _ := sqlite.DecodeFollowUpPayload(job.Payload)
	recipient := ""
	if len(p.To) > 0 {
		recipient = p.To[0]
	}
	r.cfg.Events.Due(Due{JobID: job.ID, Kind: job.Kind, AccountID: job.AccountID, DueAt: job.DueAt, EndedAt: r.cfg.Now(), End: end,
		Notify: notify, MessageID: sentMessageID, Subject: p.Subject, Sender: recipient, Preview: preview})
}

// CheckFollowUps completes the follow-ups of account ("" every account) that a stored reply answers, and reports
// each (JobDue, reply, no notify). The device sync pass calls it after an account's pass (device.Config.FollowUps),
// and every runner pass for all accounts.
func (r *Runner) CheckFollowUps(ctx context.Context, account string) {
	answered, err := r.cfg.Store.AnswerDirectFollowUps(ctx, account, r.cfg.Now())
	if err != nil {
		if ctx.Err() == nil {
			r.log("follow-ups: " + err.Error())
		}
		return
	}
	for _, a := range answered {
		r.reportFollowUp(a.Job, "reply", false, "", a.SentMessageID)
	}
	if len(answered) > 0 {
		r.log("follow-ups: a reply completed " + strconv.Itoa(len(answered)) + " follow-up(s)")
	}
}
