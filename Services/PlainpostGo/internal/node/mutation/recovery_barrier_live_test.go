package mutation

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5/pgxpool"
)

// failingLiveObserver models an observer whose provider I/O fails, for
// example DNS that is not up yet while the Node boots.
type failingLiveObserver struct {
	mu    sync.Mutex
	err   error
	calls int
}

func (observer *failingLiveObserver) ObserveOperation(context.Context, mail.OperationJournal) (provider.OperationOutcome, bool, error) {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	observer.calls++
	return provider.OperationOutcome{}, false, observer.err
}

func (observer *failingLiveObserver) ObserveDraft(context.Context, mail.Draft) (mail.Draft, bool, error) {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	observer.calls++
	return mail.Draft{}, false, observer.err
}

func (observer *failingLiveObserver) callCount() int {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	return observer.calls
}

var liveAcceptedSendOutcome = provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyProviderManaged}

// seedLiveReconcilingFlag journals a flag change that reached the provider at
// started and was never observed, as a lost connection mid STORE leaves it.
func seedLiveReconcilingFlag(t *testing.T, repository *postgres.Repository, account identity.AccountID, logical identity.LogicalMailboxID, id string, started time.Time) mail.OperationJournal {
	t.Helper()
	return seedLiveReconcilingOperation(t, repository, account, logical, seedLiveJournalEntry(t, account, logical, id), started)
}

// seedLiveReconcilingOperation drives one journal entry through claim and
// provider start into unobserved reconciliation at started.
func seedLiveReconcilingOperation(t *testing.T, repository *postgres.Repository, account identity.AccountID, logical identity.LogicalMailboxID, entry mail.OperationJournal, started time.Time) mail.OperationJournal {
	t.Helper()
	ctx := context.Background()
	id := entry.ID
	stored, err := repository.RecordDurableOperation(ctx, account, entry)
	if err != nil {
		t.Fatalf("RecordDurableOperation(%s) = %v", id, err)
	}
	claimed, acquired, err := repository.ClaimMailboxOperation(ctx, account, logical, "live-seed", started, started.Add(time.Minute))
	if err != nil || !acquired || claimed.ID != stored.ID {
		t.Fatalf("seed claim %s = %s acquired=%v, %v", id, claimed.ID, acquired, err)
	}
	if _, err := repository.MarkOperationProviderStarted(ctx, account, stored.ID, stored.Digest, "live-seed", started); err != nil {
		t.Fatalf("seed provider start %s = %v", id, err)
	}
	reconciling, err := repository.BeginOperationReconciliation(ctx, account, stored.ID, stored.Digest, "live-seed", started)
	if err != nil || reconciling.State != mail.OperationReconciling {
		t.Fatalf("seed reconciliation %s = %s, %v", id, reconciling.State, err)
	}
	return reconciling
}

func seedLiveJournalEntry(t *testing.T, account identity.AccountID, logical identity.LogicalMailboxID, id string) mail.OperationJournal {
	t.Helper()
	return seedLiveOperationEntry(t, account, logical, id, mutationSetSeenOperation(logical, id))
}

func seedLiveOperationEntry(t *testing.T, account identity.AccountID, logical identity.LogicalMailboxID, id string, operation provider.Operation) mail.OperationJournal {
	t.Helper()
	entry, err := durableJournalEntry([]byte(id), VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: operation}, mutationTestPrincipal(t, account))
	if err != nil {
		t.Fatalf("durableJournalEntry(%s) = %v", id, err)
	}
	return entry
}

// The blocked-recovery retry can fire while a mutation admitted before it is
// inside its provider call. Recovery must leave a row with a live execution
// lease alone: flipping it to reconciling made the executor's completion fail,
// so a send the provider accepted later became delivery_uncertain. A
// pre-provider row with a live lease is likewise not reset to pending.
func TestLiveMutationServiceRecoveryLeavesLiveProviderCallExecuting(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	ctx := context.Background()
	principal := mutationTestPrincipal(t, account)
	send := mutationSubmitOperation("live-send-during-recovery")
	verifier := &mapVerifier{values: map[string]VerifiedOperation{
		"live-send-during-recovery": {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: send},
	}}
	sendID := deterministicChildOperationID(account, send.ID, 0)
	supervisor, err := newSupervisor(repository, account, &scriptedLiveObserver{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	var recoverErr error
	var during mail.OperationJournal
	events := []string{}
	session := &recordingSession{events: &events, outcome: liveAcceptedSendOutcome}
	session.onApply = func() {
		// The retry timer fires mid SMTP DATA.
		recoverErr = supervisor.Recover(ctx)
		during, _ = liveReceiptOutcome(t, repository, account, sendID)
	}
	service, err := newService(postgresJournal{repository: repository}, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "live-send-during-recovery-owner", time.Now, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := service.Apply(ctx, principal, []byte("live-send-during-recovery"))
	if !errors.Is(recoverErr, ErrRecoveryBlocked) {
		t.Fatalf("Recover() during the provider call = %v; want the live execution to block recovery", recoverErr)
	}
	if during.State != mail.OperationExecuting || during.ProviderStartedAt == nil || during.LeaseOwner != "live-send-during-recovery-owner" {
		t.Fatalf("send during recovery = %s started=%v lease=%q; want untouched executing row", during.State, during.ProviderStartedAt != nil, during.LeaseOwner)
	}
	if err != nil || got != liveAcceptedSendOutcome {
		t.Fatalf("send Apply() = %#v, %v; want applied", got, err)
	}
	if stored, outcome := liveReceiptOutcome(t, repository, account, sendID); stored.State != mail.OperationApplied || outcome != liveAcceptedSendOutcome {
		t.Fatalf("send receipt = %s %#v; want applied", stored.State, outcome)
	}
	if err := supervisor.Recover(ctx); err != nil {
		t.Fatalf("Recover() after the send completed = %v", err)
	}

	// A live pre-provider lease (claimed, provider start not yet committed).
	flag := seedLiveJournalEntry(t, account, logical, "live-flag-live-lease")
	if _, err := repository.RecordDurableOperation(ctx, account, flag); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if claimed, acquired, err := repository.ClaimMailboxOperation(ctx, account, logical, "live-other-executor", now, now.Add(2*time.Minute)); err != nil || !acquired || claimed.ID != flag.ID {
		t.Fatalf("claim = %s acquired=%v, %v", claimed.ID, acquired, err)
	}
	if err := supervisor.Recover(ctx); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() with a live pre-provider lease = %v; want barrier", err)
	}
	if stored, _ := liveReceiptOutcome(t, repository, account, flag.ID); stored.State != mail.OperationExecuting || stored.LeaseOwner != "live-other-executor" {
		t.Fatalf("pre-provider row after recovery = %s lease=%q; want untouched executing row", stored.State, stored.LeaseOwner)
	}
	if calls := session.calls(); calls != 1 {
		t.Fatalf("provider calls = %d, want 1", calls)
	}
}

// Observer provider I/O failing during recovery (DNS not up at boot) is "not
// observed", never a fatal recovery error: an uncertain send does not block, a
// reconciling head follows its window, and a later successful observation can
// still resolve the send. A conflict from the observer stays fatal.
func TestLiveMutationServiceRecoverySurvivesObserverProviderErrors(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	ctx := context.Background()
	principal := mutationTestPrincipal(t, account)
	send := mutationSubmitOperation("live-uncertain-send-observer-down")
	verifier := &mapVerifier{values: map[string]VerifiedOperation{
		"live-uncertain-send-observer-down": {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: send},
	}}
	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	events := []string{}
	session := &recordingSession{events: &events, err: provider.NewError(provider.TagUnavailable, provider.RetryNever, 0, context.Canceled), onApply: cancelRequest}
	service, err := newService(postgresJournal{repository: repository}, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "live-observer-down-owner", time.Now, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(requestCtx, principal, []byte("live-uncertain-send-observer-down")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled send Apply() = %v", err)
	}
	sendID := deterministicChildOperationID(account, send.ID, 0)
	if stored, _ := liveReceiptOutcome(t, repository, account, sendID); stored.State != mail.OperationDeliveryUncertain {
		t.Fatalf("send = %s; want delivery_uncertain", stored.State)
	}
	flagMailbox := mutationMailbox(t, 35)
	if err := repository.EnsureProviderMailbox(ctx, account, flagMailbox, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC()
	flag := seedLiveReconcilingFlag(t, repository, account, flagMailbox, "live-reconciling-flag-observer-down", started)

	clock := started
	now := func() time.Time { return clock }
	down := &failingLiveObserver{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil)}
	supervisor, err := newSupervisor(repository, account, down, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(ctx); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() with the observer down inside the window = %v; want only the reconciling barrier", err)
	}
	if down.callCount() < 2 {
		t.Fatalf("observer calls = %d; want both heads observed", down.callCount())
	}
	clock = started.Add(mail.NonSubmitReconciliationWindow + time.Second)
	if err := supervisor.Recover(ctx); err != nil {
		t.Fatalf("Recover() with the observer down after the window = %v; want recovery to complete", err)
	}
	if stored, outcome := liveReceiptOutcome(t, repository, account, flag.ID); stored.State != mail.OperationConflicted || outcome != liveConflictedOutcome {
		t.Fatalf("flag after the window = %s %#v; want no-effect conflict", stored.State, outcome)
	}
	if stored, _ := liveReceiptOutcome(t, repository, account, sendID); stored.State != mail.OperationDeliveryUncertain || stored.Reconciled {
		t.Fatalf("send with observer down = %s reconciled=%v; want unreconciled delivery_uncertain", stored.State, stored.Reconciled)
	}

	conflicting := &failingLiveObserver{err: ErrConflict}
	if supervisor, err = newSupervisor(repository, account, conflicting, now); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(ctx); !errors.Is(err, ErrConflict) {
		t.Fatalf("Recover() with a conflicting observer = %v; want the conflict to stay fatal", err)
	}

	late := &scriptedLiveObserver{outcomes: map[string]provider.OperationOutcome{sendID: {State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyObserved}}}
	if supervisor, err = newSupervisor(repository, account, late, now); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(ctx); err != nil {
		t.Fatalf("Recover() once the observer is back = %v", err)
	}
	if stored, _ := liveReceiptOutcome(t, repository, account, sendID); stored.State != mail.OperationApplied || !stored.Reconciled {
		t.Fatalf("send after a later observation = %s reconciled=%v; want reconciled applied", stored.State, stored.Reconciled)
	}
	if calls := session.calls(); calls != 1 {
		t.Fatalf("provider calls = %d, want 1 (never resent)", calls)
	}
}

// ageLiveOperation moves a receipt's admission (available_at, which
// PostgreSQL stamps) back by age, as if it had been journaled that long ago.
func ageLiveOperation(t *testing.T, pool *pgxpool.Pool, id string, age time.Duration) {
	t.Helper()
	tag, err := pool.Exec(context.Background(), "UPDATE node_operations SET available_at=available_at-make_interval(secs => $2),created_at=created_at-make_interval(secs => $2) WHERE id=$1", id, age.Seconds())
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("age operation %s = %v rows=%d", id, err, tag.RowsAffected())
	}
}

// liveProcessClock is the fake monotonic process clock the repository uses to
// measure how long this process has observed an unstarted receipt as the head
// of its mailbox. Installing it models a fresh Node process.
type liveProcessClock struct {
	mu  sync.Mutex
	now time.Time
}

func newLiveProcessClock(repository *postgres.Repository) *liveProcessClock {
	clock := &liveProcessClock{now: time.Now()}
	repository.SetUnstartedHeadClock(clock.Now)
	return clock
}

func (clock *liveProcessClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *liveProcessClock) Advance(duration time.Duration) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = clock.now.Add(duration)
}

// recordLivePendingOperation journals a flag change exactly as a device's
// request would, without running it: the device went away before replaying.
func recordLivePendingOperation(t *testing.T, repository *postgres.Repository, account identity.AccountID, logical identity.LogicalMailboxID, id string) mail.OperationJournal {
	t.Helper()
	stored, err := repository.RecordDurableOperation(context.Background(), account, seedLiveJournalEntry(t, account, logical, id))
	if err != nil || stored.State != mail.OperationPending {
		t.Fatalf("RecordDurableOperation(%s) = %s, %v; want pending", id, stored.State, err)
	}
	return stored
}

// A pending head that never reached the provider and whose device never
// replays must not block recovery or its mailbox forever. Until this process
// has observed it as the head for the window it still blocks; after that,
// recovery resolves it to the no-effect conflict, the next mutation proceeds,
// and a replay by its device returns the conflict without a provider call.
func TestLiveMutationServiceAbandonedPendingHeadResolvesAfterWindow(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	clock := newLiveProcessClock(repository)
	ctx := context.Background()
	principal := mutationTestPrincipal(t, account)
	abandoned := mutationSetSeenOperation(logical, "live-abandoned-pending-flag")
	next := mutationSetSeenOperation(logical, "live-after-abandoned-pending")
	verifier := &mapVerifier{values: map[string]VerifiedOperation{
		"live-abandoned-pending-flag":  {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: abandoned},
		"live-after-abandoned-pending": {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: next},
	}}
	blocker := seedLiveReconcilingFlag(t, repository, account, logical, "live-pending-blocker", time.Now().UTC())
	events := []string{}
	session := &recordingSession{events: &events, outcome: liveAppliedOutcome}
	service, err := newService(postgresJournal{repository: repository}, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "live-abandoned-pending-owner", time.Now, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	// The device's request is journaled behind the blocker, then the device
	// goes away and never replays it.
	if _, err := service.Apply(ctx, principal, []byte("live-abandoned-pending-flag")); !errors.Is(err, ErrReconciliationRequired) {
		t.Fatalf("queued Apply() = %v; want reconciliation barrier", err)
	}
	abandonedID := deterministicChildOperationID(account, abandoned.ID, 0)
	if stored, _ := liveReceiptOutcome(t, repository, account, abandonedID); stored.State != mail.OperationPending {
		t.Fatalf("queued receipt = %s; want pending", stored.State)
	}
	result, err := provider.EncodeOperationOutcomeV1(liveAppliedOutcome)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveDurableOperation(ctx, account, blocker.ID, blocker.Digest, mail.OperationApplied, result, "", provider.SentCopyNotApplicable); err != nil {
		t.Fatalf("resolve blocker = %v", err)
	}

	supervisor, err := newSupervisor(repository, account, &scriptedLiveObserver{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(ctx); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() first observing the head = %v; want the pending barrier", err)
	}
	clock.Advance(mail.UnstartedHeadWindow - 30*time.Second)
	if err := supervisor.Recover(ctx); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() inside the head window = %v; want the pending barrier", err)
	}
	if stored, _ := liveReceiptOutcome(t, repository, account, abandonedID); stored.State != mail.OperationPending {
		t.Fatalf("pending head inside the window = %s; want pending", stored.State)
	}

	clock.Advance(time.Minute)
	if err := supervisor.Recover(ctx); err != nil {
		t.Fatalf("Recover() after the head window = %v; want the abandoned head released", err)
	}
	if stored, outcome := liveReceiptOutcome(t, repository, account, abandonedID); stored.State != mail.OperationConflicted || stored.Reconciled || stored.ProviderStartedAt != nil || outcome != liveConflictedOutcome {
		t.Fatalf("abandoned head = %s reconciled=%v started=%v %#v; want never-started no-effect conflict", stored.State, stored.Reconciled, stored.ProviderStartedAt != nil, outcome)
	}
	if calls := session.calls(); calls != 0 {
		t.Fatalf("provider calls after recovery = %d, want 0", calls)
	}
	if got, err := service.Apply(ctx, principal, []byte("live-after-abandoned-pending")); err != nil || got != liveAppliedOutcome {
		t.Fatalf("next mutation on the mailbox = %#v, %v; want applied", got, err)
	}
	if got, err := service.Apply(ctx, principal, []byte("live-abandoned-pending-flag")); err != nil || got != liveConflictedOutcome {
		t.Fatalf("replay after resolution = %#v, %v; want conflicted", got, err)
	}
	if calls := session.calls(); calls != 1 {
		t.Fatalf("provider calls = %d, want only the next mutation", calls)
	}
}

// The running Node's claim path resolves an abandoned never-started draft send
// child, including one a sibling claim already moved to executing, and
// restores its draft in the same transaction. The queued mutation behind it
// runs, and the device's replay gets the conflict without sending.
func TestLiveMutationServiceClaimResolvesAbandonedPendingDraftSend(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	clock := newLiveProcessClock(repository)
	ctx := context.Background()
	principal := mutationTestPrincipal(t, account)
	draft := mutationDraft(t, logical, "live-abandoned-draft-send", 1)
	draft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, RawID: "91"}
	draft.SyncState = mail.DraftAppended
	if err := repository.SaveDraft(ctx, account, draft, 0); err != nil {
		t.Fatal(err)
	}
	queued := mutationSetSeenOperation(logical, "live-behind-abandoned-draft-send")
	verifier := &mapVerifier{values: map[string]VerifiedOperation{
		"live-abandoned-draft-send":        {LogicalMailbox: logical, AuthorityEpoch: 1, IdempotencyKey: "live-abandoned-draft-send", Draft: &VerifiedDraft{Action: DraftSend, DraftID: draft.ID, ExpectedRevision: draft.Revision}},
		"live-behind-abandoned-draft-send": {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: queued},
	}}
	blocker := seedLiveReconcilingFlag(t, repository, account, logical, "live-draft-send-blocker", time.Now().UTC())
	events := []string{}
	session := &recordingSession{events: &events, outcome: liveAppliedOutcome}
	service, err := newService(postgresJournal{repository: repository}, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "live-abandoned-draft-owner", time.Now, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(ctx, principal, []byte("live-abandoned-draft-send")); !errors.Is(err, ErrReconciliationRequired) {
		t.Fatalf("queued draft send Apply() = %v; want reconciliation barrier", err)
	}
	childID := deterministicChildOperationID(account, "live-abandoned-draft-send", 0)
	if stored, _ := liveReceiptOutcome(t, repository, account, childID); stored.State != mail.OperationPending {
		t.Fatalf("draft send child = %s; want pending", stored.State)
	}
	if stored, err := repository.ReadDraft(ctx, account, draft.ID); err != nil || stored.SyncState != mail.DraftSendPending || stored.Revision != draft.Revision+1 {
		t.Fatalf("prepared draft = %#v, %v; want send_pending", stored, err)
	}
	result, err := provider.EncodeOperationOutcomeV1(liveAppliedOutcome)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveDurableOperation(ctx, account, blocker.ID, blocker.Digest, mail.OperationApplied, result, "", provider.SentCopyNotApplicable); err != nil {
		t.Fatalf("resolve blocker = %v", err)
	}

	// Inside the window a sibling mutation's claim takes the fresh child as
	// the head (it is the device's to run) and waits. The first claim is the
	// first observation of the child as head.
	for _, advance := range []time.Duration{0, mail.UnstartedHeadWindow - 30*time.Second} {
		clock.Advance(advance)
		if _, err := service.Apply(ctx, principal, []byte("live-behind-abandoned-draft-send")); !errors.Is(err, ErrInProgress) {
			t.Fatalf("queued flag inside the window = %v; want in progress", err)
		}
		if stored, _ := liveReceiptOutcome(t, repository, account, childID); stored.State != mail.OperationExecuting || stored.ProviderStartedAt != nil {
			t.Fatalf("draft send child inside the window = %s started=%v; want claimed, never started", stored.State, stored.ProviderStartedAt != nil)
		}
	}

	clock.Advance(time.Minute)
	if got, err := service.Apply(ctx, principal, []byte("live-behind-abandoned-draft-send")); err != nil || got != liveAppliedOutcome {
		t.Fatalf("queued flag after the window = %#v, %v; want applied", got, err)
	}
	if stored, outcome := liveReceiptOutcome(t, repository, account, childID); stored.State != mail.OperationConflicted || stored.ProviderStartedAt != nil || outcome != liveConflictedOutcome {
		t.Fatalf("abandoned draft send child = %s started=%v %#v; want never-started no-effect conflict", stored.State, stored.ProviderStartedAt != nil, outcome)
	}
	if stored, err := repository.ReadDraft(ctx, account, draft.ID); err != nil || stored.SyncState != mail.DraftAppended || stored.Revision != draft.Revision+2 || stored.DeletedAt != nil {
		t.Fatalf("draft after resolution = %#v, %v; want appended at revision %d", stored, err, draft.Revision+2)
	}
	if got, err := service.Apply(ctx, principal, []byte("live-abandoned-draft-send")); err != nil || got != liveConflictedOutcome {
		t.Fatalf("draft send replay after resolution = %#v, %v; want conflicted", got, err)
	}
	if calls := session.calls(); calls != 1 {
		t.Fatalf("provider calls = %d, want only the queued flag (the draft is never sent)", calls)
	}
	supervisor, err := newSupervisor(repository, account, &scriptedLiveObserver{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(ctx); err != nil {
		t.Fatalf("Recover() after the queue drained = %v", err)
	}
}

// Only time at the head of its mailbox counts against a never-started
// receipt. A flag queued behind a send that is still inside its (15 min)
// reconciliation window could not run, so however old its admission is and
// however often its device replays it, it is never resolved as abandoned; it
// applies once the send resolves.
func TestLiveMutationServiceQueuedFlagBehindReconcilingSendAppliesOnceSendResolves(t *testing.T) {
	repository, pool, account, logical := liveMutationDatabase(t)
	clock := newLiveProcessClock(repository)
	ctx := context.Background()
	principal := mutationTestPrincipal(t, account)
	sendEntry := seedLiveOperationEntry(t, account, logical, "live-reconciling-send-ahead", mutationSubmitOperation("live-reconciling-send-ahead"))
	send := seedLiveReconcilingOperation(t, repository, account, logical, sendEntry, time.Now().UTC())
	flag := mutationSetSeenOperation(logical, "live-flag-behind-reconciling-send")
	verifier := &mapVerifier{values: map[string]VerifiedOperation{
		"live-flag-behind-reconciling-send": {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: flag},
	}}
	events := []string{}
	session := &recordingSession{events: &events, outcome: liveAppliedOutcome}
	service, err := newService(postgresJournal{repository: repository}, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "live-flag-behind-send-owner", time.Now, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	supervisor, err := newSupervisor(repository, account, &scriptedLiveObserver{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(ctx, principal, []byte("live-flag-behind-reconciling-send")); !errors.Is(err, ErrReconciliationRequired) {
		t.Fatalf("flag behind the send = %v; want reconciliation barrier", err)
	}
	flagID := deterministicChildOperationID(account, flag.ID, 0)
	for replay := 0; replay < 3; replay++ {
		// Admission and process time both move well past the head window.
		// Both receipts age together, so the queue order is unchanged.
		ageLiveOperation(t, pool, send.ID, mail.UnstartedHeadWindow+time.Minute)
		ageLiveOperation(t, pool, flagID, mail.UnstartedHeadWindow+time.Minute)
		clock.Advance(mail.UnstartedHeadWindow + time.Minute)
		if _, err := service.Apply(ctx, principal, []byte("live-flag-behind-reconciling-send")); !errors.Is(err, ErrReconciliationRequired) {
			t.Fatalf("replay %d behind the send = %v; want reconciliation barrier", replay, err)
		}
		if err := supervisor.Recover(ctx); !errors.Is(err, ErrRecoveryBlocked) {
			t.Fatalf("Recover() %d behind the send = %v; want the send barrier", replay, err)
		}
		if stored, _ := liveReceiptOutcome(t, repository, account, flagID); stored.State != mail.OperationPending {
			t.Fatalf("flag after replay %d = %s; want pending", replay, stored.State)
		}
	}
	result, err := provider.EncodeOperationOutcomeV1(liveAcceptedSendOutcome)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveDurableOperation(ctx, account, send.ID, send.Digest, mail.OperationApplied, result, "", provider.SentCopyProviderManaged); err != nil {
		t.Fatalf("resolve send = %v", err)
	}
	if got, err := service.Apply(ctx, principal, []byte("live-flag-behind-reconciling-send")); err != nil || got != liveAppliedOutcome {
		t.Fatalf("flag once the send resolved = %#v, %v; want applied", got, err)
	}
	if calls := session.calls(); calls != 1 {
		t.Fatalf("provider calls = %d, want the flag once", calls)
	}
}

// Node downtime is not observation. After a restart, a pending head whose
// admission is far older than the window is not resolved by the first
// recovery pass; it is resolved only once this process has watched it for the
// whole window.
func TestLiveMutationServiceRecoveryNeverCountsDowntimeAgainstPendingHead(t *testing.T) {
	repository, pool, account, logical := liveMutationDatabase(t)
	ctx := context.Background()
	pending := recordLivePendingOperation(t, repository, account, logical, "live-pending-across-downtime")
	ageLiveOperation(t, pool, pending.ID, time.Hour)

	// The Node starts now.
	clock := newLiveProcessClock(repository)
	supervisor, err := newSupervisor(repository, account, &scriptedLiveObserver{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(ctx); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("first Recover() after downtime = %v; want the pending barrier", err)
	}
	if stored, _ := liveReceiptOutcome(t, repository, account, pending.ID); stored.State != mail.OperationPending {
		t.Fatalf("pending head after the first recovery pass = %s; want pending", stored.State)
	}
	clock.Advance(mail.UnstartedHeadWindow - time.Second)
	if err := supervisor.Recover(ctx); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() just inside the observed window = %v; want the pending barrier", err)
	}
	clock.Advance(time.Second)
	if err := supervisor.Recover(ctx); err != nil {
		t.Fatalf("Recover() after the observed window = %v; want the head released", err)
	}
	if stored, outcome := liveReceiptOutcome(t, repository, account, pending.ID); stored.State != mail.OperationConflicted || stored.ProviderStartedAt != nil || outcome != liveConflictedOutcome {
		t.Fatalf("pending head after the observed window = %s started=%v %#v; want never-started no-effect conflict", stored.State, stored.ProviderStartedAt != nil, outcome)
	}
}

// The receipt behind an abandoned head gets its own full window from when it
// becomes the head, never its predecessor's or its own admission age: its
// device can still replay it and have it applied.
func TestLiveMutationServiceRowAfterExpiredHeadGetsItsOwnWindow(t *testing.T) {
	repository, pool, account, logical := liveMutationDatabase(t)
	ctx := context.Background()
	principal := mutationTestPrincipal(t, account)
	first := mutationSetSeenOperation(logical, "live-expired-head-first")
	second := mutationSetSeenOperation(logical, "live-expired-head-second")
	verifier := &mapVerifier{values: map[string]VerifiedOperation{
		"live-expired-head-first":  {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: first},
		"live-expired-head-second": {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: second},
	}}
	blocker := seedLiveReconcilingFlag(t, repository, account, logical, "live-expired-head-blocker", time.Now().UTC())
	events := []string{}
	session := &recordingSession{events: &events, outcome: liveAppliedOutcome}
	service, err := newService(postgresJournal{repository: repository}, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "live-expired-head-owner", time.Now, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	// Both requests are journaled behind the blocker; only the second device
	// comes back.
	for _, canonical := range []string{"live-expired-head-first", "live-expired-head-second"} {
		if _, err := service.Apply(ctx, principal, []byte(canonical)); !errors.Is(err, ErrReconciliationRequired) {
			t.Fatalf("queued Apply(%s) = %v; want reconciliation barrier", canonical, err)
		}
	}
	firstID := deterministicChildOperationID(account, first.ID, 0)
	secondID := deterministicChildOperationID(account, second.ID, 0)
	result, err := provider.EncodeOperationOutcomeV1(liveAppliedOutcome)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveDurableOperation(ctx, account, blocker.ID, blocker.Digest, mail.OperationApplied, result, "", provider.SentCopyNotApplicable); err != nil {
		t.Fatalf("resolve blocker = %v", err)
	}
	ageLiveOperation(t, pool, firstID, time.Hour)
	ageLiveOperation(t, pool, secondID, time.Hour)

	clock := newLiveProcessClock(repository)
	supervisor, err := newSupervisor(repository, account, &scriptedLiveObserver{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(ctx); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() first observing the head = %v; want the pending barrier", err)
	}
	clock.Advance(mail.UnstartedHeadWindow)
	if err := supervisor.Recover(ctx); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() expiring the head = %v; want the next pending head to block", err)
	}
	if stored, outcome := liveReceiptOutcome(t, repository, account, firstID); stored.State != mail.OperationConflicted || outcome != liveConflictedOutcome {
		t.Fatalf("abandoned head = %s %#v; want no-effect conflict", stored.State, outcome)
	}
	if stored, _ := liveReceiptOutcome(t, repository, account, secondID); stored.State != mail.OperationPending {
		t.Fatalf("receipt behind the expired head = %s; want pending with a fresh window", stored.State)
	}
	clock.Advance(mail.UnstartedHeadWindow - time.Second)
	if err := supervisor.Recover(ctx); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() inside the new head's window = %v; want the pending barrier", err)
	}
	if got, err := service.Apply(ctx, principal, []byte("live-expired-head-second")); err != nil || got != liveAppliedOutcome {
		t.Fatalf("replay of the receipt behind the expired head = %#v, %v; want applied", got, err)
	}
	if calls := session.calls(); calls != 1 {
		t.Fatalf("provider calls = %d, want only the replayed receipt", calls)
	}
	if err := supervisor.Recover(ctx); err != nil {
		t.Fatalf("Recover() after the queue drained = %v", err)
	}
}
