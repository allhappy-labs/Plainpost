package main

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// shutdownTest is a real leaser (fake lease store, fake clock) driving a real
// registry (fake tenant nodes), as newNodeProcess wires them.
type shutdownTest struct {
	store    *fakeLeaseStore
	leaser   *tenantLeaser
	registry *tenantRegistry
	records  []tenant.Record
}

// newShutdownTest holds three tenants; stop decides each node's stop, and
// running, when set, is every node's runtime (open while it runs).
func newShutdownTest(t *testing.T, stop func(context.Context, tenant.ID) error, running chan struct{}) *shutdownTest {
	t.Helper()
	clock := newFakeLeaserClock()
	directory := registryTestDirectory{}
	var records []tenant.Record
	var ids []tenant.ID
	for _, host := range []string{"a-1.tail0000.ts.net", "b-1.tail0000.ts.net", "c-1.tail0000.ts.net"} {
		record := registryTestRecord(t, host)
		directory[record.Origin] = record
		records = append(records, record)
		ids = append(ids, record.ID)
	}
	store := newFakeLeaseStore(clock, ids...)
	leaser, _ := newTestTenantLeaser(store, clock, "h1", 30*time.Second)
	test := &shutdownTest{store: store, leaser: leaser, records: records}
	nodes := &registryTestNodes{running: running, stop: func(ctx context.Context, id tenant.ID) error {
		store.record("stop:" + id.String())
		if stop != nil {
			return stop(ctx, id)
		}
		return nil
	}}
	test.registry = newRegistryForTest(t, directory, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = leaser.Lease
		settings.ReleaseStopped = leaser.Release
		settings.Release = func(context.Context, tenant.ID, nodesync.ProcessLease) error {
			t.Error("a shutdown released a tenure one by one")
			return nil
		}
	})
	leaser.apply = test.registry.apply
	leaser.stopTenant = test.registry.leaserStop
	ctx := context.Background()
	if err := leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	test.registry.reconcileOnce(ctx)
	for _, record := range records {
		if _, local := test.registry.Local(record.ID); !local {
			t.Fatalf("tenant %s did not start", record.Origin)
		}
	}
	return test
}

func (test *shutdownTest) released() []tenant.ID {
	released := test.store.releasedTenants()
	slices.SortFunc(released, func(a, b tenant.ID) int { return compareTenantIDs(a, b) })
	return released
}

func compareTenantIDs(a, b tenant.ID) int {
	switch {
	case a.String() < b.String():
		return -1
	case a.String() > b.String():
		return 1
	}
	return 0
}

func sortedTenantIDs(ids ...tenant.ID) []tenant.ID {
	ids = slices.Clone(ids)
	slices.SortFunc(ids, compareTenantIDs)
	return ids
}

// A shutdown releases, in batches, exactly the tenants whose runtime stopped,
// each only after its stop; a tenant whose stop failed keeps its lease (it
// lapses), and is not released when the leaser returns either.
func TestShutdownBatchReleasesExactlyTheStoppedTenants(t *testing.T) {
	var failed tenant.ID
	test := newShutdownTest(t, func(_ context.Context, id tenant.ID) error {
		if id == failed {
			return errors.New("stuck")
		}
		return nil
	}, make(chan struct{}))
	failed = test.records[2].ID
	ctx := context.Background()
	test.leaser.Drain()
	if err := test.registry.stopAll(ctx); err == nil {
		t.Fatal("stopAll with a failing stop reported success")
	}
	want := sortedTenantIDs(test.records[0].ID, test.records[1].ID)
	if got := test.released(); !slices.Equal(got, want) {
		t.Fatalf("released after stopAll = %v, want the two stopped tenants %v", got, want)
	}
	test.store.mu.Lock()
	batches := slices.Clone(test.store.batches)
	test.store.mu.Unlock()
	if len(batches) == 0 || len(batches) > 2 {
		t.Fatalf("release batches = %v, want one or two batch calls", batches)
	}
	events := test.store.recorded()
	for _, id := range want {
		stop, release := slices.Index(events, "stop:"+id.String()), slices.Index(events, "release:"+id.String())
		if stop < 0 || release < stop {
			t.Fatalf("events = %v; want stop:%s before release:%s", events, id, id)
		}
	}
	// The released tenures ended in the leaser; the failed one is still held,
	// and renewed, until it lapses.
	for _, id := range want {
		if _, held := test.leaser.Lease(id); held {
			t.Fatalf("tenant %s is still held after its release", id)
		}
	}
	if _, held := test.leaser.Lease(failed); !held {
		t.Fatal("the tenant whose stop failed is no longer held before the leaser returned")
	}
	// The leaser's return finds the failed stop (its runtime is still winding
	// down) and leaves that lease alone.
	test.leaser.releaseAll(ctx)
	if got := test.released(); !slices.Equal(got, want) {
		t.Fatalf("released after the leaser returned = %v, want still only %v", got, want)
	}
}

// A release that fails after a stop that succeeded is no failed stop: stopAll
// succeeds, and the leaser's return releases those tenures in one batch.
func TestShutdownFailedReleaseIsNoFailedStop(t *testing.T) {
	test := newShutdownTest(t, nil, nil)
	ctx := context.Background()
	test.leaser.Drain()
	test.store.mu.Lock()
	test.store.failRelease = true
	test.store.mu.Unlock()
	if err := test.registry.stopAll(ctx); err != nil {
		t.Fatalf("stopAll = %v; a failed release is no failed stop", err)
	}
	if got := test.released(); len(got) != 0 {
		t.Fatalf("released = %v while every release failed", got)
	}
	for _, record := range test.records {
		if err := test.registry.leaserStop(ctx, record.ID); err != nil {
			t.Fatalf("leaserStop(%s) = %v; the stop succeeded", record.Origin, err)
		}
	}
	test.store.mu.Lock()
	test.store.failRelease = false
	before := len(test.store.batches)
	test.store.mu.Unlock()
	test.leaser.releaseAll(ctx)
	want := sortedTenantIDs(test.records[0].ID, test.records[1].ID, test.records[2].ID)
	if got := test.released(); !slices.Equal(got, want) {
		t.Fatalf("released after the leaser returned = %v, want every tenant %v", got, want)
	}
	test.store.mu.Lock()
	defer test.store.mu.Unlock()
	if calls := len(test.store.batches) - before; calls != 1 {
		t.Fatalf("the leaser's return made %d release calls, want one batch", calls)
	}
}

// A draining leaser renews what it holds and claims nothing: not a free
// tenant, not a wanted one, and not a tenant it has just released. It stays
// checked out.
func TestDrainingLeaserRenewsAndClaimsNothing(t *testing.T) {
	test := newShutdownTest(t, nil, nil)
	ctx := context.Background()
	released, kept := test.records[0].ID, test.records[1].ID
	lease, _ := test.leaser.Lease(released)
	test.leaser.Drain()
	if err := test.leaser.Release(ctx, []nodepostgres.TenantRuntimeClaim{lease.(*tenantLease).Claim()}); err != nil {
		t.Fatal(err)
	}
	if _, held := test.leaser.Lease(released); held {
		t.Fatal("a released tenure is still held")
	}
	free := tenant.NewID()
	test.store.mu.Lock()
	test.store.tenants = append(test.store.tenants, free)
	test.store.mu.Unlock()
	test.leaser.Want(free)
	test.leaser.Want(released)
	test.store.mu.Lock()
	onlyWanted := test.store.onlyWanted
	test.store.mu.Unlock()
	if err := test.leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []tenant.ID{released, free} {
		if _, held := test.leaser.Lease(id); held {
			t.Fatalf("a draining round claimed %s", id)
		}
	}
	if _, held := test.leaser.Lease(kept); !held {
		t.Fatal("a draining round dropped a tenant that is still running")
	}
	test.store.mu.Lock()
	defer test.store.mu.Unlock()
	if _, checkedIn := test.store.checkedIn["h1"]; checkedIn {
		t.Fatal("a draining process is checked in")
	}
	if test.store.onlyWanted != onlyWanted+1 {
		t.Fatal("a draining round did not renew only")
	}
}
