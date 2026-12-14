package tenantkeys

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not finish within %v", what, d)
	}
}

// I1: an evict waiting on a slot that a running With holds must not hold the
// cache lock, so other tenants' gets keep working.
func TestEvictDuringWithDoesNotStallOtherTenants(t *testing.T) {
	f := &fakeUnwrap{}
	c := newCache(f.unwrap, 0, 0, time.Now)
	a, b := tenant.NewID(), tenant.NewID()
	k, err := c.get(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	inFn, release := make(chan struct{}), make(chan struct{})
	withDone := make(chan error, 1)
	go func() {
		withDone <- k.With(func(*[32]byte) error {
			close(inFn)
			<-release
			return nil
		})
	}()
	<-inFn
	evicted := make(chan struct{})
	go func() { c.evict(a); close(evicted) }()
	time.Sleep(20 * time.Millisecond) // let evict reach the slot lock
	within(t, 2*time.Second, "get(B) while evict(A) waits on A's slot", func() {
		if _, err := c.get(context.Background(), b); err != nil {
			t.Error(err)
		}
	})
	close(release)
	if err := <-withDone; err != nil {
		t.Fatal(err)
	}
	<-evicted
	if err := k.With(func(*[32]byte) error { return nil }); !errors.Is(err, ErrUnavailable) {
		t.Fatal("evicted key still opens")
	}
}

// I1: a With fn that reaches the cache while its own slot is being evicted
// must not deadlock.
func TestWithCallingGetDuringEvictDoesNotDeadlock(t *testing.T) {
	f := &fakeUnwrap{}
	c := newCache(f.unwrap, 0, 0, time.Now)
	a := tenant.NewID()
	k, err := c.get(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	within(t, 2*time.Second, "With(fn -> get) against evict", func() {
		err := k.With(func(*[32]byte) error {
			go c.evict(a)
			time.Sleep(20 * time.Millisecond) // evict now waits on this slot
			_, err := c.get(context.Background(), a)
			return err
		})
		if err != nil {
			t.Error(err)
		}
	})
}

// I1: the expiry path and the refresh replace path also release slots off
// the cache lock.
func TestExpiryDuringWithDoesNotStall(t *testing.T) {
	clock := newFakeClock()
	f := &fakeUnwrap{}
	c := newCache(f.unwrap, CacheTTL, RefreshAfter, clock.now)
	a, b := tenant.NewID(), tenant.NewID()
	k, err := c.get(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	inFn, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = k.With(func(*[32]byte) error { close(inFn); <-release; return nil })
	}()
	<-inFn
	clock.advance(CacheTTL)
	go func() { _, _ = c.get(context.Background(), a) }() // expires A, waits on A's slot
	time.Sleep(20 * time.Millisecond)
	within(t, 2*time.Second, "get(B) while A's expiry waits on A's slot", func() {
		if _, err := c.get(context.Background(), b); err != nil {
			t.Error(err)
		}
	})
	close(release)
}

func TestChangedRefreshDuringWithDoesNotStall(t *testing.T) {
	clock := newFakeClock()
	var n atomic.Int64
	unwrap := func(context.Context, tenant.ID) ([32]byte, uint64, *[32]byte, uint64, error) {
		return [32]byte{byte(n.Add(1))}, 1, nil, 0, nil
	}
	c := newCache(unwrap, CacheTTL, RefreshAfter, clock.now)
	a, b := tenant.NewID(), tenant.NewID()
	k, err := c.get(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	inFn, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = k.With(func(*[32]byte) error { close(inFn); <-release; return nil })
	}()
	<-inFn
	clock.advance(RefreshAfter + time.Minute)
	if _, err := c.get(context.Background(), a); err != nil { // starts a refresh with a changed key
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	within(t, 2*time.Second, "get(B) while A's refresh replaces A's slot", func() {
		if _, err := c.get(context.Background(), b); err != nil {
			t.Error(err)
		}
	})
	close(release)
	waitFor(t, func() bool { return !c.refreshing(a) })
}

// I2: cancelling the first caller fails only that caller; a live waiter gets
// the key and the key is cached.
func TestCancelledFirstCallerDoesNotFailWaiters(t *testing.T) {
	f := &fakeUnwrap{block: make(chan struct{}), called: make(chan struct{}, 4)}
	var unwrapCtxErr atomic.Value
	inner := f.unwrap
	unwrap := func(ctx context.Context, id tenant.ID) ([32]byte, uint64, *[32]byte, uint64, error) {
		k, v, p, pv, err := inner(ctx, id)
		if ctx.Err() != nil {
			unwrapCtxErr.Store(ctx.Err())
		}
		return k, v, p, pv, err
	}
	c := newCache(unwrap, CacheTTL, RefreshAfter, time.Now)
	a := tenant.NewID()
	first, cancel := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() {
		_, err := c.get(first, a)
		firstErr <- err
	}()
	<-f.called
	waiterErr := make(chan error, 1)
	go func() {
		_, err := c.get(context.Background(), a)
		waiterErr <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-firstErr:
		if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled caller = %v, want ErrUnavailable wrapping context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled caller did not return")
	}
	close(f.block)
	if err := <-waiterErr; err != nil {
		t.Fatalf("live waiter = %v, want the key", err)
	}
	if v := unwrapCtxErr.Load(); v != nil {
		t.Fatalf("unwrap context was cancelled: %v", v)
	}
	if !f.sawTenant.Load() {
		t.Fatal("unwrap context does not carry the tenant")
	}
	f.block = nil
	if _, err := c.get(context.Background(), a); err != nil || f.calls.Load() != 1 {
		t.Fatalf("key not cached: err %v, calls %d", err, f.calls.Load())
	}
}

// M1: a failed refresh is retried after refreshRetry, not on every hit.
func TestFailedRefreshBacksOff(t *testing.T) {
	clock := newFakeClock()
	f := &fakeUnwrap{}
	c := newCache(f.unwrap, CacheTTL, RefreshAfter, clock.now)
	a := tenant.NewID()
	ctx := context.Background()
	if _, err := c.get(ctx, a); err != nil {
		t.Fatal(err)
	}
	f.fail.Store(true)
	clock.advance(RefreshAfter + time.Minute)
	if _, err := c.get(ctx, a); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return !c.refreshing(a) && f.calls.Load() == 2 })
	for range 5 {
		if _, err := c.get(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	clock.advance(refreshRetry - time.Second)
	if _, err := c.get(ctx, a); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if got := f.calls.Load(); got != 2 {
		t.Fatalf("refresh retried before refreshRetry: calls = %d", got)
	}
	clock.advance(time.Second)
	if _, err := c.get(ctx, a); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return !c.refreshing(a) && f.calls.Load() == 3 })
	if refreshRetry <= 0 || refreshRetry >= CacheTTL-RefreshAfter {
		t.Fatal("refreshRetry must allow several retries before the TTL")
	}
}

// M2: the file provider keeps the secrets cause for operators.
func TestFileProviderErrorKeepsCause(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	_, err := NewFileProvider(secrets.FileMasterKeySource{CurrentPath: missing, CurrentVersion: 1})
	if !errors.Is(err, ErrUnavailable) || err.Error() == ErrUnavailable.Error() {
		t.Fatalf("NewFileProvider = %v, want ErrUnavailable with its cause", err)
	}
	if _, statErr := os.Stat(missing); statErr == nil {
		t.Fatal("test precondition")
	}
}

// TestEvictDropsFlight: a get after evict starts a new unwrap instead of
// joining the evicted flight, and the evicted flight's completion leaves the
// new flight in place.
func TestEvictDropsFlight(t *testing.T) {
	f := &fakeUnwrap{block: make(chan struct{}), called: make(chan struct{}, 2)}
	c := newCache(f.unwrap, 0, 0, time.Now)
	a := tenant.NewID()
	first := make(chan error, 1)
	go func() {
		_, err := c.get(context.Background(), a)
		first <- err
	}()
	<-f.called
	c.evict(a)
	second := make(chan error, 1)
	go func() {
		_, err := c.get(context.Background(), a)
		second <- err
	}()
	within(t, 2*time.Second, "second unwrap after evict", func() { <-f.called })
	close(f.block)
	if err := <-first; !errors.Is(err, ErrUnavailable) {
		t.Fatalf("evicted get = %v, want ErrUnavailable", err)
	}
	if err := <-second; err != nil {
		t.Fatalf("get after evict = %v, want a fresh key", err)
	}
	if _, err := c.get(context.Background(), a); err != nil || f.calls.Load() != 2 {
		t.Fatalf("third get = %v after %d unwraps; want a hit after 2", err, f.calls.Load())
	}
}

// TestRefreshSeeingDestroyedEvicts: a refresh that reports ErrDestroyed or
// ErrNotProvisioned evicts the entry instead of backing off.
func TestRefreshSeeingDestroyedEvicts(t *testing.T) {
	for _, refusal := range []error{ErrDestroyed, ErrNotProvisioned} {
		clock := newFakeClock()
		var fail atomic.Pointer[error]
		var calls atomic.Int64
		unwrap := func(ctx context.Context, id tenant.ID) ([32]byte, uint64, *[32]byte, uint64, error) {
			calls.Add(1)
			if err := fail.Load(); err != nil {
				return [32]byte{}, 0, nil, 0, *err
			}
			return [32]byte{1}, 1, nil, 0, nil
		}
		c := newCache(unwrap, CacheTTL, RefreshAfter, clock.now)
		a := tenant.NewID()
		k, err := c.get(context.Background(), a)
		if err != nil {
			t.Fatal(err)
		}
		fail.Store(&refusal)
		clock.advance(RefreshAfter + time.Minute)
		if _, err := c.get(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { return calls.Load() == 2 && !c.refreshing(a) })
		if err := k.With(func(*[32]byte) error { return nil }); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%v: held key after the refresh = %v, want ErrUnavailable", refusal, err)
		}
		if _, err := c.get(context.Background(), a); !errors.Is(err, refusal) {
			t.Fatalf("%v: get after the refresh = %v, want a fresh load's refusal", refusal, err)
		}
	}
}

// An entry past ttl is evicted by the periodic sweep with no get, so a key
// whose tenant stopped asking does not outlive the TTL in memory. The sweep
// stops once the cache is empty.
func TestCacheSweepEvictsExpiredWithoutGet(t *testing.T) {
	f := &fakeUnwrap{}
	clock := newFakeClock()
	c := newCache(f.unwrap, time.Hour, 0, clock.now)
	c.sweepEvery = 5 * time.Millisecond
	old, fresh := tenant.NewID(), tenant.NewID()
	ctx := context.Background()
	oldKey, err := c.get(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(30 * time.Minute)
	freshKey, err := c.get(ctx, fresh)
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(30 * time.Minute)
	waitFor(t, func() bool { return oldKey.With(func(*[32]byte) error { return nil }) != nil })
	if err := oldKey.With(func(*[32]byte) error { return nil }); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expired key With = %v, want ErrUnavailable", err)
	}
	if err := freshKey.With(func(*[32]byte) error { return nil }); err != nil {
		t.Fatalf("a key younger than ttl was swept: %v", err)
	}
	clock.advance(30 * time.Minute)
	waitFor(t, func() bool { return freshKey.With(func(*[32]byte) error { return nil }) != nil })
	waitFor(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.entries) == 0 && c.sweepTimer == nil
	})
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("unwraps = %d, want 2 (the sweep never loads)", n)
	}
}

// sweep evicts exactly the entries at or past ttl; ttl 0 never sweeps.
func TestCacheSweepNow(t *testing.T) {
	f := &fakeUnwrap{}
	clock := newFakeClock()
	c := newCache(f.unwrap, time.Hour, 0, clock.now)
	c.sweepEvery = time.Hour // the test sweeps by hand
	a := tenant.NewID()
	key, err := c.get(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	c.sweep()
	if err := key.With(func(*[32]byte) error { return nil }); err != nil {
		t.Fatalf("a fresh key was swept: %v", err)
	}
	clock.advance(time.Hour)
	c.sweep()
	if err := key.With(func(*[32]byte) error { return nil }); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expired key With = %v after sweep, want ErrUnavailable", err)
	}

	never := newCache(f.unwrap, 0, 0, clock.now)
	forever, err := never.get(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(1000 * time.Hour)
	never.sweep()
	if err := forever.With(func(*[32]byte) error { return nil }); err != nil {
		t.Fatalf("ttl 0 key was swept: %v", err)
	}
	never.evict(a)
}
