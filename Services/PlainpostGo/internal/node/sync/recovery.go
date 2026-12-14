package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// gmailRecoveryObserver turns the supervisor's bounded recovery pass into a
// read-only Gmail observation: it discovers special-use views, synchronizes
// their durable checkpoints to caught-up state, and then queries the committed
// projection by an exact verifier-derived Message-ID. It deliberately never
// calls Apply, so absence/inconclusive discovery cannot become a resend.
type gmailRecoveryObserver struct {
	runtime    *Runtime
	repository *postgres.Repository
	// evidence answers the durable lookups; it is the repository in
	// production and a fake in unit tests.
	evidence recoveryEvidenceStore
}

// recoveryEvidenceStore is the observer's read-only durable evidence.
type recoveryEvidenceStore interface {
	FindAuthoritativeProviderMessage(context.Context, identity.AccountID, identity.LogicalMailboxID, mail.ProviderMailbox, string) (mail.DraftProviderReference, bool, error)
	HasAuthoritativeProviderMembership(context.Context, identity.AccountID, identity.LogicalMailboxID, mail.DraftProviderReference) (bool, error)
	ActiveProviderMailboxIDsWithRole(context.Context, identity.AccountID, identity.LogicalMailboxID, provider.SpecialUse) ([]string, error)
}

// recoveryObservationPageBound bounds the provider pages one observation
// may read to bring a view to a complete checkpoint. Committed pages are
// durable, so a view that needs more is resumed by the next recovery pass.
var recoveryObservationPageBound = 500

func newGmailRecoveryObserver(runtime *Runtime, repository *postgres.Repository) *gmailRecoveryObserver {
	observer := &gmailRecoveryObserver{runtime: runtime, repository: repository}
	if repository != nil {
		observer.evidence = repository
	}
	return observer
}

func (observer *gmailRecoveryObserver) ObserveOperation(ctx context.Context, entry mail.OperationJournal) (provider.OperationOutcome, bool, error) {
	if observer == nil || observer.runtime == nil || observer.evidence == nil || entry.LogicalMailbox == (identity.LogicalMailboxID{}) {
		return provider.OperationOutcome{}, false, mutation.ErrInvalidRequest
	}
	if entry.RecoveryEvidence.Kind != mail.RecoveryEvidenceKindMessageID {
		if entry.Kind == provider.OperationMove {
			// A move names its source membership and its destination, and the Node noted its
			// message: the projection can say whether it happened (NS-2).
			return observer.observeMove(ctx, entry)
		}
		if entry.Kind == provider.OperationDelete {
			// A delete names the membership it removes: the Node's copy of that folder says whether it
			// is gone (NS-2).
			return observer.observeDelete(ctx, entry)
		}
		// Other membership effects need accepted desired-state semantics that the
		// missing Milestone 3 signed type owns. Preserve the durable barrier
		// instead of guessing whether a current membership is success.
		return provider.OperationOutcome{}, false, nil
	}
	messageID := entry.RecoveryEvidence.MessageID
	roles := []provider.SpecialUse{provider.SpecialUseDrafts}
	if entry.Kind == provider.OperationSubmit {
		roles = []provider.SpecialUse{provider.SpecialUseSent}
	}
	views, complete, err := observer.authoritativeViews(ctx, entry.LogicalMailbox, roles)
	if err != nil || !complete {
		return provider.OperationOutcome{}, false, err
	}
	account, ok := observer.accountFor(entry.LogicalMailbox)
	if !ok {
		return provider.OperationOutcome{}, false, fmt.Errorf("%w: the logical mailbox has no running worker", mutation.ErrObservationUnavailable)
	}
	for _, mailbox := range views {
		if _, found, err := observer.evidence.FindAuthoritativeProviderMessage(ctx, account, entry.LogicalMailbox, mailbox.Provider, messageID); err != nil {
			return provider.OperationOutcome{}, false, err
		} else if found {
			if entry.Kind == provider.OperationSubmit {
				return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyObserved}, true, nil
			}
			return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, true, nil
		}
	}
	return provider.OperationOutcome{}, false, nil
}

// moveObservationStore reads what the projection says of a move; *postgres.Repository implements it. An evidence
// store without it observes no move, as before.
type moveObservationStore interface {
	ObserveMove(context.Context, identity.AccountID, identity.LogicalMailboxID, string, mail.DraftProviderReference, mail.ProviderMailbox) (postgres.MoveObservation, error)
}

// observeMove settles a move whose answer was lost. Both views are first brought to an authoritative checkpoint
// (a reconcile, so what left a folder is seen). Then the projection decides:
//
//   - the message left its source and is in the destination: the move was applied;
//   - it is still in its source and not in the destination: the move did not happen, and
//     mutation.ErrNotApplied sends it back to be tried again;
//   - anything else (in both, in neither, a message the Node did not note, a view on another epoch): not observed.
//     The head stays a barrier and ends conflicted when its window passes, as every such move used to.
func (observer *gmailRecoveryObserver) observeMove(ctx context.Context, entry mail.OperationJournal) (provider.OperationOutcome, bool, error) {
	moves, ok := observer.evidence.(moveObservationStore)
	source := mail.ProviderMailbox{ID: entry.RecoveryEvidence.ProviderMailboxID, Epoch: entry.RecoveryEvidence.ProviderEpoch}
	destination := entry.MoveDestination
	if !ok || source.Validate() != nil || destination.Validate() != nil || source.ID == destination.ID {
		return provider.OperationOutcome{}, false, nil
	}
	views, complete, err := observer.authoritativeMailboxes(ctx, entry.LogicalMailbox, map[string]struct{}{source.ID: {}, destination.ID: {}})
	if err != nil || !complete {
		return provider.OperationOutcome{}, false, err
	}
	// The move was recorded against these generations; a view that has moved to another one says nothing of it.
	current := make(map[string]uint64, len(views))
	for _, view := range views {
		current[view.Provider.ID] = view.Provider.Epoch
	}
	if current[source.ID] != source.Epoch || current[destination.ID] != destination.Epoch {
		return provider.OperationOutcome{}, false, nil
	}
	account, ok := observer.accountFor(entry.LogicalMailbox)
	if !ok {
		return provider.OperationOutcome{}, false, fmt.Errorf("%w: the logical mailbox has no running worker", mutation.ErrObservationUnavailable)
	}
	observation, err := moves.ObserveMove(ctx, account, entry.LogicalMailbox, entry.ID, mail.DraftProviderReference{Mailbox: source, RawID: entry.RecoveryEvidence.RawID}, destination)
	if err != nil {
		return provider.OperationOutcome{}, false, err
	}
	switch {
	case observation.Applied():
		return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, true, nil
	case observation.NotApplied():
		return provider.OperationOutcome{}, false, mutation.ErrNotApplied
	}
	return provider.OperationOutcome{}, false, nil
}

// observeDelete settles a delete whose answer was lost, from the Node's own copy of the folder. The folder's view
// is first brought to an authoritative checkpoint (a reconcile, so what left it is seen). Then:
//
//   - the membership the delete named is gone: the delete was applied (whatever removed it, the message is out of
//     the folder, which is all a delete asks);
//   - it is still there: the delete did not happen, and mutation.ErrNotApplied sends it back to be tried again;
//   - the view is on another generation than the delete was recorded against: not observed. The head stays a
//     barrier and ends conflicted when its window passes, as every such delete used to.
func (observer *gmailRecoveryObserver) observeDelete(ctx context.Context, entry mail.OperationJournal) (provider.OperationOutcome, bool, error) {
	source := mail.ProviderMailbox{ID: entry.RecoveryEvidence.ProviderMailboxID, Epoch: entry.RecoveryEvidence.ProviderEpoch}
	if source.Validate() != nil || entry.RecoveryEvidence.RawID == "" {
		return provider.OperationOutcome{}, false, nil
	}
	views, complete, err := observer.authoritativeMailboxes(ctx, entry.LogicalMailbox, map[string]struct{}{source.ID: {}})
	if err != nil || !complete {
		return provider.OperationOutcome{}, false, err
	}
	if len(views) != 1 || views[0].Provider != source {
		return provider.OperationOutcome{}, false, nil
	}
	account, ok := observer.accountFor(entry.LogicalMailbox)
	if !ok {
		return provider.OperationOutcome{}, false, fmt.Errorf("%w: the logical mailbox has no running worker", mutation.ErrObservationUnavailable)
	}
	present, err := observer.evidence.HasAuthoritativeProviderMembership(ctx, account, entry.LogicalMailbox, mail.DraftProviderReference{Mailbox: source, RawID: entry.RecoveryEvidence.RawID})
	if err != nil {
		return provider.OperationOutcome{}, false, err
	}
	if present {
		return provider.OperationOutcome{}, false, mutation.ErrNotApplied
	}
	return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, true, nil
}

func (observer *gmailRecoveryObserver) ObserveDraft(ctx context.Context, draft mail.Draft) (mail.Draft, bool, error) {
	if observer == nil || observer.runtime == nil || observer.evidence == nil || draft.LogicalMailbox == (identity.LogicalMailboxID{}) {
		return mail.Draft{}, false, mutation.ErrInvalidRequest
	}
	views, complete, err := observer.authoritativeViews(ctx, draft.LogicalMailbox, []provider.SpecialUse{provider.SpecialUseDrafts})
	if err != nil || !complete {
		return mail.Draft{}, false, err
	}
	account, ok := observer.accountFor(draft.LogicalMailbox)
	if !ok {
		return mail.Draft{}, false, fmt.Errorf("%w: the logical mailbox has no running worker", mutation.ErrObservationUnavailable)
	}
	switch draft.SyncState {
	case mail.DraftAppendPending:
		for _, mailbox := range views {
			reference, found, err := observer.evidence.FindAuthoritativeProviderMessage(ctx, account, draft.LogicalMailbox, mailbox.Provider, draft.RFCMessageID)
			if err != nil {
				return mail.Draft{}, false, err
			}
			if !found {
				continue
			}
			next := draft.Clone()
			next.Revision++
			next.ProviderRef = &reference
			if next.PreviousProviderRef != nil {
				next.SyncState = mail.DraftDeletePending
			} else {
				next.SyncState = mail.DraftAppended
			}
			next.UpdatedAt = observer.runtime.hooks.now().UTC()
			return next, true, nil
		}
	case mail.DraftReconciling:
		if draft.ProviderRef == nil {
			if len(views) != 1 {
				return mail.Draft{}, false, mutation.ErrConflict
			}
			if draft.PreviousProviderRef != nil && draft.PreviousProviderRef.Mailbox != views[0].Provider {
				// A local provider generation rolled before the signed child could
				// reach provider start. Its prior ref is evidence only, not an
				// append/delete target. Rebind from this single complete current
				// Drafts view by the exact persisted Message-ID.
				reference, found, err := observer.evidence.FindAuthoritativeProviderMessage(ctx, account, draft.LogicalMailbox, views[0].Provider, draft.RFCMessageID)
				if err != nil {
					return mail.Draft{}, false, err
				}
				return rebindProviderEpochChangedDraft(draft, views[0], draft.RFCMessageID, reference, found, observer.runtime.hooks.now().UTC())
			}
			// APPEND reached (or may have reached) the provider. A matching
			// Message-ID in the synchronized Drafts projection is the only proof
			// used to install a new provider ref.
			for _, mailbox := range views {
				reference, found, err := observer.evidence.FindAuthoritativeProviderMessage(ctx, account, draft.LogicalMailbox, mailbox.Provider, draft.RFCMessageID)
				if err != nil {
					return mail.Draft{}, false, err
				}
				if !found {
					continue
				}
				next := draft.Clone()
				next.Revision++
				next.ProviderRef = &reference
				if next.PreviousProviderRef != nil {
					next.SyncState = mail.DraftDeletePending
				} else {
					next.SyncState = mail.DraftAppended
				}
				next.UpdatedAt = observer.runtime.hooks.now().UTC()
				return next, true, nil
			}
			return mail.Draft{}, false, nil
		}
		if draft.PreviousProviderRef != nil {
			// Replacement cleanup is resolved only by absence of the *old* exact
			// membership. The newly appended ref stays intact.
			present, err := observer.evidence.HasAuthoritativeProviderMembership(ctx, account, draft.LogicalMailbox, *draft.PreviousProviderRef)
			if err != nil {
				return mail.Draft{}, false, err
			}
			if !present {
				next := draft.Clone()
				next.Revision++
				next.PreviousProviderRef = nil
				next.SyncState = mail.DraftAppended
				next.UpdatedAt = observer.runtime.hooks.now().UTC()
				return next, true, nil
			}
			return mail.Draft{}, false, nil
		}
		if draft.DeletedAt != nil {
			present, err := observer.evidence.HasAuthoritativeProviderMembership(ctx, account, draft.LogicalMailbox, *draft.ProviderRef)
			if err != nil {
				return mail.Draft{}, false, err
			}
			if !present {
				next := draft.Clone()
				next.Revision++
				next.SyncState = mail.DraftDeleted
				next.UpdatedAt = observer.runtime.hooks.now().UTC()
				return next, true, nil
			}
		}
	case mail.DraftDeletePending:
		target := draft.ProviderRef
		if draft.PreviousProviderRef != nil {
			target = draft.PreviousProviderRef
		}
		if target == nil {
			return mail.Draft{}, false, mutation.ErrConflict
		}
		present, err := observer.evidence.HasAuthoritativeProviderMembership(ctx, account, draft.LogicalMailbox, *target)
		if err != nil {
			return mail.Draft{}, false, err
		}
		if !present {
			next := draft.Clone()
			next.Revision++
			if next.PreviousProviderRef != nil {
				next.PreviousProviderRef = nil
				next.SyncState = mail.DraftAppended
			} else {
				next.SyncState = mail.DraftDeleted
			}
			next.UpdatedAt = observer.runtime.hooks.now().UTC()
			return next, true, nil
		}
	}
	return mail.Draft{}, false, nil
}

// rebindProviderEpochChangedDraft resolves the narrow state emitted after a
// repository-verified local provider-generation rollover. The caller supplies
// the one complete current Drafts view and the exact persisted Message-ID it
// queried; this helper never treats an old ref as an IMAP target or rebuilds
// draft content. Found evidence installs only that current-generation ref;
// complete absence returns the exact local composition to DraftLocal.
func rebindProviderEpochChangedDraft(draft mail.Draft, current provider.MailboxRef, messageID string, reference mail.DraftProviderReference, found bool, now time.Time) (mail.Draft, bool, error) {
	if draft.SyncState != mail.DraftReconciling || draft.LogicalMailbox == (identity.LogicalMailboxID{}) || draft.ProviderRef != nil || draft.PreviousProviderRef == nil || draft.RFCMessageID == "" || messageID != draft.RFCMessageID || current.Logical != draft.LogicalMailbox || current.Provider.Validate() != nil || current.ExpectedUIDValidity == 0 || draft.PreviousProviderRef.Mailbox == current.Provider || now.IsZero() {
		return mail.Draft{}, false, mutation.ErrConflict
	}
	next := draft.Clone()
	next.Revision++
	next.UpdatedAt = now.UTC()
	next.DeletedAt = nil
	next.PreviousProviderRef = nil
	if found {
		if reference.Mailbox != current.Provider || reference.RawID == "" {
			return mail.Draft{}, false, mutation.ErrConflict
		}
		next.ProviderRef = &reference
		next.SyncState = mail.DraftAppended
	} else {
		next.ProviderRef = nil
		next.SyncState = mail.DraftLocal
	}
	if err := next.Validate(draft.Revision); err != nil {
		return mail.Draft{}, false, mutation.ErrConflict
	}
	return next, true, nil
}

// PrepareDraft selects the actual configured Gmail Drafts view and produces a
// one-shot provider operation. The supervisor persists execution.Started
// first; no observer path can call ApplyDraft without that durable boundary.
func (observer *gmailRecoveryObserver) PrepareDraft(ctx context.Context, draft mail.Draft) (mutation.DraftExecution, bool, error) {
	if observer == nil || observer.runtime == nil || draft.LogicalMailbox == (identity.LogicalMailboxID{}) {
		return mutation.DraftExecution{}, false, mutation.ErrInvalidRequest
	}
	views, complete, err := observer.authoritativeViews(ctx, draft.LogicalMailbox, []provider.SpecialUse{provider.SpecialUseDrafts})
	if err != nil || !complete || len(views) != 1 {
		return mutation.DraftExecution{}, false, err
	}
	started := draft.Clone()
	started.Revision++
	started.UpdatedAt = observer.runtime.hooks.now().UTC()
	started.SyncState = mail.DraftReconciling
	switch draft.SyncState {
	case mail.DraftAppendPending:
		operation := provider.Operation{
			ID:   draftRecoveryOperationID(draft, "append"),
			Kind: provider.OperationAppend,
			Append: &provider.AppendOperation{
				Destination: views[0],
				Message:     append([]byte(nil), draft.RFC5322...),
				MessageID:   draft.RFCMessageID,
				Purpose:     provider.AppendDraft,
			},
		}
		return mutation.DraftExecution{Started: started, Operation: operation}, true, nil
	case mail.DraftDeletePending:
		target := draft.ProviderRef
		if draft.PreviousProviderRef != nil {
			target = draft.PreviousProviderRef
		}
		if target == nil || target.Mailbox != views[0].Provider {
			// The durable ref must still name the actual configured Drafts view.
			// An old epoch/reconfigured folder is reconciled from projection, not
			// sent to a guessed or request-selected provider destination.
			return mutation.DraftExecution{}, false, mutation.ErrConflict
		}
		operation := provider.Operation{
			ID:     draftRecoveryOperationID(draft, "delete"),
			Kind:   provider.OperationDelete,
			Delete: &provider.DeleteOperation{Ref: provider.ProviderMessageRef{Mailbox: views[0], RawID: target.RawID}},
		}
		return mutation.DraftExecution{Started: started, Operation: operation}, true, nil
	default:
		return mutation.DraftExecution{}, false, nil
	}
}

// ApplyDraft enters only the session owner's mutation lane. It does not
// update durable state; Supervisor does that immediately before and after this
// callback, preserving the exact APPEND/DELETE ambiguity boundary.
func (observer *gmailRecoveryObserver) ApplyDraft(ctx context.Context, operation provider.Operation) (provider.OperationOutcome, error) {
	if observer == nil || observer.runtime == nil || operation.Validate() != nil {
		return provider.OperationOutcome{}, mutation.ErrInvalidRequest
	}
	var logical identity.LogicalMailboxID
	switch operation.Kind {
	case provider.OperationAppend:
		if operation.Append == nil {
			return provider.OperationOutcome{}, mutation.ErrInvalidRequest
		}
		logical = operation.Append.Destination.Logical
	case provider.OperationDelete:
		if operation.Delete == nil {
			return provider.OperationOutcome{}, mutation.ErrInvalidRequest
		}
		logical = operation.Delete.Ref.Mailbox.Logical
	default:
		return provider.OperationOutcome{}, mutation.ErrInvalidRequest
	}
	_, owner, _, ok := observer.logicalWorkers(logical)
	if !ok {
		return provider.OperationOutcome{}, fmt.Errorf("%w: the logical mailbox has no running worker", mutation.ErrObservationUnavailable)
	}
	var outcome provider.OperationOutcome
	err := owner.WithMutation(ctx, func(providerSession provider.ProviderSession) error {
		var applyErr error
		outcome, applyErr = providerSession.Apply(ctx, operation)
		return applyErr
	})
	return outcome, err
}

func draftRecoveryOperationID(draft mail.Draft, phase string) string {
	// RFC Message-ID is bounded but unsuitable as a provider operation ID due
	// to punctuation/length. The deterministic digest keeps crash observation
	// correlation private and bounded without inventing a public draft DTO.
	digest := sha256.Sum256([]byte(string(draft.ID) + ":" + fmt.Sprintf("%d", draft.Revision) + ":" + phase))
	return "draft-" + phase + "-" + hex.EncodeToString(digest[:16])
}

// authoritativeViews finds the views carrying each role, then synchronizes
// only those configured views until a complete durable checkpoint is reached.
// A Gmail account's roles come from the session's special-use LIST; a generic
// account's come from its stored catalog (its import or setup roles), since a
// generic server may flag none (Purelymail) or flag a different mailbox. A
// missing role is inconclusive rather than an error: the head is not observed.
// A view that cannot be read now, including one with no running worker, is an
// unavailable observation.
func (observer *gmailRecoveryObserver) authoritativeViews(ctx context.Context, logical identity.LogicalMailboxID, roles []provider.SpecialUse) ([]provider.MailboxRef, bool, error) {
	account, owner, workers, ok := observer.logicalWorkers(logical)
	if !ok || account.IsZero() || owner == nil {
		return nil, false, fmt.Errorf("%w: the logical mailbox has no running worker", mutation.ErrObservationUnavailable)
	}
	wanted, err := observer.roleMailboxes(ctx, account, logical, owner, roles)
	if err != nil {
		return nil, false, err
	}
	if wanted == nil {
		return nil, false, nil
	}
	return observer.syncMailboxes(ctx, logical, workers, wanted)
}

// authoritativeMailboxes is authoritativeViews for provider mailboxes named by ID instead of by role.
func (observer *gmailRecoveryObserver) authoritativeMailboxes(ctx context.Context, logical identity.LogicalMailboxID, wanted map[string]struct{}) ([]provider.MailboxRef, bool, error) {
	account, owner, workers, ok := observer.logicalWorkers(logical)
	if !ok || account.IsZero() || owner == nil {
		return nil, false, fmt.Errorf("%w: the logical mailbox has no running worker", mutation.ErrObservationUnavailable)
	}
	return observer.syncMailboxes(ctx, logical, workers, wanted)
}

// syncMailboxes brings the wanted mailboxes' views to an authoritative checkpoint, in mailbox order; false when a
// wanted mailbox has no running view or a view is not complete yet.
func (observer *gmailRecoveryObserver) syncMailboxes(ctx context.Context, logical identity.LogicalMailboxID, workers []workerKey, wanted map[string]struct{}) ([]provider.MailboxRef, bool, error) {
	selected := make([]workerKey, 0, len(wanted))
	for _, key := range workers {
		if _, use := wanted[key.mailbox]; use {
			selected = append(selected, key)
		}
	}
	if len(selected) != len(wanted) {
		return nil, false, nil
	}
	sort.Slice(selected, func(left, right int) bool {
		return selected[left].mailbox < selected[right].mailbox
	})
	views := make([]provider.MailboxRef, 0, len(selected))
	for _, key := range selected {
		state, complete, err := observer.syncToAuthoritativeCheckpoint(ctx, key)
		if err != nil || !complete {
			return nil, false, err
		}
		if state.ObservedUIDValidity == 0 {
			return nil, false, fmt.Errorf("%w: the view has no observed UIDVALIDITY yet", mutation.ErrObservationUnavailable)
		}
		views = append(views, provider.MailboxRef{Logical: logical, Provider: state.Provider, ExpectedUIDValidity: state.ObservedUIDValidity})
	}
	return views, true, nil
}

// roleMailboxes returns the provider mailbox IDs carrying the roles, one per
// role, or nil when any role has no mailbox.
func (observer *gmailRecoveryObserver) roleMailboxes(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, owner *SessionOwner, roles []provider.SpecialUse) (map[string]struct{}, error) {
	generic := false
	var catalog provider.MailboxCatalog
	if err := owner.WithSession(ctx, func(providerSession provider.ProviderSession) error {
		if providerSession.Capabilities().Provider == provider.ProviderGeneric {
			generic = true
			return nil
		}
		var err error
		catalog, err = providerSession.DiscoverMailboxes(ctx)
		return err
	}); err != nil {
		return nil, err
	}
	wanted := make(map[string]struct{}, len(roles))
	if generic {
		if observer.evidence == nil {
			return nil, mutation.ErrInvalidRequest
		}
		for _, role := range roles {
			ids, err := observer.evidence.ActiveProviderMailboxIDsWithRole(ctx, account, logical, role)
			if err != nil {
				return nil, err
			}
			if len(ids) != 1 {
				return nil, nil
			}
			wanted[ids[0]] = struct{}{}
		}
	} else {
		if err := catalog.Validate(); err != nil {
			return nil, err
		}
		for _, descriptor := range catalog.Mailboxes {
			if !descriptor.Selectable {
				continue
			}
			for _, role := range roles {
				if descriptor.SpecialUse == role {
					wanted[descriptor.ID] = struct{}{}
				}
			}
		}
	}
	if len(wanted) != len(roles) {
		return nil, nil
	}
	return wanted, nil
}

func (observer *gmailRecoveryObserver) syncToAuthoritativeCheckpoint(ctx context.Context, key workerKey) (mail.MailboxCheckpoint, bool, error) {
	for page := 0; page < recoveryObservationPageBound; page++ {
		outcome, err := observer.runtime.syncOne(ctx, key, true, nil, true)
		if err != nil {
			var deferred *retryDeferred
			if errors.Is(err, errWorkerBlocked) || errors.As(err, &deferred) {
				// The view cannot be read now; that says nothing about the
				// operation's effect. Recovery treats it as not observed.
				return mail.MailboxCheckpoint{}, false, fmt.Errorf("%w: %w", mutation.ErrObservationUnavailable, err)
			}
			return mail.MailboxCheckpoint{}, false, err
		}
		if outcome.epochReset || outcome.hasMore {
			continue
		}
		if !outcome.state.BaselineComplete {
			return outcome.state, false, nil
		}
		return outcome.state, true, nil
	}
	// Every page read so far is committed; the next recovery pass resumes
	// from there. Until then the head is simply not observed.
	return mail.MailboxCheckpoint{}, false, fmt.Errorf("%w: the view needs more than %d pages", mutation.ErrObservationUnavailable, recoveryObservationPageBound)
}

func (observer *gmailRecoveryObserver) logicalWorkers(logical identity.LogicalMailboxID) (identity.AccountID, *SessionOwner, []workerKey, bool) {
	if observer == nil || observer.runtime == nil {
		return identity.AccountID{}, nil, nil, false
	}
	observer.runtime.mu.Lock()
	defer observer.runtime.mu.Unlock()
	var account identity.AccountID
	var owner *SessionOwner
	keys := make([]workerKey, 0)
	for key, worker := range observer.runtime.workers {
		if key.logical != logical {
			continue
		}
		if account.IsZero() {
			account = worker.worker.Account
			owner = worker.worker.Owner
		} else if account != worker.worker.Account || owner != worker.worker.Owner {
			return identity.AccountID{}, nil, nil, false
		}
		keys = append(keys, key)
	}
	if account.IsZero() || owner == nil || len(keys) == 0 {
		return identity.AccountID{}, nil, nil, false
	}
	return account, owner, keys, true
}

func (observer *gmailRecoveryObserver) accountFor(logical identity.LogicalMailboxID) (identity.AccountID, bool) {
	account, _, _, ok := observer.logicalWorkers(logical)
	return account, ok
}
