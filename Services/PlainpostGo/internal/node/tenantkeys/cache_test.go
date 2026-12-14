package tenantkeys

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC)} }
func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeUnwrap returns a key derived from the tenant ID and the call number, and
// fails while fail is set.
type fakeUnwrap struct {
	calls     atomic.Int64
	fail      atomic.Bool
	block     chan struct{} // when non-nil, every call waits for it
	called    chan struct{} // when non-nil, receives one value per call
	sawTenant atomic.Bool
}

func (f *fakeUnwrap) unwrap(ctx context.Context, id tenant.ID) ([32]byte, uint64, *[32]byte, uint64, error) {
	n := f.calls.Add(1)
	if got, ok := tenant.IDFrom(ctx); ok && got == id {
		f.sawTenant.Store(true)
	}
	if f.called != nil {
		f.called <- struct{}{}
	}
	if f.block != nil {
		<-f.block
	}
	if f.fail.Load() {
		return [32]byte{}, 0, nil, 0, ErrUnavailable
	}
	var key [32]byte
	copy(key[:], id.String())
	key[31] = byte(n)
	return key, 1, nil, 0, nil
}

func keyBytes(t *testing.T, k DataKey) [32]byte {
	t.Helper()
	var out [32]byte
	if err := k.With(func(key *[32]byte) error { out = *key; return nil }); err != nil {
		t.Fatalf("With: %v", err)
	}
	return out
}

func TestCacheSingleFlight(t *testing.T) {
	f := &fakeUnwrap{block: make(chan struct{})}
	c := newCache(f.unwrap, CacheTTL, RefreshAfter, time.Now)
	a := tenant.NewID()
	ctx := context.Background()
	const n = 50
	var wg sync.WaitGroup
	keys := make([]DataKey, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			keys[i], errs[i] = c.get(ctx, a)
		}()
	}
	// Let every caller reach the flight before the unwrap returns.
	time.Sleep(50 * time.Millisecond)
	close(f.block)
	wg.Wait()
	if got := f.calls.Load(); got != 1 {
		t.Fatalf("unwrap calls = %d, want 1", got)
	}
	want := keyBytes(t, keys[0])
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("get %d: %v", i, errs[i])
		}
		if keys[i].Version() != 1 || keyBytes(t, keys[i]) != want {
			t.Fatalf("get %d returned a different key", i)
		}
	}
}

func TestCacheRefreshAhead(t *testing.T) {
	clock := newFakeClock()
	f := &fakeUnwrap{called: make(chan struct{}, 10)}
	c := newCache(f.unwrap, CacheTTL, RefreshAfter, clock.now)
	a := tenant.NewID()
	ctx := context.Background()
	if _, err := c.get(ctx, a); err != nil {
		t.Fatal(err)
	}
	<-f.called
	// A young hit does not unwrap.
	clock.advance(time.Hour)
	if _, err := c.get(ctx, a); err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != 1 {
		t.Fatalf("young hit unwrapped: calls = %d", f.calls.Load())
	}

	clock.advance(2*time.Hour + time.Minute) // t0+3h1m
	f.fail.Store(true)
	block := make(chan struct{})
	f.block = block
	k, err := c.get(ctx, a)
	if err != nil {
		t.Fatalf("refresh-ahead hit: %v", err)
	}
	select {
	case <-f.called:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh was not started")
	}
	// A second hit while the refresh is in flight starts no other refresh.
	if _, err := c.get(ctx, a); err != nil {
		t.Fatal(err)
	}
	close(block)
	waitFor(t, func() bool { return !c.refreshing(a) })
	if got := f.calls.Load(); got != 2 {
		t.Fatalf("unwrap calls = %d, want 2 (one refresh)", got)
	}
	if !f.sawTenant.Load() {
		t.Fatal("refresh context does not carry the tenant")
	}
	// The failed refresh kept the entry.
	if _, err := c.get(ctx, a); err != nil {
		t.Fatalf("entry lost after a failed refresh: %v", err)
	}
	keyBytes(t, k)
}

func TestCacheRefreshKeepsHeldKeysWhenUnchanged(t *testing.T) {
	clock := newFakeClock()
	var key [32]byte
	key[0] = 7
	unwrap := func(context.Context, tenant.ID) ([32]byte, uint64, *[32]byte, uint64, error) {
		return key, 1, nil, 0, nil
	}
	c := newCache(unwrap, CacheTTL, RefreshAfter, clock.now)
	a := tenant.NewID()
	k, err := c.get(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(RefreshAfter + time.Minute)
	if _, err := c.get(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return !c.refreshing(a) })
	if keyBytes(t, k) != key {
		t.Fatal("held key changed after an unchanged refresh")
	}
	// The refresh restarted the TTL.
	clock.advance(CacheTTL - RefreshAfter)
	if _, err := c.get(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

func TestCacheExpiresAtTTL(t *testing.T) {
	clock := newFakeClock()
	f := &fakeUnwrap{}
	c := newCache(f.unwrap, CacheTTL, RefreshAfter, clock.now)
	a := tenant.NewID()
	ctx := context.Background()
	k, err := c.get(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Hour)
	f.fail.Store(true)
	clock.advance(3*time.Hour - time.Second)
	if _, err := c.get(ctx, a); err != nil {
		t.Fatalf("hit before ttl: %v", err)
	}
	waitFor(t, func() bool { return !c.refreshing(a) })
	clock.advance(time.Second) // t0+4h
	if _, err := c.get(ctx, a); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("get at ttl = %v, want ErrUnavailable", err)
	}
	if err := k.With(func(*[32]byte) error { return nil }); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expired key With = %v, want ErrUnavailable", err)
	}
}

func TestDataKeyAfterEvictionIsUnavailable(t *testing.T) {
	f := &fakeUnwrap{}
	c := newCache(f.unwrap, CacheTTL, RefreshAfter, time.Now)
	a, b := tenant.NewID(), tenant.NewID()
	ctx := context.Background()
	k, err := c.get(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	c.evict(a)
	called := false
	if err := k.With(func(*[32]byte) error { called = true; return nil }); !errors.Is(err, ErrUnavailable) || called {
		t.Fatalf("With after evict = %v (called %v), want ErrUnavailable and no call", err, called)
	}
	kb, err := c.get(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if kb.slot != k.slot {
		t.Fatal("test precondition: B did not reuse A's freed slot")
	}
	called = false
	if err := k.With(func(*[32]byte) error { called = true; return nil }); !errors.Is(err, ErrUnavailable) || called {
		t.Fatalf("With after reuse = %v (called %v), want ErrUnavailable and no call", err, called)
	}
	var want [32]byte
	copy(want[:], b.String())
	want[31] = 2
	if keyBytes(t, kb) != want {
		t.Fatal("B's key is not B's")
	}
}

func TestEvictWipesSlot(t *testing.T) {
	unwrap := func(context.Context, tenant.ID) ([32]byte, uint64, *[32]byte, uint64, error) {
		var cur, prev [32]byte
		for i := range cur {
			cur[i], prev[i] = 0xAA, 0x55
		}
		return cur, 2, &prev, 1, nil
	}
	c := newCache(unwrap, 0, 0, time.Now)
	a := tenant.NewID()
	k, err := c.get(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := k.Previous()
	if !ok || p.Version() != 1 || k.Version() != 2 {
		t.Fatal("previous key missing")
	}
	cur, prev := k.slot.key, p.slot.key
	if *cur == ([32]byte{}) || *prev == ([32]byte{}) {
		t.Fatal("slots empty before evict")
	}
	c.evict(a)
	if *cur != ([32]byte{}) || *prev != ([32]byte{}) {
		t.Fatal("slot bytes not wiped by evict")
	}
}

func TestUnwrapBuffersAreWiped(t *testing.T) {
	var prev [32]byte
	unwrap := func(context.Context, tenant.ID) ([32]byte, uint64, *[32]byte, uint64, error) {
		prev = [32]byte{1, 2, 3}
		return [32]byte{9}, 2, &prev, 1, nil
	}
	c := newCache(unwrap, 0, 0, time.Now)
	if _, err := c.get(context.Background(), tenant.NewID()); err != nil {
		t.Fatal(err)
	}
	if prev != ([32]byte{}) {
		t.Fatal("previous unwrap buffer not wiped")
	}
}

func TestCacheEvictDuringFlightInstallsNothing(t *testing.T) {
	f := &fakeUnwrap{block: make(chan struct{}), called: make(chan struct{}, 1)}
	c := newCache(f.unwrap, 0, 0, time.Now)
	a := tenant.NewID()
	done := make(chan error, 1)
	go func() {
		_, err := c.get(context.Background(), a)
		done <- err
	}()
	<-f.called
	c.evict(a)
	close(f.block)
	if err := <-done; !errors.Is(err, ErrUnavailable) {
		t.Fatalf("get across evict = %v, want ErrUnavailable", err)
	}
	f.block = nil
	if _, err := c.get(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != 2 {
		t.Fatal("evicted flight result was installed")
	}
}

func TestZeroDataKeyIsUnavailable(t *testing.T) {
	var k DataKey
	if err := k.With(func(*[32]byte) error { return nil }); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	if _, ok := k.Previous(); ok {
		t.Fatal("zero key has a previous key")
	}
}

func TestTransitKeyName(t *testing.T) {
	id, err := tenant.ParseID("0b9c3f1e-7a2d-4c5b-9e8f-1a2b3c4d5e6f")
	if err != nil {
		t.Fatal(err)
	}
	if got := TransitKeyName(id); got != "plainpost-tenant-0b9c3f1e-7a2d-4c5b-9e8f-1a2b3c4d5e6f" {
		t.Fatalf("TransitKeyName = %q", got)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestCacheRefreshAgesAreSpread: each load draws its refresh age in
// [3/4 RefreshAfter, RefreshAfter], so the keys a process loaded together do
// not all refresh (one Transit unwrap each) in the same minute.
func TestCacheRefreshAgesAreSpread(t *testing.T) {
	c := newCache(nil, CacheTTL, RefreshAfter, time.Now)
	lowest, highest := RefreshAfter, time.Duration(0)
	for range 1000 {
		age := c.drawRefreshAge()
		if age < RefreshAfter*3/4 || age > RefreshAfter {
			t.Fatalf("refresh age %v outside [%v, %v]", age, RefreshAfter*3/4, RefreshAfter)
		}
		lowest, highest = min(lowest, age), max(highest, age)
	}
	if highest-lowest < RefreshAfter/8 {
		t.Fatalf("refresh ages not spread: %v..%v", lowest, highest)
	}
	if never := newCache(nil, 0, 0, time.Now); never.drawRefreshAge() != 0 {
		t.Fatal("a cache that never refreshes drew a refresh age")
	}
}
