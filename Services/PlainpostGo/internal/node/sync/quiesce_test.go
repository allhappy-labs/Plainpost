package sync

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestMaintenanceGateRefusesNewProviderWorkAndDrainsActiveWork(t *testing.T) {
	gate := newMaintenanceGate()
	active, finish, err := gate.admit(context.Background())
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	quiesced := make(chan func(), 1)
	go func() {
		release, err := gate.Quiesce(context.Background())
		if err != nil {
			t.Errorf("Quiesce: %v", err)
			return
		}
		quiesced <- release
	}()
	deadline := time.After(time.Second)
	for {
		_, release, err := gate.admit(context.Background())
		if errors.Is(err, ErrRuntimeQuiesced) {
			break
		}
		if err == nil {
			release()
		}
		select {
		case <-deadline:
			t.Fatal("quiesce did not refuse new provider work")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	select {
	case <-active.Done():
	case <-time.After(time.Second):
		t.Fatal("quiesce did not cancel active provider work")
	}
	select {
	case <-quiesced:
		t.Fatal("quiesce returned before active work drained")
	default:
	}
	finish()
	var release func()
	select {
	case release = <-quiesced:
	case <-time.After(time.Second):
		t.Fatal("quiesce did not drain active provider work")
	}
	release()
	if _, done, err := gate.admit(context.Background()); err != nil {
		t.Fatalf("provider work remains refused after release: %v", err)
	} else {
		done()
	}
}

func TestRuntimeExposesQuiesceLease(t *testing.T) {
	runtime := &Runtime{maintenance: newMaintenanceGate()}
	if _, err := runtime.Quiesce(context.Background()); !errors.Is(err, ErrRuntimeQuiesced) {
		t.Fatalf("pre-ready Quiesce = %v, want ErrRuntimeQuiesced", err)
	}
}

func TestMaintenanceGateRejectsConcurrentCanceledQuiesceWithoutWaiting(t *testing.T) {
	gate := newMaintenanceGate()
	release, err := gate.Quiesce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { _, err := gate.Quiesce(ctx); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrRuntimeQuiesced) {
			t.Fatalf("concurrent Quiesce = %v, want ErrRuntimeQuiesced", err)
		}
	case <-time.After(time.Second):
		t.Fatal("concurrent Quiesce waited behind active maintenance")
	}
}

func TestRuntimeQuiesceRefusesNewSyncBeforeProviderCommand(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000091")
	logical := testLogical(t, 91)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := &scriptedSession{}
	worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}
	runtime, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider}}, []Worker{worker}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.mu.Lock()
	runtime.running, runtime.recovered, runtime.runCtx = true, true, runCtx
	runtime.mu.Unlock()
	release, err := runtime.Quiesce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := runtime.SyncOnce(context.Background(), worker.Key()); !errors.Is(err, ErrRuntimeQuiesced) {
		t.Fatalf("SyncOnce during maintenance = %v, want ErrRuntimeQuiesced", err)
	}
	if got := session.requests(); len(got) != 0 {
		t.Fatalf("provider requests during maintenance = %#v", got)
	}
}

func TestRuntimeQuiesceNormalizesCanceledStorePhases(t *testing.T) {
	for _, phase := range []string{"load", "commit", "ack"} {
		t.Run(phase, func(t *testing.T) {
			account := testAccount(t, "10000000-0000-4000-8000-000000000092")
			logical := testLogical(t, 92)
			mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
			base := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, BaselineComplete: true}}
			store := &quiesceBlockingStore{runtimeStore: base, phase: phase, started: make(chan struct{})}
			session := &scriptedSession{pages: []provider.SyncPage{
				{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: provider.ProviderCursor("after-" + phase + "-one"), Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "9201", "9301", phase)}},
				{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: provider.ProviderCursor("after-" + phase + "-two"), Changes: []provider.ProviderMessageChange{upsert(mailbox, "2", "9202", "9302", phase)}},
			}}
			worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}
			runtime, err := newRuntime(store, []Worker{worker}, &recordingPublisher{store: base}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			runCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runtime.mu.Lock()
			runtime.running, runtime.recovered, runtime.runCtx = true, true, runCtx
			runtime.mu.Unlock()
			result := make(chan error, 1)
			go func() { result <- runtime.SyncOnce(context.Background(), worker.Key()) }()
			select {
			case <-store.started:
			case <-time.After(time.Second):
				t.Fatal("sync did not enter blocked store phase")
			}
			release, err := runtime.Quiesce(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if err := <-result; !errors.Is(err, ErrRuntimeQuiesced) {
				t.Fatalf("SyncOnce during %s cancellation = %v, want ErrRuntimeQuiesced", phase, err)
			}
			if got := base.snapshot(); got.FailureCount != 0 || got.NextAttemptAt != nil || got.BlockedErrorTag != "" {
				t.Fatalf("maintenance cancellation changed retry state: %#v", got)
			}
			runtime.mu.Lock()
			fatal := runtime.fatal
			runtime.mu.Unlock()
			if fatal != nil {
				t.Fatalf("maintenance cancellation became fatal: %v", fatal)
			}
			release()
			store.phase = ""
			if err := runtime.SyncOnce(context.Background(), worker.Key()); err != nil {
				t.Fatalf("SyncOnce after maintenance release = %v", err)
			}
		})
	}
}

func TestRuntimeCallerCancellationRemainsCanceledWithoutMaintenance(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000093")
	logical := testLogical(t, 93)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	base := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, BaselineComplete: true}}
	store := &quiesceBlockingStore{runtimeStore: base, phase: "load", started: make(chan struct{})}
	worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, &scriptedSession{})}
	runtime, err := newRuntime(store, []Worker{worker}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- runtime.SyncOnce(ctx, worker.Key()) }()
	select {
	case <-store.started:
	case <-time.After(time.Second):
		t.Fatal("sync did not enter blocked load")
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) || errors.Is(err, ErrRuntimeQuiesced) {
		t.Fatalf("caller cancellation = %v, want context.Canceled only", err)
	}
}

type quiesceBlockingStore struct {
	runtimeStore
	phase   string
	started chan struct{}
	once    sync.Once
}

func (store *quiesceBlockingStore) block(ctx context.Context, phase string) error {
	if store.phase != phase {
		return nil
	}
	store.once.Do(func() { close(store.started) })
	<-ctx.Done()
	return ctx.Err()
}

func (store *quiesceBlockingStore) Load(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, mailbox string) (mail.MailboxCheckpoint, error) {
	if err := store.block(ctx, "load"); err != nil {
		return mail.MailboxCheckpoint{}, err
	}
	return store.runtimeStore.Load(ctx, account, logical, mailbox)
}

func (store *quiesceBlockingStore) Commit(ctx context.Context, account identity.AccountID, expected, next mail.MailboxCheckpoint, changes []provider.ProviderMessageChange, identities providerIdentityScope) (mail.CommittedProjection, error) {
	if err := store.block(ctx, "commit"); err != nil {
		return mail.CommittedProjection{}, err
	}
	return store.runtimeStore.Commit(ctx, account, expected, next, changes, identities)
}

func (store *quiesceBlockingStore) AcknowledgePublication(ctx context.Context, account identity.AccountID, revision uint64) error {
	if err := store.block(ctx, "ack"); err != nil {
		return err
	}
	return store.runtimeStore.AcknowledgePublication(ctx, account, revision)
}
