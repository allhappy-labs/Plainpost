package mutation

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// scriptedLiveObserver observes only the operation IDs it has been told about.
// It never issues provider commands, like the production Gmail observer.
type scriptedLiveObserver struct {
	outcomes map[string]provider.OperationOutcome
	observed []string
}

func (observer *scriptedLiveObserver) ObserveOperation(_ context.Context, entry mail.OperationJournal) (provider.OperationOutcome, bool, error) {
	observer.observed = append(observer.observed, entry.ID)
	outcome, found := observer.outcomes[entry.ID]
	return outcome, found, nil
}

func (*scriptedLiveObserver) ObserveDraft(context.Context, mail.Draft) (mail.Draft, bool, error) {
	return mail.Draft{}, false, nil
}

var (
	liveUncertainOutcome  = provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}
	liveConflictedOutcome = provider.OperationOutcome{State: provider.OutcomeConflicted, Code: provider.CodePreconditionFailed, SentCopy: provider.SentCopyNotApplicable}
	liveAppliedOutcome    = provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}
)

func liveReceiptOutcome(t *testing.T, repository *postgres.Repository, account identity.AccountID, id string) (mail.OperationJournal, provider.OperationOutcome) {
	t.Helper()
	stored, err := repository.ReadDurableOperation(context.Background(), account, id)
	if err != nil {
		t.Fatalf("ReadDurableOperation(%s) = %v", id, err)
	}
	if !stored.State.Terminal() {
		return stored, provider.OperationOutcome{}
	}
	outcome, err := provider.DecodeOperationOutcomeV1(stored.Result)
	if err != nil {
		t.Fatalf("decode %s result: %v", id, err)
	}
	return stored, outcome
}

// A Mac request cancelled while the Node is inside SMTP DATA used to leave the
// send executing, then reconciling forever, blocking every later mutation on
// the mailbox and startup recovery. The send must instead become terminal
// delivery_uncertain on a detached context, the next mutation must run, a
// replay must never resend, recovery must not block, and a late Sent
// observation may still resolve it without corrupting anything.
func TestLiveMutationServiceCancelledSendIsDeliveryUncertainAndReleasesMailbox(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	ctx := context.Background()
	principal := mutationTestPrincipal(t, account)
	send := mutationSubmitOperation("live-cancelled-send")
	flag := mutationSetSeenOperation(logical, "live-after-cancelled-send")
	verifier := &mapVerifier{values: map[string]VerifiedOperation{
		"live-cancelled-send":       {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: send},
		"live-after-cancelled-send": {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: flag},
	}}
	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	events := []string{}
	session := &recordingSession{events: &events, sequence: []recordedProviderResult{
		// The provider sees the caller's cancellation mid-DATA.
		{err: provider.NewError(provider.TagUnavailable, provider.RetryNever, 0, context.Canceled)},
		{outcome: liveAppliedOutcome},
	}, onApply: cancelRequest}
	clock := time.Now().UTC()
	now := func() time.Time { return clock }
	service, err := newService(postgresJournal{repository: repository}, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "live-cancelled-send-owner", now, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}

	if got, err := service.Apply(requestCtx, principal, []byte("live-cancelled-send")); !errors.Is(err, context.Canceled) || got != (provider.OperationOutcome{}) {
		t.Fatalf("cancelled send Apply() = %#v, %v; want context.Canceled", got, err)
	}
	session.mu.Lock()
	session.onApply = nil
	session.mu.Unlock()
	sendID := deterministicChildOperationID(account, send.ID, 0)
	stored, outcome := liveReceiptOutcome(t, repository, account, sendID)
	if stored.State != mail.OperationDeliveryUncertain || stored.Reconciled || stored.ProviderStartedAt == nil || stored.LeaseOwner != "" || outcome != liveUncertainOutcome {
		t.Fatalf("cancelled send receipt = %s reconciled=%v outcome=%#v; want unreconciled delivery_uncertain", stored.State, stored.Reconciled, outcome)
	}

	if got, err := service.Apply(ctx, principal, []byte("live-after-cancelled-send")); err != nil || got != liveAppliedOutcome {
		t.Fatalf("next mutation on the mailbox = %#v, %v; want applied", got, err)
	}
	if got, err := service.Apply(ctx, principal, []byte("live-cancelled-send")); err != nil || got != liveUncertainOutcome {
		t.Fatalf("cancelled send replay = %#v, %v; want terminal delivery_uncertain", got, err)
	}
	if calls := session.calls(); calls != 2 {
		t.Fatalf("provider calls = %d, want one send and one flag change (no resend)", calls)
	}

	unobserved := &scriptedLiveObserver{}
	supervisor, err := newSupervisor(repository, account, unobserved, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(ctx); err != nil {
		t.Fatalf("Recover() with an unobserved uncertain send = %v; want no barrier", err)
	}

	// A late Sent observation resolves the uncertainty; it never resends.
	late := &scriptedLiveObserver{outcomes: map[string]provider.OperationOutcome{sendID: {State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyObserved}}}
	if supervisor, err = newSupervisor(repository, account, late, now); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(ctx); err != nil {
		t.Fatalf("Recover() with a late Sent observation = %v", err)
	}
	if stored, _ := liveReceiptOutcome(t, repository, account, sendID); stored.State != mail.OperationApplied || !stored.Reconciled {
		t.Fatalf("late-observed send = %s reconciled=%v; want reconciled applied", stored.State, stored.Reconciled)
	}
	if calls := session.calls(); calls != 2 {
		t.Fatalf("provider calls after recovery = %d, want 2", calls)
	}
}

// A signed draft send cut off by the request context records its draft
// transition on the detached context too: the child is delivery_uncertain,
// the draft is send_uncertain, and neither blocks the mailbox or recovery.
func TestLiveMutationServiceCancelledDraftSendFinalizesDraftOnDetachedContext(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	ctx := context.Background()
	principal := mutationTestPrincipal(t, account)
	draft := mutationDraft(t, logical, "live-cancelled-draft-send", 1)
	draft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, RawID: "71"}
	draft.SyncState = mail.DraftAppended
	if err := repository.SaveDraft(ctx, account, draft, 0); err != nil {
		t.Fatalf("SaveDraft() = %v", err)
	}
	flag := mutationSetSeenOperation(logical, "live-after-cancelled-draft-send")
	verifier := &mapVerifier{values: map[string]VerifiedOperation{
		"live-cancelled-draft-send": {LogicalMailbox: logical, AuthorityEpoch: 1, IdempotencyKey: "live-cancelled-draft-send", Draft: &VerifiedDraft{Action: DraftSend, DraftID: draft.ID, ExpectedRevision: draft.Revision}},
		"live-after-draft-send":     {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: flag},
	}}
	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	events := []string{}
	session := &recordingSession{events: &events, sequence: []recordedProviderResult{
		{err: provider.NewError(provider.TagUnavailable, provider.RetryNever, 0, context.Canceled)},
		{outcome: liveAppliedOutcome},
	}, onApply: cancelRequest}
	service, err := newService(postgresJournal{repository: repository}, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "live-cancelled-draft-owner", time.Now, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(requestCtx, principal, []byte("live-cancelled-draft-send")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled draft send Apply() = %v; want context.Canceled", err)
	}
	session.mu.Lock()
	session.onApply = nil
	session.mu.Unlock()
	childID := deterministicChildOperationID(account, "live-cancelled-draft-send", 0)
	if stored, outcome := liveReceiptOutcome(t, repository, account, childID); stored.State != mail.OperationDeliveryUncertain || outcome != liveUncertainOutcome {
		t.Fatalf("cancelled draft send child = %s %#v; want delivery_uncertain", stored.State, outcome)
	}
	if stored, err := repository.ReadDraft(ctx, account, draft.ID); err != nil || stored.SyncState != mail.DraftSendUncertain || stored.Revision != draft.Revision+2 {
		t.Fatalf("draft after cancelled send = %#v, %v; want send_uncertain at revision %d", stored, err, draft.Revision+2)
	}
	if got, err := service.Apply(ctx, principal, []byte("live-after-draft-send")); err != nil || got != liveAppliedOutcome {
		t.Fatalf("next mutation after cancelled draft send = %#v, %v; want applied", got, err)
	}
	if got, err := service.Apply(ctx, principal, []byte("live-cancelled-draft-send")); err != nil || got != liveUncertainOutcome || session.calls() != 2 {
		t.Fatalf("draft send replay = %#v, %v, calls=%d; want delivery_uncertain and no resend", got, err, session.calls())
	}
	supervisor, err := newSupervisor(repository, account, &scriptedLiveObserver{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(ctx); err != nil {
		t.Fatalf("Recover() with an unobserved uncertain draft send = %v; want no barrier", err)
	}
}

// A membership mutation whose provider call ended ambiguously can never be
// observed (no membership observer exists), so it must not hold the mailbox
// queue or startup recovery forever. Inside the reconciliation window it stays
// a barrier; after it, recovery resolves it to the no-effect conflict without
// any provider call, the queued mutation runs, a replay returns the conflict,
// and a late observation cannot rewrite the terminal receipt.
func TestLiveMutationServiceUnobservedMembershipResolvesAfterWindow(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	ctx := context.Background()
	principal := mutationTestPrincipal(t, account)
	first := mutationSetSeenOperation(logical, "live-unobserved-flag")
	second := mutationSetSeenOperation(logical, "live-queued-flag")
	verifier := &mapVerifier{values: map[string]VerifiedOperation{
		"live-unobserved-flag": {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: first},
		"live-queued-flag":     {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: second},
	}}
	events := []string{}
	session := &recordingSession{events: &events, sequence: []recordedProviderResult{
		// An unclassified transport failure after provider start.
		{err: errors.New("connection reset mid STORE")},
		{outcome: liveAppliedOutcome},
	}}
	// The process clock starts one window in the past, so when it is moved
	// to the window's edge it agrees with the database clock that stamps the
	// queued flag's admission.
	clock := time.Now().UTC().Add(-(mail.NonSubmitReconciliationWindow - time.Second))
	now := func() time.Time { return clock }
	service, err := newService(postgresJournal{repository: repository}, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "live-unobserved-owner", now, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(ctx, principal, []byte("live-unobserved-flag")); !errors.Is(err, ErrReconciliationRequired) {
		t.Fatalf("ambiguous flag Apply() = %v; want reconciliation", err)
	}
	firstID := deterministicChildOperationID(account, first.ID, 0)
	if stored, _ := liveReceiptOutcome(t, repository, account, firstID); stored.State != mail.OperationReconciling {
		t.Fatalf("ambiguous flag receipt = %s; want reconciling", stored.State)
	}

	observer := &scriptedLiveObserver{}
	supervisor, err := newSupervisor(repository, account, observer, now)
	if err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(mail.NonSubmitReconciliationWindow - time.Second)
	if _, err := service.Apply(ctx, principal, []byte("live-queued-flag")); !errors.Is(err, ErrReconciliationRequired) {
		t.Fatalf("queued flag inside the window = %v; want reconciliation barrier", err)
	}
	if err := supervisor.Recover(ctx); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() inside the window = %v; want barrier", err)
	}
	if stored, _ := liveReceiptOutcome(t, repository, account, firstID); stored.State != mail.OperationReconciling {
		t.Fatalf("receipt inside the window = %s; want reconciling", stored.State)
	}

	clock = clock.Add(2 * time.Second)
	if err := supervisor.Recover(ctx); !errors.Is(err, ErrRecoveryBlocked) {
		// The queued flag is now the pending head and needs its own exact
		// authenticated retry; the expired head no longer blocks.
		t.Fatalf("Recover() after the window = %v; want only the queued pending barrier", err)
	}
	stored, outcome := liveReceiptOutcome(t, repository, account, firstID)
	if stored.State != mail.OperationConflicted || stored.Reconciled || outcome != liveConflictedOutcome {
		t.Fatalf("expired membership receipt = %s reconciled=%v %#v; want unreconciled no-effect conflict", stored.State, stored.Reconciled, outcome)
	}
	if calls := session.calls(); calls != 1 {
		t.Fatalf("provider calls after recovery = %d, want 1", calls)
	}
	if got, err := service.Apply(ctx, principal, []byte("live-queued-flag")); err != nil || got != liveAppliedOutcome {
		t.Fatalf("queued flag after resolution = %#v, %v; want applied", got, err)
	}
	if got, err := service.Apply(ctx, principal, []byte("live-unobserved-flag")); err != nil || got != liveConflictedOutcome {
		t.Fatalf("resolved flag replay = %#v, %v; want conflicted", got, err)
	}
	if calls := session.calls(); calls != 2 {
		t.Fatalf("provider calls = %d, want the ambiguous flag once and the queued flag once", calls)
	}
	if err := supervisor.Recover(ctx); err != nil {
		t.Fatalf("Recover() after the queue drained = %v", err)
	}

	// A late observation of the first receipt cannot rewrite it.
	result, err := provider.EncodeOperationOutcomeV1(liveAppliedOutcome)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveDurableOperation(ctx, account, firstID, stored.Digest, mail.OperationApplied, result, "", provider.SentCopyNotApplicable); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("late observation ResolveDurableOperation() = %v; want conflict", err)
	}
	if again, err := repository.ExpireUnresolvedOperation(ctx, account, firstID, stored.Digest, clock.Add(time.Hour)); err != nil || again.State != mail.OperationConflicted {
		t.Fatalf("second expiry = %s, %v; want unchanged conflicted", again.State, err)
	}
	if after, afterOutcome := liveReceiptOutcome(t, repository, account, firstID); after.State != mail.OperationConflicted || afterOutcome != liveConflictedOutcome {
		t.Fatalf("receipt after late observation = %s %#v; want unchanged conflict", after.State, afterOutcome)
	}
}

// The claim path resolves expired reconciling heads by itself, so a Node that
// is already running (no restart recovery) releases the queue on the next
// mutation. Draft children move their drafts in the same transaction: a send
// becomes send_uncertain, a save returns to local. A late Sent observation of
// the expired send still resolves it, never resending.
func TestLiveMutationServiceClaimResolvesExpiredReconcilingHeads(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	ctx := context.Background()
	principal := mutationTestPrincipal(t, account)
	started := time.Now().UTC().Add(-time.Hour)
	seed := func(entry mail.OperationJournal) mail.OperationJournal {
		t.Helper()
		stored, err := repository.RecordDurableOperation(ctx, account, entry)
		if err != nil {
			t.Fatalf("RecordDurableOperation(%s) = %v", entry.ID, err)
		}
		claimed, acquired, err := repository.ClaimMailboxOperation(ctx, account, logical, "live-seed", started, started.Add(time.Minute))
		if err != nil || !acquired || claimed.ID != stored.ID {
			t.Fatalf("seed claim %s = %s, %v, %v", stored.ID, claimed.ID, acquired, err)
		}
		if _, err := repository.MarkOperationProviderStarted(ctx, account, stored.ID, stored.Digest, "live-seed", started); err != nil {
			t.Fatal(err)
		}
		reconciling, err := repository.BeginOperationReconciliation(ctx, account, stored.ID, stored.Digest, "live-seed", started)
		if err != nil || reconciling.State != mail.OperationReconciling {
			t.Fatalf("seed reconciliation %s = %s, %v", stored.ID, reconciling.State, err)
		}
		return reconciling
	}

	// Draft send child, send_pending at revision 2.
	sendDraft := mutationDraft(t, logical, "live-expired-draft-send", 1)
	sendDraft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, RawID: "81"}
	sendDraft.SyncState = mail.DraftAppended
	if err := repository.SaveDraft(ctx, account, sendDraft, 0); err != nil {
		t.Fatal(err)
	}
	pendingSend := sendDraft.Clone()
	pendingSend.Revision, pendingSend.SyncState = 2, mail.DraftSendPending
	if err := repository.SaveDraft(ctx, account, pendingSend, 1); err != nil {
		t.Fatal(err)
	}
	sendCanonical := []byte("live-expired-draft-send-child")
	sendChild := seed(mail.OperationJournal{
		ID: "live-expired-draft-send-child", Digest: mail.Digest(sendCanonical), LogicalMailbox: logical, AuthorityEpoch: 1, Kind: provider.OperationSubmit,
		Canonical: sendCanonical, RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: sendDraft.RFCMessageID},
		SignerDeviceID: principal.ClientID, SignerTrustEpoch: principal.TrustEpoch,
		DraftChild: mail.DraftChildEvidence{DraftID: sendDraft.ID, Action: mail.DraftMutationSend, ExpectedRevision: 1},
	})

	// Draft save child, append_pending at revision 1.
	saveDraft := mutationDraft(t, logical, "live-expired-draft-save", 1)
	saveDraft.SyncState = mail.DraftAppendPending
	if err := repository.SaveDraft(ctx, account, saveDraft, 0); err != nil {
		t.Fatal(err)
	}
	saveCanonical := []byte("live-expired-draft-save-child")

	flag := mutationSetSeenOperation(logical, "live-after-expired-heads")
	events := []string{}
	session := &recordingSession{events: &events, outcome: liveAppliedOutcome}
	clock := time.Now().UTC()
	service, err := newService(postgresJournal{repository: repository}, account, &mapVerifier{values: map[string]VerifiedOperation{
		"live-after-expired-heads": {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: flag},
	}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "live-expired-heads-owner", func() time.Time { return clock }, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}

	// The send head expires on this claim; the save child is recorded only
	// after it so each head is claimed in turn.
	if got, err := service.Apply(ctx, principal, []byte("live-after-expired-heads")); err != nil || got != liveAppliedOutcome {
		t.Fatalf("mutation behind an expired send head = %#v, %v; want applied", got, err)
	}
	if stored, outcome := liveReceiptOutcome(t, repository, account, sendChild.ID); stored.State != mail.OperationDeliveryUncertain || stored.Reconciled || outcome != liveUncertainOutcome {
		t.Fatalf("expired draft send child = %s reconciled=%v %#v; want unreconciled delivery_uncertain", stored.State, stored.Reconciled, outcome)
	}
	if stored, err := repository.ReadDraft(ctx, account, sendDraft.ID); err != nil || stored.SyncState != mail.DraftSendUncertain || stored.Revision != 3 || stored.DeletedAt != nil {
		t.Fatalf("expired send draft = %#v, %v; want send_uncertain at revision 3", stored, err)
	}

	saveChild := seed(mail.OperationJournal{
		ID: "live-expired-draft-save-child", Digest: mail.Digest(saveCanonical), LogicalMailbox: logical, AuthorityEpoch: 1, Kind: provider.OperationAppend,
		Canonical: saveCanonical, RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: saveDraft.RFCMessageID},
		SignerDeviceID: principal.ClientID, SignerTrustEpoch: principal.TrustEpoch,
		DraftChild: mail.DraftChildEvidence{DraftID: saveDraft.ID, Action: mail.DraftMutationSave, ExpectedRevision: 0, AppendDestination: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}},
	})
	claimed, acquired, err := repository.ClaimMailboxOperation(ctx, account, logical, "live-expired-heads-owner", clock, clock.Add(time.Minute))
	if err != nil || acquired || claimed.ID != saveChild.ID || claimed.State != mail.OperationConflicted {
		t.Fatalf("claim of the lone expired save head = %s %s acquired=%v, %v; want the resolved conflicted row", claimed.ID, claimed.State, acquired, err)
	}
	if stored, err := repository.ReadDraft(ctx, account, saveDraft.ID); err != nil || stored.SyncState != mail.DraftLocal || stored.Revision != 2 || stored.ProviderRef != nil {
		t.Fatalf("expired save draft = %#v, %v; want local at revision 2", stored, err)
	}
	if calls := session.calls(); calls != 1 {
		t.Fatalf("provider calls = %d, want only the new flag change", calls)
	}

	late := &scriptedLiveObserver{outcomes: map[string]provider.OperationOutcome{sendChild.ID: {State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyObserved}}}
	supervisor, err := newSupervisor(repository, account, late, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(ctx); !errors.Is(err, ErrRecoveryBlocked) {
		// The applied send leaves generic Drafts delete cleanup, which this
		// observer cannot execute; that is the ordinary post-send barrier.
		t.Fatalf("Recover() with a late Sent observation = %v; want only the draft cleanup barrier", err)
	}
	if stored, _ := liveReceiptOutcome(t, repository, account, sendChild.ID); stored.State != mail.OperationApplied || !stored.Reconciled {
		t.Fatalf("late-observed expired send = %s reconciled=%v; want reconciled applied", stored.State, stored.Reconciled)
	}
	if stored, err := repository.ReadDraft(ctx, account, sendDraft.ID); err != nil || stored.SyncState != mail.DraftDeletePending {
		t.Fatalf("late-observed send draft = %#v, %v; want delete_pending", stored, err)
	}
	if calls := session.calls(); calls != 1 {
		t.Fatalf("provider calls after late observation = %d, want 1", calls)
	}
}

// A draft child's provider-start lease grows with the draft it carries
// (mail.ProviderCallLeaseFor): restart recovery must not take a 35 MiB APPEND or
// submission still inside the provider's size-scaled windows for an abandoned one.
func TestLiveProviderStartLeaseScalesWithTheDraft(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name string
		size int
		kind provider.OperationKind
	}{
		{name: "small-save", size: 0, kind: provider.OperationAppend},
		{name: "large-save", size: 8 << 20, kind: provider.OperationAppend},
		{name: "large-send", size: 8 << 20, kind: provider.OperationSubmit},
	} {
		repository, account, logical := liveMutationRepository(t)
		principal := mutationTestPrincipal(t, account)
		draft := mutationDraft(t, logical, "live-lease-"+test.name, 1)
		if test.size > 0 {
			draft.RFC5322 = append(append([]byte(nil), draft.RFC5322...), bytes.Repeat([]byte("a"), test.size)...)
			digest := mail.Digest(draft.RFC5322)
			draft.ContentDigest = digest[:]
		}
		child := mail.DraftChildEvidence{DraftID: draft.ID, Action: mail.DraftMutationSave, AppendDestination: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
		draft.SyncState = mail.DraftAppendPending
		if test.kind == provider.OperationSubmit {
			draft.SyncState = mail.DraftSendPending
			draft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, RawID: "7"}
			child = mail.DraftChildEvidence{DraftID: draft.ID, Action: mail.DraftMutationSend, ExpectedRevision: 1}
		}
		if err := repository.SaveDraft(ctx, account, draft, 0); err != nil {
			t.Fatal(err)
		}
		canonical := []byte("live-lease-child-" + test.name)
		entry, err := repository.RecordDurableOperation(ctx, account, mail.OperationJournal{
			ID: "live-lease-child-" + test.name, Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1, Kind: test.kind,
			Canonical: canonical, RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: draft.RFCMessageID},
			SignerDeviceID: principal.ClientID, SignerTrustEpoch: principal.TrustEpoch, DraftChild: child,
		})
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now().UTC().Truncate(time.Microsecond)
		if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, account, logical, "live-lease", started, started.Add(time.Minute)); err != nil || !acquired || claimed.ID != entry.ID {
			t.Fatalf("%s claim = %s acquired=%v, %v", test.name, claimed.ID, acquired, err)
		}
		marked, err := repository.MarkOperationProviderStarted(ctx, account, entry.ID, entry.Digest, "live-lease", started)
		if err != nil || marked.LeaseExpiresAt == nil {
			t.Fatalf("%s mark = %#v, %v", test.name, marked, err)
		}
		want := started.Add(mail.ProviderCallLeaseFor(test.kind, len(draft.RFC5322)))
		if !marked.LeaseExpiresAt.Equal(want) || (test.size > 0 && !want.After(started.Add(mail.ProviderCallLease))) {
			t.Fatalf("%s lease = %v, want %v", test.name, marked.LeaseExpiresAt, want)
		}
	}
}
