package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

func balanceOf(tenants, holders, held int64) nodepostgres.TenantRuntimeBalance {
	return nodepostgres.TenantRuntimeBalance{Tenants: tenants, Holders: holders, Held: held}
}

func TestTenantFairShareAndTolerance(t *testing.T) {
	for _, test := range []struct{ tenants, holders, share, tolerance int64 }{
		{0, 1, 0, 2},
		{10, 1, 10, 2},
		{10, 2, 5, 2},
		{11, 2, 6, 2},
		{10, 3, 4, 2},
		{100, 2, 50, 5},
		{101, 2, 51, 6},
		{10, 0, 10, 2},
	} {
		share := tenantFairShare(balanceOf(test.tenants, test.holders, 0))
		if share != test.share || tenantShedTolerance(share) != test.tolerance {
			t.Errorf("%d tenants, %d holders: share %d, tolerance %d; want %d, %d", test.tenants, test.holders, share, tenantShedTolerance(share), test.share, test.tolerance)
		}
	}
}

// Shedding starts only above share + tolerance, goes on down to the share,
// and does not start again inside the band.
func TestTenantShedPolicyHasHysteresis(t *testing.T) {
	var policy tenantShedPolicy
	for _, step := range []struct {
		held int64
		want bool
	}{{50, false}, {55, false}, {56, true}, {55, true}, {51, true}, {50, false}, {55, false}, {56, true}} {
		if got := policy.wantsShed(balanceOf(100, 2, step.held)); got != step.want {
			t.Fatalf("held %d: wantsShed = %t, want %t", step.held, got, step.want)
		}
	}
}

func TestLoneProcessNeverSheds(t *testing.T) {
	var policy tenantShedPolicy
	for _, held := range []int64{0, 1, 500, 1000} {
		if policy.wantsShed(balanceOf(1000, 1, held)) {
			t.Fatalf("a lone process holding %d of 1000 sheds", held)
		}
	}
}

// A share that rises (a holder died) ends a shed in progress.
func TestTenantShedStopsWhenAHolderDies(t *testing.T) {
	var policy tenantShedPolicy
	if !policy.wantsShed(balanceOf(10, 2, 10)) {
		t.Fatal("10 of 10 with two holders does not shed")
	}
	if policy.wantsShed(balanceOf(10, 1, 9)) {
		t.Fatal("still shedding alone")
	}
}

func TestPickShedCandidateSkipsBusyAndYoungTenants(t *testing.T) {
	now := time.Unix(1_900_000_000, 0)
	old, older, busy, young := tenant.NewID(), tenant.NewID(), tenant.NewID(), tenant.NewID()
	candidates := []shedCandidate{
		{id: older, startedAt: now.Add(-time.Hour)},
		{id: old, startedAt: now.Add(-2 * time.Minute)},
		{id: busy, startedAt: now.Add(-90 * time.Second)},
		{id: young, startedAt: now.Add(-time.Second)},
	}
	id, found := pickShedCandidate(candidates, []tenant.ID{busy}, nil, now, time.Minute)
	if !found || id != old {
		t.Fatalf("picked %v, %t; want the latest started that is neither busy nor young", id, found)
	}
	if _, found := pickShedCandidate(candidates[2:], []tenant.ID{busy}, nil, now, time.Minute); found {
		t.Fatal("picked a busy or young tenant")
	}
	if _, found := pickShedCandidate(nil, nil, nil, now, time.Minute); found {
		t.Fatal("picked from nothing")
	}
	// A tie falls to the lower ID, whichever way the map iterated.
	first, second := tenant.NewID(), tenant.NewID()
	if first.String() > second.String() {
		first, second = second, first
	}
	at := now.Add(-time.Hour)
	for _, order := range [][]shedCandidate{{{id: first, startedAt: at}, {id: second, startedAt: at}}, {{id: second, startedAt: at}, {id: first, startedAt: at}}} {
		if id, _ := pickShedCandidate(order, nil, nil, now, time.Minute); id != first {
			t.Fatalf("tie picked %v, want %v", id, first)
		}
	}
}

// rebalanceTest drives a rebalancer whose hand-overs wait on release.
type rebalanceTest struct {
	rebalancer *tenantRebalancer
	now        time.Time
	candidates []shedCandidate
	dueErr     error
	due        []tenant.ID
	mu         sync.Mutex
	started    []tenant.ID
	begun      chan struct{}
	release    chan error
	// holder is the address holderOf answers for any tenant.
	holder string
}

func newRebalanceTest() *rebalanceTest {
	test := &rebalanceTest{now: time.Unix(1_900_000_000, 0), begun: make(chan struct{}, 16), release: make(chan error, 16)}
	test.rebalancer = &tenantRebalancer{
		candidates: func() []shedCandidate { return test.candidates },
		due: func(context.Context, time.Time) ([]tenant.ID, error) {
			return test.due, test.dueErr
		},
		handOver: func(_ context.Context, id tenant.ID) error {
			test.mu.Lock()
			test.started = append(test.started, id)
			test.mu.Unlock()
			test.begun <- struct{}{}
			return <-test.release
		},
		holderOf: func(context.Context, tenant.ID) (string, bool, error) {
			test.mu.Lock()
			defer test.mu.Unlock()
			return test.holder, test.holder != "", nil
		},
		self: "https://self", now: func() time.Time { test.mu.Lock(); defer test.mu.Unlock(); return test.now },
		gap: 10 * time.Second, minAge: time.Minute, stopBound: time.Second, pause: 2 * time.Minute,
		failures: map[tenant.ID]shedFailure{},
	}
	test.holder = "https://other"
	return test
}

func (test *rebalanceTest) startedTenants() []tenant.ID {
	test.mu.Lock()
	defer test.mu.Unlock()
	return slices.Clone(test.started)
}

func (test *rebalanceTest) handOvers() int {
	test.mu.Lock()
	defer test.mu.Unlock()
	return len(test.started)
}

func (test *rebalanceTest) waitIdle(t *testing.T) {
	t.Helper()
	waitForTenant(t, 5*time.Second, "the hand-over to end", func() bool {
		test.rebalancer.mu.Lock()
		defer test.rebalancer.mu.Unlock()
		return test.rebalancer.inFlight == nil
	})
}

// One stop at a time, and one start per round interval however often rounds
// run; below the band nothing starts.
func TestTenantRebalancerIsRateBounded(t *testing.T) {
	test := newRebalanceTest()
	test.candidates = []shedCandidate{{id: tenant.NewID(), startedAt: test.now.Add(-time.Hour)}, {id: tenant.NewID(), startedAt: test.now.Add(-time.Hour)}}
	ctx := context.Background()
	test.rebalancer.round(ctx, balanceOf(100, 2, 55))
	if test.handOvers() != 0 {
		t.Fatal("handed over inside the tolerance")
	}
	over := balanceOf(100, 2, 80)
	test.rebalancer.round(ctx, over)
	<-test.begun
	// In flight: later rounds start nothing, even past the gap.
	test.now = test.now.Add(time.Minute)
	test.rebalancer.round(ctx, over)
	test.rebalancer.round(ctx, over)
	if got := test.handOvers(); got != 1 {
		t.Fatalf("hand-overs while one is in flight = %d, want 1", got)
	}
	test.release <- nil
	test.waitIdle(t)
	// Done, past the gap: the next one starts. Within its gap, a woken round
	// starts none.
	test.rebalancer.round(ctx, over)
	<-test.begun
	test.release <- nil
	test.waitIdle(t)
	test.now = test.now.Add(9 * time.Second)
	test.rebalancer.round(ctx, over)
	if got := test.handOvers(); got != 2 {
		t.Fatalf("hand-overs inside the gap = %d, want 2", got)
	}
}

func TestTenantRebalancerSkipsWithoutASafeTenant(t *testing.T) {
	test := newRebalanceTest()
	busy := tenant.NewID()
	test.candidates = []shedCandidate{{id: busy, startedAt: test.now.Add(-time.Hour)}}
	over := balanceOf(100, 2, 80)
	ctx := context.Background()
	test.due = []tenant.ID{busy}
	test.rebalancer.round(ctx, over)
	test.due, test.dueErr = nil, errors.New("database down")
	test.rebalancer.round(ctx, over)
	if got := test.handOvers(); got != 0 {
		t.Fatalf("hand-overs = %d; a busy tenant, or an unknown due list, hands nothing over", got)
	}
	test.dueErr = nil
	test.rebalancer.round(ctx, over)
	<-test.begun
	test.release <- errors.New("stop failed")
	test.waitIdle(t)
}

// staleRoundStore returns extra claims too: a round that renewed a lease just
// before its release and came back after it.
type staleRoundStore struct {
	*fakeLeaseStore
	extra []nodepostgres.TenantRuntimeClaim
}

func (store *staleRoundStore) ClaimWantedTenantRuntimes(ctx context.Context, holder, address string, ttl time.Duration, maxNew int, exclude, want []tenant.ID) ([]nodepostgres.TenantRuntimeClaim, error) {
	claims, err := store.fakeLeaseStore.ClaimWantedTenantRuntimes(ctx, holder, address, ttl, maxNew, exclude, want)
	return append(claims, store.extra...), err
}

// The forfeit ends the tenure at once, and a late round's result at that
// fence does not bring it back: otherwise the registry would start a runtime
// on a released lease while another process claims the next fence.
func TestLeaserForfeitEndsTheTenureAndIgnoresALateRound(t *testing.T) {
	clock := newFakeLeaserClock()
	id, other := tenant.NewID(), tenant.NewID()
	fake := newFakeLeaseStore(clock, id, other)
	store := &staleRoundStore{fakeLeaseStore: fake}
	leaser, applied := newTestTenantLeaser(store, clock, "h1", 30*time.Second)
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	lease, ok := leaser.Lease(id)
	if !ok {
		t.Fatal("not held")
	}
	claim := lease.(*tenantLease).Claim()
	if err := fake.ReleaseTenantRuntime(ctx, "h1", claim); err != nil {
		t.Fatal(err)
	}
	leaser.Forfeit(claim, true)
	if err, lost := lostNow(lease); !lost || !errors.Is(err, errTenantLeaseLost) {
		t.Fatalf("Lost() after the forfeit = %v, %t", err, lost)
	}
	if _, held := leaser.Lease(id); held {
		t.Fatal("the forfeited tenure is still handed out")
	}
	store.extra = []nodepostgres.TenantRuntimeClaim{claim}
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if _, held := leaser.Lease(id); held {
		t.Fatal("a late round brought the forfeited tenure back")
	}
	if slices.ContainsFunc(applied.last(), func(held nodepostgres.TenantRuntimeClaim) bool { return held.Tenant == id }) {
		t.Fatal("a late round applied the forfeited tenure")
	}
	if _, held := leaser.Lease(other); !held {
		t.Fatal("the forfeit dropped another tenant")
	}
	// A later tenure, at a higher fence, is a tenure like any other.
	store.extra = []nodepostgres.TenantRuntimeClaim{{Tenant: id, Fence: claim.Fence + 1}}
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if _, held := leaser.Lease(id); !held {
		t.Fatal("a later tenure of the forfeited tenant was ignored")
	}
}

// For the hold (two rounds) every round excludes the tenant, and so neither
// the fair share nor a want takes it back; then it is claimable again.
func TestLeaserHoldsAForfeitedTenantForTwoRounds(t *testing.T) {
	clock := newFakeLeaserClock()
	id := tenant.NewID()
	store := newFakeLeaseStore(clock, id)
	leaser, _ := newTestTenantLeaser(store, clock, "h1", 30*time.Second)
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	lease, _ := leaser.Lease(id)
	claim := lease.(*tenantLease).Claim()
	if err := store.ReleaseTenantRuntime(ctx, "h1", claim); err != nil {
		t.Fatal(err)
	}
	leaser.Forfeit(claim, true)
	leaser.Want(id)
	for range 2 {
		if err := leaser.runRound(ctx); err != nil {
			t.Fatal(err)
		}
		if _, held := leaser.Lease(id); held {
			t.Fatal("the process took a held-off tenant back")
		}
		if !slices.Contains(store.excluded, id) {
			t.Fatalf("excluded = %v, want the held-off tenant", store.excluded)
		}
		clock.Advance(leaser.round - time.Millisecond)
	}
	clock.Advance(2 * time.Millisecond)
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(store.excluded, id) {
		t.Fatal("the hold did not end")
	}
	again, held := leaser.Lease(id)
	if !held || again.(*tenantLease).Claim().Fence != claim.Fence+1 {
		t.Fatalf("after the hold: held %t; want the tenant reclaimed at the next fence", held)
	}
}

// A release that failed may leave the lease live until its expiry: the hold
// lasts that ttl, so no round renews and re-adopts it before it lapses.
func TestLeaserHoldsAnUnreleasedForfeitUntilItLapses(t *testing.T) {
	clock := newFakeLeaserClock()
	id := tenant.NewID()
	store := newFakeLeaseStore(clock, id)
	leaser, _ := newTestTenantLeaser(store, clock, "h1", 30*time.Second)
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	lease, _ := leaser.Lease(id)
	claim := lease.(*tenantLease).Claim()
	expiry := store.expiry(id)
	leaser.Forfeit(claim, false)
	for clock.Now().Before(expiry) {
		if err := leaser.runRound(ctx); err != nil {
			t.Fatal(err)
		}
		if store.expiry(id) != expiry {
			t.Fatal("a round renewed the forfeited lease")
		}
		if _, held := leaser.Lease(id); held {
			t.Fatal("a round re-adopted the forfeited lease")
		}
		clock.Advance(leaser.round)
	}
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if again, held := leaser.Lease(id); !held || again.(*tenantLease).Claim().Fence != claim.Fence+1 {
		t.Fatalf("after the lapse: held %t; want a new tenure", held)
	}
}

// Every successful round checks in and hands on the balance; a failed read
// fails neither the round nor its renewals. On return the process checks out.
func TestLeaserChecksInEveryRoundAndOutOnReturn(t *testing.T) {
	clock := newFakeLeaserClock()
	store := newFakeLeaseStore(clock, tenant.NewID(), tenant.NewID())
	leaser, applied := newTestTenantLeaser(store, clock, "h1", 30*time.Second)
	var balances []nodepostgres.TenantRuntimeBalance
	leaser.rebalance = func(_ context.Context, balance nodepostgres.TenantRuntimeBalance) {
		balances = append(balances, balance)
	}
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if len(balances) != 1 || balances[0].Tenants != 2 || balances[0].Holders != 1 || balances[0].Held != 2 {
		t.Fatalf("balances = %+v, want one of 2 tenants, 1 holder, 2 held", balances)
	}
	if _, in := store.checkedIn["h1"]; !in {
		t.Fatal("the round did not check in")
	}
	store.balanceFailing = true
	if err := leaser.runRound(ctx); err != nil {
		t.Fatalf("a failed balance read failed the round: %v", err)
	}
	if len(balances) != 1 || applied.count() != 2 {
		t.Fatalf("balances %d, applied rounds %d; want 1, 2", len(balances), applied.count())
	}
	store.balanceFailing = false
	leaser.releaseAll(ctx)
	if _, in := store.checkedIn["h1"]; in {
		t.Fatal("the process did not check out on return")
	}
}

// handOverRegistry is a registry with one running tenant and its events.
func handOverRegistry(t *testing.T, release func() error, stop func(context.Context, tenant.ID) error) (*tenantRegistry, tenant.Record, *[]string) {
	t.Helper()
	a := registryTestRecord(t, "a-1.tail0000.ts.net")
	var mu sync.Mutex
	events := &[]string{}
	record := func(event string) {
		mu.Lock()
		defer mu.Unlock()
		*events = append(*events, event)
	}
	nodes := &registryTestNodes{stop: func(ctx context.Context, id tenant.ID) error {
		record("stop")
		if stop != nil {
			return stop(ctx, id)
		}
		return nil
	}}
	var registry *tenantRegistry
	registry = newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, func(settings *tenantRegistryConfig) {
		settings.Release = func(context.Context, tenant.ID, nodesync.ProcessLease) error {
			record("release")
			return release()
		}
		settings.Forfeit = func(id tenant.ID, _ nodesync.ProcessLease, released bool) {
			registry.mu.Lock()
			stopping := registry.stopping[id] != nil
			registry.mu.Unlock()
			if released {
				record("forfeit")
			} else {
				record("forfeit-unreleased")
			}
			if !stopping {
				record("not-stopping")
			}
		}
	})
	if _, err := registry.Activate(context.Background(), a, newRegistryTestLease()); err != nil {
		t.Fatal(err)
	}
	return registry, a, events
}

// A hand-over stops, releases, and forfeits the tenure while the tenant still
// counts as stopping, so no reconcile can start it on the released tenure.
func TestTenantRegistryHandOverStopsThenReleasesThenForfeits(t *testing.T) {
	registry, a, events := handOverRegistry(t, func() error { return nil }, nil)
	if err := registry.handOver(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(*events, ","); got != "stop,release,forfeit" {
		t.Fatalf("events = %s", got)
	}
	if _, local := registry.Local(a.ID); local {
		t.Fatal("the tenant is still local")
	}
	if err := registry.handOver(context.Background(), a.ID); !errors.Is(err, errTenantNotHandedOver) {
		t.Fatalf("second hand-over = %v", err)
	}
}

// A failed stop releases and forfeits nothing: the runtime may still run.
func TestTenantRegistryFailedHandOverStopKeepsTheTenure(t *testing.T) {
	registry, a, events := handOverRegistry(t, func() error { return nil }, func(context.Context, tenant.ID) error { return errors.New("stuck") })
	if err := registry.handOver(context.Background(), a.ID); err == nil {
		t.Fatal("a failed stop reported success")
	}
	if got := strings.Join(*events, ","); got != "stop" {
		t.Fatalf("events = %s; a failed stop must not release or forfeit", got)
	}
}

// A failed release still forfeits: it may have committed before its error.
func TestTenantRegistryFailedHandOverReleaseStillForfeits(t *testing.T) {
	registry, a, events := handOverRegistry(t, func() error { return errors.New("connection lost") }, nil)
	if err := registry.handOver(context.Background(), a.ID); err != nil {
		t.Fatalf("handOver = %v", err)
	}
	if got := strings.Join(*events, ","); got != "stop,release,forfeit-unreleased" {
		t.Fatalf("events = %s", got)
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.failedStops[a.ID] != nil {
		t.Fatal("a stopped runtime was recorded as a failed stop")
	}
}

func TestShedCandidatesSkipUnsafeTenants(t *testing.T) {
	healthy := registryTestRecord(t, "a-1.tail0000.ts.net")
	failed := registryTestRecord(t, "b-1.tail0000.ts.net")
	backingOff := registryTestRecord(t, "c-1.tail0000.ts.net")
	stopFailed := registryTestRecord(t, "d-1.tail0000.ts.net")
	unheld := registryTestRecord(t, "e-1.tail0000.ts.net")
	erasing := registryTestRecord(t, "f-1.tail0000.ts.net")
	erasing.Lifecycle = tenant.Erasing
	replaced := registryTestRecord(t, "g-1.tail0000.ts.net")
	records := []tenant.Record{healthy, failed, backingOff, stopFailed, unheld, erasing, replaced}
	directory := registryTestDirectory{}
	current := map[tenant.ID]nodesync.ProcessLease{}
	for _, record := range records {
		directory[record.Origin] = record
		current[record.ID] = newRegistryTestLease()
	}
	nodes := &registryTestNodes{}
	clock := newRegistryTestClock()
	registry := newRegistryForTest(t, directory, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(id tenant.ID) (nodesync.ProcessLease, bool) {
			lease, held := current[id]
			return lease, held
		}
		settings.Now = clock.Now
	})
	ctx := context.Background()
	for _, record := range records {
		if _, err := registry.Activate(ctx, record, current[record.ID]); err != nil {
			t.Fatal(err)
		}
		if record.ID != unheld.ID {
			registry.held[record.ID] = true
		}
	}
	running, _ := registry.Local(failed.ID)
	running.fail(errors.New("runtime failed"))
	registry.restartAt[backingOff.ID] = clock.Now().Add(time.Minute)
	registry.failedStops[stopFailed.ID] = &failedStop{}
	current[replaced.ID] = newRegistryTestLease()
	candidates := registry.shedCandidates()
	if len(candidates) != 1 || candidates[0].id != healthy.ID {
		t.Fatalf("candidates = %+v, want only the healthy tenant", candidates)
	}
	registry.closeForTest()
	if candidates := registry.shedCandidates(); len(candidates) != 0 {
		t.Fatalf("a closed registry offers %+v", candidates)
	}
}

// A forfeit that lands after the claim returned and before the round adopts
// its result must win: adopting would re-create the lease at the released
// fence, the registry would start a runtime on it, and another process may
// already hold the next fence.
func TestLeaserForfeitBetweenClaimAndAdoptIsNotUndone(t *testing.T) {
	clock := newFakeLeaserClock()
	id := tenant.NewID()
	store := newFakeLeaseStore(clock, id)
	leaser, applied := newTestTenantLeaser(store, clock, "h1", 30*time.Second)
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	lease, _ := leaser.Lease(id)
	claim := lease.(*tenantLease).Claim()
	leaser.beforeAdopt = func() {
		leaser.beforeAdopt = nil
		leaser.Forfeit(claim, true)
	}
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if _, held := leaser.Lease(id); held {
		t.Fatal("the round re-created the forfeited tenure")
	}
	if slices.ContainsFunc(applied.last(), func(held nodepostgres.TenantRuntimeClaim) bool { return held.Tenant == id }) {
		t.Fatal("the round applied the forfeited tenure")
	}
}

// A forfeit that lands just after the adoption ends the adopted lease.
func TestLeaserForfeitDuringApplyEndsTheAdoptedLease(t *testing.T) {
	clock := newFakeLeaserClock()
	id := tenant.NewID()
	store := newFakeLeaseStore(clock, id)
	leaser, _ := newTestTenantLeaser(store, clock, "h1", 30*time.Second)
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	lease, _ := leaser.Lease(id)
	claim := lease.(*tenantLease).Claim()
	leaser.apply = func(context.Context, []nodepostgres.TenantRuntimeClaim) { leaser.Forfeit(claim, true) }
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if _, held := leaser.Lease(id); held {
		t.Fatal("the adopted lease outlived the forfeit")
	}
}

func TestPickShedCandidateSkipsSlowRequestsAndRecentFailures(t *testing.T) {
	now := time.Unix(1_900_000_000, 0)
	started := now.Add(-time.Hour)
	slow, young, failed, retried := tenant.NewID(), tenant.NewID(), tenant.NewID(), tenant.NewID()
	excluded := map[tenant.ID]shedFailure{failed: {failures: 1, until: now.Add(time.Minute)}, retried: {failures: 1, until: now}}
	id, found := pickShedCandidate([]shedCandidate{
		{id: slow, startedAt: started.Add(time.Minute), oldestRequest: now.Add(-tenantShedBusyAfter)},
		{id: failed, startedAt: started.Add(time.Minute)},
	}, nil, excluded, now, time.Minute)
	if found {
		t.Fatalf("picked %v, a tenant with a slow request or a recent failure", id)
	}
	// A young request is expected to end within the drain; an exclusion ends.
	for _, candidate := range []shedCandidate{{id: young, startedAt: started, oldestRequest: now.Add(-time.Second)}, {id: retried, startedAt: started}} {
		if id, found := pickShedCandidate([]shedCandidate{candidate}, nil, excluded, now, time.Minute); !found || id != candidate.id {
			t.Fatalf("picked %v, %t; want %v", id, found, candidate.id)
		}
	}
}

// A hand-over that fails excludes its tenant for 15 minutes, then 30, even
// though the restart makes it the newest node; other tenants go on meanwhile.
func TestTenantRebalancerExcludesAFailedHandOver(t *testing.T) {
	test := newRebalanceTest()
	bad, good := tenant.NewID(), tenant.NewID()
	ctx := context.Background()
	over := balanceOf(100, 2, 80)
	// The failed tenant restarted just now: it is the newest of the two.
	candidates := func() []shedCandidate {
		return []shedCandidate{{id: bad, startedAt: test.now.Add(-2 * time.Minute)}, {id: good, startedAt: test.now.Add(-time.Hour)}}
	}
	test.candidates = candidates()
	test.rebalancer.round(ctx, over)
	<-test.begun
	test.release <- errors.New("did not drain")
	test.waitIdle(t)
	if got := test.startedTenants(); len(got) != 1 || got[0] != bad {
		t.Fatalf("first hand-over = %v, want the newest", got)
	}
	test.now = test.now.Add(time.Minute)
	test.candidates = candidates()
	test.rebalancer.round(ctx, over)
	<-test.begun
	test.release <- nil
	test.waitIdle(t)
	if got := test.startedTenants(); len(got) != 2 || got[1] != good {
		t.Fatalf("after the failure: %v, want the other tenant", got)
	}
	// Alone, it stays out until 15 minutes passed.
	test.now = test.now.Add(13 * time.Minute)
	test.candidates = []shedCandidate{{id: bad, startedAt: test.now.Add(-time.Hour)}}
	test.rebalancer.round(ctx, over)
	if got := len(test.startedTenants()); got != 2 {
		t.Fatalf("hand-overs inside the exclusion = %d", got)
	}
	test.now = test.now.Add(2 * time.Minute)
	test.rebalancer.round(ctx, over)
	<-test.begun
	test.release <- errors.New("did not drain")
	test.waitIdle(t)
	test.rebalancer.mu.Lock()
	failure := test.rebalancer.failures[bad]
	test.rebalancer.mu.Unlock()
	if failure.failures != 2 || failure.until.Sub(test.now) != 30*time.Minute {
		t.Fatalf("second failure = %+v (%s); want a doubled exclusion", failure, failure.until.Sub(test.now))
	}
}

// A stop that runs past the bound frees the next hand-over, and its real outcome
// counts when it ends: finishing late is no failure, and the tenant is awaited.
func TestTenantRebalancerRecordsALateStopsRealOutcome(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{{"success", nil}, {"failure", errors.New("did not stop")}} {
		t.Run(test.name, func(t *testing.T) {
			rebalance := newRebalanceTest()
			rebalance.rebalancer.stopBound = 10 * time.Millisecond
			slow := tenant.NewID()
			rebalance.candidates = []shedCandidate{{id: slow, startedAt: rebalance.now.Add(-time.Hour)}}
			rebalance.rebalancer.round(context.Background(), balanceOf(100, 2, 80))
			<-rebalance.begun
			rebalance.waitIdle(t)
			rebalance.rebalancer.mu.Lock()
			if rebalance.rebalancer.failures[slow].failures != 0 {
				t.Fatal("excluded before the stop ended")
			}
			rebalance.rebalancer.mu.Unlock()
			rebalance.release <- test.err
			waitForTenant(t, 5*time.Second, "the outcome", func() bool {
				rebalance.rebalancer.mu.Lock()
				defer rebalance.rebalancer.mu.Unlock()
				if test.err != nil {
					return rebalance.rebalancer.failures[slow].failures == 1
				}
				return rebalance.rebalancer.awaiting == slow
			})
		})
	}
}

// A hand-over nobody took (the receiver died) pauses shedding past a check-in's
// expiry, so a peer's crash costs one tenant, not one per round.
func TestTenantRebalancerPausesWhenNobodyTookATenant(t *testing.T) {
	test := newRebalanceTest()
	ctx := context.Background()
	over := balanceOf(100, 2, 80)
	test.candidates = []shedCandidate{{id: tenant.NewID(), startedAt: test.now.Add(-time.Hour)}, {id: tenant.NewID(), startedAt: test.now.Add(-time.Hour)}}
	test.rebalancer.round(ctx, over)
	<-test.begun
	test.release <- nil
	test.waitIdle(t)
	test.mu.Lock()
	test.holder = ""
	test.mu.Unlock()
	// Inside the hold: waiting. Past it: paused.
	test.now = test.now.Add(10 * time.Second)
	test.rebalancer.round(ctx, over)
	test.now = test.now.Add(10 * time.Second)
	test.rebalancer.round(ctx, over)
	test.now = test.now.Add(time.Minute)
	test.rebalancer.round(ctx, over)
	// Reclaimed here is no taker either, and the pause holds even if a holder
	// appears; it ends on time.
	if got := len(test.startedTenants()); got != 1 {
		t.Fatalf("hand-overs after nobody took one = %d, want 1", got)
	}
	test.mu.Lock()
	test.holder = "https://other"
	test.mu.Unlock()
	test.now = test.now.Add(time.Minute)
	test.rebalancer.round(ctx, over)
	<-test.begun
	test.release <- nil
	test.waitIdle(t)
	if got := len(test.startedTenants()); got != 2 {
		t.Fatalf("hand-overs after the pause = %d, want 2", got)
	}
}

// Until a tenant has another holder, the next hand-over waits: a tenant back on
// this process is not taken.
func TestTenantRebalancerWaitsForTheLastTenantsHolder(t *testing.T) {
	test := newRebalanceTest()
	ctx := context.Background()
	over := balanceOf(100, 2, 80)
	test.candidates = []shedCandidate{{id: tenant.NewID(), startedAt: test.now.Add(-time.Hour)}, {id: tenant.NewID(), startedAt: test.now.Add(-time.Hour)}}
	test.rebalancer.round(ctx, over)
	<-test.begun
	test.release <- nil
	test.waitIdle(t)
	test.mu.Lock()
	test.holder = test.rebalancer.self
	test.mu.Unlock()
	test.now = test.now.Add(10 * time.Second)
	test.rebalancer.round(ctx, over)
	if got := len(test.startedTenants()); got != 1 {
		t.Fatalf("hand-overs while the last tenant has no other holder = %d", got)
	}
}

// A process that cannot activate checks in as not ready and sheds nothing.
func TestLeaserNotReadyChecksInAsSuchAndDoesNotRebalance(t *testing.T) {
	clock := newFakeLeaserClock()
	store := newFakeLeaseStore(clock, tenant.NewID())
	leaser, _ := newTestTenantLeaser(store, clock, "h1", 30*time.Second)
	ready := false
	leaser.canReceive = func(context.Context) bool { return ready }
	rebalanced := 0
	leaser.rebalance = func(context.Context, nodepostgres.TenantRuntimeBalance) { rebalanced++ }
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if rebalanced != 0 || store.lastReady {
		t.Fatalf("not ready: rebalanced %d, checked in ready %t", rebalanced, store.lastReady)
	}
	ready = true
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if rebalanced != 1 || !store.lastReady {
		t.Fatalf("ready: rebalanced %d, checked in ready %t", rebalanced, store.lastReady)
	}
}

func TestTenantRegistryActivationHealth(t *testing.T) {
	a := registryTestRecord(t, "a-1.tail0000.ts.net")
	clock := newRegistryTestClock()
	nodes := &registryTestNodes{}
	failing := true
	build := nodes.newNode
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, func(settings *tenantRegistryConfig) {
		settings.Now = clock.Now
		settings.NewNode = func(ctx context.Context, dependencies tenantNodeDependencies) (*tenantNode, error) {
			if failing {
				return nil, errors.New("no key")
			}
			return build(ctx, dependencies)
		}
	})
	ctx := context.Background()
	if !registry.activationHealthy() {
		t.Fatal("a fresh registry is unhealthy")
	}
	if _, err := registry.Activate(ctx, a, newRegistryTestLease()); err == nil {
		t.Fatal("activation succeeded")
	}
	if registry.activationHealthy() {
		t.Fatal("healthy with a failing activation")
	}
	failing = false
	if _, err := registry.Activate(ctx, a, newRegistryTestLease()); err != nil {
		t.Fatal(err)
	}
	if registry.activationHealthy() {
		t.Fatal("healthy right after a failure")
	}
	clock.advance(tenantReceiverCooldown)
	if !registry.activationHealthy() {
		t.Fatal("unhealthy past the cooldown")
	}
	// A stuck activation counts once it passed the limit.
	registry.mu.Lock()
	registry.activatingSince[tenant.NewID()] = clock.Now().Add(-tenantReceiverActivationLimit)
	registry.mu.Unlock()
	if registry.activationHealthy() {
		t.Fatal("healthy with a stuck activation")
	}
}

// admit tracks what a stop would wait for, but not a held delta request, which
// a stop answers at once.
func TestTenantNodeOldestRequestIgnoresHeldDeltas(t *testing.T) {
	record := registryTestRecord(t, "a-1.tail0000.ts.net")
	node := newTenantNodeShell(context.Background(), record, config.Config{})
	entered, leave := make(chan struct{}, 2), make(chan struct{})
	handler := node.admit(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		entered <- struct{}{}
		<-leave
	}))
	serve := func(path string) chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, path, nil))
		}()
		<-entered
		return done
	}
	deltas := serve("/v1/mail/deltas")
	if _, busy := node.oldestRequest(); busy {
		t.Fatal("a held delta request counts")
	}
	other := serve("/v1/messages")
	if _, busy := node.oldestRequest(); !busy {
		t.Fatal("a request does not count")
	}
	close(leave)
	<-deltas
	<-other
	if _, busy := node.oldestRequest(); busy {
		t.Fatal("a finished request still counts")
	}
}

// A key check that reached the provider after the tenant's Forget would cache
// the key for its whole ttl: the check forgets it again once it ends. A tenant
// that came back keeps its key.
func TestKeyCheckEndingAfterAHandOverForgetsTheKey(t *testing.T) {
	a := registryTestRecord(t, "a-1.tail0000.ts.net")
	checking, finish := make(chan struct{}, 1), make(chan struct{})
	var mu sync.Mutex
	forgets := 0
	nodes := &registryTestNodes{}
	var lease nodesync.ProcessLease = newRegistryTestLease()
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, func(settings *tenantRegistryConfig) {
		settings.KeyCheck = func(context.Context, tenant.ID) error {
			checking <- struct{}{}
			<-finish
			return nil
		}
		settings.Forget = func(tenant.ID) {
			mu.Lock()
			defer mu.Unlock()
			forgets++
		}
		settings.Forfeit = func(tenant.ID, nodesync.ProcessLease, bool) {}
	})
	ctx := context.Background()
	if _, err := registry.Activate(ctx, a, lease); err != nil {
		t.Fatal(err)
	}
	registry.checkKeys(ctx)
	<-checking
	if err := registry.handOver(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return forgets }
	afterStop := count()
	close(finish)
	waitForTenant(t, 5*time.Second, "the check's forget", func() bool { return count() > afterStop })
}

// fakeNodeWork is a tenant node's detached runs and jobs.
type fakeNodeWork struct {
	mu      sync.Mutex
	running int
	paused  bool
	resumed int
}

func (work *fakeNodeWork) PauseWork() {
	work.mu.Lock()
	defer work.mu.Unlock()
	work.paused = true
}

func (work *fakeNodeWork) ResumeWork() {
	work.mu.Lock()
	defer work.mu.Unlock()
	work.paused = false
	work.resumed++
}

func (work *fakeNodeWork) WorkInFlight() int {
	work.mu.Lock()
	defer work.mu.Unlock()
	return work.running
}

func (work *fakeNodeWork) set(running int) {
	work.mu.Lock()
	defer work.mu.Unlock()
	work.running = running
}

func handOverRegistryWithWork(t *testing.T, bound time.Duration) (*tenantRegistry, tenant.Record, *tenantNode, *fakeNodeWork, *[]string) {
	t.Helper()
	registry, a, events := handOverRegistry(t, func() error { return nil }, nil)
	registry.cfg.HandOverDrainBound = bound
	node, _ := registry.Local(a.ID)
	work := &fakeNodeWork{}
	node.work = work
	return registry, a, node, work, events
}

// The ruling's case: a send running detached when the hand-over starts. The drain
// gives up, nothing is stopped or released, the runtime is not cancelled, and the
// tenant takes requests again. The run finishes normally on its tenure.
func TestAbortedHandOverLeavesAnInFlightRunRunning(t *testing.T) {
	registry, a, node, work, events := handOverRegistryWithWork(t, 50*time.Millisecond)
	work.set(1)
	refused := make(chan int, 1)
	node.handler = node.admit(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) }))
	go func() {
		waitForTenant(t, 5*time.Second, "the drain to start", func() bool {
			work.mu.Lock()
			defer work.mu.Unlock()
			return work.paused
		})
		recorder := httptest.NewRecorder()
		node.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/messages", nil))
		refused <- recorder.Code
	}()
	if err := registry.handOver(context.Background(), a.ID); !errors.Is(err, errTenantHandOverAborted) {
		t.Fatalf("handOver = %v, want aborted", err)
	}
	if code := <-refused; code != http.StatusServiceUnavailable {
		t.Fatalf("a request during the drain = %d, want 503", code)
	}
	if len(*events) != 0 {
		t.Fatalf("events = %v; an aborted hand-over stops, releases and forfeits nothing", *events)
	}
	if node.runtimeCtx.Err() != nil {
		t.Fatal("the aborted hand-over cancelled the runtime")
	}
	if local, ok := registry.Local(a.ID); !ok || local != node {
		t.Fatal("the node left the registry")
	}
	if work.resumed != 1 {
		t.Fatalf("work resumed %d times, want 1", work.resumed)
	}
	recorder := httptest.NewRecorder()
	node.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/messages", nil))
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("a request after the abort = %d, want it served", recorder.Code)
	}
	// The run ends on its own; the next hand-over then goes through.
	work.set(0)
	if err := registry.handOver(context.Background(), a.ID); err != nil {
		t.Fatalf("handOver after the run ended = %v", err)
	}
	if got := strings.Join(*events, ","); got != "stop,release,forfeit" {
		t.Fatalf("events = %s", got)
	}
}

// A request that does not end aborts the same way, while a held delta request does
// not hold the drain up.
func TestHandOverDrainWaitsForRequestsButNotHeldDeltas(t *testing.T) {
	registry, a, node, _, events := handOverRegistryWithWork(t, 50*time.Millisecond)
	entered, leave := make(chan struct{}, 1), make(chan struct{})
	node.handler = node.admit(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		entered <- struct{}{}
		<-leave
	}))
	done := make(chan struct{})
	go func() {
		defer close(done)
		node.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/mutations", nil))
	}()
	<-entered
	if err := registry.handOver(context.Background(), a.ID); !errors.Is(err, errTenantHandOverAborted) {
		t.Fatalf("handOver with a request running = %v", err)
	}
	close(leave)
	<-done
	if len(*events) != 0 {
		t.Fatalf("events = %v", *events)
	}
}

func TestShedCandidatesSkipTenantsWithWorkInFlight(t *testing.T) {
	a := registryTestRecord(t, "a-1.tail0000.ts.net")
	lease := nodesync.ProcessLease(newRegistryTestLease())
	nodes := &registryTestNodes{}
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) { return lease, true }
	})
	node, err := registry.Activate(context.Background(), a, lease)
	if err != nil {
		t.Fatal(err)
	}
	registry.mu.Lock()
	registry.held[a.ID] = true
	registry.mu.Unlock()
	work := &fakeNodeWork{running: 1}
	node.work = work
	if got := registry.shedCandidates(); len(got) != 0 {
		t.Fatalf("candidates with a run in flight = %+v", got)
	}
	work.set(0)
	if got := registry.shedCandidates(); len(got) != 1 {
		t.Fatalf("candidates once idle = %+v", got)
	}
}

type fakeRunDrainer struct{ err error }

func (drainer fakeRunDrainer) DrainRunsBeforeRuntimeStop(context.Context) error { return drainer.err }

// A hand-over's failed drain is a failed stop, even though a process's shutdown
// logs it and goes on: the lease must not go to another process while a run may
// be alive.
func TestRetireForHandOverFailsOnAFailedDrain(t *testing.T) {
	retired := false
	retire := func(context.Context) (bool, error) { retired = true; return true, nil }
	ctx := context.Background()
	safe, err := retireForHandOver(ctx, true, fakeRunDrainer{err: errors.New("still running")}, retire)
	if safe || err == nil || retired {
		t.Fatalf("hand-over: safe %t, err %v, retired %t", safe, err, retired)
	}
	if safe, err := retireForHandOver(ctx, false, fakeRunDrainer{err: errors.New("still running")}, retire); !safe || err != nil || !retired {
		t.Fatalf("a planned stop: safe %t, err %v, retired %t", safe, err, retired)
	}
}

// A late forfeit does not hold back the newer tenure this process reclaimed.
func TestLateForfeitDoesNotHoldBackANewerTenure(t *testing.T) {
	clock := newFakeLeaserClock()
	id := tenant.NewID()
	store := newFakeLeaseStore(clock, id)
	leaser, _ := newTestTenantLeaser(store, clock, "h1", 30*time.Second)
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	lease, _ := leaser.Lease(id)
	old := lease.(*tenantLease).Claim()
	if err := store.ReleaseTenantRuntime(ctx, "h1", old); err != nil {
		t.Fatal(err)
	}
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	newer, held := leaser.Lease(id)
	if !held || newer.(*tenantLease).Claim().Fence != old.Fence+1 {
		t.Fatalf("not reclaimed at the next fence: %t", held)
	}
	leaser.Forfeit(old, true)
	if _, lost := lostNow(newer); lost {
		t.Fatal("the late forfeit ended the newer tenure")
	}
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(store.excluded, id) {
		t.Fatal("the late forfeit excluded the newer tenure")
	}
	if again, held := leaser.Lease(id); !held || again != newer {
		t.Fatal("the newer tenure ended")
	}
}

// A process that cannot activate makes no fair-share claims while another can,
// from its first round on, and claims as ever when no other can.
func TestLeaserNotReadyClaimsOnlyWantsWhileAnotherIsReady(t *testing.T) {
	clock := newFakeLeaserClock()
	id, wanted := tenant.NewID(), tenant.NewID()
	store := newFakeLeaseStore(clock, id, wanted)
	store.readyOthers = 1
	leaser, _ := newTestTenantLeaser(store, clock, "n", 30*time.Second)
	leaser.canReceive = func(context.Context) bool { return false }
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if _, held := leaser.Lease(id); held {
		t.Fatal("a not-ready process made a fair-share claim")
	}
	leaser.Want(wanted)
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if _, held := leaser.Lease(wanted); !held {
		t.Fatal("a not-ready process ignored a want")
	}
	store.mu.Lock()
	store.readyOthers = 0
	store.mu.Unlock()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if _, held := leaser.Lease(id); !held {
		t.Fatal("a lone not-ready process does not claim")
	}
}

type fakeJobControl struct {
	paused   bool
	inFlight int64
}

func (jobs *fakeJobControl) PauseJobs(paused bool) { jobs.paused = paused }
func (jobs *fakeJobControl) JobsInFlight() int64   { return jobs.inFlight }

// pausableMutation is a generation with runs, standing in for clientapi.Service.
type pausableMutation struct {
	clientapi.HTTPService
	paused bool
	active int
}

func (service *pausableMutation) PauseMutationRuns()      { service.paused = true }
func (service *pausableMutation) ResumeMutationRuns()     { service.paused = false }
func (service *pausableMutation) ActiveMutationRuns() int { return service.active }

// The API pauses and resumes runs and jobs alike, counts both, and a generation
// published during the pause starts paused.
func TestNodeClientAPIPausesAndResumesWork(t *testing.T) {
	jobs := &fakeJobControl{inFlight: 2}
	service := &pausableMutation{active: 1}
	api := &nodeClientAPI{jobs: jobs, mutation: service}
	api.publishWorkGeneration(service)
	if got := api.WorkInFlight(); got != 3 {
		t.Fatalf("work = %d, want 3", got)
	}
	api.PauseWork()
	if !jobs.paused || !service.paused {
		t.Fatalf("paused: jobs %t, runs %t", jobs.paused, service.paused)
	}
	published := &pausableMutation{}
	api.mutation = published
	api.publishWorkGeneration(published)
	if !published.paused {
		t.Fatal("a generation published during the pause is not paused")
	}
	api.ResumeWork()
	if jobs.paused || published.paused {
		t.Fatalf("resumed: jobs %t, runs %t", jobs.paused, published.paused)
	}
	// A replacement in progress holds the lease: never blocks, counts as work.
	api.replacementMu.Lock()
	defer api.replacementMu.Unlock()
	jobs.inFlight = 0
	if got := api.WorkInFlight(); got != 1 {
		t.Fatalf("work during a replacement = %d, want 1", got)
	}
}

// WorkInFlight only counts. A lease round's shedCandidates calls it at any time,
// so a pause it applied could land after the hand-over's ResumeWork, leaving the
// tenant's mutations refused for good.
func TestWorkInFlightNeverPauses(t *testing.T) {
	service := &pausableMutation{active: 1}
	api := &nodeClientAPI{jobs: &fakeJobControl{}}
	api.publishWorkGeneration(service)
	api.mutation = service
	api.PauseWork()
	// The round read the pause, then the resume ran, then the round goes on.
	service.paused = false
	if got := api.WorkInFlight(); got != 1 {
		t.Fatalf("work = %d, want 1", got)
	}
	if service.paused {
		t.Fatal("WorkInFlight paused the mutation runs")
	}
}

// A hand-over that outlasted the bound and ends late must not free the attempt
// that started after it: that one is still stopping.
func TestLateHandOverDoesNotFreeANewerAttempt(t *testing.T) {
	test := newRebalanceTest()
	first, second := tenant.NewID(), tenant.NewID()
	releases := map[tenant.ID]chan error{first: make(chan error, 1), second: make(chan error, 1)}
	test.rebalancer.handOver = func(_ context.Context, id tenant.ID) error {
		test.begun <- struct{}{}
		return <-releases[id]
	}
	ctx := context.Background()
	over := balanceOf(100, 2, 80)
	test.rebalancer.stopBound = 10 * time.Millisecond
	test.candidates = []shedCandidate{{id: first, startedAt: test.now.Add(-time.Hour)}}
	test.rebalancer.round(ctx, over)
	<-test.begun
	test.waitIdle(t) // freed at the bound, still stopping
	test.rebalancer.stopBound = time.Hour
	test.now = test.now.Add(time.Minute)
	test.candidates = []shedCandidate{{id: second, startedAt: test.now.Add(-time.Hour)}}
	test.rebalancer.round(ctx, over)
	<-test.begun
	releases[first] <- nil
	time.Sleep(50 * time.Millisecond)
	test.rebalancer.mu.Lock()
	inFlight := rebalancerBusyForTest(test.rebalancer)
	test.rebalancer.mu.Unlock()
	if !inFlight {
		t.Fatal("the first attempt's late end freed the second")
	}
	releases[second] <- nil
	test.waitIdle(t)
}

func rebalancerBusyForTest(rebalancer *tenantRebalancer) bool { return rebalancer.inFlight != nil }

// fakeCalendarWork is the stable service's calendar workers.
type fakeCalendarWork struct {
	clientapi.HTTPService
	paused bool
	active int
}

func (work *fakeCalendarWork) PauseCalendarWorkers(paused bool) { work.paused = paused }
func (work *fakeCalendarWork) CalendarWorkersInFlight() int     { return work.active }

// Calendar work is part of the drain: an invitation being submitted counts, and
// the workers are paused and resumed with the rest, also when they are published
// during the pause.
func TestNodeClientAPICalendarWorkIsPartOfTheDrain(t *testing.T) {
	calendar := &fakeCalendarWork{active: 1}
	api := &nodeClientAPI{}
	api.publishWorkCalendar(calendar)
	if got := api.WorkInFlight(); got != 1 {
		t.Fatalf("work with an invitation in flight = %d, want 1", got)
	}
	api.PauseWork()
	if !calendar.paused {
		t.Fatal("the calendar workers were not paused")
	}
	published := &fakeCalendarWork{}
	api.publishWorkCalendar(published)
	if !published.paused {
		t.Fatal("calendar workers published during the pause are not paused")
	}
	api.ResumeWork()
	if published.paused {
		t.Fatal("the calendar workers were not resumed")
	}
}

// A second attempt on a node being drained refuses and touches nothing, so it can
// neither pause what the first resumes nor resume what the first paused.
func TestQuiesceIsOwnedByOneAttempt(t *testing.T) {
	record := registryTestRecord(t, "a-1.tail0000.ts.net")
	node := newTenantNodeShell(context.Background(), record, config.Config{})
	work := &fakeNodeWork{running: 1}
	node.work = work
	first, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- node.quiesce(first) }()
	waitForTenant(t, 5*time.Second, "the drain to start", func() bool {
		work.mu.Lock()
		defer work.mu.Unlock()
		return work.paused
	})
	if err := node.quiesce(context.Background()); !errors.Is(err, errTenantNotHandedOver) {
		t.Fatalf("the second attempt = %v", err)
	}
	work.mu.Lock()
	resumed, paused := work.resumed, work.paused
	work.mu.Unlock()
	if resumed != 0 || !paused {
		t.Fatalf("after the refused attempt: resumed %d, paused %t", resumed, paused)
	}
	cancel()
	if err := <-done; !errors.Is(err, errTenantHandOverAborted) {
		t.Fatalf("the first attempt = %v", err)
	}
	if work.resumed != 1 {
		t.Fatalf("resumed %d times, want 1", work.resumed)
	}
}

// A tenant whose attempt outlasted the bound is not picked again while it runs,
// and a refused attempt earns no exclusion.
func TestTenantRebalancerDoesNotRepickAnAttemptStillRunning(t *testing.T) {
	test := newRebalanceTest()
	slow := tenant.NewID()
	test.rebalancer.stopBound = 10 * time.Millisecond
	test.candidates = []shedCandidate{{id: slow, startedAt: test.now.Add(-time.Hour)}}
	ctx := context.Background()
	over := balanceOf(100, 2, 80)
	test.rebalancer.round(ctx, over)
	<-test.begun
	test.waitIdle(t)
	test.now = test.now.Add(time.Minute)
	test.rebalancer.round(ctx, over)
	if got := test.handOvers(); got != 1 {
		t.Fatalf("hand-overs = %d; a tenant still stopping was picked again", got)
	}
	test.release <- errTenantNotHandedOver
	waitForTenant(t, 5*time.Second, "the attempt to end", func() bool {
		test.rebalancer.mu.Lock()
		defer test.rebalancer.mu.Unlock()
		return !test.rebalancer.stopping[slow]
	})
	test.rebalancer.mu.Lock()
	defer test.rebalancer.mu.Unlock()
	if _, failed := test.rebalancer.failures[slow]; failed {
		t.Fatal("a refused attempt earned an exclusion")
	}
}

// A not-ready process takes a tenant only when the same one stayed free across
// three reads, and then only that tenant; different tenants free each time are
// ordinary shedding, however long it goes on.
func TestLeaserNotReadyTakesOnlyTheSameTenantLongFree(t *testing.T) {
	clock := newFakeLeaserClock()
	long, shed1, shed2, other := tenant.NewID(), tenant.NewID(), tenant.NewID(), tenant.NewID()
	store := newFakeLeaseStore(clock, long, shed1, shed2, other)
	store.readyOthers = 1
	leaser, _ := newTestTenantLeaser(store, clock, "n", 30*time.Second)
	leaser.canReceive = func(context.Context) bool { return false }
	ctx := context.Background()
	round := func(free ...tenant.ID) {
		t.Helper()
		store.mu.Lock()
		store.freeSample = free
		store.mu.Unlock()
		if err := leaser.runRound(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// Learn the gate, then a different tenant free every read: nothing is taken.
	round()
	for range 3 {
		for _, id := range []tenant.ID{shed1, shed2, other} {
			round(id)
			if held := leaseCount(leaser); held != 0 {
				t.Fatalf("took a tenant seen once: holds %d", held)
			}
		}
	}
	// A break in the sighting starts over.
	round(long)
	round(long)
	round()
	round(long)
	round(long)
	if held := leaseCount(leaser); held != 0 {
		t.Fatalf("took a tenant after a broken sighting: holds %d", held)
	}
	// The third read in a row: the next round takes it, and nothing else, though
	// other tenants are free.
	round(long, shed1)
	round()
	if _, held := leaser.Lease(long); !held || leaseCount(leaser) != 1 {
		t.Fatalf("held long %t, %d in all; want only the long free tenant", held, leaseCount(leaser))
	}
	if !leaser.wantsOnly {
		t.Fatal("the claim left wants-only mode")
	}
}

// Stale evidence: after bounded failed reads a not-ready process claims as usual.
func TestLeaserFailsOpenWhenBalanceReadsKeepFailing(t *testing.T) {
	clock := newFakeLeaserClock()
	store := newFakeLeaseStore(clock, tenant.NewID())
	store.readyOthers = 1
	leaser, _ := newTestTenantLeaser(store, clock, "n", 30*time.Second)
	leaser.canReceive = func(context.Context) bool { return false }
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if !leaser.wantsOnly {
		t.Fatal("not wants only")
	}
	store.mu.Lock()
	store.balanceFailing = true
	store.mu.Unlock()
	for failed := 1; failed < tenantBalanceFailOpen; failed++ {
		if err := leaser.runRound(ctx); err != nil {
			t.Fatal(err)
		}
		if !leaser.wantsOnly {
			t.Fatalf("failed open after %d failures", failed)
		}
	}
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	if leaser.wantsOnly {
		t.Fatal("did not fail open")
	}
}

// A probe that uses its whole budget leaves the read its own.
func TestReadinessProbeCannotStarveTheBalanceRead(t *testing.T) {
	clock := newFakeLeaserClock()
	store := newFakeLeaseStore(clock, tenant.NewID())
	leaser, _ := newTestTenantLeaser(store, clock, "n", 30*time.Second)
	leaser.canReceive = func(ctx context.Context) bool {
		<-ctx.Done()
		return false
	}
	if _, err := leaser.readBalance(context.Background()); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.balanceCtxErr != nil {
		t.Fatalf("the read's context was already done: %v", store.balanceCtxErr)
	}
}
