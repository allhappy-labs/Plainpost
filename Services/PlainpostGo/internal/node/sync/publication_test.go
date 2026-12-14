package sync

import (
	"context"
	goruntime "runtime"
	"strings"
	stdsync "sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// blockingPublisher holds every Publish until release is closed, like a
// notification relay that does not answer.
type blockingPublisher struct {
	release chan struct{}
	started chan struct{}
	once    stdsync.Once
}

func (publisher *blockingPublisher) Publish(ctx context.Context, _ Delta) error {
	publisher.once.Do(func() { close(publisher.started) })
	select {
	case <-publisher.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pagesThenIdleSession serves its scripted pages, then holds every wait until
// its context ends.
type pagesThenIdleSession struct{ scriptedSession }

func (*pagesThenIdleSession) WaitForChange(ctx context.Context, _ provider.ChangeRequest) (provider.ChangeSignal, error) {
	<-ctx.Done()
	return provider.ChangeSignal{}, ctx.Err()
}

// A committed page is the end of a sync: publishing it (the notification
// relay, Central) is no part of the sync. A publisher that fails, or never
// answers, neither fails the sync nor holds it, and the next page of the
// mailbox goes on.
func TestRuntimeSyncDoesNotFailOrWaitForPublication(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000401")
	logical := testLogical(t, 141)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	for _, test := range []struct {
		name      string
		publisher func(*memoryProjection) Publisher
	}{
		{"failing", func(store *memoryProjection) Publisher { return &recordingPublisher{store: store, failures: 100} }},
		{"unanswered", func(*memoryProjection) Publisher {
			return &blockingPublisher{release: make(chan struct{}), started: make(chan struct{})}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: "before", Revision: 1, BaselineComplete: true}}
			session := &scriptedSession{pages: []provider.SyncPage{
				{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-one", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "4101", "5101", "one")}},
				{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-two", Changes: []provider.ProviderMessageChange{upsert(mailbox, "2", "4102", "5102", "two")}},
			}}
			worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}
			runtime, err := newRuntime(store, []Worker{worker}, test.publisher(store), Options{})
			if err != nil {
				t.Fatal(err)
			}
			for _, cursor := range []string{"after-one", "after-two"} {
				done := make(chan error, 1)
				go func() {
					_, err := runtime.syncOne(context.Background(), worker.Key(), false, nil, false)
					done <- err
				}()
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("syncOne() with a %s publisher = %v, want the page committed", test.name, err)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("syncOne() waited for a %s publisher", test.name)
				}
				if state := store.snapshot(); state.Cursor != cursor || state.FailureCount != 0 {
					t.Fatalf("checkpoint = %q failures=%d, want %q and no failure", state.Cursor, state.FailureCount, cursor)
				}
			}
			pending, err := store.PendingPublications(context.Background(), account, 10)
			if err != nil || len(pending) != 2 {
				t.Fatalf("pending publications = %d (%v), want both pages kept in the outbox", len(pending), err)
			}
		})
	}
}

// The runtime's publication worker publishes each committed page right
// after its commit, retries a failure with backoff, and keeps the revisions
// in order; the mailbox's sync never records a failure for it.
func TestRuntimePublicationWorkerPublishesCommittedPagesInOrder(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000402")
	logical := testLogical(t, 142)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: "before", Revision: 1, BaselineComplete: true}}
	publisher := &recordingPublisher{store: store, failures: 3}
	session := &pagesThenIdleSession{scriptedSession{pages: []provider.SyncPage{
		{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-one", HasMore: true, Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "4201", "5201", "one")}},
		{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-two", Changes: []provider.ProviderMessageChange{upsert(mailbox, "2", "4202", "5202", "two")}},
	}}}
	worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}
	var sleepsMu stdsync.Mutex
	sleeps := 0
	runtime, err := newRuntimeWithHooks(store, []Worker{worker}, publisher, Options{}, runtimeHooks{recovery: &recordingRecovery{}, sleep: func(ctx context.Context, _ time.Duration) error {
		sleepsMu.Lock()
		sleeps++
		sleepsMu.Unlock()
		return ctx.Err()
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runtime.Run(ctx) }()
	waitFor(t, func() bool { return len(publisher.deltas()) == 2 }, "both committed pages to be published")
	if got := publisher.deltas(); got[0].Revision != 2 || got[0].Cursor != "after-one" || got[1].Revision != 3 || got[1].Cursor != "after-two" {
		t.Fatalf("published = %#v, want revisions 2 and 3 in order", got)
	}
	if state := store.snapshot(); state.Cursor != "after-two" || state.FailureCount != 0 || state.NextAttemptAt != nil {
		t.Fatalf("checkpoint = %#v, want both pages synced with no failure recorded", state)
	}
	sleepsMu.Lock()
	retried := sleeps
	sleepsMu.Unlock()
	if retried < 3 {
		t.Fatalf("publication retries = %d, want one backoff per failure", retried)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

// SyncOnce, the one-transaction entry point, still publishes what it
// committed, and reports a publication failure without undoing the page.
func TestRuntimeSyncOncePublishesWhatItCommitted(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000403")
	logical := testLogical(t, 143)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: "before", Revision: 1, BaselineComplete: true}}
	publisher := &recordingPublisher{store: store, failures: 1}
	session := &scriptedSession{pages: []provider.SyncPage{
		{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-one", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "4301", "5301", "one")}},
	}}
	worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}
	runtime, err := newRuntime(store, []Worker{worker}, publisher, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.SyncOnce(context.Background(), worker.Key()); err == nil {
		t.Fatal("SyncOnce() hid the publication failure")
	}
	if state := store.snapshot(); state.Cursor != "after-one" {
		t.Fatalf("checkpoint = %q, want the page committed", state.Cursor)
	}
	if err := runtime.publishPending(context.Background(), account); err != nil {
		t.Fatal(err)
	}
	if got := publisher.deltas(); len(got) != 1 || got[0].Revision != 2 {
		t.Fatalf("published = %#v, want revision 2", got)
	}
	if err := runtime.publishPending(context.Background(), account); err != nil || len(publisher.deltas()) != 1 {
		t.Fatalf("a second drain republished: %v %d", err, len(publisher.deltas()))
	}
}

// A Node that boots unconfigured has no account until a configuration
// arrives. Its publication worker must still be there then: a commit after
// the account is configured gets published.
func TestRuntimePublishesAfterAnUnconfiguredBootIsConfigured(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000404")
	logical := testLogical(t, 144)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: "before", Revision: 1, BaselineComplete: true}}
	publisher := &recordingPublisher{store: store}
	runtime, err := newRuntimeWithHooks(store, nil, publisher, Options{}, runtimeHooks{recovery: &recordingRecovery{}})
	if err != nil {
		t.Fatal(err)
	}
	runtime.bootstrap = func(context.Context) (runtimeBootstrapResult, error) {
		return runtimeBootstrapResult{Unconfigured: true}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runtime.Run(ctx) }()
	waitFor(t, func() bool {
		runtime.mu.Lock()
		defer runtime.mu.Unlock()
		return runtime.running
	}, "the unconfigured runtime to run")

	session := &pagesThenIdleSession{scriptedSession{pages: []provider.SyncPage{
		{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-one", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "4401", "5401", "one")}},
	}}}
	worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}
	if err := runtime.ReconcileWorkers(ctx, []Worker{worker}); err != nil {
		t.Fatalf("ReconcileWorkers() = %v", err)
	}
	waitFor(t, func() bool { return len(publisher.deltas()) == 1 }, "the commit after configuration to be published")
	if got := publisher.deltas(); got[0].Account != account || got[0].Revision != 2 {
		t.Fatalf("published = %#v, want the configured account's revision 2", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

// The publication worker runs only while there is something to publish: once
// the outbox is drained it ends, so an idle account keeps no goroutine for it.
func TestRuntimePublicationWorkerEndsWhenTheOutboxIsDrained(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000405")
	logical := testLogical(t, 145)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: "before", Revision: 1, BaselineComplete: true}}
	publisher := &recordingPublisher{store: store}
	session := &pagesThenIdleSession{scriptedSession{pages: []provider.SyncPage{
		{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-one", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "4501", "5501", "one")}},
	}}}
	worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}
	runtime, err := newRuntimeWithHooks(store, []Worker{worker}, publisher, Options{}, runtimeHooks{recovery: &recordingRecovery{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runtime.Run(ctx) }()
	waitFor(t, func() bool { return len(publisher.deltas()) == 1 }, "the committed page to be published")
	waitFor(t, func() bool {
		runtime.mu.Lock()
		running := runtime.publicationRunning
		runtime.mu.Unlock()
		buffer := make([]byte, 1<<20)
		return !running && !strings.Contains(string(buffer[:goruntime.Stack(buffer, true)]), "sync.(*Runtime).runPublications")
	}, "the publication worker to end with the outbox drained")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}
