package scheduledmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	policy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

const (
	unsettableReminder   = "That reminder can't be set."
	unchangeableReminder = policy.UnchangeableReminder
)

// followUpPayload is the client-signed follow_up payload. Due is false from devices; the Node
// sets it on the parked job that lists a due follow-up in Follow-ups.
type followUpPayload struct {
	FollowUpID string   `json:"follow_up_id"`
	DraftID    string   `json:"draft_id"`
	Alerts     bool     `json:"alerts"`
	Sent       bool     `json:"sent"`
	To         []string `json:"to,omitempty"`
	Subject    string   `json:"subject,omitempty"`
	Due        bool     `json:"due"`
}

func decodeFollowUpPayload(raw json.RawMessage) (followUpPayload, error) {
	var payload followUpPayload
	if err := json.Unmarshal(raw, &payload); err != nil || payload.FollowUpID == "" || len(payload.FollowUpID) > 64 || mail.DraftID(payload.DraftID).Validate() != nil {
		return followUpPayload{}, errors.New(unsettableReminder)
	}
	return payload, nil
}

// parkedPayload is the payload of the job a due follow-up is listed under: the device's, due.
func parkedPayload(payload followUpPayload) ([]byte, error) {
	payload.Due = true
	return json.Marshal(payload)
}

// parkedJobID names the job a due follow-up is listed under.
func parkedJobID(followUpID string, dueAt time.Time) string {
	return fmt.Sprintf("%s.due.%d", followUpID, dueAt.Unix())
}

// FollowUpHandler runs follow_up jobs (spec §4.3).
//
// A device can cancel or update only a scheduled job, and a reminder that has come due has
// run. So a due follow-up parks a new scheduled job (parkedJobID, due postgres.ParkedDueAt,
// payload due:true) that never runs: every device lists it in Follow-ups, dismisses it with
// cancel_scheduled_job (OnCancelled) and reminds again with update_scheduled_job (OnUpdated).
type FollowUpHandler struct {
	Drafts    DraftReader
	FollowUps FollowUpStore
	// Holds says whether a scheduled send still holds the follow-up's draft: a reminder whose
	// message has not been sent yet waits for that send instead of ending.
	Holds  ScheduledSendHolds
	Jobs   FeatureJobs
	Tx     TxRunner
	Events EventPublisher
	Now    func() time.Time
}

var (
	_ scheduler.Handler          = (*FollowUpHandler)(nil)
	_ scheduler.ScheduleObserver = (*FollowUpHandler)(nil)
	_ scheduler.FailureObserver  = (*FollowUpHandler)(nil)
)

func (h *FollowUpHandler) Kind() string { return scheduler.KindFollowUp }

func (h *FollowUpHandler) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

// OnScheduled creates the follow-up in the job's own transaction. The draft row outlives its
// send (as a tombstone), so it still names the sender, recipients and subject.
//
// A reminder for a message already sent (sent:true) starts its clock when the message went
// out, not when the reminder reached the Node: the draft's deletion by the send, or its Sent
// copy if that is already ingested (whose thread is attached here too). Otherwise a reply
// in between would be older than the send and never count. A reminder waiting for a
// scheduled send must come due after that send.
func (h *FollowUpHandler) OnScheduled(ctx context.Context, tx pgx.Tx, job scheduler.Job) error {
	account, logical, payload, err := parseFollowUpJob(job)
	if err != nil || payload.Due {
		return errors.New(unsettableReminder)
	}
	if reason := policy.ScheduleTimeRefusal(scheduler.KindFollowUp, scheduler.OperationSchedule, job.DueAt, h.now()); reason != "" {
		return errors.New(reason)
	}
	draft, err := h.Drafts.ReadDraft(ctx, account, mail.DraftID(payload.DraftID))
	if errors.Is(err, mail.ErrNotFound) {
		return errors.New("That message can't be found on your Sync Node.")
	}
	if err != nil {
		return scheduler.Retryable(err)
	}
	if draft.LogicalMailbox != logical {
		return errors.New(unsettableReminder)
	}
	rfc := draft.RFCMessageID
	if rfc == "" {
		rfc = "<" + string(draft.ID) + "@plainpost.local>"
	}
	sentCopy, ingested, err := h.FollowUps.IngestedSentCopy(ctx, tx, account, logical, rfc)
	if err != nil {
		return scheduler.Retryable(err)
	}
	var draftSentAt, sentCopyAt *time.Time
	if draft.SyncState == mail.DraftDeletePending || draft.SyncState == mail.DraftDeleted {
		draftSentAt = draft.DeletedAt // the send deleted it
	}
	if ingested {
		sentCopyAt = &sentCopy.ReceivedAt // its Sent copy shows it went out
	}
	sentAt := policy.FollowUpClockStart(payload.Sent, h.now(), draftSentAt, sentCopyAt)
	if sentAt == nil {
		if err := h.checkAfterSend(ctx, account, draft.ID, job.DueAt); err != nil {
			return err
		}
	}
	from := ""
	if len(draft.From) > 0 {
		from = draft.From[0].Mailbox
	}
	if err := h.FollowUps.UpsertFollowUp(ctx, tx, postgres.FollowUp{
		AccountID: account, FollowUpID: payload.FollowUpID, LogicalMailbox: draft.LogicalMailbox,
		DraftID: draft.ID, RFCMessageID: rfc, FromAddress: from, Recipient: recipientLabel(draft.To),
		Subject: draft.Subject, SentAt: sentAt, DueAt: job.DueAt, Alerts: payload.Alerts,
		State: postgres.FollowUpPending, JobID: job.ID,
	}); err != nil {
		return err
	}
	if !ingested {
		return nil
	}
	return h.FollowUps.AttachFollowUpThread(ctx, tx, account, logical, rfc, sentCopy.ThreadID, sentCopy.MessageID, sentCopy.ReceivedAt)
}

// checkAfterSend refuses a reminder that would come due at or before the scheduled send
// holding its draft: it would end before its message went out.
func (h *FollowUpHandler) checkAfterSend(ctx context.Context, account identity.AccountID, draft mail.DraftID, due time.Time) error {
	if h.Holds == nil {
		return nil
	}
	_, sendDue, held, err := h.Holds.ScheduledSendHoldDue(ctx, account, draft)
	if err != nil {
		return scheduler.Retryable(err)
	}
	if reason := policy.ReminderAfterSendRefusal(due, sendDue, held); reason != "" {
		return errors.New(reason)
	}
	return nil
}

// OnUpdated is Remind Again on a parked job (payload due:false), or a time change on a
// pending one: the follow-up is pending again under this job. Only the job standing for the
// follow-up can change it, and only while it is still open.
func (h *FollowUpHandler) OnUpdated(ctx context.Context, tx pgx.Tx, job scheduler.Job) error {
	account, _, payload, err := parseFollowUpJob(job)
	if err != nil {
		return errors.New(unchangeableReminder)
	}
	// The payload and the time first, before anything is read: what isn't read yet is given
	// as passing, so only those two can refuse here.
	facts := policy.FollowUpUpdateFacts{PayloadDue: payload.Due, Due: job.DueAt, Now: h.now(), Standing: true, State: postgres.FollowUpPending, Sent: true}
	if reason := policy.FollowUpUpdateRefusal(facts); reason != "" {
		return errors.New(reason)
	}
	followUp, standing, err := h.standing(ctx, account, job, payload)
	if err != nil {
		return err
	}
	facts.Standing, facts.State, facts.Sent = standing, followUp.State, followUp.SentAt != nil
	if standing && !facts.Sent && h.Holds != nil {
		_, sendDue, held, err := h.Holds.ScheduledSendHoldDue(ctx, account, followUp.DraftID)
		if err != nil {
			return scheduler.Retryable(err)
		}
		facts.SendHeld, facts.SendDue = held, sendDue
	}
	if reason := policy.FollowUpUpdateRefusal(facts); reason != "" {
		return errors.New(reason)
	}
	moved, err := h.FollowUps.TransitionFollowUp(ctx, tx, account, payload.FollowUpID, postgres.FollowUpPending, postgres.FollowUpDue, postgres.FollowUpPending)
	if err != nil {
		return err
	}
	if !moved {
		return errors.New(unchangeableReminder) // answered or dismissed meanwhile
	}
	return h.FollowUps.SetFollowUpJob(ctx, tx, account, payload.FollowUpID, job.ID, job.DueAt, payload.Alerts)
}

// OnCancelled is Dismiss (or opening the thread from Follow-ups). A job that no longer stands
// for the follow-up (one a later schedule replaced) changes nothing.
func (h *FollowUpHandler) OnCancelled(ctx context.Context, tx pgx.Tx, job scheduler.Job) error {
	return h.dismiss(ctx, tx, job)
}

// OnFailed: the reminder's job failed (its retries ran out waiting for a send, or its lease
// expired on the last attempt). The follow-up ends quietly, so none stays open without a job.
func (h *FollowUpHandler) OnFailed(ctx context.Context, tx pgx.Tx, job scheduler.Job, _ string) error {
	return h.dismiss(ctx, tx, job)
}

func (h *FollowUpHandler) dismiss(ctx context.Context, tx pgx.Tx, job scheduler.Job) error {
	account, _, payload, err := parseFollowUpJob(job)
	if err != nil {
		return nil
	}
	followUp, standing, err := h.standing(ctx, account, job, payload)
	if err != nil || !policy.FollowUpChangeable(standing, followUp.State) {
		return err
	}
	_, err = h.FollowUps.TransitionFollowUp(ctx, tx, account, payload.FollowUpID, postgres.FollowUpDismissed, postgres.FollowUpPending, postgres.FollowUpDue)
	return err
}

// followUpSendPoll is how soon a reminder whose message a scheduled send still holds looks again.
const followUpSendPoll = time.Minute

// standing reads the follow-up and reports whether job is the job it currently points at.
func (h *FollowUpHandler) standing(ctx context.Context, account identity.AccountID, job scheduler.Job, payload followUpPayload) (postgres.FollowUp, bool, error) {
	followUp, err := h.FollowUps.FollowUpByID(ctx, account, payload.FollowUpID)
	if errors.Is(err, mail.ErrNotFound) {
		return postgres.FollowUp{}, false, nil
	}
	if err != nil {
		return postgres.FollowUp{}, false, scheduler.Retryable(err)
	}
	return followUp, followUp.JobID == job.ID, nil
}

// Run: still no reply at the due time. The follow-up becomes due, a parked job lists it in
// Follow-ups on every device, and with Alert Me a push says so. A re-run finds it due, not
// pending, and does nothing; the push's event ID makes it once-only anyway.
func (h *FollowUpHandler) Run(ctx context.Context, job scheduler.Job, _ scheduler.Outcome) error {
	account, _, payload, err := parseFollowUpJob(job)
	if err != nil {
		return err
	}
	followUp, err := h.FollowUps.FollowUpByID(ctx, account, payload.FollowUpID)
	if errors.Is(err, mail.ErrNotFound) {
		return nil
	}
	if err != nil {
		return scheduler.Retryable(err)
	}
	facts := runFacts(followUp, job)
	if policy.DecideFollowUpRun(facts) == policy.FollowUpSkip {
		return nil // superseded, answered or dismissed
	}
	if !facts.Sent {
		// Not sent yet. While its scheduled send still holds the draft (retrying, held by a
		// pause, still being filed, or the Node was down past both times), the reminder waits
		// without spending an attempt (NS-7): a send can be deferred for longer than this job's
		// attempts last, and a reminder that ran out of them was dismissed with nothing said.
		// The wait ends with the send: sent, or failed and the hold gone.
		if h.Holds == nil {
			return errors.New("follow-up handler has no scheduled-send holds")
		}
		_, held, err := h.Holds.ScheduledSendHolder(ctx, account, followUp.DraftID)
		if err != nil {
			return scheduler.Retryable(err)
		}
		if facts.HeldBySend = held; policy.DecideFollowUpRun(facts) == policy.FollowUpWait {
			return scheduler.Deferred(errors.New("waiting for its message to be sent"), followUpSendPoll)
		}
		// The send may have finished between the first read and the hold check.
		if followUp, err = h.FollowUps.FollowUpByID(ctx, account, payload.FollowUpID); err != nil {
			return scheduler.Retryable(err)
		}
		if facts = runFacts(followUp, job); policy.DecideFollowUpRun(facts) == policy.FollowUpSkip {
			return nil
		}
	}
	err = h.Tx.Transact(ctx, func(tx pgx.Tx) error {
		facts := facts
		if facts.Sent {
			// A reply the ingest hook could not record (it came before the reminder existed,
			// or the hook failed) is still in the projection: then there is nothing to remind of.
			answered, err := h.FollowUps.FollowUpAnsweredInProjection(ctx, tx, followUp)
			if err != nil {
				return err
			}
			facts.Answered = answered
		}
		switch policy.DecideFollowUpRun(facts) {
		case policy.FollowUpDismiss:
			// Never sent (its scheduled send failed or was cancelled): end quietly.
			_, err := h.FollowUps.TransitionFollowUp(ctx, tx, account, followUp.FollowUpID, postgres.FollowUpDismissed, postgres.FollowUpPending)
			return err
		case policy.FollowUpSatisfy:
			_, err := h.FollowUps.TransitionFollowUp(ctx, tx, account, followUp.FollowUpID, postgres.FollowUpSatisfied, postgres.FollowUpPending)
			return err
		case policy.FollowUpComeDue:
		default:
			return nil
		}
		moved, err := h.FollowUps.TransitionFollowUp(ctx, tx, account, followUp.FollowUpID, postgres.FollowUpDue, postgres.FollowUpPending)
		if err != nil || !moved {
			return err
		}
		parked := parkedJobID(followUp.FollowUpID, job.DueAt)
		raw, err := parkedPayload(payload)
		if err != nil {
			return err
		}
		if err := h.Jobs.ParkScheduledJobInTx(ctx, tx, account, job.ID, parked, raw); err != nil {
			return err
		}
		if err := h.FollowUps.SetFollowUpJob(ctx, tx, account, followUp.FollowUpID, parked, job.DueAt, followUp.Alerts); err != nil {
			return err
		}
		if !followUp.Alerts {
			return nil
		}
		thread, message := followUp.ThreadID, followUp.SentMessageID
		if thread == "" || message == "" {
			thread, message = "draft:"+string(followUp.DraftID), "draft:"+string(followUp.DraftID)
		}
		return h.Events.PublishEvent(ctx, tx, job.AccountID, notification.Event{
			ID: scheduler.KindFollowUp + ":" + job.ID, Kind: protocolnotification.KindFollowUpDue,
			MailboxID: job.MailboxID, ThreadID: thread, MessageID: message,
			Sender: followUp.Recipient, Subject: subjectLine(followUp.Subject),
			Preview: policy.FollowUpDuePreview(followUp.Recipient),
		})
	})
	if err != nil {
		return scheduler.Retryable(err)
	}
	return nil
}

// runFacts is what a run knows from the follow-up itself; the hold and the projection are read after.
func runFacts(followUp postgres.FollowUp, job scheduler.Job) policy.FollowUpRunFacts {
	return policy.FollowUpRunFacts{Standing: followUp.JobID == job.ID, State: followUp.State, Sent: followUp.SentAt != nil}
}

func parseFollowUpJob(job scheduler.Job) (identity.AccountID, identity.LogicalMailboxID, followUpPayload, error) {
	account, err := identity.ParseAccountID(job.AccountID)
	if err != nil {
		return identity.AccountID{}, identity.LogicalMailboxID{}, followUpPayload{}, errors.New(unsettableReminder)
	}
	logical, err := identity.ParseLogicalMailboxID(job.MailboxID)
	if err != nil {
		return identity.AccountID{}, identity.LogicalMailboxID{}, followUpPayload{}, errors.New(unsettableReminder)
	}
	payload, err := decodeFollowUpPayload(job.Payload)
	return account, logical, payload, err
}
