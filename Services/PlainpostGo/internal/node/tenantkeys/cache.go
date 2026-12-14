package tenantkeys

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// refreshTimeout bounds one background refresh, and loadTimeout one unwrap on
// a miss. refreshRetry is the wait after a failed refresh before the next.
const (
	refreshTimeout = 5 * time.Second
	loadTimeout    = 5 * time.Second
	refreshRetry   = time.Minute
	// sweepEvery is how often expired entries are evicted when no get
	// touches them, so a key outlives ttl by at most this much.
	sweepEvery = time.Minute
)

// unwrapFunc loads a tenant's key. The cache copies the returned key into a
// slot and wipes current and *previous. previous is nil when there is none.
type unwrapFunc func(ctx context.Context, id tenant.ID) (current [32]byte, version uint64, previous *[32]byte, previousVersion uint64, err error)

// cache keeps unwrapped tenant keys in arena slots. A hit younger than its
// entry's refresh age (drawn in [3/4 refreshAfter, refreshAfter] at each load,
// so the keys a process loaded together are not all refreshed in the same
// minute) returns at once; an older one also starts one background
// refresh, and a failed refresh keeps the entry and waits refreshRetry before
// the next. A hit at or past ttl is evicted and treated as a miss, and a sweep
// that runs every sweepEvery while the cache holds entries evicts the expired
// ones nobody asks for. ttl 0 never expires, never refreshes and never sweeps. Concurrent misses for one tenant share one
// unwrap, which runs detached from every caller's cancellation.
//
// Lock order: c.mu is never held while taking a slot lock. Slots are released
// (wiped under their write lock) only after c.mu is unlocked, because With
// holds a slot's read lock for as long as its fn runs.
type cache struct {
	unwrap       unwrapFunc
	ttl          time.Duration
	refreshAfter time.Duration
	sweepEvery   time.Duration
	now          func() time.Time

	mu      sync.Mutex
	entries map[tenant.ID]*entry
	flights map[tenant.ID]*flight
	// sweepTimer is armed while entries is non-empty (ttl > 0 only).
	sweepTimer *time.Timer
	// refreshDone, when set (tests only), runs at the end of every
	// background refresh, after its entry is settled and slots released.
	refreshDone func(tenant.ID)
}

// entry.key is immutable; a changed key replaces the whole entry.
type entry struct {
	key         DataKey
	loadedAt    time.Time
	refreshAge  time.Duration // the age at which a hit starts a refresh
	refreshing  bool
	nextRefresh time.Time // zero, or the earliest retry after a failed refresh
}

type flight struct {
	done    chan struct{}
	key     DataKey
	err     error
	evicted bool
}

func newCache(unwrap unwrapFunc, ttl, refreshAfter time.Duration, now func() time.Time) *cache {
	if now == nil {
		now = time.Now
	}
	return &cache{
		unwrap:       unwrap,
		ttl:          ttl,
		refreshAfter: refreshAfter,
		sweepEvery:   sweepEvery,
		now:          now,
		entries:      map[tenant.ID]*entry{},
		flights:      map[tenant.ID]*flight{},
	}
}

// drawRefreshAge is a loaded entry's refresh age: refreshAfter less up to a
// quarter of it.
func (c *cache) drawRefreshAge() time.Duration {
	if c.refreshAfter <= 0 {
		return 0
	}
	return c.refreshAfter - rand.N(c.refreshAfter/4+1)
}

func (c *cache) get(ctx context.Context, id tenant.ID) (DataKey, error) {
	var expired DataKey
	c.mu.Lock()
	if e, ok := c.entries[id]; ok {
		now := c.now()
		age := now.Sub(e.loadedAt)
		if c.ttl <= 0 || age < c.ttl {
			if c.ttl > 0 && c.refreshAfter > 0 && age >= e.refreshAge && !e.refreshing && !now.Before(e.nextRefresh) {
				e.refreshing = true
				go c.refresh(tenant.WithID(context.WithoutCancel(ctx), id), id, e)
			}
			key := e.key
			c.mu.Unlock()
			return key, nil
		}
		delete(c.entries, id)
		expired = e.key
	}
	f, ok := c.flights[id]
	if !ok {
		f = &flight{done: make(chan struct{})}
		c.flights[id] = f
		go c.fly(tenant.WithID(context.WithoutCancel(ctx), id), id, f)
	}
	c.mu.Unlock()
	releaseKey(expired)
	select {
	case <-f.done:
		return f.key, f.err
	case <-ctx.Done():
		return DataKey{}, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
	}
}

// fly runs one shared unwrap on a detached context that keeps the tenant, so
// a cancelled caller does not fail the others, and installs the result unless
// the tenant was evicted meanwhile.
func (c *cache) fly(ctx context.Context, id tenant.ID, f *flight) {
	ctx, cancel := context.WithTimeout(ctx, loadTimeout)
	defer cancel()
	key, err := c.load(ctx, id)
	var stale DataKey
	c.mu.Lock()
	if c.flights[id] == f {
		delete(c.flights, id)
	}
	if err == nil && f.evicted {
		stale, key, err = key, DataKey{}, ErrUnavailable
	}
	if err == nil {
		c.entries[id] = &entry{key: key, loadedAt: c.now(), refreshAge: c.drawRefreshAge()}
		c.armSweepLocked()
	}
	f.key, f.err = key, err
	c.mu.Unlock()
	releaseKey(stale)
	close(f.done)
}

// refresh unwraps again on a detached context that keeps the tenant. A
// refresh that reports ErrDestroyed or ErrNotProvisioned evicts the entry. An
// unchanged key keeps its slots, so DataKeys already handed out stay valid; a
// changed key replaces the entry and wipes the old slots. Slot work (compare,
// store, release) happens outside c.mu.
func (c *cache) refresh(ctx context.Context, id tenant.ID, e *entry) {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	current, version, previous, previousVersion, err := c.unwrap(ctx, id)
	defer wipe32(&current)
	if previous != nil {
		defer wipe32(previous)
	}
	var replacement DataKey
	same := false
	if err == nil {
		same = sameKey(e.key, &current, version, previous, previousVersion)
		if !same {
			replacement, err = storeKey(&current, version, previous, previousVersion)
		}
	}
	var stale DataKey
	c.mu.Lock()
	e.refreshing = false
	switch {
	case err != nil && (errors.Is(err, ErrDestroyed) || errors.Is(err, ErrNotProvisioned)):
		// The key is gone for good: drop it now instead of backing off.
		if c.entries[id] == e {
			delete(c.entries, id)
			stale = e.key
		}
	case err != nil:
		e.nextRefresh = c.now().Add(refreshRetry)
	case c.entries[id] != e:
		stale = replacement
	case same:
		e.loadedAt, e.refreshAge, e.nextRefresh = c.now(), c.drawRefreshAge(), time.Time{}
	default:
		stale = e.key
		c.entries[id] = &entry{key: replacement, loadedAt: c.now(), refreshAge: c.drawRefreshAge()}
	}
	c.mu.Unlock()
	releaseKey(stale)
	if c.refreshDone != nil {
		c.refreshDone(id)
	}
}

func (c *cache) load(ctx context.Context, id tenant.ID) (DataKey, error) {
	current, version, previous, previousVersion, err := c.unwrap(ctx, id)
	defer wipe32(&current)
	if previous != nil {
		defer wipe32(previous)
	}
	if err != nil {
		return DataKey{}, err
	}
	return storeKey(&current, version, previous, previousVersion)
}

// evict wipes the tenant's slots and invalidates every DataKey handed out for
// it. An unwrap in flight for the tenant installs nothing, and is dropped so
// the next get starts a fresh unwrap instead of joining it. The entry becomes
// unreachable under c.mu; the wipe waits for any running With after that.
func (c *cache) evict(id tenant.ID) {
	var stale DataKey
	c.mu.Lock()
	if e, ok := c.entries[id]; ok {
		delete(c.entries, id)
		stale = e.key
	}
	if f, ok := c.flights[id]; ok {
		f.evicted = true
		delete(c.flights, id)
	}
	c.mu.Unlock()
	releaseKey(stale)
}

// armSweepLocked starts the sweep timer unless it runs already. c.mu is held.
func (c *cache) armSweepLocked() {
	if c.ttl <= 0 || c.sweepTimer != nil || len(c.entries) == 0 {
		return
	}
	c.sweepTimer = time.AfterFunc(c.sweepEvery, c.sweepTick)
}

// sweepTick is the timer's callback: it sweeps, then re-arms while entries
// remain, so an empty cache runs no timer.
func (c *cache) sweepTick() {
	c.sweep()
	c.mu.Lock()
	c.sweepTimer = nil
	c.armSweepLocked()
	c.mu.Unlock()
}

// sweep evicts every entry at or past ttl, as an expired get would. Slots are
// released after c.mu is unlocked (the lock-order rule).
func (c *cache) sweep() {
	if c.ttl <= 0 {
		return
	}
	var stale []DataKey
	c.mu.Lock()
	now := c.now()
	for id, e := range c.entries {
		if now.Sub(e.loadedAt) >= c.ttl {
			delete(c.entries, id)
			stale = append(stale, e.key)
		}
	}
	c.mu.Unlock()
	for _, key := range stale {
		releaseKey(key)
	}
}

// refreshing reports whether a background refresh is running for id (tests).
func (c *cache) refreshing(id tenant.ID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[id]
	return ok && e.refreshing
}

func storeKey(current *[32]byte, version uint64, previous *[32]byte, previousVersion uint64) (DataKey, error) {
	if version == 0 || (previous != nil && (previousVersion == 0 || previousVersion == version)) {
		return DataKey{}, ErrCorrupt
	}
	slot, err := keyArena.allocate()
	if err != nil {
		return DataKey{}, err
	}
	key := DataKey{version: version, slot: slot}
	key.generation = key.slot.store(current)
	if previous != nil {
		previousSlot, err := keyArena.allocate()
		if err != nil {
			releaseKey(key)
			return DataKey{}, err
		}
		key.previousVersion = previousVersion
		key.previous = previousSlot
		key.previousGeneration = key.previous.store(previous)
	}
	return key, nil
}

func releaseKey(key DataKey) {
	if key.slot != nil {
		keyArena.release(key.slot)
	}
	if key.previous != nil {
		keyArena.release(key.previous)
	}
}

func sameKey(key DataKey, current *[32]byte, version uint64, previous *[32]byte, previousVersion uint64) bool {
	if key.version != version || (key.previous != nil) != (previous != nil) {
		return false
	}
	if previous != nil && key.previousVersion != previousVersion {
		return false
	}
	same := key.With(func(k *[32]byte) error {
		if !constantTimeEqual(k, current) {
			return ErrCorrupt
		}
		return nil
	}) == nil
	if same && previous != nil {
		prev, _ := key.Previous()
		same = prev.With(func(k *[32]byte) error {
			if !constantTimeEqual(k, previous) {
				return ErrCorrupt
			}
			return nil
		}) == nil
	}
	return same
}

func constantTimeEqual(a, b *[32]byte) bool {
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

const (
	// slotSize is one data key and the one key derived from it.
	slotSize      = 64
	arenaSize     = 64 << 10
	slotsPerArena = arenaSize / slotSize
)

// slot is one 64-byte cell in an arena: the data key, then the key derived
// from it (see DataKey.WithDerived). gen changes on every release, so a
// DataKey taken before the release no longer matches. derivedLabel is empty
// while derived holds nothing.
type slot struct {
	mu           sync.RWMutex
	gen          uint64
	key          *[32]byte
	derived      *[32]byte
	derivedLabel string
}

func (s *slot) with(gen uint64, fn func(key *[32]byte) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.gen != gen {
		return ErrUnavailable
	}
	return fn(s.key)
}

// withDerived calls fn with the key derive computes from the slot's key for
// label, deriving it on first use under the write lock. A derivation for
// another label replaces the cell's contents.
func (s *slot) withDerived(gen uint64, label string, derive func(key, out *[32]byte) error, fn func(derived *[32]byte) error) error {
	s.mu.RLock()
	if s.gen != gen {
		s.mu.RUnlock()
		return ErrUnavailable
	}
	if s.derivedLabel == label {
		defer s.mu.RUnlock()
		return fn(s.derived)
	}
	s.mu.RUnlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != gen {
		return ErrUnavailable
	}
	if s.derivedLabel != label {
		s.derivedLabel = ""
		if err := derive(s.key, s.derived); err != nil {
			wipe32(s.derived)
			return err
		}
		s.derivedLabel = label
	}
	return fn(s.derived)
}

// arenas hands out key slots from 64 KiB arenas, mapping a further arena when
// every slot is taken. Arenas are never unmapped, except one refused because it
// could not be locked (requireLocked).
type arenas struct {
	mu        sync.Mutex
	free      []*slot
	count     int
	allLocked bool
	// unlocked counts the arenas in use that are not locked, and refused the
	// arenas mapped and given back because requireLocked was set (both are
	// exported by KeyMemoryMetrics).
	unlocked, refused int
	// requireLocked refuses to hand out a slot of an arena that could not be
	// locked (RequireLockedKeyMemory; a production OpenBao Node).
	requireLocked bool
	// warned is set once the key_memory_unlocked line was logged.
	warned bool
	// mapArena and unmapArena are the platform's (test seams).
	mapArena   func() ([]byte, bool)
	unmapArena func([]byte)
}

// keyArena is the process-wide slot pool shared by every provider.
var keyArena = &arenas{allLocked: true}

// ErrKeyMemoryUnlocked is storeKey's refusal when a further key arena could not
// be mlocked (or excluded from core dumps) and RequireLockedKeyMemory is set:
// the tenant's key is not loaded, so its activation fails visibly instead of
// keeping the key in swappable memory.
var ErrKeyMemoryUnlocked = errors.New("tenant key memory cannot be locked; raise RLIMIT_MEMLOCK")

// RequireLockedKeyMemory makes every later key slot come from a locked arena:
// a slot of an arena that could not be locked is refused (ErrKeyMemoryUnlocked).
// A production OpenBao Node sets it once its first arena locked.
func RequireLockedKeyMemory(required bool) {
	keyArena.mu.Lock()
	defer keyArena.mu.Unlock()
	keyArena.requireLocked = required
}

// KeyMemoryMetrics is the key arenas' state in Prometheus text format: the
// arenas mapped and how many of them are not locked, and the arenas refused
// because they could not be locked. Tenant-free.
func KeyMemoryMetrics() []byte {
	keyArena.mu.Lock()
	count, unlocked, refused := keyArena.count, keyArena.unlocked, keyArena.refused
	keyArena.mu.Unlock()
	return fmt.Appendf(nil, ""+
		"# HELP plainpost_node_key_arenas Tenant key arenas mapped in this process.\n# TYPE plainpost_node_key_arenas gauge\nplainpost_node_key_arenas %d\n"+
		"# HELP plainpost_node_key_arenas_unlocked Tenant key arenas in use that are not mlocked or not excluded from core dumps.\n# TYPE plainpost_node_key_arenas_unlocked gauge\nplainpost_node_key_arenas_unlocked %d\n"+
		"# HELP plainpost_node_key_arenas_refused_total Tenant key arenas refused because they could not be locked (production).\n# TYPE plainpost_node_key_arenas_refused_total counter\nplainpost_node_key_arenas_refused_total %d\n",
		count, unlocked, refused)
}

func (a *arenas) growLocked() error {
	mapper, unmapper := mapArena, unmapArena
	if a.mapArena != nil {
		mapper, unmapper = a.mapArena, a.unmapArena
	}
	mem, locked := mapper()
	if !locked {
		if !a.warned {
			a.warned = true
			slog.Warn("node key memory: a key arena could not be locked; raise RLIMIT_MEMLOCK", "code", "key_memory_unlocked", "arena", a.count+1, "refused", a.requireLocked, "reason", memlockLimitReason())
		}
		if a.requireLocked {
			a.refused++
			if unmapper != nil {
				unmapper(mem)
			}
			return ErrKeyMemoryUnlocked
		}
		a.allLocked = false
		a.unlocked++
	}
	a.count++
	// Push in reverse so slots are handed out in address order.
	for i := slotsPerArena - 1; i >= 0; i-- {
		cell := mem[i*slotSize : (i+1)*slotSize]
		a.free = append(a.free, &slot{key: (*[32]byte)(cell[:32]), derived: (*[32]byte)(cell[32:])})
	}
	return nil
}

// allocate returns a wiped slot from the pool, mapping a new arena if needed.
// It fails only when that arena could not be locked and requireLocked is set.
func (a *arenas) allocate() (*slot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.free) == 0 {
		if err := a.growLocked(); err != nil {
			return nil, err
		}
	}
	s := a.free[len(a.free)-1]
	a.free = a.free[:len(a.free)-1]
	return s, nil
}

// release wipes the slot (its data key and derived key), bumps its
// generation and returns it to the pool.
func (a *arenas) release(s *slot) {
	s.mu.Lock()
	wipe32(s.key)
	wipe32(s.derived)
	s.derivedLabel = ""
	s.gen++
	s.mu.Unlock()
	a.mu.Lock()
	a.free = append(a.free, s)
	a.mu.Unlock()
}

// store copies key into s and returns the generation a DataKey must carry.
func (s *slot) store(key *[32]byte) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	*s.key = *key
	return s.gen
}

// arenaLocked reports whether every key arena mapped so far is mlocked (and,
// on Linux, excluded from core dumps). It maps the first arena if none exists,
// so startup can check it before any key is loaded.
func arenaLocked() bool {
	keyArena.mu.Lock()
	defer keyArena.mu.Unlock()
	if keyArena.count == 0 {
		if err := keyArena.growLocked(); err != nil {
			return false
		}
	}
	return keyArena.allLocked
}
