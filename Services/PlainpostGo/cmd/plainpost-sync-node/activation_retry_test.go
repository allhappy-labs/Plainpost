package main

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
)

// fastActivationRetry keeps retry tests fast and deterministic: no jitter.
var fastActivationRetry = activationRetryPolicy{initial: 10 * time.Millisecond, max: 40 * time.Millisecond, jitter: func(delay time.Duration) time.Duration { return delay }}

func useActivationRetry(t *testing.T, policy activationRetryPolicy) {
	t.Helper()
	previous := defaultActivationRetry
	defaultActivationRetry = policy
	t.Cleanup(func() { defaultActivationRetry = previous })
}

func TestActivationCoordinatorRetriesFailedAttemptWithoutNewRequest(t *testing.T) {
	coordinator := newActivationCoordinatorWithRetry(fastActivationRetry)
	defer coordinator.Stop(nil)
	coordinator.Schedule()
	awaitActivationWork(t, coordinator)
	if _, started := coordinator.RunNext(context.Background(), func(context.Context) (activatedNodeStart, error) {
		return activatedNodeStart{}, lifecycle.ErrUnavailable
	}); started {
		t.Fatal("failed attempt reported published")
	}
	// No caller schedules again: the coordinator itself must queue the retry.
	awaitActivationWork(t, coordinator)
	if _, started := coordinator.RunNext(context.Background(), func(context.Context) (activatedNodeStart, error) {
		return activatedNodeStart{}, nil
	}); !started {
		t.Fatal("retried attempt did not publish")
	}
	if err := coordinator.EnsurePublished(context.Background()); err != nil {
		t.Fatalf("published coordinator = %v", err)
	}
}

func TestActivationCoordinatorRetryBackoffDoublesToCap(t *testing.T) {
	policy := activationRetryPolicy{initial: 2 * time.Second, max: 5 * time.Second, jitter: func(delay time.Duration) time.Duration { return delay }}
	want := []time.Duration{2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	for failures, delay := range want {
		if got := policy.delay(failures + 1); got != delay {
			t.Fatalf("delay after %d failures = %s, want %s", failures+1, got, delay)
		}
	}
	jittered := activationRetryPolicy{initial: 2 * time.Second, max: 4 * time.Minute}
	for failures := 1; failures < 20; failures++ {
		nominal := min(2*time.Second<<(failures-1), 4*time.Minute)
		if got := jittered.delay(failures); got < nominal/2 || got > nominal {
			t.Fatalf("jittered delay after %d failures = %s, want within [%s, %s]", failures, got, nominal/2, nominal)
		}
	}
}

func TestActivationCoordinatorStopCancelsPendingRetry(t *testing.T) {
	coordinator := newActivationCoordinatorWithRetry(activationRetryPolicy{initial: 30 * time.Millisecond, max: 30 * time.Millisecond, jitter: func(delay time.Duration) time.Duration { return delay }})
	coordinator.Schedule()
	awaitActivationWork(t, coordinator)
	coordinator.RunNext(context.Background(), func(context.Context) (activatedNodeStart, error) {
		return activatedNodeStart{}, lifecycle.ErrUnavailable
	})
	coordinator.Stop(errors.New("node shutdown"))
	coordinator.mu.Lock()
	pending := coordinator.retryTimer
	coordinator.mu.Unlock()
	if pending != nil {
		t.Fatal("Stop left a retry timer pending")
	}
	select {
	case <-coordinator.Work():
		t.Fatal("retry was queued after Stop")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestActivationCoordinatorExplicitRequestPreemptsPendingRetry(t *testing.T) {
	coordinator := newActivationCoordinatorWithRetry(activationRetryPolicy{initial: time.Hour, max: time.Hour, jitter: func(delay time.Duration) time.Duration { return delay }})
	defer coordinator.Stop(nil)
	coordinator.Schedule()
	awaitActivationWork(t, coordinator)
	coordinator.RunNext(context.Background(), func(context.Context) (activatedNodeStart, error) {
		return activatedNodeStart{}, lifecycle.ErrUnavailable
	})
	result := make(chan error, 1)
	go func() { result <- coordinator.EnsurePublished(context.Background()) }()
	awaitActivationWork(t, coordinator)
	if _, started := coordinator.RunNext(context.Background(), func(context.Context) (activatedNodeStart, error) {
		return activatedNodeStart{}, nil
	}); !started {
		t.Fatal("explicit activation did not publish")
	}
	if err := <-result; err != nil {
		t.Fatalf("explicit activation = %v", err)
	}
	coordinator.mu.Lock()
	pending := coordinator.retryTimer
	coordinator.mu.Unlock()
	if pending != nil {
		t.Fatal("explicit attempt left the superseded retry timer pending")
	}
}

func TestActivationCoordinatorDoesNotRetryTerminalFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  func() context.Context
		err  error
	}{
		{name: "erased", ctx: context.Background, err: lifecycle.ErrErased},
		{name: "process stopping", ctx: func() context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		}, err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coordinator := newActivationCoordinatorWithRetry(fastActivationRetry)
			defer coordinator.Stop(nil)
			coordinator.Schedule()
			awaitActivationWork(t, coordinator)
			coordinator.RunNext(tc.ctx(), func(context.Context) (activatedNodeStart, error) {
				return activatedNodeStart{}, tc.err
			})
			select {
			case <-coordinator.Work():
				t.Fatal("terminal failure was retried")
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}

// failOnceGate reports Central unreachable on its first Ready, then succeeds,
// like a restore gate whose Central check recovers after boot.
type failOnceGate struct {
	mu    *sync.Mutex
	calls *int
}

func (gate failOnceGate) Ready(context.Context) error {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	*gate.calls++
	if *gate.calls == 1 {
		return lifecycle.ErrUnavailable
	}
	return nil
}

func (gate failOnceGate) count() int {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return *gate.calls
}

func TestRunNodeRetriesRestoreGateUnavailableAtBootUntilReady(t *testing.T) {
	for _, tc := range []struct {
		name        string
		coordinated bool
	}{
		{name: "coordinated hot boot", coordinated: true},
		{name: "uncoordinated", coordinated: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useActivationRetry(t, fastActivationRetry)
			cfg, pool := preparedStartupNode(t)
			defer pool.Close()
			if tc.coordinated {
				cfg.EnrollmentEndpoint = "https://node.test:8443"
			}
			runtime := &hotActivationRuntime{}
			activation := &hotActivationOwner{alreadyActive: true}
			principal := nodeClientHTTPPrincipal(t)
			gate := failOnceGate{mu: &sync.Mutex{}, calls: new(int)}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- runNodeWithActivationLifecycle(ctx, cfg, func(ctx context.Context, cfg config.Config) (nodeResources, error) {
					resources, err := initializeNode(ctx, cfg)
					if err == nil {
						resources.runtime = runtime
						resources.contentBackfill = nil // Stub runtime only: a real backfill's cancelled query stalls pgxpool.Close past the 2s stop limit.
						resources.attachments = readyAttachmentLifecycle{}
						service := &nodeClientAPIServiceStub{snapshot: clientapi.SnapshotPage{Messages: []clientapi.Message{}, Revision: "90"}}
						resources.clientAPI = newNodeClientAPI(nodeClientAPIDependencies{Reads: service, Controls: service, Mutation: service, ClientAPIReady: runtime.Ready, MutationReady: runtime.Ready})
					}
					return resources, err
				}, serveNodeServer, func(context.Context, nodeResources) restoreReadiness { return gate }, true, activation,
					func(context.Context, nodeResources, config.Config) (preparedClientAuth, error) {
						return hotPreparedClientAuth(principal), nil
					})
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("node stopped with %v", err)
					}
				case <-time.After(2 * time.Second):
					t.Error("retrying node did not stop")
				}
			})
			assertEventuallyProbeStatus(t, cfg.AdminAddress, "/readyz", http.StatusOK)
			if got := gate.count(); got != 2 {
				t.Fatalf("restore gate attempts = %d, want 2", got)
			}
			if got := awaitStartCount(runtime, 1); got != 1 {
				t.Fatalf("runtime starts = %d, want 1", got)
			}
		})
	}
}
