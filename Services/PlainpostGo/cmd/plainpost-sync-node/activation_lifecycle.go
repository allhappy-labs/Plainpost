package main

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
)

// activationRetryPolicy is the capped exponential backoff, with jitter,
// between automatic activation attempts after a failed one.
type activationRetryPolicy struct {
	initial, max time.Duration
	// jitter maps the nominal delay to the one used; nil spreads it over
	// [nominal/2, nominal] so restarted Nodes do not retry in lockstep.
	jitter func(time.Duration) time.Duration
}

// defaultActivationRetry retries after about 2 s, 4 s, 8 s, ... and then every
// 2-4 minutes. Tests shorten it.
var defaultActivationRetry = activationRetryPolicy{initial: 2 * time.Second, max: 4 * time.Minute}

// delay returns the wait before the next attempt after failures consecutive
// failed attempts (failures >= 1).
func (policy activationRetryPolicy) delay(failures int) time.Duration {
	nominal := policy.initial
	for i := 1; i < failures && nominal < policy.max; i++ {
		nominal *= 2
	}
	if policy.max > 0 && nominal > policy.max {
		nominal = policy.max
	}
	if nominal <= 0 {
		return 0
	}
	if policy.jitter != nil {
		return policy.jitter(nominal)
	}
	return nominal/2 + rand.N(nominal/2+1)
}

type activationInitialization struct {
	done chan struct{}
	err  error
}

type activationCoordinator struct {
	mu        sync.Mutex
	kick      chan struct{}
	flight    *activationInitialization
	published bool
	stopped   bool
	stopErr   error

	retry      activationRetryPolicy
	failures   int
	retryTimer *time.Timer
}

func newActivationCoordinator() *activationCoordinator {
	return newActivationCoordinatorWithRetry(defaultActivationRetry)
}

func newActivationCoordinatorWithRetry(retry activationRetryPolicy) *activationCoordinator {
	return &activationCoordinator{kick: make(chan struct{}, 1), retry: retry}
}

func (coordinator *activationCoordinator) Schedule() {
	if coordinator == nil {
		return
	}
	coordinator.mu.Lock()
	coordinator.scheduleLocked()
	coordinator.mu.Unlock()
}

func (coordinator *activationCoordinator) EnsurePublished(waitCtx context.Context) error {
	if coordinator == nil {
		return errors.New("node activation coordinator is unavailable")
	}
	if waitCtx == nil {
		waitCtx = context.Background()
	}
	coordinator.mu.Lock()
	if coordinator.stopped {
		err := coordinator.stopErr
		coordinator.mu.Unlock()
		return err
	}
	if coordinator.published {
		coordinator.mu.Unlock()
		return nil
	}
	coordinator.scheduleLocked()
	flight := coordinator.flight
	coordinator.mu.Unlock()

	select {
	case <-flight.done:
		return flight.err
	case <-waitCtx.Done():
		return waitCtx.Err()
	}
}

func (coordinator *activationCoordinator) Work() <-chan struct{} {
	if coordinator == nil {
		return nil
	}
	return coordinator.kick
}

func (coordinator *activationCoordinator) RunNext(processCtx context.Context, initialize func(context.Context) (activatedNodeStart, error)) (activatedNodeStart, bool) {
	// The process main loop is the sole caller of RunNext and Stop. Keeping
	// those operations serial means a successful result always has exactly one
	// owner for its restore gate and Runtime join handle.
	if coordinator == nil || initialize == nil {
		return activatedNodeStart{}, false
	}
	coordinator.mu.Lock()
	flight := coordinator.flight
	if coordinator.stopped || coordinator.published || flight == nil {
		coordinator.mu.Unlock()
		return activatedNodeStart{}, false
	}
	coordinator.mu.Unlock()

	started, err := initialize(processCtx)

	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if coordinator.flight != flight || coordinator.stopped {
		return activatedNodeStart{}, false
	}
	flight.err = err
	if err == nil {
		coordinator.published = true
		coordinator.failures = 0
	} else {
		coordinator.flight = nil
		coordinator.scheduleRetryLocked(processCtx, err)
	}
	close(flight.done)
	return started, err == nil
}

// scheduleRetryLocked queues another attempt after a failed one, so a
// dependency that is down at boot (Central unreachable, an expired TLS
// certificate) delays readiness instead of leaving the Node unready until a
// manual restart. One attempt runs at a time: the retry only creates the next
// flight, which the main loop runs serially like any other.
//
// Retrying stops when the process is stopping (its context is done), when the
// Node has been erased (lifecycle.ErrErased is final: the gate has already
// destroyed the local state and every later check returns the same), and for
// failures that need a new process, which the main loop exits on anyway.
func (coordinator *activationCoordinator) scheduleRetryLocked(processCtx context.Context, err error) {
	stage := activationFailureStage(err)
	if processCtx == nil || processCtx.Err() != nil {
		return
	}
	if errors.Is(err, lifecycle.ErrErased) || requiresProcessRestart(err) {
		slog.Warn("sync node activation failed; not retrying", "stage", stage, "error", err.Error())
		return
	}
	coordinator.failures++
	delay := coordinator.retry.delay(coordinator.failures)
	slog.Warn("sync node activation failed; retrying", "stage", stage, "error", err.Error(), "attempt", coordinator.failures, "retry_in", delay.String())
	coordinator.stopRetryLocked()
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		coordinator.mu.Lock()
		defer coordinator.mu.Unlock()
		// A newer schedule or Stop superseded this timer.
		if coordinator.retryTimer != timer {
			return
		}
		coordinator.retryTimer = nil
		coordinator.scheduleLocked()
	})
	coordinator.retryTimer = timer
}

func (coordinator *activationCoordinator) stopRetryLocked() {
	if coordinator.retryTimer != nil {
		coordinator.retryTimer.Stop()
		coordinator.retryTimer = nil
	}
}

func (coordinator *activationCoordinator) Stop(err error) {
	if coordinator == nil {
		return
	}
	if err == nil {
		err = context.Canceled
	}
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if coordinator.stopped {
		return
	}
	coordinator.stopped = true
	coordinator.stopErr = err
	coordinator.stopRetryLocked()
	if coordinator.flight != nil && !coordinator.published {
		coordinator.flight.err = err
		close(coordinator.flight.done)
	}
}

func (coordinator *activationCoordinator) scheduleLocked() {
	if coordinator.stopped || coordinator.published || coordinator.flight != nil {
		return
	}
	// An explicit request (or the retry timer itself) runs now; a pending
	// retry would only duplicate it.
	coordinator.stopRetryLocked()
	coordinator.flight = &activationInitialization{done: make(chan struct{})}
	select {
	case coordinator.kick <- struct{}{}:
	default:
	}
}
