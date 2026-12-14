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

// gatedStore is a store with first-sync page slots, recording when each was
// taken and given back relative to the page's fetch and commit.
type gatedStore struct {
	*memoryProjection
	mu     stdsync.Mutex
	slots  chan struct{}
	events []string
}

func (store *gatedStore) record(event string) {
	store.mu.Lock()
	store.events = append(store.events, event)
	store.mu.Unlock()
}

func (store *gatedStore) AcquireFirstSyncPage(ctx context.Context) (func(), error) {
	select {
	case store.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	store.record("acquire")
	return func() { store.record("release"); <-store.slots }, nil
}

func (store *gatedStore) Commit(ctx context.Context, account identity.AccountID, expected, next mail.MailboxCheckpoint, changes []provider.ProviderMessageChange, scope providerIdentityScope) (mail.CommittedProjection, error) {
	store.record("commit")
	return store.memoryProjection.Commit(ctx, account, expected, next, changes, scope)
}

func (store *gatedStore) recorded() []string {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]string(nil), store.events...)
}

// recordingFetchSession records each page's fetch in its store's events.
type recordingFetchSession struct {
	scriptedSession
	store *gatedStore
}

func (session *recordingFetchSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	session.store.record("fetch " + string(request.Mode))
	return session.scriptedSession.Synchronize(ctx, request)
}

// A first-sync page takes its slot before it is fetched and gives it back
// after its commit, so a first sync waiting for a slot holds no page; a
// caught-up mailbox's page (new mail) takes none.
func TestFirstSyncPageTakesItsSlotBeforeItsFetch(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000305")
	logical := testLogical(t, 35)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &gatedStore{memoryProjection: &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical}}, slots: make(chan struct{}, 1)}
	session := &recordingFetchSession{store: store, scriptedSession: scriptedSession{pages: []provider.SyncPage{
		{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "baseline", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "1001", "2001", "first")}},
		{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "new-mail", Changes: []provider.ProviderMessageChange{upsert(mailbox, "2", "1002", "2002", "second")}},
	}}}
	worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}
	runtime, err := newRuntimeWithHooks(store, []Worker{worker}, nil, Options{}, runtimeHooks{})
	if err != nil {
		t.Fatal(err)
	}

	// While every slot is taken, the first-sync page waits without fetching.
	store.slots <- struct{}{}
	done := make(chan error, 1)
	go func() {
		_, err := runtime.syncOne(context.Background(), worker.Key(), false, nil, false)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if events := store.recorded(); len(events) != 0 {
		t.Fatalf("first-sync page with no free slot did %v, want nothing yet", events)
	}
	<-store.slots
	if err := <-done; err != nil {
		t.Fatalf("first-sync page = %v", err)
	}
	if events := store.recorded(); len(events) != 4 || events[0] != "acquire" || events[1] != "fetch baseline" || events[2] != "commit" || events[3] != "release" {
		t.Fatalf("first-sync page events = %v, want acquire, fetch, commit, release", events)
	}

	// The mailbox is caught up: its next page takes no slot, even when none
	// is free.
	store.slots <- struct{}{}
	defer func() { <-store.slots }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := runtime.syncOne(ctx, worker.Key(), false, nil, false); err != nil {
		t.Fatalf("new-mail page with every slot taken = %v", err)
	}
	if events := store.recorded()[4:]; len(events) != 2 || events[0] != "fetch incremental" || events[1] != "commit" {
		t.Fatalf("new-mail page events = %v, want fetch and commit without a slot", events)
	}
}
