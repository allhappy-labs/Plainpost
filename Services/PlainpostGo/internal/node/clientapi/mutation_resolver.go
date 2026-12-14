package clientapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/archivefolder"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// mutationResolutionStore is repository-only routing evidence. No value from
// the signed client operation is a provider mailbox/message reference.
type mutationResolutionStore interface {
	ResolveClientMutationMessage(context.Context, identity.AccountID, identity.LogicalMailboxID, uint64, string) (provider.ProviderMessageRef, error)
	ResolveClientMutationLabel(context.Context, identity.AccountID, identity.LogicalMailboxID, uint64, string) (mail.ProviderLabel, error)
	ResolveClientMutationSpecialUseMailbox(context.Context, identity.AccountID, identity.LogicalMailboxID, uint64, provider.SpecialUse) (provider.MailboxRef, error)
	// ResolveClientMutationMailboxPath resolves a mailbox path the Node itself
	// published (mirror coordinates) to an active mailbox of that logical
	// mailbox; any other path is not found.
	ResolveClientMutationMailboxPath(context.Context, identity.AccountID, identity.LogicalMailboxID, uint64, string) (provider.MailboxRef, error)
	ResolveClientMutationDraft(context.Context, identity.AccountID, identity.LogicalMailboxID, uint64, mail.DraftID) (provider.MailboxRef, error)
	ResolveClientMutationDraftForSubmit(context.Context, identity.AccountID, identity.LogicalMailboxID, uint64, mail.DraftID) error
	// ReadDraftUploadContent returns the exact bytes a referenced save_draft names: a
	// completed, unexpired draft upload of the account with that SHA-256 and size, else a
	// stored draft of the account whose content has that digest and size (a replay after
	// the upload was consumed or expired). Anything else is mail.ErrNotFound.
	ReadDraftUploadContent(context.Context, identity.AccountID, [sha256.Size]byte, int64, time.Time) ([]byte, error)
}

type mutationSemanticResolver struct {
	store mutationResolutionStore
	now   func() time.Time
	// archiveFolders, when set, sets up an Archive folder for an account that has no
	// archive mailbox (archivefolder.Ensurer).
	archiveFolders ArchiveFolderStarter
}

// ArchiveFolderStarter starts giving an account without an archive mailbox an Archive
// folder (archivefolder.Ensurer.Begin) and answers at once: archivefolder.ErrPending
// while it is set up, archivefolder.ErrRefused when the account gets none.
type ArchiveFolderStarter interface {
	Begin(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) error
}

func newMutationSemanticResolver(store mutationResolutionStore, now func() time.Time) (*mutationSemanticResolver, error) {
	if store == nil || now == nil {
		return nil, mutation.ErrInvalidRequest
	}
	return &mutationSemanticResolver{store: store, now: now}, nil
}

// missingArchive answers an archive on an account with no archive mailbox. It starts
// setting up the Archive folder and asks the client to try again shortly (the folder
// can't be awaited here: the runtime reconfiguration that syncs it drains running
// mutations). Without an ensurer, or when the account gets no folder (Gmail, a refused
// CREATE), the archive stays not found, as before.
func (resolver *mutationSemanticResolver) missingArchive(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, notFound error) error {
	if resolver.archiveFolders == nil {
		return notFound
	}
	switch err := resolver.archiveFolders.Begin(ctx, account, logical); {
	case errors.Is(err, archivefolder.ErrPending):
		return mutation.ErrProviderUnavailable
	case err == nil, errors.Is(err, archivefolder.ErrRefused), errors.Is(err, archivefolder.ErrUnconfigured):
		return notFound
	default:
		return err // the repository's trouble: retried, or not found as it says
	}
}

// waitForObservation answers a destination mailbox that exists but whose
// first sync (right after the import) has not observed it yet: the client is
// asked to try again shortly (unavailable records nothing) rather than the
// operation settled as a durable conflict for its idempotency key. Any other
// error is passed on.
func waitForObservation(err error) error {
	if errors.Is(err, mail.ErrMailboxNotObserved) {
		return mutation.ErrProviderUnavailable
	}
	return err
}

// ResolveOperationOrdinal creates one provider operation only after the
// mutation service has found that ordinal's receipt unresolved. It does not
// inspect or emit client-selected provider identifiers.
func (resolver *mutationSemanticResolver) ResolveOperationOrdinal(ctx context.Context, principal sessionauth.Principal, operation Operation, ordinal int) (mutation.ResolvedChild, error) {
	if resolver == nil || resolver.store == nil || ctx == nil {
		return mutation.ResolvedChild{}, mutation.ErrInvalidRequest
	}
	parent, err := mutationParentFromOperation(principal, operation)
	if err != nil || ordinal < 0 || ordinal >= parent.ChildCount {
		return mutation.ResolvedChild{}, mutation.ErrInvalidRequest
	}
	variant := operation.Unsigned.Variant
	switch variant.Kind {
	case "set_read":
		ref, err := resolver.store.ResolveClientMutationMessage(ctx, principal.AccountID, parent.LogicalMailbox, parent.AuthorityEpoch, variant.MessageIDs[ordinal])
		if err != nil {
			return mutation.ResolvedChild{}, err
		}
		flags := &provider.SetFlagsOperation{Ref: ref}
		if *variant.Read {
			flags.Add = []provider.MessageFlag{provider.FlagSeen}
		} else {
			flags.Remove = []provider.MessageFlag{provider.FlagSeen}
		}
		return mutation.ResolvedChild{Ordinal: ordinal, Operation: provider.Operation{Kind: provider.OperationSetFlags, SetFlags: flags}}, nil
	case "set_labels":
		ref, err := resolver.store.ResolveClientMutationMessage(ctx, principal.AccountID, parent.LogicalMailbox, parent.AuthorityEpoch, variant.MessageIDs[ordinal])
		if err != nil {
			return mutation.ResolvedChild{}, err
		}
		add, err := resolver.resolveLabels(ctx, principal.AccountID, parent, variant.AddLabelIDs)
		if err != nil {
			return mutation.ResolvedChild{}, err
		}
		remove, err := resolver.resolveLabels(ctx, principal.AccountID, parent, variant.RemoveLabelIDs)
		if err != nil {
			return mutation.ResolvedChild{}, err
		}
		return mutation.ResolvedChild{Ordinal: ordinal, Operation: provider.Operation{Kind: provider.OperationSetLabels, SetLabels: &provider.SetLabelsOperation{Ref: ref, Add: add, Remove: remove}}}, nil
	case "archive":
		ref, err := resolver.store.ResolveClientMutationMessage(ctx, principal.AccountID, parent.LogicalMailbox, parent.AuthorityEpoch, variant.MessageIDs[ordinal])
		if err != nil {
			return mutation.ResolvedChild{}, err
		}
		destination, err := resolver.store.ResolveClientMutationSpecialUseMailbox(ctx, principal.AccountID, parent.LogicalMailbox, parent.AuthorityEpoch, provider.SpecialUseAll)
		if errors.Is(err, mail.ErrNotFound) && !errors.Is(err, mail.ErrMailboxNotObserved) {
			// Gmail archives to All Mail; a generic IMAP account to its Archive folder.
			destination, err = resolver.store.ResolveClientMutationSpecialUseMailbox(ctx, principal.AccountID, parent.LogicalMailbox, parent.AuthorityEpoch, provider.SpecialUseArchive)
			if errors.Is(err, mail.ErrNotFound) && !errors.Is(err, mail.ErrMailboxNotObserved) {
				err = resolver.missingArchive(ctx, principal.AccountID, parent.LogicalMailbox, err)
			}
		}
		if err != nil {
			return mutation.ResolvedChild{}, waitForObservation(err)
		}
		return mutation.ResolvedChild{Ordinal: ordinal, Operation: provider.Operation{Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: ref, Destination: destination, Archive: true}}}, nil
	case "move":
		ref, err := resolver.store.ResolveClientMutationMessage(ctx, principal.AccountID, parent.LogicalMailbox, parent.AuthorityEpoch, variant.MessageIDs[ordinal])
		if err != nil {
			return mutation.ResolvedChild{}, err
		}
		destination, err := resolver.store.ResolveClientMutationMailboxPath(ctx, principal.AccountID, parent.LogicalMailbox, parent.AuthorityEpoch, variant.DestinationMailboxPath)
		if err != nil {
			return mutation.ResolvedChild{}, waitForObservation(err)
		}
		return mutation.ResolvedChild{Ordinal: ordinal, Operation: provider.Operation{Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: ref, Destination: destination}}}, nil
	case "set_flagged":
		ref, err := resolver.store.ResolveClientMutationMessage(ctx, principal.AccountID, parent.LogicalMailbox, parent.AuthorityEpoch, variant.MessageIDs[ordinal])
		if err != nil {
			return mutation.ResolvedChild{}, err
		}
		flags := &provider.SetFlagsOperation{Ref: ref}
		if *variant.Flagged {
			flags.Add = []provider.MessageFlag{provider.FlagFlagged}
		} else {
			flags.Remove = []provider.MessageFlag{provider.FlagFlagged}
		}
		return mutation.ResolvedChild{Ordinal: ordinal, Operation: provider.Operation{Kind: provider.OperationSetFlags, SetFlags: flags}}, nil
	case "delete":
		ref, err := resolver.store.ResolveClientMutationMessage(ctx, principal.AccountID, parent.LogicalMailbox, parent.AuthorityEpoch, variant.MessageIDs[ordinal])
		if err != nil {
			return mutation.ResolvedChild{}, err
		}
		return mutation.ResolvedChild{Ordinal: ordinal, Operation: provider.Operation{Kind: provider.OperationDelete, Delete: &provider.DeleteOperation{Ref: ref}}}, nil
	case "save_draft":
		if err := validateSignedDraftRevisionHeadroom(mutation.DraftSave, variant.ExpectedRevision, true); err != nil {
			return mutation.ResolvedChild{}, err
		}
		destination, err := resolver.store.ResolveClientMutationSpecialUseMailbox(ctx, principal.AccountID, parent.LogicalMailbox, parent.AuthorityEpoch, provider.SpecialUseDrafts)
		if err != nil {
			return mutation.ResolvedChild{}, waitForObservation(err)
		}
		if variant.RFC5322Digest != nil {
			// A referenced save: its bytes come from the account's completed draft upload.
			// A missing upload is mail.ErrNotFound, which the mutation service settles as a
			// deterministic parent conflict (conflicted, precondition_failed), never a retry;
			// a repository failure stays unavailable.
			var digest [sha256.Size]byte
			copy(digest[:], variant.RFC5322Digest)
			content, err := resolver.store.ReadDraftUploadContent(ctx, principal.AccountID, digest, int64(variant.RFC5322Bytes), resolver.now())
			if err != nil {
				return mutation.ResolvedChild{}, err
			}
			variant.RFC5322 = content
		}
		draft, err := parseVerifiedDraftV1(parent.LogicalMailbox, variant, destination, resolver.now())
		if err != nil {
			return mutation.ResolvedChild{}, err
		}
		return mutation.ResolvedChild{Ordinal: ordinal, Draft: &draft}, nil
	case "delete_draft":
		expected, err := parseMutationUint(variant.ExpectedRevision, false)
		if err != nil {
			return mutation.ResolvedChild{}, err
		}
		if err := mail.ValidateDraftMutationExpectedRevision(mail.DraftMutationDelete, expected); err != nil {
			return mutation.ResolvedChild{}, mail.ErrConflict
		}
		mailbox, err := resolver.store.ResolveClientMutationDraft(ctx, principal.AccountID, parent.LogicalMailbox, parent.AuthorityEpoch, mail.DraftID(variant.DraftID))
		if err != nil {
			return mutation.ResolvedChild{}, err
		}
		return mutation.ResolvedChild{Ordinal: ordinal, Draft: &mutation.VerifiedDraft{Action: mutation.DraftDelete, DraftID: mail.DraftID(variant.DraftID), ExpectedRevision: expected, DraftMailbox: mailbox}}, nil
	case "send":
		expected, err := parseMutationUint(variant.ExpectedRevision, false)
		if err != nil {
			return mutation.ResolvedChild{}, err
		}
		if err := mail.ValidateDraftMutationExpectedRevision(mail.DraftMutationSend, expected); err != nil {
			return mutation.ResolvedChild{}, mail.ErrConflict
		}
		if err := resolver.store.ResolveClientMutationDraftForSubmit(ctx, principal.AccountID, parent.LogicalMailbox, parent.AuthorityEpoch, mail.DraftID(variant.DraftID)); err != nil {
			return mutation.ResolvedChild{}, err
		}
		return mutation.ResolvedChild{Ordinal: ordinal, Draft: &mutation.VerifiedDraft{Action: mutation.DraftSend, DraftID: mail.DraftID(variant.DraftID), ExpectedRevision: expected}}, nil
	case "schedule_job", "update_scheduled_job", "cancel_scheduled_job":
		// Scheduled-job operations never become provider work: Service.ApplyMutation
		// routes them to the scheduler before mutation.Service sees them.
		return mutation.ResolvedChild{}, mutation.ErrInvalidRequest
	default:
		return mutation.ResolvedChild{}, mutation.ErrInvalidRequest
	}
}

// validateSignedDraftRevisionHeadroom turns a syntactically valid but
// unfinalizable signed revision into a deterministic durable conflict before
// semantic repository reads or parsed-draft construction. Save permits zero;
// delete/send are checked by parseMutationUint before their model rule.
func validateSignedDraftRevisionHeadroom(action mutation.DraftAction, raw string, allowZero bool) error {
	expected, err := parseMutationUint(raw, allowZero)
	if err != nil {
		return err
	}
	if err := mail.ValidateDraftMutationExpectedRevision(mail.DraftMutationAction(action), expected); err != nil {
		return mail.ErrConflict
	}
	return nil
}

func (resolver *mutationSemanticResolver) resolveLabels(ctx context.Context, account identity.AccountID, parent mutation.VerifiedParent, ids []string) ([]provider.ProviderLabel, error) {
	result := make([]provider.ProviderLabel, 0, len(ids))
	for _, id := range ids {
		label, err := resolver.store.ResolveClientMutationLabel(ctx, account, parent.LogicalMailbox, parent.AuthorityEpoch, id)
		if err != nil {
			return nil, err
		}
		result = append(result, provider.ProviderLabel{ID: label.ID, DisplayName: label.DisplayName})
	}
	return result, nil
}

// ResolveSignedOperation remains a private full-expansion helper for focused
// semantic tests. Service uses ResolveOperationOrdinal exclusively, so a
// terminal prefix never invokes this for completed ordinals.
func (resolver *mutationSemanticResolver) ResolveSignedOperation(ctx context.Context, principal sessionauth.Principal, operation Operation) (mutation.VerifiedOperation, error) {
	parent, err := mutationParentFromOperation(principal, operation)
	if err != nil {
		return mutation.VerifiedOperation{}, err
	}
	result := mutation.VerifiedOperation{LogicalMailbox: parent.LogicalMailbox, AuthorityEpoch: parent.AuthorityEpoch, IdempotencyKey: parent.IdempotencyKey}
	for ordinal := 0; ordinal < parent.ChildCount; ordinal++ {
		child, err := resolver.ResolveOperationOrdinal(ctx, principal, operation, ordinal)
		if err != nil {
			return mutation.VerifiedOperation{}, err
		}
		if child.Draft != nil {
			if ordinal != 0 {
				return mutation.VerifiedOperation{}, mutation.ErrConflict
			}
			result.Draft = child.Draft
			continue
		}
		result.Operations = append(result.Operations, child.Operation)
	}
	if len(result.Operations) == 1 {
		result.Operation = result.Operations[0]
	}
	return result, nil
}
