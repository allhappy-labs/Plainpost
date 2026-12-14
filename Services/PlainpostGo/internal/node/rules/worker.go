package rules

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/archivefolder"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	workerInterval = 2 * time.Second
	leaseDuration  = 2 * time.Minute
	claimLimit     = 50
	retryBase      = 5 * time.Second
	// deferDelay is the wait after the mailbox lane was unavailable (runtime not
	// ready, session owner replaced, provider session down). No attempt is spent.
	deferDelay = 30 * time.Second
	// maxDeferral bounds that waiting: a decision still unrunnable a day after it
	// first had to wait (a mailbox that stays disconnected) fails instead of
	// waiting forever. A real provider try resets the clock.
	maxDeferral   = 24 * time.Hour
	recordTimeout = 5 * time.Second
)

// Runner runs one provider operation on the logical mailbox's session lane: the
// platform's ingest.ActionQueue.
type Runner interface {
	Run(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, op provider.Operation) (provider.OperationOutcome, error)
}

type RunnerFunc func(context.Context, identity.AccountID, identity.LogicalMailboxID, provider.Operation) (provider.OperationOutcome, error)

func (f RunnerFunc) Run(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, op provider.Operation) (provider.OperationOutcome, error) {
	return f(ctx, account, logical, op)
}

type WorkerStore interface {
	ClaimRuleActions(ctx context.Context, account identity.AccountID, owner string, now time.Time, lease time.Duration, limit int) ([]ClaimedAction, error)
	RuleActionTarget(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, messageID string, destination provider.SpecialUse) (provider.ProviderMessageRef, provider.MailboxRef, error)
	FinishRuleAction(ctx context.Context, account identity.AccountID, action ClaimedAction, owner string, state ActionState, lastError string) error
	RetryRuleAction(ctx context.Context, account identity.AccountID, action ClaimedAction, owner string, availableAt time.Time, lastError string) error
	DeferRuleAction(ctx context.Context, account identity.AccountID, action ClaimedAction, owner string, availableAt time.Time, lastError string) error
}

// Worker drains the account's pending rule actions. It leases them, resolves each
// one's message and destination when it runs (so a Junk folder renamed since the
// decision is still found), runs it on the mailbox lane, and records done, skipped
// (no Junk or archive folder: the message stays in the Inbox), a backoff retry, or
// failed after MaxAttempts. A lane that was unavailable started nothing, so the
// action waits without spending an attempt.
//
// It is idempotent across restarts: an action whose lease expires is claimed again
// and re-resolved from the projection, so a move that already happened finds no
// Inbox copy and ends as done.
type Worker struct {
	Account   identity.AccountID
	Store     WorkerStore
	Runner    Runner
	Owner     string
	Now       func() time.Time
	AfterPass func(ctx context.Context, ruleIDs []string)
	// AfterMoves, when set, is told after a pass which mailboxes its applied moves
	// took mail out of, each once, so the platform can have each reconciled now: a
	// generic IMAP server reports the expunge only to a reconcile of the source.
	AfterMoves func(ctx context.Context, sources []provider.MailboxRef)
	// Apply, when set, turns due existing-mail requests into actions each pass (Task 8).
	Apply func(ctx context.Context) error
	// CreateArchive, when set, gives an account without an archive mailbox an Archive
	// folder (archivefolder.Ensurer.Ensure) when Skip Inbox needs one. nil means the
	// archive mailbox is registered; a refusal keeps the skip.
	CreateArchive func(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) error
	// Wake, in multi mode, is the tenant's rules wake from the due-work dispatcher:
	// Run passes at start, on each wake (at most every workerInterval) and at the
	// safety interval. Nil: a pass every workerInterval.
	Wake *duework.Signal
	// Again, when set, says after each pass how soon the platform wants another
	// (zero: no wish), for retries the database does not show (rule statuses).
	Again func() time.Duration
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now().UTC()
	}
	return time.Now().UTC()
}

// Run is Start that returns once the worker stopped.
func (w *Worker) Run(ctx context.Context) { <-w.Start(ctx) }

// Start runs the worker's passes (duework.Loop) until ctx ends; the channel is
// closed once it stopped. No goroutine waits between passes.
func (w *Worker) Start(ctx context.Context) <-chan struct{} {
	return duework.Loop{Wake: w.Wake, Gap: workerInterval}.Start(ctx, safego.Pass(safego.Rules, func(ctx context.Context) time.Duration {
		if err := w.RunOnce(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("node rules worker", "error_class", "run_failed")
		}
		if w.Again != nil {
			return w.Again()
		}
		return 0
	}))
}

func (w *Worker) RunOnce(ctx context.Context) error {
	if w == nil || w.Store == nil || w.Runner == nil || w.Owner == "" || w.Account.IsZero() {
		return errors.New("node rules worker is not configured")
	}
	if w.Apply != nil {
		if err := w.Apply(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("node rules worker", "error_class", "apply_failed")
		}
	}
	claimed, err := w.Store.ClaimRuleActions(ctx, w.Account, w.Owner, w.now(), leaseDuration, claimLimit)
	if err != nil {
		return err
	}
	touched := map[string]bool{}
	var moved []provider.MailboxRef
	for _, action := range claimed {
		if ctx.Err() != nil {
			break // the remaining leases expire and are claimed again
		}
		recorded, source := w.process(ctx, action)
		if recorded {
			for _, id := range action.RuleIDs {
				touched[id] = true
			}
		}
		if source != nil && !slices.ContainsFunc(moved, func(seen provider.MailboxRef) bool {
			return seen.Logical == source.Logical && seen.Provider.ID == source.Provider.ID
		}) {
			moved = append(moved, *source)
		}
	}
	if w.AfterMoves != nil && len(moved) > 0 {
		// The moves already happened, so this runs even while the context ends.
		w.AfterMoves(context.WithoutCancel(ctx), moved)
	}
	if w.AfterPass != nil && len(touched) > 0 && ctx.Err() == nil {
		ids := make([]string, 0, len(touched))
		for id := range touched {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		w.AfterPass(ctx, ids)
	}
	return nil
}

// process runs one action and records its result. It reports whether a result
// was recorded, and the mailbox an applied move took the message out of.
func (w *Worker) process(ctx context.Context, action ClaimedAction) (bool, *provider.MailboxRef) {
	if action.Action == ActionSuppressNotification {
		return w.finish(ctx, action, StateDone, ""), nil // the decision itself silences it
	}
	// A panic resolving or running the action (the provider's reply) is its failure: the
	// claim took an attempt, so it is retried on the backoff and fails after MaxAttempts
	// instead of looping (OPS-2).
	var op provider.Operation
	err := safego.Call(safego.Rules, func() error {
		var err error
		op, err = w.operation(ctx, action)
		return err
	})
	if err == nil {
		var outcome provider.OperationOutcome
		err = safego.Call(safego.Rules, func() error {
			var runErr error
			outcome, runErr = w.Runner.Run(ctx, w.Account, action.Logical, op)
			return runErr
		})
		if ctx.Err() != nil {
			// Shutting down mid-run: the provider may or may not have applied it. The
			// lease expires and the next claim re-resolves from the projection.
			return false, nil
		}
		if err == nil {
			var source *provider.MailboxRef
			if outcome.State == provider.OutcomeApplied && op.Kind == provider.OperationMove {
				source = &op.Move.Ref.Mailbox
			}
			return w.recordOutcome(ctx, action, outcome), source
		}
	}
	return w.recordFailure(ctx, action, err), nil
}

// recordFailure records an action that could not run or whose provider call failed.
func (w *Worker) recordFailure(ctx context.Context, action ClaimedAction, err error) bool {
	switch {
	case errors.Is(err, ingest.ErrMailboxUnavailable), errors.Is(err, ErrTargetNotReady):
		if !action.DeferredSince.IsZero() && w.now().Sub(action.DeferredSince) > maxDeferral {
			return w.finish(ctx, action, StateFailed, "mailbox_unavailable")
		}
		return w.record(ctx, action, func(record context.Context) error {
			return w.Store.DeferRuleAction(record, w.Account, action, w.Owner, w.now().Add(deferDelay), err.Error())
		})
	case errors.Is(err, ErrNoDestination):
		reason := "no_archive_mailbox"
		if action.Action == ActionMoveToJunk {
			reason = "no_junk_mailbox"
		}
		return w.finish(ctx, action, StateSkipped, reason)
	case errors.Is(err, mail.ErrNotFound):
		// The message already left the Inbox (moved by the user or the provider, or
		// by this move before a restart), or is gone.
		return w.finish(ctx, action, StateDone, "not_in_inbox")
	default:
		return w.retryOrFail(ctx, action, err.Error())
	}
}

func (w *Worker) recordOutcome(ctx context.Context, action ClaimedAction, outcome provider.OperationOutcome) bool {
	switch {
	case outcome.State == provider.OutcomeApplied:
		return w.finish(ctx, action, StateDone, "")
	case outcome.State == provider.OutcomeRejected && outcome.Code == provider.CodeNotFound:
		return w.finish(ctx, action, StateDone, string(outcome.Code))
	case outcome.State == provider.OutcomeConflicted:
		// The mailbox changed under the operation (UID validity, a stale copy): try
		// again once sync has caught up.
		return w.retryOrFail(ctx, action, string(outcome.Code))
	default:
		return w.finish(ctx, action, StateFailed, string(outcome.Code))
	}
}

func (w *Worker) operation(ctx context.Context, action ClaimedAction) (provider.Operation, error) {
	id := operationID(w.Account, action)
	switch action.Action {
	case ActionMoveToJunk, ActionSkipInbox:
		role, archive := provider.SpecialUseJunk, false
		if action.Action == ActionSkipInbox {
			role, archive = provider.SpecialUseAll, true // the destination the client archive mutation uses
		}
		ref, destination, err := w.Store.RuleActionTarget(ctx, w.Account, action.Logical, action.MessageID, role)
		if archive && errors.Is(err, ErrNoDestination) {
			// Gmail archives to All Mail; a generic IMAP account to its Archive folder.
			ref, destination, err = w.Store.RuleActionTarget(ctx, w.Account, action.Logical, action.MessageID, provider.SpecialUseArchive)
			if errors.Is(err, ErrNoDestination) {
				ref, destination, err = w.createArchive(ctx, action, err)
			}
		}
		if err != nil {
			return provider.Operation{}, err
		}
		op := provider.Operation{ID: id, Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: ref, Destination: destination, Archive: archive}}
		return op, op.Validate()
	case ActionMarkAsRead:
		ref, _, err := w.Store.RuleActionTarget(ctx, w.Account, action.Logical, action.MessageID, provider.SpecialUseNone)
		if err != nil {
			return provider.Operation{}, err
		}
		op := provider.Operation{ID: id, Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{Ref: ref, Add: []provider.MessageFlag{provider.FlagSeen}}}
		return op, op.Validate()
	}
	return provider.Operation{}, errors.New("rules: unknown action")
}

// createArchive creates the account's missing Archive folder once and looks the
// destination up again. Only an account that gets no folder (archivefolder.ErrRefused,
// or no ensurer) keeps noDestination, so the action is skipped. Any other failure is
// returned: a lane that never ran waits, and other trouble is retried.
func (w *Worker) createArchive(ctx context.Context, action ClaimedAction, noDestination error) (provider.ProviderMessageRef, provider.MailboxRef, error) {
	if w.CreateArchive == nil {
		return provider.ProviderMessageRef{}, provider.MailboxRef{}, noDestination
	}
	if err := w.CreateArchive(ctx, w.Account, action.Logical); err != nil {
		if errors.Is(err, archivefolder.ErrRefused) || errors.Is(err, archivefolder.ErrUnconfigured) {
			return provider.ProviderMessageRef{}, provider.MailboxRef{}, noDestination
		}
		return provider.ProviderMessageRef{}, provider.MailboxRef{}, err
	}
	return w.Store.RuleActionTarget(ctx, w.Account, action.Logical, action.MessageID, provider.SpecialUseArchive)
}

func (w *Worker) finish(ctx context.Context, action ClaimedAction, state ActionState, reason string) bool {
	return w.record(ctx, action, func(record context.Context) error {
		return w.Store.FinishRuleAction(record, w.Account, action, w.Owner, state, reason)
	})
}

func (w *Worker) retryOrFail(ctx context.Context, action ClaimedAction, reason string) bool {
	if action.Attempts >= MaxAttempts {
		return w.finish(ctx, action, StateFailed, reason)
	}
	delay := retryBase << max(action.Attempts, 1) // 10s, 20s, 40s, 80s, 160s
	return w.record(ctx, action, func(record context.Context) error {
		return w.Store.RetryRuleAction(record, w.Account, action, w.Owner, w.now().Add(delay), reason)
	})
}

// record writes a result even while the worker's context is ending, so an outcome
// the provider already gave is not lost to shutdown.
func (w *Worker) record(ctx context.Context, action ClaimedAction, write func(context.Context) error) bool {
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	if err := write(record); err != nil {
		slog.Warn("node rules worker", "action", string(action.Action), "error_class", "record_failed")
		return false
	}
	return true
}

// operationID is stable per (account, mailbox, message, action), so a retry of one
// decision is recognisable as the same operation.
func operationID(account identity.AccountID, action ClaimedAction) string {
	sum := sha256.Sum256([]byte(account.String() + "\x00" + string(action.Logical.Bytes()) + "\x00" + action.MessageID + "\x00" + string(action.Action)))
	return "rule-" + hex.EncodeToString(sum[:16])
}
