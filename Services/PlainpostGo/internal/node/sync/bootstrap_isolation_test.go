package sync

import (
	"context"
	"errors"
	"github.com/allhappy-labs/plainpost/services/core/host"
	stdsync "sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// memorySecretStore holds secrets by reference. getFailures makes the next
// Gets of a mailbox credential fail as an unreadable store would.
type memorySecretStore struct {
	mu          stdsync.Mutex
	values      map[secrets.SecretRef][]byte
	getFailures map[secrets.SecretRef]int
}

func newMemorySecretStore() *memorySecretStore {
	return &memorySecretStore{values: make(map[secrets.SecretRef][]byte), getFailures: make(map[secrets.SecretRef]int)}
}

func (store *memorySecretStore) Put(_ context.Context, ref secrets.SecretRef, value []byte) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.values[ref] = append([]byte(nil), value...)
	return nil
}

func (store *memorySecretStore) Get(_ context.Context, ref secrets.SecretRef) ([]byte, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.getFailures[ref] > 0 {
		store.getFailures[ref]--
		return nil, errors.New("secret store connection refused")
	}
	value, found := store.values[ref]
	if !found {
		return nil, secrets.ErrNotFound
	}
	return append([]byte(nil), value...), nil
}

func (store *memorySecretStore) Delete(_ context.Context, ref secrets.SecretRef) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	delete(store.values, ref)
	return nil
}

func (*memorySecretStore) Rotate(context.Context, secrets.KeyVersion) error { return nil }

// credentialSessionFactory opens a steady session only when the mailbox's
// credential can be read, classifying failures as provider.Open does.
type credentialSessionFactory struct{}

func (credentialSessionFactory) Open(ctx context.Context, config provider.SessionConfig, store host.SecretStore) (provider.ProviderSession, error) {
	ref, err := host.NewMailboxSecretRef(config.Account, config.Logical, host.SecretKindProviderPassword)
	if err != nil {
		return nil, err
	}
	secret, err := store.Get(ctx, ref)
	if errors.Is(err, secrets.ErrNotFound) || (err == nil && len(secret) == 0) {
		return nil, provider.NewError(provider.TagAuthentication, provider.RetryNever, 0, nil)
	}
	if err != nil {
		return nil, provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil)
	}
	return &signallingSession{synced: make(chan struct{})}, nil
}

func bootstrapIsolationRuntime(t *testing.T, store *memorySecretStore, refs map[identity.LogicalMailboxID]secrets.SecretRef, views []postgres.RuntimeProviderMailboxView, account identity.AccountID, checkpoints runtimeStore) *Runtime {
	t.Helper()
	runtime, err := newRuntimeWithHooks(checkpoints, nil, nil, Options{}, runtimeHooks{
		recovery: &recordingRecovery{},
		sleep:    func(ctx context.Context, _ time.Duration) error { return sleepContext(ctx, time.Millisecond) },
		jitter:   func(_, _ time.Duration) time.Duration { return time.Millisecond },
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.sessionFactory = credentialSessionFactory{}
	runtime.secretStore = store
	loader := &runtimeProviderViewLoaderFixture{views: views}
	runtime.viewLoader = loader.Load
	runtime.bootstrap = productionBootstrap{
		loadAccount: func(context.Context) (identity.AccountID, error) { return account, nil },
		loadViews:   loader.Load,
		secretStore: store,
		runtime:     runtime,
	}.start
	return runtime
}

func genericRuntimeView(account identity.AccountID, logical identity.LogicalMailboxID, providerMailbox, username string) postgres.RuntimeProviderMailboxView {
	view := runtimeProviderView(account, logical, providerMailbox, 1, username)
	view.Session.Provider = provider.ProviderGeneric
	view.Session.Generic = &provider.GenericProfile{
		Authentication: provider.AuthenticationAppPassword,
		IMAP:           provider.Endpoint{Host: "mail.example.invalid", Port: 993, Security: provider.TransportImplicitTLS},
		SMTP:           provider.Endpoint{Host: "smtp.example.invalid", Port: 587, Security: provider.TransportSTARTTLS},
		SentPolicy:     provider.SentDisabled,
	}
	return view
}

// One mail account whose session cannot open must not keep the Node down.
// Here one account's credential was deleted and the other's store read fails
// once: the Node starts, the deleted one is parked as an authentication
// block, the other account opens on retry and syncs, and reads are admitted.
func TestRuntimeStartsBesideAMailAccountWhoseSessionCannotOpen(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000307")
	deleted := testLogical(t, 141)
	healthy := testLogical(t, 142)
	flaky := testLogical(t, 143)
	views := []postgres.RuntimeProviderMailboxView{
		genericRuntimeView(account, deleted, "INBOX-DELETED", "deleted@example.test"),
		genericRuntimeView(account, healthy, "INBOX-HEALTHY", "healthy@example.test"),
		genericRuntimeView(account, flaky, "INBOX-FLAKY", "flaky@example.test"),
	}
	checkpoints := newMultiCheckpointStore(views[0].ProviderMailbox, views[1].ProviderMailbox, views[2].ProviderMailbox)
	store := newMemorySecretStore()
	refs := make(map[identity.LogicalMailboxID]secrets.SecretRef)
	for _, logical := range []identity.LogicalMailboxID{healthy, flaky} {
		ref, err := secrets.NewMailboxSecretRef(account, logical, secrets.SecretKindProviderPassword)
		if err != nil {
			t.Fatal(err)
		}
		refs[logical] = ref
		if err := store.Put(context.Background(), ref, []byte("app-password")); err != nil {
			t.Fatal(err)
		}
	}
	store.getFailures[refs[flaky]] = 2
	runtime := bootstrapIsolationRuntime(t, store, refs, views, account, checkpoints)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		select {
		case err := <-runDone:
			t.Fatalf("Run() = %v; want the Node to start beside an account whose session cannot open", err)
		default:
		}
		healthyState, _ := checkpoints.Load(ctx, account, healthy, "INBOX-HEALTHY")
		flakyState, _ := checkpoints.Load(ctx, account, flaky, "INBOX-FLAKY")
		deletedState, _ := checkpoints.Load(ctx, account, deleted, "INBOX-DELETED")
		if healthyState.BaselineComplete && flakyState.BaselineComplete && deletedState.BlockedErrorTag == provider.TagAuthentication {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("healthy=%+v flaky=%+v deleted=%+v; want two synced and the deleted one blocked", healthyState.BaselineComplete, flakyState.BaselineComplete, deletedState.BlockedErrorTag)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := runtime.ClientAPIReady(ctx); err != nil {
		t.Fatalf("ClientAPIReady() = %v; want reads admitted", err)
	}
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

// A provider view the durable catalog holds in an inconsistent shape (here two
// views of one mail account with different session settings) is left out with
// its account; the other accounts still start.
func TestRuntimeStartsBesideAnInconsistentProviderView(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000308")
	broken := testLogical(t, 144)
	healthy := testLogical(t, 145)
	first := genericRuntimeView(account, broken, "INBOX-BROKEN", "broken@example.test")
	second := genericRuntimeView(account, broken, "SENT-BROKEN", "other-user@example.test")
	good := genericRuntimeView(account, healthy, "INBOX-GOOD", "good@example.test")
	checkpoints := newMultiCheckpointStore(first.ProviderMailbox, second.ProviderMailbox, good.ProviderMailbox)
	store := newMemorySecretStore()
	ref, err := secrets.NewMailboxSecretRef(account, healthy, secrets.SecretKindProviderPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), ref, []byte("app-password")); err != nil {
		t.Fatal(err)
	}
	runtime := bootstrapIsolationRuntime(t, store, nil, []postgres.RuntimeProviderMailboxView{first, second, good}, account, checkpoints)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		select {
		case err := <-runDone:
			t.Fatalf("Run() = %v; want the Node to start beside an inconsistent view", err)
		default:
		}
		state, _ := checkpoints.Load(ctx, account, healthy, "INBOX-GOOD")
		if state.BaselineComplete {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the consistent account did not sync")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := runtime.Ready(ctx); err != nil {
		t.Fatalf("Ready() = %v; want ready without the left-out account", err)
	}
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

var _ = mail.ErrNotFound

// A database restart during bootstrap is retried rather than failing startup.
func TestRuntimeBootstrapRetriesATransientDatabaseFailure(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000309")
	runtime, err := newRuntimeWithHooks(&memoryProjection{}, nil, nil, Options{}, runtimeHooks{
		recovery: &recordingRecovery{},
		sleep:    func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	runtime.bootstrap = func(context.Context) (runtimeBootstrapResult, error) {
		calls++
		if calls < 3 {
			return runtimeBootstrapResult{}, &pgconn.PgError{Code: "57P01"}
		}
		return runtimeBootstrapResult{Account: account}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	waitForRuntimeClientAPIReady(t, runtime)
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if calls != 3 {
		t.Fatalf("bootstrap calls = %d; want two transient failures retried", calls)
	}
}
