package device

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The mutation journal's runner (P4-d2): the core's half of Swift's durable job queue, for the mail kinds. It
// replaces LocalOperationRuntime's mailbox-flag (seen) and mailbox-archive (ruleMove) jobs and carries interactive
// actions a crash interrupted. Sync jobs (inbox-sync, historical-sync) need no queue here: the host asks for a pass
// (SyncNow, HistoricalSync, RunFor) and the engine serializes them per account. search-rebuild is gone: the core
// writes search rows as it writes mail. AI jobs stay in Swift's durable_jobs.
//
// A job is claimed (running), carried out on a provider session, and finished in the transaction of its local
// write. A transient failure (the server unreachable, a dropped connection) retries after
// min(300, 2^attempt·2) s with Swift's jitter, up to the row's max attempts; a refusal fails it at once. The
// runner wakes on KickJournal (after an action, after every sync pass, at open and Resume) and at the next due
// time; a checkpoint pauses it until Resume.

func newID() string { return uuid.NewString() }

// changed tells the host about a committed change.
func (e *Engine) changed(accountID string, seq int64) {
	if seq > 0 && accountID != "" && e.cfg.Events.MailboxChanged != nil {
		e.cfg.Events.MailboxChanged(accountID, "", seq)
	}
}

// StartJournal hands back what a crash left running and starts the runner (a writer, once, at open).
func (e *Engine) StartJournal(ctx context.Context) error {
	e.mu.Lock()
	if e.journalOn || e.closed {
		e.mu.Unlock()
		return nil
	}
	e.journalOn = true
	e.journalRunning.Add(1)
	e.mu.Unlock()
	_, uncertain, err := e.cfg.Store.RecoverRunning(ctx)
	for _, row := range uncertain {
		if row.Kind == sqlite.MutationCalendarMail {
			// A calendar message whose send a crash interrupted: uncertain, never resent (outbox.go).
			if e.cfg.Events.CalendarMail != nil {
				var payload calendarMailPayload
				_ = json.Unmarshal([]byte(row.PayloadJSON), &payload)
				row.State = sqlite.MutationUncertain
				e.cfg.Events.CalendarMail(calendarMailOutcome(payload.SubmissionID, row))
			}
			continue
		}
		var payload approvedDeliveryPayload
		if json.Unmarshal([]byte(row.PayloadJSON), &payload) == nil && payload.RequestID != "" {
			if seq, err := e.cfg.Store.SetSendRequestStatus(ctx, payload.RequestID, sqlite.RequestDeliveryUncertain, ""); err == nil {
				e.changed(row.AccountID, seq)
			}
		}
	}
	go e.runJournalLoop() // guard.go: restarts after a panic outside a job
	if err == nil {
		err = e.enqueuePending(ctx, "")
	}
	e.KickJournal()
	return err
}

// KickJournal wakes the runner.
func (e *Engine) KickJournal() {
	select {
	case e.journalKick <- struct{}{}:
	default:
	}
}

func (e *Engine) journalLoop() {
	for {
		wait := time.Hour
		if !e.journalIsPaused() {
			for e.runOneJob() {
				if e.lifetime.Err() != nil || e.journalIsPaused() {
					break
				}
			}
			if at, ok, err := e.cfg.Store.NextMutationDue(e.lifetime); err == nil && ok {
				wait = max(time.Until(at), 10*time.Millisecond)
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-e.lifetime.Done():
			timer.Stop()
			return
		case <-e.journalKick:
		case <-timer.C:
		}
		timer.Stop()
	}
}

func (e *Engine) journalIsPaused() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.journalPaused || e.closed
}

// RunJournal runs every due job now and returns when none is due (tests, and a BGTask window after its sync).
func (e *Engine) RunJournal() {
	for e.runOneJob() {
	}
}

// runOneJob claims and runs one due job; false when none was due (or the engine is closing).
func (e *Engine) runOneJob() bool {
	run, done, err := e.begin(e.lifetime)
	if err != nil {
		return false
	}
	defer done()
	row, found, err := e.cfg.Store.ClaimDueMutation(run, e.cfg.Now())
	if err != nil || !found {
		return false
	}
	// One row under its own guard (FFI-1): a job that panics fails alone and spends its attempt, as any failure.
	jobErr := e.guard("device: mail job "+row.Kind, func() error { return e.runJob(run, row) })
	if jobErr == nil {
		return true
	}
	ctx := context.WithoutCancel(run)
	if _, panicked := safego.As(jobErr); panicked && row.Kind == sqlite.MutationCalendarMail {
		// A send that panicked may have reached the server: uncertain and never resent, as a crash leaves it
		// (RecoverRunning), and the calendar hears it.
		e.finishCalendarMail(ctx, row, sqlite.MutationUncertain, calendarMailResult{Message: "the send stopped on an internal error and may have gone out"})
		return run.Err() == nil
	}
	if row.Kind == sqlite.MutationCalendarMail {
		// runCalendarMail ends its row itself; an error here proves nothing was sent (a send before DATA with
		// attempts left, or a fence that couldn't answer now): the row waits and is tried again, never failed here.
		// A fence not ready yet (a calendar carry-over pending) doesn't spend the attempt: the send never ran.
		if errors.Is(jobErr, ErrCalendarNotReady) {
			_ = e.cfg.Store.DeferMutation(ctx, row.ID, e.cfg.Now().Add(calendarNotReadyDelay), jobErr.Error())
			return run.Err() == nil
		}
		_ = e.cfg.Store.RetryMutation(ctx, row.ID, e.cfg.Now().Add(retryDelay(row.ID, row.Attempt)), jobErr.Error())
		return run.Err() == nil
	}
	if run.Err() != nil {
		// A checkpoint or close: back to the queue, without spending the attempt's error.
		_ = e.cfg.Store.RetryMutation(ctx, row.ID, e.cfg.Now(), "stopped")
		return false
	}
	if transient(jobErr) && row.Attempt < row.MaxAttempts {
		_ = e.cfg.Store.RetryMutation(ctx, row.ID, e.cfg.Now().Add(retryDelay(row.ID, row.Attempt)), jobErr.Error())
		return true
	}
	e.log("mail job " + row.Kind + " failed: " + jobErr.Error())
	if row.Kind == sqlite.MutationRuleMove && row.MessageID != "" {
		// releaseHoldsOfEndedMailboxJob: a rule move that ended without moving gives the message back.
		if seq, err := e.cfg.Store.ReleaseRuleHold(ctx, row.MessageID, row.ID, sqlite.MutationFailed, jobErr.Error()); err == nil {
			e.changed(row.AccountID, seq)
			return true
		}
	}
	_ = e.cfg.Store.FinishMutation(ctx, row.ID, sqlite.MutationFailed, jobErr.Error())
	return true
}

// calendarNotReadyDelay: how soon a calendar message whose fence couldn't answer yet is tried again.
const calendarNotReadyDelay = 30 * time.Second

// retryDelay is LocalOperationFailurePolicy's backoff: min(300, 2^attempt·2) s, scaled 0.9…1.1 by the job id.
func retryDelay(id string, attempt int) time.Duration {
	base := math.Min(300, math.Pow(2, float64(attempt))*2)
	h := fnv.New64a()
	_, _ = h.Write([]byte(id))
	jitter := 0.9 + 0.2*float64(h.Sum64()%1001)/1000
	return time.Duration(math.Min(300, base*jitter) * float64(time.Second))
}

// transient: worth retrying (the server unreachable, a lost connection); a refusal, a changed mailbox or source,
// or a missing credential is permanent, as Swift's PlainpostError.
func transient(err error) bool {
	var refusal *sqlite.ActionRefusal
	var credential *accounts.CredentialError
	if errors.As(err, &refusal) || errors.As(err, &credential) || errors.Is(err, sqlite.ErrSourceChanged) ||
		errors.Is(err, sqlite.ErrMembershipChanged) || errors.Is(err, ErrWrongAccount) || errors.Is(err, accounts.ErrUnknownAccount) {
		return false
	}
	var providerErr *provider.ProviderError
	if errors.As(err, &providerErr) {
		switch providerErr.Tag {
		case provider.TagUnavailable, provider.TagRateLimited, provider.TagClosed, provider.TagProtocol, provider.TagTLS:
			return true
		}
		return false
	}
	var accountErr *accounts.ProviderError
	if errors.As(err, &accountErr) {
		return accountErr.Failure.Kind == "unavailable" || accountErr.Failure.Kind == "timeout"
	}
	return true
}

func (e *Engine) runJob(ctx context.Context, row sqlite.Mutation) error {
	switch row.Kind {
	case sqlite.MutationAction:
		var request ActionRequest
		if err := json.Unmarshal([]byte(row.PayloadJSON), &request); err != nil {
			return refused("unreadable action")
		}
		_, err := e.performAction(ctx, request, row.ID)
		return err
	case sqlite.MutationSeen:
		return e.runSeen(ctx, row)
	case sqlite.MutationRuleMove:
		return e.runRuleMove(ctx, row)
	case sqlite.MutationServerDraftErase:
		return e.runServerDraftErase(ctx, row)
	case sqlite.MutationCalendarMail:
		return e.runCalendarMail(ctx, row)
	case sqlite.MutationSentCopy:
		return e.runSentCopy(ctx, row)
	}
	return refused("unknown mail job " + row.Kind)
}

type seenPayload struct {
	MessageID string `json:"messageID"`
	Desired   bool   `json:"desiredSeen"`
}

// QueueSeenPushes queues the push of every seen intent written outside the engine (a returned snooze's unread) and
// wakes the journal.
func (e *Engine) QueueSeenPushes(ctx context.Context) error {
	err := e.enqueueSeen(ctx)
	e.KickJournal()
	return err
}

// enqueueSeen queues a seen job for every seen intent that has none, or whose job failed (persistHumanDesiredSeen's
// job, the rule's Mark as Read, enqueueMailboxFlagRecoveryIfSuperseded: a changed intent is a new key).
func (e *Engine) enqueueSeen(ctx context.Context) error {
	intents, err := e.cfg.Store.PendingSeenIntents(ctx)
	if err != nil {
		return err
	}
	for _, intent := range intents {
		key := sqlite.SeenMutationKey(intent.MessageID, intent.Desired, intent.UpdatedAt)
		// A push that failed (out of attempts while offline, say) is queued again: the intent stays until a sync
		// observes it, so leaving the job failed would pin the local state against the server's for good.
		if _, _, err := e.cfg.Store.EnqueueMutationRetryingFailed(ctx, sqlite.Mutation{Kind: sqlite.MutationSeen, AccountID: intent.AccountID,
			MessageID: intent.MessageID, IdempotencyKey: key, PayloadJSON: sqlite.SeenMutationPayload(intent.MessageID, intent.Desired)}); err != nil {
			return err
		}
	}
	return nil
}

// seenCopyMovedMessage ends a seen job whose copy is no longer at its stored place.
const seenCopyMovedMessage = "The message moved on the server before its read state was sent. It will be sent after the next sync."

// runSeen is reconcileMailboxFlag: a newer intent (or one a sync already observed) supersedes the job; otherwise
// \Seen is stored on every copy in the message's mailbox.
func (e *Engine) runSeen(ctx context.Context, row sqlite.Mutation) error {
	var payload seenPayload
	if err := json.Unmarshal([]byte(row.PayloadJSON), &payload); err != nil {
		return refused("unreadable seen job")
	}
	desired, ok, err := e.cfg.Store.DesiredSeen(ctx, payload.MessageID)
	if err != nil {
		return err
	}
	if !ok || desired != payload.Desired {
		return e.cfg.Store.FinishMutation(ctx, row.ID, sqlite.MutationCompleted, "superseded")
	}
	memberships, err := e.cfg.Store.CanonicalSeenMemberships(ctx, payload.MessageID)
	if err != nil {
		return err
	}
	var placeholders []sqlite.Membership
	if len(memberships) == 0 {
		// Moved where the server named no copy (#151): find it there by its Message-ID below.
		if placeholders, err = e.cfg.Store.PlaceholderMemberships(ctx, payload.MessageID); err != nil {
			return err
		}
	}
	if len(memberships) == 0 && len(placeholders) == 0 {
		return refused("Message mailbox membership is unavailable or ambiguous.")
	}
	accountID := append(memberships, placeholders...)[0].AccountID
	if source, err := e.cfg.Store.AccountDirectSource(ctx, accountID); err != nil {
		return err
	} else if !source.Eligible(true) {
		return sqlite.ErrSourceChanged
	}
	// A copy another client moved or expunged since the last sync is not at its stored UID any more. The server
	// answers OK to a store there, so the job used to complete having changed nothing: the intent stayed, was
	// never pushed again, and overrode the server's read state for good (DS-3). The job now fails for such a
	// copy; enqueueSeen queues it again at the next pass, when the sync has the copy's new place.
	gone := false
	var resolved []sqlite.Membership
	err = e.withSession(ctx, accountID, func(session provider.ProviderSession) error {
		if len(placeholders) > 0 {
			found, err := e.findPlaceholderCopies(ctx, session, payload.MessageID, placeholders)
			if err != nil {
				return err
			}
			memberships, resolved = found, found
		}
		for _, m := range memberships {
			op := provider.SetFlagsOperation{Ref: provider.ProviderMessageRef{Mailbox: mailboxRef(accountID, m.MailboxPath, uint32(m.UIDValidity)),
				RawID: strconv.FormatInt(m.UID, 10)}, RequireExisting: true}
			if payload.Desired {
				op.Add = []provider.MessageFlag{provider.FlagSeen}
			} else {
				op.Remove = []provider.MessageFlag{provider.FlagSeen}
			}
			outcome, err := session.Apply(ctx, provider.Operation{ID: row.ID, Kind: provider.OperationSetFlags, SetFlags: &op})
			var providerErr *provider.ProviderError
			if errors.As(err, &providerErr) && providerErr.Tag == provider.TagNotFound {
				gone = true
				continue
			}
			if err := mapRefusalOutcome(outcome, err, "update"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// The copies found stand in for the placeholders, so the message's next change finds them at once.
	for _, m := range resolved {
		seq, err := e.cfg.Store.ResolvePlaceholderCopy(ctx, m.AccountID, m.MessageID, m.MailboxPath, m.UIDValidity, m.UID)
		if err != nil {
			return err
		}
		if seq > 0 {
			e.changed(m.AccountID, seq)
		}
	}
	if gone {
		return refused(seenCopyMovedMessage)
	}
	if len(placeholders) > 0 && len(resolved) == 0 {
		return refused(seenCopyMovedMessage)
	}
	return e.cfg.Store.FinishMutation(ctx, row.ID, sqlite.MutationCompleted, "")
}

// findPlaceholderCopies finds the server's copy of messageID in each placeholder's folder by its Message-ID: the
// copies a seen job stores \Seen on when a change moved the message with no copy the server named.
func (e *Engine) findPlaceholderCopies(ctx context.Context, session provider.ProviderSession, messageID string,
	placeholders []sqlite.Membership) ([]sqlite.Membership, error) {
	finder, ok := session.(provider.MessageFinder)
	if !ok {
		return nil, nil
	}
	rfc, err := e.cfg.Store.MessageRFCMessageID(ctx, messageID)
	if err != nil || rfc == "" {
		return nil, err
	}
	var found []sqlite.Membership
	for _, p := range placeholders {
		validity, uids, err := finder.FindMessage(ctx, p.MailboxPath, rfc)
		if err != nil {
			if isMailboxMissing(err) {
				continue
			}
			return nil, err
		}
		if len(uids) == 0 {
			continue
		}
		uid, err := strconv.ParseInt(uids[0], 10, 64)
		if err != nil || uid <= 0 || validity == 0 {
			continue
		}
		found = append(found, sqlite.Membership{AccountID: p.AccountID, MailboxPath: p.MailboxPath,
			UIDValidity: int64(validity), UID: uid, MessageID: messageID})
	}
	return found, nil
}

type ruleMovePayload struct {
	MessageID string `json:"messageID"`
	Action    string `json:"action"`
}

// enqueuePending queues the work a sync recorded: seen intents and held rule moves (accountID "" for all).
func (e *Engine) enqueuePending(ctx context.Context, accountID string) error {
	if err := e.enqueueSeen(ctx); err != nil {
		return err
	}
	ids := []string{accountID}
	if accountID == "" {
		ids = e.cfg.Accounts.IDs()
	}
	for _, id := range ids {
		moves, err := e.cfg.Store.PendingRuleMoves(ctx, id)
		if err != nil {
			return err
		}
		for _, move := range moves {
			if _, _, err := e.cfg.Store.EnqueueMutation(ctx, sqlite.Mutation{Kind: sqlite.MutationRuleMove, AccountID: move.AccountID,
				MessageID: move.MessageID, IdempotencyKey: sqlite.RuleMoveMutationKey(move.MessageID, move.Action),
				PayloadJSON: sqlite.RuleMovePayload(move.MessageID, move.Action)}, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// afterPass queues what a sync pass recorded and wakes the runner.
func (e *Engine) afterPass(ctx context.Context, accountID string) {
	if err := e.enqueuePending(ctx, accountID); err != nil {
		e.log("queueing mail jobs: " + err.Error())
	}
	e.KickJournal()
	if e.cfg.Events.PassEnded != nil {
		e.cfg.Events.PassEnded(accountID)
	}
}

// runRuleMove is reconcileMailboxArchive for a rule's Skip Inbox (archive) or Move to Junk: the Inbox copy moves
// (no duplicate copies, as Swift's job), then completeMailboxArchive. Junk gone at run time gives the message back
// (abandonMailRuleJunkMove).
func (e *Engine) runRuleMove(ctx context.Context, row sqlite.Mutation) error {
	var payload ruleMovePayload
	if err := json.Unmarshal([]byte(row.PayloadJSON), &payload); err != nil {
		return refused("unreadable rule move")
	}
	membership, ok, err := e.cfg.Store.InboxMembership(ctx, payload.MessageID)
	if err != nil {
		return err
	}
	if !ok {
		return refused("Message mailbox membership was not found.")
	}
	accountID := membership.AccountID
	cached, err := e.cachedList(ctx, accountID)
	if err != nil {
		return err
	}
	junk := payload.Action == "moveToJunk"
	requested := ""
	if junk {
		if requested = junkPath(cached); requested == "" {
			seq, err := e.cfg.Store.ReleaseRuleHold(ctx, payload.MessageID, row.ID, sqlite.MutationCompleted, "junk missing")
			e.changed(accountID, seq)
			return err
		}
	} else if path := archivePath(cached); path != "" {
		requested = path
	}
	if dest := archiveDestination(requested, cached); dest != "" && strings.EqualFold(dest, membership.MailboxPath) {
		return e.cfg.Store.FinishMutation(ctx, row.ID, sqlite.MutationCompleted, "already archived")
	}
	if membership.UIDValidity <= 0 || membership.UID <= 0 {
		return refused(mailboxStateChangedMessage)
	}
	var destination string
	err = e.withSession(ctx, accountID, func(session provider.ProviderSession) error {
		destination, err = e.resolveArchive(ctx, session, accountID, requested, cached)
		if err != nil {
			return err
		}
		if strings.EqualFold(destination, membership.MailboxPath) {
			return nil
		}
		ref := provider.ProviderMessageRef{Mailbox: mailboxRef(accountID, membership.MailboxPath, uint32(membership.UIDValidity)),
			RawID: strconv.FormatInt(membership.UID, 10)}
		archive := !junk && session.Capabilities().Provider == provider.ProviderGmail
		_, err := e.move(ctx, session, accountID, ref, destination, nil, archive, false)
		return err
	})
	if err != nil {
		return err
	}
	if strings.EqualFold(destination, membership.MailboxPath) {
		return e.cfg.Store.FinishMutation(ctx, row.ID, sqlite.MutationCompleted, "already archived")
	}
	seq, err := e.cfg.Store.CompleteRuleMove(context.WithoutCancel(ctx), membership, destination, row.ID)
	e.changed(accountID, seq)
	return err
}
