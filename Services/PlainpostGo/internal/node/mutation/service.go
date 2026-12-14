// Package mutation owns authenticated, durable provider-changing operations.
package mutation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/activity"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	wire "github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var (
	ErrInvalidRequest         = errors.New("mutation request is invalid")
	ErrUnauthorized           = errors.New("mutation is not authorized")
	ErrConflict               = errors.New("mutation conflicts with durable state")
	ErrInProgress             = errors.New("mutation is already executing")
	ErrReconciliationRequired = errors.New("mutation requires provider reconciliation")
	ErrProviderUnavailable    = errors.New("mutation provider is unavailable")
	// ErrSendingLimitReached: a send names more recipients than the configured limit.
	// Nothing is recorded, so a changed message may be sent.
	ErrSendingLimitReached = errors.New("message exceeds the recipient limit")
	// errDraftPreRecordConflict is intentionally private: delete/send need a
	// read-only durable snapshot to construct their immutable provider evidence
	// before recording a child. If that snapshot is absent/ineligible there is
	// no ownership row to finish, so only the parent receives a deterministic
	// conflict receipt.
	errDraftPreRecordConflict = errors.New("draft pre-record state conflicts")
	// errChildAdmissionConflict marks an immutable receipt admission conflict
	// (including the locked writer-epoch recheck), before any claim/provider
	// I/O. It is intentionally narrower than ErrConflict: a later
	// claim/finalizer storage failure remains retryable and must not terminalize
	// the minimal parent.
	errChildAdmissionConflict = errors.New("durable child admission conflicts")
)

const (
	maximumCanonicalBytes = 256 << 10
	providerLease         = mail.OperationClaimLease
	minimumRetryBackoff   = time.Second
	maximumRetryBackoff   = 5 * time.Minute
	// maximumSafeRetryAttempts is how many provider calls a change to message state gets while each fails safely:
	// with the doubling backoff, 1 s to 5 min, the twelfth call comes about half an hour after the first.
	maximumSafeRetryAttempts = 12
	// providerOutcomePersistTimeout bounds the journal write that records what
	// happened after the provider-start boundary. That write runs on a context
	// detached from the caller's cancellation: a client that disconnects mid
	// SMTP DATA must still leave a durable, queue-releasing receipt.
	providerOutcomePersistTimeout = 15 * time.Second
)

// VerifiedOperation is an internal adapter result, not a signed wire DTO. The
// upstream protocol verifier owns canonical decoding, signatures, account and
// device/trust checks; mutation only consumes its verified semantic operation.
type VerifiedOperation struct {
	LogicalMailbox identity.LogicalMailboxID
	AuthorityEpoch uint64
	IdempotencyKey string
	Operation      provider.Operation
	DraftChild     mail.DraftChildEvidence
	Operations     []provider.Operation
	Draft          *VerifiedDraft
}

// VerifiedParent contains only authenticated signed metadata. It is recreated
// from canonical bytes on every attempt and deliberately never persists a
// parent kind or child count in the legacy parent receipt row.
type VerifiedParent struct {
	LogicalMailbox identity.LogicalMailboxID
	AuthorityEpoch uint64
	IdempotencyKey string
	ChildCount     int
	// Actor is who the operation acts for: the verified signer and its person, with
	// the signed origin, run and surface (activity.Permits held). Its activity entries
	// carry it.
	Actor wire.Actor
}

// ResolvedChild is one provider-facing child produced only after its ordinal
// is known to be unresolved. Provider references remain internal to this
// value; no public client result exposes it.
type ResolvedChild struct {
	Ordinal   int
	Operation provider.Operation
	Draft     *VerifiedDraft
}

type DraftAction = mail.DraftMutationAction

const (
	DraftSave   = mail.DraftMutationSave
	DraftDelete = mail.DraftMutationDelete
	DraftSend   = mail.DraftMutationSend
)

// VerifiedDraft holds the single parsed durable composition and any
// repository-resolved destination. RFC5322 bytes are never rebuilt before a
// provider append or submission.
type VerifiedDraft struct {
	Action            DraftAction
	Draft             mail.Draft
	DraftID           mail.DraftID
	DraftsDestination provider.MailboxRef
	// DraftMailbox is the current active durable source for a delete. Its
	// local provider epoch is retained as membership evidence; its remote
	// UIDVALIDITY remains private to the exact eventual IMAP command.
	DraftMailbox     provider.MailboxRef
	ExpectedRevision uint64
}

// Verifier is deliberately narrower than the missing public mail protocol.
// It is the one seam at which an accepted upstream signed-operation verifier
// will be installed without making mutation invent a second envelope.
type Verifier interface {
	Preflight(context.Context, sessionauth.Principal, []byte) (VerifiedParent, error)
	Resolve(context.Context, sessionauth.Principal, []byte, VerifiedParent, int) (ResolvedChild, error)
}

type journalStore interface {
	RecordParent(context.Context, identity.AccountID, mail.Operation) (mail.Operation, error)
	TransitionParent(context.Context, identity.AccountID, string, mail.OperationState, []byte, bool) error
	Read(context.Context, identity.AccountID, string) (mail.OperationJournal, error)
	Record(context.Context, identity.AccountID, mail.OperationJournal) (mail.OperationJournal, error)
	ClaimMailboxHead(context.Context, identity.AccountID, identity.LogicalMailboxID, string, time.Time, time.Time) (mail.OperationJournal, bool, error)
	MarkProviderStarted(context.Context, identity.AccountID, string, [sha256.Size]byte, string, time.Time) (mail.OperationJournal, error)
	Retry(context.Context, identity.AccountID, string, [sha256.Size]byte, string, time.Time, time.Time) (mail.OperationJournal, error)
	Complete(context.Context, identity.AccountID, string, [sha256.Size]byte, string, mail.OperationState, []byte, string, vocabulary.SentCopyState) (mail.OperationJournal, error)
	RejectUnstartedOperation(context.Context, identity.AccountID, mail.OperationJournal, string, time.Time) (mail.OperationJournal, error)
	RejectPreparedDraftChild(context.Context, identity.AccountID, mail.OperationJournal, string, []byte, time.Time) (mail.OperationJournal, error)
	FinalizeDraftChild(context.Context, identity.AccountID, mail.OperationJournal, string, provider.OperationOutcome, []byte, time.Time) (mail.OperationJournal, error)
	Reconcile(context.Context, identity.AccountID, string, [sha256.Size]byte, string, time.Time) (mail.OperationJournal, error)
	Resolve(context.Context, identity.AccountID, string, [sha256.Size]byte, mail.OperationState, []byte, string, vocabulary.SentCopyState) (mail.OperationJournal, error)
	ExpireUnresolved(context.Context, identity.AccountID, string, [sha256.Size]byte, time.Time) (mail.OperationJournal, error)
	SaveDraft(context.Context, identity.AccountID, mail.Draft, uint64) error
	ReadDraft(context.Context, identity.AccountID, mail.DraftID) (mail.Draft, error)
}

// DraftCleanupExpectation is the private mutation-to-runtime cleanup reason.
// An ordinary applied terminal result needs a provider-final draft state;
// provider-generation rebind is the narrow no-effect conflict that may safely
// finish as Local after current-Drafts observation. Neither value is exposed
// in node-sync responses or provider operations.
type DraftCleanupExpectation uint8

const (
	DraftCleanupAppliedTerminal DraftCleanupExpectation = iota + 1
	DraftCleanupProviderEpochRebind
)

func (expectation DraftCleanupExpectation) Valid() bool {
	return expectation == DraftCleanupAppliedTerminal || expectation == DraftCleanupProviderEpochRebind
}

// DraftCleanup is the runtime-owned handoff for generic post-child draft
// cleanup. It may run only after a signed child has terminalized and released
// its draft state. The finalizer already binds logical-mailbox/authority
// evidence; this narrower handoff uses its account-scoped immutable draft ID
// and never receives a signed provider operation or routing data. Production
// construction requires it so an applied replacement/save or send cannot rely
// on process restart to remove its old provider copy.
type DraftCleanup interface {
	EnsureDraftCleanup(context.Context, identity.AccountID, mail.DraftID, DraftCleanupExpectation) error
}

// Service hides the durable journal, HMAC/signature adapter, operation lanes,
// and provider session map. It has no transport- or public-DTO responsibility.
type Service struct {
	store    journalStore
	account  identity.AccountID
	verifier Verifier
	lanes    map[identity.LogicalMailboxID]*mutationLane
	sessions map[identity.LogicalMailboxID]*session.Owner
	cleanup  DraftCleanup
	owner    string
	now      func() time.Time
	// recipientLimit caps To, CC and BCC of one send, read at each send; nil
	// or zero is off.
	recipientLimit limit.Cap
	// afterMembershipChange runs after an applied move or delete, with the folder the message left; nil is off.
	afterMembershipChange func(provider.MailboxRef)
}

// SetAfterMembershipChange sets what runs after a move or delete the provider applied, with the folder the message
// left. The runtime's reconcile request goes here: a generic IMAP server reports what left a folder only to a
// reconcile page, and the periodic one waits for a minute without IDLE traffic, so on a busy Inbox the Node's
// projection kept an archived or deleted message in its source folder, and devices saw it there again (NS-4).
// The rules worker has asked for the same reconcile after its own moves all along. Set it before the service is
// used; it must not block.
func (service *Service) SetAfterMembershipChange(after func(provider.MailboxRef)) {
	service.afterMembershipChange = after
}

// membershipSource is the folder an applied move or delete took its message out of.
func membershipSource(operation provider.Operation) (provider.MailboxRef, bool) {
	switch {
	case operation.Kind == provider.OperationMove && operation.Move != nil:
		return operation.Move.Ref.Mailbox, true
	case operation.Kind == provider.OperationDelete && operation.Delete != nil:
		return operation.Delete.Ref.Mailbox, true
	}
	return provider.MailboxRef{}, false
}

// SetRecipientLimit sets the most recipients (To, CC and BCC together) one draft send may
// name, read at each send; nil is off. Set it before the service is used.
func (service *Service) SetRecipientLimit(recipients limit.Cap) { service.recipientLimit = recipients }

type mutationLane struct{ mu sync.Mutex }

// New uses the accepted PostgreSQL repository. Tests use newService with a
// package-private journal seam; callers cannot supply a replacement storage
// facade or bypass journal-before-provider ordering.
func New(repository *postgres.Repository, account identity.AccountID, verifier Verifier, owners []*session.Owner, cleanup DraftCleanup) (*Service, error) {
	if repository == nil || cleanup == nil {
		return nil, ErrInvalidRequest
	}
	return newService(postgresJournal{repository: repository}, account, verifier, owners, uuid.NewString(), time.Now, cleanup)
}

func newService(store journalStore, account identity.AccountID, verifier Verifier, owners []*session.Owner, owner string, now func() time.Time, cleanup DraftCleanup) (*Service, error) {
	if store == nil || account.IsZero() || verifier == nil || owner == "" || len(owner) > 64 || now == nil || cleanup == nil || len(owners) == 0 {
		return nil, ErrInvalidRequest
	}
	service := &Service{store: store, account: account, verifier: verifier, lanes: make(map[identity.LogicalMailboxID]*mutationLane, len(owners)), sessions: make(map[identity.LogicalMailboxID]*session.Owner, len(owners)), cleanup: cleanup, owner: owner, now: now}
	for _, candidate := range owners {
		if candidate == nil || candidate.LogicalMailbox() == (identity.LogicalMailboxID{}) {
			return nil, ErrInvalidRequest
		}
		logical := candidate.LogicalMailbox()
		if _, exists := service.lanes[logical]; exists {
			return nil, ErrInvalidRequest
		}
		service.lanes[logical] = &mutationLane{}
		service.sessions[logical] = candidate
	}
	return service, nil
}

// Apply verifies opaque accepted canonical bytes before touching the journal,
// records the exact digest before provider I/O, and serializes only the target
// logical mailbox. It never retries a terminal delivery-uncertain submission.
func (service *Service) Apply(ctx context.Context, principal sessionauth.Principal, canonical []byte) (provider.OperationOutcome, error) {
	if service == nil || ctx == nil {
		return provider.OperationOutcome{}, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return provider.OperationOutcome{}, err
	}
	if len(canonical) == 0 || len(canonical) > maximumCanonicalBytes {
		return provider.OperationOutcome{}, ErrInvalidRequest
	}
	if !service.acceptsPrincipal(principal) {
		return provider.OperationOutcome{}, ErrUnauthorized
	}
	parent, err := service.preflight(ctx, principal, canonical)
	if err != nil {
		return provider.OperationOutcome{}, err
	}
	lane := service.lanes[parent.LogicalMailbox]
	lane.mu.Lock()
	defer lane.mu.Unlock()
	return service.withActivity(ctx, canonical, parent)(service.applyParent(ctx, principal, canonical, parent))
}

// applyAccepted is the private handoff from the accepted protocol verifier.
// Its canonical bytes remain opaque here: this module receives the verified
// semantic operation and persists the exact canonical bytes only for
// idempotency/audit. Milestone 3 still owns the absent public
// SignedClientOperation contract; this private helper is not a replacement
// transport seam and cannot bypass Apply's verifier from another package.
func (service *Service) applyAccepted(ctx context.Context, principal sessionauth.Principal, canonical []byte, verified VerifiedOperation) (provider.OperationOutcome, error) {
	if service == nil || ctx == nil {
		return provider.OperationOutcome{}, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return provider.OperationOutcome{}, err
	}
	if len(canonical) == 0 || len(canonical) > maximumCanonicalBytes {
		return provider.OperationOutcome{}, ErrInvalidRequest
	}
	if !service.acceptsPrincipal(principal) {
		return provider.OperationOutcome{}, ErrUnauthorized
	}
	if err := service.validateVerified(verified); err != nil {
		return provider.OperationOutcome{}, err
	}
	lane := service.lanes[verified.LogicalMailbox]
	lane.mu.Lock()
	defer lane.mu.Unlock()
	return service.applyVerified(ctx, canonical, verified, principal)
}

// resolveObservedOperation records provider truth already obtained by the
// runtime's authoritative sync/Sent observer. It is intentionally
// package-private: arbitrary transport callers cannot manufacture an outcome
// for a provider-started operation or trigger a resend.
func (service *Service) resolveObservedOperation(ctx context.Context, canonical []byte, verified VerifiedOperation, outcome provider.OperationOutcome) (provider.OperationOutcome, error) {
	if service == nil || ctx == nil {
		return provider.OperationOutcome{}, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return provider.OperationOutcome{}, err
	}
	if len(canonical) == 0 || len(canonical) > maximumCanonicalBytes {
		return provider.OperationOutcome{}, ErrInvalidRequest
	}
	if err := service.validateVerified(verified); err != nil {
		return provider.OperationOutcome{}, err
	}
	if err := outcome.ValidateForOperation(verified.Operation.Kind); err != nil {
		return provider.OperationOutcome{}, ErrInvalidRequest
	}
	lane := service.lanes[verified.LogicalMailbox]
	lane.mu.Lock()
	defer lane.mu.Unlock()
	entry, err := durableJournalEntry(canonical, verified, sessionauth.Principal{})
	if err != nil {
		return provider.OperationOutcome{}, ErrInvalidRequest
	}
	digest := entry.Digest
	stored, err := service.store.Record(ctx, service.account, entry)
	if err != nil {
		return provider.OperationOutcome{}, mapJournalError(err)
	}
	if stored.State.Terminal() {
		persisted, storedErr := storedOutcome(stored)
		if storedErr != nil {
			return provider.OperationOutcome{}, ErrConflict
		}
		if persisted == outcome {
			return persisted, nil
		}
		// Delivery uncertainty is terminal for Apply replay but deliberately
		// leaves exactly one reconciliation path open. An authoritative Sent
		// observation may resolve it to a definitive result; a second uncertain
		// result or any already-reconciled terminal remains immutable.
		if stored.State != mail.OperationDeliveryUncertain || stored.Reconciled || outcome.State == provider.OutcomeDeliveryUncertain || stored.ProviderStartedAt == nil {
			return provider.OperationOutcome{}, ErrConflict
		}
	} else if stored.State != mail.OperationReconciling || stored.ProviderStartedAt == nil {
		return provider.OperationOutcome{}, ErrReconciliationRequired
	}
	result, err := encodeOutcome(outcome)
	if err != nil {
		return provider.OperationOutcome{}, ErrConflict
	}
	resolved, err := service.store.Resolve(ctx, service.account, entry.ID, digest, journalState(outcome.State), result, outcome.ProviderReference, outcome.SentCopy)
	if err != nil {
		return provider.OperationOutcome{}, mapJournalError(err)
	}
	return storedOutcome(resolved)
}

func (service *Service) preflight(ctx context.Context, principal sessionauth.Principal, canonical []byte) (VerifiedParent, error) {
	parent, err := service.verifier.Preflight(ctx, principal, append([]byte(nil), canonical...))
	if err != nil {
		if ctx.Err() != nil {
			return VerifiedParent{}, ctx.Err()
		}
		return VerifiedParent{}, ErrUnauthorized
	}
	if parent.LogicalMailbox == (identity.LogicalMailboxID{}) || parent.AuthorityEpoch == 0 || parent.IdempotencyKey == "" || parent.ChildCount < 1 || parent.ChildCount > 200 {
		return VerifiedParent{}, ErrUnauthorized
	}
	if _, exists := service.lanes[parent.LogicalMailbox]; !exists {
		return VerifiedParent{}, ErrUnauthorized
	}
	return parent, nil
}

func (service *Service) validateVerified(verified VerifiedOperation) error {
	if service == nil || verified.Operation.Validate() != nil || verified.DraftChild.ValidateForOperation(verified.Operation.Kind) != nil || !verified.Operation.BindsVerifiedMailboxAuthority(verified.LogicalMailbox) {
		return ErrUnauthorized
	}
	if _, exists := service.lanes[verified.LogicalMailbox]; !exists {
		return ErrUnauthorized
	}
	return nil
}

func (service *Service) acceptsPrincipal(principal sessionauth.Principal) bool {
	return service != nil && principal.AccountID == service.account && !principal.ClientID.IsZero() && !principal.NodeID.IsZero() && principal.ClientID != principal.NodeID && principal.TrustEpoch.Uint64() != 0
}

// applyParent first records the legacy minimal parent receipt, then processes
// only children which have no trusted terminal receipt. Every retry still
// passed Preflight above; receipt inspection never bypasses authentication.
func (service *Service) applyParent(ctx context.Context, principal sessionauth.Principal, canonical []byte, parent VerifiedParent) (provider.OperationOutcome, error) {
	digest := mail.Digest(canonical)
	storedParent, err := service.store.RecordParent(ctx, service.account, mail.Operation{ID: parent.IdempotencyKey, Digest: digest, SignerDeviceID: principal.ClientID, SignerTrustEpoch: principal.TrustEpoch})
	if err != nil {
		return provider.OperationOutcome{}, mapJournalError(err)
	}
	if storedParent.State.Terminal() {
		return storedParentOutcome(storedParent)
	}
	var last provider.OperationOutcome
	for ordinal := 0; ordinal < parent.ChildCount; ordinal++ {
		childID := deterministicChildOperationID(service.account, parent.IdempotencyKey, ordinal)
		stored, readErr := service.store.Read(ctx, service.account, childID)
		if readErr == nil {
			if stored.ID != childID || stored.Digest != digest || stored.LogicalMailbox != parent.LogicalMailbox || stored.AuthorityEpoch != parent.AuthorityEpoch || stored.SignerDeviceID != principal.ClientID || stored.SignerTrustEpoch != principal.TrustEpoch {
				return provider.OperationOutcome{}, ErrConflict
			}
			if stored.State == mail.OperationReconciling {
				// An exact replay of an unobserved reconciling child resolves it
				// once its window has elapsed; otherwise it stays a barrier below.
				// A never-started child is never resolved here: only the claim
				// (for the queue head) decides it was abandoned.
				expired, expireErr := service.store.ExpireUnresolved(ctx, service.account, stored.ID, stored.Digest, service.now().UTC())
				if expireErr != nil {
					return provider.OperationOutcome{}, mapJournalError(expireErr)
				}
				stored = expired
			}
			if stored.State.Terminal() {
				outcome, outcomeErr := storedOutcome(stored)
				if outcomeErr != nil {
					return provider.OperationOutcome{}, ErrConflict
				}
				if err := service.ensureReleasedDraftCleanup(ctx, stored.DraftChild, outcome); err != nil {
					return provider.OperationOutcome{}, err
				}
				last = outcome
				if outcome.State != provider.OutcomeApplied {
					return service.completeParent(ctx, parent.IdempotencyKey, outcome)
				}
				continue
			}
			// A committed provider-start boundary or explicit reconciliation is
			// an observation barrier. The effect may already have removed the
			// semantic projection reference, so resolving it again could turn a
			// recoverable child into a false deterministic parent conflict.
			if stored.State == mail.OperationReconciling || (stored.State == mail.OperationExecuting && stored.ProviderStartedAt != nil) {
				return provider.OperationOutcome{}, ErrReconciliationRequired
			}
			now := service.now().UTC()
			// RetrySafe explicitly retained no provider-start ambiguity, but its
			// durable backoff is still a receipt-owned retry window. Do not ask
			// the semantic resolver again until it is eligible to claim.
			if stored.State == mail.OperationPending && stored.Attempt > 0 && now.Before(stored.AvailableAt) {
				return provider.OperationOutcome{}, ErrInProgress
			}
			// A live pre-provider lease is similarly an execution barrier. Only
			// an expired (or locally owned) lease may safely re-resolve its signed
			// semantics and attempt a fresh claim.
			if stored.State == mail.OperationExecuting && stored.ProviderStartedAt == nil && stored.LeaseExpiresAt != nil && stored.LeaseOwner != service.owner && now.Before(*stored.LeaseExpiresAt) {
				return provider.OperationOutcome{}, ErrInProgress
			}
		} else if !errors.Is(readErr, mail.ErrNotFound) {
			return provider.OperationOutcome{}, mapJournalError(readErr)
		}
		resolved, resolveErr := service.verifier.Resolve(ctx, principal, append([]byte(nil), canonical...), parent, ordinal)
		if resolveErr != nil {
			if ctx.Err() != nil {
				return provider.OperationOutcome{}, ctx.Err()
			}
			mapped := mapResolverError(resolveErr)
			if errors.Is(mapped, ErrConflict) {
				if errors.Is(resolveErr, mail.ErrStaleEpoch) && readErr == nil {
					// Re-enter the receipt-owned claim path rather than terminalizing
					// a parent around an active child. Claim atomically rejects only a
					// no-effect stale receipt; a provider-started or otherwise live
					// receipt remains an explicit retry/reconciliation barrier.
					now := service.now().UTC()
					claimed, acquired, claimErr := service.store.ClaimMailboxHead(ctx, service.account, parent.LogicalMailbox, service.owner, now, now.Add(providerLease))
					if claimErr != nil {
						return provider.OperationOutcome{}, mapJournalError(claimErr)
					}
					if claimed.ID != childID || !claimed.State.Terminal() || acquired {
						return provider.OperationOutcome{}, ErrInProgress
					}
					outcome, outcomeErr := storedOutcome(claimed)
					if outcomeErr != nil {
						return provider.OperationOutcome{}, ErrConflict
					}
					return service.completeParent(ctx, parent.IdempotencyKey, outcome)
				}
				if readErr == nil {
					outcome, rejectErr := service.rejectUnstartedOperation(ctx, stored)
					if rejectErr != nil {
						return provider.OperationOutcome{}, rejectErr
					}
					return service.completeParent(ctx, parent.IdempotencyKey, outcome)
				}
				return service.completeParent(ctx, parent.IdempotencyKey, draftConflictOutcome())
			}
			// Preflight already authenticated this exact parent. A later resolver
			// authorization/shape rejection for an eligible, no-effect child is
			// deterministic semantic failure, not a reason to leave that child
			// blocking recovery forever. Keep transport/repository failures below
			// retryable by limiting this to closed deterministic categories.
			if readErr == nil && (errors.Is(mapped, ErrUnauthorized) || errors.Is(mapped, ErrInvalidRequest)) {
				outcome, rejectErr := service.rejectUnstartedOperation(ctx, stored)
				if rejectErr != nil {
					return provider.OperationOutcome{}, rejectErr
				}
				return service.completeParent(ctx, parent.IdempotencyKey, outcome)
			}
			return provider.OperationOutcome{}, mapped
		}
		if resolved.Ordinal != ordinal || (resolved.Operation.Kind == "" && resolved.Draft == nil) || (resolved.Operation.Kind != "" && resolved.Draft != nil) {
			if readErr == nil {
				outcome, rejectErr := service.rejectUnstartedOperation(ctx, stored)
				if rejectErr != nil {
					return provider.OperationOutcome{}, rejectErr
				}
				return service.completeParent(ctx, parent.IdempotencyKey, outcome)
			}
			return service.completeParent(ctx, parent.IdempotencyKey, draftConflictOutcome())
		}
		var outcome provider.OperationOutcome
		var draftChild mail.DraftChildEvidence
		if resolved.Draft != nil {
			outcome, err = service.applyDraftChild(ctx, principal, canonical, parent, childID, *resolved.Draft)
		} else {
			resolved.Operation.ID = childID
			outcome, err = service.applyVerified(ctx, canonical, VerifiedOperation{LogicalMailbox: parent.LogicalMailbox, AuthorityEpoch: parent.AuthorityEpoch, Operation: resolved.Operation}, principal)
		}
		if err != nil {
			if errors.Is(err, errDraftPreRecordConflict) || errors.Is(err, errChildAdmissionConflict) || errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrInvalidRequest) {
				if readErr == nil {
					outcome, rejectErr := service.rejectUnstartedOperation(ctx, stored)
					if rejectErr != nil {
						return provider.OperationOutcome{}, rejectErr
					}
					return service.completeParent(ctx, parent.IdempotencyKey, outcome)
				}
				return service.completeParent(ctx, parent.IdempotencyKey, draftConflictOutcome())
			}
			// Deterministic draft preparation conflicts are already returned as a
			// terminal OutcomeConflicted with nil error from the child flow. An
			// error here is instead a journal/claim/finalization failure and must
			// leave the minimal parent retryable; collapsing it into a parent
			// conflict would make a transient receipt-write failure permanent.
			return provider.OperationOutcome{}, err
		}
		if resolved.Draft != nil {
			// applyDraftChild owns pre-record evidence validation. An authenticated
			// draft headroom failure is a deterministic parent conflict, not an
			// authorization failure, so derive the cleanup target only after that
			// flow has accepted the immutable child evidence.
			draftChild, err = draftChildEvidence(*resolved.Draft)
			if err != nil {
				return provider.OperationOutcome{}, ErrConflict
			}
		}
		if err := service.ensureReleasedDraftCleanup(ctx, draftChild, outcome); err != nil {
			return provider.OperationOutcome{}, err
		}
		last = outcome
		if outcome.State != provider.OutcomeApplied {
			return service.completeParent(ctx, parent.IdempotencyKey, outcome)
		}
	}
	return service.completeParent(ctx, parent.IdempotencyKey, last)
}

func (service *Service) ensureReleasedDraftCleanup(ctx context.Context, evidence mail.DraftChildEvidence, outcome provider.OperationOutcome) error {
	providerGenerationConflict := outcome.State == provider.OutcomeConflicted && outcome.Code == provider.CodeProviderEpochChanged
	// A provider-generation conflict needs current Drafts observation only when
	// it retained a stale provider ref: replacement save and delete. A new save
	// is already Local after its no-effect finalizer, and calling runtime
	// cleanup on that final state would strand the terminal parent.
	providerGenerationCleanup := providerGenerationConflict && ((evidence.Action == mail.DraftMutationSave && evidence.ExpectedRevision > 0) || evidence.Action == mail.DraftMutationDelete)
	requiresCleanup := outcome.State == provider.OutcomeApplied && evidence.Action != mail.DraftMutationDelete || providerGenerationCleanup
	if evidence.Empty() || !requiresCleanup {
		return nil
	}
	if (evidence.Action != mail.DraftMutationSave && evidence.Action != mail.DraftMutationSend && !(providerGenerationCleanup && evidence.Action == mail.DraftMutationDelete)) || service == nil || service.cleanup == nil {
		return ErrConflict
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	expectation := DraftCleanupAppliedTerminal
	if providerGenerationCleanup {
		expectation = DraftCleanupProviderEpochRebind
	}
	if err := service.cleanup.EnsureDraftCleanup(ctx, service.account, evidence.DraftID, expectation); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return mapDraftCleanupError(err)
	}
	return nil
}

func mapDraftCleanupError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, ErrInProgress), errors.Is(err, ErrReconciliationRequired), errors.Is(err, ErrProviderUnavailable):
		return err
	default:
		// The signed child is already terminal but its parent remains pending
		// until cleanup succeeds. Preserve a runtime provider/storage error so
		// callers retain its retryable availability diagnosis.
		return err
	}
}

func (service *Service) rejectUnstartedOperation(ctx context.Context, entry mail.OperationJournal) (provider.OperationOutcome, error) {
	terminal, err := service.store.RejectUnstartedOperation(ctx, service.account, journalRecordIdentity(entry), service.owner, service.now().UTC())
	if err != nil {
		// A concurrent owner may have acquired the pre-provider receipt after
		// our bounded inspection. Do not collapse that live lease into a parent
		// conflict; exact replay remains the safe owner.
		if errors.Is(err, mail.ErrConflict) {
			return provider.OperationOutcome{}, ErrInProgress
		}
		return provider.OperationOutcome{}, mapJournalError(err)
	}
	return storedOutcome(terminal)
}

func journalRecordIdentity(entry mail.OperationJournal) mail.OperationJournal {
	entry.State = ""
	entry.Result = nil
	entry.Reconciled = false
	entry.Attempt = 0
	entry.AvailableAt = time.Time{}
	entry.LeaseOwner = ""
	entry.LeaseExpiresAt = nil
	entry.ProviderStartedAt = nil
	entry.ProviderReference = ""
	entry.SentCopyState = ""
	return entry
}

func mapResolverError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, ErrProviderUnavailable), errors.Is(err, ErrInProgress), errors.Is(err, ErrReconciliationRequired):
		return err
	case errors.Is(err, ErrInvalidRequest), errors.Is(err, mail.ErrConflict), errors.Is(err, mail.ErrNotFound), errors.Is(err, mail.ErrStaleEpoch):
		return ErrConflict
	case errors.Is(err, ErrUnauthorized):
		return ErrUnauthorized
	default:
		return ErrProviderUnavailable
	}
}

func (service *Service) completeParent(ctx context.Context, id string, outcome provider.OperationOutcome) (provider.OperationOutcome, error) {
	if outcome.State == "" {
		return provider.OperationOutcome{}, ErrConflict
	}
	result, err := encodeOutcome(outcome)
	if err != nil {
		return provider.OperationOutcome{}, ErrConflict
	}
	if err := service.store.TransitionParent(ctx, service.account, id, journalState(outcome.State), result, false); err != nil {
		return provider.OperationOutcome{}, mapJournalError(err)
	}
	return outcome, nil
}

func storedParentOutcome(operation mail.Operation) (provider.OperationOutcome, error) {
	if !operation.State.Terminal() {
		return provider.OperationOutcome{}, ErrConflict
	}
	outcome, err := decodeOutcome(operation.Result)
	if err != nil || journalState(outcome.State) != operation.State {
		return provider.OperationOutcome{}, ErrConflict
	}
	return outcome, nil
}

func (service *Service) applyVerified(ctx context.Context, canonical []byte, verified VerifiedOperation, principal sessionauth.Principal) (provider.OperationOutcome, error) {
	return service.applyVerifiedWithFinalizer(ctx, canonical, verified, principal, nil)
}

// applyVerifiedWithFinalizer leaves a provider-changing child executing until
// its caller has durably recorded the resulting draft state. Ordinary message
// mutations pass nil; draft mutations use this narrow ordering hook.
func (service *Service) applyVerifiedWithFinalizer(ctx context.Context, canonical []byte, verified VerifiedOperation, principal sessionauth.Principal, finalize draftFinalizer) (provider.OperationOutcome, error) {
	return service.applyVerifiedWithHooks(ctx, canonical, verified, principal, nil, finalize)
}

// applyVerifiedWithHooks establishes the immutable child receipt before a
// draft's prepare CAS. A retry can therefore accept a pending draft only after
// it has read this exact child ID/digest/signer receipt.
func (service *Service) applyVerifiedWithHooks(ctx context.Context, canonical []byte, verified VerifiedOperation, principal sessionauth.Principal, prepare func(mail.OperationJournal) error, finalize draftFinalizer) (provider.OperationOutcome, error) {
	if err := service.validateVerified(verified); err != nil {
		return provider.OperationOutcome{}, err
	}
	entry, err := durableJournalEntry(canonical, verified, principal)
	if err != nil {
		return provider.OperationOutcome{}, ErrInvalidRequest
	}
	digest := entry.Digest
	stored, err := service.store.Record(ctx, service.account, entry)
	if err != nil {
		if errors.Is(err, mail.ErrConflict) || errors.Is(err, mail.ErrNotFound) || errors.Is(err, mail.ErrStaleEpoch) {
			return provider.OperationOutcome{}, fmt.Errorf("%w: %v", errChildAdmissionConflict, err)
		}
		return provider.OperationOutcome{}, mapJournalError(err)
	}
	if move := verified.Operation.Move; verified.Operation.Kind == provider.OperationMove && move != nil && stored.State == mail.OperationPending && stored.ProviderStartedAt == nil {
		// Which message this move concerns, noted while its source membership still says so: if the answer
		// is lost, the projection can then show whether the message reached the destination (NS-2). A note
		// that fails only leaves the move unobservable, as every move was.
		if notes, ok := service.store.(moveMessageNotes); ok {
			_ = notes.RememberMoveMessage(ctx, service.account, verified.LogicalMailbox, stored.ID, mail.DraftProviderReference{Mailbox: move.Ref.Mailbox.Provider, RawID: move.Ref.RawID})
		}
	}
	if stored.State == mail.OperationReconciling {
		// A replay never revives an unobserved reconciling child past its
		// window: it resolves before prepare or claim. A never-started child
		// is not judged here; its claim below resolves it only if this process
		// has observed it as the mailbox head for mail.UnstartedHeadWindow.
		expired, expireErr := service.store.ExpireUnresolved(ctx, service.account, stored.ID, stored.Digest, service.now().UTC())
		if expireErr != nil {
			return provider.OperationOutcome{}, mapJournalError(expireErr)
		}
		stored = expired
	}
	if stored.State.Terminal() {
		return storedOutcome(stored)
	}
	if prepare != nil {
		if err := prepare(stored); err != nil {
			if deterministicDraftPrepareError(err) {
				outcome := draftConflictOutcome()
				result, encodeErr := encodeOutcome(outcome)
				if encodeErr != nil {
					return provider.OperationOutcome{}, ErrConflict
				}
				terminal, rejectErr := service.store.RejectPreparedDraftChild(ctx, service.account, entry, service.owner, result, service.now().UTC())
				if rejectErr != nil {
					return provider.OperationOutcome{}, mapJournalError(rejectErr)
				}
				return storedOutcome(terminal)
			}
			return provider.OperationOutcome{}, mapJournalError(err)
		}
	}
	now := service.now().UTC()
	claimed, acquired, err := service.store.ClaimMailboxHead(ctx, service.account, entry.LogicalMailbox, service.owner, now, now.Add(providerLease))
	if err != nil {
		return provider.OperationOutcome{}, mapJournalError(err)
	}
	if claimed.ID != entry.ID {
		// A distinct durable head is a cross-process ordering barrier. It is
		// intentionally observed before considering whether this process happens
		// to own a separate in-memory lane for the later operation. A terminal
		// row here is a head the claim just resolved; the next attempt sees the
		// remaining queue.
		if claimed.State.Terminal() {
			return provider.OperationOutcome{}, ErrInProgress
		}
		if claimed.State == mail.OperationReconciling || claimed.ProviderStartedAt != nil {
			return provider.OperationOutcome{}, ErrReconciliationRequired
		}
		return provider.OperationOutcome{}, ErrInProgress
	}
	if claimed.State.Terminal() {
		return storedOutcome(claimed)
	}
	if !acquired {
		switch claimed.State {
		case mail.OperationReconciling:
			return provider.OperationOutcome{}, ErrReconciliationRequired
		case mail.OperationExecuting:
			if claimed.ProviderStartedAt != nil {
				_, reconcileErr := service.store.Reconcile(ctx, service.account, entry.ID, digest, service.owner, now)
				if reconcileErr != nil {
					return provider.OperationOutcome{}, mapJournalError(reconcileErr)
				}
				return provider.OperationOutcome{}, ErrReconciliationRequired
			}
			return provider.OperationOutcome{}, ErrInProgress
		default:
			return provider.OperationOutcome{}, ErrConflict
		}
	}
	// Acquire the shared provider lane before committing the ambiguity boundary.
	// A crash before the callback reaches MarkProviderStarted is reclaimable;
	// a crash afterwards can never allow a second provider command. The mark
	// transaction itself ends before network I/O, so PostgreSQL locks are never
	// held during the Task 4 call.
	session := service.session(verified.LogicalMailbox)
	var outcome provider.OperationOutcome
	markedProviderStart := false
	terminalAtAdmission := false
	if err := session.WithMutation(ctx, func(providerSession provider.ProviderSession) error {
		// The provider-start boundary opens the reconciliation window, so it is
		// stamped here, after the claim and the command-lane wait, immediately
		// before the provider command rather than with the pre-claim time.
		startedAt := service.now().UTC()
		marked, markErr := service.store.MarkProviderStarted(ctx, service.account, entry.ID, digest, service.owner, startedAt)
		if markErr != nil {
			return markErr
		}
		if marked.State.Terminal() {
			var storedErr error
			outcome, storedErr = storedOutcome(marked)
			if storedErr != nil {
				return storedErr
			}
			terminalAtAdmission = true
			return nil
		}
		markedProviderStart = true
		var applyErr error
		outcome, applyErr = providerSession.Apply(ctx, verified.Operation)
		return applyErr
	}); err != nil {
		if !markedProviderStart {
			if ctx.Err() != nil {
				return provider.OperationOutcome{}, ctx.Err()
			}
			return provider.OperationOutcome{}, mapJournalError(err)
		}
		persist, cancel := detachedPersistContext(ctx)
		defer cancel()
		// The claim counted this call: the retry's backoff and its bound go by it. entry itself stays the receipt
		// as recorded, which the draft finalizer matches against.
		return service.afterProviderError(ctx, persist, entry, claimed.Attempt, verified.Operation, err, finalize)
	}
	if terminalAtAdmission {
		return outcome, nil
	}
	// The provider call has returned. Recording its result must not depend on
	// the caller still waiting for it.
	persist, cancel := detachedPersistContext(ctx)
	defer cancel()
	if err := outcome.ValidateForOperation(verified.Operation.Kind); err != nil {
		if _, reconcileErr := service.store.Reconcile(persist, service.account, entry.ID, digest, service.owner, service.now().UTC()); reconcileErr != nil {
			return provider.OperationOutcome{}, mapJournalError(reconcileErr)
		}
		return provider.OperationOutcome{}, ErrReconciliationRequired
	}
	if finalize != nil {
		if err := finalize(persist, entry, outcome); err != nil {
			if _, reconcileErr := service.store.Reconcile(persist, service.account, entry.ID, digest, service.owner, service.now().UTC()); reconcileErr != nil {
				return provider.OperationOutcome{}, mapJournalError(reconcileErr)
			}
			return provider.OperationOutcome{}, mapJournalError(err)
		}
		// Draft children are completed atomically with their durable draft
		// transition. A second generic Complete would either fail the terminal
		// guard or, worse, create a path that can terminalize without the draft
		// finalizer.
		return outcome, nil
	}
	state := journalState(outcome.State)
	result, err := encodeOutcome(outcome)
	if err != nil {
		return provider.OperationOutcome{}, ErrConflict
	}
	if _, err := service.store.Complete(persist, service.account, entry.ID, digest, service.owner, state, result, outcome.ProviderReference, outcome.SentCopy); err != nil {
		return provider.OperationOutcome{}, mapJournalError(err)
	}
	if service.afterMembershipChange != nil && outcome.State == provider.OutcomeApplied {
		if source, ok := membershipSource(verified.Operation); ok {
			service.afterMembershipChange(source)
		}
	}
	return outcome, nil
}

// draftFinalizer records a draft child's outcome together with its draft
// transition. It receives the persistence context explicitly because it runs
// after the provider-start boundary.
type draftFinalizer func(context.Context, mail.OperationJournal, provider.OperationOutcome) error

// detachedPersistContext keeps the caller's values but not its cancellation or
// deadline, bounded by providerOutcomePersistTimeout.
func detachedPersistContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), providerOutcomePersistTimeout)
}

func deterministicDraftPrepareError(err error) bool {
	return errors.Is(err, ErrConflict) || errors.Is(err, mail.ErrConflict) || errors.Is(err, mail.ErrRevisionMismatch) || errors.Is(err, mail.ErrNotFound) || errors.Is(err, mail.ErrStaleEpoch)
}

func draftConflictOutcome() provider.OperationOutcome {
	return provider.OperationOutcome{State: provider.OutcomeConflicted, Code: provider.CodePreconditionFailed, SentCopy: provider.SentCopyNotApplicable}
}

// durableJournalEntry is the one construction point for immutable journal
// identity. Both Apply and authoritative observation use it, preventing a
// later path from drifting in operation ID/digest/evidence coordinates.
func durableJournalEntry(canonical []byte, verified VerifiedOperation, principal sessionauth.Principal) (mail.OperationJournal, error) {
	evidence, err := operationRecoveryEvidence(verified.Operation)
	if err != nil {
		return mail.OperationJournal{}, err
	}
	entry := mail.OperationJournal{
		ID:               verified.Operation.ID,
		Digest:           mail.Digest(canonical),
		LogicalMailbox:   verified.LogicalMailbox,
		AuthorityEpoch:   verified.AuthorityEpoch,
		Kind:             verified.Operation.Kind,
		RecoveryEvidence: evidence,
		Canonical:        append([]byte(nil), canonical...),
		SignerDeviceID:   principal.ClientID,
		SignerTrustEpoch: principal.TrustEpoch,
		DraftChild:       verified.DraftChild,
	}
	if verified.Operation.Kind == provider.OperationMove && verified.Operation.Move != nil {
		entry.MoveDestination = verified.Operation.Move.Destination.Provider
	}
	if err := entry.ValidateForJournalRecord(); err != nil {
		return mail.OperationJournal{}, err
	}
	return entry, nil
}

// operationRecoveryEvidence is verifier-derived semantic evidence retained
// beside opaque canonical bytes. It deliberately is not a retry payload: the
// restart supervisor uses it only to match Gmail's authoritative projection,
// and a missing match never authorizes another provider command.
func operationRecoveryEvidence(operation provider.Operation) (mail.RecoveryEvidence, error) {
	switch operation.Kind {
	case provider.OperationSubmit:
		if operation.Submit != nil {
			evidence := mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: operation.Submit.MessageID}
			return evidence, evidence.Validate()
		}
	case provider.OperationAppend:
		if operation.Append != nil {
			evidence := mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: operation.Append.MessageID}
			return evidence, evidence.Validate()
		}
	case provider.OperationSetFlags:
		if operation.SetFlags != nil {
			evidence := mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: operation.SetFlags.Ref.Mailbox.Provider.ID, ProviderEpoch: operation.SetFlags.Ref.Mailbox.Provider.Epoch, RawID: operation.SetFlags.Ref.RawID}
			return evidence, evidence.Validate()
		}
	case provider.OperationSetLabels:
		if operation.SetLabels != nil {
			evidence := mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: operation.SetLabels.Ref.Mailbox.Provider.ID, ProviderEpoch: operation.SetLabels.Ref.Mailbox.Provider.Epoch, RawID: operation.SetLabels.Ref.RawID}
			return evidence, evidence.Validate()
		}
	case provider.OperationMove:
		if operation.Move != nil {
			evidence := mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: operation.Move.Ref.Mailbox.Provider.ID, ProviderEpoch: operation.Move.Ref.Mailbox.Provider.Epoch, RawID: operation.Move.Ref.RawID}
			return evidence, evidence.Validate()
		}
	case provider.OperationDelete:
		if operation.Delete != nil {
			evidence := mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: operation.Delete.Ref.Mailbox.Provider.ID, ProviderEpoch: operation.Delete.Ref.Mailbox.Provider.Epoch, RawID: operation.Delete.Ref.RawID}
			return evidence, evidence.Validate()
		}
	}
	return mail.RecoveryEvidence{}, ErrInvalidRequest
}

// afterProviderError is the sole point that translates Task 4's closed retry
// disposition into a durable journal state after the committed provider-start
// boundary. A ProviderError marked RetrySafe is the adapter's proof that
// repeating this exact semantic operation cannot duplicate an effect; the fact
// that the call began does not override that Task 4 contract. Unknown transport
// failure remains conservative, and an SMTP ambiguity becomes terminal only
// after this boundary. ctx is the caller's context; persist is the detached,
// bounded context every journal write here uses.
func (service *Service) afterProviderError(ctx, persist context.Context, entry mail.OperationJournal, attempt uint32, operation provider.Operation, err error, finalize draftFinalizer) (provider.OperationOutcome, error) {
	// A provider error seen after the request context was cancelled or expired
	// may describe only that ending, so it is never a definitive outcome (a
	// send must not become rejected) and its retry disposition is not trusted.
	// The effect is unknown: a submission becomes terminal delivery_uncertain,
	// which is never resent and never blocks the mailbox queue; every other
	// kind enters reconciliation, bounded by mail.OperationReconciliationWindow(kind).
	if ctxErr := ctx.Err(); ctxErr != nil {
		if operation.Kind == provider.OperationSubmit {
			if _, uncertainErr := service.finalizeDeliveryUncertain(persist, entry, finalize); uncertainErr != nil {
				return provider.OperationOutcome{}, uncertainErr
			}
			return provider.OperationOutcome{}, ctxErr
		}
		if _, reconcileErr := service.store.Reconcile(persist, service.account, entry.ID, entry.Digest, service.owner, service.now().UTC()); reconcileErr != nil {
			return provider.OperationOutcome{}, mapJournalError(reconcileErr)
		}
		return provider.OperationOutcome{}, ctxErr
	}
	if outcome, definitive := definitiveProviderError(err); definitive {
		if finalize != nil {
			if finalizeErr := finalize(persist, entry, outcome); finalizeErr != nil {
				return service.reconcileFinalizerFailure(persist, entry, finalizeErr)
			}
			return outcome, nil
		}
		result, encodeErr := encodeOutcome(outcome)
		if encodeErr != nil {
			return provider.OperationOutcome{}, ErrConflict
		}
		if _, completeErr := service.store.Complete(persist, service.account, entry.ID, entry.Digest, service.owner, journalState(outcome.State), result, outcome.ProviderReference, outcome.SentCopy); completeErr != nil {
			return provider.OperationOutcome{}, mapJournalError(completeErr)
		}
		return outcome, nil
	}
	var providerErr *provider.ProviderError
	if errors.As(err, &providerErr) {
		switch providerErr.Retry {
		case provider.RetrySafe:
			// A safe retry holds its mailbox's later actions back (the head is the oldest receipt), so it is
			// not retried for the length of an outage: the old flat one-second retry ran on until the provider
			// came back and then applied a change that could be hours old. After maximumSafeRetryAttempts
			// calls, about half an hour of backoff, a change that only touches message state ends rejected and
			// the queue moves on. A submission or a draft's child keeps retrying: its own finalizer decides.
			if attempt >= maximumSafeRetryAttempts && finalize == nil && operation.Kind != provider.OperationSubmit {
				exhausted := provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeProviderRejected, SentCopy: provider.SentCopyNotApplicable}
				result, encodeErr := encodeOutcome(exhausted)
				if encodeErr != nil {
					return provider.OperationOutcome{}, ErrConflict
				}
				if _, completeErr := service.store.Complete(persist, service.account, entry.ID, entry.Digest, service.owner, journalState(exhausted.State), result, "", exhausted.SentCopy); completeErr != nil {
					return provider.OperationOutcome{}, mapJournalError(completeErr)
				}
				return exhausted, nil
			}
			now := service.now().UTC()
			if _, retryErr := service.store.Retry(persist, service.account, entry.ID, entry.Digest, service.owner, now, retryDeadline(now, providerErr.RetryAfter, attempt)); retryErr != nil {
				return provider.OperationOutcome{}, mapJournalError(retryErr)
			}
			return provider.OperationOutcome{}, ErrProviderUnavailable
		case provider.RetryReconcileFirst:
			if _, reconcileErr := service.store.Reconcile(persist, service.account, entry.ID, entry.Digest, service.owner, service.now().UTC()); reconcileErr != nil {
				return provider.OperationOutcome{}, mapJournalError(reconcileErr)
			}
			return provider.OperationOutcome{}, ErrReconciliationRequired
		case provider.RetryNever:
			// definitiveProviderError above covers every current closed provider
			// tag. Keep this fail-closed guard for a future tag whose RetryNever
			// semantics have not yet been mapped to a public terminal outcome.
			return provider.OperationOutcome{}, ErrProviderUnavailable
		}
	}
	if operation.Kind == provider.OperationSubmit {
		return service.finalizeDeliveryUncertain(persist, entry, finalize)
	}
	if _, reconcileErr := service.store.Reconcile(persist, service.account, entry.ID, entry.Digest, service.owner, service.now().UTC()); reconcileErr != nil {
		return provider.OperationOutcome{}, mapJournalError(reconcileErr)
	}
	return provider.OperationOutcome{}, ErrReconciliationRequired
}

// finalizeDeliveryUncertain records the terminal SMTP ambiguity for a
// provider-started submission, through the draft finalizer when one owns it.
func (service *Service) finalizeDeliveryUncertain(persist context.Context, entry mail.OperationJournal, finalize draftFinalizer) (provider.OperationOutcome, error) {
	uncertain := provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}
	if finalize != nil {
		if finalizeErr := finalize(persist, entry, uncertain); finalizeErr != nil {
			return service.reconcileFinalizerFailure(persist, entry, finalizeErr)
		}
		return uncertain, nil
	}
	result, encodeErr := encodeOutcome(uncertain)
	if encodeErr != nil {
		return provider.OperationOutcome{}, ErrConflict
	}
	if _, completeErr := service.store.Complete(persist, service.account, entry.ID, entry.Digest, service.owner, mail.OperationDeliveryUncertain, result, "", uncertain.SentCopy); completeErr != nil {
		return provider.OperationOutcome{}, mapJournalError(completeErr)
	}
	return uncertain, nil
}

func (service *Service) reconcileFinalizerFailure(persist context.Context, entry mail.OperationJournal, cause error) (provider.OperationOutcome, error) {
	if _, err := service.store.Reconcile(persist, service.account, entry.ID, entry.Digest, service.owner, service.now().UTC()); err != nil {
		return provider.OperationOutcome{}, mapJournalError(err)
	}
	_ = cause // cause remains deliberately non-public; recovery is authoritative.
	return provider.OperationOutcome{}, ErrReconciliationRequired
}

// retryDeadline is when a safe retry may run again: the provider's Retry-After when it is longer, else a backoff
// that doubles with each attempt (attempt is the calls made so far, 1 after the first), between the two bounds.
func retryDeadline(now time.Time, retryAfter time.Duration, attempt uint32) time.Time {
	backoff := maximumRetryBackoff
	if shift := attempt; shift == 0 {
		backoff = minimumRetryBackoff
	} else if shift <= 16 {
		backoff = min(minimumRetryBackoff<<(shift-1), maximumRetryBackoff)
	}
	retryAfter = max(retryAfter, backoff)
	if retryAfter < minimumRetryBackoff {
		retryAfter = minimumRetryBackoff
	}
	if retryAfter > maximumRetryBackoff {
		retryAfter = maximumRetryBackoff
	}
	return now.Add(retryAfter)
}

// definitiveProviderError maps only Task 4 errors that explicitly declare
// RetryNever to a terminal semantic outcome. RetrySafe and
// RetryReconcileFirst are handled by afterProviderError's durable state
// transition rather than being inferred from a generic transport failure.
func definitiveProviderError(err error) (provider.OperationOutcome, bool) {
	var providerError *provider.ProviderError
	if !errors.As(err, &providerError) || providerError.Retry != provider.RetryNever {
		return provider.OperationOutcome{}, false
	}
	switch providerError.Tag {
	case provider.TagConflict:
		return provider.OperationOutcome{State: provider.OutcomeConflicted, Code: provider.CodePreconditionFailed, SentCopy: provider.SentCopyNotApplicable}, true
	case provider.TagUnsupported:
		return provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeUnsupported, SentCopy: provider.SentCopyNotApplicable}, true
	case provider.TagNotFound:
		return provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeNotFound, SentCopy: provider.SentCopyNotApplicable}, true
	case provider.TagAuthentication, provider.TagPermission:
		return provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied, SentCopy: provider.SentCopyNotApplicable}, true
	case provider.TagInvalid, provider.TagRateLimited, provider.TagUnavailable, provider.TagProtocol, provider.TagTLS, provider.TagResourceLimit, provider.TagClosed:
		return provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeProviderRejected, SentCopy: provider.SentCopyNotApplicable}, true
	default:
		return provider.OperationOutcome{}, false
	}
}

func (service *Service) session(logical identity.LogicalMailboxID) *session.Owner {
	return service.sessions[logical]
}

// applyDraftChild consumes a durable draft revision before each provider side
// effect. The final draft/recovery state is written by the finalizer while the
// child receipt is still executing, so a crash can never terminalize a child
// whose draft state is absent.
func (service *Service) applyDraftChild(ctx context.Context, principal sessionauth.Principal, canonical []byte, parent VerifiedParent, childID string, verified VerifiedDraft) (provider.OperationOutcome, error) {
	if verified.Action == "" {
		return provider.OperationOutcome{}, ErrUnauthorized
	}
	if draftExpectedRevisionOverflows(verified.Action, verified.ExpectedRevision) {
		// The signed request is authenticated but cannot be finalized without
		// uint64 wrap after provider I/O. Treat it as a deterministic parent
		// conflict before recording a child or touching the provider.
		return provider.OperationOutcome{}, errDraftPreRecordConflict
	}
	switch verified.Action {
	case DraftSave:
		return service.applyDraftSave(ctx, principal, canonical, parent, childID, verified)
	case DraftDelete:
		return service.applyDraftDelete(ctx, principal, canonical, parent, childID, verified)
	case DraftSend:
		return service.applyDraftSend(ctx, principal, canonical, parent, childID, verified)
	default:
		return provider.OperationOutcome{}, ErrUnauthorized
	}
}

func draftExpectedRevisionOverflows(action DraftAction, expected uint64) bool {
	return mail.ValidateDraftMutationExpectedRevision(mail.DraftMutationAction(action), expected) != nil
}

func (service *Service) applyDraftSave(ctx context.Context, principal sessionauth.Principal, canonical []byte, parent VerifiedParent, childID string, verified VerifiedDraft) (provider.OperationOutcome, error) {
	draft := verified.Draft
	if draft.ID != verified.DraftID && verified.DraftID != "" || draft.LogicalMailbox != parent.LogicalMailbox || verified.DraftsDestination.Logical != parent.LogicalMailbox {
		return provider.OperationOutcome{}, ErrUnauthorized
	}
	draftChild, err := draftChildEvidence(verified)
	if err != nil {
		return provider.OperationOutcome{}, mapVerifiedDraftEvidenceError(verified, err)
	}
	pending := draft
	pending.Revision = verified.ExpectedRevision + 1
	pending.UpdatedAt = service.now().UTC()
	pending.ProviderRef = nil
	pending.PreviousProviderRef = nil
	pending.DeletedAt = nil
	pending.SyncState = mail.DraftAppendPending
	op := provider.Operation{ID: childID, Kind: provider.OperationAppend, Append: &provider.AppendOperation{Destination: verified.DraftsDestination, Message: append([]byte(nil), pending.RFC5322...), MessageID: pending.RFCMessageID, Purpose: provider.AppendDraft}}
	prepare := func(entry mail.OperationJournal) error {
		current, err := service.store.ReadDraft(ctx, service.account, draft.ID)
		if verified.ExpectedRevision == 0 {
			if errors.Is(err, mail.ErrNotFound) {
				return service.saveDraft(ctx, pending, 0)
			}
			if err != nil {
				return err
			}
			if preparedDraftMatches(current, pending) {
				pending = current
				return nil
			}
			return mail.ErrConflict
		}
		if err != nil {
			return err
		}
		if preparedDraftMatches(current, pending) {
			pending = current
			return nil
		}
		if current.Revision != verified.ExpectedRevision || current.DeletedAt != nil || current.SyncState != mail.DraftAppended || current.ProviderRef == nil {
			return mail.ErrConflict
		}
		old := *current.ProviderRef
		pending.PreviousProviderRef = &old
		return service.saveDraft(ctx, pending, verified.ExpectedRevision)
	}
	return service.applyVerifiedWithHooks(ctx, canonical, VerifiedOperation{LogicalMailbox: parent.LogicalMailbox, AuthorityEpoch: parent.AuthorityEpoch, Operation: op, DraftChild: draftChild}, principal, prepare, service.finalizeDraftChild())
}

func (service *Service) applyDraftDelete(ctx context.Context, principal sessionauth.Principal, canonical []byte, parent VerifiedParent, childID string, verified VerifiedDraft) (provider.OperationOutcome, error) {
	// Read only to construct the provider command from durable data. The
	// mutation itself happens in prepare after Record has succeeded.
	initial, err := service.store.ReadDraft(ctx, service.account, verified.DraftID)
	if err != nil {
		if errors.Is(err, mail.ErrNotFound) {
			return provider.OperationOutcome{}, errDraftPreRecordConflict
		}
		return provider.OperationOutcome{}, mapJournalError(err)
	}
	if initial.LogicalMailbox != parent.LogicalMailbox || initial.ProviderRef == nil || verified.DraftMailbox.Logical != parent.LogicalMailbox || verified.DraftMailbox.Provider != initial.ProviderRef.Mailbox || verified.DraftMailbox.ExpectedUIDValidity == 0 {
		return provider.OperationOutcome{}, errDraftPreRecordConflict
	}
	draftChild, err := draftChildEvidence(verified)
	if err != nil {
		return provider.OperationOutcome{}, mapVerifiedDraftEvidenceError(verified, err)
	}
	pending := initial
	prepare := func(entry mail.OperationJournal) error {
		draft, err := service.store.ReadDraft(ctx, service.account, verified.DraftID)
		if err != nil {
			return err
		}
		if draft.LogicalMailbox != parent.LogicalMailbox || draft.ProviderRef == nil || draft.ProviderRef.Mailbox != verified.DraftMailbox.Provider {
			return mail.ErrConflict
		}
		if draft.Revision == verified.ExpectedRevision+1 && draft.SyncState == mail.DraftDeletePending && draft.DeletedAt != nil && draft.ProviderRef != nil && draft.PreviousProviderRef == nil {
			pending = draft
			return nil
		}
		if draft.Revision != verified.ExpectedRevision || draft.SyncState != mail.DraftAppended || draft.ProviderRef == nil || draft.DeletedAt != nil {
			return mail.ErrConflict
		}
		pending = draft
		pending.Revision++
		pending.SyncState = mail.DraftDeletePending
		pending.UpdatedAt = service.now().UTC()
		deletedAt := pending.UpdatedAt
		pending.DeletedAt = &deletedAt
		return service.saveDraft(ctx, pending, draft.Revision)
	}
	op := provider.Operation{ID: childID, Kind: provider.OperationDelete, Delete: &provider.DeleteOperation{Ref: provider.ProviderMessageRef{Mailbox: verified.DraftMailbox, RawID: initial.ProviderRef.RawID}}}
	return service.applyVerifiedWithHooks(ctx, canonical, VerifiedOperation{LogicalMailbox: parent.LogicalMailbox, AuthorityEpoch: parent.AuthorityEpoch, Operation: op, DraftChild: draftChild}, principal, prepare, service.finalizeDraftChild())
}

func (service *Service) applyDraftSend(ctx context.Context, principal sessionauth.Principal, canonical []byte, parent VerifiedParent, childID string, verified VerifiedDraft) (provider.OperationOutcome, error) {
	initial, err := service.store.ReadDraft(ctx, service.account, verified.DraftID)
	if err != nil {
		if errors.Is(err, mail.ErrNotFound) {
			return provider.OperationOutcome{}, errDraftPreRecordConflict
		}
		return provider.OperationOutcome{}, mapJournalError(err)
	}
	if savingForSend(initial, parent.LogicalMailbox, verified.ExpectedRevision) {
		return provider.OperationOutcome{}, ErrInProgress
	}
	if initial.LogicalMailbox != parent.LogicalMailbox || initial.ProviderRef == nil || initial.DeletedAt != nil || len(initial.From) != 1 || len(initial.To)+len(initial.CC) == 0 {
		return provider.OperationOutcome{}, errDraftPreRecordConflict
	}
	if recipients := service.recipientLimit.At(ctx); recipients > 0 && len(initial.To)+len(initial.CC)+len(initial.BCC) > recipients {
		return provider.OperationOutcome{}, ErrSendingLimitReached
	}
	draftChild, err := draftChildEvidence(verified)
	if err != nil {
		return provider.OperationOutcome{}, mapVerifiedDraftEvidenceError(verified, err)
	}
	pending := initial
	prepare := func(entry mail.OperationJournal) error {
		draft, err := service.store.ReadDraft(ctx, service.account, verified.DraftID)
		if err != nil {
			return err
		}
		if draft.LogicalMailbox != parent.LogicalMailbox || draft.ProviderRef == nil || draft.DeletedAt != nil {
			return mail.ErrConflict
		}
		if draft.Revision == verified.ExpectedRevision+1 && draft.SyncState == mail.DraftSendPending && preparedDraftContentMatches(draft, initial) {
			pending = draft
			return nil
		}
		if draft.Revision != verified.ExpectedRevision || draft.SyncState != mail.DraftAppended || !preparedDraftContentMatches(draft, initial) {
			return mail.ErrConflict
		}
		pending = draft
		pending.Revision++
		pending.SyncState = mail.DraftSendPending
		pending.UpdatedAt = service.now().UTC()
		return service.saveDraft(ctx, pending, draft.Revision)
	}
	recipients := make([]string, 0, len(initial.To)+len(initial.CC))
	for _, address := range append(append([]mail.Address(nil), initial.To...), initial.CC...) {
		recipients = append(recipients, address.Mailbox)
	}
	bcc := make([]string, 0, len(initial.BCC))
	for _, address := range initial.BCC {
		bcc = append(bcc, address.Mailbox)
	}
	op := provider.Operation{ID: childID, Kind: provider.OperationSubmit, Submit: &provider.SubmitOperation{EnvelopeFrom: initial.From[0].Mailbox, Recipients: recipients, BCC: bcc, Message: append([]byte(nil), initial.RFC5322...), MessageID: initial.RFCMessageID}}
	return service.applyVerifiedWithHooks(ctx, canonical, VerifiedOperation{LogicalMailbox: parent.LogicalMailbox, AuthorityEpoch: parent.AuthorityEpoch, Operation: op, DraftChild: draftChild}, principal, prepare, service.finalizeDraftChild())
}

// savingForSend says a send names the revision a save of this draft is still producing: the
// draft is one revision short of it with its bytes committed and its Drafts copy being
// filed (append_pending), or that save is being reconciled after a restart. The save's
// filing then moves it to exactly the revision the send names. A client may sign its send
// as soon as the Node took the save (the answer to a large save is pending while it is
// filed), so this is "not yet", answered pending with nothing recorded, never a conflict:
// a replay sends it once the save is applied, and conflicts as before if the save ends any
// other way. In this process the send's lane wait already orders it after a save still
// running here; this covers a save left to recovery.
func savingForSend(draft mail.Draft, logical identity.LogicalMailboxID, expected uint64) bool {
	return draft.LogicalMailbox == logical && draft.DeletedAt == nil && draft.ProviderRef == nil && expected > 0 && draft.Revision == expected-1 &&
		(draft.SyncState == mail.DraftAppendPending || draft.SyncState == mail.DraftReconciling)
}

func (service *Service) finalizeDraftChild() draftFinalizer {
	return func(ctx context.Context, entry mail.OperationJournal, outcome provider.OperationOutcome) error {
		result, err := encodeOutcome(outcome)
		if err != nil {
			return ErrConflict
		}
		_, err = service.store.FinalizeDraftChild(ctx, service.account, entry, service.owner, outcome, result, service.now().UTC())
		return err
	}
}

func draftChildEvidence(verified VerifiedDraft) (mail.DraftChildEvidence, error) {
	draftID := verified.DraftID
	if verified.Action == DraftSave {
		draftID = verified.Draft.ID
	}
	evidence := mail.DraftChildEvidence{DraftID: draftID, Action: mail.DraftMutationAction(verified.Action), ExpectedRevision: verified.ExpectedRevision}
	if evidence.Action == mail.DraftMutationSave {
		evidence.AppendDestination = verified.DraftsDestination.Provider
	}
	if err := evidence.ValidateForOperation(draftActionOperationKind(evidence.Action)); err != nil {
		return mail.DraftChildEvidence{}, err
	}
	return evidence, nil
}

// The verifier has already authenticated this draft's shape before service
// derives its child receipt. Revision headroom is therefore a deterministic
// durable-state conflict, not a second authorization decision: no child or
// provider work may begin, but the parent must still receive its replayable
// OutcomeConflicted receipt. Other impossible internal shapes fail closed.
func mapVerifiedDraftEvidenceError(verified VerifiedDraft, err error) error {
	if err != nil && draftExpectedRevisionOverflows(verified.Action, verified.ExpectedRevision) {
		return errDraftPreRecordConflict
	}
	return ErrUnauthorized
}

func draftActionOperationKind(action mail.DraftMutationAction) vocabulary.OperationKind {
	switch action {
	case mail.DraftMutationSave:
		return provider.OperationAppend
	case mail.DraftMutationDelete:
		return provider.OperationDelete
	case mail.DraftMutationSend:
		return provider.OperationSubmit
	default:
		return ""
	}
}

func deterministicChildOperationID(account identity.AccountID, parentKey string, ordinal int) string {
	var length [4]byte
	hash := sha256.New()
	_, _ = hash.Write([]byte("Plainpost.NodeMutationChild.v1"))
	accountText := account.String()
	binary.BigEndian.PutUint32(length[:], uint32(len(accountText)))
	_, _ = hash.Write(length[:])
	_, _ = hash.Write([]byte(accountText))
	binary.BigEndian.PutUint32(length[:], uint32(len(parentKey)))
	_, _ = hash.Write(length[:])
	_, _ = hash.Write([]byte(parentKey))
	binary.BigEndian.PutUint32(length[:], uint32(ordinal))
	_, _ = hash.Write(length[:])
	return base64.RawURLEncoding.EncodeToString(hash.Sum(nil))
}

func preparedDraftMatches(current, pending mail.Draft) bool {
	if current.ID != pending.ID || current.Revision != pending.Revision || current.LogicalMailbox != pending.LogicalMailbox || current.SyncState != pending.SyncState || current.DeletedAt != nil || current.ProviderRef != nil || !preparedDraftContentMatches(current, pending) {
		return false
	}
	if samePreparedDraftReference(current.PreviousProviderRef, pending.PreviousProviderRef) {
		return true
	}
	// A replacement's old provider reference is learned only during the first
	// successful prepare. Exact child replay has already admitted the same
	// parent/digest/signer/evidence; retain that persisted reference instead of
	// treating its own append-pending revision as stale.
	return pending.PreviousProviderRef == nil && current.PreviousProviderRef != nil
}

func preparedDraftContentMatches(left, right mail.Draft) bool {
	return left.ID == right.ID && left.LogicalMailbox == right.LogicalMailbox && left.RFCMessageID == right.RFCMessageID && bytes.Equal(left.RFC5322, right.RFC5322) && bytes.Equal(left.ContentDigest, right.ContentDigest)
}

func samePreparedDraftReference(left, right *mail.DraftProviderReference) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// saveDraft retains a full structured local revision before any future provider
// append/delete. It is package-private until the accepted signed draft contract
// arrives; exposing an alternate wire request here would create a second DTO.
func (service *Service) saveDraft(ctx context.Context, draft mail.Draft, expected uint64) error {
	if service == nil || ctx == nil || ctx.Err() != nil {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrInvalidRequest
	}
	if err := service.store.SaveDraft(ctx, service.account, draft, expected); err != nil {
		return mapJournalError(err)
	}
	return nil
}

// deletePersistedDraft writes the durable tombstone before any provider delete
// can be considered. Local drafts become deleted immediately; a provider-backed
// draft remains delete-pending and is unconditionally rejected by send paths
// until authoritative reconciliation completes.
func (service *Service) deletePersistedDraft(ctx context.Context, id mail.DraftID, expected uint64) error {
	if service == nil || ctx == nil {
		return ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	draft, err := service.store.ReadDraft(ctx, service.account, id)
	if err != nil {
		return mapJournalError(err)
	}
	if draft.Revision != expected || draft.DeletedAt != nil || draft.SyncState == mail.DraftDeleted || draft.SyncState == mail.DraftDeletePending {
		return ErrConflict
	}
	next := draft
	next.Revision++
	deletedAt := service.now().UTC()
	next.UpdatedAt = deletedAt
	next.DeletedAt = &deletedAt
	if next.ProviderRef == nil {
		next.SyncState = mail.DraftDeleted
	} else {
		next.SyncState = mail.DraftDeletePending
	}
	if err := service.store.SaveDraft(ctx, service.account, next, expected); err != nil {
		return mapJournalError(err)
	}
	return nil
}

func journalState(state provider.OperationState) mail.OperationState {
	switch state {
	case provider.OutcomeApplied:
		return mail.OperationApplied
	case provider.OutcomeRejected:
		return mail.OperationRejected
	case provider.OutcomeConflicted:
		return mail.OperationConflicted
	case provider.OutcomeDeliveryUncertain:
		return mail.OperationDeliveryUncertain
	default:
		return ""
	}
}

func storedOutcome(entry mail.OperationJournal) (provider.OperationOutcome, error) {
	if !entry.State.Terminal() {
		return provider.OperationOutcome{}, ErrConflict
	}
	outcome, err := decodeOutcome(entry.Result)
	if err != nil || journalState(outcome.State) != entry.State || outcome.ProviderReference != entry.ProviderReference || outcome.SentCopy != entry.SentCopyState {
		return provider.OperationOutcome{}, ErrConflict
	}
	return outcome, nil
}

func mapJournalError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, mail.ErrConflict), errors.Is(err, mail.ErrRevisionMismatch), errors.Is(err, mail.ErrStaleEpoch):
		return ErrConflict
	case errors.Is(err, mail.ErrNotFound):
		return ErrConflict
	default:
		return ErrProviderUnavailable
	}
}

// Outcome persistence is a bounded binary record, so exact provider results
// replay after restart without JSON field drift or a raw provider transcript.
func encodeOutcome(outcome provider.OperationOutcome) ([]byte, error) {
	return provider.EncodeOperationOutcomeV1(outcome)
}

func decodeOutcome(value []byte) (provider.OperationOutcome, error) {
	outcome, err := provider.DecodeOperationOutcomeV1(value)
	if err != nil {
		return provider.OperationOutcome{}, ErrConflict
	}
	return outcome, nil
}

type postgresJournal struct{ repository *postgres.Repository }

func (store postgresJournal) RecordParent(ctx context.Context, account identity.AccountID, operation mail.Operation) (mail.Operation, error) {
	return store.repository.RecordOperation(ctx, account, operation)
}
func (store postgresJournal) TransitionParent(ctx context.Context, account identity.AccountID, id string, state mail.OperationState, result []byte, reconciled bool) error {
	return store.repository.TransitionOperation(ctx, account, id, state, result, reconciled)
}
func (store postgresJournal) Read(ctx context.Context, account identity.AccountID, id string) (mail.OperationJournal, error) {
	return store.repository.ReadDurableOperation(ctx, account, id)
}
func (store postgresJournal) UnfinishedOperations(ctx context.Context, account identity.AccountID, limit int) ([]mail.OperationJournal, error) {
	return store.repository.UnfinishedDurableOperations(ctx, account, limit)
}
func (store postgresJournal) Record(ctx context.Context, account identity.AccountID, entry mail.OperationJournal) (mail.OperationJournal, error) {
	return store.repository.RecordDurableOperation(ctx, account, entry)
}
func (store postgresJournal) ClaimMailboxHead(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, owner string, now, expiresAt time.Time) (mail.OperationJournal, bool, error) {
	return store.repository.ClaimMailboxOperation(ctx, account, logical, owner, now, expiresAt)
}
func (store postgresJournal) MarkProviderStarted(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, owner string, now time.Time) (mail.OperationJournal, error) {
	return store.repository.MarkOperationProviderStarted(ctx, account, id, digest, owner, now)
}

// moveMessageNotes notes which message a recorded move concerns; the PostgreSQL journal implements it.
type moveMessageNotes interface {
	RememberMoveMessage(context.Context, identity.AccountID, identity.LogicalMailboxID, string, mail.DraftProviderReference) error
}

func (store postgresJournal) RememberMoveMessage(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, operationID string, source mail.DraftProviderReference) error {
	return store.repository.RememberMoveMessage(ctx, account, logical, operationID, source)
}
func (store postgresJournal) Retry(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, owner string, now, availableAt time.Time) (mail.OperationJournal, error) {
	return store.repository.RetryDurableOperation(ctx, account, id, digest, owner, now, availableAt)
}
func (store postgresJournal) Complete(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, owner string, state mail.OperationState, result []byte, providerReference string, sentCopy vocabulary.SentCopyState) (mail.OperationJournal, error) {
	return store.repository.CompleteDurableOperation(ctx, account, id, digest, owner, state, result, providerReference, sentCopy)
}
func (store postgresJournal) RejectUnstartedOperation(ctx context.Context, account identity.AccountID, expected mail.OperationJournal, owner string, now time.Time) (mail.OperationJournal, error) {
	return store.repository.RejectUnstartedOperation(ctx, account, expected, owner, now)
}
func (store postgresJournal) RejectPreparedDraftChild(ctx context.Context, account identity.AccountID, expected mail.OperationJournal, owner string, result []byte, now time.Time) (mail.OperationJournal, error) {
	return store.repository.RejectPreparedDraftChild(ctx, account, expected, owner, result, now)
}
func (store postgresJournal) FinalizeDraftChild(ctx context.Context, account identity.AccountID, expected mail.OperationJournal, owner string, outcome provider.OperationOutcome, result []byte, now time.Time) (mail.OperationJournal, error) {
	return store.repository.FinalizeDraftChild(ctx, account, expected, owner, outcome, result, now)
}
func (store postgresJournal) Reconcile(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, owner string, now time.Time) (mail.OperationJournal, error) {
	return store.repository.BeginOperationReconciliation(ctx, account, id, digest, owner, now)
}
func (store postgresJournal) Resolve(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, state mail.OperationState, result []byte, providerReference string, sentCopy vocabulary.SentCopyState) (mail.OperationJournal, error) {
	return store.repository.ResolveDurableOperation(ctx, account, id, digest, state, result, providerReference, sentCopy)
}
func (store postgresJournal) ExpireUnresolved(ctx context.Context, account identity.AccountID, id string, digest [sha256.Size]byte, now time.Time) (mail.OperationJournal, error) {
	return store.repository.ExpireUnresolvedOperation(ctx, account, id, digest, now)
}
func (store postgresJournal) SaveDraft(ctx context.Context, account identity.AccountID, draft mail.Draft, expected uint64) error {
	return store.repository.SaveDraft(ctx, account, draft, expected)
}
func (store postgresJournal) ReadDraft(ctx context.Context, account identity.AccountID, id mail.DraftID) (mail.Draft, error) {
	return store.repository.ReadDraft(ctx, account, id)
}

func (store postgresJournal) AppendActivity(ctx context.Context, account identity.AccountID, records []activity.Record) error {
	return store.repository.AppendActivity(ctx, account, records)
}
