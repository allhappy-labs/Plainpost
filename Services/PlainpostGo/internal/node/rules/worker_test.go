package rules

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/archivefolder"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type fakeWorkerStore struct {
	claimed  []ClaimedAction
	targets  map[provider.SpecialUse]error
	finished map[string]ActionState
	errors   map[string]string
	retried  map[string]time.Time
	deferred map[string]time.Time
}

func newFakeWorkerStore(actions ...ClaimedAction) *fakeWorkerStore {
	return &fakeWorkerStore{claimed: actions, targets: map[provider.SpecialUse]error{}, finished: map[string]ActionState{}, errors: map[string]string{}, retried: map[string]time.Time{}, deferred: map[string]time.Time{}}
}

func (s *fakeWorkerStore) ClaimRuleActions(context.Context, identity.AccountID, string, time.Time, time.Duration, int) ([]ClaimedAction, error) {
	claimed := s.claimed
	s.claimed = nil
	return claimed, nil
}

func (s *fakeWorkerStore) RuleActionTarget(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID, _ string, destination provider.SpecialUse) (provider.ProviderMessageRef, provider.MailboxRef, error) {
	if err := s.targets[destination]; err != nil {
		return provider.ProviderMessageRef{}, provider.MailboxRef{}, err
	}
	ref := provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, ExpectedUIDValidity: 7}, RawID: "41"}
	if destination == provider.SpecialUseNone {
		return ref, provider.MailboxRef{}, nil
	}
	return ref, provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: string(destination), Epoch: 1}, ExpectedUIDValidity: 9}, nil
}

func (s *fakeWorkerStore) FinishRuleAction(_ context.Context, _ identity.AccountID, action ClaimedAction, _ string, state ActionState, lastError string) error {
	s.finished[string(action.Action)], s.errors[string(action.Action)] = state, lastError
	return nil
}

func (s *fakeWorkerStore) RetryRuleAction(_ context.Context, _ identity.AccountID, action ClaimedAction, _ string, availableAt time.Time, lastError string) error {
	s.retried[string(action.Action)], s.errors[string(action.Action)] = availableAt, lastError
	return nil
}

func (s *fakeWorkerStore) DeferRuleAction(_ context.Context, _ identity.AccountID, action ClaimedAction, _ string, availableAt time.Time, lastError string) error {
	s.deferred[string(action.Action)], s.errors[string(action.Action)] = availableAt, lastError
	return nil
}

var workerNow = time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)

func testClaim(action Action, attempts int) ClaimedAction {
	return ClaimedAction{Logical: mustLogical([]byte("01234567890123456789012345678901")), MessageID: "m1", Action: action, RuleIDs: []string{"r1"}, Attempts: attempts}
}

func applied() (provider.OperationOutcome, error) {
	return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, nil
}

func testWorker(store WorkerStore, run func(provider.Operation) (provider.OperationOutcome, error)) *Worker {
	return &Worker{
		Account: identity.AccountID{1}, Store: store, Owner: "w1", Now: func() time.Time { return workerNow },
		Runner: RunnerFunc(func(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, op provider.Operation) (provider.OperationOutcome, error) {
			return run(op)
		}),
	}
}

func TestWorkerRunsEachActionAsTheRightProviderOperation(t *testing.T) {
	store := newFakeWorkerStore(testClaim(ActionMarkAsRead, 1), testClaim(ActionMoveToJunk, 1), testClaim(ActionSkipInbox, 1))
	var ran []provider.Operation
	var touched []string
	worker := testWorker(store, func(op provider.Operation) (provider.OperationOutcome, error) {
		ran = append(ran, op)
		return applied()
	})
	worker.AfterPass = func(_ context.Context, ruleIDs []string) { touched = ruleIDs }
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(ran) != 3 {
		t.Fatalf("ran %d operations, want 3", len(ran))
	}
	if ran[0].Kind != provider.OperationSetFlags || len(ran[0].SetFlags.Add) != 1 || ran[0].SetFlags.Add[0] != provider.FlagSeen || ran[0].SetFlags.Ref.RawID != "41" {
		t.Errorf("Mark as Read = %#v", ran[0])
	}
	if ran[1].Kind != provider.OperationMove || ran[1].Move.Destination.Provider.ID != string(provider.SpecialUseJunk) || ran[1].Move.Archive || ran[1].Move.Ref.Mailbox.Provider.ID != "inbox" {
		t.Errorf("Junk = %#v", ran[1])
	}
	if ran[2].Kind != provider.OperationMove || !ran[2].Move.Archive || ran[2].Move.Destination.Provider.ID != string(provider.SpecialUseAll) {
		t.Errorf("Skip Inbox = %#v", ran[2])
	}
	for _, op := range ran {
		if err := op.Validate(); err != nil || op.ID == "" {
			t.Errorf("operation %q does not validate: %v", op.ID, err)
		}
	}
	if ran[1].ID == ran[2].ID || ran[1].ID != operationID(worker.Account, testClaim(ActionMoveToJunk, 1)) {
		t.Errorf("operation IDs must be stable per action and distinct: %q %q", ran[1].ID, ran[2].ID)
	}
	for _, action := range []string{"moveToJunk", "skipInbox", "markAsRead"} {
		if store.finished[action] != StateDone || store.errors[action] != "" {
			t.Errorf("%s finished %q (%q), want done", action, store.finished[action], store.errors[action])
		}
	}
	if len(touched) != 1 || touched[0] != "r1" {
		t.Errorf("AfterPass rule IDs = %v", touched)
	}
}

// No Junk or Archive folder ends the action as skipped (the message stays in the
// Inbox, never hidden); mail that already left the Inbox is done; a provider error
// backs off and fails after MaxAttempts.
func TestWorkerSkipsWithoutJunkFinishesMailThatLeftAndRetriesThenFails(t *testing.T) {
	store := newFakeWorkerStore(testClaim(ActionMoveToJunk, 1), testClaim(ActionSkipInbox, 1), testClaim(ActionMarkAsRead, 2))
	store.targets[provider.SpecialUseJunk] = ErrNoDestination
	store.targets[provider.SpecialUseAll] = mail.ErrNotFound
	calls := 0
	worker := testWorker(store, func(provider.Operation) (provider.OperationOutcome, error) {
		calls++
		return provider.OperationOutcome{}, errors.New("connection reset")
	})
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.finished["moveToJunk"] != StateSkipped || store.errors["moveToJunk"] != "no_junk_mailbox" {
		t.Errorf("no Junk: %q %q", store.finished["moveToJunk"], store.errors["moveToJunk"])
	}
	if store.finished["skipInbox"] != StateDone || store.errors["skipInbox"] != "not_in_inbox" {
		t.Errorf("message already out of the Inbox: %q %q, want done", store.finished["skipInbox"], store.errors["skipInbox"])
	}
	if got := store.retried["markAsRead"]; !got.Equal(workerNow.Add(20*time.Second)) || store.errors["markAsRead"] != "connection reset" {
		t.Errorf("retry at %v, want %v (5s × 2^attempts)", got, workerNow.Add(20*time.Second))
	}
	if calls != 1 {
		t.Errorf("provider calls = %d, want only Mark as Read", calls)
	}

	final := newFakeWorkerStore(testClaim(ActionMarkAsRead, MaxAttempts))
	worker.Store = final
	_ = worker.RunOnce(context.Background())
	if final.finished["markAsRead"] != StateFailed || final.errors["markAsRead"] != "connection reset" {
		t.Errorf("last attempt: %q %q, want failed", final.finished["markAsRead"], final.errors["markAsRead"])
	}

	noArchive := newFakeWorkerStore(testClaim(ActionSkipInbox, 1))
	noArchive.targets[provider.SpecialUseAll] = ErrNoDestination
	noArchive.targets[provider.SpecialUseArchive] = ErrNoDestination
	worker.Store = noArchive
	_ = worker.RunOnce(context.Background())
	if noArchive.finished["skipInbox"] != StateSkipped || noArchive.errors["skipInbox"] != "no_archive_mailbox" {
		t.Errorf("no archive: %q %q", noArchive.finished["skipInbox"], noArchive.errors["skipInbox"])
	}
}

// The mailbox lane being unavailable (or the mailbox not synced yet) means nothing
// ran: the action waits without spending an attempt, however often that happens,
// until it has waited a day since it first had to.
func TestWorkerDefersWhileTheMailboxLaneIsUnavailable(t *testing.T) {
	unavailable := fmt.Errorf("%w: runtime stopping", ingest.ErrMailboxUnavailable)
	store := newFakeWorkerStore(testClaim(ActionMoveToJunk, MaxAttempts))
	worker := testWorker(store, func(provider.Operation) (provider.OperationOutcome, error) {
		return provider.OperationOutcome{}, unavailable
	})
	_ = worker.RunOnce(context.Background())
	if got := store.deferred["moveToJunk"]; !got.Equal(workerNow.Add(deferDelay)) || store.finished["moveToJunk"] != "" || len(store.retried) != 0 {
		t.Fatalf("lane unavailable on the last attempt: deferred %v, finished %q, retried %v", got, store.finished["moveToJunk"], store.retried)
	}

	resolving := newFakeWorkerStore(testClaim(ActionMoveToJunk, 1))
	resolving.targets[provider.SpecialUseJunk] = ingest.ErrMailboxUnavailable
	worker.Store = resolving
	_ = worker.RunOnce(context.Background())
	if resolving.deferred["moveToJunk"].IsZero() {
		t.Fatal("an unavailable mailbox while resolving the target was not deferred")
	}

	unsynced := newFakeWorkerStore(testClaim(ActionMoveToJunk, MaxAttempts))
	unsynced.targets[provider.SpecialUseJunk] = fmt.Errorf("%w: no UID validity", ErrTargetNotReady)
	worker.Store = unsynced
	_ = worker.RunOnce(context.Background())
	if unsynced.deferred["moveToJunk"].IsZero() || unsynced.finished["moveToJunk"] != "" {
		t.Fatalf("an unsynced Junk folder on the last attempt: deferred %v, finished %q", unsynced.deferred, unsynced.finished["moveToJunk"])
	}

	old := testClaim(ActionMoveToJunk, 1)
	old.DeferredSince = workerNow.Add(-maxDeferral - time.Second)
	stale := newFakeWorkerStore(old)
	worker.Store = stale
	_ = worker.RunOnce(context.Background())
	if stale.finished["moveToJunk"] != StateFailed || stale.errors["moveToJunk"] != "mailbox_unavailable" {
		t.Fatalf("a day-old unavailable action: %q %q, want failed", stale.finished["moveToJunk"], stale.errors["moveToJunk"])
	}
}

func TestWorkerMapsProviderOutcomes(t *testing.T) {
	for _, test := range []struct {
		name    string
		outcome provider.OperationOutcome
		state   ActionState
		reason  string
		retried bool
	}{
		{"message gone at the provider", provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeNotFound, SentCopy: provider.SentCopyNotApplicable}, StateDone, "not_found", false},
		{"provider refused", provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied, SentCopy: provider.SentCopyNotApplicable}, StateFailed, "permission_denied", false},
		{"mailbox changed under it", provider.OperationOutcome{State: provider.OutcomeConflicted, Code: provider.CodePreconditionFailed, SentCopy: provider.SentCopyNotApplicable}, "", "precondition_failed", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newFakeWorkerStore(testClaim(ActionMoveToJunk, 1))
			worker := testWorker(store, func(provider.Operation) (provider.OperationOutcome, error) { return test.outcome, nil })
			_ = worker.RunOnce(context.Background())
			if store.finished["moveToJunk"] != test.state || store.errors["moveToJunk"] != test.reason || (!store.retried["moveToJunk"].IsZero()) != test.retried {
				t.Fatalf("finished %q (%q), retried %v", store.finished["moveToJunk"], store.errors["moveToJunk"], store.retried)
			}
		})
	}
}

// A worker stopping mid-pass records nothing for the action it was running: its
// lease expires and the action is claimed again, re-resolved from the projection.
func TestWorkerLeavesTheLeaseWhenItsContextEnds(t *testing.T) {
	store := newFakeWorkerStore(testClaim(ActionMoveToJunk, 1), testClaim(ActionSkipInbox, 1))
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	worker := testWorker(store, func(provider.Operation) (provider.OperationOutcome, error) {
		calls++
		cancel()
		return provider.OperationOutcome{}, context.Canceled
	})
	_ = worker.RunOnce(ctx)
	if calls != 1 || len(store.finished) != 0 || len(store.retried) != 0 || len(store.deferred) != 0 {
		t.Fatalf("calls %d, finished %v, retried %v, deferred %v", calls, store.finished, store.retried, store.deferred)
	}
}

// Skip Inbox archives like the client: Gmail's All Mail, else a generic IMAP
// account's Archive folder.
func TestWorkerArchivesToTheArchiveFolderWithoutAllMail(t *testing.T) {
	store := newFakeWorkerStore(testClaim(ActionSkipInbox, 1))
	store.targets[provider.SpecialUseAll] = ErrNoDestination
	var ran []provider.Operation
	worker := testWorker(store, func(op provider.Operation) (provider.OperationOutcome, error) {
		ran = append(ran, op)
		return applied()
	})
	_ = worker.RunOnce(context.Background())
	if len(ran) != 1 || ran[0].Move.Destination.Provider.ID != string(provider.SpecialUseArchive) || !ran[0].Move.Archive || store.finished["skipInbox"] != StateDone {
		t.Fatalf("ran %#v, finished %q", ran, store.finished["skipInbox"])
	}
}

// A generic IMAP server reports a MOVE's expunge only to a reconcile of the source
// mailbox, so after a pass the worker names each mailbox its applied moves left, once,
// for the platform to reconcile now instead of at the next periodic sweep.
func TestWorkerReportsTheSourceMailboxesOfAppliedMovesOncePerPass(t *testing.T) {
	second := testClaim(ActionMoveToJunk, 1)
	second.MessageID = "m2"
	store := newFakeWorkerStore(testClaim(ActionMoveToJunk, 1), second, testClaim(ActionMarkAsRead, 1), testClaim(ActionSkipInbox, 1))
	worker := testWorker(store, func(op provider.Operation) (provider.OperationOutcome, error) {
		if op.Kind == provider.OperationMove && op.Move.Archive {
			// Not moved: the message had already gone.
			return provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeNotFound, SentCopy: provider.SentCopyNotApplicable}, nil
		}
		return applied()
	})
	var passes [][]provider.MailboxRef
	worker.AfterMoves = func(_ context.Context, sources []provider.MailboxRef) { passes = append(passes, sources) }
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(passes) != 1 || len(passes[0]) != 1 {
		t.Fatalf("AfterMoves calls = %v, want one call naming the Inbox once", passes)
	}
	if source := passes[0][0]; source.Provider.ID != "inbox" || source.Logical != testClaim(ActionMoveToJunk, 1).Logical {
		t.Errorf("AfterMoves source = %#v, want the moves' source Inbox", source)
	}

	// A pass that moved nothing reports nothing.
	store.claimed = []ClaimedAction{testClaim(ActionMarkAsRead, 1)}
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(passes) != 1 {
		t.Fatalf("AfterMoves ran after a pass without a move: %v", passes)
	}
}

// Skip Inbox on an account without an archive mailbox creates its Archive folder once and
// looks the destination up again; the new folder then waits for its first sync.
func TestSkipInboxCreatesMissingArchive(t *testing.T) {
	store := newFakeWorkerStore(testClaim(ActionSkipInbox, 1))
	store.targets[provider.SpecialUseAll] = ErrNoDestination
	store.targets[provider.SpecialUseArchive] = ErrNoDestination
	var created []identity.LogicalMailboxID
	var ran []provider.Operation
	worker := testWorker(store, func(op provider.Operation) (provider.OperationOutcome, error) {
		ran = append(ran, op)
		return applied()
	})
	worker.CreateArchive = func(_ context.Context, account identity.AccountID, logical identity.LogicalMailboxID) error {
		created = append(created, logical)
		delete(store.targets, provider.SpecialUseArchive) // the archive mailbox now resolves
		return nil
	}
	_ = worker.RunOnce(context.Background())
	if len(created) != 1 || len(ran) != 1 || ran[0].Move.Destination.Provider.ID != string(provider.SpecialUseArchive) || !ran[0].Move.Archive || store.finished["skipInbox"] != StateDone {
		t.Fatalf("created %v, ran %#v, finished %q", created, ran, store.finished["skipInbox"])
	}

	// Created but not synced yet: the action waits, without spending an attempt.
	unsynced := newFakeWorkerStore(testClaim(ActionSkipInbox, 1))
	unsynced.targets[provider.SpecialUseAll] = ErrNoDestination
	unsynced.targets[provider.SpecialUseArchive] = ErrNoDestination
	worker = testWorker(unsynced, func(provider.Operation) (provider.OperationOutcome, error) { return applied() })
	worker.CreateArchive = func(context.Context, identity.AccountID, identity.LogicalMailboxID) error {
		unsynced.targets[provider.SpecialUseArchive] = ErrTargetNotReady
		return nil
	}
	_ = worker.RunOnce(context.Background())
	if _, deferred := unsynced.deferred["skipInbox"]; !deferred || unsynced.finished["skipInbox"] != "" {
		t.Fatalf("unsynced: deferred %v, finished %q", unsynced.deferred, unsynced.finished["skipInbox"])
	}

	// A refused create keeps today's skip, after exactly one try.
	refused := newFakeWorkerStore(testClaim(ActionSkipInbox, 1))
	refused.targets[provider.SpecialUseAll] = ErrNoDestination
	refused.targets[provider.SpecialUseArchive] = ErrNoDestination
	tries := 0
	worker = testWorker(refused, func(provider.Operation) (provider.OperationOutcome, error) { return applied() })
	worker.CreateArchive = func(context.Context, identity.AccountID, identity.LogicalMailboxID) error {
		tries++
		return archivefolder.ErrRefused
	}
	_ = worker.RunOnce(context.Background())
	if tries != 1 || refused.finished["skipInbox"] != StateSkipped || refused.errors["skipInbox"] != "no_archive_mailbox" {
		t.Fatalf("refused: tries %d, %q %q", tries, refused.finished["skipInbox"], refused.errors["skipInbox"])
	}

	// Passing trouble (a failed registration, a reconfiguration that didn't finish) is
	// retried with backoff, never a permanent skip.
	transient := newFakeWorkerStore(testClaim(ActionSkipInbox, 1))
	transient.targets[provider.SpecialUseAll] = ErrNoDestination
	transient.targets[provider.SpecialUseArchive] = ErrNoDestination
	worker = testWorker(transient, func(provider.Operation) (provider.OperationOutcome, error) { return applied() })
	worker.CreateArchive = func(context.Context, identity.AccountID, identity.LogicalMailboxID) error {
		return errors.New("connection reset")
	}
	_ = worker.RunOnce(context.Background())
	if _, retried := transient.retried["skipInbox"]; !retried || transient.finished["skipInbox"] != "" || transient.errors["skipInbox"] != "connection reset" {
		t.Fatalf("transient: retried %v, finished %q, error %q", transient.retried, transient.finished["skipInbox"], transient.errors["skipInbox"])
	}

	// A lane that never ran defers instead of skipping.
	busy := newFakeWorkerStore(testClaim(ActionSkipInbox, 1))
	busy.targets[provider.SpecialUseAll] = ErrNoDestination
	busy.targets[provider.SpecialUseArchive] = ErrNoDestination
	worker = testWorker(busy, func(provider.Operation) (provider.OperationOutcome, error) { return applied() })
	worker.CreateArchive = func(context.Context, identity.AccountID, identity.LogicalMailboxID) error {
		return ingest.ErrMailboxUnavailable
	}
	_ = worker.RunOnce(context.Background())
	if _, deferred := busy.deferred["skipInbox"]; !deferred {
		t.Fatalf("busy lane: finished %q, want deferred", busy.finished["skipInbox"])
	}
}

// A Junk move never creates a folder, and neither does an account with an archive.
func TestSkipInboxCreatesOnlyWhenNoArchiveResolves(t *testing.T) {
	junk := newFakeWorkerStore(testClaim(ActionMoveToJunk, 1))
	junk.targets[provider.SpecialUseJunk] = ErrNoDestination
	tries := 0
	worker := testWorker(junk, func(provider.Operation) (provider.OperationOutcome, error) { return applied() })
	worker.CreateArchive = func(context.Context, identity.AccountID, identity.LogicalMailboxID) error { tries++; return nil }
	_ = worker.RunOnce(context.Background())
	worker.Store = newFakeWorkerStore(testClaim(ActionSkipInbox, 1))
	_ = worker.RunOnce(context.Background())
	if tries != 0 {
		t.Fatalf("created %d times", tries)
	}
}

// Gmail archives to All Mail and never gets a created folder: the ensurer refuses it
// before the provider is asked, so the action is skipped as before.
func TestGmailSkipInboxNeverCreates(t *testing.T) {
	store := newFakeWorkerStore(testClaim(ActionSkipInbox, 1))
	store.targets[provider.SpecialUseAll] = ErrNoDestination
	store.targets[provider.SpecialUseArchive] = ErrNoDestination
	session := &creatorSession{}
	ensurer := &archivefolder.Ensurer{
		Store: gmailArchiveStore{}, Runtime: reconfigureNothing{},
		Lane: func(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
			return fn(session)
		},
	}
	worker := testWorker(store, func(provider.Operation) (provider.OperationOutcome, error) { return applied() })
	worker.CreateArchive = ensurer.Ensure
	_ = worker.RunOnce(context.Background())
	if session.created != 0 || store.finished["skipInbox"] != StateSkipped || store.errors["skipInbox"] != "no_archive_mailbox" {
		t.Fatalf("created %d, %q %q", session.created, store.finished["skipInbox"], store.errors["skipInbox"])
	}
}

type gmailArchiveStore struct{}

func (gmailArchiveStore) ArchiveFolderCreatable(context.Context, identity.AccountID, identity.LogicalMailboxID) (bool, error) {
	return false, nil // Gmail: it has All Mail
}

func (gmailArchiveStore) ArchiveMailboxRegistered(context.Context, identity.AccountID, identity.LogicalMailboxID) (bool, error) {
	return false, nil
}

func (gmailArchiveStore) RegisterArchiveMailbox(context.Context, identity.AccountID, identity.LogicalMailboxID, string) error {
	return nil
}

type creatorSession struct {
	provider.ProviderSession
	created int
}

func (s *creatorSession) CreateMailbox(context.Context, []string) (string, error) {
	s.created++
	return "Archive", nil
}

type reconfigureNothing struct{}

func (reconfigureNothing) Reconfigure(context.Context, identity.AccountID) error { return nil }
