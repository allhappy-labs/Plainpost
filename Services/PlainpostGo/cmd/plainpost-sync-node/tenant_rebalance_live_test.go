package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// runtimeLedger counts each tenant's running nodes across every process of a
// test: a build while one still runs is two holders. A node leaves it only
// when its stop succeeded, so a runtime still going cannot go unseen.
type runtimeLedger struct {
	mu      sync.Mutex
	running map[tenant.ID]int
	builds  int
	worst   int
}

func newRuntimeLedger() *runtimeLedger {
	return &runtimeLedger{running: map[tenant.ID]int{}}
}

// watch wraps process's node builds.
func (ledger *runtimeLedger) watch(process *nodeProcess) {
	build := process.registry.cfg.NewNode
	process.registry.cfg.NewNode = func(ctx context.Context, dependencies tenantNodeDependencies) (*tenantNode, error) {
		id := dependencies.Record.ID
		// Counted before the build, which already starts the tenant's work.
		ledger.mu.Lock()
		ledger.running[id]++
		ledger.builds++
		ledger.worst = max(ledger.worst, ledger.running[id])
		ledger.mu.Unlock()
		leave := func() {
			ledger.mu.Lock()
			ledger.running[id]--
			ledger.mu.Unlock()
		}
		node, err := build(ctx, dependencies)
		if err != nil {
			leave()
			return nil, err
		}
		stop := node.shutdown
		node.shutdown = func(ctx context.Context) error {
			err := stop(ctx)
			if err == nil {
				leave()
			}
			return err
		}
		return node, nil
	}
}

func (ledger *runtimeLedger) totals() (builds, worst int) {
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	return ledger.builds, ledger.worst
}

// rebalancingProcess starts a process that sheds as soon as it is over its
// share, at the test's round interval.
func rebalancingProcess(t *testing.T, f *multiTenantLive, ledger *runtimeLedger) *multiTenantProcessLive {
	t.Helper()
	return f.startProcess(t, f.config(t), func(process *nodeProcess) {
		process.rebalancer.minAge = 0
		process.rebalancer.gap = process.leaser.round
		process.rebalancer.pause = time.Second
		ledger.watch(process)
	})
}

func (live *multiTenantProcessLive) localCount(ids []tenant.ID) int {
	count := 0
	for _, id := range ids {
		if _, local := live.process.registry.Local(id); local {
			count++
		}
	}
	return count
}

func createRebalanceTenants(t *testing.T, f *multiTenantLive, label string, count int) []tenant.ID {
	t.Helper()
	ids := make([]tenant.ID, 0, count)
	for index := range count {
		created := f.createTenant(t, fmt.Sprintf("%s-%d.tail0000.ts.net:443", label, index), byte(0x20+index*2))
		ids = append(ids, created.record.ID)
	}
	return ids
}

// The restart case. One process holds every tenant; a second appears holding
// nothing, and both converge to a fair split with no tenant ever running on
// two processes. When that second process goes away and a third appears, the
// cell converges again.
func TestLiveRestartedProcessConvergesToAFairSplit(t *testing.T) {
	f := newMultiTenantLive(t)
	ids := createRebalanceTenants(t, f, "rebalance", 8)
	ledger := newRuntimeLedger()
	p1 := rebalancingProcess(t, f, ledger)
	p1.waitReady(t)
	waitForTenant(t, 60*time.Second, "p1 to hold every tenant", func() bool { return p1.localCount(ids) == len(ids) })

	converge := func(joining *multiTenantProcessLive) {
		t.Helper()
		waitForTenant(t, 90*time.Second, "a fair split", func() bool {
			return p1.localCount(ids) == 4 && joining.localCount(ids) == 4
		})
		// It stays fair: nothing keeps moving.
		builds, _ := ledger.totals()
		for sample := 0; sample < 40; sample++ {
			if here, there := p1.localCount(ids), joining.localCount(ids); here != 4 || there != 4 {
				t.Fatalf("sample %d: split %d/%d, want 4/4", sample, here, there)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if after, _ := ledger.totals(); after != builds {
			t.Fatalf("tenant nodes built after settling: %d, want %d", after, builds)
		}
	}
	p2 := rebalancingProcess(t, f, ledger)
	p2.waitReady(t)
	converge(p2)

	p2.stop()
	waitForTenant(t, 60*time.Second, "p1 to take every tenant back", func() bool { return p1.localCount(ids) == len(ids) })
	p3 := rebalancingProcess(t, f, ledger)
	p3.waitReady(t)
	converge(p3)

	if _, worst := ledger.totals(); worst != 1 {
		t.Fatalf("a tenant ran on %d processes at once", worst)
	}
	// Every lease has one live holder, each at the address of a running process.
	for _, id := range ids {
		address, found, err := f.runtime.TenantRuntimeHolder(context.Background(), id)
		if err != nil || !found || (address != p1.cfg.CellAdvertiseURL && address != p3.cfg.CellAdvertiseURL) {
			t.Fatalf("holder of %s = %q, %t, %v", tenantLogLabel(id), address, found, err)
		}
	}
}

// A process alone in the cell never sheds, whatever it holds.
func TestLiveLoneProcessNeverSheds(t *testing.T) {
	f := newMultiTenantLive(t)
	ids := createRebalanceTenants(t, f, "lone", 5)
	ledger := newRuntimeLedger()
	p1 := rebalancingProcess(t, f, ledger)
	p1.waitReady(t)
	waitForTenant(t, 60*time.Second, "p1 to hold every tenant", func() bool { return p1.localCount(ids) == len(ids) })
	for sample := 0; sample < 40; sample++ {
		if here := p1.localCount(ids); here != len(ids) {
			t.Fatalf("sample %d: holds %d of %d", sample, here, len(ids))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if builds, _ := ledger.totals(); builds != len(ids) {
		t.Fatalf("tenant nodes built = %d, want %d: a lone process moved a tenant", builds, len(ids))
	}
}

// A process that dies without checking out stops counting one ttl after its
// last check-in: the survivor's share rises back to every tenant and it stops
// shedding, taking back what nobody received.
func TestLiveDeadProcessDropsOutAfterItsTTL(t *testing.T) {
	f := newMultiTenantLive(t)
	ids := createRebalanceTenants(t, f, "dead", 8)
	ledger := newRuntimeLedger()
	p1 := rebalancingProcess(t, f, ledger)
	p1.waitReady(t)
	waitForTenant(t, 60*time.Second, "p1 to hold every tenant", func() bool { return p1.localCount(ids) == len(ids) })
	builds, _ := ledger.totals()
	// The ghost checks in once, and never again: a process killed outright.
	if _, err := f.runtime.TenantRuntimeBalance(context.Background(), "ghost", 2*time.Second, true); err != nil {
		t.Fatal(err)
	}
	waitForTenant(t, 30*time.Second, "p1 to shed for the ghost", func() bool {
		after, _ := ledger.totals()
		return after > builds || p1.localCount(ids) < len(ids)
	})
	waitForTenant(t, 60*time.Second, "p1 to hold every tenant again", func() bool {
		p1.process.rebalancer.mu.Lock()
		shedding := p1.process.rebalancer.policy.shedding
		p1.process.rebalancer.mu.Unlock()
		return !shedding && p1.localCount(ids) == len(ids)
	})
	if _, worst := ledger.totals(); worst != 1 {
		t.Fatalf("a tenant ran on %d processes at once", worst)
	}
}

// A process that cannot activate is no receiver: the other keeps its tenants,
// even with the second process running and checked in. Once it can, the cell
// converges. This is the key-service outage: healthy tenants stay where they
// work instead of going dark on a process that cannot run them.
func TestLiveUnreadyProcessReceivesNoTenants(t *testing.T) {
	f := newMultiTenantLive(t)
	ids := createRebalanceTenants(t, f, "unready", 8)
	ledger := newRuntimeLedger()
	p1 := rebalancingProcess(t, f, ledger)
	p1.waitReady(t)
	waitForTenant(t, 60*time.Second, "p1 to hold every tenant", func() bool { return p1.localCount(ids) == len(ids) })
	builds, _ := ledger.totals()
	var ready atomic.Bool
	p2 := f.startProcess(t, f.config(t), func(process *nodeProcess) {
		process.leaser.canReceive = func(context.Context) bool { return ready.Load() }
		ledger.watch(process)
	})
	p2.waitReady(t)
	for sample := 0; sample < 40; sample++ {
		if here := p1.localCount(ids); here != len(ids) {
			t.Fatalf("sample %d: p1 holds %d of %d; it shed toward a process that cannot activate", sample, here, len(ids))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if after, _ := ledger.totals(); after != builds {
		t.Fatalf("tenant nodes built during the outage: %d, want %d", after, builds)
	}
	ready.Store(true)
	waitForTenant(t, 90*time.Second, "a fair split", func() bool { return p1.localCount(ids) == 4 && p2.localCount(ids) == 4 })
	if _, worst := ledger.totals(); worst != 1 {
		t.Fatalf("a tenant ran on %d processes at once", worst)
	}
}

// A receiver whose activations start failing stops counting within a round, so
// shedding toward it stops: a few tenants at most go dark with it.
func TestLiveFailingReceiverStopsReceiving(t *testing.T) {
	f := newMultiTenantLive(t)
	ids := createRebalanceTenants(t, f, "failing", 8)
	ledger := newRuntimeLedger()
	p1 := rebalancingProcess(t, f, ledger)
	p1.waitReady(t)
	waitForTenant(t, 60*time.Second, "p1 to hold every tenant", func() bool { return p1.localCount(ids) == len(ids) })
	p2 := f.startProcess(t, f.config(t), func(process *nodeProcess) {
		process.registry.cfg.NewNode = func(context.Context, tenantNodeDependencies) (*tenantNode, error) {
			return nil, errors.New("no key")
		}
	})
	p2.waitReady(t)
	waitForTenant(t, 30*time.Second, "p1 to shed once", func() bool { return p1.localCount(ids) < len(ids) })
	time.Sleep(3 * time.Second)
	if here := p1.localCount(ids); here < len(ids)-3 {
		t.Fatalf("p1 holds %d of %d; it went on shedding toward a failing process", here, len(ids))
	}
}

// leaserOverSQL is a leaser with no nodes over the real SQL.
func leaserOverSQL(f *multiTenantLive, holder string, maxNew int, canReceive func(context.Context) bool, shed func(*tenantLeaser, nodepostgres.TenantRuntimeBalance)) *tenantLeaser {
	leaser := newTenantLeaser(f.runtime, holder, "https://"+holder+".cell.test:8443", nil)
	leaser.ttl, leaser.round, leaser.maxNew, leaser.canReceive = 30*time.Second, 5*time.Millisecond, maxNew, canReceive
	leaser.rebalance = func(_ context.Context, balance nodepostgres.TenantRuntimeBalance) {
		if shed != nil {
			shed(leaser, balance)
		}
	}
	return leaser
}

func mustLeaseRound(t *testing.T, leaser *tenantLeaser) int {
	t.Helper()
	if err := leaser.runRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	leaser.mu.Lock()
	defer leaser.mu.Unlock()
	return len(leaser.leases)
}

// The reviewer's case over the real SQL: 30 tenants at A=24, B=3, N=3 with N not
// ready. A sheds to its share among the ready holders, B receives all of it, and N
// gains nothing, while it keeps renewing its own. N still takes a tenant a device
// wants on it.
func TestLiveNotReadyProcessTakesNothingShed(t *testing.T) {
	f := newMultiTenantLive(t)
	ctx := context.Background()
	for index := range 30 {
		origin, err := tenant.CanonicalOrigin(fmt.Sprintf("abn-%d.tail0000.ts.net", index))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.runtime.CreateTenant(ctx, origin); err != nil {
			t.Fatal(err)
		}
	}
	notReady := func(context.Context) bool { return false }
	var policy tenantShedPolicy
	var a *tenantLeaser
	a = leaserOverSQL(f, "a", 24, nil, func(leaser *tenantLeaser, balance nodepostgres.TenantRuntimeBalance) {
		if !policy.wantsShed(balance) {
			return
		}
		leaser.mu.Lock()
		var claim nodepostgres.TenantRuntimeClaim
		for _, lease := range leaser.leases {
			claim = lease.claim
			break
		}
		leaser.mu.Unlock()
		if err := f.runtime.ReleaseTenantRuntime(ctx, "a", claim); err != nil {
			t.Fatal(err)
		}
		leaser.Forfeit(claim, true)
	})
	b := leaserOverSQL(f, "b", 3, nil, nil)
	n := leaserOverSQL(f, "n", 3, notReady, nil)
	if got := mustLeaseRound(t, a); got != 24 {
		t.Fatalf("A holds %d, want 24", got)
	}
	if got := mustLeaseRound(t, b); got != 3 {
		t.Fatalf("B holds %d, want 3", got)
	}
	// N took its three while it could; only then does it stop being ready.
	n.canReceive = nil
	nHeld := mustLeaseRound(t, n)
	n.canReceive = notReady
	if nHeld != 3 {
		t.Fatalf("N holds %d, want 3", nHeld)
	}
	// One round to learn it (the check-in follows the claim).
	mustLeaseRound(t, n)
	b.maxNew = 8
	for round := range 200 {
		held := mustLeaseRound(t, a)
		bHeld := mustLeaseRound(t, b)
		if got := mustLeaseRound(t, n); got != 3 {
			t.Fatalf("round %d: N holds %d; a not-ready process took what was shed", round, got)
		}
		if held == 15 && bHeld == 12 {
			break
		}
		if round == 199 {
			t.Fatalf("no convergence: A=%d B=%d", held, bHeld)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// All 30 have one holder each.
	counts := map[string]int{}
	for _, leaser := range []*tenantLeaser{a, b, n} {
		leaser.mu.Lock()
		counts[leaser.holder] = len(leaser.leases)
		leaser.mu.Unlock()
	}
	if counts["a"]+counts["b"]+counts["n"] != 30 {
		t.Fatalf("held %v, want 30 in all", counts)
	}
	// A device waiting on N: A gives one up, and N takes it past its gate.
	a.mu.Lock()
	var claim nodepostgres.TenantRuntimeClaim
	for _, lease := range a.leases {
		claim = lease.claim
		break
	}
	a.mu.Unlock()
	if err := f.runtime.ReleaseTenantRuntime(ctx, "a", claim); err != nil {
		t.Fatal(err)
	}
	a.Forfeit(claim, true)
	n.Want(claim.Tenant)
	if got := mustLeaseRound(t, n); got != 4 {
		t.Fatalf("N holds %d after a want, want 4", got)
	}
}

// A process that cannot activate and is alone still claims: a false alarm must not
// leave tenants unserved. Another not-ready process does not change that.
func TestLiveLoneNotReadyProcessStillClaims(t *testing.T) {
	f := newMultiTenantLive(t)
	ctx := context.Background()
	for index := range 4 {
		origin, err := tenant.CanonicalOrigin(fmt.Sprintf("lone-nr-%d.tail0000.ts.net", index))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.runtime.CreateTenant(ctx, origin); err != nil {
			t.Fatal(err)
		}
	}
	notReady := func(context.Context) bool { return false }
	other := leaserOverSQL(f, "other", 8, notReady, nil)
	if got := mustLeaseRound(t, other); got != 4 {
		t.Fatalf("a lone not-ready process holds %d, want 4", got)
	}
	balance, err := f.runtime.TenantRuntimeBalance(ctx, "probe", 30*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	if balance.ReadyOthers != 0 {
		t.Fatalf("ready others with only not-ready processes = %d", balance.ReadyOthers)
	}
}

func createBareTenants(t *testing.T, f *multiTenantLive, label string, count int) {
	t.Helper()
	for index := range count {
		origin, err := tenant.CanonicalOrigin(fmt.Sprintf("%s-%d.tail0000.ts.net", label, index))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.runtime.CreateTenant(context.Background(), origin); err != nil {
			t.Fatal(err)
		}
	}
}

// leaseCount is how many leases leaser holds.
func leaseCount(leaser *tenantLeaser) int {
	leaser.mu.Lock()
	defer leaser.mu.Unlock()
	return len(leaser.leases)
}

// Whatever the order of the rounds, even with the not-ready process's read landing
// between A's release and B's claim, N takes nothing A sheds. Those tenants would
// stay dark on N, their keys already gone from A.
func TestLiveNotReadyProcessTakesNothingShedInAnyRoundOrder(t *testing.T) {
	for _, order := range []string{"NBA", "ANB", "BNA", "ABN"} {
		t.Run(order, func(t *testing.T) {
			f := newMultiTenantLive(t)
			ctx := context.Background()
			createBareTenants(t, f, "order", 30)
			var policy tenantShedPolicy
			a := leaserOverSQL(f, "a", 24, nil, func(leaser *tenantLeaser, balance nodepostgres.TenantRuntimeBalance) {
				if !policy.wantsShed(balance) {
					return
				}
				leaser.mu.Lock()
				var claim nodepostgres.TenantRuntimeClaim
				for _, lease := range leaser.leases {
					claim = lease.claim
					break
				}
				leaser.mu.Unlock()
				if err := f.runtime.ReleaseTenantRuntime(ctx, "a", claim); err != nil {
					t.Fatal(err)
				}
				leaser.Forfeit(claim, true)
			})
			b := leaserOverSQL(f, "b", 3, nil, nil)
			n := leaserOverSQL(f, "n", 3, nil, nil)
			mustLeaseRound(t, a)
			mustLeaseRound(t, b)
			mustLeaseRound(t, n)
			n.canReceive = func(context.Context) bool { return false }
			mustLeaseRound(t, n)
			b.maxNew = 8
			leasers := map[rune]*tenantLeaser{'A': a, 'B': b, 'N': n}
			for round := range 40 {
				for _, name := range order {
					mustLeaseRound(t, leasers[name])
				}
				if got := leaseCount(n); got != 3 {
					t.Fatalf("round %d: N holds %d; it took a shed tenant", round, got)
				}
				time.Sleep(5 * time.Millisecond)
			}
			if leaseCount(a) != 15 || leaseCount(b) != 12 {
				t.Fatalf("A=%d B=%d, want 15 and 12", leaseCount(a), leaseCount(b))
			}
		})
	}
}

// The rollout case: an earlier binary O stops at a share that counts N, so with
// A=15, O=10, N=1 four tenants stay free with nobody else to take them. N does.
func TestLiveNotReadyProcessTakesWhatStaysFreeBesideAnEarlierBinary(t *testing.T) {
	f := newMultiTenantLive(t)
	ctx := context.Background()
	createBareTenants(t, f, "mix", 30)
	a := leaserOverSQL(f, "a", 15, nil, nil)
	n := leaserOverSQL(f, "n", 1, nil, nil)
	if got := mustLeaseRound(t, a); got != 15 {
		t.Fatalf("A holds %d", got)
	}
	if got := mustLeaseRound(t, n); got != 1 {
		t.Fatalf("N holds %d", got)
	}
	n.canReceive = func(context.Context) bool { return false }
	mustLeaseRound(t, n)
	earlier := func() int {
		t.Helper()
		var held int
		if err := f.base.QueryRow(ctx, "SELECT count(*) FROM "+schemaOf(t, f.ownerURL)+".plainpost_claim_tenant_runtimes('o', 'https://o.cell.test:8443', interval '30 seconds', 30, '{}'::uuid[], '{}'::uuid[])").Scan(&held); err != nil {
			t.Fatal(err)
		}
		return held
	}
	if got := earlier(); got != 10 {
		t.Fatalf("the earlier binary holds %d, want 10", got)
	}
	for round := 0; ; round++ {
		a.maxNew, n.maxNew = 8, 8
		mustLeaseRound(t, a)
		o := earlier()
		held := mustLeaseRound(t, n)
		if leaseCount(a)+o+held == 30 {
			break
		}
		if round > 10 {
			t.Fatalf("still free after %d rounds: A=%d O=%d N=%d", round, leaseCount(a), o, held)
		}
	}
}
