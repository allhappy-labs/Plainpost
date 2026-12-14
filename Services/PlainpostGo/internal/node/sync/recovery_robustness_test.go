package sync

import (
	"context"
	"errors"
	"fmt"
	stdsync "sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func genericTestCapabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{Provider: provider.ProviderGeneric, Authentication: provider.AuthenticationPassword, IMAPTransport: provider.TransportImplicitTLS, SMTPTransport: provider.TransportImplicitTLS, ChangeMode: provider.ChangePoll, MoveMode: provider.MoveUnsupported, DeleteMode: provider.DeleteUnsupported, LabelMode: provider.LabelFolderMembership, AppendMode: provider.AppendUnsupported, SentPolicy: provider.SentAppendRequired}
}

// genericNoSpecialUseSession is a generic IMAP server like Purelymail: LIST
// flags no special-use mailbox. Each Synchronize serves one page; when
// endless is set every page says more follows.
type genericNoSpecialUseSession struct {
	scriptedSession
	mu       stdsync.Mutex
	endless  bool
	served   int
	listings int
}

func (session *genericNoSpecialUseSession) Capabilities() provider.ProviderCapabilities {
	return genericTestCapabilities()
}

func (session *genericNoSpecialUseSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	session.mu.Lock()
	session.listings++
	session.mu.Unlock()
	return provider.MailboxCatalog{Mailboxes: []provider.ProviderMailboxDescriptor{
		{ID: "INBOX", DisplayName: "INBOX", Selectable: true},
		{ID: "Sent", DisplayName: "Sent", Selectable: true},
		{ID: "Drafts", DisplayName: "Drafts", Selectable: true},
	}}, nil
}

func (session *genericNoSpecialUseSession) Synchronize(_ context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.served++
	rawID := fmt.Sprintf("%d", session.served)
	return provider.SyncPage{
		Mailbox: request.Mailbox, ObservedUIDValidity: 17, NextCursor: provider.ProviderCursor("cursor-" + rawID), HasMore: session.endless,
		Changes: []provider.ProviderMessageChange{upsert(request.Mailbox, rawID, "stable-"+rawID, "thread-"+rawID, "page "+rawID)},
	}, nil
}

// fakeRecoveryEvidence answers the observer's durable lookups from memory.
type fakeRecoveryEvidence struct {
	roles    map[provider.SpecialUse][]string
	messages map[string]mail.DraftProviderReference
	// members are the memberships the projection holds, as "mailbox/epoch/raw ID".
	members map[string]bool
}

func (evidence *fakeRecoveryEvidence) FindAuthoritativeProviderMessage(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, mailbox mail.ProviderMailbox, messageID string) (mail.DraftProviderReference, bool, error) {
	reference, found := evidence.messages[messageID]
	if !found || reference.Mailbox != mailbox {
		return mail.DraftProviderReference{}, false, nil
	}
	return reference, true, nil
}

func (evidence *fakeRecoveryEvidence) HasAuthoritativeProviderMembership(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, reference mail.DraftProviderReference) (bool, error) {
	return evidence.members[fmt.Sprintf("%s/%d/%s", reference.Mailbox.ID, reference.Mailbox.Epoch, reference.RawID)], nil
}

func (evidence *fakeRecoveryEvidence) ActiveProviderMailboxIDsWithRole(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, role provider.SpecialUse) ([]string, error) {
	return evidence.roles[role], nil
}

// A generic server that flags no special-use mailbox still lets recovery
// observe an interrupted send: the account's stored import roles name its
// Sent mailbox, and the server's LIST flags are not consulted.
func TestRecoveryObserverUsesStoredRolesForGenericAccounts(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000301")
	logical := testLogical(t, 131)
	sent := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Sent", Epoch: 1}}
	store := newMultiCheckpointStore(sent)
	session := &genericNoSpecialUseSession{}
	owner := testSessionOwner(t, logical, session)
	defer owner.Close()
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{sent}); err != nil {
		t.Fatal(err)
	}
	runtime, err := newRuntime(store, []Worker{{Account: account, Mailbox: sent, Owner: owner}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	messageID := "<interrupted-send@example.test>"
	observer := newGmailRecoveryObserver(runtime, &postgres.Repository{})
	observer.evidence = &fakeRecoveryEvidence{
		roles:    map[provider.SpecialUse][]string{provider.SpecialUseSent: {"Sent"}},
		messages: map[string]mail.DraftProviderReference{messageID: {Mailbox: sent.Provider, RawID: "1"}},
	}
	entry := mail.OperationJournal{ID: "generic-send", LogicalMailbox: logical, Kind: provider.OperationSubmit, State: mail.OperationReconciling, RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: messageID}}
	outcome, observed, err := observer.ObserveOperation(context.Background(), entry)
	if err != nil || !observed {
		t.Fatalf("ObserveOperation() observed=%v err=%v; want the send observed through the stored Sent role", observed, err)
	}
	if outcome.State != provider.OutcomeApplied || outcome.SentCopy != provider.SentCopyObserved {
		t.Fatalf("outcome = %#v; want applied with the Sent copy observed", outcome)
	}
	if session.listings != 0 {
		t.Fatalf("generic recovery listed the server's mailboxes %d times; want the stored roles only", session.listings)
	}
}

// moveRecoveryEvidence is a fakeRecoveryEvidence that also reads moves, as the repository does.
type moveRecoveryEvidence struct {
	fakeRecoveryEvidence
	observation postgres.MoveObservation
	asked       []string
}

func (evidence *moveRecoveryEvidence) ObserveMove(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, operation string, source mail.DraftProviderReference, destination mail.ProviderMailbox) (postgres.MoveObservation, error) {
	evidence.asked = append(evidence.asked, operation+" "+source.Mailbox.ID+"/"+source.RawID+" -> "+destination.ID)
	return evidence.observation, nil
}

// A move whose answer was lost is settled from the projection once its source and its destination are at an
// authoritative checkpoint (NS-2): applied, not applied (mutation.ErrNotApplied, which recovery answers by
// trying it again), or not observed. A view that moved to another generation, and a store that cannot read moves,
// observe nothing, and the move is left to its window as every such move used to be.
func TestRecoveryObserverSettlesALostMoveFromTheProjection(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000305")
	logical := testLogical(t, 135)
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}}
	store := newMultiCheckpointStore(inbox, archive)
	session := &genericNoSpecialUseSession{}
	owner := testSessionOwner(t, logical, session)
	defer owner.Close()
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{inbox, archive}); err != nil {
		t.Fatal(err)
	}
	runtime, err := newRuntime(store, []Worker{{Account: account, Mailbox: inbox, Owner: owner}, {Account: account, Mailbox: archive, Owner: owner}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	entry := mail.OperationJournal{
		ID: "lost-move", LogicalMailbox: logical, Kind: provider.OperationMove, State: mail.OperationReconciling,
		RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "7"},
		MoveDestination:  archive.Provider,
	}
	observer := newGmailRecoveryObserver(runtime, &postgres.Repository{})
	evidence := &moveRecoveryEvidence{}
	observer.evidence = evidence

	evidence.observation = postgres.MoveObservation{MessageKnown: true, InDestination: true}
	outcome, observed, err := observer.ObserveOperation(context.Background(), entry)
	if err != nil || !observed || outcome.State != provider.OutcomeApplied || outcome.ValidateForOperation(provider.OperationMove) != nil {
		t.Fatalf("gone from the source, in the destination: outcome=%#v observed=%v err=%v; want applied", outcome, observed, err)
	}
	if len(evidence.asked) != 1 || evidence.asked[0] != "lost-move INBOX/7 -> Archive" {
		t.Fatalf("the projection was asked %v", evidence.asked)
	}

	evidence.observation = postgres.MoveObservation{MessageKnown: true, InSource: true}
	if _, observed, err := observer.ObserveOperation(context.Background(), entry); observed || !errors.Is(err, mutation.ErrNotApplied) {
		t.Fatalf("still in the source, not in the destination: observed=%v err=%v; want ErrNotApplied", observed, err)
	}

	for name, observation := range map[string]postgres.MoveObservation{
		"in both":           {MessageKnown: true, InSource: true, InDestination: true},
		"in neither":        {MessageKnown: true},
		"message not noted": {InSource: true},
		"nothing known":     {},
	} {
		evidence.observation = observation
		if _, observed, err := observer.ObserveOperation(context.Background(), entry); observed || err != nil {
			t.Fatalf("%s: observed=%v err=%v; want not observed", name, observed, err)
		}
	}

	// The destination the move was recorded against is another generation than the view's.
	evidence.observation = postgres.MoveObservation{MessageKnown: true, InDestination: true}
	stale := entry
	stale.MoveDestination.Epoch = 2
	asked := len(evidence.asked)
	if _, observed, err := observer.ObserveOperation(context.Background(), stale); observed || err != nil || len(evidence.asked) != asked {
		t.Fatalf("another generation: observed=%v err=%v asked=%d; want not observed and the projection not asked", observed, err, len(evidence.asked)-asked)
	}

	// A store that cannot read moves, and a label change (no desired-state semantics yet), observe nothing.
	observer.evidence = &evidence.fakeRecoveryEvidence
	if _, observed, err := observer.ObserveOperation(context.Background(), entry); observed || err != nil {
		t.Fatalf("a store without moves: observed=%v err=%v", observed, err)
	}
	observer.evidence = evidence
	labels := entry
	labels.Kind, labels.MoveDestination = provider.OperationSetLabels, mail.ProviderMailbox{}
	if _, observed, err := observer.ObserveOperation(context.Background(), labels); observed || err != nil {
		t.Fatalf("a label change: observed=%v err=%v", observed, err)
	}
}

// A delete whose answer was lost is settled from the Node's own copy of the folder once it is at an authoritative
// checkpoint (NS-2): the membership it named gone is applied; still there is not applied (mutation.ErrNotApplied,
// which recovery answers by trying it again). A view on another generation than the delete was recorded against
// says nothing, and the delete is left to its window as every such delete used to be.
func TestRecoveryObserverSettlesALostDeleteFromTheFolder(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000306")
	logical := testLogical(t, 136)
	trash := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Trash", Epoch: 1}}
	store := newMultiCheckpointStore(trash)
	owner := testSessionOwner(t, logical, &genericNoSpecialUseSession{})
	defer owner.Close()
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{trash}); err != nil {
		t.Fatal(err)
	}
	runtime, err := newRuntime(store, []Worker{{Account: account, Mailbox: trash, Owner: owner}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	entry := mail.OperationJournal{
		ID: "lost-delete", LogicalMailbox: logical, Kind: provider.OperationDelete, State: mail.OperationReconciling,
		RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "Trash", ProviderEpoch: 1, RawID: "7"},
	}
	observer := newGmailRecoveryObserver(runtime, &postgres.Repository{})
	evidence := &fakeRecoveryEvidence{members: map[string]bool{"Trash/1/8": true}}
	observer.evidence = evidence

	outcome, observed, err := observer.ObserveOperation(context.Background(), entry)
	if err != nil || !observed || outcome.State != provider.OutcomeApplied || outcome.ValidateForOperation(provider.OperationDelete) != nil {
		t.Fatalf("gone from its folder: outcome=%#v observed=%v err=%v; want applied", outcome, observed, err)
	}

	evidence.members["Trash/1/7"] = true
	if _, observed, err := observer.ObserveOperation(context.Background(), entry); observed || !errors.Is(err, mutation.ErrNotApplied) {
		t.Fatalf("still in its folder: observed=%v err=%v; want ErrNotApplied", observed, err)
	}

	// The folder the delete was recorded against is another generation than the view's: gone there proves nothing.
	stale := entry
	stale.RecoveryEvidence.ProviderEpoch = 2
	if _, observed, err := observer.ObserveOperation(context.Background(), stale); observed || err != nil {
		t.Fatalf("another generation: observed=%v err=%v; want not observed", observed, err)
	}
	// A folder with no running view is not observed either.
	elsewhere := entry
	elsewhere.RecoveryEvidence.ProviderMailboxID = "Junk"
	if _, observed, err := observer.ObserveOperation(context.Background(), elsewhere); observed || err != nil {
		t.Fatalf("a folder with no view: observed=%v err=%v; want not observed", observed, err)
	}
}

// A Sent mailbox that needs more pages than one recovery pass may read is
// not observed yet; that says nothing about the send, so it is reported as
// an unavailable observation, never as an error that stops the runtime.
func TestRecoveryObserverReportsAnOverlongSentSyncAsUnavailable(t *testing.T) {
	previous := recoveryObservationPageBound
	recoveryObservationPageBound = 3
	defer func() { recoveryObservationPageBound = previous }()
	account := testAccount(t, "10000000-0000-4000-8000-000000000302")
	logical := testLogical(t, 132)
	sent := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Sent", Epoch: 1}}
	store := newMultiCheckpointStore(sent)
	session := &genericNoSpecialUseSession{endless: true}
	owner := testSessionOwner(t, logical, session)
	defer owner.Close()
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{sent}); err != nil {
		t.Fatal(err)
	}
	runtime, err := newRuntime(store, []Worker{{Account: account, Mailbox: sent, Owner: owner}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	observer := newGmailRecoveryObserver(runtime, &postgres.Repository{})
	observer.evidence = &fakeRecoveryEvidence{roles: map[provider.SpecialUse][]string{provider.SpecialUseSent: {"Sent"}}}
	entry := mail.OperationJournal{ID: "long-send", LogicalMailbox: logical, Kind: provider.OperationSubmit, State: mail.OperationReconciling, RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: "<long@example.test>"}}
	_, observed, err := observer.ObserveOperation(context.Background(), entry)
	if observed || !errors.Is(err, mutation.ErrObservationUnavailable) {
		t.Fatalf("ObserveOperation() observed=%v err=%v; want an unavailable observation", observed, err)
	}
	if session.served != 3 {
		t.Fatalf("pages read = %d; want the bound of 3", session.served)
	}
}

// A logical mailbox with no running worker (its session could not open, or
// it was removed) cannot be observed right now; that is not an invalid
// request that stops the runtime.
func TestRecoveryObserverReportsAMailboxWithoutWorkersAsUnavailable(t *testing.T) {
	runtime, err := newRuntime(newMultiCheckpointStore(), nil, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	observer := newGmailRecoveryObserver(runtime, &postgres.Repository{})
	logical := testLogical(t, 133)
	entry := mail.OperationJournal{ID: "orphan-send", LogicalMailbox: logical, Kind: provider.OperationSubmit, State: mail.OperationReconciling, RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: "<orphan@example.test>"}}
	if _, observed, err := observer.ObserveOperation(context.Background(), entry); observed || !errors.Is(err, mutation.ErrObservationUnavailable) {
		t.Fatalf("ObserveOperation() observed=%v err=%v; want an unavailable observation", observed, err)
	}
	draft := mail.Draft{ID: "orphan-draft", LogicalMailbox: logical, SyncState: mail.DraftReconciling}
	if _, observed, err := observer.ObserveDraft(context.Background(), draft); observed || !errors.Is(err, mutation.ErrObservationUnavailable) {
		t.Fatalf("ObserveDraft() observed=%v err=%v; want an unavailable observation", observed, err)
	}
}

func (recovery *wakeableRecovery) WaitForCallCount(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for recovery.CallCount() < want {
		if time.Now().After(deadline) {
			t.Fatalf("recovery calls = %d; want %d", recovery.CallCount(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitForRuntimeRecoveryClear(t *testing.T, runtime *Runtime) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for runtime.Health().RecoveryBlocked {
		if time.Now().After(deadline) {
			t.Fatal("durable recovery did not clear")
		}
		time.Sleep(time.Millisecond)
	}
}

// scriptedErrorRecovery returns its errors in order, then succeeds.
type scriptedErrorRecovery struct {
	mu    stdsync.Mutex
	errs  []error
	calls int
}

func (recovery *scriptedErrorRecovery) Recover(context.Context) error {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	recovery.calls++
	if len(recovery.errs) == 0 {
		return nil
	}
	err := recovery.errs[0]
	recovery.errs = recovery.errs[1:]
	return err
}

func (recovery *scriptedErrorRecovery) RecoverDraft(ctx context.Context, _ mail.DraftID) error {
	return recovery.Recover(ctx)
}

// A recovery pass that fails outright (here an observer error that is not a
// blocked barrier) does not stop the runtime: workers start, reads are
// admitted, and the pass is retried until it succeeds.
func TestRuntimeStartsWorkersWhenARecoveryPassFails(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000304")
	logical := testLogical(t, 134)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical}}
	recovery := &scriptedErrorRecovery{errs: []error{errors.New("gmail recovery observation exceeded bounded page count"), mutation.ErrConflict}}
	session := &signallingSession{synced: make(chan struct{})}
	synced := session.synced
	runtime, err := newRuntimeWithHooks(store, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{}, runtimeHooks{recovery: recovery, recoveryRetry: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	runtime.processLock = &recordingProcessLock{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	select {
	case <-synced:
	case err := <-runDone:
		t.Fatalf("Run() = %v; want workers started despite the failed recovery pass", err)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not sync after a failed recovery pass")
	}
	waitForRuntimeClientAPIReady(t, runtime)
	waitForRuntimeRecoveryClear(t, runtime)
	recovery.mu.Lock()
	calls := recovery.calls
	recovery.mu.Unlock()
	if calls != 3 {
		t.Fatalf("recovery passes = %d; want two failures retried and one success", calls)
	}
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

// Central (the notification relay) may be unreachable at boot. Replaying the
// committed outbox then fails, but the runtime still starts and retries the
// replay in the background until it is delivered.
func TestRuntimeStartsWhenStartupPublicationReplayFails(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000305")
	logical := testLogical(t, 135)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	publication := mail.CommittedProjection{
		Account: account, Revision: 1, Cursor: "replay-after-outage",
		Changes: []mail.ProjectionChange{{LogicalMailbox: logical, Provider: mailbox.Provider, Kind: mail.ProjectionUpsert, MessageID: "outage-message", ThreadID: "outage-thread"}},
	}
	store := &memoryProjection{
		state:        persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: publication.Cursor, Revision: 1, BaselineComplete: true},
		publications: []mail.CommittedProjection{publication},
	}
	publisher := &recordingPublisher{store: store, failures: 2}
	runtime, err := newRuntimeWithHooks(store, nil, publisher, Options{}, runtimeHooks{recovery: &recordingRecovery{}, sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }})
	if err != nil {
		t.Fatal(err)
	}
	runtime.bootstrap = func(context.Context) (runtimeBootstrapResult, error) {
		return runtimeBootstrapResult{Account: account}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for len(publisher.deltas()) == 0 {
		select {
		case err := <-runDone:
			t.Fatalf("Run() = %v; want startup to continue past a failed replay", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the failed startup replay was not retried")
		}
		time.Sleep(time.Millisecond)
	}
	waitForRuntimeClientAPIReady(t, runtime)
	if !runtime.Health().Running {
		t.Fatalf("Health() = %+v; want running", runtime.Health())
	}
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

// signallingSession serves one complete page, signals it, then holds steady
// state until its context ends.
type signallingSession struct {
	scriptedSession
	once   stdsync.Once
	synced chan struct{}
}

func (session *signallingSession) Synchronize(_ context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	session.once.Do(func() { close(session.synced) })
	return provider.SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: 17, NextCursor: "after", Changes: []provider.ProviderMessageChange{upsert(request.Mailbox, "1", "3401", "4401", "synced while recovery retries")}}, nil
}

func (session *signallingSession) WaitForChange(ctx context.Context, _ provider.ChangeRequest) (provider.ChangeSignal, error) {
	<-ctx.Done()
	return provider.ChangeSignal{}, ctx.Err()
}

// A parked mailbox re-reads its checkpoint now and then without a provider
// command, so an operator who clears its block (operations unblock-mailbox)
// does not have to restart the Node for it to sync again.
func TestRuntimeParkedMailboxResumesAfterItsBlockIsCleared(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000306")
	logical := testLogical(t, 136)
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	// A second logical mailbox, so the parked one has its own session lane
	// and is not queued behind the other's long provider wait.
	otherLogical := testLogical(t, 137)
	all := provider.MailboxRef{Logical: otherLogical, Provider: mail.ProviderMailbox{ID: "ALL", Epoch: 1}}
	store := newMultiCheckpointStore(inbox, all)
	blocked := store.states["ALL"]
	blocked.FailureCount = 1
	blocked.BlockedErrorTag = provider.TagAuthentication
	store.states["ALL"] = blocked
	session := &blockingViewSession{blockedView: "none", blockedTag: provider.TagAuthentication, waitStarted: make(chan struct{}, 1)}
	otherSession := &blockingViewSession{blockedView: "none", blockedTag: provider.TagAuthentication, waitStarted: make(chan struct{}, 1)}
	runtime, err := newRuntimeWithHooks(store, []Worker{
		{Account: account, Mailbox: inbox, Owner: testSessionOwner(t, logical, session)},
		{Account: account, Mailbox: all, Owner: testSessionOwner(t, otherLogical, otherSession)},
	}, nil, Options{}, runtimeHooks{parkedRecheck: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	waitForRuntimeClientAPIReady(t, runtime)
	time.Sleep(60 * time.Millisecond)
	if state, _ := store.Load(context.Background(), account, otherLogical, "ALL"); state.BaselineComplete {
		t.Fatal("a blocked mailbox synced before its block was cleared")
	}
	store.mu.Lock()
	cleared := store.states["ALL"]
	cleared.FailureCount, cleared.BlockedErrorTag = 0, ""
	store.states["ALL"] = cleared
	store.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for {
		state, _ := store.Load(context.Background(), account, otherLogical, "ALL")
		if state.BaselineComplete {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the parked mailbox did not resume after its block was cleared")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}
