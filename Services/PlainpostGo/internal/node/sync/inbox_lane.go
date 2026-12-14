package sync

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	stdsync "sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
)

// INBOX's own IDLE connection.
//
// An account has one provider connection, and IMAP IDLE watches one selected
// folder, so INBOX used to wait its turn behind a sibling folder's IDLE of up
// to the poll deadline (a minute) before it could notice new mail. The lane
// is a second connection of the same provider session that only IDLEs on
// INBOX. It never issues a command: what it sees wakes the INBOX worker,
// whose page still runs on the account's command lane, and ends a sibling's
// IDLE there at once. Anything wrong with the lane (a provider that refuses a
// second connection, no IDLE, a dropped connection) only returns INBOX to the
// shared connection until the lane reopens.
const (
	// inboxLaneRetry is the first wait before reopening a failed lane; it
	// doubles per failure up to inboxLaneRetryCap.
	inboxLaneRetry    = 30 * time.Second
	inboxLaneRetryCap = 30 * time.Minute
	// inboxLaneUnsupportedRetry is how often a lane the session cannot open
	// yet is asked for again, besides after every commit: a session learns
	// whether its server has IDLE at its first login, which after a restart
	// is INBOX's first page. Asking costs no network.
	inboxLaneUnsupportedRetry = 5 * time.Minute
	// inboxLaneCatchUpRecheck bounds how long the lane waits for INBOX to be
	// caught up when no commit signals it (a cleared block).
	inboxLaneCatchUpRecheck = time.Minute
)

// inboxLane is the INBOX worker's view of its lane. The lane goroutine sets
// it; the worker and syncOne read it.
type inboxLane struct {
	mu   stdsync.Mutex
	live bool
	// syncNow is set when the lane saw a change: the next INBOX page ends a
	// sibling's IDLE instead of waiting behind it.
	syncNow bool
}

func (lane *inboxLane) isLive() bool {
	if lane == nil {
		return false
	}
	lane.mu.Lock()
	defer lane.mu.Unlock()
	return lane.live
}

// setLive reports whether the state changed.
func (lane *inboxLane) setLive(live bool) bool {
	lane.mu.Lock()
	defer lane.mu.Unlock()
	changed := lane.live != live
	lane.live = live
	return changed
}

func (lane *inboxLane) markSyncNow() {
	lane.mu.Lock()
	lane.syncNow = true
	lane.mu.Unlock()
}

func (lane *inboxLane) takeSyncNow() bool {
	if lane == nil {
		return false
	}
	lane.mu.Lock()
	defer lane.mu.Unlock()
	now := lane.syncNow
	lane.syncNow = false
	return now
}

func isInboxView(mailbox provider.MailboxRef) bool {
	return strings.EqualFold(mailbox.Provider.ID, "INBOX")
}

// startInboxLane starts the lane goroutine of an INBOX worker whose session
// can open change watchers, and returns the function that stops it and waits
// for its connection to close. It returns nil for any other worker.
func (runtime *Runtime) startInboxLane(ctx context.Context, worker *managedWorker) func() {
	if worker == nil || worker.lane == nil {
		return nil
	}
	laneCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		safego.Restart(laneCtx, safego.InboxLane, func(ctx context.Context) { runtime.runInboxLane(ctx, worker) })
	}()
	return func() {
		cancel()
		<-done
	}
}

func (runtime *Runtime) runInboxLane(ctx context.Context, worker *managedWorker) {
	lane := worker.lane
	defer runtime.setInboxLaneLive(worker, false)
	failures := uint32(0)
	for ctx.Err() == nil {
		// Taken before the checks below, so a commit between a check and its
		// wait still ends the wait.
		committed := runtime.commitSignal()
		state, caughtUp, err := runtime.inboxLaneState(ctx, worker)
		if err != nil || !caughtUp {
			runtime.setInboxLaneLive(worker, false)
			if waitForSignal(ctx, committed, inboxLaneCatchUpRecheck) != nil {
				return
			}
			continue
		}
		mailbox := provider.MailboxRef{Logical: worker.worker.Mailbox.Logical, Provider: state.Provider}
		watcher, err := worker.worker.Owner.OpenChangeWatcher(mailbox)
		if err != nil {
			var providerErr *provider.ProviderError
			if errors.As(err, &providerErr) && providerErr.Tag == provider.TagUnsupported {
				if waitForSignal(ctx, committed, inboxLaneUnsupportedRetry) != nil {
					return
				}
				continue
			}
			failures++
			if sleepContext(ctx, runtime.inboxLaneRetryDelay(failures)) != nil {
				return
			}
			continue
		}
		healthy, err := runtime.watchInbox(ctx, worker, lane, watcher)
		_ = watcher.Close()
		if ctx.Err() != nil {
			return
		}
		runtime.setInboxLaneLive(worker, false)
		if healthy {
			failures = 0
		}
		if err == nil {
			// INBOX is no longer caught up (an epoch reset, a block): the
			// lane waits for it before watching again.
			continue
		}
		failures++
		delay := runtime.inboxLaneRetryDelay(failures)
		if failures == 1 {
			slog.Warn("INBOX's own IDLE connection failed; INBOX shares the account's connection until it reopens", "error_tag", providerErrorTag(err), "retry_in", delay.String())
		}
		if sleepContext(ctx, delay) != nil {
			return
		}
	}
}

// watchInbox IDLEs on INBOX over watcher until the lane fails (err) or INBOX
// is no longer caught up (nil). healthy reports whether a wait completed.
func (runtime *Runtime) watchInbox(ctx context.Context, worker *managedWorker, lane *inboxLane, watcher provider.ChangeWatcher) (healthy bool, err error) {
	for {
		state, caughtUp, err := runtime.inboxLaneState(ctx, worker)
		if err != nil {
			return healthy, err
		}
		if !caughtUp {
			return healthy, nil
		}
		admitted, finish, err := runtime.maintenance.admit(ctx)
		if err != nil {
			// A backup owns the runtime: no provider work until it ends.
			if runtime.maintenance.wait(ctx) != nil {
				return healthy, ctx.Err()
			}
			continue
		}
		runtime.setInboxLaneLive(worker, true)
		mailbox := provider.MailboxRef{Logical: worker.worker.Mailbox.Logical, Provider: state.Provider}
		request := provider.ChangeRequest{Mailbox: mailbox, Cursor: provider.ProviderCursor(state.Cursor), MaximumWait: runtime.options.pollDeadline()}
		// A panic in the IDLE reply fails the lane like a dropped connection:
		// it reopens after its backoff (OPS-2), and finish still runs.
		var signal provider.ChangeSignal
		err = safego.Call(safego.InboxLane, func() error {
			var waitErr error
			signal, waitErr = watcher.WaitForChange(admitted, request)
			return waitErr
		})
		quiesced := admitted.Err() != nil && ctx.Err() == nil && runtime.maintenance.quiescing()
		finish()
		if ctx.Err() != nil {
			return healthy, ctx.Err()
		}
		if quiesced {
			continue
		}
		if err != nil {
			return healthy, err
		}
		if signal.Mailbox != mailbox {
			return healthy, errors.New("provider returned a cross-mailbox change signal")
		}
		healthy = true
		switch signal.Kind {
		case provider.SignalProviderChange:
			// New mail: INBOX's page runs now, ending a sibling's IDLE on the
			// account's connection, or letting an already queued INBOX page
			// through.
			lane.markSyncNow()
			worker.enqueue(false)
			worker.worker.Owner.PreemptWaitForQueued()
		default:
			// The poll deadline: INBOX reconciles as after a shared wait. Its
			// page takes its turn on the account's connection; the lane goes
			// on watching meanwhile.
			worker.enqueue(true)
		}
	}
}

// inboxLaneState loads INBOX's durable checkpoint and reports whether INBOX
// is caught up: its first sync done, with a cursor, and not blocked.
func (runtime *Runtime) inboxLaneState(ctx context.Context, worker *managedWorker) (mail.MailboxCheckpoint, bool, error) {
	state, err := runtime.store.Load(ctx, worker.worker.Account, worker.worker.Mailbox.Logical, worker.worker.Mailbox.Provider.ID)
	if err != nil {
		return mail.MailboxCheckpoint{}, false, err
	}
	caughtUp := state.BaselineComplete && state.Cursor != "" && state.BlockedErrorTag == "" && state.Provider.Validate() == nil
	return state, caughtUp, nil
}

// commitSignal is closed by the runtime's next commit.
func (runtime *Runtime) commitSignal() <-chan struct{} {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.baselineChanged == nil {
		runtime.baselineChanged = make(chan struct{})
	}
	return runtime.baselineChanged
}

// waitForSignal waits for changed, or at most limit.
func waitForSignal(ctx context.Context, changed <-chan struct{}, limit time.Duration) error {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-changed:
	case <-timer.C:
	}
	return nil
}

// setInboxLaneLive switches the INBOX worker between its own connection and
// the shared one. A switch wakes the worker: its next page catches up on
// anything the switch could have missed, and its next wait is the new kind.
func (runtime *Runtime) setInboxLaneLive(worker *managedWorker, live bool) {
	if worker.lane.setLive(live) {
		worker.enqueue(false)
	}
}

func (runtime *Runtime) inboxLaneRetryDelay(failures uint32) time.Duration {
	delay := inboxLaneRetry
	if runtime.hooks.inboxLaneRetry > 0 {
		delay = runtime.hooks.inboxLaneRetry
	}
	limit := delay * (inboxLaneRetryCap / inboxLaneRetry)
	for attempt := uint32(1); attempt < failures && delay < limit; attempt++ {
		delay *= 2
	}
	if delay > limit {
		delay = limit
	}
	return delay
}

// waitOnInboxLane is the caught-up INBOX worker's wait while its own
// connection watches: no wait on the account's connection, only the lane's
// (or anyone's) request for a page.
func (runtime *Runtime) waitOnInboxLane(ctx context.Context, worker *managedWorker) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-worker.triggers:
		worker.enqueue(false)
		return errWorkerTriggered
	}
}

func providerErrorTag(err error) string {
	var providerErr *provider.ProviderError
	if errors.As(err, &providerErr) {
		return string(providerErr.Tag)
	}
	return "other"
}
