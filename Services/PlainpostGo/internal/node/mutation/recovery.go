package mutation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ErrObservationUnavailable marks an observer failure that says nothing about
// the provider effect, such as a mailbox whose sync is durably blocked or
// still in backoff. Recovery treats it like provider I/O failure: not
// observed.
var ErrObservationUnavailable = errors.New("mutation recovery observation is unavailable")

// observationUnavailable reports whether an observer error only means the
// provider could not be read right now (for example DNS not yet up while the
// Node boots). Such an error is "not observed": an uncertain head then does
// not block and a reconciling head follows its window, instead of the error
// failing the whole runtime. Database, conflict and invalid-state errors stay
// fatal, and so does the recovery context ending.
func observationUnavailable(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	var providerErr *provider.ProviderError
	return errors.As(err, &providerErr) || errors.Is(err, provider.ErrClosed) || errors.Is(err, ErrObservationUnavailable)
}

// ErrRecoveryBlocked means the supervisor has deliberately retained a durable
// head because authoritative Gmail/Sent/Drafts evidence is inconclusive. It is
// never permission to replay the provider command or accept a later head.
var ErrRecoveryBlocked = errors.New("mutation recovery is awaiting authoritative provider observation")

// ErrNotApplied is an observer's finding for a move or a delete whose answer was lost: at an authoritative
// checkpoint the message is still in its source (and, for a move, not in the destination), so the change did not
// happen. Recovery puts it back to pending (unappliedRequeuer) and it runs again, instead of ending conflicted once
// its window has passed (NS-2).
var ErrNotApplied = errors.New("the move or delete was not applied")

// unappliedRequeuer is the journal's reconciling-to-pending write for a move or a delete proved not to have
// happened; *postgres.Repository implements it. A store without it leaves such a head to its window, as before.
type unappliedRequeuer interface {
	RequeueUnapplied(context.Context, identity.AccountID, string, [32]byte, time.Time) (mail.OperationJournal, error)
}

// RecoveryObserver supplies only already-observed provider truth. It has no
// method that can submit, append, move, delete, or otherwise change provider
// mail: recovery must not turn missing evidence into a blind retry.
type RecoveryObserver interface {
	ObserveOperation(context.Context, mail.OperationJournal) (provider.OperationOutcome, bool, error)
	ObserveDraft(context.Context, mail.Draft) (mail.Draft, bool, error)
}

// DraftExecution is a deliberately narrow provider side-effect plan. Started
// is first persisted with a reconciling state, so a crash before or during
// ApplyDraft has one unambiguous recovery path: authoritative Drafts
// observation, never a blind replay.
type DraftExecution struct {
	Started   mail.Draft
	Operation provider.Operation
}

// DraftExecutor is implemented only by the production Gmail observer. The
// supervisor owns the lifecycle; this adapter merely selects the actual Drafts
// view and enters the already-shared Task 4 session lane.
type DraftExecutor interface {
	PrepareDraft(context.Context, mail.Draft) (DraftExecution, bool, error)
	ApplyDraft(context.Context, provider.Operation) (provider.OperationOutcome, error)
}

type recoveryStore interface {
	ListDurableRecoveryHeadPage(context.Context, identity.AccountID, *mail.RecoveryHeadCursor, int) (mail.OperationRecoveryHeadPage, error)
	RecoverDurableOperation(context.Context, identity.AccountID, string, [32]byte, time.Time) (mail.OperationJournal, error)
	ResolveDurableOperation(context.Context, identity.AccountID, string, [32]byte, mail.OperationState, []byte, string, vocabulary.SentCopyState) (mail.OperationJournal, error)
	ExpireUnresolvedOperation(context.Context, identity.AccountID, string, [32]byte, time.Time) (mail.OperationJournal, error)
	FinalizeDraftChild(context.Context, identity.AccountID, mail.OperationJournal, string, provider.OperationOutcome, []byte, time.Time) (mail.OperationJournal, error)
	ReadDraft(context.Context, identity.AccountID, mail.DraftID) (mail.Draft, error)
	ReadDurableDraftRecoveryHead(context.Context, identity.AccountID, mail.DraftID) (mail.Draft, bool, error)
	ListDurableDraftRecoveryHeadPage(context.Context, identity.AccountID, *mail.RecoveryHeadCursor, int) (mail.DraftRecoveryHeadPage, error)
	SaveDraft(context.Context, identity.AccountID, mail.Draft, uint64) error
}

const (
	maximumRecoveryHeads            = 256
	maximumRecoveryLogicalMailboxes = 4096
	maximumRecoveryPages            = (maximumRecoveryLogicalMailboxes + maximumRecoveryHeads - 1) / maximumRecoveryHeads
)

// Supervisor owns restart recovery for one account. It scans durable rows,
// repairs only the local pre-I/O/reconciliation boundary, consumes
// authoritative observer evidence, and otherwise fails closed before callers
// can issue newer provider mutations.
type Supervisor struct {
	store    recoveryStore
	account  identity.AccountID
	observer RecoveryObserver
	now      func() time.Time
	// quarantineLogged keeps one warning per held head per process, so a
	// recovery retry every few minutes does not repeat it.
	quarantineLogged sync.Map
}

// NewSupervisor constructs the production recovery gate over the node
// repository. The observer is required explicitly because neither opaque
// canonical bytes nor absence from a local cache is authority to resend.
func NewSupervisor(repository *postgres.Repository, account identity.AccountID, observer RecoveryObserver) (*Supervisor, error) {
	if repository == nil {
		return nil, ErrInvalidRequest
	}
	return newSupervisor(repository, account, observer, time.Now)
}

func newSupervisor(store recoveryStore, account identity.AccountID, observer RecoveryObserver, now func() time.Time) (*Supervisor, error) {
	if store == nil || account.IsZero() || observer == nil || now == nil {
		return nil, ErrInvalidRequest
	}
	return &Supervisor{store: store, account: account, observer: observer, now: now}, nil
}

// Recover implements the sync supervisor gate. It is intentionally bounded
// and provider-read-only: provider-started work reaches reconciliation first,
// and only independently observed truth can terminally resolve it.
func (supervisor *Supervisor) Recover(ctx context.Context) error {
	if supervisor == nil || ctx == nil {
		return ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	operationBlocked, operationHeld, err := supervisor.recoverOperationHeads(ctx)
	if err != nil {
		return err
	}
	draftBlocked, draftHeld, err := supervisor.recoverDraftHeads(ctx)
	if err != nil {
		return err
	}
	if held := append(operationHeld, draftHeld...); len(held) != 0 {
		// A head that could not be processed holds only its own mailbox's
		// queue. It is a barrier like any other, retried on the next pass;
		// its cause stays visible to errors.Is.
		return fmt.Errorf("%w: %w", ErrRecoveryBlocked, errors.Join(held...))
	}
	if operationBlocked || draftBlocked {
		return ErrRecoveryBlocked
	}
	return nil
}

// holdHead records a head that failed for its own reasons (a conflict, an
// invalid state, a store error while resolving it). It is logged once per
// process and held for this pass; the other mailboxes' heads continue.
func (supervisor *Supervisor) holdHead(subject, id string, err error) error {
	if _, logged := supervisor.quarantineLogged.LoadOrStore(subject+"\x00"+id, struct{}{}); !logged {
		slog.Warn("sync node durable recovery holds one mailbox's head; other mailboxes continue", "subject", subject, "error", err)
	}
	return err
}

// RecoverDraft advances only one exact generic draft-recovery head. It is the
// mutation cleanup handoff after a signed child has already terminalized and
// released ownership; unlike Recover, it never scans or repairs unrelated
// operation heads that may be inside a live provider callback.
func (supervisor *Supervisor) RecoverDraft(ctx context.Context, id mail.DraftID) error {
	if supervisor == nil || ctx == nil || id.Validate() != nil {
		return ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	draft, ready, err := supervisor.store.ReadDurableDraftRecoveryHead(ctx, supervisor.account, id)
	if err != nil {
		return mapJournalError(err)
	}
	if !ready {
		return ErrRecoveryBlocked
	}
	resolved, err := supervisor.recoverDraft(ctx, draft)
	if err != nil {
		return err
	}
	if !resolved {
		return ErrRecoveryBlocked
	}
	return nil
}

// recoveryHeadPage is the shared keyset shape used by operation and draft
// recovery. The concrete mail page types remain closed at their storage
// boundaries; this small adapter only owns the common bounded traversal.
type recoveryHeadPage[T any] struct {
	Heads     []T
	Next      *mail.RecoveryHeadCursor
	Exhausted bool
}

// recoverBoundedHeads resolves one FIFO head per logical mailbox on each
// pass. A logical mailbox may expose exactly maximumRecoveryHeads successors. After
// resolving the final permitted successor it performs one read-only empty-page
// probe: an empty page proves exhaustion, while any further head fails closed
// before another provider observation can occur. A head whose recovery fails
// for its own reasons is held (returned in held) without stopping the pass;
// only a listing failure or the recovery context ending returns err.
func recoverBoundedHeads[T any](ctx context.Context, subject string, list func(context.Context, *mail.RecoveryHeadCursor, int) (recoveryHeadPage[T], error), recover func(context.Context, T) (advanced bool, blocked bool, err error), hold func(T, error) error) (bool, []error, error) {
	var held []error
	heldHeads := make(map[int]struct{})
	for round := 0; ; round++ {
		pageCount := 0
		var after *mail.RecoveryHeadCursor
		processed := false
		advanced := false
		blocked := false
		position := 0
		for {
			if pageCount >= maximumRecoveryPages {
				return false, held, fmt.Errorf("%w: %s recovery exceeds configured logical mailbox bound", ErrRecoveryBlocked, subject)
			}
			page, err := list(ctx, after, maximumRecoveryHeads)
			if err != nil {
				return false, held, err
			}
			pageCount++
			if round == maximumRecoveryHeads && len(page.Heads) != 0 {
				return false, held, fmt.Errorf("%w: %s recovery exceeds configured head bound", ErrRecoveryBlocked, subject)
			}
			for _, head := range page.Heads {
				processed = true
				headAdvanced, headBlocked, err := recover(ctx, head)
				if err != nil {
					if ctx.Err() != nil {
						return false, held, ctx.Err()
					}
					if _, already := heldHeads[position]; !already {
						heldHeads[position] = struct{}{}
						held = append(held, hold(head, err))
					}
					headBlocked = true
				}
				position++
				advanced = advanced || headAdvanced
				blocked = blocked || headBlocked
			}
			if page.Exhausted {
				break
			}
			next := *page.Next
			after = &next
		}
		if round == maximumRecoveryHeads {
			return false, held, nil
		}
		if blocked {
			return true, held, nil
		}
		if !processed || !advanced {
			return false, held, nil
		}
	}
}

// recoverOperationHeads traverses every keyset page of one durable FIFO head
// per logical mailbox. A completed head can expose a successor, so it makes
// bounded passes until no successor remains; an unresolved head returns the
// explicit startup barrier rather than silently admitting workers.
func (supervisor *Supervisor) recoverOperationHeads(ctx context.Context) (bool, []error, error) {
	return recoverBoundedHeads(ctx, "operation", func(ctx context.Context, after *mail.RecoveryHeadCursor, limit int) (recoveryHeadPage[mail.OperationJournal], error) {
		page, err := supervisor.store.ListDurableRecoveryHeadPage(ctx, supervisor.account, after, limit)
		if err != nil {
			return recoveryHeadPage[mail.OperationJournal]{}, mapJournalError(err)
		}
		if err := page.Validate(); err != nil {
			return recoveryHeadPage[mail.OperationJournal]{}, ErrConflict
		}
		return recoveryHeadPage[mail.OperationJournal]{Heads: page.Heads, Next: page.Next, Exhausted: page.Exhausted}, nil
	}, supervisor.recoverOperationHead, func(entry mail.OperationJournal, err error) error {
		return supervisor.holdHead("operation", entry.ID, err)
	})
}

func (supervisor *Supervisor) recoverOperationHead(ctx context.Context, entry mail.OperationJournal) (bool, bool, error) {
	repaired, err := supervisor.store.RecoverDurableOperation(ctx, supervisor.account, entry.ID, entry.Digest, supervisor.now().UTC())
	if err != nil {
		return false, false, mapJournalError(err)
	}
	if repaired.State.Terminal() && !(repaired.State == mail.OperationDeliveryUncertain && !repaired.Reconciled) {
		// A current durable writer epoch may prove a pre-provider receipt stale
		// during restart. The repository atomically finalized its child/draft
		// before returning this terminal row, so it releases this head without
		// opaque canonical replay or a generic draft executor.
		return repaired.State != entry.State, false, nil
	}
	if !repaired.DraftChild.Empty() {
		return supervisor.recoverDraftChild(ctx, entry, repaired)
	}
	switch repaired.State {
	case mail.OperationPending:
		// A process died before any provider start marker. The row is safe to
		// retry only through a later verified Apply, never from recovery's
		// opaque canonical bytes; preserve FIFO by holding this head. The
		// repository has already resolved it if this process observed it as
		// the mailbox head for mail.UnstartedHeadWindow.
		return repaired.State != entry.State, true, nil
	case mail.OperationExecuting:
		// The repository leaves a row with a live execution lease taken in
		// this process untouched: its executor may be inside the provider
		// call. Hold the head until that executor finishes or its lease
		// expires. A lease left by another, dead process was already repaired.
		return false, true, nil
	case mail.OperationReconciling, mail.OperationDeliveryUncertain:
		outcome, observed, err := supervisor.observer.ObserveOperation(ctx, repaired)
		if errors.Is(err, ErrNotApplied) {
			err, observed = nil, false
			if requeuer, ok := supervisor.store.(unappliedRequeuer); ok && repaired.State == mail.OperationReconciling && (repaired.Kind == provider.OperationMove || repaired.Kind == provider.OperationDelete) {
				if _, err := requeuer.RequeueUnapplied(ctx, supervisor.account, repaired.ID, repaired.Digest, supervisor.now().UTC()); err != nil {
					return false, false, mapJournalError(err)
				}
				// Pending again: it holds its mailbox's queue until its verified Apply runs it, like any
				// head that never reached the provider.
				return true, true, nil
			}
		}
		if err != nil {
			if !observationUnavailable(ctx, err) {
				return false, false, err
			}
			observed = false
		}
		if !observed {
			// Delivery uncertainty is already terminal and therefore never
			// reissued. A reconciling row remains a lane barrier until its
			// reconciliation window elapses.
			if repaired.State == mail.OperationReconciling {
				return supervisor.expireUnobserved(ctx, entry, repaired)
			}
			return repaired.State != entry.State, false, nil
		}
		if err := outcome.ValidateForOperation(repaired.Kind); err != nil {
			return false, false, ErrConflict
		}
		result, err := encodeOutcome(outcome)
		if err != nil {
			return false, false, ErrConflict
		}
		if _, err := supervisor.store.ResolveDurableOperation(ctx, supervisor.account, repaired.ID, repaired.Digest, journalState(outcome.State), result, outcome.ProviderReference, outcome.SentCopy); err != nil {
			return false, false, mapJournalError(err)
		}
		return true, false, nil
	default:
		return false, false, ErrConflict
	}
}

// expireUnobserved resolves an unobserved reconciling head once its
// mail.OperationReconciliationWindow has elapsed; before that it stays a
// barrier. The repository couples a draft child's draft transition.
func (supervisor *Supervisor) expireUnobserved(ctx context.Context, before, entry mail.OperationJournal) (bool, bool, error) {
	expired, err := supervisor.store.ExpireUnresolvedOperation(ctx, supervisor.account, entry.ID, entry.Digest, supervisor.now().UTC())
	if err != nil {
		return false, false, mapJournalError(err)
	}
	if expired.State.Terminal() {
		return true, false, nil
	}
	return entry.State != before.State, true, nil
}

// recoverDraftChild is the only restart owner for a signed draft receipt.
// It observes durable provider truth and feeds that outcome through the same
// transaction that finalizes the draft and child. It never invokes the legacy
// DraftExecutor, which is intentionally reserved for unowned draft lifecycle
// work.
func (supervisor *Supervisor) recoverDraftChild(ctx context.Context, before, entry mail.OperationJournal) (bool, bool, error) {
	switch entry.State {
	case mail.OperationPending:
		// This includes the crash after prepare but before MarkProviderStarted.
		// The exact signed Apply retry owns the next step; generic draft recovery
		// is filtered by the active receipt.
		return entry.State != before.State, true, nil
	case mail.OperationExecuting:
		// A live execution lease: see recoverOperationHead.
		return false, true, nil
	case mail.OperationReconciling, mail.OperationDeliveryUncertain:
		outcome, observed, err := supervisor.observeDraftChild(ctx, entry)
		if err != nil {
			if !observationUnavailable(ctx, err) {
				return false, false, err
			}
			observed = false
		}
		if !observed {
			if entry.State == mail.OperationReconciling {
				return supervisor.expireUnobserved(ctx, before, entry)
			}
			// Unobserved delivery uncertainty is terminal and never resent. Like
			// an ordinary submission, it stays resolvable by a later observation
			// without holding the account's recovery barrier.
			return entry.State != before.State, false, nil
		}
		if err := outcome.ValidateForOperation(entry.Kind); err != nil {
			return false, false, ErrConflict
		}
		result, err := encodeOutcome(outcome)
		if err != nil {
			return false, false, ErrConflict
		}
		// The repository matches the immutable record identity; the current
		// state/lease columns are not part of it.
		if _, err := supervisor.store.FinalizeDraftChild(ctx, supervisor.account, journalRecordIdentity(entry), "", outcome, result, supervisor.now().UTC()); err != nil {
			return false, false, mapJournalError(err)
		}
		return true, false, nil
	default:
		return false, false, ErrConflict
	}
}

func (supervisor *Supervisor) observeDraftChild(ctx context.Context, entry mail.OperationJournal) (provider.OperationOutcome, bool, error) {
	switch entry.DraftChild.Action {
	case mail.DraftMutationSave, mail.DraftMutationDelete:
		current, err := supervisor.store.ReadDraft(ctx, supervisor.account, entry.DraftChild.DraftID)
		if err != nil {
			return provider.OperationOutcome{}, false, mapJournalError(err)
		}
		observed, found, err := supervisor.observer.ObserveDraft(ctx, current)
		if err != nil || !found {
			return provider.OperationOutcome{}, found, err
		}
		return observedDraftChildOutcome(current, observed, entry.DraftChild)
	case mail.DraftMutationSend:
		return supervisor.observer.ObserveOperation(ctx, entry)
	default:
		return provider.OperationOutcome{}, false, ErrConflict
	}
}

func observedDraftChildOutcome(current, observed mail.Draft, evidence mail.DraftChildEvidence) (provider.OperationOutcome, bool, error) {
	if observed.ID != current.ID || observed.LogicalMailbox != current.LogicalMailbox || observed.Revision != current.Revision+1 {
		return provider.OperationOutcome{}, false, ErrConflict
	}
	switch evidence.Action {
	case mail.DraftMutationSave:
		if current.SyncState != mail.DraftAppendPending || observed.ProviderRef == nil || observed.ProviderRef.Mailbox != evidence.AppendDestination || (observed.SyncState != mail.DraftAppended && observed.SyncState != mail.DraftDeletePending) {
			return provider.OperationOutcome{}, false, ErrConflict
		}
		return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, DestinationRawID: observed.ProviderRef.RawID, SentCopy: provider.SentCopyNotApplicable}, true, nil
	case mail.DraftMutationDelete:
		if current.SyncState != mail.DraftDeletePending || current.ProviderRef == nil || current.PreviousProviderRef != nil || current.DeletedAt == nil || observed.SyncState != mail.DraftDeleted || observed.DeletedAt == nil || !sameDraftReference(observed.ProviderRef, current.ProviderRef) {
			return provider.OperationOutcome{}, false, ErrConflict
		}
		return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, true, nil
	default:
		return provider.OperationOutcome{}, false, ErrConflict
	}
}

func (supervisor *Supervisor) recoverDraftHeads(ctx context.Context) (bool, []error, error) {
	return recoverBoundedHeads(ctx, "draft", func(ctx context.Context, after *mail.RecoveryHeadCursor, limit int) (recoveryHeadPage[mail.Draft], error) {
		page, err := supervisor.store.ListDurableDraftRecoveryHeadPage(ctx, supervisor.account, after, limit)
		if err != nil {
			return recoveryHeadPage[mail.Draft]{}, mapJournalError(err)
		}
		if err := page.Validate(); err != nil {
			return recoveryHeadPage[mail.Draft]{}, ErrConflict
		}
		return recoveryHeadPage[mail.Draft]{Heads: page.Heads, Next: page.Next, Exhausted: page.Exhausted}, nil
	}, func(ctx context.Context, draft mail.Draft) (bool, bool, error) {
		resolved, err := supervisor.recoverDraft(ctx, draft)
		return resolved, !resolved, err
	}, func(draft mail.Draft, err error) error {
		return supervisor.holdHead("draft", string(draft.ID), err)
	})
}

func (supervisor *Supervisor) recoverDraft(ctx context.Context, draft mail.Draft) (bool, error) {
	// One append may lead to one old-ref cleanup delete, hence three durable
	// stages at most: pending -> reconciling -> completion, then the same for
	// replacement cleanup. Exceeding this is corrupt/cyclic state, never a loop.
	for step := 0; step < 4; step++ {
		switch draft.SyncState {
		case mail.DraftAppendPending, mail.DraftDeletePending:
			executor, ok := supervisor.observer.(DraftExecutor)
			if !ok {
				return false, nil
			}
			execution, ready, err := executor.PrepareDraft(ctx, draft)
			if err != nil {
				if observationUnavailable(ctx, err) {
					return false, nil
				}
				return false, err
			}
			if !ready {
				return false, nil
			}
			if err := validateDraftExecution(draft, execution); err != nil {
				return false, fmt.Errorf("validate draft execution %s: %w", draft.ID, err)
			}
			if err := supervisor.store.SaveDraft(ctx, supervisor.account, execution.Started, draft.Revision); err != nil {
				return false, mapJournalError(err)
			}
			outcome, err := executor.ApplyDraft(ctx, execution.Operation)
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				// The durable reconciling marker now owns this ambiguity. Do not
				// issue this APPEND/DELETE again until authoritative observation.
				return false, nil
			}
			if err := outcome.ValidateForOperation(execution.Operation.Kind); err != nil {
				return false, ErrConflict
			}
			next, definitive := completedDraftExecution(execution.Started, execution.Operation, outcome, supervisor.now().UTC())
			if !definitive {
				return false, nil
			}
			if err := supervisor.store.SaveDraft(ctx, supervisor.account, next, execution.Started.Revision); err != nil {
				return false, mapJournalError(err)
			}
			draft = next
		case mail.DraftReconciling:
			next, observed, err := supervisor.observer.ObserveDraft(ctx, draft)
			if err != nil {
				if !observationUnavailable(ctx, err) {
					return false, err
				}
				observed = false
			}
			if !observed {
				return supervisor.expireUnobservedDraft(ctx, draft)
			}
			if err := validateObservedDraftTransition(draft, next); err != nil {
				return false, fmt.Errorf("validate observed draft %s: %w", draft.ID, err)
			}
			if err := supervisor.store.SaveDraft(ctx, supervisor.account, next, draft.Revision); err != nil {
				return false, mapJournalError(err)
			}
			draft = next
		case mail.DraftAppended, mail.DraftDeleted:
			return true, nil
		default:
			return false, ErrConflict
		}
	}
	return false, ErrConflict
}

// expireUnobservedDraft resolves a reconciling draft that no observation
// could settle once mail.NonSubmitReconciliationWindow has passed since its
// reconciling marker was written (the latest moment its APPEND or DELETE can
// have begun). Inside the window it stays a barrier. After it the draft takes
// the conservative state that issues no provider command and never claims an
// effect it did not see:
//   - an uncertain APPEND returns the exact local composition (a provider copy
//     that did land stays as an ordinary message in the Drafts mailbox);
//   - an uncertain replacement cleanup keeps the newly appended ref;
//   - an uncertain delete keeps the tombstone.
func (supervisor *Supervisor) expireUnobservedDraft(ctx context.Context, draft mail.Draft) (bool, error) {
	now := supervisor.now().UTC()
	if draft.UpdatedAt.IsZero() || now.Before(draft.UpdatedAt.Add(mail.NonSubmitReconciliationWindow)) {
		return false, nil
	}
	next := draft.Clone()
	next.Revision++
	next.UpdatedAt = now
	switch {
	case draft.ProviderRef == nil && draft.DeletedAt == nil:
		next.PreviousProviderRef = nil
		next.SyncState = mail.DraftLocal
	case draft.ProviderRef != nil && draft.PreviousProviderRef != nil && draft.DeletedAt == nil:
		next.PreviousProviderRef = nil
		next.SyncState = mail.DraftAppended
	case draft.ProviderRef != nil && draft.PreviousProviderRef == nil && draft.DeletedAt != nil:
		next.SyncState = mail.DraftDeleted
	default:
		return false, ErrConflict
	}
	if err := next.Validate(draft.Revision); err != nil {
		return false, ErrConflict
	}
	if err := supervisor.store.SaveDraft(ctx, supervisor.account, next, draft.Revision); err != nil {
		return false, mapJournalError(err)
	}
	slog.Warn("sync node draft reconciliation window elapsed without provider evidence; the draft was resolved without a provider command", "resolved_state", string(next.SyncState))
	return true, nil
}

func validateDraftExecution(current mail.Draft, execution DraftExecution) error {
	started := execution.Started
	if started.ID != current.ID || started.Revision != current.Revision+1 || started.LogicalMailbox != current.LogicalMailbox || started.SyncState != mail.DraftReconciling {
		return ErrConflict
	}
	if err := execution.Operation.Validate(); err != nil {
		return fmt.Errorf("draft provider operation is invalid: %w", ErrConflict)
	}
	switch current.SyncState {
	case mail.DraftAppendPending:
		if execution.Operation.Kind != provider.OperationAppend || execution.Operation.Append == nil || execution.Operation.Append.Purpose != provider.AppendDraft {
			return ErrConflict
		}
		if !sameDraftAppend(current, execution.Operation.Append) || started.ProviderRef != nil || !sameDraftReference(started.PreviousProviderRef, current.PreviousProviderRef) || started.DeletedAt != nil {
			return ErrConflict
		}
	case mail.DraftDeletePending:
		target := current.ProviderRef
		if current.PreviousProviderRef != nil {
			target = current.PreviousProviderRef
		}
		if target == nil || execution.Operation.Kind != provider.OperationDelete || execution.Operation.Delete == nil || execution.Operation.Delete.Ref.Mailbox.Logical != current.LogicalMailbox || execution.Operation.Delete.Ref.Mailbox.Provider != target.Mailbox || execution.Operation.Delete.Ref.RawID != target.RawID || !sameDraftReference(started.ProviderRef, current.ProviderRef) || !sameDraftReference(started.PreviousProviderRef, current.PreviousProviderRef) || !sameDraftTime(started.DeletedAt, current.DeletedAt) {
			return ErrConflict
		}
	default:
		return ErrConflict
	}
	return nil
}

func completedDraftExecution(started mail.Draft, operation provider.Operation, outcome provider.OperationOutcome, now time.Time) (mail.Draft, bool) {
	if outcome.State != provider.OutcomeApplied {
		// A definitive rejection proves no desired provider mutation occurred;
		// retain the reconciling marker for authoritative observation instead of
		// guessing whether a provider might have applied it despite its response.
		return mail.Draft{}, false
	}
	next := started.Clone()
	next.Revision++
	next.UpdatedAt = now
	switch operation.Kind {
	case provider.OperationAppend:
		if operation.Append == nil || outcome.DestinationRawID == "" {
			return mail.Draft{}, false
		}
		next.ProviderRef = &mail.DraftProviderReference{Mailbox: operation.Append.Destination.Provider, RawID: outcome.DestinationRawID}
		if next.PreviousProviderRef != nil {
			next.SyncState = mail.DraftDeletePending
		} else {
			next.SyncState = mail.DraftAppended
		}
		return next, true
	case provider.OperationDelete:
		if operation.Delete == nil {
			return mail.Draft{}, false
		}
		if next.PreviousProviderRef != nil {
			next.PreviousProviderRef = nil
			next.SyncState = mail.DraftAppended
			return next, true
		}
		next.SyncState = mail.DraftDeleted
		return next, true
	default:
		return mail.Draft{}, false
	}
}

func validateObservedDraftTransition(current, next mail.Draft) error {
	if next.ID != current.ID || next.Revision != current.Revision+1 || next.LogicalMailbox != current.LogicalMailbox {
		return ErrConflict
	}
	switch current.SyncState {
	case mail.DraftReconciling:
		if current.ProviderRef == nil {
			// A local provider-generation conflict retains only the stale prior
			// ref. Current complete Drafts observation may either rebind to a
			// different generation or prove the exact Message-ID absent and return
			// the unchanged local composition. The observer is the only caller
			// allowed to construct either transition.
			if current.PreviousProviderRef != nil && next.PreviousProviderRef == nil && next.DeletedAt == nil {
				if next.SyncState == mail.DraftLocal && next.ProviderRef == nil {
					return nil
				}
				if next.SyncState == mail.DraftAppended && next.ProviderRef != nil && next.ProviderRef.Mailbox != current.PreviousProviderRef.Mailbox {
					return nil
				}
			}
			if next.ProviderRef == nil || next.DeletedAt != nil || !sameDraftReference(next.PreviousProviderRef, current.PreviousProviderRef) || (next.PreviousProviderRef == nil && next.SyncState != mail.DraftAppended) || (next.PreviousProviderRef != nil && next.SyncState != mail.DraftDeletePending) {
				return ErrConflict
			}
			return nil
		}
		if current.PreviousProviderRef != nil {
			if next.SyncState != mail.DraftAppended || next.DeletedAt != nil || !sameDraftReference(next.ProviderRef, current.ProviderRef) || next.PreviousProviderRef != nil {
				return ErrConflict
			}
			return nil
		}
		if current.DeletedAt != nil && next.SyncState == mail.DraftDeleted && next.DeletedAt != nil && sameDraftReference(next.ProviderRef, current.ProviderRef) {
			return nil
		}
	case mail.DraftAppendPending:
		return ErrConflict
	case mail.DraftDeletePending:
		return ErrConflict
	}
	return ErrConflict
}

func sameDraftAppend(draft mail.Draft, appendOperation *provider.AppendOperation) bool {
	return appendOperation != nil && appendOperation.Destination.Logical == draft.LogicalMailbox && appendOperation.MessageID == draft.RFCMessageID && string(appendOperation.Message) == string(draft.RFC5322)
}

func sameDraftReference(left, right *mail.DraftProviderReference) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func sameDraftTime(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Equal(*right)
}

func draftLifecycleOperationID(draft mail.Draft, phase string) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%s", draft.ID, draft.Revision, phase)))
	return "draft-" + phase + "-" + hex.EncodeToString(digest[:16])
}

var _ interface{ Recover(context.Context) error } = (*Supervisor)(nil)
