package tenantkeys

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/openbaotest"
)

// memStore is an in-memory WrappedKeyStore. Like the repository it takes the
// tenant from ctx and refuses a call without one.
type memStore struct {
	mu     sync.Mutex
	rows   map[tenant.ID]WrappedKey
	err    error
	putErr error // returned by PutTenantKey only
	calls  int
}

func newMemStore() *memStore { return &memStore{rows: map[tenant.ID]WrappedKey{}} }

func (s *memStore) tenant(ctx context.Context) (tenant.ID, error) {
	id, ok := tenant.IDFrom(ctx)
	if !ok {
		return tenant.ID{}, tenant.ErrNoTenant
	}
	return id, nil
}

func (s *memStore) TenantKey(ctx context.Context) (WrappedKey, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return WrappedKey{}, false, s.err
	}
	id, err := s.tenant(ctx)
	if err != nil {
		return WrappedKey{}, false, err
	}
	row, ok := s.rows[id]
	return row, ok, nil
}

func (s *memStore) PutTenantKey(ctx context.Context, key WrappedKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return s.err
	}
	if s.putErr != nil {
		return s.putErr
	}
	id, err := s.tenant(ctx)
	if err != nil {
		return err
	}
	if _, ok := s.rows[id]; !ok {
		if key.CreatedAt.IsZero() {
			key.CreatedAt = time.Now()
		}
		s.rows[id] = key
	}
	return nil
}

func (s *memStore) MarkTenantKeyDestroyed(ctx context.Context, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return s.err
	}
	id, err := s.tenant(ctx)
	if err != nil {
		return err
	}
	if row, ok := s.rows[id]; ok && row.DestroyedAt == nil {
		row.DestroyedAt = &at
		s.rows[id] = row
	}
	return nil
}

func (s *memStore) row(id tenant.ID) (WrappedKey, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[id]
	return row, ok
}

func (s *memStore) set(id tenant.ID, row WrappedKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[id] = row
}

func (s *memStore) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func newTestOpenBao(t *testing.T, fake *openbaotest.Transit, store WrappedKeyStore, clock *fakeClock) *openBaoProvider {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeTokenFile(t, tokenFile, fake.Token())
	p, err := NewOpenBaoProvider(OpenBaoConfig{Addr: fake.URL(), Mount: "transit", TokenFile: tokenFile, Now: clock.now}, store)
	if err != nil {
		t.Fatal(err)
	}
	return p.(*openBaoProvider)
}

// noID fails when err's text names the tenant.
func noID(t *testing.T, err error, ids ...tenant.ID) {
	t.Helper()
	if err == nil {
		return
	}
	for _, id := range ids {
		if strings.Contains(err.Error(), id.String()) {
			t.Fatalf("error %q names the tenant", err)
		}
	}
}

func TestOpenBaoCreateThenDataKey(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newMemStore()
	p := newTestOpenBao(t, fake, store, newFakeClock())
	ctx := t.Context()
	a := tenant.NewID()

	if err := p.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	row, ok := store.row(a)
	if !ok || row.TransitKey != TransitKeyName(a) || !strings.HasPrefix(row.Ciphertext, "vault:v1:") || row.DestroyedAt != nil {
		t.Fatalf("stored row = %+v, %t", row, ok)
	}
	k, err := p.DataKey(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if k.Version() != 1 {
		t.Fatalf("Version = %d, want 1", k.Version())
	}
	first := keyBytes(t, k)
	if first == ([32]byte{}) {
		t.Fatal("data key is all zero")
	}
	if err := p.Create(ctx, a); err != nil {
		t.Fatalf("second Create = %v", err)
	}
	if again, _ := store.row(a); again.Ciphertext != row.Ciphertext {
		t.Fatal("second Create replaced the wrapped key")
	}
	if fake.Calls("datakey") != 1 {
		t.Fatalf("datakey calls = %d, want 1", fake.Calls("datakey"))
	}
	p.Forget(a)
	k, err = p.DataKey(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if keyBytes(t, k) != first {
		t.Fatal("a fresh unwrap returned another key")
	}
}

func TestOpenBaoTenantsHaveDistinctKeys(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	p := newTestOpenBao(t, fake, newMemStore(), newFakeClock())
	ctx := t.Context()
	a, b := tenant.NewID(), tenant.NewID()
	for _, id := range []tenant.ID{a, b} {
		if err := p.Create(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	ka, err := p.DataKey(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := p.DataKey(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if keyBytes(t, ka) == keyBytes(t, kb) {
		t.Fatal("tenants A and B share a data key")
	}
	if !fake.KeyExists(TransitKeyName(a)) || !fake.KeyExists(TransitKeyName(b)) {
		t.Fatal("Transit lacks a tenant key")
	}
}

func TestOpenBaoCachedKeySurvivesOutage(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	clock := newFakeClock()
	p := newTestOpenBao(t, fake, newMemStore(), clock)
	ctx := t.Context()
	a, b := tenant.NewID(), tenant.NewID()
	for _, id := range []tenant.ID{a, b} {
		if err := p.Create(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	k, err := p.DataKey(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	want := keyBytes(t, k)
	fake.SetDown(true)

	clock.advance(3*time.Hour + 59*time.Minute)
	k, err = p.DataKey(ctx, a)
	if err != nil {
		t.Fatalf("DataKey(A) at +3h59m during the outage = %v", err)
	}
	if keyBytes(t, k) != want {
		t.Fatal("cached key changed")
	}
	waitFor(t, func() bool { return !p.cache.refreshing(a) })

	clock.advance(time.Minute)
	_, err = p.DataKey(ctx, a)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("DataKey(A) at +4h = %v, want ErrUnavailable", err)
	}
	noID(t, err, a)
	_, err = p.DataKey(ctx, b)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("cold DataKey(B) = %v, want ErrUnavailable", err)
	}
	noID(t, err, b)
}

func TestOpenBaoDestroy(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newMemStore()
	p := newTestOpenBao(t, fake, store, newFakeClock())
	ctx := t.Context()
	a, b := tenant.NewID(), tenant.NewID()
	for _, id := range []tenant.ID{a, b} {
		if err := p.Create(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	ka, err := p.DataKey(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := p.DataKey(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	wantB := keyBytes(t, kb)

	if err := p.Destroy(ctx, a); err != nil {
		t.Fatal(err)
	}
	if row, _ := store.row(a); row.DestroyedAt == nil {
		t.Fatal("Destroy did not mark the row destroyed")
	}
	if fake.KeyExists(TransitKeyName(a)) {
		t.Fatal("Transit still holds A's key")
	}
	if err := ka.With(func(*[32]byte) error { return nil }); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("A's held key after Destroy = %v, want ErrUnavailable", err)
	}
	decrypts := fake.Calls("decrypt")
	_, err = p.DataKey(ctx, a)
	if !errors.Is(err, ErrDestroyed) {
		t.Fatalf("DataKey(A) after Destroy = %v, want ErrDestroyed", err)
	}
	noID(t, err, a)
	if fake.Calls("decrypt") != decrypts {
		t.Fatal("DataKey on a destroyed row called decrypt")
	}
	kb, err = p.DataKey(ctx, b)
	if err != nil || keyBytes(t, kb) != wantB {
		t.Fatalf("DataKey(B) after Destroy(A) = %v", err)
	}
	if err := p.Destroy(ctx, a); err != nil {
		t.Fatalf("second Destroy = %v", err)
	}
	if err := p.Create(ctx, a); !errors.Is(err, ErrDestroyed) {
		t.Fatalf("Create after Destroy = %v, want ErrDestroyed", err)
	}

	// A tenant with no row still loses its Transit key by name.
	c := tenant.NewID()
	if err := p.transit.createKey(ctx, TransitKeyName(c)); err != nil {
		t.Fatal(err)
	}
	if err := p.Destroy(ctx, c); err != nil {
		t.Fatalf("Destroy without a row = %v", err)
	}
	if fake.KeyExists(TransitKeyName(c)) {
		t.Fatal("Destroy without a row left the Transit key")
	}
}

func TestOpenBaoDestroyOutage(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newMemStore()
	p := newTestOpenBao(t, fake, store, newFakeClock())
	ctx := t.Context()
	a := tenant.NewID()
	if err := p.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	k, err := p.DataKey(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	fake.SetDown(true)
	err = p.Destroy(ctx, a)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Destroy during an outage = %v, want ErrUnavailable", err)
	}
	noID(t, err, a)
	if row, _ := store.row(a); row.DestroyedAt == nil {
		t.Fatal("Destroy during an outage did not mark the row first")
	}
	if err := k.With(func(*[32]byte) error { return nil }); !errors.Is(err, ErrUnavailable) {
		t.Fatal("a marked tenant kept its cached key")
	}
	if _, err := p.DataKey(ctx, a); !errors.Is(err, ErrDestroyed) {
		t.Fatalf("DataKey after a partial Destroy = %v, want ErrDestroyed", err)
	}
	fake.SetDown(false)
	if err := p.Destroy(ctx, a); err != nil {
		t.Fatalf("retried Destroy = %v", err)
	}
	if fake.KeyExists(TransitKeyName(a)) {
		t.Fatal("retried Destroy left the Transit key")
	}
}

func TestOpenBaoRestoredRowAfterDestroy(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newMemStore()
	p := newTestOpenBao(t, fake, store, newFakeClock())
	ctx := t.Context()
	a := tenant.NewID()
	if err := p.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	backup, _ := store.row(a)
	if err := p.Destroy(ctx, a); err != nil {
		t.Fatal(err)
	}
	store.set(a, backup) // a restored backup: the row without destroyed_at
	p.Forget(a)
	_, err := p.DataKey(ctx, a)
	if !errors.Is(err, ErrDestroyed) {
		t.Fatalf("DataKey on a restored row = %v, want ErrDestroyed", err)
	}
	noID(t, err, a)
}

func TestOpenBaoSwappedWrappedKey(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newMemStore()
	p := newTestOpenBao(t, fake, store, newFakeClock())
	ctx := t.Context()
	a, b := tenant.NewID(), tenant.NewID()
	for _, id := range []tenant.ID{a, b} {
		if err := p.Create(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	rowA, _ := store.row(a)
	rowB, _ := store.row(b)
	rowA.Ciphertext = rowB.Ciphertext
	store.set(a, rowA)
	_, err := p.DataKey(ctx, a)
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("DataKey with B's wrapped key in A's row = %v, want ErrCorrupt", err)
	}
	noID(t, err, a, b)

	// A row naming another tenant's Transit key is corrupt without a call.
	rowA.TransitKey = rowB.TransitKey
	store.set(a, rowA)
	decrypts := fake.Calls("decrypt")
	if _, err := p.DataKey(ctx, a); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("DataKey with B's key name in A's row = %v, want ErrCorrupt", err)
	}
	if fake.Calls("decrypt") != decrypts {
		t.Fatal("a row naming another tenant's key reached decrypt")
	}
}

func TestOpenBaoUnprovisioned(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	p := newTestOpenBao(t, fake, newMemStore(), newFakeClock())
	a := tenant.NewID()
	_, err := p.DataKey(t.Context(), a)
	if !errors.Is(err, ErrNotProvisioned) {
		t.Fatalf("DataKey without a row = %v, want ErrNotProvisioned", err)
	}
	noID(t, err, a)
	if fake.Calls("decrypt") != 0 {
		t.Fatal("DataKey without a row called decrypt")
	}
}

func TestOpenBaoStoreErrorIsUnavailable(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newMemStore()
	p := newTestOpenBao(t, fake, store, newFakeClock())
	a := tenant.NewID()
	store.setErr(errors.New("connection refused"))
	if _, err := p.DataKey(t.Context(), a); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("DataKey with the store down = %v, want ErrUnavailable", err)
	}
	if err := p.Create(t.Context(), a); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Create with the store down = %v, want ErrUnavailable", err)
	}
}

func TestOpenBaoDestroyedRecheck(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newMemStore()
	clock := newFakeClock()
	p := newTestOpenBao(t, fake, store, clock)
	ctx := t.Context()
	a := tenant.NewID()
	if err := p.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	k, err := p.DataKey(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	// Another process destroys A: only the row changes here.
	row, _ := store.row(a)
	at := clock.now()
	row.DestroyedAt = &at
	store.set(a, row)

	clock.advance(30 * time.Second)
	if _, err := p.DataKey(ctx, a); err != nil {
		t.Fatalf("hit before DestroyedRecheck = %v, want the cached key", err)
	}
	clock.advance(31 * time.Second)
	_, err = p.DataKey(ctx, a)
	if !errors.Is(err, ErrDestroyed) {
		t.Fatalf("hit at +61s = %v, want ErrDestroyed", err)
	}
	noID(t, err, a)
	if err := k.With(func(*[32]byte) error { return nil }); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("held key after the recheck = %v, want ErrUnavailable (slot wiped)", err)
	}
}

// TestOpenBaoDestroyDuringUnwrapLoadsFresh pins the Task 2 carry: Destroy while
// an unwrap is in flight, then DataKey reports ErrDestroyed at once instead of
// joining the evicted flight.
func TestOpenBaoDestroyDuringUnwrapLoadsFresh(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newMemStore()
	p := newTestOpenBao(t, fake, store, newFakeClock())
	ctx := t.Context()
	a := tenant.NewID()
	if err := p.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	entered := make(chan struct{})
	var hooked atomic.Bool
	unwrap := p.cache.unwrap
	p.cache.unwrap = func(ctx context.Context, id tenant.ID) ([32]byte, uint64, *[32]byte, uint64, error) {
		if hooked.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
		return unwrap(ctx, id)
	}
	first := make(chan error, 1)
	go func() {
		_, err := p.DataKey(ctx, a)
		first <- err
	}()
	<-entered
	if err := p.Destroy(ctx, a); err != nil {
		t.Fatal(err)
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := p.DataKey(bounded, a)
	close(release)
	if !errors.Is(err, ErrDestroyed) {
		t.Fatalf("DataKey after Destroy during an unwrap = %v, want ErrDestroyed (not a wait on the evicted flight)", err)
	}
	if err := <-first; err == nil {
		t.Fatal("the evicted flight installed a key")
	}
}

func TestNewOpenBaoProviderValidates(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeTokenFile(t, tokenFile, fake.Token())
	if _, err := NewOpenBaoProvider(OpenBaoConfig{Addr: fake.URL(), Mount: "transit", TokenFile: tokenFile}, nil); err == nil {
		t.Fatal("NewOpenBaoProvider accepted a nil store")
	}
	if _, err := NewOpenBaoProvider(OpenBaoConfig{Mount: "transit", TokenFile: tokenFile}, newMemStore()); err == nil {
		t.Fatal("NewOpenBaoProvider accepted no address")
	}
}

func TestTenantDataKeyAAD(t *testing.T) {
	id, err := tenant.ParseID("0b9c3f1e-7a2d-4c5b-9e8f-1a2b3c4d5e6f")
	if err != nil {
		t.Fatal(err)
	}
	got := tenantKeyAAD(id)
	want := append([]byte{0, 0, 0, 26}, "Plainpost.TenantDataKey.v1"...)
	want = append(want, 0, 0, 0, 16, 0x0b, 0x9c, 0x3f, 0x1e, 0x7a, 0x2d, 0x4c, 0x5b, 0x9e, 0x8f, 0x1a, 0x2b, 0x3c, 0x4d, 0x5e, 0x6f)
	if string(got) != string(want) {
		t.Fatalf("aad = %x, want %x", got, want)
	}
}

// TestOpenBaoRecheckFailsClosed: a store blip during the destroyed recheck
// keeps the cached key, but a key whose row was last read more than
// 5 × DestroyedRecheck ago is forgotten and reported unavailable.
func TestOpenBaoRecheckFailsClosed(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newMemStore()
	clock := newFakeClock()
	p := newTestOpenBao(t, fake, store, clock)
	ctx := t.Context()
	a := tenant.NewID()
	if err := p.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	k, err := p.DataKey(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	store.setErr(errors.New("connection refused"))
	clock.advance(DestroyedRecheck + time.Second)
	if _, err := p.DataKey(ctx, a); err != nil {
		t.Fatalf("hit during a brief store blip = %v, want the cached key", err)
	}
	clock.advance(5*DestroyedRecheck - DestroyedRecheck) // 5 × DestroyedRecheck + 1 s since the last good read
	_, err = p.DataKey(ctx, a)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("hit past the verification bound = %v, want ErrUnavailable", err)
	}
	noID(t, err, a)
	if err := k.With(func(*[32]byte) error { return nil }); !errors.Is(err, ErrUnavailable) {
		t.Fatal("the unverified key was not forgotten")
	}
	store.setErr(nil)
	if _, err := p.DataKey(ctx, a); err != nil {
		t.Fatalf("DataKey once the store is back = %v", err)
	}

	// A successful recheck renews the bound.
	for range 10 {
		clock.advance(DestroyedRecheck)
		if _, err := p.DataKey(ctx, a); err != nil {
			t.Fatalf("hit after a good recheck = %v", err)
		}
	}
}

// TestOpenBaoRefreshSeeingDestroyedEvicts: a background refresh that finds the
// row destroyed drops the cached key at once.
func TestOpenBaoRefreshSeeingDestroyedEvicts(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newMemStore()
	clock := newFakeClock()
	p := newTestOpenBao(t, fake, store, clock)
	ctx := t.Context()
	a := tenant.NewID()
	if err := p.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	k, err := p.DataKey(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	refreshed := make(chan tenant.ID, 1)
	p.cache.refreshDone = func(id tenant.ID) { refreshed <- id }
	// Keep the destroyed-state recheck current without a cache hit before
	// 3h: the refresh age is drawn in [3/4 RefreshAfter, RefreshAfter], so
	// any earlier hit could start (and settle) the refresh before the row
	// changes. The last verified read is at 2h59m30s, so only the refresh can
	// see the change.
	clock.advance(RefreshAfter - 30*time.Second)
	p.markVerified(a)
	row, _ := store.row(a)
	at := clock.now()
	row.DestroyedAt = &at
	store.set(a, row)
	clock.advance(30 * time.Second) // 3h: the hit starts a refresh, no recheck due
	if _, err := p.DataKey(ctx, a); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-refreshed:
		if id != a {
			t.Fatal("refresh ran for another tenant")
		}
	case <-ctx.Done():
		t.Fatal("the 3h hit started no refresh")
	}
	if err := k.With(func(*[32]byte) error { return nil }); err == nil {
		t.Fatal("a refresh that saw the row destroyed kept the cached key")
	}
	p.cache.mu.Lock()
	_, cached := p.cache.entries[a]
	p.cache.mu.Unlock()
	if cached {
		t.Fatal("the destroyed entry is still cached")
	}
}

func TestOpenBaoPermanentStoreRefusalIsCorrupt(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newMemStore()
	p := newTestOpenBao(t, fake, store, newFakeClock())
	a := tenant.NewID()
	store.putErr = fmt.Errorf("store tenant key: %w", ErrCorrupt)
	err := p.Create(t.Context(), a)
	if !errors.Is(err, ErrCorrupt) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("Create with a refused row = %v, want ErrCorrupt and not ErrUnavailable", err)
	}
	store.putErr = errors.New("connection reset")
	if err := p.Create(t.Context(), a); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Create with a store connection error = %v, want ErrUnavailable", err)
	}
}

// hangingStore is a memStore whose TenantKey, once hang is set, blocks until
// its context ends, as a read waiting for a pool connection would.
type hangingStore struct {
	*memStore
	hang     atomic.Bool
	deadline chan time.Duration
}

func (s *hangingStore) TenantKey(ctx context.Context) (WrappedKey, bool, error) {
	if !s.hang.Load() {
		return s.memStore.TenantKey(ctx)
	}
	left := time.Duration(-1)
	if deadline, ok := ctx.Deadline(); ok {
		left = time.Until(deadline)
	}
	select {
	case s.deadline <- left:
	default:
	}
	<-ctx.Done()
	return WrappedKey{}, false, ctx.Err()
}

// The destroyed-state recheck is bounded by recheckTimeout whatever the
// caller's context: a read stuck behind an exhausted pool returns the cached
// key (tolerated up to verifiedBound) instead of hanging the caller.
func TestOpenBaoDestroyedRecheckIsBounded(t *testing.T) {
	if recheckTimeout != 2*time.Second {
		t.Fatalf("recheckTimeout = %v, want 2s", recheckTimeout)
	}
	saved := recheckTimeout
	recheckTimeout = 50 * time.Millisecond
	t.Cleanup(func() { recheckTimeout = saved })
	fake := openbaotest.NewTransit(t)
	store := &hangingStore{memStore: newMemStore(), deadline: make(chan time.Duration, 1)}
	clock := newFakeClock()
	p := newTestOpenBao(t, fake, store, clock)
	ctx := context.WithoutCancel(t.Context()) // no deadline of its own
	a := tenant.NewID()
	if err := p.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := p.DataKey(ctx, a); err != nil {
		t.Fatal(err)
	}
	store.hang.Store(true)
	clock.advance(DestroyedRecheck)
	done := make(chan error, 1)
	go func() {
		_, err := p.DataKey(ctx, a)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("DataKey with a stuck recheck = %v, want the cached key", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DataKey hung on the destroyed-state recheck")
	}
	if left := <-store.deadline; left < 0 || left > recheckTimeout {
		t.Fatalf("recheck deadline in %v, want within %v", left, recheckTimeout)
	}
}
