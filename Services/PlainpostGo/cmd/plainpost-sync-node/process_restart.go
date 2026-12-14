package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
)

// errNodeDatabaseUnreachable marks a startup that could not reach PostgreSQL
// within its bounded wait.
var errNodeDatabaseUnreachable = errors.New("node database stayed unreachable during startup")

// requiresProcessRestart reports failures that only a new process can repair.
// The Runtime runs once per process, so after it loses (or cannot acquire)
// the PostgreSQL process lock nothing in this process can take the lock again;
// the same holds for an initialization that failed because the database was
// unreachable, or that gave up waiting for the maintenance lock. For these, runNode stops and returns the error so main exits
// non-zero and the container restart policy starts a fresh process. Every
// other startup failure keeps the existing behavior: probes stay up, /readyz
// fails closed, and an operator repairs and restarts.
func requiresProcessRestart(err error) bool {
	return errors.Is(err, nodesync.ErrProcessLockLost) ||
		errors.Is(err, nodesync.ErrProcessLockUnavailable) ||
		errors.Is(err, errNodeDatabaseUnreachable) ||
		errors.Is(err, errMaintenanceLockWaitExpired) ||
		errors.Is(err, errNodeStartupStalled) ||
		errors.Is(err, errKeyProviderExpired) ||
		errors.Is(err, errTenantKeyRotated)
}

// processRestartSignal carries the first restart-requiring failure to the
// runNode main loop. Later reports are dropped; one is enough to stop.
type processRestartSignal chan error

func newProcessRestartSignal() processRestartSignal { return make(processRestartSignal, 1) }

func (signal processRestartSignal) report(err error) {
	if signal == nil || !requiresProcessRestart(err) {
		return
	}
	select {
	case signal <- err:
	default:
	}
}

// nodeDatabaseProbe returns nil when the database accepted a connection and an
// error wrapping nodepostgres.ErrDatabaseUnreachable when no server answered.
// Any other error means the probe could not decide (for example an unreadable
// URL file); startup then proceeds and reports the real failure.
type nodeDatabaseProbe func(context.Context, config.Config) error

const nodeDatabaseProbeTimeout = 5 * time.Second

func probeConfiguredNodeDatabase(ctx context.Context, cfg config.Config) error {
	if cfg.DatabaseURLFile == "" {
		return errors.New("node database configuration is unavailable")
	}
	value, err := os.ReadFile(cfg.DatabaseURLFile)
	if err != nil {
		return errors.New("node database configuration is unavailable")
	}
	rawURL := strings.TrimSpace(string(value))
	wipeBytes(value)
	return nodepostgres.ProbeReachable(ctx, rawURL, nodeDatabaseProbeTimeout)
}

// startupDatabaseWait is a capped exponential backoff with a total budget.
type startupDatabaseWait struct {
	initial, max, budget time.Duration
	now                  func() time.Time
	sleep                func(context.Context, time.Duration) error
}

// defaultStartupDatabaseWait probes, then retries after 1 s, 2 s, 4 s, 8 s and
// every 10 s after that, for at most two minutes (15 probes, each bounded by
// nodeDatabaseProbeTimeout). A PostgreSQL container restart on Unraid is well
// inside that; a longer outage exits and the restart policy starts a new
// process, which waits again. Docker's restart delay stays at its minimum
// here: it resets after any run longer than 10 s, and each run waits about
// 115 s before exiting, so the outage is retried continuously.
var defaultStartupDatabaseWait = startupDatabaseWait{initial: time.Second, max: 10 * time.Second, budget: 2 * time.Minute}

// restartTeardownBound bounds the final resource close after a restart-class
// failure. Tests shorten it.
var restartTeardownBound = 10 * time.Second

// errNodeTeardownTimedOut reports a resource close that did not finish within
// restartTeardownBound.
var errNodeTeardownTimedOut = errors.New("node resource teardown timed out before a restart")

// closeNodeResourcesForRestart runs close but stops waiting after bound. It is
// used only when the process is about to exit for a restart. The Runtime may
// have given up on its shutdown (ErrShutdownTimedOut) with workers still
// holding pool connections, and pool and operations Close wait for those, as
// they may while the database is gone. Waiting would turn the exit into a
// hang; the exit releases whatever is still open.
func closeNodeResourcesForRestart(close func() error, bound time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- close() }()
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		slog.Warn("sync node resource teardown did not finish; exiting for a restart without it", "bound", bound.String())
		return errNodeTeardownTimedOut
	}
}

// initializeNodeAfterDatabase wraps the daemon initializer. It waits for the
// configured database to answer before initializing, and marks an
// initialization failure errNodeDatabaseUnreachable when the database has
// stopped answering again by the time it failed, so both exit for a restart.
func initializeNodeAfterDatabase(initialize nodeInitializer, probe nodeDatabaseProbe, wait startupDatabaseWait) nodeInitializer {
	return func(ctx context.Context, cfg config.Config) (nodeResources, error) {
		if initialize == nil || probe == nil {
			return nodeResources{}, errors.New("node startup dependency is unavailable")
		}
		if err := waitForNodeDatabase(ctx, cfg, probe, wait); err != nil {
			return nodeResources{}, err
		}
		resources, err := initialize(ctx, cfg)
		if err != nil && ctx.Err() == nil {
			if probeErr := probe(ctx, cfg); errors.Is(probeErr, nodepostgres.ErrDatabaseUnreachable) {
				return nodeResources{}, fmt.Errorf("%w: %w", errNodeDatabaseUnreachable, err)
			}
		}
		return resources, err
	}
}

func waitForNodeDatabase(ctx context.Context, cfg config.Config, probe nodeDatabaseProbe, wait startupDatabaseWait) error {
	now, sleep := wait.now, wait.sleep
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = sleepWithContext
	}
	deadline := now().Add(wait.budget)
	delay := wait.initial
	for {
		err := probe(ctx, cfg)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if !errors.Is(err, nodepostgres.ErrDatabaseUnreachable) {
			return nil
		}
		if delay <= 0 || now().Add(delay).After(deadline) {
			return fmt.Errorf("%w: %w", errNodeDatabaseUnreachable, err)
		}
		slog.Warn("sync node database is not reachable yet; retrying", "reason", err.Error(), "retry_in", delay.String())
		if err := sleep(ctx, delay); err != nil {
			return err
		}
		if delay *= 2; wait.max > 0 && delay > wait.max {
			delay = wait.max
		}
	}
}

func sleepWithContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
