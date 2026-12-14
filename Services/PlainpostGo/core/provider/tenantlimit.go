package provider

import (
	"context"
	"math"
	"sync"
	"time"
)

// OperationLimit is a tenant's budget for the provider operations a user
// starts (spec §12.5, TM-H11): mail mutations and search v2's provider
// searches, never IDLE, sync or a scheduled send. The zero value is off.
type OperationLimit struct {
	// PerMinute is the steady rate; zero turns the limit off.
	PerMinute int
	// Burst is how many may run back to back; zero means PerMinute.
	Burst int
	// Wait is the longest an operation waits for its turn before it is
	// refused; zero refuses at once.
	Wait time.Duration
}

// OperationLimiter is one tenant's token bucket, in memory. Each tenant node
// (one installation in single mode, one per leased tenant in multi mode) owns
// its own, so it goes away with the tenant's lease: a tenant that moves to
// another process starts that process's bucket full, a brief overrun the
// lease model (spec §12.1) accepts. A nil limiter allows everything.
type OperationLimiter struct {
	rate  float64 // tokens per second
	burst float64
	wait  time.Duration
	now   func() time.Time
	sleep func(context.Context, time.Duration) error

	mu     sync.Mutex
	tokens float64
	at     time.Time
}

// NewOperationLimiter returns the limit's bucket, full, or nil when the limit
// is off.
func NewOperationLimiter(limit OperationLimit) *OperationLimiter {
	if limit.PerMinute <= 0 {
		return nil
	}
	burst := limit.Burst
	if burst <= 0 {
		burst = limit.PerMinute
	}
	wait := limit.Wait
	if wait < 0 {
		wait = 0
	}
	return &OperationLimiter{rate: float64(limit.PerMinute) / 60, burst: float64(burst), wait: wait, now: time.Now, sleep: sleepContext, tokens: float64(burst)}
}

// Wait takes one token, waiting for it when it is at most the limit's Wait
// away. Otherwise it refuses at once with a rate-limited ProviderError
// (errors.Is ErrRateLimited) whose RetryAfter says when one is free; nothing
// was sent to the provider. A caller whose ctx ends while it waits gets ctx's
// error and its token back.
func (l *OperationLimiter) Wait(ctx context.Context) error {
	if l == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	now := l.now()
	if !l.at.IsZero() {
		l.tokens = math.Min(l.burst, l.tokens+now.Sub(l.at).Seconds()*l.rate)
	}
	l.at = now
	missing := 1 - l.tokens
	var delay time.Duration
	if missing > 0 {
		delay = time.Duration(math.Ceil(missing / l.rate * float64(time.Second)))
	}
	if delay > l.wait {
		l.mu.Unlock()
		return NewError(TagRateLimited, RetrySafe, delay, nil).withDetail(DetailRateLimited)
	}
	l.tokens--
	l.mu.Unlock()
	if delay == 0 {
		return nil
	}
	if err := l.sleep(ctx, delay); err != nil {
		l.mu.Lock()
		l.tokens = math.Min(l.burst, l.tokens+1)
		l.mu.Unlock()
		return err
	}
	return nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
