package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
)

// errMaintenanceLockWaitExpired marks a daemon startup that gave up waiting
// for the maintenance lock. It is restart-class (see requiresProcessRestart):
// the process exits and the container restart policy starts one that waits
// again, so the Node does not stay down until someone restarts it by hand.
var errMaintenanceLockWaitExpired = errors.New("sync node maintenance lock stayed held for the whole startup wait")

// maintenanceLeaseWait bounds how long daemon startup waits for the
// maintenance lock: it retries every poll for at most budget.
type maintenanceLeaseWait struct {
	poll, budget time.Duration
}

// defaultMaintenanceLeaseWait outlasts an ordinary `operations` command
// (backup, verify) holding the lock. Tests shorten it.
var defaultMaintenanceLeaseWait = maintenanceLeaseWait{poll: 2 * time.Second, budget: 15 * time.Minute}

// maintenanceLeaseWaitReport is how often a still-blocked startup logs again.
const maintenanceLeaseWaitReport = time.Minute

// acquireStartupMaintenanceLease takes the maintenance lock for the daemon.
// While another process (an operations command) holds it, startup waits
// instead of failing; any other lock failure is returned at once.
func acquireStartupMaintenanceLease(ctx context.Context, path string, wait maintenanceLeaseWait) (*lifecycle.MaintenanceLease, error) {
	started := time.Now()
	lastReport := started
	for attempt := 0; ; attempt++ {
		lease, err := lifecycle.AcquireMaintenanceLease(ctx, path)
		if err == nil {
			if attempt > 0 {
				slog.Info("sync node maintenance lock acquired after waiting", "waited", time.Since(started).Round(time.Millisecond).String())
			}
			return lease, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if !errors.Is(err, lifecycle.ErrMaintenanceLocked) {
			return nil, err
		}
		waited := time.Since(started)
		if wait.poll <= 0 || waited+wait.poll > wait.budget {
			slog.Warn("sync node maintenance lock is still held; exiting for a restart", "waited", waited.Round(time.Millisecond).String(), "budget", wait.budget.String())
			return nil, fmt.Errorf("%w: %w", errMaintenanceLockWaitExpired, err)
		}
		if attempt == 0 {
			slog.Info("sync node maintenance lock is held by another process, such as an operations command; waiting", "retry_in", wait.poll.String(), "budget", wait.budget.String())
		} else if time.Since(lastReport) >= maintenanceLeaseWaitReport {
			lastReport = time.Now()
			slog.Warn("sync node maintenance lock is still held; waiting", "waited", waited.Round(time.Second).String(), "budget", wait.budget.String())
		}
		if err := sleepWithContext(ctx, wait.poll); err != nil {
			return nil, err
		}
	}
}
