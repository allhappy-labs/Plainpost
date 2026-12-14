package mutation

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// removalLiveObserver resolves only the surviving account's reconciling head.
type removalLiveObserver struct {
	survivor string
	observed []string
}

func (observer *removalLiveObserver) ObserveOperation(_ context.Context, entry mail.OperationJournal) (provider.OperationOutcome, bool, error) {
	observer.observed = append(observer.observed, entry.ID)
	if entry.ID != observer.survivor {
		return provider.OperationOutcome{}, false, nil
	}
	return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, true, nil
}

func (*removalLiveObserver) ObserveDraft(context.Context, mail.Draft) (mail.Draft, bool, error) {
	return mail.Draft{}, false, nil
}

// A removed provider account leaves no recovery head behind: its pending,
// executing, reconciling, draft-linked and unreconciled delivery-uncertain
// receipts become terminal in the removal transaction, so restart recovery
// neither fails the whole account nor observes the removed mailboxes, and the
// surviving account still recovers. A mailbox runs one active receipt at a
// time, so the executing and reconciling heads live on two removed accounts.
func TestMailModeLiveRemovedAccountOperationsDoNotBlockRecovery(t *testing.T) {
	repository, account, survivor := liveMutationRepository(t)
	ctx := context.Background()
	principal := mutationTestPrincipal(t, account)
	removed := mutationMailbox(t, 35)
	removedDrafts := mutationMailbox(t, 36)
	importAccount := func(logical identity.LogicalMailboxID, providerIdentity string, digest byte) {
		t.Helper()
		if err := repository.ReserveProviderImport(ctx, account, logical); err != nil {
			t.Fatal(err)
		}
		record := provider.ProviderImportRecord{
			Account: account, Logical: logical, ProviderIdentity: providerIdentity, ProviderKind: provider.ProviderGmail, Digest: [32]byte{digest},
			Session: provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGmail, IMAPUsername: providerIdentity, SMTPUsername: providerIdentity, GoogleOAuthClient: provider.GoogleOAuthClientDesktop},
			Catalog: provider.MailboxCatalog{Mailboxes: []provider.ProviderMailboxDescriptor{
				{ID: "INBOX", DisplayName: "INBOX", Selectable: true, SpecialUse: provider.SpecialUseInbox},
				{ID: "[Gmail]/Sent Mail", DisplayName: "Sent Mail", Selectable: true, SpecialUse: provider.SpecialUseSent},
				{ID: "[Gmail]/Drafts", DisplayName: "Drafts", Selectable: true, SpecialUse: provider.SpecialUseDrafts},
				{ID: "[Gmail]/Trash", DisplayName: "Trash", Selectable: true, SpecialUse: provider.SpecialUseTrash},
			}},
		}
		if state, _, err := repository.CommitProviderImport(ctx, record); err != nil || state != provider.ImportStateCreated {
			t.Fatalf("import %s state=%q err=%v", providerIdentity, state, err)
		}
	}
	importAccount(removed, "ada@example.test", 35)
	importAccount(removedDrafts, "bob@example.test", 36)
	now := time.Now().UTC()
	record := func(entry mail.OperationJournal) mail.OperationJournal {
		t.Helper()
		stored, err := repository.RecordDurableOperation(ctx, account, entry)
		if err != nil {
			t.Fatalf("RecordDurableOperation(%s) = %v", entry.ID, err)
		}
		return stored
	}
	journal := func(logical identity.LogicalMailboxID, operation provider.Operation) mail.OperationJournal {
		t.Helper()
		entry, err := durableJournalEntry([]byte("removal-live-"+operation.ID), VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: operation}, principal)
		if err != nil {
			t.Fatal(err)
		}
		return record(entry)
	}
	start := func(logical identity.LogicalMailboxID, entry mail.OperationJournal) {
		t.Helper()
		claimed, acquired, err := repository.ClaimMailboxOperation(ctx, account, logical, "removal-live", now, now.Add(time.Minute))
		if err != nil || !acquired || claimed.ID != entry.ID {
			t.Fatalf("claim = %#v, %v, %v", claimed, acquired, err)
		}
		if _, err := repository.MarkOperationProviderStarted(ctx, account, entry.ID, entry.Digest, "removal-live", now); err != nil {
			t.Fatal(err)
		}
	}
	reconcile := func(entry mail.OperationJournal) {
		t.Helper()
		if _, err := repository.BeginOperationReconciliation(ctx, account, entry.ID, entry.Digest, "removal-live", now); err != nil {
			t.Fatalf("BeginOperationReconciliation(%s) = %v", entry.ID, err)
		}
	}
	assertState := func(entry mail.OperationJournal, want mail.OperationState) {
		t.Helper()
		if got, err := repository.ReadDurableOperation(ctx, account, entry.ID); err != nil || got.State != want {
			t.Fatalf("seeded receipt %q = %#v, %v; want %s", entry.ID, got, err, want)
		}
	}

	// Removed account one: an unreconciled delivery-uncertain submit, an
	// executing (provider-started) head and a pending receipt queued behind it.
	uncertain := journal(removed, mutationSubmitOperation("removal-live-uncertain"))
	start(removed, uncertain)
	result, err := provider.EncodeOperationOutcomeV1(provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CompleteDurableOperation(ctx, account, uncertain.ID, uncertain.Digest, "removal-live", mail.OperationDeliveryUncertain, result, "", provider.SentCopyUnknown); err != nil {
		t.Fatal(err)
	}
	executing := journal(removed, mutationSetSeenOperation(removed, "removal-live-executing"))
	start(removed, executing)
	pending := journal(removed, mutationSetSeenOperation(removed, "removal-live-pending"))

	// Removed account two: a reconciling signed draft-save child whose draft
	// is append-pending, and a pending receipt queued behind it.
	draft := mutationDraft(t, removedDrafts, "removal-live-draft", 1)
	draft.SyncState = mail.DraftAppendPending
	if err := repository.SaveDraft(ctx, account, draft, 0); err != nil {
		t.Fatalf("SaveDraft() = %v", err)
	}
	draftCanonical := []byte("removal-live-draft-child")
	draftChild := record(mail.OperationJournal{
		ID: "removal-live-draft-child", Digest: mail.Digest(draftCanonical), LogicalMailbox: removedDrafts, AuthorityEpoch: 1, Kind: provider.OperationAppend,
		Canonical: draftCanonical, RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: draft.RFCMessageID},
		SignerDeviceID: principal.ClientID, SignerTrustEpoch: principal.TrustEpoch,
		DraftChild: mail.DraftChildEvidence{DraftID: draft.ID, Action: mail.DraftMutationSave, ExpectedRevision: 0, AppendDestination: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 1}},
	})
	start(removedDrafts, draftChild)
	reconcile(draftChild)
	queued := journal(removedDrafts, mutationSetSeenOperation(removedDrafts, "removal-live-queued"))

	surviving := journal(survivor, mutationSetSeenOperation(survivor, "removal-live-survivor"))
	start(survivor, surviving)
	reconcile(surviving)

	assertState(uncertain, mail.OperationDeliveryUncertain)
	assertState(executing, mail.OperationExecuting)
	assertState(pending, mail.OperationPending)
	assertState(draftChild, mail.OperationReconciling)
	assertState(queued, mail.OperationPending)
	assertState(surviving, mail.OperationReconciling)

	for _, removal := range []struct {
		logical          identity.LogicalMailboxID
		providerIdentity string
	}{{removed, "ada@example.test"}, {removedDrafts, "bob@example.test"}} {
		if found, err := repository.DisableProviderImport(ctx, account, removal.logical, removal.providerIdentity); err != nil || !found {
			t.Fatalf("disable %s found=%v err=%v", removal.providerIdentity, found, err)
		}
		if removedOK, err := repository.RemoveProviderImport(ctx, account, removal.logical, removal.providerIdentity); err != nil || !removedOK {
			t.Fatalf("remove %s = %v, %v", removal.providerIdentity, removedOK, err)
		}
	}

	observer := &removalLiveObserver{survivor: surviving.ID}
	supervisor, err := newSupervisor(repository, account, observer, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(ctx); err != nil {
		t.Fatalf("Recover() after removing accounts with open receipts = %v, want nil", err)
	}
	if len(observer.observed) != 1 || observer.observed[0] != surviving.ID {
		t.Fatalf("observed %v, want only the surviving account's head", observer.observed)
	}
	if got, err := repository.ReadDurableOperation(ctx, account, surviving.ID); err != nil || got.State != mail.OperationApplied {
		t.Fatalf("surviving receipt = %#v, %v; want applied", got, err)
	}
	want := provider.OperationOutcome{State: provider.OutcomeConflicted, Code: provider.CodePreconditionFailed, SentCopy: provider.SentCopyNotApplicable}
	for _, entry := range []mail.OperationJournal{uncertain, executing, pending, draftChild, queued} {
		got, err := repository.ReadDurableOperation(ctx, account, entry.ID)
		if err != nil || got.State != mail.OperationConflicted || got.LeaseOwner != "" {
			t.Fatalf("removed account receipt %q = %#v, %v; want terminal conflicted", entry.ID, got, err)
		}
		outcome, err := provider.DecodeOperationOutcomeV1(got.Result)
		if err != nil || outcome != want {
			t.Fatalf("removed account receipt %q outcome = %#v, %v; want %#v", entry.ID, outcome, err, want)
		}
	}
	page, err := repository.ListDurableRecoveryHeadPage(ctx, account, nil, maximumRecoveryHeads)
	if err != nil || len(page.Heads) != 0 || !page.Exhausted {
		t.Fatalf("recovery heads after removal = %#v, %v; want none", page, err)
	}
	drafts, err := repository.ListDurableDraftRecoveryHeadPage(ctx, account, nil, maximumRecoveryHeads)
	if err != nil || len(drafts.Heads) != 0 || !drafts.Exhausted {
		t.Fatalf("draft recovery heads after removal = %#v, %v; want none", drafts, err)
	}
}
