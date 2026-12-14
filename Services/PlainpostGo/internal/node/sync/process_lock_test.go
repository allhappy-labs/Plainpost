package sync

import (
	"context"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
)

// TestRuntimeUsesInjectedProcessLock: a multi-mode process passes the tenant's
// lease as RuntimeDependencies.ProcessLock. The runtime acquires it once,
// instead of the database-wide advisory lock, and its loss stops the runtime
// exactly as the advisory lock's loss does.
func TestRuntimeUsesInjectedProcessLock(t *testing.T) {
	lock := &scriptedProcessLock{inner: &recordingProcessLock{}}
	runtime, err := NewRuntime(RuntimeDependencies{
		Repository:  &postgres.Repository{},
		SecretStore: unusedSecretStore{},
		SessionFactory: ProviderSessionOpener(func(context.Context, provider.SessionConfig, host.SecretStore) (provider.ProviderSession, error) {
			return nil, errors.New("not used")
		}),
		ProcessLock: lock,
	})
	if err != nil {
		t.Fatal(err)
	}
	var installed ProcessLock = runtime.processLock
	if installed != lock {
		t.Fatalf("NewRuntime process lock = %T, want the injected lock", installed)
	}
	// No account is configured; the runtime idles under the lease.
	runtime.bootstrap = func(context.Context) (runtimeBootstrapResult, error) {
		return runtimeBootstrapResult{Unconfigured: true}, nil
	}
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(context.Background()) }()
	deadline := time.Now().Add(5 * time.Second)
	for !lock.inner.isHeld() {
		if time.Now().After(deadline) {
			t.Fatal("runtime never acquired the injected lock")
		}
		time.Sleep(time.Millisecond)
	}
	lockLost := errors.New("test tenant lease lost")
	lock.inner.Lose(lockLost)
	select {
	case err := <-runDone:
		if !errors.Is(err, lockLost) || !errors.Is(err, ErrProcessLockLost) {
			t.Fatalf("Run() after the injected lease was lost = %v, want ErrProcessLockLost wrapping %v", err, lockLost)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runtime did not stop after the injected lease was lost")
	}
	if got := lock.attemptCount(); got != 1 {
		t.Fatalf("Acquire attempts = %d, want 1", got)
	}
}

// Without an injected lock NewRuntime keeps the database-wide advisory lock.
func TestNewRuntimeDefaultsToTheAdvisoryLock(t *testing.T) {
	repository := &postgres.Repository{}
	runtime, err := NewRuntime(RuntimeDependencies{
		Repository:  repository,
		SecretStore: unusedSecretStore{},
		SessionFactory: ProviderSessionOpener(func(context.Context, provider.SessionConfig, host.SecretStore) (provider.ProviderSession, error) {
			return nil, errors.New("not used")
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if lock, ok := runtime.processLock.(postgresRuntimeLock); !ok || lock.repository != repository {
		t.Fatalf("NewRuntime process lock = %#v, want the advisory lock on the repository", runtime.processLock)
	}
}

type notHeldProcessLock struct{ attempts int }

func (lock *notHeldProcessLock) Acquire(context.Context) (ProcessLease, error) {
	lock.attempts++
	return nil, fmt.Errorf("tenure ended: %w", ErrProcessLockNotHeld)
}

// A lock whose tenure has ended cannot be cured by waiting: Run makes one
// attempt, does not sleep, and reports ErrProcessLockUnavailable.
func TestRuntimeProcessLockNotHeldIsTerminal(t *testing.T) {
	runtime, err := newRuntime(&memoryProjection{}, nil, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	lock := &notHeldProcessLock{}
	clock := &fakeLockWaitClock{now: time.Unix(1_800_000_000, 0)}
	runtime.processLock = lock
	runtime.processLockWait = processLockWait{initial: defaultProcessLockWait.initial, max: defaultProcessLockWait.max, budget: defaultProcessLockWait.budget, now: clock.Now, sleep: clock.Sleep}
	err = runtime.Run(context.Background())
	if !errors.Is(err, ErrProcessLockUnavailable) || !errors.Is(err, ErrProcessLockNotHeld) {
		t.Fatalf("Run() with a not-held lock = %v, want ErrProcessLockUnavailable wrapping ErrProcessLockNotHeld", err)
	}
	if lock.attempts != 1 || len(clock.sleeps()) != 0 {
		t.Fatalf("Acquire attempts = %d, sleeps = %v; want one attempt and no wait", lock.attempts, clock.sleeps())
	}
}
