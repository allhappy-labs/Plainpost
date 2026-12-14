package sync

import (
	"context"
	"errors"
	"log/slog"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// requestPublication wakes the publication worker after a commit, starting
// it if none runs. It never blocks: a request already waiting covers this
// commit too.
func (runtime *Runtime) requestPublication() {
	if runtime == nil || runtime.publisher == nil || runtime.publicationWake == nil {
		return
	}
	select {
	case runtime.publicationWake <- struct{}{}:
	default:
	}
	runtime.startPublications(true, false)
}

// startPublications starts the publication worker when wanted, Run allows
// it and none runs. pending starts it with a drain without taking a wake, as
// after a startup replay that failed.
func (runtime *Runtime) startPublications(wanted, pending bool) {
	if !wanted {
		return
	}
	runtime.mu.Lock()
	ctx := runtime.runCtx
	if !runtime.publicationsLive || runtime.publicationRunning || runtime.stopping || ctx == nil || ctx.Err() != nil {
		runtime.mu.Unlock()
		return
	}
	runtime.publicationRunning = true
	runtime.background.Add(1)
	runtime.mu.Unlock()
	go func() {
		defer runtime.background.Done()
		runtime.runPublications(ctx, pending)
	}()
}

// publicationsIdle ends the worker when no wake waits, reporting false when
// one raced in (the worker then takes it). A request after this starts a new
// worker.
func (runtime *Runtime) publicationsIdle() bool {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if len(runtime.publicationWake) > 0 {
		return false
	}
	runtime.publicationRunning = false
	return true
}

// publishAdmitted drains the account's committed outbox under the maintenance
// gate: an exclusive backup stops it like any other database writer, and its
// cancellation is reported as ErrRuntimeQuiesced.
func (runtime *Runtime) publishAdmitted(ctx context.Context, account identity.AccountID) (result error) {
	if runtime == nil || runtime.publisher == nil {
		return nil
	}
	if runtime.maintenance == nil {
		return errors.New("sync runtime maintenance gate is unavailable")
	}
	admitted, finish, err := runtime.maintenance.admit(ctx)
	if err != nil {
		return err
	}
	defer finish()
	err = runtime.publishPending(admitted, account)
	if err != nil && admitted.Err() != nil && ctx.Err() == nil && runtime.maintenance.quiescing() {
		return ErrRuntimeQuiesced
	}
	return err
}

// runPublications is the account's publication worker. A commit starts or
// wakes it; it publishes every pending revision oldest first, retries a
// failure with capped backoff while the mailboxes go on syncing, and ends
// when nothing waits. The outbox is durable, so a revision is never lost to
// a failure or a restart, and one worker per runtime at a time keeps the
// revisions in order. pending starts it with a drain, as after a startup
// replay that failed.
//
// The account is read on every drain, not once: a Node that boots
// unconfigured gets its account later (ReconcileWorkers), and until then
// there is nothing to publish.
func (runtime *Runtime) runPublications(ctx context.Context, pending bool) {
	ended := false
	defer func() {
		// An idle end already gave the worker up (publicationsIdle); a
		// worker started since must not be marked stopped.
		if !ended {
			runtime.mu.Lock()
			runtime.publicationRunning = false
			runtime.mu.Unlock()
		}
	}()
	failures := uint32(0)
	for {
		if !pending {
			select {
			case <-ctx.Done():
				return
			case <-runtime.publicationWake:
			default:
				if runtime.publicationsIdle() {
					ended = true
					return
				}
				continue
			}
		}
		pending = false
		runtime.mu.Lock()
		account := runtime.account
		runtime.mu.Unlock()
		if account.IsZero() {
			failures = 0
			continue
		}
		err := runtime.publishAdmitted(ctx, account)
		switch {
		case err == nil:
			if failures > 0 {
				slog.Info("sync node published its committed projections again", "failed_attempts", failures)
			}
			failures = 0
			continue
		case ctx.Err() != nil:
			return
		case errors.Is(err, ErrRuntimeQuiesced):
			if runtime.maintenance.wait(ctx) != nil {
				return
			}
			pending = true
			continue
		}
		if failures != ^uint32(0) {
			failures++
		}
		delay := runtime.backoffDelay(failures, 0)
		// A long outage logs its first failure and then every tenth, not one
		// line per retry.
		if failures == 1 || failures%10 == 0 {
			slog.Warn("sync node could not publish committed projections; retrying", "error", err, "attempt", failures, "retry_in", delay.String())
		}
		if runtime.hooks.sleep(ctx, delay) != nil {
			return
		}
		pending = true
	}
}
