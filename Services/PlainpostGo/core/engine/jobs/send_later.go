package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// directSendLater (core-account-registry design §3.1 and §6, Q4 b; CR-11): a Direct account's Send Later on a device
// that declares it keeps jobs alive (Config.DeviceJobs: the Mac's service, a LaunchAgent that runs with the app
// quit). It is undoSend's job at a time the user picked: it holds the draft at its hash and the source generation it
// was decided under, and at its due time ClaimUndoSend claims it, reserves the (draft, hash) direct send intent and
// the device outbox sends it, so it goes out at most once across a crash, fenced by the source generation. The one
// difference is the missed rule (owner decision 2026-11-19, schedule.DeviceSendDue): a claim schedule.MissedSendAfter
// or more after its due time (the Mac was asleep or off) doesn't send; the job fails with missed, the draft stays in
// Drafts and JobFailed tells the user. Less late, it sends, and a send past schedule.LateThreshold is JobLate.
//
// A Direct→Node switch hands it to the Node (core/nodeclient/switcher, through DeviceJobs below): the draft is saved
// to the Node and a scheduled_send under the job's ID takes over; a Node that won't take it fails the job with
// notHandedOff (the draft kept). A Node→Direct switch pulls the Node's back (AdoptDeviceJob).

// AlreadyScheduledReason refuses a second Send Later of a draft a send already holds (the Node's copy).
const AlreadyScheduledReason = "This message is already scheduled."

func init() {
	register(sqlite.JobKindDirectSendLater, handler{build: buildSendLater, check: checkSendLater, run: runUndoSend})
}

func buildSendLater(request ScheduleRequest) (sqlite.Job, error) {
	if request.Snooze != nil || request.FollowUp != nil {
		return sqlite.Job{}, ErrInvalidJob
	}
	job, err := buildUndoSend(request)
	job.Kind = sqlite.JobKindDirectSendLater
	return job, err
}

// checkSendLater refuses a Send Later the platform doesn't keep (ErrNeedsSync), one whose draft isn't stored at the
// hash for the account, one of a draft another send already holds, and one at or after a reminder waiting for it
// (schedule.SendBeforeReminderRefusal).
func checkSendLater(ctx context.Context, r *Runner, request ScheduleRequest) error {
	if !r.declares(sqlite.JobKindDirectSendLater) {
		return ErrNeedsSync
	}
	if err := checkUndoSend(ctx, r, request); err != nil {
		return err
	}
	held, reminder, err := r.draftJobs(ctx, request.AccountID, request.UndoSend.DraftID)
	if err != nil {
		return err
	}
	if held != nil {
		return &Refusal{Message: AlreadyScheduledReason}
	}
	if reminder != nil {
		if message := schedule.SendBeforeReminderRefusal(request.DueAt, reminder.DueAt, true); message != "" {
			return &Refusal{Message: message}
		}
	}
	return nil
}

// draftJobs are the send holding draftID (an undoSend or directSendLater scheduled or running) and the earliest
// reminder waiting on it (a directFollowUp), nil when none.
func (r *Runner) draftJobs(ctx context.Context, account, draftID string) (send, reminder *sqlite.Job, err error) {
	jobs, err := r.cfg.Store.DraftJobs(ctx, account, draftID)
	if err != nil {
		return nil, nil, err
	}
	for i := range jobs {
		switch job := &jobs[i]; {
		case sqlite.IsDirectSendKind(job.Kind) && send == nil:
			send = job
		case job.Kind == sqlite.JobKindDirectFollowUp && reminder == nil:
			reminder = job
		}
	}
	return send, reminder, nil
}

// DeviceJob is a pending directSendLater or directFollowUp as a Direct↔Node switch moves it (switcher.DeviceJob).
type DeviceJob struct {
	JobID     string
	Kind      string
	AccountID string
	DueAt     time.Time
	DraftID   string
	// To and Subject are the draft's (a Send Later) or the payload's (a follow-up): the Node payload's display data.
	To      []string
	Subject string
	// Alerts is a follow-up's Alert Me.
	Alerts bool
	// Sent: a follow-up's message went out. HeldLocally: a send on this device still holds its draft.
	Sent        bool
	HeldLocally bool
	// Parked: a follow-up that came due and waits in Follow-ups (#96).
	Parked bool
	// ExpectedHash is a Send Later's draft hash.
	ExpectedHash string
}

// PendingDeviceJobs are account's scheduled directSendLater and directFollowUp jobs, Send Laters first.
func (r *Runner) PendingDeviceJobs(ctx context.Context, account string) ([]DeviceJob, error) {
	rows, err := r.cfg.Store.DeviceJobs(ctx, sqlite.DeviceJobFilter{AccountID: account})
	if err != nil {
		return nil, err
	}
	var sends, followUps []DeviceJob
	for _, row := range rows {
		job := DeviceJob{JobID: row.ID, Kind: row.Kind, AccountID: row.AccountID, DueAt: row.DueAt}
		switch row.Kind {
		case sqlite.JobKindDirectSendLater:
			var p sqlite.UndoSendPayload
			if json.Unmarshal(row.Payload, &p) != nil || p.DraftID == "" {
				continue // its claim fails it
			}
			job.DraftID, job.ExpectedHash = p.DraftID, p.ExpectedHash
			if draft, found, err := r.cfg.Store.LoadDraft(ctx, p.DraftID); err != nil {
				return nil, err
			} else if found {
				job.To, job.Subject = draft.To, draft.Subject
			}
			sends = append(sends, job)
		case sqlite.JobKindDirectFollowUp:
			p, err := sqlite.DecodeFollowUpPayload(row.Payload)
			if err != nil {
				continue
			}
			facts, err := r.cfg.Store.DirectFollowUpFacts(ctx, row.AccountID, p, r.cfg.Now())
			if err != nil {
				return nil, err
			}
			job.DraftID, job.To, job.Subject, job.Alerts = p.DraftID, p.To, p.Subject, p.Alerts
			job.Sent, job.HeldLocally, job.Parked = facts.Sent, facts.HeldBySend, p.Due
			followUps = append(followUps, job)
		}
	}
	return append(sends, followUps...), nil
}

// HandedOffDeviceJob ends a device job a Node took: done here (the Node runs it now). A follow-up's pending alert
// goes (JobDue, handedOff, no notify).
func (r *Runner) HandedOffDeviceJob(ctx context.Context, account, jobID string) error {
	job, err := r.deviceJobOf(ctx, account, jobID)
	if err != nil || job == nil {
		return err
	}
	ended, err := r.cfg.Store.EndDeviceJob(ctx, jobID, sqlite.JobDone, "", "", r.cfg.Now())
	if err != nil || !ended {
		return err
	}
	if job.Kind == sqlite.JobKindDirectFollowUp {
		r.reportFollowUp(*job, EndHandedOff, false, "", "")
	}
	return nil
}

// NotHandedOffDeviceJob is a device job a Node won't take. A Send Later fails with notHandedOff: not sent, the draft
// kept, JobFailed tells the user (the account is the Node's now, so this device can't send it either). A follow-up
// stays on this device: it watches the mirrored mail as it watched the synced mail.
func (r *Runner) NotHandedOffDeviceJob(ctx context.Context, account, jobID, message string) error {
	job, err := r.deviceJobOf(ctx, account, jobID)
	if err != nil || job == nil || job.Kind != sqlite.JobKindDirectSendLater {
		return err
	}
	if message == "" {
		message = "the Sync Node didn't take the scheduled send; the draft is kept"
	}
	ended, err := r.cfg.Store.EndDeviceJob(ctx, jobID, sqlite.JobFailed, sqlite.JobFailedNotHandedOff, message, r.cfg.Now())
	if err != nil || !ended {
		return err
	}
	if r.cfg.Events.Failed != nil {
		r.cfg.Events.Failed(Failed{JobID: job.ID, Kind: job.Kind, AccountID: job.AccountID, Reason: sqlite.JobFailedNotHandedOff, Message: message})
	}
	return nil
}

// AdoptedDeviceJob is a Node scheduled_send or follow_up a Node→Direct switch pulls back.
type AdoptedDeviceJob struct {
	JobID   string
	Kind    string
	DueAt   time.Time
	DraftID string
	// ExpectedSourceGeneration is the Direct source's generation after the release (a Send Later's fence).
	ExpectedSourceGeneration int64
	// To, Subject and Alerts are a follow-up's (the Node payload's); From and OwnAddresses the account's.
	To           []string
	Subject      string
	Alerts       bool
	From         string
	OwnAddresses []string
}

// ErrDeviceJobNotAdopted is a pull-back this device can't adopt: its draft isn't stored here (a Send Later), or the
// platform keeps no such job.
var ErrDeviceJobNotAdopted = errors.New("jobs: this device can't take the job")

// AdoptDeviceJob makes a local job of a Node's Send Later or follow-up (a pull-back before a Node→Direct switch),
// idempotent by its ID. Its time isn't checked (one due already runs at once). A Send Later needs its draft stored
// here; it sends the stored draft at its hash now.
func (r *Runner) AdoptDeviceJob(ctx context.Context, account string, adopted AdoptedDeviceJob) error {
	if adopted.JobID == "" || account == "" || adopted.DraftID == "" || !r.declares(adopted.Kind) {
		return ErrDeviceJobNotAdopted
	}
	job := sqlite.Job{ID: adopted.JobID, Kind: adopted.Kind, AccountID: account, DueAt: adopted.DueAt}
	switch adopted.Kind {
	case sqlite.JobKindDirectSendLater:
		draft, found, err := r.cfg.Store.LoadDraft(ctx, adopted.DraftID)
		if err != nil {
			return err
		}
		if !found || draft.AccountID != account {
			return ErrDeviceJobNotAdopted
		}
		payload, err := json.Marshal(sqlite.UndoSendPayload{DraftID: draft.ID, ExpectedHash: draft.ContentHash()})
		if err != nil {
			return err
		}
		generation := adopted.ExpectedSourceGeneration
		job.Payload, job.ExpectedSourceGeneration = payload, &generation
	case sqlite.JobKindDirectFollowUp:
		payload, err := json.Marshal(sqlite.FollowUpPayload{DraftID: adopted.DraftID, From: adopted.From, OwnAddresses: adopted.OwnAddresses,
			To: adopted.To, Subject: adopted.Subject, Alerts: adopted.Alerts})
		if err != nil {
			return err
		}
		job.Payload = payload
	default:
		return ErrDeviceJobNotAdopted
	}
	// The source fence is the release's next generation, which isn't written yet: the job is written unfenced and
	// its claim checks the fence then.
	_, created, err := r.cfg.Store.ScheduleUnfencedJob(ctx, job, r.cfg.Now())
	if errors.Is(err, sqlite.ErrJobConflict) {
		return nil // adopted by an earlier attempt (its draft changed since): that job stands
	}
	if err != nil {
		return err
	}
	if created && r.cfg.Nudge != nil {
		r.cfg.Nudge()
	}
	return nil
}

// RemoveDeviceJob deletes a scheduled device job quietly: a pull-back the Node didn't let go of (it stays there).
func (r *Runner) RemoveDeviceJob(ctx context.Context, account, jobID string) error {
	job, err := r.deviceJobOf(ctx, account, jobID)
	if err != nil || job == nil {
		return err
	}
	_, _, err = r.cfg.Store.CancelJob(ctx, jobID)
	return err
}

// deviceJobOf loads account's device job jobID (nil when there is none; ErrNotTheAccounts for another account's).
func (r *Runner) deviceJobOf(ctx context.Context, account, jobID string) (*sqlite.Job, error) {
	job, found, err := r.cfg.Store.LoadJob(ctx, jobID)
	if err != nil || !found || (job.Kind != sqlite.JobKindDirectSendLater && job.Kind != sqlite.JobKindDirectFollowUp) {
		return nil, err
	}
	if job.AccountID != account {
		return nil, ErrNotTheAccounts
	}
	return &job, nil
}
