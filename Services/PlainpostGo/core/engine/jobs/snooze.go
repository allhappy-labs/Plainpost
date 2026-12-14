package jobs

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// directSnooze (decision 19; P6-d1g): a Direct account's snooze on this device. The Sync Node snoozes by moving the
// conversation into its Plainpost/Snoozed folder and returning it at its time; a Direct account has no Node, so the
// device keeps the snooze itself (sqlite's direct_snooze.go): the conversation's messages leave this device's Inbox
// lists when the job is scheduled and come back when it ends. The job's payload is the snooze_return payload's
// canonical bytes (snooze.EncodeReturnPayload), the same a device schedules on a Node, so a Direct→Node switch hands
// the Node exactly that (core/nodeclient/switcher, through this file's LocalSnoozes methods).
//
// Each end decides with snooze.DecideLocalEnd, the Node's ReturnPushes and WritesReturnRecord over the same facts
// (snooze-v1 decision-v1's local-end cases):
//   - at its time (the job's run): back to the Inbox, a reminder_return.v1 return recorded on this device as a Node
//     return at its time writes it, and JobDue with notify (the host's local notification already fired at the due
//     time; JobDue settles it). A late run is JobLate as well.
//   - a reply (the pass hook, snooze.DecideReplyWake as the Node's wake hook): back to the Inbox with no record and no
//     alert; JobDue without notify removes the pending notification.
//   - CancelJob (Unsnooze, Remove Reminder): back to the Inbox, nothing recorded; JobDue without notify.
//   - a switch: handed to the Node (RemoveSnooze; no alert), or returned now (ReturnSnoozeNow; alert and record).
// directRemind (remind.go) is the same job for a reply-aware Remind Me (if_no_reply or regardless).

// SnoozeRequest is a directSnooze's or directRemind's schedule: the snooze_return payload's fields, and the account's
// own addresses (a reply from one of them is the user's own and wakes nothing).
type SnoozeRequest struct {
	MessageID       string
	Subject         string
	Sender          string
	Mode            string
	ConversationKey *string
	OwnAddresses    []string
}

// Due is a local snooze that ended (the JobDue event).
type Due struct {
	JobID, Kind, AccountID string
	DueAt, EndedAt         time.Time
	// End is how it ended (snooze.LocalEnd*); Notify says the reminder alerts now, Recorded that a return was written.
	End      string
	Notify   bool
	Recorded bool
	// MessageID, Subject and Sender are the payload's (the notification's text). A directFollowUp's are its sent
	// message, its subject and its first recipient.
	MessageID, Subject, Sender string
	// Preview is a directFollowUp's alert text ("No reply from … yet"; "" unless it came due).
	Preview string
}

// LocalSnooze is a pending local snooze as a Direct↔Node switch moves it (switcher.LocalSnooze).
type LocalSnooze struct {
	JobID   string
	Kind    string
	DueAt   time.Time
	Payload []byte
}

func init() {
	register(sqlite.JobKindDirectSnooze, snoozeHandler(sqlite.JobKindDirectSnooze))
	passHooks = append(passHooks, func(ctx context.Context, r *Runner) { r.snoozePass(ctx) })
}

func snoozeHandler(kind string) handler {
	return handler{
		build:    func(request ScheduleRequest) (sqlite.Job, error) { return buildSnooze(kind, request) },
		check:    func(context.Context, *Runner, ScheduleRequest) error { return nil },
		run:      runSnooze,
		schedule: scheduleSnooze,
		cancel:   cancelSnooze,
	}
}

func buildSnooze(kind string, request ScheduleRequest) (sqlite.Job, error) {
	s := request.Snooze
	if s == nil || request.ID == "" || request.AccountID == "" || request.UndoSend != nil {
		return sqlite.Job{}, ErrInvalidJob
	}
	mode := s.Mode
	if mode == "" {
		mode = snooze.SnoozeModeStandard
	}
	if !snooze.LocalKindMode(kind, mode) {
		return sqlite.Job{}, ErrInvalidJob
	}
	payload, err := snooze.EncodeReturnPayload(snooze.ReturnPayload{MessageID: s.MessageID, Subject: s.Subject, Sender: s.Sender,
		Mode: mode}, s.ConversationKey)
	if err != nil {
		return sqlite.Job{}, err
	}
	if _, err := snooze.DecodeReturnPayload(payload); err != nil {
		return sqlite.Job{}, ErrInvalidJob
	}
	return sqlite.Job{ID: request.ID, Kind: kind, AccountID: request.AccountID, DueAt: request.DueAt, Payload: payload,
		ExpectedSourceGeneration: request.ExpectedSourceGeneration}, nil
}

func scheduleSnooze(ctx context.Context, r *Runner, job sqlite.Job, request ScheduleRequest) (sqlite.Job, bool, error) {
	stored, created, seq, err := r.cfg.Store.ScheduleDirectSnooze(ctx, job, request.Snooze.OwnAddresses, false, r.cfg.Now())
	if errors.Is(err, sqlite.ErrSnoozeTooLong) {
		return sqlite.Job{}, false, &Refusal{Message: snooze.UnsnoozableReason}
	}
	if err != nil {
		return sqlite.Job{}, false, err
	}
	r.changed(job.AccountID, seq)
	return stored, created, nil
}

func runSnooze(ctx context.Context, r *Runner, job sqlite.Job) outcome {
	end, ok := r.endSnooze(ctx, job.ID, snooze.LocalEndDue, nil)
	switch {
	case ctx.Err() != nil && !ok:
		return outcome{interrupted: true}
	case !ok:
		return outcome{retry: true, retryMessage: "the snooze's end couldn't be written", claimFailed: true}
	case !end.Ended:
		return outcome{skip: true}
	}
	return outcome{done: true, began: r.cfg.Now()}
}

func cancelSnooze(ctx context.Context, r *Runner, job sqlite.Job) (bool, string, error) {
	end, err := r.cfg.Store.EndDirectSnooze(ctx, job.ID, snooze.LocalEndCancel, nil, r.cfg.Now())
	if err != nil {
		return false, "", err
	}
	if !end.Ended {
		return false, end.State, nil
	}
	r.reportEnd(ctx, end)
	return true, "", nil
}

// endSnooze ends a snooze and reports it; ok false: the store failed (logged).
func (r *Runner) endSnooze(ctx context.Context, jobID string, how snooze.LocalEnd, fallback *sqlite.Job) (sqlite.DirectSnoozeEnd, bool) {
	end, err := r.cfg.Store.EndDirectSnooze(ctx, jobID, how, fallback, r.cfg.Now())
	if err != nil {
		if ctx.Err() == nil {
			r.log("snooze " + jobID + ": " + err.Error())
		}
		return end, false
	}
	if end.Ended {
		r.reportEnd(ctx, end)
	}
	return end, true
}

// seenQueuer is the device engine's QueueSeenPushes: an end that marked a message unread has its push queued now
// (the engine's start and every sync queue it too, so a missed one is picked up later).
type seenQueuer interface {
	QueueSeenPushes(ctx context.Context) error
}

func (r *Runner) reportEnd(ctx context.Context, end sqlite.DirectSnoozeEnd) {
	r.changed(end.Job.AccountID, end.Seq)
	if queuer, ok := r.cfg.Outbox.(seenQueuer); ok && end.MarkedUnread != "" {
		if err := queuer.QueueSeenPushes(ctx); err != nil && ctx.Err() == nil {
			r.log("snooze " + end.Job.ID + ": unread push: " + err.Error())
		}
	}
	if r.cfg.Events.Due != nil {
		r.cfg.Events.Due(Due{JobID: end.Job.ID, Kind: end.Job.Kind, AccountID: end.Job.AccountID, DueAt: end.Job.DueAt,
			EndedAt: r.cfg.Now(), End: string(end.End), Notify: end.Outcome.Notify, Recorded: end.Recorded,
			MessageID: end.Payload.MessageID, Subject: end.Payload.Subject, Sender: end.Payload.Sender})
	}
}

func (r *Runner) changed(accountID string, seq int64) {
	if seq > 0 && r.cfg.Events.Changed != nil {
		r.cfg.Events.Changed(accountID, seq)
	}
}

// snoozePass binds the snoozes whose mail arrived and wakes those a reply woke, before the pass runs the due jobs
// (a woken one is due now, so it runs in this pass).
func (r *Runner) snoozePass(ctx context.Context) {
	woken, bound, seq, err := r.cfg.Store.DirectSnoozePass(ctx, r.cfg.Now())
	if err != nil {
		if ctx.Err() == nil {
			r.log("snooze pass: " + err.Error())
		}
		return
	}
	for _, account := range bound {
		r.changed(account, seq)
	}
	if len(woken) > 0 {
		r.log("snooze: a reply woke " + strconv.Itoa(len(woken)) + " snooze(s)")
	}
}

// The switcher's port (switcher.LocalSnoozes, adapted by core/ffi): a Direct↔Node switch moves the account's local
// snoozes to the Node and back.

// PendingSnoozes are account's live local snoozes.
func (r *Runner) PendingSnoozes(ctx context.Context, account string) ([]LocalSnooze, error) {
	live, err := r.cfg.Store.DirectSnoozes(ctx, sqlite.DirectSnoozeFilter{AccountID: account})
	if err != nil {
		return nil, err
	}
	out := make([]LocalSnooze, len(live))
	for i, s := range live {
		out[i] = LocalSnooze{JobID: s.Job.ID, Kind: s.Job.Kind, DueAt: s.Job.DueAt, Payload: s.Job.Payload}
	}
	return out, nil
}

// RemoveSnooze ends a local snooze the Node took (handed off) or a pull-back undid: its messages show here again
// (the Node holds the conversation now) with no alert; JobDue (notify false) removes its notification.
func (r *Runner) RemoveSnooze(ctx context.Context, account, jobID string) error {
	if err := r.ownedBy(ctx, account, jobID); err != nil {
		return err
	}
	end, err := r.cfg.Store.EndDirectSnooze(ctx, jobID, snooze.LocalEndHandedOff, nil, r.cfg.Now())
	if err != nil {
		return err
	}
	if end.Ended {
		r.reportEnd(ctx, end)
	}
	return nil
}

// ReturnSnoozeNow brings a snooze back now with its reminder (a switch that couldn't hand it over, or a Node job
// already due at a pull-back): its return is recorded and JobDue alerts. With no local job, the payload alone does.
func (r *Runner) ReturnSnoozeNow(ctx context.Context, account string, s LocalSnooze) error {
	if err := r.ownedBy(ctx, account, s.JobID); err != nil {
		return err
	}
	fallback := &sqlite.Job{ID: s.JobID, Kind: s.Kind, AccountID: account, DueAt: s.DueAt, Payload: s.Payload}
	if !sqlite.IsDirectSnoozeKind(fallback.Kind) {
		fallback.Kind = sqlite.JobKindDirectSnooze
	}
	end, err := r.cfg.Store.EndDirectSnooze(ctx, s.JobID, snooze.LocalEndReturnedNow, fallback, r.cfg.Now())
	if err != nil {
		return err
	}
	if end.Ended {
		r.reportEnd(ctx, end)
	}
	return nil
}

// AdoptSnooze makes a local job of a Node's snooze_return job (a pull-back before a Node→Direct switch),
// idempotent by its ID. Its time isn't checked (one already due runs at once), and its mail may not be stored yet:
// the pass binds it once it arrives.
func (r *Runner) AdoptSnooze(ctx context.Context, account string, s LocalSnooze) error {
	if !sqlite.IsDirectSnoozeKind(s.Kind) || s.JobID == "" || account == "" {
		return ErrInvalidJob
	}
	if _, err := snooze.DecodeReturnPayload(s.Payload); err != nil {
		return ErrInvalidJob
	}
	job := sqlite.Job{ID: s.JobID, Kind: s.Kind, AccountID: account, DueAt: s.DueAt, Payload: s.Payload}
	_, created, seq, err := r.cfg.Store.ScheduleDirectSnooze(ctx, job, nil, true, r.cfg.Now())
	if err != nil {
		return err
	}
	r.changed(account, seq)
	if created && r.cfg.Nudge != nil {
		r.cfg.Nudge()
	}
	return nil
}

// ErrNotTheAccounts is a switch's request for a job of another account.
var ErrNotTheAccounts = errors.New("jobs: the job is another account's")

func (r *Runner) ownedBy(ctx context.Context, account, jobID string) error {
	job, found, err := r.cfg.Store.LoadJob(ctx, jobID)
	if err != nil || !found {
		return err
	}
	if job.AccountID != account {
		return ErrNotTheAccounts
	}
	return nil
}
