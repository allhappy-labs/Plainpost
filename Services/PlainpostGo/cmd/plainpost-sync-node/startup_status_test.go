package main

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
)

type startupTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func newStartupTestClock() *startupTestClock {
	return &startupTestClock{now: time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)}
}

func (clock *startupTestClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *startupTestClock) Advance(delta time.Duration) {
	clock.mu.Lock()
	clock.now = clock.now.Add(delta)
	clock.mu.Unlock()
}

// healthRuntime is a nodeRuntime that also reports RuntimeHealth.
type healthRuntime struct {
	recordingRuntime
	mu       sync.Mutex
	health   nodesync.RuntimeHealth
	readyErr error
}

func (runtime *healthRuntime) Health() nodesync.RuntimeHealth {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	return runtime.health
}

func (runtime *healthRuntime) setHealth(health nodesync.RuntimeHealth) {
	runtime.mu.Lock()
	runtime.health = health
	runtime.mu.Unlock()
}

func (runtime *healthRuntime) Ready(context.Context) error { return runtime.readyErr }

func TestStartupStatusTripsOnlyAfterContinuousFailurePastThreshold(t *testing.T) {
	clock := newStartupTestClock()
	status := newNodeStartupStatus(clock.Now, 10*time.Minute)
	if err := status.Live(context.Background()); err != nil {
		t.Fatalf("fresh status liveness = %v, want healthy", err)
	}
	failure := errors.New("node migration history is unavailable")
	logStartupDiagnostic("initialize", failure)
	status.fail("startup", failure)
	clock.Advance(9 * time.Minute)
	status.fail("startup", errors.New("a later attempt failed too"))
	if err := status.Live(context.Background()); err != nil {
		t.Fatalf("liveness before threshold = %v, want healthy", err)
	}
	clock.Advance(time.Minute)
	err := status.Live(context.Background())
	if !errors.Is(err, errNodeStartupStalled) || !requiresProcessRestart(err) {
		t.Fatalf("liveness past threshold = %v, want a restart-class stall", err)
	}
	if snapshot := status.snapshot(); snapshot.Stage != "startup" || snapshot.Class != startupErrorOther {
		t.Fatalf("snapshot = %+v, want the latest failure's stage and class", snapshot)
	}
	status.clear()
	if err := status.Live(context.Background()); err != nil {
		t.Fatalf("liveness after recovery = %v, want healthy", err)
	}
}

func TestStartupStatusNamesTheStageThatLoggedTheFailure(t *testing.T) {
	status := newNodeStartupStatus(nil, time.Minute)
	failure := errors.New("restore gate failed")
	logStartupDiagnostic("restore-gate-ready", failure)
	status.fail("activation", failure)
	if snapshot := status.snapshot(); !snapshot.Failed || snapshot.Stage != "restore-gate-ready" {
		t.Fatalf("snapshot = %+v, want the logged stage", snapshot)
	}
	status.fail("activation", errors.New("never logged"))
	if snapshot := status.snapshot(); snapshot.Stage != "activation" {
		t.Fatalf("snapshot = %+v, want the fallback stage", snapshot)
	}
}

func TestStartupStatusDoesNotTripForStatesARestartCannotRepair(t *testing.T) {
	for name, err := range map[string]error{
		"erased":   lifecycle.ErrErased,
		"canceled": context.Canceled,
	} {
		t.Run(name, func(t *testing.T) {
			clock := newStartupTestClock()
			status := newNodeStartupStatus(clock.Now, time.Minute)
			status.fail("initialize", err)
			clock.Advance(time.Hour)
			if live := status.Live(context.Background()); live != nil {
				t.Fatalf("liveness = %v, want healthy", live)
			}
		})
	}
}

func TestStartupStatusJudgesRuntimeHealth(t *testing.T) {
	for _, test := range []struct {
		name   string
		health nodesync.RuntimeHealth
		trips  bool
	}{
		{name: "not started", health: nodesync.RuntimeHealth{}},
		{name: "slow first sync", health: nodesync.RuntimeHealth{Started: true, Running: true}},
		{name: "recovery blocked", health: nodesync.RuntimeHealth{Started: true, RecoveryBlocked: true}},
		{name: "unconfigured", health: nodesync.RuntimeHealth{Started: true, Unconfigured: true}},
		{name: "stuck before running", health: nodesync.RuntimeHealth{Started: true}, trips: true},
		{name: "run returned", health: nodesync.RuntimeHealth{Started: true, Fatal: errors.New("replay failed")}, trips: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := newStartupTestClock()
			status := newNodeStartupStatus(clock.Now, time.Minute)
			runtime := &healthRuntime{}
			runtime.setHealth(test.health)
			status.observeRuntime(runtime)
			_ = status.snapshot()
			clock.Advance(2 * time.Minute)
			err := status.Live(context.Background())
			if test.trips != (err != nil) {
				t.Fatalf("liveness = %v, want trips=%t", err, test.trips)
			}
			if test.trips {
				runtime.setHealth(nodesync.RuntimeHealth{Started: true, Running: true})
				if err := status.Live(context.Background()); err != nil {
					t.Fatalf("liveness after the runtime ran = %v, want healthy", err)
				}
			}
		})
	}
}

func TestStartupReadinessSetFeedsStartupStatus(t *testing.T) {
	status := newNodeStartupStatus(nil, time.Minute)
	startup := newStartupReadiness()
	startup.status = status
	startup.Set(unavailableCheck{"node activation is pending"})
	if status.snapshot().Failed {
		t.Fatal("pending activation was recorded as a startup failure")
	}
	startup.Set(startupFailure{err: errors.New("runtime stopped")})
	if snapshot := status.snapshot(); !snapshot.Failed || snapshot.Stage != "startup" {
		t.Fatalf("snapshot = %+v, want a recorded startup failure", snapshot)
	}
	startup.Set(readinessFunc(func(context.Context) error { return nil }))
	if status.snapshot().Failed {
		t.Fatal("published readiness did not clear the startup failure")
	}
}

// setStartupLivenessForTest shortens the liveness threshold and watchdog.
func setStartupLivenessForTest(t *testing.T, threshold, interval time.Duration) {
	t.Helper()
	previousThreshold, previousInterval := startupLivenessThreshold, startupLivenessCheckInterval
	startupLivenessThreshold, startupLivenessCheckInterval = threshold, interval
	t.Cleanup(func() {
		startupLivenessThreshold, startupLivenessCheckInterval = previousThreshold, previousInterval
	})
}

func TestRunNodeExitsForRestartWhenStartupFailurePersists(t *testing.T) {
	setStartupLivenessForTest(t, 50*time.Millisecond, 5*time.Millisecond)
	cfg := config.Config{ClientAddress: startupAddress(t), AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	failure := errors.New("node migration history is unavailable")
	err := runNodeWithRestoreGate(ctx, cfg, func(context.Context, config.Config) (nodeResources, error) {
		return nodeResources{}, failure
	}, serveNodeServer, func(context.Context, nodeResources) restoreReadiness { return alwaysReady{} })
	if !errors.Is(err, errNodeStartupStalled) {
		t.Fatalf("runNode = %v, want a stalled-startup restart", err)
	}
	if ctx.Err() != nil {
		t.Fatal("runNode returned only because the test context ended")
	}
}

func TestRunNodeSlowFirstSyncNeverTripsLiveness(t *testing.T) {
	setStartupLivenessForTest(t, 20*time.Millisecond, 5*time.Millisecond)
	cfg := config.Config{ClientAddress: startupAddress(t), AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime := &healthRuntime{readyErr: errors.New("baseline is incomplete")}
	runtime.setHealth(nodesync.RuntimeHealth{Started: true, Running: true})
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithRestoreGate(ctx, cfg, func(context.Context, config.Config) (nodeResources, error) {
			return nodeResources{runtime: runtime}, nil
		}, serveNodeServer, func(context.Context, nodeResources) restoreReadiness { return alwaysReady{} })
	}()
	select {
	case err := <-done:
		t.Fatalf("runNode returned %v during a slow but healthy first sync", err)
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runNode shutdown = %v", err)
	}
}

func TestRunNodeHealthFailsOnBothListenersWhenStartupFailurePersists(t *testing.T) {
	setStartupLivenessForTest(t, 50*time.Millisecond, time.Hour)
	cfg := config.Config{ClientAddress: startupAddress(t), AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithRestoreGate(ctx, cfg, func(context.Context, config.Config) (nodeResources, error) {
			return nodeResources{}, errors.New("node migration history is unavailable")
		}, serveNodeServer, func(context.Context, nodeResources) restoreReadiness { return alwaysReady{} })
	}()
	assertEventuallyProbeStatus(t, cfg.ClientAddress, "/healthz", http.StatusServiceUnavailable)
	assertEventuallyProbeStatus(t, cfg.AdminAddress, "/healthz", http.StatusServiceUnavailable)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runNode shutdown = %v", err)
	}
}
