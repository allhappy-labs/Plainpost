package scheduler

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

const (
	runTimeout    = 60 * time.Second
	recordTimeout = 5 * time.Second
	claimLimit    = 16
	// leaseRenewDivisor sets the heartbeat: while a handler runs, its lease is
	// renewed to a fresh LeaseDuration every LeaseDuration/leaseRenewDivisor, so a
	// claim whose owner died is claimable again within one LeaseDuration (OPS-1)
	// however long the handler's own run limit is.
	leaseRenewDivisor = 3
	// defaultConcurrency is how many jobs run at once: a large scheduled send (minutes
	// under its size-scaled windows) never holds up a 5-second Undo send or a reminder
	// due meanwhile.
	defaultConcurrency = 8
	// shutdownGrace is how long a job already running may go on once the worker stops: a
	// send cut mid-submission would be "may have been sent".
	shutdownGrace = 60 * time.Second
)

// Claim is one leased job. Exhausted means its lease expired after the last
// attempt: the worker fails it without running the handler again.
type Claim struct {
	Job       Job
	Owner     string
	LateBy    time.Duration
	Exhausted bool
	// LeaseUntil is when the claim's lease ends unless renewed.
	LeaseUntil time.Time
}

type Store interface {
	ClaimDueJobs(ctx context.Context, owner string, now time.Time, lease time.Duration, limit int) ([]Claim, error)
	CompleteJob(ctx context.Context, claim Claim, now time.Time) error
	RetryJob(ctx context.Context, claim Claim, next time.Time, reason string) error
	FailJob(ctx context.Context, claim Claim, now time.Time, reason string, observe func(context.Context, Tx) error) error
	// DeferJob hands a claimed job back to run again at next without counting
	// the attempt this claim used (a DeferredError).
	DeferJob(ctx context.Context, claim Claim, next time.Time, reason string) error
	// HoldExhaustedJob hands an Exhausted claim back to be claimed again at
	// next with its attempts unchanged, so the next claim is Exhausted again:
	// the worker retries only the failure, never the handler.
	HoldExhaustedJob(ctx context.Context, claim Claim, next time.Time, reason string) error
	// RenewJobLease extends a still-held lease to until; ErrLeaseLost when the
	// claim no longer holds it.
	RenewJobLease(ctx context.Context, claim Claim, until time.Time) error
	// ReleaseJob hands a claimed job back unrun (Node shutdown): it is due
	// again at once and the attempt this claim used is not counted.
	ReleaseJob(ctx context.Context, claim Claim) error
}

type Worker struct {
	Store    Store
	Registry *Registry
	Owner    string
	Now      func() time.Time
	Log      func(kind, code string)

	// Concurrency bounds the jobs running at once; zero means defaultConcurrency.
	// Jobs run independently: two scheduled sends of one mailbox may start together, and
	// the mailbox's provider lane orders their submissions.
	Concurrency int

	// Wake, when set, replaces the ticker: Run claims once at start and then
	// once per wake (multi mode, where the process's Dispatcher wakes the
	// tenant's worker). Nil keeps Run polling every TickInterval.
	Wake *duework.Signal

	// Active, when set, is asked before every claim (at start, on a wake and
	// on a tick alike): false, or an error, skips that claim, so a paused
	// tenant's due jobs stay pending while its runtime keeps its lease (and
	// a lease takeover or restart claims nothing either). Nil is always
	// active (single mode). The jobs already running are not affected.
	Active func(ctx context.Context) (bool, error)

	// inFlight counts the jobs running and any dispatch that may be claiming
	// more (see InFlight).
	inFlight atomic.Int64

	// Test seams; zero means the package constants.
	runTimeout    time.Duration
	recordTimeout time.Duration
	grace         time.Duration
	lease         time.Duration
}

// RunLimiter is a handler whose runs may need longer than the worker's 60-second default:
// a scheduled send of a large message waits for the mailbox lane and then submits it under
// the provider's size-scaled windows, which a shorter run deadline would cut off (a cut
// submission is reported as possibly sent). The worker holds the job's lease for the whole
// run by renewing it on a heartbeat, never by one lease sized to the run limit: a crash
// must not leave the job claimed for that long.
type RunLimiter interface {
	RunLimit() time.Duration
}

func (w *Worker) runLimit() time.Duration {
	if w.runTimeout > 0 {
		return w.runTimeout
	}
	return runTimeout
}

// runLimitFor is how long one run of handler may take: its own RunLimit when longer than
// the default. The test seam, when set, bounds every handler.
func (w *Worker) runLimitFor(handler Handler) time.Duration {
	limit := w.runLimit()
	if limiter, ok := handler.(RunLimiter); ok && w.runTimeout == 0 && limiter.RunLimit() > limit {
		limit = limiter.RunLimit()
	}
	return limit
}

func (w *Worker) leaseDuration() time.Duration {
	if w.lease > 0 {
		return w.lease
	}
	return LeaseDuration
}

func (w *Worker) recordLimit() time.Duration {
	if w.recordTimeout > 0 {
		return w.recordTimeout
	}
	return recordTimeout
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now().UTC()
	}
	return time.Now().UTC()
}

func (w *Worker) concurrency() int {
	if w.Concurrency > 0 {
		return w.Concurrency
	}
	return defaultConcurrency
}

func (w *Worker) shutdownGrace() time.Duration {
	if w.grace > 0 {
		return w.grace
	}
	return shutdownGrace
}

// Run claims due jobs every TickInterval (or, with Wake set, at start and on each wake)
// until ctx ends, as many as there are free slots, and runs each on its own: a long job
// never delays the next tick's. When ctx ends it claims nothing more and returns once the
// jobs running have ended (each gets shutdownGrace to finish).
func (w *Worker) Run(ctx context.Context) error {
	done, err := w.Start(ctx)
	if err != nil {
		return err
	}
	<-done
	return nil
}

// Start is Run on a duework.Task: between claims no goroutine waits (a tick
// is a runtime timer, a wake a listener on the signal). The channel is closed
// once ctx ended and the jobs running have ended.
func (w *Worker) Start(ctx context.Context) (<-chan struct{}, error) {
	if w == nil || w.Store == nil || w.Registry == nil || w.Owner == "" {
		return nil, errors.New("scheduler worker is not configured")
	}
	slots := make(chan struct{}, w.concurrency())
	running := &sync.WaitGroup{}
	task := duework.NewTask(ctx, func(ctx context.Context) time.Time {
		started := time.Now()
		if err := w.dispatch(ctx, slots, running); err != nil && w.Log != nil && ctx.Err() == nil {
			w.Log("", "run_failed")
		}
		if w.Wake != nil {
			return time.Time{} // the next wake claims again
		}
		return started.Add(TickInterval)
	})
	if w.Wake != nil {
		release := w.Wake.Listen(task.Wake)
		context.AfterFunc(ctx, release)
	}
	task.Start()
	done := make(chan struct{})
	context.AfterFunc(ctx, func() {
		<-task.Done()
		running.Wait()
		close(done)
	})
	return done, nil
}

// dispatch claims up to the free slots' worth of due jobs and starts each.
func (w *Worker) dispatch(ctx context.Context, slots chan struct{}, running *sync.WaitGroup) error {
	w.inFlight.Add(1)
	defer w.inFlight.Add(-1)
	free := cap(slots) - len(slots)
	if free <= 0 || ctx.Err() != nil {
		return nil
	}
	if active, err := w.active(ctx); !active {
		return err
	}
	claims, err := w.Store.ClaimDueJobs(ctx, w.Owner, w.now(), LeaseDuration, min(free, claimLimit))
	if err != nil {
		return err
	}
	for _, claim := range claims {
		slots <- struct{}{}
		running.Add(1)
		w.inFlight.Add(1)
		go func(claim Claim) {
			defer w.inFlight.Add(-1)
			defer running.Done()
			defer func() { <-slots }()
			if err := w.process(ctx, claim); err != nil && w.Log != nil && ctx.Err() == nil {
				w.Log(claim.Job.Kind, "run_failed")
			}
		}(claim)
	}
	return nil
}

// InFlight counts the jobs running, and a dispatch under way, which may yet
// claim some. Once Active answers false, a zero here stays zero: every later
// dispatch claims nothing.
func (w *Worker) InFlight() int64 {
	if w == nil {
		return 0
	}
	return w.inFlight.Load()
}

// active reports whether this worker may claim now.
func (w *Worker) active(ctx context.Context) (bool, error) {
	if w.Active == nil {
		return true, nil
	}
	active, err := w.Active(ctx)
	if err != nil {
		return false, err
	}
	return active, nil
}

// RunOnce claims the due jobs once and runs them one after another (tests, and a caller
// that wants one synchronous pass); Run runs them concurrently.
func (w *Worker) RunOnce(ctx context.Context) error {
	if w == nil || w.Store == nil || w.Registry == nil || w.Owner == "" {
		return errors.New("scheduler worker is not configured")
	}
	if active, err := w.active(ctx); !active {
		return err
	}
	claims, err := w.Store.ClaimDueJobs(ctx, w.Owner, w.now(), LeaseDuration, claimLimit)
	if err != nil {
		return err
	}
	var joined error
	for _, claim := range claims {
		joined = errors.Join(joined, w.process(ctx, claim))
	}
	return joined
}

func (w *Worker) process(ctx context.Context, claim Claim) error {
	handler, ok := w.Registry.Handler(claim.Job.Kind)
	// On shutdown a job that has not run goes back unpenalised: a Node that
	// was down sends late, it does not fail.
	if ctx.Err() != nil && !claim.Exhausted {
		return w.release(ctx, claim)
	}
	// A job of a batch may wait for a free slot, so its lease may be nearly spent by
	// its turn: renew it, or skip it if another worker has it. The lease is never sized
	// to the run limit: the heartbeat below keeps it while the handler runs.
	limit := w.runLimitFor(handler)
	if claim.LeaseUntil.Sub(w.now()) < w.leaseDuration()-w.leaseDuration()/leaseRenewDivisor {
		if err := w.renewLease(ctx, claim); errors.Is(err, ErrLeaseLost) {
			return nil
		} else if err != nil {
			return err
		}
	}
	if claim.Exhausted {
		return w.record(ctx, func(record context.Context) error {
			return w.fail(record, claim, handler, "lease expired after the last attempt")
		})
	}
	if !ok {
		return w.record(ctx, func(record context.Context) error {
			return w.fail(record, claim, nil, "no handler for job kind")
		})
	}
	// The run outlives a stop by shutdownGrace, so a send under way can finish.
	runCtx, cancelRun := context.WithTimeout(context.WithoutCancel(ctx), limit)
	var graceTimer *time.Timer
	var graceMu sync.Mutex
	stopGrace := context.AfterFunc(ctx, func() {
		graceMu.Lock()
		graceTimer = time.AfterFunc(w.shutdownGrace(), cancelRun)
		graceMu.Unlock()
	})
	stopHeartbeat := w.heartbeat(ctx, claim, cancelRun)
	running := &runningJobs[metricKindIndex(claim.Job.Kind)]
	running.Add(1)
	err := runHandler(runCtx, handler, claim.Job, Outcome{LateBy: claim.LateBy})
	running.Add(-1)
	leaseLost := stopHeartbeat()
	stopGrace()
	graceMu.Lock()
	if graceTimer != nil {
		graceTimer.Stop()
	}
	graceMu.Unlock()
	cutOff := runCtx.Err() != nil
	cancelRun()
	if leaseLost {
		// Another owner claimed the job while this run held it (a renewal found the
		// lease gone, for example after a database outage longer than the lease). Its
		// run, fenced by the job's journal, now decides the outcome; every write of
		// this claim would be refused.
		w.log(claim.Job.Kind, "lease_lost")
		countOutcome(claim.Job.Kind, "lease_lost")
		return nil
	}
	if err != nil && ctx.Err() != nil && shutdownCaused(err, cutOff) {
		// The Node is shutting down and the run was cut off, or ended in a way a later
		// run may not: it goes back unpenalised. A permanent failure of the job's own,
		// reached within the grace, is recorded below like any other.
		return w.release(ctx, claim)
	}
	// The recording context starts after the run: a long handler must not
	// leave the store with an expired context and the job running.
	return w.record(ctx, func(record context.Context) error {
		var retry *RetryableError
		var deferred *DeferredError
		counted := func(outcome string, err error) error {
			if err == nil {
				countOutcome(claim.Job.Kind, outcome)
			}
			return err
		}
		switch {
		case err == nil:
			return counted("completed", w.Store.CompleteJob(record, claim, w.now()))
		case errors.Is(err, tenantkeys.ErrUnavailable):
			// The tenant's key provider is unreachable: the job runs late, it
			// does not spend an attempt or fail, however long the outage lasts
			// (spec §7.2). The reason is fixed text, never the cause's.
			return counted("deferred", w.Store.DeferJob(record, claim, w.now().Add(KeyRetryDelay), "key provider unavailable"))
		case PermanentKeyError(err):
			// A destroyed key or a sealed value that does not open never heals:
			// retrying would only fail later. Fixed text again: a key provider's
			// error may name the tenant's key.
			return w.fail(record, claim, handler, "sealed content cannot be opened")
		case errors.As(err, &deferred):
			return counted("deferred", w.Store.DeferJob(record, claim, w.now().Add(deferred.After), boundedReason(err)))
		case errors.As(err, &retry) && claim.Job.Attempts < MaxAttempts:
			return counted("retried", w.Store.RetryJob(record, claim, w.now().Add(Backoff(claim.Job.Attempts)), boundedReason(err)))
		default:
			return w.fail(record, claim, handler, boundedReason(err))
		}
	})
}

// renewLease extends claim's lease to a fresh leaseDuration from now.
func (w *Worker) renewLease(ctx context.Context, claim Claim) error {
	renewCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.recordLimit())
	defer cancel()
	return w.Store.RenewJobLease(renewCtx, claim, w.now().Add(w.leaseDuration()))
}

// heartbeat renews claim's lease every leaseDuration/leaseRenewDivisor while its
// handler runs, through a shutdown's grace too. A renewal that finds the lease
// taken by another owner cancels the run (cancelRun). A failed renewal is tried
// again on the next beat: the lease still has two beats left. The returned stop
// ends the heartbeat, waits for a renewal in flight, so none lands after the
// result is recorded, and reports whether the lease was lost.
func (w *Worker) heartbeat(ctx context.Context, claim Claim, cancelRun context.CancelFunc) func() bool {
	interval := w.leaseDuration() / leaseRenewDivisor
	stop := make(chan struct{})
	done := make(chan struct{})
	var lost atomic.Bool
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
			err := w.renewLease(ctx, claim)
			switch {
			case errors.Is(err, ErrLeaseLost):
				lost.Store(true)
				cancelRun()
				return
			case err != nil:
				w.log(claim.Job.Kind, "lease_renew_failed")
			}
		}
	}()
	return func() bool {
		close(stop)
		<-done
		return lost.Load()
	}
}

// PermanentKeyError reports a key failure no retry can mend: the tenant's key
// was destroyed, its wrapped key does not open, or a sealed value is malformed
// or bound elsewhere. The worker fails such a job at once, and a schedule
// operation records it as a rejection, even when it is marked Retryable.
func PermanentKeyError(err error) bool {
	return errors.Is(err, tenantkeys.ErrDestroyed) || errors.Is(err, tenantkeys.ErrCorrupt) || errors.Is(err, contentseal.ErrCorrupt)
}

// shutdownCaused says a run's error during a shutdown may come from the stop itself: its
// context was cut off past the grace, the error is a cancellation, or it is retryable or
// deferred (a provider session torn down by the stop looks like that). Only then is the
// job handed back unpenalised.
func shutdownCaused(err error, cutOff bool) bool {
	var retry *RetryableError
	var deferred *DeferredError
	return cutOff || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.As(err, &retry) || errors.As(err, &deferred)
}

func (w *Worker) release(ctx context.Context, claim Claim) error {
	return w.record(ctx, func(record context.Context) error {
		err := w.Store.ReleaseJob(record, claim)
		if errors.Is(err, ErrLeaseLost) {
			return nil
		}
		if err == nil {
			countOutcome(claim.Job.Kind, "released")
		}
		return err
	})
}

// record runs a store write under a fresh bounded context that survives ctx's
// cancellation, so shutdown still records a finished run.
func (w *Worker) record(ctx context.Context, write func(context.Context) error) error {
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.recordLimit())
	defer cancel()
	return write(record)
}

// panicSite is a short excerpt of the stack at the panic: the two frames after
// the runtime's panic call, one function line and one file line each.
func panicSite(stack []byte) string {
	lines := strings.Split(string(stack), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "panic(") && i+5 <= len(lines) {
			var site strings.Builder
			for _, frame := range lines[i+1 : i+5] {
				site.WriteString("\n")
				site.WriteString(strings.TrimSpace(frame))
			}
			return site.String()
		}
	}
	return ""
}

// runHandler turns a handler panic into a retryable error, so one bad handler
// cannot take the Node down.
func runHandler(ctx context.Context, handler Handler, job Job, outcome Outcome) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = Retryable(fmt.Errorf("handler panic: %v%s", r, panicSite(debug.Stack())))
		}
	}()
	return handler.Run(ctx, job, outcome)
}

func (w *Worker) fail(ctx context.Context, claim Claim, handler Handler, reason string) error {
	var observe func(context.Context, Tx) error
	if observer, ok := handler.(FailureObserver); ok {
		observe = func(ctx context.Context, tx Tx) error { return observer.OnFailed(ctx, tx, claim.Job, reason) }
	}
	err := w.Store.FailJob(ctx, claim, w.now(), reason, observe)
	switch {
	case err == nil:
		w.log(claim.Job.Kind, "failed")
		countOutcome(claim.Job.Kind, "failed")
		return nil
	case observe == nil:
		return err
	case errors.Is(err, tenantkeys.ErrUnavailable):
		// The observer's push could not be sealed: the failure rolled back. Left
		// running, the claim would come back Exhausted after every lease for as
		// long as the outage lasts. Hand it back for KeyRetryDelay instead,
		// keeping the reason. An Exhausted claim keeps its attempts, so it comes
		// back Exhausted and only the failure is tried again; any other claim's
		// attempt is refunded and its next run finds the same outcome again
		// (every handler's run is idempotent; a send is fenced by its journal).
		next := w.now().Add(KeyRetryDelay)
		if claim.Exhausted {
			err = w.Store.HoldExhaustedJob(ctx, claim, next, reason)
		} else {
			err = w.Store.DeferJob(ctx, claim, next, reason)
		}
		if err == nil {
			w.log(claim.Job.Kind, "failure_deferred")
		}
		return err
	case PermanentKeyError(err):
		// The push can never be sealed or its content never opens: record the
		// failure without it, under the original reason.
		if err := w.Store.FailJob(ctx, claim, w.now(), reason, nil); err != nil {
			return err
		}
		w.log(claim.Job.Kind, "failed")
		countOutcome(claim.Job.Kind, "failed")
		return nil
	default:
		return err
	}
}

func (w *Worker) log(kind, code string) {
	if w.Log != nil {
		w.Log(kind, code)
	}
}

func boundedReason(err error) string {
	var retry *RetryableError
	if errors.As(err, &retry) {
		err = retry.Err
	}
	reason := err.Error()
	if len(reason) > 512 {
		reason = strings.ToValidUTF8(reason[:512], "")
	}
	return reason
}
