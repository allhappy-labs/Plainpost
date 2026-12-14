package bootstrapkeys

import (
	"context"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
)

// The schedule (design §6): a check at start when one is due or the held
// manifest expires within StartWindow, then daily with jitter; a failure
// retries sooner, doubling from FailureRetry up to a day; and a check just
// after the held manifest expires, when Central switches to the next one.
const (
	Daily        = 24 * time.Hour
	StartWindow  = 60 * 24 * time.Hour
	MinGap       = time.Hour
	FailureRetry = 15 * time.Minute
	expirySlack  = 10 * time.Minute
)

// jittered spreads d over [0.75d, 1.25d) by jitter in [0, 1).
func jittered(d time.Duration, jitter float64) time.Duration {
	return time.Duration(float64(d) * (0.75 + 0.5*jitter))
}

// nextCheck is when the next check is due after the record's last attempt.
func nextCheck(value record, held account.HeldManifests, now time.Time, jitter float64) time.Time {
	if value.AttemptedAt == nil {
		return now
	}
	attempted := *value.AttemptedAt
	if attempted.After(now) { // the clock went back
		attempted = now
	}
	interval := Daily
	if value.Failures > 0 {
		interval = FailureRetry << min(value.Failures-1, 7)
		interval = min(interval, Daily)
	}
	next := attempted.Add(jittered(interval, jitter))
	// Just after the held manifest expires Central serves the next one.
	if expires := held.Current.ExpiresAt; expires.After(attempted) && expires.Before(next) {
		next = expires.Add(time.Duration(float64(expirySlack) * jitter))
	}
	return next
}

// dueAtStart reports whether a core that just opened checks now: a check is
// due, or the held manifest expires within StartWindow and the last attempt
// is at least MinGap old.
func dueAtStart(value record, held account.HeldManifests, now time.Time, jitter float64) bool {
	if !now.Before(nextCheck(value, held, now, jitter)) {
		return true
	}
	expiring := !now.Before(held.Current.ExpiresAt.Add(-StartWindow))
	return expiring && now.Sub(*value.AttemptedAt) >= MinGap
}

// Loop is the refresh loop of one writer core. Run returns when ctx ends.
type Loop struct {
	Meta  Meta
	Trust Trust
	Fetch Fetch
	Now   func() time.Time
	// Jitter returns a value in [0, 1) (math/rand/v2's Float64).
	Jitter func() float64
	// Poll caps one wait, so a device that slept (an iPhone app suspended
	// past its timer) looks at the wall clock again soon after it wakes.
	Poll time.Duration
	// Store runs f with the store held; the core counts it as work in flight
	// and returns false once it closed or swapped the store, which ends the
	// loop. The fetch runs outside it. nil runs f directly.
	Store func(f func(ctx context.Context) error) (ok bool)
	// Report is told each check's result or error (logging).
	Report func(CheckResult, error)
}

// Run checks at start when due, then on the schedule, until ctx ends.
func (loop Loop) Run(ctx context.Context) {
	poll := loop.Poll
	if poll <= 0 {
		poll = time.Hour
	}
	store := loop.Store
	if store == nil {
		store = func(f func(context.Context) error) bool { _ = f(ctx); return true }
	}
	jitter := loop.Jitter()
	// evaluate reads the record: whether a check is due now, and when the next one is.
	evaluate := func(start bool) (ready bool, next time.Time, ok bool) {
		ok = store(func(ctx context.Context) error {
			value, err := loadRecord(ctx, loop.Meta)
			if err != nil {
				return err
			}
			now := loop.Now()
			held, _ := loop.Trust.held(value)
			next = nextCheck(value, held, now, jitter)
			ready = !now.Before(next) || (start && dueAtStart(value, held, now, jitter))
			return nil
		})
		return ready, next, ok
	}
	start := true
	for {
		ready, next, ok := evaluate(start)
		if !ok {
			return
		}
		start = false
		floor := time.Second
		if ready {
			body, fetchErr := loop.Fetch(ctx)
			if ctx.Err() != nil {
				return
			}
			at := loop.Now()
			if !store(func(ctx context.Context) error {
				result, err := Apply(ctx, loop.Meta, loop.Trust, body, fetchErr, at)
				if loop.Report != nil {
					loop.Report(result, err)
				}
				return err
			}) {
				return
			}
			jitter = loop.Jitter()
			if ready, next, ok = evaluate(false); !ok {
				return
			}
			floor = time.Minute // a record that failed to save doesn't spin the loop
		}
		wait := poll
		if !next.IsZero() {
			wait = min(poll, next.Sub(loop.Now()))
		}
		wait = max(wait, floor)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
