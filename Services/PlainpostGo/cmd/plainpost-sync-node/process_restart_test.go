package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// stoppingRuntime is a Runtime fake that returns a chosen error from Run when
// the test says so, and records whether runNode canceled its context.
type stoppingRuntime struct {
	mu       sync.Mutex
	started  chan struct{}
	stop     chan error
	canceled bool
}

func newStoppingRuntime() *stoppingRuntime {
	return &stoppingRuntime{started: make(chan struct{}), stop: make(chan error, 1)}
}

func (runtime *stoppingRuntime) Run(ctx context.Context) error {
	close(runtime.started)
	select {
	case err := <-runtime.stop:
		return err
	case <-ctx.Done():
		runtime.mu.Lock()
		runtime.canceled = true
		runtime.mu.Unlock()
		return ctx.Err()
	}
}

func (runtime *stoppingRuntime) Ready(context.Context) error        { return errors.New("not ready") }
func (runtime *stoppingRuntime) ServingReady(context.Context) error { return errors.New("not ready") }

func (runtime *stoppingRuntime) wasCanceled() bool {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	return runtime.canceled
}

func startRunNodeWithRuntime(t *testing.T, ctx context.Context, runtime nodeRuntime) (config.Config, <-chan error) {
	t.Helper()
	cfg := config.Config{ClientAddress: startupAddress(t), AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t)}
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithRestoreGate(ctx, cfg, func(context.Context, config.Config) (nodeResources, error) {
			return nodeResources{runtime: runtime}, nil
		}, serveNodeServer, func(context.Context, nodeResources) restoreReadiness { return alwaysReady{} })
	}()
	return cfg, done
}

// Losing (or never acquiring) the process lock stops the Runtime for good, and
// nothing in this process can take the lock again. runNode must then shut down
// its listeners and return the failure, which main turns into a non-zero exit
// so the container restart policy starts a new process that re-acquires it.
func TestRunNodeReturnsProcessLockFailuresForARestart(t *testing.T) {
	for _, sentinel := range []error{nodesync.ErrProcessLockLost, nodesync.ErrProcessLockUnavailable} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runtime := newStoppingRuntime()
			cfg, done := startRunNodeWithRuntime(t, ctx, runtime)
			assertProbeStatus(t, cfg.ClientAddress, "/healthz", http.StatusOK)
			select {
			case <-runtime.started:
			case <-time.After(2 * time.Second):
				t.Fatal("runtime did not start")
			}

			cause := errors.New("test advisory lock connection lost")
			runtime.stop <- fmt.Errorf("%w: %w", sentinel, cause)

			select {
			case err := <-done:
				if !errors.Is(err, sentinel) || !errors.Is(err, cause) {
					t.Fatalf("runNode() after the Runtime stopped = %v, want the %v failure", err, sentinel)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("runNode() kept running after the Runtime lost its process lock")
			}
			for _, address := range []string{cfg.ClientAddress, cfg.AdminAddress, cfg.MetricsAddress} {
				if connection, err := net.DialTimeout("tcp", address, 200*time.Millisecond); err == nil {
					_ = connection.Close()
					t.Fatalf("listener %s still accepts connections after runNode returned", address)
				}
			}
		})
	}
}

// blockingOperations is an operations owner whose Close waits for connections
// that a timed-out Runtime shutdown left checked out and never returns them.
type blockingOperations struct {
	entered chan struct{}
	release chan struct{}
}

func (*blockingOperations) Backup(context.Context, identity.AccountID) (clientapi.BackupOperationResult, error) {
	return clientapi.BackupOperationResult{}, errors.New("unavailable")
}

func (*blockingOperations) Erase(context.Context, identity.AccountID) (clientapi.EraseOperationResult, error) {
	return clientapi.EraseOperationResult{}, errors.New("unavailable")
}

func (operations *blockingOperations) Close(context.Context) error {
	close(operations.entered)
	<-operations.release
	return nil
}

// After a lock loss whose Runtime shutdown also timed out, workers may still
// hold pool connections, so closing resources can wait forever. The process is
// exiting for a restart: runNode tries the teardown but stops waiting after
// its bound and returns the failure, instead of hanging with no listeners.
func TestRunNodeBoundsTeardownAfterARestartFailureWithAShutdownTimeout(t *testing.T) {
	previous := restartTeardownBound
	restartTeardownBound = 100 * time.Millisecond
	defer func() { restartTeardownBound = previous }()
	operations := &blockingOperations{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(operations.release)
	runtime := newStoppingRuntime()
	cfg := config.Config{ClientAddress: startupAddress(t), AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t)}
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithRestoreGate(context.Background(), cfg, func(context.Context, config.Config) (nodeResources, error) {
			return nodeResources{runtime: runtime, operations: operations}, nil
		}, serveNodeServer, func(context.Context, nodeResources) restoreReadiness { return alwaysReady{} })
	}()
	select {
	case <-runtime.started:
	case <-time.After(2 * time.Second):
		t.Fatal("runtime did not start")
	}

	lost := fmt.Errorf("%w: %w", nodesync.ErrProcessLockLost, errors.New("test advisory lock connection lost"))
	runtime.stop <- errors.Join(lost, nodesync.ErrShutdownTimedOut)

	select {
	case err := <-done:
		if !errors.Is(err, nodesync.ErrProcessLockLost) || !errors.Is(err, nodesync.ErrShutdownTimedOut) {
			t.Fatalf("runNode() = %v, want the lock loss with ErrShutdownTimedOut", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runNode() hung closing resources after a restart failure whose Runtime shutdown timed out")
	}
	select {
	case <-operations.entered:
	default:
		t.Fatal("runNode() skipped the resource teardown instead of bounding it")
	}
}

// Other Runtime failures keep the existing fail-closed behavior: the process
// stays up with /healthz 200 and /readyz 503 for an operator to inspect.
func TestRunNodeKeepsRunningAfterOtherRuntimeFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime := newStoppingRuntime()
	cfg, done := startRunNodeWithRuntime(t, ctx, runtime)
	assertProbeStatus(t, cfg.ClientAddress, "/healthz", http.StatusOK)
	<-runtime.started
	runtime.stop <- errors.New("test provider bootstrap failed")

	select {
	case err := <-done:
		t.Fatalf("runNode() = %v after a non-lock Runtime failure, want it to keep running", err)
	case <-time.After(300 * time.Millisecond):
	}
	assertProbeStatus(t, cfg.ClientAddress, "/healthz", http.StatusOK)
	assertProbeStatus(t, cfg.ClientAddress, "/readyz", http.StatusServiceUnavailable)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runNode() after cancel = %v", err)
	}
	if runtime.wasCanceled() {
		t.Fatal("the stopped Runtime was canceled a second time")
	}
}

// A database that stays unreachable through the startup wait is also a
// restart: runNode returns instead of idling with a failed readiness.
func TestRunNodeReturnsWhenTheDatabaseStaysUnreachable(t *testing.T) {
	cfg := config.Config{ClientAddress: startupAddress(t), AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t)}
	probe := &scriptedDatabaseProbe{unreachable: 1 << 30}
	clock := &fakeStartupClock{now: time.Unix(1_800_000_000, 0)}
	initialized := false
	initialize := initializeNodeAfterDatabase(func(context.Context, config.Config) (nodeResources, error) {
		initialized = true
		return nodeResources{runtime: &recordingRuntime{}}, nil
	}, probe.probe, startupDatabaseWait{initial: time.Second, max: 10 * time.Second, budget: 2 * time.Minute, now: clock.Now, sleep: clock.Sleep})

	done := make(chan error, 1)
	go func() {
		done <- runNodeWithRestoreGate(context.Background(), cfg, initialize, serveNodeServer, func(context.Context, nodeResources) restoreReadiness { return alwaysReady{} })
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errNodeDatabaseUnreachable) || !errors.Is(err, nodepostgres.ErrDatabaseUnreachable) {
			t.Fatalf("runNode() with an unreachable database = %v, want errNodeDatabaseUnreachable", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("runNode() kept running after the database stayed unreachable")
	}
	if initialized {
		t.Fatal("node initialized before the database was reachable")
	}
}

func TestStartupDatabaseWaitRetriesUntilTheDatabaseAnswers(t *testing.T) {
	probe := &scriptedDatabaseProbe{unreachable: 3}
	clock := &fakeStartupClock{now: time.Unix(1_800_000_000, 0)}
	initializeCalls := 0
	initialize := initializeNodeAfterDatabase(func(context.Context, config.Config) (nodeResources, error) {
		initializeCalls++
		if got := probe.callCount(); got != 4 {
			t.Fatalf("initialize ran after %d probes, want 3 unreachable plus 1 reachable", got)
		}
		return nodeResources{}, nil
	}, probe.probe, startupDatabaseWait{initial: time.Second, max: 10 * time.Second, budget: 2 * time.Minute, now: clock.Now, sleep: clock.Sleep})

	if _, err := initialize(context.Background(), config.Config{}); err != nil {
		t.Fatalf("initialize() = %v", err)
	}
	if initializeCalls != 1 {
		t.Fatalf("initialize calls = %d, want 1", initializeCalls)
	}
	if got, want := clock.sleeps(), []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}; !reflect.DeepEqual(got, want) {
		t.Fatalf("retry delays = %v, want %v", got, want)
	}
}

func TestStartupDatabaseWaitIsBounded(t *testing.T) {
	probe := &scriptedDatabaseProbe{unreachable: 1 << 30}
	clock := &fakeStartupClock{now: time.Unix(1_800_000_000, 0)}
	err := waitForNodeDatabase(context.Background(), config.Config{}, probe.probe, startupDatabaseWait{initial: defaultStartupDatabaseWait.initial, max: defaultStartupDatabaseWait.max, budget: defaultStartupDatabaseWait.budget, now: clock.Now, sleep: clock.Sleep})
	if !errors.Is(err, errNodeDatabaseUnreachable) || !requiresProcessRestart(err) {
		t.Fatalf("waitForNodeDatabase() = %v, want errNodeDatabaseUnreachable", err)
	}
	// 1+2+4+8 s, then ten 10 s waits reach 115 s; one more would pass 120 s.
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	for range 10 {
		want = append(want, 10*time.Second)
	}
	if got := clock.sleeps(); !reflect.DeepEqual(got, want) {
		t.Fatalf("retry delays = %v, want %v", got, want)
	}
	if got := probe.callCount(); got != len(want)+1 {
		t.Fatalf("probes = %d, want %d", got, len(want)+1)
	}
	if elapsed := clock.elapsed(); elapsed > defaultStartupDatabaseWait.budget {
		t.Fatalf("waited %s, beyond the %s budget", elapsed, defaultStartupDatabaseWait.budget)
	}
}

// A probe that cannot decide (unreadable URL file, a server that answered with
// a refusal) must not delay startup: initialization reports the real failure.
func TestStartupDatabaseWaitDoesNotDelayAnAnsweredOrUndecidedProbe(t *testing.T) {
	clock := &fakeStartupClock{now: time.Unix(1_800_000_000, 0)}
	initializeErr := errors.New("test master key is unavailable")
	initialize := initializeNodeAfterDatabase(func(context.Context, config.Config) (nodeResources, error) {
		return nodeResources{}, initializeErr
	}, func(context.Context, config.Config) error {
		return errors.New("node database answered but refused the connection")
	}, startupDatabaseWait{initial: time.Second, max: 10 * time.Second, budget: 2 * time.Minute, now: clock.Now, sleep: clock.Sleep})
	_, err := initialize(context.Background(), config.Config{})
	if !errors.Is(err, initializeErr) || requiresProcessRestart(err) {
		t.Fatalf("initialize() = %v, want the initialization failure without a restart", err)
	}
	if got := clock.sleeps(); len(got) != 0 {
		t.Fatalf("waited %v before initializing", got)
	}
}

// The database can go away between the wait and initialization. When it is
// unreachable again by the time initialization failed, that failure restarts.
func TestStartupInitializationFailureRestartsWhenTheDatabaseIsGoneAgain(t *testing.T) {
	clock := &fakeStartupClock{now: time.Unix(1_800_000_000, 0)}
	probe := &scriptedDatabaseProbe{}
	initializeErr := errors.New("test migration connection failed")
	initialize := initializeNodeAfterDatabase(func(context.Context, config.Config) (nodeResources, error) {
		probe.setUnreachable(1 << 30)
		return nodeResources{}, initializeErr
	}, probe.probe, startupDatabaseWait{initial: time.Second, max: 10 * time.Second, budget: 2 * time.Minute, now: clock.Now, sleep: clock.Sleep})
	_, err := initialize(context.Background(), config.Config{})
	if !errors.Is(err, initializeErr) || !errors.Is(err, errNodeDatabaseUnreachable) || !requiresProcessRestart(err) {
		t.Fatalf("initialize() = %v, want the failure marked errNodeDatabaseUnreachable", err)
	}
}

func TestStartupDatabaseWaitStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &fakeStartupClock{now: time.Unix(1_800_000_000, 0), onSleep: func(call int) {
		if call == 2 {
			cancel()
		}
	}}
	probe := &scriptedDatabaseProbe{unreachable: 1 << 30}
	err := waitForNodeDatabase(ctx, config.Config{}, probe.probe, startupDatabaseWait{initial: time.Second, max: 10 * time.Second, budget: 2 * time.Minute, now: clock.Now, sleep: clock.Sleep})
	if !errors.Is(err, context.Canceled) || requiresProcessRestart(err) {
		t.Fatalf("waitForNodeDatabase() canceled = %v, want context.Canceled only", err)
	}
}

type scriptedDatabaseProbe struct {
	mu          sync.Mutex
	unreachable int
	calls       int
}

func (probe *scriptedDatabaseProbe) probe(context.Context, config.Config) error {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	probe.calls++
	if probe.unreachable > 0 {
		probe.unreachable--
		return fmt.Errorf("%w: test connection refused", nodepostgres.ErrDatabaseUnreachable)
	}
	return nil
}

func (probe *scriptedDatabaseProbe) setUnreachable(count int) {
	probe.mu.Lock()
	probe.unreachable = count
	probe.mu.Unlock()
}

func (probe *scriptedDatabaseProbe) callCount() int {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	return probe.calls
}

// fakeStartupClock advances virtual time on every sleep instead of waiting.
type fakeStartupClock struct {
	mu      sync.Mutex
	start   time.Time
	now     time.Time
	delays  []time.Duration
	onSleep func(call int)
}

func (clock *fakeStartupClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	if clock.start.IsZero() {
		clock.start = clock.now
	}
	return clock.now
}

func (clock *fakeStartupClock) Sleep(ctx context.Context, delay time.Duration) error {
	clock.mu.Lock()
	if clock.start.IsZero() {
		clock.start = clock.now
	}
	clock.now = clock.now.Add(delay)
	clock.delays = append(clock.delays, delay)
	call := len(clock.delays)
	onSleep := clock.onSleep
	clock.mu.Unlock()
	if onSleep != nil {
		onSleep(call)
	}
	return ctx.Err()
}

func (clock *fakeStartupClock) sleeps() []time.Duration {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return append([]time.Duration(nil), clock.delays...)
}

func (clock *fakeStartupClock) elapsed() time.Duration {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now.Sub(clock.start)
}
