package provider

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// fakeClock is a manual clock whose sleeps advance it.
type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	slept []time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	c.slept = append(c.slept, d)
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return ctx.Err()
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func testLimiter(t *testing.T, limit OperationLimit) (*OperationLimiter, *fakeClock) {
	t.Helper()
	clock := &fakeClock{now: time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)}
	limiter := NewOperationLimiter(limit)
	if limiter == nil {
		t.Fatal("a set limit built no limiter")
	}
	limiter.now, limiter.sleep = clock.Now, clock.Sleep
	return limiter, clock
}

// Each tenant node owns its own limiter: one tenant's burst never spends another's.
func TestBucketLimitsOneTenantNotAnother(t *testing.T) {
	limit := OperationLimit{PerMinute: 60, Burst: 2, Wait: 0}
	tenantA, _ := testLimiter(t, limit)
	tenantB, _ := testLimiter(t, limit)
	ctx := context.Background()
	for index := 0; index < 2; index++ {
		if err := tenantA.Wait(ctx); err != nil {
			t.Fatalf("A's operation %d: %v", index, err)
		}
	}
	if err := tenantA.Wait(ctx); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("A's third err=%v, want rate limited", err)
	}
	for index := 0; index < 2; index++ {
		if err := tenantB.Wait(ctx); err != nil {
			t.Fatalf("B's operation %d after A's burst: %v", index, err)
		}
	}
}

func TestOverLimitIsARateLimitedProblem(t *testing.T) {
	limiter, clock := testLimiter(t, OperationLimit{PerMinute: 60, Burst: 1, Wait: 0})
	ctx := context.Background()
	if err := limiter.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	err := limiter.Wait(ctx)
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || providerErr.Tag != TagRateLimited || providerErr.Detail != DetailRateLimited || providerErr.RetryAfter <= 0 {
		t.Fatalf("err=%#v, want a rate-limited provider error with a retry-after", err)
	}
	// Tokens come back at the configured rate.
	clock.advance(time.Second)
	if err := limiter.Wait(ctx); err != nil {
		t.Fatalf("after a refill: %v", err)
	}
}

// An operation waits for a token only up to the bound, then is refused without
// waiting at all: a wait it cannot finish in time is never started.
func TestWaitIsBounded(t *testing.T) {
	ctx := context.Background()
	within, clock := testLimiter(t, OperationLimit{PerMinute: 60, Burst: 1, Wait: 1500 * time.Millisecond})
	if err := within.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	// The next token is 1 s away: within the bound, so it waits.
	if err := within.Wait(ctx); err != nil {
		t.Fatalf("a wait within the bound: %v", err)
	}
	if len(clock.slept) != 1 || clock.slept[0] != time.Second {
		t.Fatalf("slept %v, want one 1 s wait", clock.slept)
	}
	beyond, beyondClock := testLimiter(t, OperationLimit{PerMinute: 30, Burst: 1, Wait: 1500 * time.Millisecond})
	if err := beyond.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	// The next token is 2 s away, past the bound: refused at once.
	if err := beyond.Wait(ctx); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err=%v, want rate limited", err)
	}
	if len(beyondClock.slept) != 0 {
		t.Fatalf("slept %v before a refusal", beyondClock.slept)
	}
	// A cancelled wait gives its token back.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	beyondClock.advance(time.Second)
	if err := beyond.Wait(cancelled); err == nil {
		t.Fatal("a cancelled caller got a token")
	}
	beyondClock.advance(time.Second)
	if err := beyond.Wait(ctx); err != nil {
		t.Fatalf("after a cancelled wait: %v", err)
	}
}

func TestOffWithNoSetting(t *testing.T) {
	if limiter := NewOperationLimiter(OperationLimit{}); limiter != nil {
		t.Fatalf("an unset limit built %+v", limiter)
	}
	var off *OperationLimiter
	for index := 0; index < 1000; index++ {
		if err := off.Wait(context.Background()); err != nil {
			t.Fatalf("an off limiter refused: %v", err)
		}
	}
}
