package jobs

import (
	"context"
	"encoding/json"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Reschedule (core-account-registry design §3, CR-7's UpdateScheduledMail for a device job): a device job's new due
// time, under the checks a new job of its kind gets. A job that a claim took, or that ended, is not changed (the
// Node's JobChangeable: only a scheduled job its worker hasn't claimed); the answer then says so with changed false
// and the job as it is. A Send Later waiting to retry is scheduled and moves (#110): the new time replaces its
// backoff and its attempts stay (sqlite.RescheduleJob), unless its content may have gone out.

// Reschedule moves account's job jobID to due. The kind's capability (a directSendLater or directFollowUp the
// platform no longer declares is ErrNeedsSync), the due-time policy (ScheduleRefusal) and the order of a Send
// Later and its reminder (schedule.SendBeforeReminderRefusal, ReminderAfterSendRefusal) are checked as at Schedule;
// a refusal is *Refusal. An Undo Send's window is never moved (ErrInvalidJob). No such job of the account is
// sqlite.ErrJobNotFound.
func (r *Runner) Reschedule(ctx context.Context, account, jobID string, due time.Time) (job sqlite.Job, changed bool, err error) {
	stored, found, err := r.cfg.Store.LoadJob(ctx, jobID)
	switch {
	case err != nil:
		return sqlite.Job{}, false, err
	case !found || stored.AccountID != account:
		return sqlite.Job{}, false, sqlite.ErrJobNotFound
	case stored.Kind == sqlite.JobKindUndoSend:
		return sqlite.Job{}, false, ErrInvalidJob
	case stored.State != sqlite.JobScheduled:
		return stored, false, nil
	}
	if deviceKind(stored.Kind) != "" && !r.declares(stored.Kind) {
		return sqlite.Job{}, false, ErrNeedsSync
	}
	if message := ScheduleRefusal(stored.Kind, due, r.cfg.Now()); message != "" {
		return sqlite.Job{}, false, &Refusal{Message: message}
	}
	if err := r.checkOrder(ctx, stored, due); err != nil {
		return sqlite.Job{}, false, err
	}
	job, changed, err = r.cfg.Store.RescheduleJob(ctx, jobID, account, due)
	if err == nil && changed && r.cfg.Nudge != nil {
		r.cfg.Nudge()
	}
	return job, changed, err
}

// checkOrder keeps a Send Later before the reminder waiting on its draft, and a reminder after the send holding it.
func (r *Runner) checkOrder(ctx context.Context, job sqlite.Job, due time.Time) error {
	var draftID string
	switch job.Kind {
	case sqlite.JobKindDirectSendLater:
		var p sqlite.UndoSendPayload
		if json.Unmarshal(job.Payload, &p) != nil {
			return nil
		}
		draftID = p.DraftID
	case sqlite.JobKindDirectFollowUp:
		p, err := sqlite.DecodeFollowUpPayload(job.Payload)
		if err != nil {
			return nil
		}
		draftID = p.DraftID
	default:
		return nil
	}
	send, reminder, err := r.draftJobs(ctx, job.AccountID, draftID)
	if err != nil {
		return err
	}
	switch {
	case job.Kind == sqlite.JobKindDirectSendLater && reminder != nil:
		if message := schedule.SendBeforeReminderRefusal(due, reminder.DueAt, true); message != "" {
			return &Refusal{Message: message}
		}
	case job.Kind == sqlite.JobKindDirectFollowUp && send != nil:
		if message := schedule.ReminderAfterSendRefusal(due, send.DueAt, true); message != "" {
			return &Refusal{Message: message}
		}
	}
	return nil
}

// DeviceJobsOf are account's jobs of kind that haven't ended (scheduled or running), by due time then ID.
func (r *Runner) DeviceJobsOf(ctx context.Context, account, kind string) ([]sqlite.Job, error) {
	all, err := r.cfg.Store.Jobs(ctx, sqlite.JobFilter{AccountID: account, States: []string{sqlite.JobScheduled, sqlite.JobRunning}})
	if err != nil {
		return nil, err
	}
	out := make([]sqlite.Job, 0, len(all))
	for _, job := range all {
		if job.Kind == kind {
			out = append(out, job)
		}
	}
	return out, nil
}
