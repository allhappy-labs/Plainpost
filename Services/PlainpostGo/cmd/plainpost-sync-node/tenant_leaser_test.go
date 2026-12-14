package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// fakeLeaserClock is a manual clock. Advance fires due AfterFunc callbacks
// synchronously, in deadline order, at their own instants.
type fakeLeaserClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeLeaserTimer
	// afters, when set, receives the delay of every After call, so a test
	// knows Run is waiting before it advances the clock.
	afters chan time.Duration
}

type fakeLeaserTimer struct {
	at      time.Time
	fire    func()
	channel chan time.Time
	stopped bool
}

func newFakeLeaserClock() *fakeLeaserClock {
	return &fakeLeaserClock{now: time.Unix(1_900_000_000, 0)}
}

func (clock *fakeLeaserClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *fakeLeaserClock) AfterFunc(delay time.Duration, fire func()) func() bool {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	timer := &fakeLeaserTimer{at: clock.now.Add(delay), fire: fire}
	clock.timers = append(clock.timers, timer)
	return func() bool {
		clock.mu.Lock()
		defer clock.mu.Unlock()
		active := !timer.stopped
		timer.stopped = true
		return active
	}
}

func (clock *fakeLeaserClock) After(delay time.Duration) <-chan time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	timer := &fakeLeaserTimer{at: clock.now.Add(delay), channel: make(chan time.Time, 1)}
	clock.timers = append(clock.timers, timer)
	if clock.afters != nil {
		clock.afters <- delay
	}
	return timer.channel
}

func (clock *fakeLeaserClock) Advance(delay time.Duration) {
	clock.mu.Lock()
	target := clock.now.Add(delay)
	clock.mu.Unlock()
	for {
		clock.mu.Lock()
		var next *fakeLeaserTimer
		for _, timer := range clock.timers {
			if !timer.stopped && !timer.at.After(target) && (next == nil || timer.at.Before(next.at)) {
				next = timer
			}
		}
		if next == nil {
			clock.now = target
			clock.mu.Unlock()
			return
		}
		next.stopped = true
		if next.at.After(clock.now) {
			clock.now = next.at
		}
		at := clock.now
		clock.mu.Unlock()
		if next.fire != nil {
			next.fire()
		} else {
			next.channel <- at
		}
	}
}

type fakeLease struct {
	holder  string
	fence   int64
	expires time.Time
}

// fakeLeaseStore models the lease functions: a lease is live until its expiry,
// set from the start of the claim call (the earliest instant the database
// could have stamped it). latency then advances the clock before the call
// returns.
type fakeLeaseStore struct {
	mu       sync.Mutex
	clock    interface{ Now() time.Time }
	advance  func(time.Duration)
	tenants  []tenant.ID
	leases   map[tenant.ID]fakeLease
	failing  map[string]bool
	latency  map[string]time.Duration
	released []tenant.ID
	// excluded and wanted are the exclusion and want sets of the last
	// claim call.
	excluded []tenant.ID
	wanted   []tenant.ID
	// limits are the maxNew of every claim call, in order.
	limits []int
	// events records stop hooks and releases in call order.
	events []string
	// checkedIn and balanceFailing model the balance check-in.
	checkedIn      map[string]time.Time
	balanceFailing bool
	lastReady      bool
	readyOthers    int64
	freeSample     []tenant.ID
	balanceCtxErr  error
	onlyWanted     int
	// batches are the sizes of the ReleaseTenantRuntimes calls; failRelease
	// fails them.
	batches     []int
	failRelease bool
}

func (store *fakeLeaseStore) record(event string) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.events = append(store.events, event)
}

func (store *fakeLeaseStore) recorded() []string {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]string(nil), store.events...)
}

func newFakeLeaseStore(clock *fakeLeaserClock, tenants ...tenant.ID) *fakeLeaseStore {
	return &fakeLeaseStore{clock: clock, advance: clock.Advance, tenants: tenants, leases: map[tenant.ID]fakeLease{}, failing: map[string]bool{}, latency: map[string]time.Duration{}}
}

func (store *fakeLeaseStore) ClaimTenantRuntimes(ctx context.Context, holder, address string, ttl time.Duration, maxNew int, exclude []tenant.ID) ([]nodepostgres.TenantRuntimeClaim, error) {
	return store.ClaimWantedTenantRuntimes(ctx, holder, address, ttl, maxNew, exclude, nil)
}

// ClaimWantedTenantRuntimes models no fair share: a round claims up to maxNew
// free tenants, so want is only recorded.
func (store *fakeLeaseStore) ClaimWantedTenantRuntimes(_ context.Context, holder, _ string, ttl time.Duration, maxNew int, exclude, want []tenant.ID) ([]nodepostgres.TenantRuntimeClaim, error) {
	store.mu.Lock()
	store.excluded = append([]tenant.ID(nil), exclude...)
	store.wanted = append([]tenant.ID(nil), want...)
	store.limits = append(store.limits, maxNew)
	if store.failing[holder] {
		store.mu.Unlock()
		return nil, errors.New("fake: database unavailable")
	}
	now := store.clock.Now()
	var held []nodepostgres.TenantRuntimeClaim
	claimed := 0
	for _, id := range store.tenants {
		if slices.Contains(exclude, id) {
			continue
		}
		lease, found := store.leases[id]
		switch {
		case found && lease.holder == holder && now.Before(lease.expires):
			lease.expires = now.Add(ttl)
		case (!found || !now.Before(lease.expires)) && claimed < maxNew:
			claimed++
			lease = fakeLease{holder: holder, fence: lease.fence + 1, expires: now.Add(ttl)}
		default:
			continue
		}
		store.leases[id] = lease
		held = append(held, nodepostgres.TenantRuntimeClaim{Tenant: id, Fence: lease.fence})
	}
	latency := store.latency[holder]
	store.mu.Unlock()
	if latency > 0 {
		store.advance(latency)
	}
	return held, nil
}

// ClaimOnlyWantedTenantRuntimes renews the held leases and claims free wanted
// tenants, nothing else.
func (store *fakeLeaseStore) ClaimOnlyWantedTenantRuntimes(_ context.Context, holder, _ string, ttl time.Duration, maxNew int, exclude, want []tenant.ID) ([]nodepostgres.TenantRuntimeClaim, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.excluded = append([]tenant.ID(nil), exclude...)
	store.wanted = append([]tenant.ID(nil), want...)
	store.onlyWanted++
	now := store.clock.Now()
	var held []nodepostgres.TenantRuntimeClaim
	for _, id := range store.tenants {
		if slices.Contains(exclude, id) {
			continue
		}
		lease, found := store.leases[id]
		switch {
		case found && lease.holder == holder && now.Before(lease.expires):
			lease.expires = now.Add(ttl)
		case (!found || !now.Before(lease.expires)) && slices.Contains(want, id) && maxNew > 0:
			maxNew--
			lease = fakeLease{holder: holder, fence: lease.fence + 1, expires: now.Add(ttl)}
		default:
			continue
		}
		store.leases[id] = lease
		held = append(held, nodepostgres.TenantRuntimeClaim{Tenant: id, Fence: lease.fence})
	}
	return held, nil
}

func (store *fakeLeaseStore) TenantRuntimeHeld(_ context.Context, holder string, claim nodepostgres.TenantRuntimeClaim) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	lease, found := store.leases[claim.Tenant]
	return found && lease.holder == holder && lease.fence == claim.Fence && store.clock.Now().Before(lease.expires), nil
}

func (store *fakeLeaseStore) ReleaseTenantRuntime(_ context.Context, holder string, claim nodepostgres.TenantRuntimeClaim) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	id := claim.Tenant
	store.events = append(store.events, "release:"+id.String())
	if lease, found := store.leases[id]; found && lease.holder == holder && lease.fence == claim.Fence {
		lease.expires = store.clock.Now()
		store.leases[id] = lease
		store.released = append(store.released, id)
	}
	return nil
}

// ReleaseTenantRuntimes releases each tenure as ReleaseTenantRuntime does, in
// one call; failRelease fails the whole batch.
func (store *fakeLeaseStore) ReleaseTenantRuntimes(ctx context.Context, holder string, claims []nodepostgres.TenantRuntimeClaim) error {
	store.mu.Lock()
	store.batches = append(store.batches, len(claims))
	failing := store.failRelease
	store.mu.Unlock()
	if failing {
		return errors.New("fake: release failed")
	}
	for _, claim := range claims {
		if err := store.ReleaseTenantRuntime(ctx, holder, claim); err != nil {
			return err
		}
	}
	return nil
}

// TenantRuntimeBalance models the check-in: holders are those checked in or
// holding a live lease, and the caller; a zero ttl checks out.
func (store *fakeLeaseStore) TenantRuntimeBalance(ctx context.Context, holder string, ttl time.Duration, ready bool) (nodepostgres.TenantRuntimeBalance, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.lastReady = ready
	store.balanceCtxErr = ctx.Err()
	if store.failing[holder] || store.balanceFailing {
		return nodepostgres.TenantRuntimeBalance{}, errors.New("fake: database unavailable")
	}
	now := store.clock.Now()
	if store.checkedIn == nil {
		store.checkedIn = map[string]time.Time{}
	}
	if ttl == 0 {
		delete(store.checkedIn, holder)
	} else {
		store.checkedIn[holder] = now.Add(ttl)
	}
	live := map[string]bool{holder: true}
	for name, until := range store.checkedIn {
		if now.Before(until) {
			live[name] = true
		}
	}
	held := int64(0)
	for _, lease := range store.leases {
		if now.Before(lease.expires) {
			live[lease.holder] = true
			if lease.holder == holder {
				held++
			}
		}
	}
	return nodepostgres.TenantRuntimeBalance{Tenants: int64(len(store.tenants)), Holders: int64(len(live)), Held: held, ReadyOthers: store.readyOthers, FreeSample: store.freeSample}, nil
}

func (store *fakeLeaseStore) expiry(id tenant.ID) time.Time {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.leases[id].expires
}

func (store *fakeLeaseStore) drop(id tenant.ID) {
	store.mu.Lock()
	defer store.mu.Unlock()
	delete(store.leases, id)
}

func (store *fakeLeaseStore) releasedTenants() []tenant.ID {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]tenant.ID(nil), store.released...)
}

func (store *fakeLeaseStore) setFailing(holder string, failing bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.failing[holder] = failing
}

func (store *fakeLeaseStore) setLatency(holder string, latency time.Duration) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.latency[holder] = latency
}

type appliedRounds struct {
	mu     sync.Mutex
	rounds [][]nodepostgres.TenantRuntimeClaim
}

func (applied *appliedRounds) apply(_ context.Context, held []nodepostgres.TenantRuntimeClaim) {
	applied.mu.Lock()
	defer applied.mu.Unlock()
	applied.rounds = append(applied.rounds, append([]nodepostgres.TenantRuntimeClaim(nil), held...))
}

func (applied *appliedRounds) count() int {
	applied.mu.Lock()
	defer applied.mu.Unlock()
	return len(applied.rounds)
}

func (applied *appliedRounds) last() []nodepostgres.TenantRuntimeClaim {
	applied.mu.Lock()
	defer applied.mu.Unlock()
	if len(applied.rounds) == 0 {
		return nil
	}
	return applied.rounds[len(applied.rounds)-1]
}

func newTestTenantLeaser(store tenantLeaseStore, clock leaserClock, holder string, ttl time.Duration) (*tenantLeaser, *appliedRounds) {
	applied := &appliedRounds{}
	leaser := newTenantLeaserWithStore(store, holder, "https://"+holder+".cell.test:8443", applied.apply)
	leaser.clock = clock
	leaser.ttl = ttl
	return leaser, applied
}

func lostNow(lease interface{ Lost() <-chan error }) (error, bool) {
	select {
	case err := <-lease.Lost():
		return err, true
	default:
		return nil, false
	}
}

func TestLeaserReportsLostBeforeExpiry(t *testing.T) {
	const ttl = 3 * time.Second
	ctx := context.Background()
	id := tenant.NewID()

	t.Run("failing rounds", func(t *testing.T) {
		clock := newFakeLeaserClock()
		store := newFakeLeaseStore(clock, id)
		first, applied := newTestTenantLeaser(store, clock, "h1", ttl)
		start := clock.Now()
		if err := first.runRound(ctx); err != nil {
			t.Fatalf("first round = %v", err)
		}
		if held := applied.last(); len(held) != 1 || held[0].Tenant != id {
			t.Fatalf("applied held set = %+v, want the tenant", held)
		}
		lease, ok := first.Lease(id)
		if !ok {
			t.Fatal("Lease(tenant) after the claim = false")
		}
		if err := lease.Check(ctx); err != nil {
			t.Fatalf("Check while held = %v", err)
		}
		expiry := store.expiry(id)
		if !expiry.Equal(start.Add(ttl)) {
			t.Fatalf("fake expiry = %s, want claim start + ttl", expiry)
		}
		store.setFailing("h1", true)
		second, secondApplied := newTestTenantLeaser(store, clock, "h2", ttl)
		var lostAt time.Time
		for step := 0; step < 60; step++ {
			clock.Advance(100 * time.Millisecond)
			if lostAt.IsZero() {
				if err, lost := lostNow(lease); lost {
					if !errors.Is(err, errTenantLeaseOverdue) {
						t.Fatalf("Lost() = %v, want errTenantLeaseOverdue", err)
					}
					lostAt = clock.Now()
				}
			}
			if err := first.runRound(ctx); err == nil {
				t.Fatal("first leaser's round succeeded against a failing store")
			}
			if err := second.runRound(ctx); err != nil {
				t.Fatalf("second leaser's round = %v", err)
			}
			if _, held := second.Lease(id); held {
				if lostAt.IsZero() {
					t.Fatalf("second leaser acquired at %s before the first reported Lost", clock.Now().Sub(start))
				}
				if clock.Now().Before(expiry) {
					t.Fatalf("second leaser acquired at %s, before the expiry", clock.Now().Sub(start))
				}
				break
			}
		}
		if lostAt.IsZero() || !lostAt.Before(expiry) || lostAt.After(start.Add(ttl-first.leaseMargin())) {
			t.Fatalf("Lost at %s, want by claim start + ttl - margin (%s), before the expiry", lostAt.Sub(start), ttl-first.leaseMargin())
		}
		if _, held := second.Lease(id); !held || secondApplied.count() == 0 {
			t.Fatal("the second leaser never took the expired tenant")
		}
		if _, held := first.Lease(id); held {
			t.Fatal("first leaser still reports the tenant after Lost")
		}
		if err := lease.Check(ctx); err == nil {
			t.Fatal("Check on the lost lease = nil")
		}
	})

	t.Run("slow round accepted", func(t *testing.T) {
		clock := newFakeLeaserClock()
		store := newFakeLeaseStore(clock, id)
		leaser, applied := newTestTenantLeaser(store, clock, "h1", ttl)
		// The round takes 1.5 s, past the 1 s margin. Counting from its return
		// would put the deadline at 3.5 s, after the 3 s expiry.
		store.setLatency("h1", 1500*time.Millisecond)
		start := clock.Now()
		if err := leaser.runRound(ctx); err != nil {
			t.Fatalf("slow round = %v", err)
		}
		lease, ok := leaser.Lease(id)
		if !ok || applied.count() != 1 {
			t.Fatalf("Lease after a slow round within the deadline = %t, applied %d", ok, applied.count())
		}
		store.setFailing("h1", true)
		expiry := store.expiry(id)
		for !clock.Now().After(expiry) {
			if _, lost := lostNow(lease); lost {
				if clock.Now().After(start.Add(ttl - leaser.leaseMargin())) {
					t.Fatalf("Lost at %s, want by round start + ttl - margin", clock.Now().Sub(start))
				}
				return
			}
			clock.Advance(100 * time.Millisecond)
			_ = leaser.runRound(ctx)
		}
		t.Fatalf("no Lost before the expiry at round start + %s", expiry.Sub(start))
	})

	t.Run("round slower than the deadline", func(t *testing.T) {
		clock := newFakeLeaserClock()
		store := newFakeLeaseStore(clock, id)
		leaser, applied := newTestTenantLeaser(store, clock, "h1", ttl)
		if err := leaser.runRound(ctx); err != nil {
			t.Fatal(err)
		}
		lease, ok := leaser.Lease(id)
		if !ok {
			t.Fatal("Lease after the first round = false")
		}
		clock.Advance(time.Second)
		// The renewal takes 2 s: the previous deadline (2 s) passes during it,
		// and its own (round start 1 s + ttl - margin = 3 s) has passed when it
		// returns, so it hands out nothing.
		store.setLatency("h1", 2*time.Second)
		if err := leaser.runRound(ctx); !errors.Is(err, errTenantLeaseRoundTooSlow) {
			t.Fatalf("round slower than the deadline = %v, want errTenantLeaseRoundTooSlow", err)
		}
		if err, lost := lostNow(lease); !lost || !errors.Is(err, errTenantLeaseOverdue) {
			t.Fatalf("Lost() after the deadline passed mid-round = %v, %t", err, lost)
		}
		if _, held := leaser.Lease(id); held {
			t.Fatal("Lease after a round slower than its deadline = true")
		}
		if applied.count() != 1 {
			t.Fatalf("apply ran %d times, want only after the first round", applied.count())
		}
	})
}

func TestLeaserLosesATenantTheRoundOmits(t *testing.T) {
	clock := newFakeLeaserClock()
	kept, dropped := tenant.NewID(), tenant.NewID()
	store := newFakeLeaseStore(clock, kept, dropped)
	leaser, applied := newTestTenantLeaser(store, clock, "h1", 30*time.Second)
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	keptLease, _ := leaser.Lease(kept)
	droppedLease, ok := leaser.Lease(dropped)
	if !ok {
		t.Fatal("Lease(dropped) after the first round = false")
	}
	store.drop(dropped)
	store.tenants = []tenant.ID{kept}
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if err, lost := lostNow(droppedLease); !lost || !errors.Is(err, errTenantLeaseLost) {
		t.Fatalf("Lost() of the omitted tenant = %v, %t; want errTenantLeaseLost", err, lost)
	}
	if _, lost := lostNow(keptLease); lost {
		t.Fatal("the renewed tenant's lease reported Lost")
	}
	if again, _ := leaser.Lease(kept); again != keptLease {
		t.Fatal("a renewed lease was replaced")
	}
	if held := applied.last(); len(held) != 1 || held[0].Tenant != kept {
		t.Fatalf("applied held set = %+v, want only the kept tenant", held)
	}
}

func TestTenantLeaserRunAppliesAndReleasesOnReturn(t *testing.T) {
	first, second := tenant.NewID(), tenant.NewID()
	store := &fakeLeaseStore{clock: systemLeaserClock{}, advance: func(time.Duration) {}, tenants: []tenant.ID{first, second}, leases: map[tenant.ID]fakeLease{}, failing: map[string]bool{}, latency: map[string]time.Duration{}}
	leaser, applied := newTestTenantLeaser(store, systemLeaserClock{}, "h1", 30*time.Second)
	leaser.round = 10 * time.Millisecond
	var stops atomic.Int32
	leaser.stopTenant = func(ctx context.Context, id tenant.ID) error {
		if ctx.Err() != nil {
			t.Errorf("stopTenant got a canceled context: %v", ctx.Err())
		}
		// The runtime's lease has reported Lost before its stop runs.
		if lease, held := leaser.Lease(id); held {
			t.Errorf("tenant still held when its stop ran: %v", lease)
		}
		stops.Add(1)
		store.record("stop:" + id.String())
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- leaser.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for applied.count() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("Run did not apply two rounds")
		}
		time.Sleep(time.Millisecond)
	}
	if held := applied.last(); len(held) != 2 {
		t.Fatalf("applied held set = %+v, want both tenants", held)
	}
	lease, ok := leaser.Lease(first)
	if !ok {
		t.Fatal("Lease(first) = false")
	}
	// The tenant's process lock hands back the held lease at once, and the
	// runtime's Release (a restart) keeps the tenant.
	acquired, err := leaser.ProcessLock(first).Acquire(ctx)
	if err != nil || acquired != lease {
		t.Fatalf("ProcessLock.Acquire = %v, %v; want the held lease", acquired, err)
	}
	acquired.Release()
	if err := acquired.Check(ctx); err != nil {
		t.Fatalf("Check after the runtime's Release = %v, want still held", err)
	}
	if _, lost := lostNow(lease); lost {
		t.Fatal("Release reported Lost")
	}
	if _, err := leaser.ProcessLock(tenant.NewID()).Acquire(ctx); err == nil {
		t.Fatal("ProcessLock.Acquire for a tenant not held succeeded")
	}
	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run() after cancel = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if err, lost := lostNow(lease); !lost || !errors.Is(err, errTenantLeaserStopped) {
		t.Fatalf("Lost() after Run returned = %v, %t; want errTenantLeaserStopped", err, lost)
	}
	// Each tenant's lease is released only after its stop returned.
	events := store.recorded()
	for _, id := range []tenant.ID{first, second} {
		stop, release := -1, -1
		for index, event := range events {
			switch event {
			case "stop:" + id.String():
				stop = index
			case "release:" + id.String():
				release = index
			}
		}
		if stop < 0 || release < 0 || release < stop {
			t.Fatalf("events = %v; want stop:%s before release:%s", events, id, id)
		}
	}
	if stops.Load() != 2 {
		t.Fatalf("stopTenant ran %d times, want once per tenant", stops.Load())
	}
	released := leaser.store.(*fakeLeaseStore).releasedTenants()
	sort.Slice(released, func(i, j int) bool { return released[i].String() < released[j].String() })
	want := []tenant.ID{first, second}
	sort.Slice(want, func(i, j int) bool { return want[i].String() < want[j].String() })
	if len(released) != 2 || released[0] != want[0] || released[1] != want[1] {
		t.Fatalf("released = %v, want both tenants", released)
	}
	if _, held := leaser.Lease(first); held {
		t.Fatal("Lease after Run returned = true")
	}
}

func TestTenantLeaserDefaults(t *testing.T) {
	leaser := newTenantLeaser(&nodepostgres.Repository{}, "holder", "https://cell.test:8443", nil)
	if leaser.ttl != 30*time.Second || leaser.round != 10*time.Second || leaser.maxNew != 64 || leaser.leaseMargin() != 5*time.Second || leaser.wakeGap != 500*time.Millisecond {
		t.Fatalf("defaults ttl %s round %s maxNew %d margin %s wake gap %s; want 30s 10s 64 5s 500ms", leaser.ttl, leaser.round, leaser.maxNew, leaser.leaseMargin(), leaser.wakeGap)
	}
	leaser.ttl = 3 * time.Second
	if got := leaser.leaseMargin(); got != time.Second {
		t.Fatalf("margin for a 3 s ttl = %s, want ttl/3", got)
	}
	leaser.margin = 200 * time.Millisecond
	if got := leaser.leaseMargin(); got != 200*time.Millisecond {
		t.Fatalf("margin set by a test = %s", got)
	}
}

// runAndStopTestLeaser runs a real-clock leaser over two tenants until it has
// applied a round, then cancels it and returns once Run returned.
func runAndStopTestLeaser(t *testing.T, configure func(*tenantLeaser, *fakeLeaseStore)) (*fakeLeaseStore, []tenant.ID) {
	t.Helper()
	ids := []tenant.ID{tenant.NewID(), tenant.NewID()}
	store := &fakeLeaseStore{clock: systemLeaserClock{}, advance: func(time.Duration) {}, tenants: ids, leases: map[tenant.ID]fakeLease{}, failing: map[string]bool{}, latency: map[string]time.Duration{}}
	leaser, applied := newTestTenantLeaser(store, systemLeaserClock{}, "h1", 30*time.Second)
	leaser.round = 10 * time.Millisecond
	configure(leaser, store)
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- leaser.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for applied.count() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("Run did not apply a round")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() after cancel = %v", err)
	}
	return store, ids
}

// Without a stop hook Run cannot know when the runtimes have stopped, so it
// releases nothing: the leases lapse at their expiry.
func TestTenantLeaserWithoutStopReleasesNothing(t *testing.T) {
	store, _ := runAndStopTestLeaser(t, func(*tenantLeaser, *fakeLeaseStore) {})
	if released := store.releasedTenants(); len(released) != 0 {
		t.Fatalf("released %v without a stop hook, want none", released)
	}
	if events := store.recorded(); len(events) != 0 {
		t.Fatalf("store events = %v, want none", events)
	}
}

// A failed stop leaves that tenant's lease to lapse; the other is released.
func TestTenantLeaserReleasesOnlyStoppedTenants(t *testing.T) {
	var failed tenant.ID
	store, ids := runAndStopTestLeaser(t, func(leaser *tenantLeaser, store *fakeLeaseStore) {
		failed = store.tenants[0]
		leaser.stopTenant = func(_ context.Context, id tenant.ID) error {
			store.record("stop:" + id.String())
			if id == failed {
				return errors.New("stop timed out")
			}
			return nil
		}
	})
	released := store.releasedTenants()
	if len(released) != 1 || released[0] != ids[1] {
		t.Fatalf("released = %v, want only the tenant whose stop succeeded (%s)", released, ids[1])
	}
}

// A tenant lock belongs to one tenure. After the tenure ends and the process
// re-claims the tenant at a new fence, the old lock's Acquire fails with the
// terminal ErrProcessLockNotHeld instead of attaching to the new tenure.
func TestTenantProcessLockIsTerminalAfterItsTenureEnds(t *testing.T) {
	clock := newFakeLeaserClock()
	id := tenant.NewID()
	store := newFakeLeaseStore(clock, id)
	leaser, _ := newTestTenantLeaser(store, clock, "h1", 3*time.Second)
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	oldLock := leaser.ProcessLock(id)
	oldLease, err := oldLock.Acquire(ctx)
	if err != nil {
		t.Fatalf("Acquire during the tenure = %v", err)
	}
	if again, err := oldLock.Acquire(ctx); err != nil || again != oldLease {
		t.Fatalf("second Acquire during the tenure (a runtime restart) = %v, %v; want the same lease", again, err)
	}
	// The renewal is missed past expiry, then the tenant is claimed again.
	store.setFailing("h1", true)
	clock.Advance(4 * time.Second)
	store.setFailing("h1", false)
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	newLease, held := leaser.Lease(id)
	if !held || newLease == oldLease {
		t.Fatal("the tenant was not re-claimed as a new tenure")
	}
	if _, err := oldLock.Acquire(ctx); !errors.Is(err, nodesync.ErrProcessLockNotHeld) {
		t.Fatalf("old tenure's Acquire = %v, want ErrProcessLockNotHeld", err)
	}
	if acquired, err := leaser.ProcessLock(id).Acquire(ctx); err != nil || acquired != newLease {
		t.Fatalf("new tenure's Acquire = %v, %v; want the new lease", acquired, err)
	}
	if _, err := leaser.ProcessLock(tenant.NewID()).Acquire(ctx); !errors.Is(err, nodesync.ErrProcessLockNotHeld) {
		t.Fatalf("Acquire for a tenant never held = %v, want ErrProcessLockNotHeld", err)
	}
}

// A shed tenant is left out of every round: its lease reports Lost at once
// (the runtime gives it up), it is not renewed, so it lapses at its own
// expiry, after which another holder claims it; Unshed lets the holder take
// tenants back.
func TestLeaserShedsATenantSoItsLeaseLapses(t *testing.T) {
	clock := newFakeLeaserClock()
	kept, wedged := tenant.NewID(), tenant.NewID()
	store := newFakeLeaseStore(clock, kept, wedged)
	leaser, applied := newTestTenantLeaser(store, clock, "h1", 30*time.Second)
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	wedgedLease, _ := leaser.Lease(wedged)
	expiry := store.leases[wedged].expires
	leaser.Shed(wedged)
	clock.Advance(10 * time.Second)
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.excluded, []tenant.ID{wedged}) {
		t.Fatalf("round exclusion = %v, want the shed tenant", store.excluded)
	}
	if err, lost := lostNow(wedgedLease); !lost || !errors.Is(err, errTenantLeaseLost) {
		t.Fatalf("Lost() of the shed tenant = %v, %t", err, lost)
	}
	if held := applied.last(); len(held) != 1 || held[0].Tenant != kept {
		t.Fatalf("held set = %+v, want only the kept tenant", held)
	}
	if got := store.leases[wedged].expires; !got.Equal(expiry) {
		t.Fatalf("the shed lease was renewed: expiry %v, want %v", got, expiry)
	}
	// After its expiry another holder takes it over at the next fence.
	clock.Advance(21 * time.Second)
	other, err := store.ClaimTenantRuntimes(ctx, "h2", "https://h2:8443", 30*time.Second, 8, nil)
	if err != nil || !slices.ContainsFunc(other, func(claim nodepostgres.TenantRuntimeClaim) bool { return claim.Tenant == wedged && claim.Fence == 2 }) {
		t.Fatalf("h2 after the lapse claims %+v, %v; want the shed tenant at fence 2", other, err)
	}
	leaser.Unshed(wedged)
	if excluded := leaser.excludedTenants(); len(excluded) != 0 {
		t.Fatalf("exclusion after Unshed = %v", excluded)
	}
}

// failingLeaseStore fails every claim round with a connection error that
// names the database host, user and database, as pgx's do.
type failingLeaseStore struct{}

var errLeaseStoreConnect = errors.New("failed to connect to `user=plainpost_secret_user database=plainpost_secret_db`: 10.9.8.7:5432 (db-secret.internal): dial error")

func (failingLeaseStore) ClaimWantedTenantRuntimes(context.Context, string, string, time.Duration, int, []tenant.ID, []tenant.ID) ([]nodepostgres.TenantRuntimeClaim, error) {
	return nil, errLeaseStoreConnect
}

func (failingLeaseStore) TenantRuntimeHeld(context.Context, string, nodepostgres.TenantRuntimeClaim) (bool, error) {
	return false, errLeaseStoreConnect
}

func (failingLeaseStore) TenantRuntimeBalance(context.Context, string, time.Duration, bool) (nodepostgres.TenantRuntimeBalance, error) {
	return nodepostgres.TenantRuntimeBalance{}, errors.New("failing lease store")
}

func (failingLeaseStore) ClaimOnlyWantedTenantRuntimes(context.Context, string, string, time.Duration, int, []tenant.ID, []tenant.ID) ([]nodepostgres.TenantRuntimeClaim, error) {
	return nil, errors.New("failing lease store")
}

func (failingLeaseStore) ReleaseTenantRuntimes(context.Context, string, []nodepostgres.TenantRuntimeClaim) error {
	return errLeaseStoreConnect
}

// syncLogBuffer is a log destination safe to read while the leaser writes.
type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A failed lease round logs its fixed error class only: a database error can
// carry the host, user and database name.
func TestTenantLeaserFailedRoundLogsNoConnectionDetails(t *testing.T) {
	logs := &syncLogBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	leaser := newTenantLeaserWithStore(failingLeaseStore{}, "holder", "http://cell", func(context.Context, []nodepostgres.TenantRuntimeClaim) {})
	leaser.round = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- leaser.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "lease round failed") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	got := logs.String()
	if !strings.Contains(got, "lease round failed") || !strings.Contains(got, "error_class=") {
		t.Fatalf("the failed round was not logged with its error class: %q", got)
	}
	for _, secret := range []string{"plainpost_secret_user", "plainpost_secret_db", "10.9.8.7", "db-secret.internal"} {
		if strings.Contains(got, secret) {
			t.Fatalf("the lease round log carries %q: %q", secret, got)
		}
	}
}

// Expiry is the start of the last round that returned the tenant + ttl: the
// database stamped expires_at = now() + ttl during that round, after it
// started, so this is never later than the real expiry, however slowly the
// round returned. A round that omits the tenant does not move it.
func TestLeaserExpiryIsLastReturningRoundStartPlusTTL(t *testing.T) {
	const ttl = 30 * time.Second
	clock := newFakeLeaserClock()
	a := tenant.NewID()
	store := newFakeLeaseStore(clock, a)
	leaser, _ := newTestTenantLeaser(store, clock, "h1", ttl)
	ctx := context.Background()
	if _, known := leaser.Expiry(a); known {
		t.Fatal("Expiry of a tenant no round returned is known")
	}
	t0 := clock.Now()
	store.setLatency("h1", 2*time.Second)
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if got, known := leaser.Expiry(a); !known || !got.Equal(t0.Add(ttl)) {
		t.Fatalf("Expiry after the round at t0 = %v, %t; want t0+ttl %v", got, known, t0.Add(ttl))
	}
	store.setLatency("h1", 0)
	clock.Advance(10 * time.Second)
	store.drop(a)
	store.tenants = nil
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if got, known := leaser.Expiry(a); !known || !got.Equal(t0.Add(ttl)) {
		t.Fatalf("Expiry after a round that omitted it = %v, %t; want still t0+ttl %v", got, known, t0.Add(ttl))
	}
}

// wakeTestLeaser runs a fake-clock leaser (round 10 s, wake gap 500 ms) over
// the store's tenants. rounds receives each applied held set; the clock's
// afters receives each wait Run starts.
type wakeTestLeaser struct {
	leaser *tenantLeaser
	store  *fakeLeaseStore
	clock  *fakeLeaserClock
	rounds chan []nodepostgres.TenantRuntimeClaim
	cancel context.CancelFunc
	done   chan error
}

func newWakeTestLeaser(t *testing.T, tenants ...tenant.ID) *wakeTestLeaser {
	t.Helper()
	clock := newFakeLeaserClock()
	clock.afters = make(chan time.Duration, 64)
	store := newFakeLeaseStore(clock, tenants...)
	rounds := make(chan []nodepostgres.TenantRuntimeClaim, 64)
	leaser := newTenantLeaserWithStore(store, "h1", "https://h1.cell.test:8443", func(_ context.Context, held []nodepostgres.TenantRuntimeClaim) {
		rounds <- append([]nodepostgres.TenantRuntimeClaim(nil), held...)
	})
	leaser.clock = clock
	return &wakeTestLeaser{leaser: leaser, store: store, clock: clock, rounds: rounds, done: make(chan error, 1)}
}

func (w *wakeTestLeaser) start() {
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	go func() { w.done <- w.leaser.Run(ctx) }()
}

func (w *wakeTestLeaser) stop(t *testing.T) {
	t.Helper()
	w.cancel()
	select {
	case err := <-w.done:
		if err != nil {
			t.Fatalf("Run() after cancel = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// round waits for the next applied round (the timeout only guards a hang).
func (w *wakeTestLeaser) round(t *testing.T) []nodepostgres.TenantRuntimeClaim {
	t.Helper()
	select {
	case held := <-w.rounds:
		return held
	case <-time.After(5 * time.Second):
		t.Fatal("no lease round was applied")
		return nil
	}
}

// waiting waits until Run starts a wait of delay.
func (w *wakeTestLeaser) waiting(t *testing.T, delay time.Duration) {
	t.Helper()
	select {
	case got := <-w.clock.afters:
		if got != delay {
			t.Fatalf("Run waits %s, want %s", got, delay)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Run never waited %s", delay)
	}
}

func (w *wakeTestLeaser) noRound(t *testing.T) {
	t.Helper()
	select {
	case held := <-w.rounds:
		t.Fatalf("an unexpected round applied %+v", held)
	default:
	}
}

func holds(held []nodepostgres.TenantRuntimeClaim, id tenant.ID) bool {
	return slices.ContainsFunc(held, func(claim nodepostgres.TenantRuntimeClaim) bool { return claim.Tenant == id })
}

// A tenant created after a round is claimed by a woken round one wake gap
// after the previous round's start, not a round interval later.
func TestTenantLeaserWakeClaimsANewTenantBeforeTheRound(t *testing.T) {
	existing, created := tenant.NewID(), tenant.NewID()
	w := newWakeTestLeaser(t, existing)
	start := w.clock.Now()
	w.start()
	defer w.stop(t)
	if held := w.round(t); len(held) != 1 || !holds(held, existing) {
		t.Fatalf("first round held %+v", held)
	}
	w.waiting(t, defaultTenantLeaseRound)
	w.store.mu.Lock()
	w.store.tenants = append(w.store.tenants, created)
	w.store.mu.Unlock()
	w.leaser.Wake()
	// The previous round started just now: the woken one waits the gap.
	w.waiting(t, defaultTenantLeaseWakeGap)
	w.clock.Advance(defaultTenantLeaseWakeGap - time.Millisecond)
	w.noRound(t)
	w.clock.Advance(time.Millisecond)
	held := w.round(t)
	if !holds(held, created) {
		t.Fatalf("woken round held %+v, want the created tenant", held)
	}
	if took := w.clock.Now().Sub(start); took != defaultTenantLeaseWakeGap {
		t.Fatalf("the created tenant was claimed %s after the first round, want the %s wake gap", took, defaultTenantLeaseWakeGap)
	}
	if _, held := w.leaser.Lease(created); !held {
		t.Fatal("Lease(created) after the woken round = false")
	}
	// Back to the round interval afterwards.
	w.waiting(t, defaultTenantLeaseRound)
}

// A wake later than the gap after the last round runs a round at once.
func TestTenantLeaserWakeAfterTheGapRunsAtOnce(t *testing.T) {
	id := tenant.NewID()
	w := newWakeTestLeaser(t)
	w.start()
	defer w.stop(t)
	w.round(t)
	w.waiting(t, defaultTenantLeaseRound)
	w.clock.Advance(2 * time.Second)
	w.store.mu.Lock()
	w.store.tenants = append(w.store.tenants, id)
	w.store.mu.Unlock()
	start := w.clock.Now()
	w.leaser.Wake()
	if held := w.round(t); !holds(held, id) {
		t.Fatalf("woken round held %+v", held)
	}
	if !w.clock.Now().Equal(start) {
		t.Fatalf("woken round ran %s after the wake, want at once", w.clock.Now().Sub(start))
	}
}

// A round that claims maxNew new tenants is followed by another a wake gap
// after its start, until a round claims fewer: a restarted process takes its
// tenants at maxNew per wake gap, not per round interval.
func TestTenantLeaserRoundAtTheClaimCapChainsTheNext(t *testing.T) {
	ids := []tenant.ID{tenant.NewID(), tenant.NewID(), tenant.NewID(), tenant.NewID(), tenant.NewID()}
	w := newWakeTestLeaser(t, ids...)
	w.leaser.maxNew = 2
	w.start()
	defer w.stop(t)
	if held := w.round(t); len(held) != 2 {
		t.Fatalf("first round held %d, want 2", len(held))
	}
	w.waiting(t, defaultTenantLeaseRound)
	w.waiting(t, defaultTenantLeaseWakeGap)
	w.clock.Advance(defaultTenantLeaseWakeGap)
	if held := w.round(t); len(held) != 4 {
		t.Fatalf("second round held %d, want 4", len(held))
	}
	w.waiting(t, defaultTenantLeaseRound)
	w.waiting(t, defaultTenantLeaseWakeGap)
	w.clock.Advance(defaultTenantLeaseWakeGap)
	if held := w.round(t); len(held) != 5 {
		t.Fatalf("third round held %d, want 5", len(held))
	}
	// One new tenant is under the cap: back to the round interval.
	w.waiting(t, defaultTenantLeaseRound)
	select {
	case got := <-w.clock.afters:
		t.Fatalf("Run started another wait of %s after a round under the cap", got)
	default:
	}
	w.noRound(t)
}

// The activation backlog holds a round's claims back to maxNew minus the
// backlog, never under the wanted tenants. A round it held back chains no
// round; Activated starts the next, a wake gap after the last one's start.
func TestTenantLeaserActivationBacklogHoldsBackClaims(t *testing.T) {
	ids := make([]tenant.ID, 12)
	for index := range ids {
		ids[index] = tenant.NewID()
	}
	w := newWakeTestLeaser(t, ids...)
	w.leaser.maxNew = 4
	var backlog atomic.Int64
	backlog.Store(3)
	w.leaser.backlog = func() int { return int(backlog.Load()) }
	limits := func() []int {
		w.store.mu.Lock()
		defer w.store.mu.Unlock()
		return append([]int(nil), w.store.limits...)
	}
	w.start()
	defer w.stop(t)
	if held := w.round(t); len(held) != 1 {
		t.Fatalf("first round held %d, want 1 (maxNew 4 less a backlog of 3)", len(held))
	}
	// Held back: no chained round, only the round interval.
	w.waiting(t, defaultTenantLeaseRound)
	select {
	case got := <-w.clock.afters:
		t.Fatalf("Run started another wait of %s after a held-back round", got)
	default:
	}
	// Activations finished: the next round follows the wake gap and claims maxNew.
	backlog.Store(0)
	w.leaser.Activated()
	w.waiting(t, defaultTenantLeaseWakeGap)
	w.clock.Advance(defaultTenantLeaseWakeGap)
	if held := w.round(t); len(held) != 5 {
		t.Fatalf("second round held %d, want 5", len(held))
	}
	// At maxNew with no backlog: chained as ever.
	w.waiting(t, defaultTenantLeaseRound)
	w.waiting(t, defaultTenantLeaseWakeGap)
	// A full backlog holds every fair-share claim back, but not a wanted tenant.
	backlog.Store(4)
	wanted := []tenant.ID{tenant.NewID(), tenant.NewID()}
	w.store.mu.Lock()
	w.store.tenants = append(w.store.tenants, wanted...)
	w.store.mu.Unlock()
	for _, id := range wanted {
		w.leaser.Want(id)
	}
	w.clock.Advance(defaultTenantLeaseWakeGap)
	w.round(t)
	if got := limits(); !slices.Equal(got, []int{1, 4, 2}) {
		t.Fatalf("claim limits %v, want [1 4 2]", got)
	}
	// Two Activated after the held-back round start one round (11 of 14 held,
	// chained at maxNew), whose successor takes the last 3 and chains nothing.
	w.waiting(t, defaultTenantLeaseRound)
	backlog.Store(0)
	w.leaser.Activated()
	w.leaser.Activated()
	w.waiting(t, defaultTenantLeaseWakeGap)
	w.clock.Advance(defaultTenantLeaseWakeGap)
	if held := w.round(t); len(held) != 11 {
		t.Fatalf("fourth round held %d, want 11", len(held))
	}
	w.waiting(t, defaultTenantLeaseRound)
	w.waiting(t, defaultTenantLeaseWakeGap)
	w.clock.Advance(defaultTenantLeaseWakeGap)
	if held := w.round(t); len(held) != 14 {
		t.Fatalf("fifth round held %d, want 14", len(held))
	}
	// An Activated with no held-back round wakes nothing.
	w.waiting(t, defaultTenantLeaseRound)
	w.leaser.Activated()
	select {
	case got := <-w.clock.afters:
		t.Fatalf("Activated after a round that was not held back started a wait of %s", got)
	case <-time.After(50 * time.Millisecond):
	}
	w.noRound(t)
}

// Any number of wakes before a round starts coalesce into that one round.
func TestTenantLeaserWakesCoalesce(t *testing.T) {
	w := newWakeTestLeaser(t, tenant.NewID())
	for range 10 {
		w.leaser.Wake()
	}
	w.start()
	defer w.stop(t)
	// The first round serves the ten wakes: Run waits the round interval.
	w.round(t)
	w.waiting(t, defaultTenantLeaseRound)
	for range 10 {
		w.leaser.Wake()
	}
	w.waiting(t, defaultTenantLeaseWakeGap)
	// Wakes during the gap join the round that ends it.
	for range 10 {
		w.leaser.Wake()
	}
	w.clock.Advance(defaultTenantLeaseWakeGap)
	w.round(t)
	w.waiting(t, defaultTenantLeaseRound)
	w.noRound(t)
}

// Want hands the tenant to exactly the next round's claim, deduplicated and
// bounded, then clears it.
func TestTenantLeaserWantReachesTheNextRound(t *testing.T) {
	wanted := tenant.NewID()
	w := newWakeTestLeaser(t)
	w.start()
	defer w.stop(t)
	w.round(t)
	w.waiting(t, defaultTenantLeaseRound)
	w.leaser.Want(wanted)
	w.leaser.Want(wanted)
	w.waiting(t, defaultTenantLeaseWakeGap)
	w.clock.Advance(defaultTenantLeaseWakeGap)
	w.round(t)
	w.store.mu.Lock()
	got := append([]tenant.ID(nil), w.store.wanted...)
	w.store.mu.Unlock()
	if !slices.Equal(got, []tenant.ID{wanted}) {
		t.Fatalf("woken round wanted %v, want [%s]", got, wanted)
	}
	w.waiting(t, defaultTenantLeaseRound)
	w.clock.Advance(defaultTenantLeaseRound)
	w.round(t)
	w.store.mu.Lock()
	got = append([]tenant.ID(nil), w.store.wanted...)
	w.store.mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("the round after wanted %v, want none", got)
	}

	bounded := newTenantLeaserWithStore(w.store, "h2", "https://h2.cell.test:8443", nil)
	for range maxTenantLeaseWants + 10 {
		bounded.Want(tenant.NewID())
	}
	if taken := bounded.takeWants(); len(taken) != maxTenantLeaseWants {
		t.Fatalf("wants held %d tenants, want at most %d", len(taken), maxTenantLeaseWants)
	}
}

// Cancel during a wake gap returns at once, and a wake after Run returned
// neither blocks nor runs a round.
func TestTenantLeaserStopsDuringAWakeGap(t *testing.T) {
	w := newWakeTestLeaser(t, tenant.NewID())
	w.start()
	w.round(t)
	w.waiting(t, defaultTenantLeaseRound)
	w.leaser.Wake()
	w.waiting(t, defaultTenantLeaseWakeGap)
	w.stop(t)
	if _, held := w.leaser.Lease(w.store.tenants[0]); held {
		t.Fatal("tenant still held after Run returned")
	}
	for range 3 {
		w.leaser.Wake()
		w.leaser.Want(tenant.NewID())
	}
	w.noRound(t)
}

// A tenant a round was asked for but did not claim (erasing, shed by every
// process, or past maxNew) is not wanted again until a round interval after
// that round started: its device's 1 s retries would otherwise run a woken
// round every wake gap. A failed round cools its wants down the same way.
func TestTenantLeaserUnclaimedWantCoolsDownForARound(t *testing.T) {
	unclaimable, claimable := tenant.NewID(), tenant.NewID()
	w := newWakeTestLeaser(t)
	w.start()
	defer w.stop(t)
	w.round(t)
	w.waiting(t, defaultTenantLeaseRound)

	wantedBy := func() []tenant.ID {
		w.store.mu.Lock()
		defer w.store.mu.Unlock()
		return append([]tenant.ID(nil), w.store.wanted...)
	}
	pending := func() int {
		w.leaser.mu.Lock()
		defer w.leaser.mu.Unlock()
		return len(w.leaser.wants)
	}
	noWake := func(at string) {
		t.Helper()
		select {
		case delay := <-w.clock.afters:
			t.Fatalf("%s: Run started a %s wait; want no wake", at, delay)
		case <-time.After(50 * time.Millisecond):
		}
	}

	// The fake store claims only its own tenants: the wanted one is not.
	w.leaser.Want(unclaimable)
	w.waiting(t, defaultTenantLeaseWakeGap)
	w.clock.Advance(defaultTenantLeaseWakeGap)
	failedAt := w.clock.Now()
	if held := w.round(t); holds(held, unclaimable) {
		t.Fatalf("round held %+v, want the wanted tenant unclaimed", held)
	}
	if got := wantedBy(); !slices.Equal(got, []tenant.ID{unclaimable}) {
		t.Fatalf("woken round wanted %v", got)
	}
	w.waiting(t, defaultTenantLeaseRound)

	// Within the round interval it is neither wanted nor wakes a round.
	w.clock.Advance(defaultTenantLeaseRound - time.Millisecond)
	for range 5 {
		w.leaser.Want(unclaimable)
	}
	if n := pending(); n != 0 {
		t.Fatalf("%d wants pending after cooling-down Wants, want 0", n)
	}
	noWake("cooling down")

	// Another tenant is still wanted meanwhile.
	w.store.mu.Lock()
	w.store.tenants = append(w.store.tenants, claimable)
	w.store.mu.Unlock()
	w.leaser.Want(claimable)
	if held := w.round(t); !holds(held, claimable) {
		t.Fatalf("round held %+v, want the other wanted tenant", held)
	}
	if got := wantedBy(); !slices.Equal(got, []tenant.ID{claimable}) {
		t.Fatalf("round wanted %v, want only the other tenant", got)
	}
	w.waiting(t, defaultTenantLeaseRound)

	// A round interval after the round that left it unclaimed, it is
	// wanted again.
	w.clock.Advance(failedAt.Add(defaultTenantLeaseRound).Sub(w.clock.Now()))
	w.leaser.Want(unclaimable)
	w.waiting(t, defaultTenantLeaseWakeGap-time.Millisecond)
	w.clock.Advance(defaultTenantLeaseWakeGap - time.Millisecond)
	w.round(t)
	if got := wantedBy(); !slices.Equal(got, []tenant.ID{unclaimable}) {
		t.Fatalf("round after the cool-down wanted %v", got)
	}
	w.waiting(t, defaultTenantLeaseRound)

	// A failed round's wants cool down too.
	failing := tenant.NewID()
	w.store.mu.Lock()
	w.store.failing["h1"] = true
	w.store.mu.Unlock()
	w.leaser.Want(failing)
	w.waiting(t, defaultTenantLeaseWakeGap)
	w.clock.Advance(defaultTenantLeaseWakeGap)
	w.waiting(t, defaultTenantLeaseRound)
	if got := wantedBy(); !slices.Equal(got, []tenant.ID{failing}) {
		t.Fatalf("failed round wanted %v", got)
	}
	w.leaser.Want(failing)
	if n := pending(); n != 0 {
		t.Fatalf("%d wants pending after a failed round's Want, want 0", n)
	}
	noWake("after a failed round")
	w.noRound(t)
}

// The cool-down set is bounded: past maxTenantLeaseCoolDowns tenants a round
// leaves unclaimed are not remembered (they may be wanted again), and a
// round forgets the ones whose interval passed.
func TestTenantLeaserCoolDownsAreBounded(t *testing.T) {
	clock := newFakeLeaserClock()
	leaser := newTenantLeaserWithStore(newFakeLeaseStore(clock), "h1", "https://h1.cell.test:8443", nil)
	leaser.clock = clock
	for range 5 {
		for range maxTenantLeaseWants {
			leaser.Want(tenant.NewID())
		}
		if err := leaser.runRound(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	leaser.mu.Lock()
	n := len(leaser.coolDowns)
	leaser.mu.Unlock()
	if want := min(5*maxTenantLeaseWants, maxTenantLeaseCoolDowns); n != want {
		t.Fatalf("%d cool-downs after five rounds, want %d", n, want)
	}
	clock.Advance(defaultTenantLeaseRound)
	if err := leaser.runRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	leaser.mu.Lock()
	n = len(leaser.coolDowns)
	leaser.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d cool-downs a round interval later, want 0", n)
	}
}

// The held-tenant gauge counts the leases the last round left this process,
// and carries no label at all (no tenant, no holder).
func TestTenantLeaserMetricsCountHeldLeasesWithoutLabels(t *testing.T) {
	clock := newFakeLeaserClock()
	first, second := tenant.NewID(), tenant.NewID()
	store := newFakeLeaseStore(clock, first, second)
	leaser, _ := newTestTenantLeaser(store, clock, "h1", 30*time.Second)
	gauge := func(held int) string {
		return "# HELP plainpost_node_tenant_runtimes_held Tenant runtime leases this process holds; sum across processes for the cell.\n# TYPE plainpost_node_tenant_runtimes_held gauge\nplainpost_node_tenant_runtimes_held " + string(rune('0'+held)) + "\n"
	}
	if metrics := string(leaser.Metrics()); metrics != gauge(0) {
		t.Fatalf("metrics before a round = %q", metrics)
	}
	if err := leaser.runRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	if metrics := string(leaser.Metrics()); metrics != gauge(2) {
		t.Fatalf("metrics after claiming two = %q", metrics)
	}
	leaser.Shed(second)
	if err := leaser.runRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	metrics := string(leaser.Metrics())
	if metrics != gauge(1) {
		t.Fatalf("metrics after shedding one = %q", metrics)
	}
	if strings.Contains(metrics, "{") || strings.Contains(metrics, first.String()) || strings.Contains(metrics, "h1") {
		t.Fatalf("metrics carry a label or an identifier: %q", metrics)
	}
}
