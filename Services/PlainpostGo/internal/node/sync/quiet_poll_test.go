package sync

import (
	"context"
	stdsync "sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// countingStore counts checkpoint loads and commits, and accepts a commit
// with no change (as PostgreSQL does) by moving the checkpoint alone.
type countingStore struct {
	*memoryProjection
	mu      stdsync.Mutex
	loads   int
	commits int
}

func (store *countingStore) Load(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, providerID string) (mail.MailboxCheckpoint, error) {
	store.mu.Lock()
	store.loads++
	store.mu.Unlock()
	return store.memoryProjection.Load(ctx, account, logical, providerID)
}

func (store *countingStore) Commit(ctx context.Context, account identity.AccountID, expected, next mail.MailboxCheckpoint, changes []provider.ProviderMessageChange, scope providerIdentityScope) (mail.CommittedProjection, error) {
	store.mu.Lock()
	store.commits++
	store.mu.Unlock()
	if len(changes) != 0 {
		return store.memoryProjection.Commit(ctx, account, expected, next, changes, scope)
	}
	store.memoryProjection.mu.Lock()
	defer store.memoryProjection.mu.Unlock()
	now := time.Now().UTC()
	store.memoryProjection.state.Cursor, store.memoryProjection.state.Revision, store.memoryProjection.state.LastSuccessAt = next.Cursor, next.Revision, &now
	return mail.CommittedProjection{}, nil
}

func (store *countingStore) counts() (loads, commits int) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.loads, store.commits
}

// A poll whose page changes nothing (the provider returned the cursor it was
// given) commits nothing: the checkpoint stands. Once an hour such a page is
// committed anyway, so last_success_at stays meaningful in operations status.
func TestUnchangedPollPageIsNotCommitted(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000301")
	logical := testLogical(t, 31)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}}
	recent := time.Now().UTC().Add(-time.Minute)
	store := &countingStore{memoryProjection: &memoryProjection{state: persistedState{
		Mailbox: mailbox.Provider, Logical: logical, Cursor: "caught-up", Revision: 4,
		ObservedUIDValidity: 17, BaselineComplete: true, LastSuccessAt: &recent, KnownRawIDs: []string{"1", "2"},
	}}}
	quiet := provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "caught-up"}
	session := &scriptedSession{pages: []provider.SyncPage{quiet, quiet}}
	worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}
	runtime, err := newRuntimeWithHooks(store, []Worker{worker}, nil, Options{}, runtimeHooks{})
	if err != nil {
		t.Fatal(err)
	}

	outcome, err := runtime.syncOne(context.Background(), worker.Key(), true, nil, false)
	if err != nil {
		t.Fatalf("quiet poll = %v", err)
	}
	if _, commits := store.counts(); commits != 0 || outcome.state.Revision != 4 || outcome.state.Cursor != "caught-up" || outcome.hasMore {
		t.Fatalf("quiet poll committed %d pages, outcome %#v; want none and the same checkpoint", commits, outcome.state)
	}
	if store.knownLoads != 0 {
		t.Fatalf("quiet poll read the membership %d times; only the provider may ask for it", store.knownLoads)
	}
	requests := session.requests()
	if len(requests) != 1 || requests[0].Mode != provider.SyncReconcile || requests[0].Membership == nil || requests[0].CompareMembership {
		t.Fatalf("poll request = %#v, want a reconcile with a lazy membership loader", requests)
	}

	// An hour after the last commit the same page is committed once.
	stale := time.Now().UTC().Add(-2 * lastSuccessRefresh)
	store.memoryProjection.mu.Lock()
	store.memoryProjection.state.LastSuccessAt = &stale
	store.memoryProjection.mu.Unlock()
	outcome, err = runtime.syncOne(context.Background(), worker.Key(), true, nil, false)
	if err != nil {
		t.Fatalf("quiet poll after an hour = %v", err)
	}
	if _, commits := store.counts(); commits != 1 || outcome.state.Revision != 5 {
		t.Fatalf("quiet poll after an hour committed %d pages (revision %d), want one", commits, outcome.state.Revision)
	}
}

// A page with a change, or one that clears a failure, is committed as before.
func TestPollPageWithAChangeOrAFailureToClearIsCommitted(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000302")
	logical := testLogical(t, 32)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Sent", Epoch: 1}}
	recent := time.Now().UTC().Add(-time.Minute)
	store := &countingStore{memoryProjection: &memoryProjection{state: persistedState{
		Mailbox: mailbox.Provider, Logical: logical, Cursor: "caught-up", Revision: 4,
		ObservedUIDValidity: 17, BaselineComplete: true, LastSuccessAt: &recent, FailureCount: 2,
	}}}
	session := &scriptedSession{pages: []provider.SyncPage{
		{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "caught-up"},
		{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "moved"},
	}}
	worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}
	runtime, err := newRuntimeWithHooks(store, []Worker{worker}, nil, Options{}, runtimeHooks{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.syncOne(context.Background(), worker.Key(), true, nil, false); err != nil {
		t.Fatalf("poll after a failure = %v", err)
	}
	if _, commits := store.counts(); commits != 1 {
		t.Fatalf("poll after a failure committed %d pages, want one that clears it", commits)
	}
	store.memoryProjection.mu.Lock()
	store.memoryProjection.state.FailureCount = 0
	store.memoryProjection.mu.Unlock()
	if _, err := runtime.syncOne(context.Background(), worker.Key(), true, nil, false); err != nil {
		t.Fatalf("poll with a new cursor = %v", err)
	}
	if _, commits := store.counts(); commits != 2 {
		t.Fatalf("poll with a new cursor committed %d pages in all, want two", commits)
	}
}

// A caught-up mailbox's wait reads no sibling checkpoint once every sibling
// has seen its own first sync complete: it used to read all of them, each
// with a membership sample, every time it went back to wait.
func TestCaughtUpSiblingsAreNotReloadedBeforeEachWait(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000303")
	logical := testLogical(t, 33)
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}}
	base := newMultiCheckpointStore(inbox, archive)
	for _, id := range []string{"INBOX", "Archive"} {
		state := base.states[id]
		state.Cursor, state.Revision, state.BaselineComplete = "caught-up", 1, true
		base.states[id] = state
	}
	store := &loadCountingMultiStore{multiCheckpointStore: base}
	owner := testSessionOwner(t, logical, &scriptedSession{})
	workers := []Worker{{Account: account, Mailbox: inbox, Owner: owner}, {Account: account, Mailbox: archive, Owner: owner}}
	runtime, err := newRuntimeWithHooks(store, workers, nil, Options{}, runtimeHooks{})
	if err != nil {
		t.Fatal(err)
	}
	waiter := runtime.worker(workers[1].Key())
	sibling := runtime.worker(workers[0].Key())

	// The sibling has not synced in this process yet: its checkpoint is read.
	if _, err := runtime.awaitSiblingBaselines(context.Background(), waiter); err != nil {
		t.Fatal(err)
	}
	if loads := store.takeLoads(); loads != 1 {
		t.Fatalf("first wait read %d sibling checkpoints, want 1", loads)
	}
	// Once its page saw the first sync complete, it is not read again.
	sibling.caughtUp.Store(true)
	for range 3 {
		if _, err := runtime.awaitSiblingBaselines(context.Background(), waiter); err != nil {
			t.Fatal(err)
		}
	}
	if loads := store.takeLoads(); loads != 0 {
		t.Fatalf("waits read %d caught-up sibling checkpoints, want none", loads)
	}
	// An epoch reset clears it: the sibling's first sync starts over.
	sibling.caughtUp.Store(false)
	if _, err := runtime.awaitSiblingBaselines(context.Background(), waiter); err != nil {
		t.Fatal(err)
	}
	if loads := store.takeLoads(); loads != 1 {
		t.Fatalf("wait after a sibling's epoch reset read %d checkpoints, want 1", loads)
	}
}

type loadCountingMultiStore struct {
	*multiCheckpointStore
	mu    stdsync.Mutex
	loads int
}

func (store *loadCountingMultiStore) Load(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, providerID string) (mail.MailboxCheckpoint, error) {
	store.mu.Lock()
	store.loads++
	store.mu.Unlock()
	return store.multiCheckpointStore.Load(ctx, account, logical, providerID)
}

func (store *loadCountingMultiStore) takeLoads() int {
	store.mu.Lock()
	defer store.mu.Unlock()
	loads := store.loads
	store.loads = 0
	return loads
}
