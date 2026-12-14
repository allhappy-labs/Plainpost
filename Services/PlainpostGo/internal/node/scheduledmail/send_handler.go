package scheduledmail

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	policy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

const (
	// maxBeginAttempts bounds how often one run re-reads a draft that changed between its
	// read and BeginScheduledSend (a save landing at that moment) before retrying later.
	maxBeginAttempts = 3
	// recordTimeout bounds the journal and push writes made after the provider answered.
	// They run detached from the run's context, so a shutdown can't drop a known outcome.
	recordTimeout = 5 * time.Second
	// abortAttempts and abortPause: handing a draft back after a send that provably never
	// started is retried in place before giving up, because a row left "sending" is later
	// reported as possibly sent.
	abortAttempts = 3
	abortPause    = 200 * time.Millisecond
	// filingPoll and maxFilingDeferral: a draft the Node is still filing in Drafts (a large
	// save's APPEND takes minutes; an Undo Send is scheduled right after its save) is looked
	// at again every filingPoll without spending an attempt, for up to maxFilingDeferral
	// past the send's time (the core's policy.SavingWaitDefers decides); after that the
	// ordinary retries with backoff take over and, spent, fail it as still being saved.
	filingPoll        = 10 * time.Second
	maxFilingDeferral = policy.MaxFilingDeferral
)

var uncertainOutcome = provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}

// sendPayload is the client-signed scheduled_send payload. To and Subject are display data
// for the Scheduled mailbox (and a failure push when the draft is already gone). UndoSend
// marks an ordinary Send handed to the Node for its 5-second Undo window, so it goes out
// even if the app closes: it is sent like any scheduled send, but its on-time "sent" push is
// left out.
type sendPayload struct {
	DraftID  string   `json:"draft_id"`
	To       []string `json:"to"`
	Subject  string   `json:"subject"`
	UndoSend bool     `json:"undo_send,omitempty"`
	// DraftDigest pins the content the scheduling device saved: the SHA-256 of its save's
	// RFC 5322 bytes (base64url, unpadded). Another device's later save changes the
	// content, which was never approved here, so the job refuses to send it. The Node's
	// own revision moves (filing, removing a replaced Drafts copy, a handed-back send, a
	// restart's recovery) leave the content alone and never count. Empty: no pin.
	DraftDigest string `json:"draft_digest,omitempty"`
	// DraftRevision is the revision the device's save leaves the draft at once filed (its
	// expected revision + 2). With DraftDigest it tells a save still on its way (the draft
	// is below the save's first revision) from another device's: the former is waited for.
	DraftRevision string `json:"draft_revision,omitempty"`
}

// pinnedRevision is the payload's revision; ok is false without one.
func (payload sendPayload) pinnedRevision() (uint64, bool) {
	if payload.DraftRevision == "" {
		return 0, false
	}
	revision, err := strconv.ParseUint(payload.DraftRevision, 10, 64)
	return revision, err == nil && strconv.FormatUint(revision, 10) == payload.DraftRevision
}

// pinnedDigest is the payload's content pin; ok is false without one.
func (payload sendPayload) pinnedDigest() ([sha256.Size]byte, bool) {
	var digest [sha256.Size]byte
	if payload.DraftDigest == "" {
		return digest, false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(payload.DraftDigest)
	if err != nil || len(decoded) != sha256.Size || base64.RawURLEncoding.EncodeToString(decoded) != payload.DraftDigest {
		return digest, false
	}
	copy(digest[:], decoded)
	return digest, true
}

func decodeSendPayload(raw json.RawMessage) (sendPayload, error) {
	var payload sendPayload
	if err := json.Unmarshal(raw, &payload); err != nil || mail.DraftID(payload.DraftID).Validate() != nil {
		return sendPayload{}, errors.New(unschedulableReason)
	}
	if _, pinned := payload.pinnedRevision(); payload.DraftRevision != "" && !pinned {
		return sendPayload{}, errors.New(unschedulableReason)
	}
	if _, pinned := payload.pinnedDigest(); payload.DraftDigest != "" && !pinned {
		return sendPayload{}, errors.New(unschedulableReason)
	}
	return payload, nil
}

type pinState int

const (
	pinHolds pinState = iota
	// pinAwaitingSave: the content differs, and the draft is still below the first
	// revision of the device's save (recorded on the Node, not on the row yet).
	pinAwaitingSave
	pinChanged
)

// pin compares the draft with the content the scheduling device saved. Without a content
// pin there is nothing to compare: the job sends the latest revision.
func (payload sendPayload) pin(draft mail.Draft) pinState {
	digest, pinned := payload.pinnedDigest()
	if !pinned || mail.Digest(draft.RFC5322) == digest {
		return pinHolds
	}
	if filed, ok := payload.pinnedRevision(); ok && filed >= 2 && draft.Revision < filed-1 {
		return pinAwaitingSave
	}
	return pinChanged
}

type draftReadiness int

const (
	draftReady draftReadiness = iota
	draftSaving
	draftGone
)

// readiness says whether a held draft can be sent now. A save in flight is retried; a draft
// deleted, or already sent another way, ends the job quietly.
func readiness(draft mail.Draft) draftReadiness {
	if draft.DeletedAt != nil {
		return draftGone
	}
	switch draft.SyncState {
	case mail.DraftAppended:
		if draft.ProviderRef == nil {
			return draftSaving
		}
		return draftReady
	case mail.DraftLocal, mail.DraftAppendPending, mail.DraftReconciling:
		return draftSaving
	case mail.DraftDeletePending:
		if draft.PreviousProviderRef != nil {
			return draftSaving // a replacement save is removing the old Drafts copy
		}
		return draftGone
	default: // send_pending, send_uncertain, deleted
		return draftGone
	}
}

// filing says the Node itself is finishing a save of this draft: its bytes are committed
// and the provider's Drafts copy is being filed (append_pending, or a save being
// reconciled after a restart), or a replacement's old copy is being removed. It ends on its
// own, so the send waits for it rather than spending attempts. A local draft (a save that
// never reached Drafts) does not; it keeps the ordinary retries.
func filing(draft mail.Draft) bool {
	switch draft.SyncState {
	case mail.DraftAppendPending, mail.DraftReconciling:
		return true
	case mail.DraftDeletePending:
		return draft.PreviousProviderRef != nil
	default:
		return false
	}
}

func sendable(draft mail.Draft) bool {
	return len(draft.From) == 1 && draft.From[0].Mailbox != "" && len(draft.To)+len(draft.CC) > 0
}

// submitOperation is the submission applyDraftSend builds
// (internal/node/mutation/service.go), from the draft's exact stored bytes. The provider
// appends the Sent copy itself.
func submitOperation(jobID string, draft mail.Draft) provider.Operation {
	recipients := make([]string, 0, len(draft.To)+len(draft.CC))
	for _, address := range append(append([]mail.Address(nil), draft.To...), draft.CC...) {
		recipients = append(recipients, address.Mailbox)
	}
	bcc := make([]string, 0, len(draft.BCC))
	for _, address := range draft.BCC {
		bcc = append(bcc, address.Mailbox)
	}
	return provider.Operation{ID: scheduler.KindScheduledSend + ":" + jobID, Kind: provider.OperationSubmit, Submit: &provider.SubmitOperation{
		EnvelopeFrom: draft.From[0].Mailbox, Recipients: recipients, BCC: bcc,
		Message: append([]byte(nil), draft.RFC5322...), MessageID: draft.RFCMessageID,
	}}
}

// heldSendPoll is how soon a job a pause stopped at Begin is due again; the
// tenant's gate keeps it unclaimed for as long as the pause lasts.
const heldSendPoll = 30 * time.Second

// ScheduledSendHandler runs scheduled_send jobs (spec §4.2).
//
// A message is sent at most once: the journal row (node_scheduled_sends) is written with the
// draft's move to send_pending before the submit, and any later run that finds it still
// "sending" settles it as possibly sent instead of submitting again. Every outcome pushes:
// sent and late from Run, failed (with the reason) from OnFailed.
type ScheduledSendHandler struct {
	Drafts    DraftReader
	Sends     ScheduledSendStore
	Runner    ActionRunner
	Cleanup   mutation.DraftCleanup
	Holds     ScheduledSendHolds
	FollowUps FollowUpStore
	Jobs      FeatureJobs
	Tx        TxRunner
	Events    EventPublisher
	Now       func() time.Time
	// RecipientLimit caps To, CC and BCC of one message, read at each send;
	// nil or zero is off.
	RecipientLimit limit.Cap
}

var (
	_ scheduler.Handler          = (*ScheduledSendHandler)(nil)
	_ scheduler.ScheduleObserver = (*ScheduledSendHandler)(nil)
	_ scheduler.FailureObserver  = (*ScheduledSendHandler)(nil)
	_ EventPublisher             = notification.EventPublisher{}
)

func (h *ScheduledSendHandler) Kind() string { return scheduler.KindScheduledSend }

// scheduledSendRunLimit bounds one run (scheduler.RunLimiter) for the largest draft: the
// mailbox lane may first be held by a large draft being filed in Drafts (one append lease),
// then the submission runs under the provider's size-scaled windows, its Sent copy
// included (one submit lease), and a minute covers the draft reads and journal writes.
// The scheduler's 60-second default would cut a large submission mid-DATA, and a cut
// submission is reported as possibly sent. The wire windows, not this, bound a small one.
var scheduledSendRunLimit = mail.ProviderCallLeaseFor(provider.OperationAppend, provider.MaxMessageBytes) + mail.MaxProviderCallLease + time.Minute

var _ scheduler.RunLimiter = (*ScheduledSendHandler)(nil)

func (h *ScheduledSendHandler) RunLimit() time.Duration { return scheduledSendRunLimit }

func (h *ScheduledSendHandler) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

// OnScheduled refuses a schedule the Node can't honor; the device sees "rejected" and has
// already checked the time and recipients itself.
func (h *ScheduledSendHandler) OnScheduled(ctx context.Context, tx pgx.Tx, job scheduler.Job) error {
	if reason := policy.ScheduleTimeRefusal(scheduler.KindScheduledSend, scheduler.OperationSchedule, job.DueAt, h.now()); reason != "" {
		return errors.New(reason)
	}
	return h.checkHold(ctx, tx, job)
}

// OnUpdated re-checks the draft a changed payload names. The time is not re-checked against
// the clock: a job waiting to retry is already past due, and an update must not be refused
// for that.
func (h *ScheduledSendHandler) OnUpdated(ctx context.Context, tx pgx.Tx, job scheduler.Job) error {
	return h.checkHold(ctx, tx, job)
}

// beforeReminderReason refuses a send time at or after a reminder waiting for that send (the
// core's policy.SendBeforeReminderRefusal).
const beforeReminderReason = policy.BeforeReminderReason

func (h *ScheduledSendHandler) checkHold(ctx context.Context, tx pgx.Tx, job scheduler.Job) error {
	account, logical, payload, err := parseSendJob(job)
	if err != nil {
		return err
	}
	draft, err := h.Drafts.ReadDraft(ctx, account, mail.DraftID(payload.DraftID))
	if errors.Is(err, mail.ErrNotFound) {
		return errors.New("Save the message to your Sync Node first.")
	}
	if err != nil {
		return scheduler.Retryable(err)
	}
	if draft.LogicalMailbox != logical || readiness(draft) == draftGone || !sendable(draft) {
		return errors.New(unschedulableReason)
	}
	if payload.pin(draft) == pinChanged {
		// Another device saved it after this device's save: not the content approved here.
		// A save of this device's still on its way is checked again when the job runs.
		return errors.New(changedReason)
	}
	if holder, held, err := h.Holds.ScheduledSendHolder(ctx, account, draft.ID); err != nil {
		return scheduler.Retryable(err)
	} else if held && holder != job.ID {
		return errors.New("This message is already scheduled.")
	}
	if due, waiting, err := h.FollowUps.EarliestUnsentFollowUpDue(ctx, tx, account, draft.ID); err != nil {
		return scheduler.Retryable(err)
	} else if reason := policy.SendBeforeReminderRefusal(job.DueAt, due, waiting); reason != "" {
		return errors.New(reason)
	}
	return nil
}

// OnCancelled: a cancelled scheduled send never starts its follow-up clock, so its pending
// reminders are cancelled too. The draft stays in Drafts.
func (h *ScheduledSendHandler) OnCancelled(ctx context.Context, tx pgx.Tx, job scheduler.Job) error {
	account, _, payload, err := parseSendJob(job)
	if err != nil {
		return nil
	}
	return h.cancelFollowUps(ctx, tx, account, mail.DraftID(payload.DraftID))
}

// OnFailed pushes the outcome (D9). The platform calls it in the transaction that marks the
// job failed: after a permanent error from Run, the sixth retryable one, or a lease that
// expired on the last attempt (the Node stopped mid-run). The journal, not the reason text,
// decides what is said, so the push is never a false "Not sent":
//   - a message the journal records as sent pushes as sent;
//   - one stopped mid-submit is settled as possibly sent and says so;
//   - a draft deleted or sent another way in the meantime pushes nothing.
func (h *ScheduledSendHandler) OnFailed(ctx context.Context, tx pgx.Tx, job scheduler.Job, reason string) error {
	account, logical, payload, err := parseSendJob(job)
	if err != nil {
		return nil
	}
	draftID := mail.DraftID(payload.DraftID)
	record, err := h.Sends.ScheduledSendRecordByJob(ctx, account, job.ID)
	if err == nil && record.State == postgres.ScheduledSendSending {
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
		finishErr := h.Sends.FinishScheduledSend(persist, account, job.ID, uncertainOutcome, uncertainReason, h.now())
		cancel()
		if finishErr == nil {
			record, err = h.Sends.ScheduledSendRecordByJob(ctx, account, job.ID)
		}
	}
	switch {
	case err != nil && !errors.Is(err, mail.ErrNotFound):
		// Without the journal the push could be wrong; failing here keeps the job for another try.
		return err
	case err == nil && record.State == postgres.ScheduledSendSent:
		// A failure here rolls the fail back, so the job is failed (and this push made) again.
		if err := h.FollowUps.MarkFollowUpsSent(ctx, account, logical, draftID, h.now()); err != nil {
			return err
		}
		draft := h.displayDraft(ctx, account, payload)
		kind, late := sentKind(job, record)
		if !pushes(payload, kind) {
			return nil
		}
		return h.Events.PublishEvent(ctx, tx, job.AccountID, h.event(job, draft, kind, sentPreview(draft.To, late)))
	case err == nil && (record.State == postgres.ScheduledSendSending || record.State == postgres.ScheduledSendUncertain):
		reason = uncertainReason
	case err == nil && record.Reason != "":
		reason = userReason(record.Reason) // the refusal the journal kept
	case err == nil:
		reason = userReason(reason)
	default: // never begun
		if draft, readErr := h.Drafts.ReadDraft(ctx, account, draftID); readErr == nil && readiness(draft) == draftGone {
			return h.cancelFollowUps(ctx, tx, account, draftID)
		}
		reason = userReason(reason)
	}
	// Definitely not sent: the reminders waiting for this send end with it, in the failing
	// transaction, so a later schedule of the returned draft is not held to their times. A
	// send that may have gone keeps them: its Sent copy, if it appears, starts their clock.
	if reason != uncertainReason {
		if err := h.cancelFollowUps(ctx, tx, account, draftID); err != nil {
			return err
		}
	}
	draft := h.displayDraft(ctx, account, payload)
	return h.Events.PublishEvent(ctx, tx, job.AccountID, h.event(job, draft, protocolnotification.KindScheduledSendFailed, failurePreview(reason)))
}

// pushes says whether a sent message's push goes out. An Undo Send job's on-time "sent" does
// not: the person just tapped Send, and the app shows it. Its late send still pushes, as does
// any failure (OnFailed).
func pushes(payload sendPayload, kind protocolnotification.Kind) bool {
	return policy.SentPushes(payload.UndoSend, kind != protocolnotification.KindScheduledSendSent)
}

// sentKind is a sent message's push kind and lateness, from when the journal says the send
// began, not from when this run was claimed: a re-run long after an on-time send is not late.
func sentKind(job scheduler.Job, record postgres.ScheduledSendRecord) (protocolnotification.Kind, time.Duration) {
	if late, by := policy.SentLateness(job.DueAt, record.BeganAt); late {
		return protocolnotification.KindScheduledSendLate, by
	}
	return protocolnotification.KindScheduledSendSent, 0
}

// displayDraft is the draft a push describes; when it is gone, the payload's display data.
func (h *ScheduledSendHandler) displayDraft(ctx context.Context, account identity.AccountID, payload sendPayload) mail.Draft {
	if draft, err := h.Drafts.ReadDraft(ctx, account, mail.DraftID(payload.DraftID)); err == nil {
		return draft
	}
	return mail.Draft{ID: mail.DraftID(payload.DraftID), Subject: payload.Subject, To: payloadRecipients(payload.To)}
}

// cancelFollowUps ends the reminders waiting for this draft's scheduled send: dismissed, with
// their jobs cancelled, in tx.
func (h *ScheduledSendHandler) cancelFollowUps(ctx context.Context, tx pgx.Tx, account identity.AccountID, draft mail.DraftID) error {
	_, err := h.FollowUps.DismissFollowUpsOfDraft(ctx, tx, account, draft)
	return err
}

// Run sends the draft's latest revision once. Success and lateness push here (D8);
// failures push from OnFailed. A permanent error's text is the user-facing reason. Lateness
// comes from the journal's begin time, so the scheduler's Outcome is not needed.
func (h *ScheduledSendHandler) Run(ctx context.Context, job scheduler.Job, _ scheduler.Outcome) error {
	account, logical, payload, err := parseSendJob(job)
	if err != nil {
		return errors.New(unschedulableReason)
	}
	draftID := mail.DraftID(payload.DraftID)
	for attempt := 0; attempt < maxBeginAttempts; attempt++ {
		if settled, err := h.settleRecorded(ctx, job, account, logical, payload); settled {
			return err
		}
		draft, err := h.Drafts.ReadDraft(ctx, account, draftID)
		if errors.Is(err, mail.ErrNotFound) {
			return h.abandon(ctx, account, draftID)
		}
		if err != nil {
			return scheduler.Retryable(err)
		}
		if draft.LogicalMailbox != logical {
			return errors.New(unschedulableReason)
		}
		switch readiness(draft) {
		case draftGone:
			return h.abandon(ctx, account, draftID)
		case draftSaving:
			if filing(draft) && policy.SavingWaitDefers(job.DueAt, h.now()) {
				return scheduler.Deferred(errors.New(savingReason), filingPoll)
			}
			return scheduler.Retryable(errors.New(savingReason))
		}
		if !sendable(draft) {
			return errors.New(noRecipientsReason)
		}
		if reason := policy.RecipientLimitRefusal(h.RecipientLimit.At(ctx), len(draft.To), len(draft.CC), len(draft.BCC)); reason != "" {
			return errors.New(reason)
		}
		switch payload.pin(draft) {
		case pinChanged:
			return errors.New(changedReason)
		case pinAwaitingSave:
			// The device's save is recorded and the Node runs it: wait for it like a filing.
			if policy.SavingWaitDefers(job.DueAt, h.now()) {
				return scheduler.Deferred(errors.New(savingReason), filingPoll)
			}
			return scheduler.Retryable(errors.New(savingReason))
		}
		sending, err := h.Sends.BeginScheduledSend(ctx, account, job.ID, draft, h.now())
		if errors.Is(err, postgres.ErrScheduledSendHeld) {
			// Paused since the claim: hand the job back. The gate holds it, and the
			// resume fails it. If the resume already has, this finds no lease.
			return scheduler.Deferred(errors.New(genericReason), heldSendPoll)
		}
		if errors.Is(err, mail.ErrConflict) {
			// A save, a send from a device or another run of this job got there first.
			// Look again: the journal and the draft say which.
			continue
		}
		if err != nil {
			return scheduler.Retryable(err)
		}
		return h.submit(ctx, job, account, logical, sending)
	}
	return scheduler.Retryable(errors.New(savingReason))
}

// settleRecorded handles a job whose journal row already exists: an earlier run began it.
// It never submits. settled is false only when there is no row.
func (h *ScheduledSendHandler) settleRecorded(ctx context.Context, job scheduler.Job, account identity.AccountID, logical identity.LogicalMailboxID, payload sendPayload) (bool, error) {
	for pass := 0; pass < 2; pass++ {
		record, err := h.Sends.ScheduledSendRecordByJob(ctx, account, job.ID)
		switch {
		case errors.Is(err, mail.ErrNotFound):
			return false, nil
		case err != nil:
			return true, scheduler.Retryable(err)
		case record.State == postgres.ScheduledSendSending && pass == 0:
			// An earlier attempt stopped before learning the outcome: never resend.
			persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
			err := h.Sends.FinishScheduledSend(persist, account, job.ID, uncertainOutcome, uncertainReason, h.now())
			cancel()
			if err != nil {
				return true, scheduler.Retryable(err)
			}
			continue // re-read: another run may have settled it first
		case record.State == postgres.ScheduledSendSent:
			return true, h.settleSent(ctx, job, account, logical, h.displayDraft(ctx, account, payload), record)
		case record.State == postgres.ScheduledSendSending, record.State == postgres.ScheduledSendUncertain:
			return true, errors.New(uncertainReason)
		case record.Reason != "":
			return true, errors.New(userReason(record.Reason)) // the refusal the journal kept
		default:
			return true, errors.New(genericReason)
		}
	}
	return true, errors.New(uncertainReason)
}

// submit runs the submission begun for sending and settles the journal from the result.
func (h *ScheduledSendHandler) submit(ctx context.Context, job scheduler.Job, account identity.AccountID, logical identity.LogicalMailboxID, sending mail.Draft) error {
	result, runErr := h.Runner.Run(ctx, account, sending.LogicalMailbox, submitOperation(job.ID, sending))
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	failure := ""
	var providerError *provider.ProviderError
	switch {
	case runErr == nil && acceptedSubmission(result):
	case runErr == nil && refusedSubmission(result):
		failure = outcomeReason(result)
	case runErr == nil:
		result = uncertainOutcome // an answer that proves nothing
	case errors.Is(runErr, ingest.ErrMailboxUnavailable),
		ctx.Err() == nil && errors.As(runErr, &providerError) && providerError.Retry == provider.RetrySafe:
		// Nothing reached the provider (the lane reports ErrMailboxUnavailable exactly when
		// the work never started): hand the draft back and try again later.
		if err := h.abort(ctx, account, job.ID); err != nil {
			return scheduler.Retryable(err) // the row stays "sending": the next run reports it as possibly sent
		}
		return scheduler.Retryable(errors.New(unreachableReason))
	case ctx.Err() == nil && errors.As(runErr, &providerError) && providerError.Retry == provider.RetryNever:
		result = provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeProviderRejected, SentCopy: provider.SentCopyNotApplicable}
		failure = errorReason(runErr)
	default:
		result = uncertainOutcome // the submit started and may have reached the provider
	}
	reason := failure
	if result.State == provider.OutcomeDeliveryUncertain {
		reason = uncertainReason
	}
	if err := h.Sends.FinishScheduledSend(persist, account, job.ID, result, reason, h.now()); err != nil {
		// The row stays "sending": the next run reports it as possibly sent, never resends.
		return scheduler.Retryable(err)
	}
	// Act on what the journal now says, not on result: if another run settled the row first,
	// FinishScheduledSend changed nothing.
	record, err := h.Sends.ScheduledSendRecordByJob(persist, account, job.ID)
	if err != nil {
		return scheduler.Retryable(err)
	}
	switch record.State {
	case postgres.ScheduledSendSent:
		return h.settleSent(ctx, job, account, logical, sending, record)
	case postgres.ScheduledSendFailed:
		if record.Reason != "" {
			return errors.New(userReason(record.Reason))
		}
		return errors.New(genericReason)
	case postgres.ScheduledSendUncertain:
		return errors.New(uncertainReason)
	default:
		return scheduler.Retryable(errors.New(uncertainReason))
	}
}

func acceptedSubmission(result provider.OperationOutcome) bool {
	return result.ValidateForOperation(provider.OperationSubmit) == nil && result.State == provider.OutcomeApplied && result.Code == provider.CodeAccepted
}

// abort hands the draft back after a send that never started, retrying briefly in place.
func (h *ScheduledSendHandler) abort(ctx context.Context, account identity.AccountID, jobID string) error {
	var err error
	for attempt := 0; attempt < abortAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(abortPause)
		}
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
		err = h.Sends.AbortScheduledSend(persist, account, jobID, h.now())
		cancel()
		if err == nil {
			return nil
		}
	}
	return err
}

func refusedSubmission(result provider.OperationOutcome) bool {
	return result.ValidateForOperation(provider.OperationSubmit) == nil && (result.State == provider.OutcomeRejected || result.State == provider.OutcomeConflicted)
}

// settleSent finishes a sent message: the push (sent, or late), the follow-up clock, and the
// Drafts copy's cleanup. Each step is idempotent, so a re-run after any failure repeats them
// safely; the push's event ID makes a second publish a no-op.
func (h *ScheduledSendHandler) settleSent(ctx context.Context, job scheduler.Job, account identity.AccountID, logical identity.LogicalMailboxID, draft mail.Draft, record postgres.ScheduledSendRecord) error {
	kind, late := sentKind(job, record)
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	if payload, err := decodeSendPayload(job.Payload); err != nil || pushes(payload, kind) {
		if err := h.Tx.Transact(persist, func(tx pgx.Tx) error {
			return h.Events.PublishEvent(persist, tx, job.AccountID, h.event(job, draft, kind, sentPreview(draft.To, late)))
		}); err != nil {
			return scheduler.Retryable(err)
		}
	}
	if err := h.FollowUps.MarkFollowUpsSent(persist, account, logical, draft.ID, h.now()); err != nil {
		return scheduler.Retryable(err)
	}
	// The Drafts copy goes the way a signed send's does (the generic draft lifecycle needs no
	// receipt); startup recovery finishes it if this can't now.
	if h.Cleanup != nil && ctx.Err() == nil {
		_ = h.Cleanup.EnsureDraftCleanup(ctx, account, draft.ID, mutation.DraftCleanupAppliedTerminal)
	}
	return nil
}

// abandon ends the job without sending or pushing: the draft was deleted, or already sent
// another way. Its pending follow-ups go too.
func (h *ScheduledSendHandler) abandon(ctx context.Context, account identity.AccountID, draft mail.DraftID) error {
	if err := h.Tx.Transact(ctx, func(tx pgx.Tx) error {
		return h.cancelFollowUps(ctx, tx, account, draft)
	}); err != nil {
		return scheduler.Retryable(err)
	}
	return nil
}

// event is a scheduled-send push. A draft has no thread or message yet, so the IDs name the
// draft (the source thread for a reply); they only need to be non-empty and stable. One ID
// per job: a job's sent/late push and its failure push are never both true.
func (h *ScheduledSendHandler) event(job scheduler.Job, draft mail.Draft, kind protocolnotification.Kind, preview string) notification.Event {
	thread := draft.SourceThreadID
	if thread == "" {
		thread = "draft:" + string(draft.ID)
	}
	return notification.Event{
		ID: scheduler.KindScheduledSend + ":" + job.ID, Kind: kind, MailboxID: job.MailboxID,
		ThreadID: thread, MessageID: "draft:" + string(draft.ID),
		Sender: recipientLabel(draft.To), Subject: subjectLine(draft.Subject), Preview: preview,
	}
}

func parseSendJob(job scheduler.Job) (identity.AccountID, identity.LogicalMailboxID, sendPayload, error) {
	account, err := identity.ParseAccountID(job.AccountID)
	if err != nil {
		return identity.AccountID{}, identity.LogicalMailboxID{}, sendPayload{}, errors.New(unschedulableReason)
	}
	logical, err := identity.ParseLogicalMailboxID(job.MailboxID)
	if err != nil {
		return identity.AccountID{}, identity.LogicalMailboxID{}, sendPayload{}, errors.New(unschedulableReason)
	}
	payload, err := decodeSendPayload(job.Payload)
	return account, logical, payload, err
}
