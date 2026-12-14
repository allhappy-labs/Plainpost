package snooze

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	policy "github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

const (
	actionSource = "snooze"
	// partialReturnReason is the job's failure reason, shown on every device, when some mail
	// couldn't be moved back, or the return ran out of attempts waiting for its moves. The
	// failure observer then moves what is left back, as it says.
	partialReturnReason = "Some mail took longer to come back. Plainpost is moving it back to your Inbox."
	// unsnoozableReason refuses or fails a job the Node can't read as a snooze.
	unsnoozableReason = policy.UnsnoozableReason
	// comingBackReason refuses Change Time once the conversation is on its way back.
	comingBackReason = "This conversation is already coming back to your Inbox."
	returnedPreview  = "Back in your Inbox"
	// rescuedPreview is said while the rescue's moves are only queued.
	rescuedPreview = "Your mail is coming back to your Inbox."

	// maxReturnDeferral bounds how long past its due time a return waits on its own steps
	// by looking again every scheduler tick (scheduler.Deferred); the core's
	// policy.ReturnWaitDefers decides.
	maxReturnDeferral = policy.MaxReturnDeferral

	// fenceTimeout bounds the wait for the provider sync, inside the scheduler's 60 s run.
	fenceTimeout = 40 * time.Second

	// maxRescueFailures is how many failed rescues of one copy in the folder are queued
	// before the Node leaves that copy alone (policy.RescueAllowed decides).
	maxRescueFailures = policy.MaxRescueFailures
)

var (
	errSnoozeMovesRunning = errors.New("snooze: moves into the folder are still running")
	errUnreadRunning      = errors.New("snooze: the unread flag is still being set")
	errReturnMovesRunning = errors.New("snooze: moves back to the Inbox are still running")
	errSnoozeChanged      = errors.New("snooze: the snooze changed while the return ran")
	errNoProviderSync     = errors.New("snooze: no provider sync to learn the folder's contents")
)

func inRef(jobID string) string     { return jobID + ":in" }
func outRef(jobID string) string    { return jobID + ":out" }
func unreadRef(jobID string) string { return jobID + ":unread" }
func rescueRef(jobID string) string { return jobID + ":rescue" }

// returnDelay is every retry of a due snooze. Its text is user copy: when the attempts run
// out, the last retry's text is the failed job's reason every device shows, and the failure
// observer moves the mail back as it says. Internal error text stays in the cause.
type returnDelay struct{ cause error }

func (e *returnDelay) Error() string { return partialReturnReason }
func (e *returnDelay) Unwrap() error { return e.cause }

func retryReturn(cause error) error { return scheduler.Retryable(&returnDelay{cause: cause}) }

// waitReturn is a due return waiting on one of its own steps: within maxReturnDeferral of the
// due time it looks again next tick, spending no attempt and recording only the step's
// internal text (devices show a job's reason only once it failed); after that it retries.
func (h *ReturnHandler) waitReturn(job scheduler.Job, step error) error {
	if policy.ReturnWaitDefers(job.DueAt, h.now()) {
		return scheduler.Deferred(step, scheduler.TickInterval)
	}
	return retryReturn(step)
}

// returnPayload is the client-signed snooze_return payload, as the core reads it
// (policy.DecodeReturnPayload).
type returnPayload = policy.ReturnPayload

var (
	errUnsnoozable = policy.ErrUnsnoozable
	errTimePassed  = policy.ErrTimePassed
)

func parseReturnJob(job scheduler.Job) (identity.AccountID, identity.LogicalMailboxID, returnPayload, error) {
	account, err := identity.ParseAccountID(job.AccountID)
	if err != nil {
		return identity.AccountID{}, identity.LogicalMailboxID{}, returnPayload{}, errUnsnoozable
	}
	logical, err := identity.ParseLogicalMailboxID(job.MailboxID)
	if err != nil {
		return identity.AccountID{}, identity.LogicalMailboxID{}, returnPayload{}, errUnsnoozable
	}
	payload, err := policy.DecodeReturnPayload(job.Payload)
	if err != nil {
		return identity.AccountID{}, identity.LogicalMailboxID{}, returnPayload{}, err
	}
	return account, logical, payload, nil
}

// enqueueSnoozeMoves queues the moves into the Snoozed folder, in the caller's transaction.
// The folder worker (Task 6) uses it for a first snooze once the folder is ready.
func enqueueSnoozeMoves(ctx context.Context, tx pgx.Tx, actions Actions, s postgres.Snooze, folder string) error {
	mailbox := identity.EncodeLogicalMailboxID(s.LogicalMailbox)
	for _, ref := range s.Refs {
		if _, err := actions.Enqueue(ctx, tx, ingest.Action{
			AccountID: s.AccountID.String(), MailboxID: mailbox, MessageID: ref.MessageID, Kind: ingest.ActionMove,
			DestinationPath: folder, Source: actionSource, SourceRef: inRef(s.JobID),
		}); err != nil {
			return err
		}
	}
	return nil
}

// ActionSource is the ingest action source of every snooze move.
const ActionSource = actionSource

// RescueRef is the source ref under which a snooze's rescue queues its moves back to the
// Inbox; IngestActionStatus(account, ActionSource, RescueRef(jobID)) reports their progress.
func RescueRef(jobID string) string { return rescueRef(jobID) }

// JobCanceller cancels a scheduled job in the caller's transaction (the repository's
// CancelScheduledJobInTx).
type JobCanceller interface {
	CancelScheduledJobInTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, jobID string) (bool, error)
}

// EndForErase is a tenant erase's end of snooze s, in tx: its job is cancelled (so no
// worker ever returns it), the snooze becomes cancelled, and its pending moves into the
// folder end. ended is false for a snooze that had already ended (nothing done). It queues
// no move back: the erase then empties the Snoozed folder from the provider's own listing,
// which also finds mail the projection hasn't seen and mail of snoozes that ended earlier.
func EndForErase(ctx context.Context, tx pgx.Tx, store SnoozeStore, jobs JobCanceller, s postgres.Snooze) (bool, error) {
	if jobs == nil {
		return false, errors.New("snooze: erase needs the job store")
	}
	if _, err := jobs.CancelScheduledJobInTx(ctx, tx, s.AccountID, s.JobID); err != nil {
		return false, err
	}
	moved, err := store.SetSnoozeState(ctx, tx, s.AccountID, s.JobID, postgres.SnoozeCancelled, policy.LiveSnoozeStates...)
	if err != nil || !moved {
		return false, err
	}
	if _, err := store.CancelPendingIngestActionsInTx(ctx, tx, s.AccountID, actionSource, inRef(s.JobID)); err != nil {
		return false, err
	}
	return true, nil
}

// EndForPause ends live snooze s, in tx, for a paused tenant (spec §9.5): its job is
// cancelled, the snooze becomes cancelled, its pending moves in end, and a rescue is queued
// for what the projection shows in the folder, on the live action worker. Mail still landing
// is picked up by the folder worker's sweep, which covers every ended snooze. It pushes
// nothing, and a resume restores nothing. ended is false for a snooze already ended.
func EndForPause(ctx context.Context, tx pgx.Tx, store SnoozeStore, jobs JobCanceller, status ActionStatus, actions Actions, s postgres.Snooze, now time.Time) (bool, error) {
	ended, err := EndForErase(ctx, tx, store, jobs, s)
	if err != nil || !ended {
		return false, err
	}
	if _, err := RescueSnoozedMail(ctx, tx, store, status, actions, s, now); err != nil {
		return false, err
	}
	return true, nil
}

// ReturnAllForPause ends every live snooze of the account, each in its own transaction, and
// reports how many it ended. One snooze's trouble does not hold back the others, and the next
// pass finishes it: the errors are joined.
func ReturnAllForPause(ctx context.Context, deps Dependencies, account identity.AccountID, now time.Time) (int, error) {
	if deps.Repository == nil || deps.Actions == nil {
		return 0, errors.New("snooze: a pause return needs the repository and the action queue")
	}
	live, err := deps.Repository.LiveSnoozes(ctx, account)
	if err != nil {
		return 0, err
	}
	returned := 0
	var errs []error
	for _, s := range live {
		var ended bool
		// One snooze's panic is its own failure, as an error is (OPS-2).
		if err := safego.Call(safego.Lifecycle, func() error {
			return deps.Repository.Transact(ctx, func(tx pgx.Tx) error {
				var err error
				ended, err = EndForPause(ctx, tx, deps.Repository, deps.Repository, deps.Repository, deps.Actions, s, now)
				return err
			})
		}); err != nil {
			errs = append(errs, err)
			continue
		}
		if ended {
			returned++
		}
	}
	return returned, errors.Join(errs...)
}

// RescueSnoozedMail queues a move back to the Inbox for every message of the snooze the
// projection shows in the folder, under the <jobID>:rescue ref, and reports how many. It
// leaves alone a copy a move back or an earlier rescue already moved (the projection hasn't
// seen that yet) or is moving now, and a message a live snooze holds (the same conversation snoozed again).
// The projection may not show mail that landed lately; the folder worker's sweep (Task 6)
// calls this again for every ended snooze, through sweepSnooze.
func RescueSnoozedMail(ctx context.Context, tx pgx.Tx, store SnoozeStore, status ActionStatus, actions Actions, s postgres.Snooze, now time.Time) (int, error) {
	rescued, err := queueRescue(ctx, tx, store, status, actions, s, now)
	return len(rescued), err
}

// queueRescue is RescueSnoozedMail, returning the copies it queued back (oldest first,
// under their IDs in the folder). A copy whose earlier rescues failed waits out their spacing
// (policy.RescueAllowed), and after maxRescueFailures it is left in the folder. policy.SelectRescues decides.
func queueRescue(ctx context.Context, tx pgx.Tx, store SnoozeStore, status ActionStatus, actions Actions, s postgres.Snooze, now time.Time) ([]postgres.SnoozeRef, error) {
	if s.FolderPath == "" {
		return nil, nil // nothing was ever moved
	}
	present, err := store.RefsStillInFolder(ctx, s.AccountID, s.LogicalMailbox, s.FolderPath, s.Refs)
	if err != nil || len(present) == 0 {
		return nil, err
	}
	held, err := store.LiveSnoozeRefKeys(ctx, s.AccountID, s.LogicalMailbox, s.JobID)
	if err != nil {
		return nil, err
	}
	facts := policy.RescueFacts{FolderPath: s.FolderPath, Present: present, Gone: map[string]bool{}, Held: held}
	for _, ref := range []string{outRef(s.JobID), rescueRef(s.JobID)} {
		progress, err := readPhase(ctx, status, s.AccountID, ref)
		if err != nil {
			return nil, err
		}
		for id := range progress.landed {
			facts.Gone[id] = true
		}
		for id := range progress.moving {
			facts.Gone[id] = true
		}
		if ref == rescueRef(s.JobID) {
			facts.Failures, facts.LastFailed = progress.failures, progress.lastFailed
		}
	}
	mailbox := identity.EncodeLogicalMailboxID(s.LogicalMailbox)
	queued := policy.SelectRescues(facts, now)
	for _, ref := range queued {
		if _, err := actions.Enqueue(ctx, tx, ingest.Action{AccountID: s.AccountID.String(), MailboxID: mailbox, MessageID: ref.MessageID,
			Kind: ingest.ActionMove, DestinationRole: "inbox", Source: actionSource, SourceRef: rescueRef(s.JobID)}); err != nil {
			return nil, err
		}
	}
	return queued, nil
}

// sweepSnooze is the folder worker's rescue (Task 6) for one ended snooze from
// RecentlyFinishedSnoozes: its mail the projection now shows in the folder goes back to the
// Inbox. It queues nothing while any of the snooze's actions is still pending or running, so
// it never races its own moves, and it reports how many it queued.
func sweepSnooze(ctx context.Context, runner TxRunner, store SnoozeStore, status ActionStatus, actions Actions, s postgres.Snooze, now time.Time) (int, error) {
	return sweepSnoozeThen(ctx, runner, store, status, actions, s, now, nil)
}

// sweepSnoozeThen is sweepSnooze, running queued (when set) in the rescue's transaction once
// it queued something.
func sweepSnoozeThen(ctx context.Context, runner TxRunner, store SnoozeStore, status ActionStatus, actions Actions, s postgres.Snooze, now time.Time, queued func(pgx.Tx) error) (int, error) {
	for _, ref := range []string{inRef(s.JobID), unreadRef(s.JobID), outRef(s.JobID), rescueRef(s.JobID)} {
		progress, err := readPhase(ctx, status, s.AccountID, ref)
		if err != nil {
			return 0, err
		}
		if progress.busy {
			return 0, nil
		}
	}
	var count int
	err := runner.Transact(ctx, func(tx pgx.Tx) error {
		var err error
		count, err = RescueSnoozedMail(ctx, tx, store, status, actions, s, now)
		if err != nil || count == 0 || queued == nil {
			return err
		}
		return queued(tx)
	})
	return count, err
}

// ReturnHandler runs snooze_return jobs (snooze spec §4.2): it moves the conversation into
// the Snoozed folder when the job is scheduled, and back to the Inbox, unread and with a
// push, when it is due.
type ReturnHandler struct {
	Snoozes SnoozeStore
	Folders FolderStore
	Actions Actions
	Status  ActionStatus
	Tx      TxRunner
	Events  EventPublisher
	// Sync is the provider sync fence, used when the projection doesn't yet show every message
	// the moves into the folder put there. Without one such a return retries until the rescue.
	Sync ProviderSync
	// Silencer keeps a blocked sender's conversation silent on return. Without one, nothing
	// is pushed (fails closed).
	Silencer ReturnSilencer
	// Records and NodeDevice write a return's reminder_return.v1 as this Node. Without them, no
	// record is written.
	Records    ReturnRecords
	NodeDevice func(context.Context, identity.AccountID) identity.DeviceID
	Nudge      func() // wakes the folder worker for a first snooze
	Now        func() time.Time
}

var (
	_ scheduler.Handler          = (*ReturnHandler)(nil)
	_ scheduler.ScheduleObserver = (*ReturnHandler)(nil)
	_ scheduler.FailureObserver  = (*ReturnHandler)(nil)
)

func (h *ReturnHandler) Kind() string { return scheduler.KindSnoozeReturn }

func (h *ReturnHandler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// OnScheduled records the snooze and, when the account's Snoozed folder is ready, queues the
// moves in the same transaction as the job (spec §4.2 step 1). A first snooze waits for the
// folder worker.
func (h *ReturnHandler) OnScheduled(ctx context.Context, tx pgx.Tx, job scheduler.Job) error {
	account, logical, payload, err := parseReturnJob(job)
	if err != nil {
		return err
	}
	if !policy.ScheduleAllowed(job.DueAt, h.now()) {
		return errTimePassed
	}
	inbox, err := h.Snoozes.InboxThreadMembers(ctx, account, logical, mail.MessageID(payload.MessageID))
	if errors.Is(err, mail.ErrNotFound) {
		return errors.New("This conversation isn't in your Inbox.")
	}
	if errors.Is(err, postgres.ErrSnoozeTooLong) || errors.Is(err, postgres.ErrSnoozeNoMessageID) {
		return err // a refusal, its text the reason
	}
	if err != nil {
		return scheduler.Retryable(err)
	}
	// One live snooze per conversation (backed by a unique index): until the first snooze's
	// moves land the conversation still shows in the Inbox, so another device could snooze it
	// again under a new job. The same job's retry never gets here: the platform keeps it.
	if live, err := h.Snoozes.ThreadHasLiveSnooze(ctx, tx, account, logical, inbox.ThreadID); err != nil {
		return scheduler.Retryable(err)
	} else if live {
		return postgres.ErrSnoozeAlreadySnoozed
	}
	path, found, synced, err := h.Folders.SnoozeFolder(ctx, account, logical)
	if err != nil {
		return scheduler.Retryable(err)
	}
	snooze := postgres.Snooze{
		AccountID: account, JobID: job.ID, LogicalMailbox: logical, ThreadID: inbox.ThreadID,
		WakeAt: job.DueAt, Refs: inbox.Refs, Subject: inbox.Subject, Sender: inbox.Sender,
		State: postgres.SnoozeAwaitingFolder, Mode: payload.Mode,
	}
	if found && synced {
		snooze.State, snooze.FolderPath = postgres.SnoozeActive, path
	}
	if err := h.Snoozes.InsertSnooze(ctx, tx, snooze); err != nil {
		return err
	}
	if snooze.State == postgres.SnoozeActive {
		return enqueueSnoozeMoves(ctx, tx, h.Actions, snooze, path)
	}
	if h.Nudge != nil {
		h.Nudge() // a nudge that beats the commit is caught by the worker's next tick
	}
	return nil
}

// OnUpdated is Change Time, or Unsnooze (due now, manual); the wake time follows. Change Time
// is refused once the conversation is coming back (a reply woke it, or the return began): it
// would only hold the rest back. Unsnooze is always accepted.
func (h *ReturnHandler) OnUpdated(ctx context.Context, tx pgx.Tx, job scheduler.Job) error {
	account, _, payload, err := parseReturnJob(job)
	if err != nil {
		return err
	}
	snooze, err := h.Snoozes.SnoozeByJob(ctx, account, job.ID)
	if err != nil {
		return err
	}
	if !policy.ChangeTimeAllowed(snooze, payload.Manual) {
		return errors.New(comingBackReason)
	}
	return h.Snoozes.SetSnoozeWake(ctx, tx, account, job.ID, job.DueAt, payload.Mode)
}

// OnCancelled ends the snooze. Clients unsnooze with an update, never a cancel, and account
// removal cancels the jobs without this observer (spec §5: that mail stays in the folder). A
// cancel that does reach a snooze must not hide its mail, so pending moves into the folder end
// and what the projection shows there goes back to the Inbox, without a push. A move into the
// folder that was already running lands later; the folder worker's sweep returns it.
func (h *ReturnHandler) OnCancelled(ctx context.Context, tx pgx.Tx, job scheduler.Job) error {
	account, err := identity.ParseAccountID(job.AccountID)
	if err != nil {
		return errUnsnoozable
	}
	snooze, err := h.Snoozes.SnoozeByJob(ctx, account, job.ID)
	if errors.Is(err, mail.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	moved, err := h.Snoozes.SetSnoozeState(ctx, tx, account, job.ID, postgres.SnoozeCancelled, policy.LiveSnoozeStates...)
	if err != nil || !moved {
		return err
	}
	if _, err := h.Snoozes.CancelPendingIngestActionsInTx(ctx, tx, account, actionSource, inRef(job.ID)); err != nil {
		return err
	}
	_, err = queueRescue(ctx, tx, h.Snoozes, h.Status, h.Actions, snooze, h.now())
	return err
}

// OnFailed is the rescue. The platform calls it in the transaction that marks the job failed
// (the sixth attempt, a lease that expired on it, or a permanent error). Mail never stays in
// the hidden folder: pending moves into the folder end, what the projection shows there is
// queued back to the Inbox (the folder worker's sweep returns what lands later), and one push
// says the mail is coming back. A snooze that already returned stays returned: only what a
// failed move back left behind is queued, without a push. An error here rolls the failure
// back, so the platform records it, and this rescue runs, again.
func (h *ReturnHandler) OnFailed(ctx context.Context, tx pgx.Tx, job scheduler.Job, _ string) error {
	account, err := identity.ParseAccountID(job.AccountID)
	if err != nil {
		return nil // no snooze can belong to it: let the failure commit
	}
	snooze, err := h.Snoozes.SnoozeByJob(ctx, account, job.ID)
	if errors.Is(err, mail.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	switch snooze.State {
	case postgres.SnoozeCancelled, postgres.SnoozeFailed:
		return nil // a rescue already ran (a replayed failure)
	case postgres.SnoozeReturned:
		_, err := queueRescue(ctx, tx, h.Snoozes, h.Status, h.Actions, snooze, h.now())
		return err
	}
	moved, err := h.Snoozes.SetSnoozeState(ctx, tx, account, job.ID, postgres.SnoozeFailed, policy.LiveSnoozeStates...)
	if err != nil || !moved {
		return err
	}
	// From here the snooze is failed in this transaction: a move into the folder the folder
	// worker queued meanwhile is ended too, and the sweep catches one already running.
	if _, err := h.Snoozes.CancelPendingIngestActionsInTx(ctx, tx, account, actionSource, inRef(job.ID)); err != nil {
		return err
	}
	rescued, err := queueRescue(ctx, tx, h.Snoozes, h.Status, h.Actions, snooze, h.now())
	if err != nil {
		return err
	}
	if _, _, payload, err := parseReturnJob(job); err != nil || !policy.ReturnPushes(snooze, payload.Manual) {
		return nil // no push for Unsnooze or an early wake (or a block rule, recorded as one)
	}
	// Mail was hidden if the projection shows it in the folder, or a move put it there.
	asked := ""
	if len(rescued) > 0 {
		asked = rescued[len(rescued)-1].MessageID
	} else if in, err := h.phase(ctx, account, inRef(job.ID)); err == nil {
		if landed := landedRefs(snooze, in); len(landed) > 0 {
			asked = landed[len(landed)-1].MessageID
		}
	}
	if asked == "" {
		return nil // nothing was ever hidden
	}
	if silenced, err := h.silenced(ctx, account, snooze, asked); err != nil || silenced {
		return nil // fails closed: no push
	}
	return h.Events.PublishEvent(ctx, tx, job.AccountID, h.returnEvent(job.ID+":rescue", snooze, rescuedPreview))
}

// Run returns the conversation. Every decision about what was moved comes from the actions'
// outcomes, never from the projection alone: a provider move reaches the projection only when
// the Node syncs the folder, and the action workers claim by next attempt, so enqueue order is
// not run order. The folder copies' Node IDs come from the projection once it shows every
// message the moves put there, after a provider sync when it doesn't yet. A message's flags
// move with it, so the newest is marked unread in the folder before anything moves back, and
// nothing then waits for the Inbox copies. Each step is a compare-and-swap of the snooze's
// state (or a lock on it) in one transaction with its actions and push, so a rerun after a
// lost lease or a shutdown neither moves nor pushes twice.
//
//	active, moves in still running       wait (next tick)
//	active, no move in landed            returned, silently
//	active, moves in finished            1a: unread on the newest folder copy, returning (next tick)
//	returning, unread still being set    wait (next tick)
//	returning, unread set                1b: queue the moves back (next tick)
//	returning, moves back running        wait (next tick)
//	returning, moves back finished       returned, push
//	returned with a failed move back     the job fails with partialReturnReason (OnFailed rescues)
//
// A wait looks again every scheduler tick for up to maxReturnDeferral past the due time, then
// retries with backoff; any other error is a retry from the start.
func (h *ReturnHandler) Run(ctx context.Context, job scheduler.Job, _ scheduler.Outcome) error {
	account, _, payload, err := parseReturnJob(job)
	if err != nil {
		return err
	}
	snooze, err := h.Snoozes.SnoozeByJob(ctx, account, job.ID)
	if errors.Is(err, mail.ErrNotFound) {
		return nil
	}
	if err != nil {
		return retryReturn(err)
	}
	switch snooze.State {
	case postgres.SnoozeAwaitingFolder:
		// The folder never came: nothing moved, so nothing returns. Should the folder worker
		// have just started the snooze, the next attempt returns it.
		return h.transition(ctx, account, job.ID, postgres.SnoozeReturned, postgres.SnoozeAwaitingFolder, nil)
	case postgres.SnoozeActive:
		return h.markNewestUnread(ctx, job, account, snooze, payload)
	case postgres.SnoozeReturning:
		out, err := h.phase(ctx, account, outRef(job.ID))
		if err != nil {
			return retryReturn(err)
		}
		if out.queued == 0 {
			return h.queueMovesBack(ctx, job, account, snooze)
		}
		return h.finishReturn(ctx, job, account, snooze, payload, out)
	case postgres.SnoozeReturned:
		// A rerun after the return: report a move back that failed again, so the rescue runs.
		out, err := h.phase(ctx, account, outRef(job.ID))
		if err != nil {
			return retryReturn(err)
		}
		if out.failed {
			return errors.New(partialReturnReason)
		}
		return nil
	default:
		return nil // cancelled
	}
}

// transition moves the snooze from `from` to `to` and, in the same transaction, runs then.
// A snooze that changed meanwhile is retried: the next attempt reads its new state.
func (h *ReturnHandler) transition(ctx context.Context, account identity.AccountID, jobID, to, from string, then func(pgx.Tx) error) error {
	err := h.Tx.Transact(ctx, func(tx pgx.Tx) error {
		moved, err := h.Snoozes.SetSnoozeState(ctx, tx, account, jobID, to, from)
		if err != nil {
			return err
		}
		if !moved {
			return errSnoozeChanged
		}
		if then == nil {
			return nil
		}
		return then(tx)
	})
	if err != nil {
		return retryReturn(err)
	}
	return nil
}

// markNewestUnread is phase 1a: once every move into the folder has finished, find the folder
// copies of what landed and queue the unread flag on the newest. Whether the return pushes is
// decided here too, while that copy can be read: a block rule makes it silent (recorded with
// MarkEarlyWake, whose flag means "the return sends no push").
func (h *ReturnHandler) markNewestUnread(ctx context.Context, job scheduler.Job, account identity.AccountID, snooze postgres.Snooze, payload returnPayload) error {
	in, err := h.phase(ctx, account, inRef(job.ID))
	if err != nil {
		return retryReturn(err)
	}
	if in.busy {
		return h.waitReturn(job, errSnoozeMovesRunning)
	}
	landed := landedRefs(snooze, in)
	if len(landed) == 0 {
		// No move into the folder landed (they failed, or the messages were gone): nothing is
		// hidden, so the snooze ends silently.
		return h.transition(ctx, account, job.ID, postgres.SnoozeReturned, postgres.SnoozeActive, nil)
	}
	present, err := h.folderCopies(ctx, account, snooze, landed)
	if err != nil {
		return retryReturn(err)
	}
	if len(present) == 0 {
		// The provider's folder, synced, holds none of it: deleted or moved away elsewhere.
		return h.transition(ctx, account, job.ID, postgres.SnoozeReturned, postgres.SnoozeActive, nil)
	}
	newest := present[len(present)-1]
	silence := false
	if policy.ReturnPushes(snooze, payload.Manual) {
		silenced, err := h.silenced(ctx, account, snooze, newest.MessageID)
		if err != nil {
			return retryReturn(err) // nothing done yet: the next attempt asks again
		}
		silence = silenced
	}
	mailbox := identity.EncodeLogicalMailboxID(snooze.LogicalMailbox)
	err = h.Tx.Transact(ctx, func(tx pgx.Tx) error {
		if silence {
			if err := h.Snoozes.MarkEarlyWake(ctx, tx, account, job.ID); errors.Is(err, mail.ErrNotFound) {
				return errSnoozeChanged
			} else if err != nil {
				return err
			}
		}
		moved, err := h.Snoozes.SetSnoozeState(ctx, tx, account, job.ID, postgres.SnoozeReturning, postgres.SnoozeActive)
		if err != nil {
			return err
		}
		if !moved {
			return errSnoozeChanged
		}
		_, err = h.Actions.Enqueue(ctx, tx, ingest.Action{AccountID: job.AccountID, MailboxID: mailbox, MessageID: newest.MessageID,
			Kind: ingest.ActionSetSeen, Seen: false, Source: actionSource, SourceRef: unreadRef(job.ID)})
		return err
	})
	if err != nil {
		return retryReturn(err)
	}
	return h.waitReturn(job, errUnreadRunning) // 1b on the next attempt
}

// folderCopies returns the snooze's messages in the folder, under their Node IDs there. The
// projection answers when it shows a copy of every message whose move into the folder landed;
// otherwise the provider sync fence runs first, and its answer stands (a landed message the
// synced folder no longer holds was deleted or moved away elsewhere).
func (h *ReturnHandler) folderCopies(ctx context.Context, account identity.AccountID, snooze postgres.Snooze, landed []postgres.SnoozeRef) ([]postgres.SnoozeRef, error) {
	present, err := h.Snoozes.RefsStillInFolder(ctx, account, snooze.LogicalMailbox, snooze.FolderPath, snooze.Refs)
	if err != nil || coversAll(present, landed) {
		return present, err
	}
	if h.Sync == nil {
		return nil, errNoProviderSync
	}
	fence, cancel := context.WithTimeout(ctx, fenceTimeout)
	// The question is what the Snoozed folder holds; the Inbox is where the return puts the mail back.
	if scoped, ok := h.Sync.(MailboxSync); ok {
		err = scoped.RequestMailboxSync(fence, account, snooze.LogicalMailbox, []string{snooze.FolderPath, "INBOX"})
	} else {
		err = h.Sync.RequestProviderSync(fence, account)
	}
	cancel()
	if err != nil {
		return nil, err
	}
	return h.Snoozes.RefsStillInFolder(ctx, account, snooze.LogicalMailbox, snooze.FolderPath, snooze.Refs)
}

// coversAll reports whether present holds a copy of every landed message: by Message-ID, or
// by Node ID for a message without one.
func coversAll(present, landed []postgres.SnoozeRef) bool {
	have := map[string]bool{}
	for _, ref := range present {
		have["id:"+ref.MessageID] = true
		if ref.RFCMessageID != "" {
			have["rfc:"+ref.RFCMessageID] = true
		}
	}
	for _, ref := range landed {
		if !have["rfc:"+ref.RFCMessageID] && !have["id:"+ref.MessageID] {
			return false
		}
	}
	return true
}

// queueMovesBack is phase 1b: once the unread flag is set (or failed: the return goes on
// without it), queue the moves back for every folder copy. The projection already showed every
// landed message in 1a, so it answers here without another sync. The snooze row is locked
// first, so two runs (a lost lease) never both queue.
func (h *ReturnHandler) queueMovesBack(ctx context.Context, job scheduler.Job, account identity.AccountID, snooze postgres.Snooze) error {
	unread, err := h.phase(ctx, account, unreadRef(job.ID))
	if err != nil {
		return retryReturn(err)
	}
	if unread.busy {
		return h.waitReturn(job, errUnreadRunning)
	}
	present, err := h.Snoozes.RefsStillInFolder(ctx, account, snooze.LogicalMailbox, snooze.FolderPath, snooze.Refs)
	if err != nil {
		return retryReturn(err)
	}
	mailbox := identity.EncodeLogicalMailboxID(snooze.LogicalMailbox)
	ended := false
	err = h.Tx.Transact(ctx, func(tx pgx.Tx) error {
		ended = false
		locked, err := h.Snoozes.SetSnoozeState(ctx, tx, account, job.ID, postgres.SnoozeReturning, postgres.SnoozeReturning)
		if err != nil {
			return err
		}
		if !locked {
			return errSnoozeChanged
		}
		// Read after the lock: a concurrent run that queued first has committed by now.
		if out, err := h.phase(ctx, account, outRef(job.ID)); err != nil || out.queued > 0 {
			return err
		}
		if len(present) == 0 {
			ended = true // moved away elsewhere since: nothing to bring back
			_, err := h.Snoozes.SetSnoozeState(ctx, tx, account, job.ID, postgres.SnoozeReturned, postgres.SnoozeReturning)
			return err
		}
		for _, ref := range present {
			if _, err := h.Actions.Enqueue(ctx, tx, ingest.Action{AccountID: job.AccountID, MailboxID: mailbox, MessageID: ref.MessageID,
				Kind: ingest.ActionMove, DestinationRole: "inbox", Source: actionSource, SourceRef: outRef(job.ID)}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return retryReturn(err)
	}
	if ended {
		return nil
	}
	return h.waitReturn(job, errReturnMovesRunning)
}

// finishReturn is phase 2: once every move back has finished, mark the snooze returned and
// push (D3), from the actions' outcomes alone. No push for an early wake, a manual Unsnooze
// (D4) or a block rule. A move that failed leaves mail in the folder; the job then ends with a
// reason every device shows, and the rescue moves it back.
//
// A return at its time also writes its reminder_return.v1, in the same transaction, so a rerun
// neither repeats nor misses it. Never for a reply's wake, a manual return or a failed one. A
// block rule's silenced return does write it: the conversation really came back, the push is the
// Node's to withhold, and the device's alert is the device's (ReminderReturnNotifier checks its
// rules). Mail matters more than its tag: without this Node's identity it returns untagged.
func (h *ReturnHandler) finishReturn(ctx context.Context, job scheduler.Job, account identity.AccountID, snooze postgres.Snooze, payload returnPayload, out phaseProgress) error {
	if out.busy {
		return h.waitReturn(job, errReturnMovesRunning)
	}
	if len(out.landed) == 0 {
		if out.failed {
			// Nothing came back: the snooze stays returning, so the rescue pushes once it has
			// queued the mail back.
			return errors.New(partialReturnReason)
		}
		// Every message was gone by the time its move ran.
		return h.transition(ctx, account, job.ID, postgres.SnoozeReturned, postgres.SnoozeReturning, nil)
	}
	push := policy.ReturnPushes(snooze, payload.Manual)
	record, device := h.returnRecord(ctx, account, snooze, payload, out)
	if err := h.transition(ctx, account, job.ID, postgres.SnoozeReturned, postgres.SnoozeReturning, func(tx pgx.Tx) error {
		if record != nil {
			// The tag never holds the mail back: the write rolled back to its savepoint, and the
			// return goes on untagged.
			if err := h.Records.WriteReminderReturn(ctx, tx, account, job.ID, record, device); err != nil {
				slog.Warn("node reminder record", "error_class", "write_failed")
			}
		}
		if !push {
			return nil
		}
		return h.Events.PublishEvent(ctx, tx, job.AccountID, h.returnEvent(job.ID, snooze, returnedPreview))
	}); err != nil {
		return err
	}
	if out.failed {
		return errors.New(partialReturnReason)
	}
	return nil
}

// returnRecord is what finishReturn records and as whom; nil when it records nothing.
func (h *ReturnHandler) returnRecord(ctx context.Context, account identity.AccountID, snooze postgres.Snooze, payload returnPayload, out phaseProgress) ([]byte, identity.DeviceID) {
	if h.Records == nil || h.NodeDevice == nil || !policy.WritesReturnRecord(snooze, payload.Manual, out.failed) {
		return nil, identity.DeviceID{}
	}
	record, ok := policy.ReminderReturnPayload(snooze, h.now())
	if !ok {
		return nil, identity.DeviceID{}
	}
	device := h.NodeDevice(ctx, account)
	if device.IsZero() {
		slog.Warn("node reminder record", "error_class", "node_identity_unavailable")
		return nil, identity.DeviceID{}
	}
	return record, device
}

// silenced asks whether a block rule keeps this return's push silent. Without a silencer,
// nothing is pushed.
func (h *ReturnHandler) silenced(ctx context.Context, account identity.AccountID, snooze postgres.Snooze, messageID string) (bool, error) {
	if h.Silencer == nil {
		return true, nil
	}
	return h.Silencer.SnoozeReturnSilenced(ctx, account, snooze.LogicalMailbox, snooze.ThreadID, messageID)
}

// returnEvent is the snooze_returned push. Devices open it by its ThreadID: no message ID
// survives a move on generic IMAP, so MessageID is only the newest snoozed message's ID when
// it was snoozed (still right on Gmail). Its text is fixed copy and the snooze's display data,
// never an error's text; a late return says nothing about lateness.
func (h *ReturnHandler) returnEvent(id string, snooze postgres.Snooze, preview string) notification.Event {
	messageID := ""
	if len(snooze.Refs) > 0 {
		messageID = snooze.Refs[len(snooze.Refs)-1].MessageID
	}
	return notification.Event{
		ID: scheduler.KindSnoozeReturn + ":" + id, Kind: protocolnotification.KindSnoozeReturned,
		MailboxID: identity.EncodeLogicalMailboxID(snooze.LogicalMailbox), ThreadID: snooze.ThreadID, MessageID: messageID,
		Sender: nonEmpty(snooze.Sender, "Reminder"), Subject: nonEmpty(snooze.Subject, "(No subject)"),
		Preview: preview,
	}
}

// phaseProgress is one phase's actions: how many were queued, whether any is still pending or
// running, whether any failed, the messages an action was applied to (done, with no error such
// as not_found), and those whose action is still pending or running.
type phaseProgress struct {
	queued         int
	busy, failed   bool
	landed, moving map[string]bool
	// failures counts each message's failed actions, the last of which ended at lastFailed.
	failures   map[string]int
	lastFailed map[string]time.Time
}

func (h *ReturnHandler) phase(ctx context.Context, account identity.AccountID, ref string) (phaseProgress, error) {
	return readPhase(ctx, h.Status, account, ref)
}

func readPhase(ctx context.Context, status ActionStatus, account identity.AccountID, ref string) (phaseProgress, error) {
	states, err := status.IngestActionStatus(ctx, account, actionSource, ref)
	if err != nil {
		return phaseProgress{}, err
	}
	progress := phaseProgress{queued: len(states), landed: map[string]bool{}, moving: map[string]bool{}, failures: map[string]int{}, lastFailed: map[string]time.Time{}}
	for _, state := range states {
		switch state.State {
		case "pending", "running":
			progress.busy = true
			progress.moving[state.MessageID] = true
		case "failed":
			progress.failed = true
			progress.failures[state.MessageID]++
			if state.CompletedAt.After(progress.lastFailed[state.MessageID]) {
				progress.lastFailed[state.MessageID] = state.CompletedAt
			}
		case "done":
			if state.LastError == "" {
				progress.landed[state.MessageID] = true
			}
		}
	}
	return progress, nil
}

// landedRefs is the snooze's refs, oldest first, whose move into the folder was applied.
func landedRefs(snooze postgres.Snooze, in phaseProgress) []postgres.SnoozeRef {
	var landed []postgres.SnoozeRef
	for _, ref := range snooze.Refs {
		if in.landed[ref.MessageID] {
			landed = append(landed, ref)
		}
	}
	return landed
}

func nonEmpty(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}
