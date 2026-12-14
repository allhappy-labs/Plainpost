package ingest

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type ActionKind string

const (
	ActionMove    ActionKind = "move"
	ActionSetSeen ActionKind = "set_seen"

	maxActionAttempts = 6
	actionLease       = 2 * time.Minute
	actionTick        = 2 * time.Second
	actionClaimLimit  = 16

	// minActionDeferral and maxActionDeferralDelay bound the wait after the mailbox lane was
	// unavailable (the runtime stopping or not ready, the session owner replaced): nothing
	// reached the provider, so no attempt is used. The wait grows with the time already
	// waited, from 30 s to 5 min.
	minActionDeferral      = 30 * time.Second
	maxActionDeferralDelay = 5 * time.Minute
	// maxActionDeferral bounds that waiting, from the first deferral since the last real
	// provider try: an action still unrunnable a day later fails, like a rule decision.
	maxActionDeferral = 24 * time.Hour
)

var ErrMailboxUnavailable = errors.New("mailbox session lane is unavailable")

// BulkMailSource is the source of every move a bulk mail job queues (bulkmail.ActionSource).
// Those moves have their own worker (BulkActionWorker), on the lane's background class.
const BulkMailSource = "bulk_mail"

// ActionClass selects which queued actions a claim takes.
type ActionClass int

const (
	// AllActions is every source (the tenant erase's drain).
	AllActions ActionClass = iota
	// ForegroundActions is every source but bulk mail: rules, snooze, follow-ups.
	ForegroundActions
	// BulkMailActions is only the bulk mail jobs' moves.
	BulkMailActions
)

// Action is one Node-originated provider change (a rule moving mail to Junk,
// snooze moving a thread back). Send is not an action: scheduled send runs the
// draft send path on the same lane.
type Action struct {
	AccountID       string
	MailboxID       string // logical mailbox (identity.EncodeLogicalMailboxID spelling)
	MessageID       string
	Kind            ActionKind
	DestinationPath string // move: a mailbox path the Node published (mirror coordinates)
	DestinationRole string // move: inbox | junk | trash | archive | all
	Seen            bool   // set_seen
	Source          string // the owning feature, e.g. "rules"
	SourceRef       string // the feature's own reference (rule ID, snooze ID)
}

var actionRoles = map[string]provider.SpecialUse{
	"inbox": provider.SpecialUseInbox, "junk": provider.SpecialUseJunk, "trash": provider.SpecialUseTrash,
	"archive": provider.SpecialUseAll, "all": provider.SpecialUseAll,
}

func (a Action) validate() error {
	if a.MessageID == "" || a.Source == "" || len(a.Source) > 64 || len(a.SourceRef) > 256 {
		return errors.New("ingest action is invalid")
	}
	switch a.Kind {
	case ActionMove:
		if (a.DestinationPath == "") == (a.DestinationRole == "") {
			return errors.New("ingest move needs exactly one destination")
		}
		if _, ok := actionRoles[a.DestinationRole]; a.DestinationRole != "" && !ok {
			return errors.New("ingest move role is unknown")
		}
	case ActionSetSeen:
	default:
		return errors.New("ingest action kind is unknown")
	}
	return nil
}

// ActionQueue is the platform's Node-originated provider work.
//   - Enqueue records an Action inside the caller's transaction (an ingest hook's
//     savepoint, a scheduler observer's transaction); the ActionWorker runs it later.
//   - Run executes one provider operation now, on the mailbox session lane, for a
//     feature that keeps its own durable table (rules).
//
// Node-originated work never enters node_operations: that journal is the
// clients' per-mailbox head-of-line queue, and a Node row there would block
// client mutations with ErrInProgress.
type ActionQueue struct {
	Lane MailboxLane // required by Run; Enqueue needs none
}

// Run applies op on the logical mailbox's session lane (owner.WithMutation +
// session.Apply), exactly as CalendarMailDelivery.Submit does.
func (q ActionQueue) Run(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, op provider.Operation) (provider.OperationOutcome, error) {
	if q.Lane == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) {
		return provider.OperationOutcome{}, ErrMailboxUnavailable
	}
	var outcome provider.OperationOutcome
	err := q.Lane(ctx, account, logical, func(session provider.ProviderSession) error {
		var applyErr error
		outcome, applyErr = session.Apply(ctx, op)
		return applyErr
	})
	return outcome, err
}

func (ActionQueue) Enqueue(ctx context.Context, tx Tx, action Action) (string, error) {
	if err := action.validate(); err != nil {
		return "", err
	}
	account, err := identity.ParseAccountID(action.AccountID)
	if err != nil {
		return "", err
	}
	mailbox, err := identity.ParseLogicalMailboxID(action.MailboxID)
	if err != nil {
		return "", err
	}
	id := uuid.NewString()
	var path, role, seen any
	if action.DestinationPath != "" {
		path = action.DestinationPath
	}
	if action.DestinationRole != "" {
		role = action.DestinationRole
	}
	if action.Kind == ActionSetSeen {
		seen = action.Seen
	}
	_, err = tx.Exec(ctx, `INSERT INTO node_ingest_actions(account_id,id,logical_mailbox,message_id,kind,destination_path,destination_role,seen,source,source_ref) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		account.String(), id, mailbox.Bytes(), action.MessageID, string(action.Kind), path, role, seen, action.Source, action.SourceRef)
	return id, err
}

// MailboxLane runs fn on the logical mailbox's provider session, on its
// mutation lane (session.Owner.WithMutation), as CalendarMailDelivery does.
type MailboxLane func(ctx context.Context, account identity.AccountID, mailbox identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error

type ClaimedAction struct {
	ID       string
	Account  identity.AccountID
	Mailbox  identity.LogicalMailboxID
	Action   Action
	Attempts int
	Owner    string
	// DeferredSince is when the action first waited for an unavailable lane since its last
	// real provider try; zero when it never waited.
	DeferredSince time.Time
}

type ActionOutcome struct {
	State       string // done | pending (retry) | deferred (lane unavailable; no attempt used) | failed
	NextAttempt time.Time
	Reason      string
	// DeferredSince is a deferred outcome's first deferral, kept across deferrals.
	DeferredSince time.Time
}

type ActionStore interface {
	ClaimIngestActions(ctx context.Context, owner string, now time.Time, lease time.Duration, limit int, class ActionClass) ([]ClaimedAction, error)
	FinishIngestAction(ctx context.Context, claim ClaimedAction, outcome ActionOutcome) error
}

type ActionResolver interface {
	ResolveNodeActionMessage(ctx context.Context, account identity.AccountID, mailbox identity.LogicalMailboxID, messageID string) (provider.ProviderMessageRef, error)
	ResolveNodeActionMailboxPath(ctx context.Context, account identity.AccountID, mailbox identity.LogicalMailboxID, path string) (provider.MailboxRef, error)
	ResolveNodeActionSpecialUse(ctx context.Context, account identity.AccountID, mailbox identity.LogicalMailboxID, role provider.SpecialUse) (provider.MailboxRef, error)
}

type ActionWorker struct {
	Store    ActionStore
	Resolver ActionResolver
	Lane     MailboxLane
	Owner    string
	// Class is the actions it claims; the zero value is every source.
	Class ActionClass
	Now   func() time.Time
	Log   func(source, code string)
	// Wake, in multi mode, is the tenant's wake of this class from the due-work
	// dispatcher: Run passes at start, on each wake (at most every actionTick)
	// and at the safety interval. Nil: a pass every actionTick.
	Wake *duework.Signal
	// AfterMoves, when set, is told after a pass which mailboxes its applied moves took messages out of, each
	// once per account: an incremental pass does not see a message leave a mailbox, so without a reconcile the
	// projection kept a snoozed message in its folder until the quiet-minute one (NS-4). The rules worker and
	// the client's own moves ask for the same. It must not block.
	AfterMoves func(account identity.AccountID, sources []provider.MailboxRef)
}

func (w *ActionWorker) now() time.Time {
	if w.Now != nil {
		return w.Now().UTC()
	}
	return time.Now().UTC()
}

// Run is Start that returns once the worker stopped.
func (w *ActionWorker) Run(ctx context.Context) error {
	<-w.Start(ctx)
	return nil
}

// Start runs the worker's passes (duework.Loop) until ctx ends; the channel is
// closed once it stopped. No goroutine waits between passes.
func (w *ActionWorker) Start(ctx context.Context) <-chan struct{} {
	return duework.Loop{Wake: w.Wake, Gap: actionTick}.Start(ctx, safego.Pass(safego.Actions, func(ctx context.Context) time.Duration {
		if err := w.RunOnce(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("node action worker", "error_class", "run_failed")
		}
		return 0
	}))
}

func (w *ActionWorker) RunOnce(ctx context.Context) error {
	if w == nil || w.Store == nil || w.Resolver == nil || w.Lane == nil || w.Owner == "" {
		return errors.New("node action worker is not configured")
	}
	claims, err := w.Store.ClaimIngestActions(ctx, w.Owner, w.now(), actionLease, actionClaimLimit, w.Class)
	if err != nil {
		return err
	}
	var joined error
	var accounts []identity.AccountID
	moved := map[identity.AccountID][]provider.MailboxRef{}
	for _, claim := range claims {
		result := w.perform(ctx, claim)
		if source, ok := result.movedFrom(); ok && !slices.ContainsFunc(moved[claim.Account], func(seen provider.MailboxRef) bool {
			return seen.Logical == source.Logical && seen.Provider.ID == source.Provider.ID
		}) {
			if len(moved[claim.Account]) == 0 {
				accounts = append(accounts, claim.Account)
			}
			moved[claim.Account] = append(moved[claim.Account], source)
		}
		joined = errors.Join(joined, w.finish(ctx, claim, result))
	}
	if w.AfterMoves != nil {
		// The moves already happened, so this runs even while the context ends.
		for _, account := range accounts {
			w.AfterMoves(account, moved[account])
		}
	}
	return joined
}

// finish records claim's outcome from result, even after ctx ended.
func (w *ActionWorker) finish(ctx context.Context, claim ClaimedAction, result performResult) error {
	outcome := w.outcome(claim, result)
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := w.Store.FinishIngestAction(record, claim, outcome)
	if w.Log != nil && outcome.State == "failed" {
		w.Log(claim.Action.Source, outcome.Reason)
	}
	return err
}

type performResult struct {
	outcome provider.OperationOutcome
	err     error
	// source is the mailbox a move's message was in.
	source *provider.MailboxRef
}

// movedFrom is the mailbox an applied move took its message out of.
func (result performResult) movedFrom() (provider.MailboxRef, bool) {
	if result.err != nil || result.outcome.State != provider.OutcomeApplied || result.source == nil {
		return provider.MailboxRef{}, false
	}
	return *result.source, true
}

func (w *ActionWorker) perform(ctx context.Context, claim ClaimedAction) performResult {
	op, err := w.resolve(ctx, claim)
	if err != nil {
		return performResult{err: err}
	}
	result := w.run(ctx, claim, op)
	if op.Kind == provider.OperationMove && op.Move != nil {
		source := op.Move.Ref.Mailbox
		result.source = &source
	}
	return result
}

// workerName is the worker's label for a recovered panic.
func (w *ActionWorker) workerName() string {
	if w.Class == BulkMailActions {
		return safego.BulkActions
	}
	return safego.Actions
}

// run applies claim's resolved operation on the lane. A panic (the provider's reply) is
// the claim's failure: it took an attempt when claimed, so it is retried on the backoff
// and fails after maxActionAttempts instead of looping (OPS-2).
func (w *ActionWorker) run(ctx context.Context, claim ClaimedAction, op provider.Operation) performResult {
	var outcome provider.OperationOutcome
	err := safego.Call(w.workerName(), func() error {
		var err error
		outcome, err = ActionQueue{Lane: w.Lane}.Run(ctx, claim.Account, claim.Mailbox, op)
		return err
	})
	return performResult{outcome: outcome, err: err}
}

// resolve is claim's provider operation, or its failure when resolving it panicked
// (counted like run's).
func (w *ActionWorker) resolve(ctx context.Context, claim ClaimedAction) (op provider.Operation, err error) {
	defer safego.Catch(w.workerName(), &err)
	return w.resolveOperation(ctx, claim)
}

// resolveOperation is claim's provider operation: its message's ref and, for a move, its destination
// (a published path, or a role; archive is All Mail on Gmail, else the Archive folder).
func (w *ActionWorker) resolveOperation(ctx context.Context, claim ClaimedAction) (provider.Operation, error) {
	ref, err := w.Resolver.ResolveNodeActionMessage(ctx, claim.Account, claim.Mailbox, claim.Action.MessageID)
	if err != nil {
		return provider.Operation{}, err
	}
	op := provider.Operation{ID: "node-action-" + claim.ID}
	switch claim.Action.Kind {
	case ActionMove:
		var destination provider.MailboxRef
		if claim.Action.DestinationPath != "" {
			destination, err = w.Resolver.ResolveNodeActionMailboxPath(ctx, claim.Account, claim.Mailbox, claim.Action.DestinationPath)
		} else {
			destination, err = w.Resolver.ResolveNodeActionSpecialUse(ctx, claim.Account, claim.Mailbox, actionRoles[claim.Action.DestinationRole])
			if claim.Action.DestinationRole == "archive" && errors.Is(err, mail.ErrNotFound) && !errors.Is(err, mail.ErrMailboxNotObserved) {
				// Gmail archives to All Mail; a generic IMAP account to its Archive folder.
				destination, err = w.Resolver.ResolveNodeActionSpecialUse(ctx, claim.Account, claim.Mailbox, provider.SpecialUseArchive)
			}
		}
		if err != nil {
			return provider.Operation{}, err
		}
		op.Kind, op.Move = provider.OperationMove, &provider.MoveOperation{Ref: ref, Destination: destination, Archive: claim.Action.DestinationRole == "archive"}
	case ActionSetSeen:
		flags := &provider.SetFlagsOperation{Ref: ref}
		if claim.Action.Seen {
			flags.Add = []provider.MessageFlag{provider.FlagSeen}
		} else {
			flags.Remove = []provider.MessageFlag{provider.FlagSeen}
		}
		op.Kind, op.SetFlags = provider.OperationSetFlags, flags
	}
	return op, nil
}

func (w *ActionWorker) outcome(claim ClaimedAction, result performResult) ActionOutcome {
	switch {
	case result.err == nil && result.outcome.State == provider.OutcomeApplied:
		return ActionOutcome{State: "done"}
	case result.err == nil:
		return ActionOutcome{State: "failed", Reason: string(result.outcome.Code)}
	case errors.Is(result.err, ErrMailboxUnavailable), errors.Is(result.err, mail.ErrMailboxNotObserved):
		// The lane never ran the operation (MailboxLane's contract), or the destination
		// exists but its first sync has not observed it yet, so nothing reached the
		// provider: the action waits without using an attempt, for up to a day.
		now := w.now()
		since := claim.DeferredSince
		if since.IsZero() {
			since = now
		}
		waited := now.Sub(since)
		if waited > maxActionDeferral {
			return ActionOutcome{State: "failed", Reason: "mailbox_unavailable"}
		}
		return ActionOutcome{State: "deferred", NextAttempt: now.Add(actionDeferralDelay(waited)), Reason: boundedActionReason(result.err), DeferredSince: since}
	case errors.Is(result.err, mail.ErrNotFound):
		// The message (or destination) is gone: nothing is left to act on.
		return ActionOutcome{State: "done", Reason: "not_found"}
	case claim.Attempts >= maxActionAttempts:
		return ActionOutcome{State: "failed", Reason: boundedActionReason(result.err)}
	default:
		delay := 30 * time.Second << (claim.Attempts - 1)
		if delay > time.Hour || delay <= 0 {
			delay = time.Hour
		}
		return ActionOutcome{State: "pending", NextAttempt: w.now().Add(delay), Reason: boundedActionReason(result.err)}
	}
}

// actionDeferralDelay is the wait before a deferred action tries the lane again: a quarter of
// the time it already waited, between 30 s and 5 min.
func actionDeferralDelay(waited time.Duration) time.Duration {
	return min(max(waited/4, minActionDeferral), maxActionDeferralDelay)
}

func boundedActionReason(err error) string {
	reason := err.Error()
	if len(reason) > 512 {
		reason = strings.ToValidUTF8(reason[:512], "")
	}
	return reason
}
