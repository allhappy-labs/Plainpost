package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/openbaotest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// keyTestClock is the OpenBao providers' clock: real time plus an offset the
// test advances. Leases, the dispatcher and the database keep real time.
type keyTestClock struct {
	mu     sync.Mutex
	offset time.Duration
}

func (c *keyTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.offset)
}

func (c *keyTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.offset += d
	c.mu.Unlock()
}

// openBaoKeysLive is the fixture's fake Transit and the providers over it.
type openBaoKeysLive struct {
	transit *openbaotest.Transit
	clock   *keyTestClock
	// processes holds each started process's provider, wrapped to count
	// Forget calls.
	mu        sync.Mutex
	processes []*scriptedKeys
}

func (o *openBaoKeysLive) process(t *testing.T) *scriptedKeys {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.processes) == 0 {
		t.Fatal("no process provider")
	}
	return o.processes[len(o.processes)-1]
}

// useOpenBao switches the fixture to OpenBao providers over one fake
// Transit: the fixture's own provider (createTenant calls Create) runs on
// the runtime repository, and each process gets a fresh provider (an empty
// cache) over its own repository, on the test clock.
func (f *multiTenantLive) useOpenBao(t *testing.T) *openBaoKeysLive {
	t.Helper()
	return f.useOpenBaoCache(t, 0, 0)
}

// useOpenBaoCache is useOpenBao with the processes' providers caching each
// key for cacheTTL and refreshing it after refreshAfter (0: the constants).
// The fixture's own provider keeps the constants.
func (f *multiTenantLive) useOpenBaoCache(t *testing.T, cacheTTL, refreshAfter time.Duration) *openBaoKeysLive {
	t.Helper()
	live := &openBaoKeysLive{transit: openbaotest.NewTransit(t), clock: &keyTestClock{}}
	tokenFile := filepath.Join(t.TempDir(), "openbao-token")
	if err := os.WriteFile(tokenFile, []byte(live.transit.Token()), 0o600); err != nil {
		t.Fatal(err)
	}
	provider := func(store tenantkeys.WrappedKeyStore, now func() time.Time, cacheTTL, refreshAfter time.Duration) tenantkeys.Provider {
		keys, err := tenantkeys.NewOpenBaoProvider(tenantkeys.OpenBaoConfig{Addr: live.transit.URL(), Mount: "transit", TokenFile: tokenFile, Now: now, CacheTTL: cacheTTL, RefreshAfter: refreshAfter}, store)
		if err != nil {
			t.Fatal(err)
		}
		return keys
	}
	f.useKeys(provider(f.runtime, nil, 0, 0), func(repository *nodepostgres.Repository) tenantkeys.Provider {
		keys := &scriptedKeys{Provider: provider(repository, live.clock.Now, cacheTTL, refreshAfter), forgets: map[tenant.ID]int{}}
		live.mu.Lock()
		live.processes = append(live.processes, keys)
		live.mu.Unlock()
		return keys
	})
	return live
}

// leaseOf is the tenant's lease row: its holder and fence, and whether it is
// unexpired.
func (f *multiTenantLive) leaseOf(t *testing.T, id tenant.ID) (holder string, fence int64, live bool) {
	t.Helper()
	if err := f.base.QueryRow(context.Background(), "SELECT holder, fence, expires_at > now() FROM "+schemaOf(t, f.ownerURL)+".node_tenant_runtime_leases WHERE tenant_id = $1", id.String()).Scan(&holder, &fence, &live); err != nil {
		t.Fatal(err)
	}
	return holder, fence, live
}

// countBuilds counts the process's tenant node builds (activation attempts).
func countBuilds(counter *atomic.Int64) func(*nodeProcess) {
	return func(process *nodeProcess) {
		build := process.registry.cfg.NewNode
		process.registry.cfg.NewNode = func(ctx context.Context, dependencies tenantNodeDependencies) (*tenantNode, error) {
			counter.Add(1)
			return build(ctx, dependencies)
		}
	}
}

// With Transit down and nothing cached, the tenant is not activated: the
// process keeps its lease, retries at each round, and the tenant's due job
// stays scheduled with no attempt spent. Once Transit answers, the tenant
// activates on the same tenure.
func TestLiveTenantNotActivatedWithoutKey(t *testing.T) {
	f := newMultiTenantLive(t)
	keys := f.useOpenBao(t)
	a := f.createTenant(t, "a-nokey.tail0000.ts.net:443", 0x31)
	account, err := identity.ParseAccountID("80000000-0000-4000-8000-000000000031")
	if err != nil {
		t.Fatal(err)
	}
	logical := tenantProjectionMailbox(t, f.runtime, a.record.ID, account, 0x32)
	if _, err := f.base.Exec(context.Background(), "INSERT INTO "+schemaOf(t, f.ownerURL)+".node_scheduled_jobs(tenant_id,account_id,id,logical_mailbox,kind,due_at,payload) VALUES($1,$2,'due-job',$3,'follow_up',now()-interval '1 minute','{}'::bytea)",
		a.record.ID.String(), account.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	keys.transit.SetDown(true)
	var builds atomic.Int64
	p1 := f.startProcess(t, f.config(t), countBuilds(&builds))
	p1.waitReady(t)
	waitForTenant(t, 30*time.Second, "several activation attempts", func() bool { return builds.Load() >= 3 })
	if _, local := p1.process.registry.Local(a.record.ID); local {
		t.Fatal("A activated without its key")
	}
	holder, fence, live := f.leaseOf(t, a.record.ID)
	if holder != p1.process.holder || !live {
		t.Fatalf("A's lease holder = %q live=%t; want this process (%q), held", holder, live, p1.process.holder)
	}
	address, found, err := f.runtime.TenantRuntimeHolder(context.Background(), a.record.ID)
	if err != nil || !found || address != p1.cfg.CellAdvertiseURL {
		t.Fatalf("TenantRuntimeHolder(A) = %q, %t, %v", address, found, err)
	}
	if keys.transit.Calls("decrypt") < 3 {
		t.Fatalf("Transit decrypts = %d; want an unwrap at each attempt", keys.transit.Calls("decrypt"))
	}
	var state string
	var attempts int
	if err := f.base.QueryRow(context.Background(), "SELECT state, attempts FROM "+schemaOf(t, f.ownerURL)+".node_scheduled_jobs WHERE id = 'due-job'").Scan(&state, &attempts); err != nil {
		t.Fatal(err)
	}
	if state != "scheduled" || attempts != 0 {
		t.Fatalf("A's due job = %s, %d attempts; want scheduled, 0", state, attempts)
	}
	keys.transit.SetDown(false)
	p1.waitLocal(t, a.record.ID)
	if _, after, _ := f.leaseOf(t, a.record.ID); after != fence {
		t.Fatalf("A activated on fence %d, want the held tenure %d", after, fence)
	}
}

// A local tenant whose cached key expires while Transit is down is stopped
// at the next reconcile on its tenure (its secret store closed, its lease
// still held) and comes back on the same tenure once Transit answers.
func TestLiveExpiredKeyDeactivatesTenant(t *testing.T) {
	shortenTenantRestart(t)
	f := newMultiTenantLive(t)
	keys := f.useOpenBao(t)
	a := f.createTenant(t, "a-expire.tail0000.ts.net:443", 0x41)
	p1 := f.startProcess(t, f.config(t), nil)
	p1.waitReady(t)
	first := p1.waitLocal(t, a.record.ID)
	store := first.SecretStore()
	if err := store.Ready(tenant.WithID(context.Background(), a.record.ID)); err != nil {
		t.Fatalf("A's secret store before the expiry: %v", err)
	}
	_, fence, _ := f.leaseOf(t, a.record.ID)
	keys.transit.SetDown(true)
	keys.clock.Advance(tenantkeys.CacheTTL + time.Minute)
	waitForTenant(t, 10*time.Second, "the expired key to stop A", func() bool {
		_, local := p1.process.registry.Local(a.record.ID)
		return !local
	})
	select {
	case <-first.stopped():
	case <-time.After(30 * time.Second):
		t.Fatal("A's node did not stop")
	}
	if err := store.Ready(tenant.WithID(context.Background(), a.record.ID)); !errors.Is(err, secrets.ErrUnavailable) {
		t.Fatalf("A's secret store Ready after the key expired = %v; want it closed", err)
	}
	holder, after, live := f.leaseOf(t, a.record.ID)
	if holder != p1.process.holder || after != fence || !live {
		t.Fatalf("A's lease = %q fence %d live=%t; want this process's held tenure %d", holder, after, live, fence)
	}
	time.Sleep(time.Second)
	if _, local := p1.process.registry.Local(a.record.ID); local {
		t.Fatal("A activated again while Transit is down")
	}
	if keys.process(t).forgotten(a.record.ID) != 0 {
		t.Fatal("an expired key's restart called Forget")
	}
	keys.transit.SetDown(false)
	second := p1.waitLocal(t, a.record.ID)
	if second == first {
		t.Fatal("A is still the expired node")
	}
	if _, again, _ := f.leaseOf(t, a.record.ID); again != fence {
		t.Fatalf("A came back on fence %d, want %d", again, fence)
	}
}

// A runtime restart during an OpenBao outage reuses the cached key: the
// tenant comes back without unwrapping and without Forget.
func TestLiveRestartDuringOutageKeepsCachedKey(t *testing.T) {
	shortenTenantRestart(t)
	f := newMultiTenantLive(t)
	keys := f.useOpenBao(t)
	a := f.createTenant(t, "a-outage.tail0000.ts.net:443", 0x51)
	p1 := f.startProcess(t, f.config(t), nil)
	p1.waitReady(t)
	first := p1.waitLocal(t, a.record.ID)
	keys.transit.SetDown(true)
	decrypts := keys.transit.Calls("decrypt")
	first.fail(errors.New("runtime failed"))
	var second *tenantNode
	waitForTenant(t, 30*time.Second, "A's restart from the cached key", func() bool {
		node, local := p1.process.registry.Local(a.record.ID)
		if local && node != first {
			second = node
		}
		return second != nil
	})
	if got := keys.transit.Calls("decrypt"); got != decrypts {
		t.Fatalf("Transit decrypts %d -> %d; the restart must use the cached key", decrypts, got)
	}
	if keys.process(t).forgotten(a.record.ID) != 0 {
		t.Fatal("a runtime restart forgot the cached key")
	}
	if err := second.SecretStore().Ready(tenant.WithID(context.Background(), a.record.ID)); err != nil {
		t.Fatalf("the restarted node's secret store: %v", err)
	}
}

// A key destroyed by another process's provider stops the tenant within the
// destroyed-state recheck plus one round, and the key is forgotten; another
// tenant keeps running.
func TestLiveDestroyedKeyDeactivatesTenant(t *testing.T) {
	shortenTenantRestart(t)
	f := newMultiTenantLive(t)
	keys := f.useOpenBao(t)
	a := f.createTenant(t, "a-destroy.tail0000.ts.net:443", 0x61)
	b := f.createTenant(t, "b-destroy.tail0000.ts.net:443", 0x62)
	p1 := f.startProcess(t, f.config(t), nil)
	p1.waitReady(t)
	p1.waitLocal(t, a.record.ID)
	p1.waitLocal(t, b.record.ID)
	if err := f.keys.Destroy(context.Background(), a.record.ID); err != nil {
		t.Fatalf("Destroy(A) from another provider: %v", err)
	}
	keys.clock.Advance(tenantkeys.DestroyedRecheck + time.Second)
	waitForTenant(t, 10*time.Second, "the destroyed key to stop and forget A", func() bool {
		_, local := p1.process.registry.Local(a.record.ID)
		return !local && keys.process(t).forgotten(a.record.ID) > 0
	})
	time.Sleep(time.Second)
	if _, local := p1.process.registry.Local(a.record.ID); local {
		t.Fatal("A activated again after its key was destroyed")
	}
	if _, local := p1.process.registry.Local(b.record.ID); !local {
		t.Fatal("B stopped with A's destroyed key")
	}
}

// Losing A's tenure cancels its backfill at once, and A's stop returns only
// after the backfill goroutine returned.
func TestLiveBackfillStopsWithItsTenure(t *testing.T) {
	started := make(chan struct{}, 4)
	var returned atomic.Bool
	previous := startTenantContentBackfill
	startTenantContentBackfill = func(ctx context.Context, _ *nodepostgres.Repository) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			<-ctx.Done()
			// A batch still finishing when the tenure ended.
			time.Sleep(300 * time.Millisecond)
			returned.Store(true)
		}()
		started <- struct{}{}
		return done
	}
	t.Cleanup(func() { startTenantContentBackfill = previous })
	f := newMultiTenantLive(t)
	a := f.createTenant(t, "a-backfill.tail0000.ts.net:443", 0x71)
	p1 := f.startProcess(t, f.config(t), nil)
	p1.waitReady(t)
	first := p1.waitLocal(t, a.record.ID)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("A's node did not start its backfill")
	}
	if _, err := f.base.Exec(context.Background(), `UPDATE `+schemaOf(t, f.ownerURL)+`.node_tenant_runtime_leases
SET holder = 'node-elsewhere', address = 'http://elsewhere.invalid', fence = fence + 1, expires_at = now() + interval '3 seconds' WHERE tenant_id = $1`, a.record.ID.String()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first.stopped():
	case <-time.After(30 * time.Second):
		t.Fatal("A's node did not stop after the loss")
	}
	if !returned.Load() {
		t.Fatal("A's stop returned before its backfill did")
	}
	if err := first.Stop(context.Background()); err != nil {
		t.Fatalf("A's stop = %v", err)
	}
}

// fastEndingRuntime is a runtime that ends on its own at once.
type fastEndingRuntime struct{}

func (fastEndingRuntime) Run(context.Context) error          { return errors.New("runtime ended") }
func (fastEndingRuntime) Ready(context.Context) error        { return nil }
func (fastEndingRuntime) ServingReady(context.Context) error { return nil }

// newTenantNode puts the tenant's backfill in the node's stop parts, not in
// its resources: a runtime that ends while the backfill runs still reports
// its own stop at once, the node is not "exited" until the backfill
// returned, and a planned stop returns only after it.
func TestTenantNodeBackfillIsPartOfTheStop(t *testing.T) {
	var returned atomic.Bool
	started := make(chan struct{}, 1)
	previous := startTenantContentBackfill
	startTenantContentBackfill = func(ctx context.Context, _ *nodepostgres.Repository) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			<-ctx.Done()
			time.Sleep(200 * time.Millisecond)
			returned.Store(true)
		}()
		started <- struct{}{}
		return done
	}
	t.Cleanup(func() { startTenantContentBackfill = previous })
	f := newMultiTenantLive(t)
	a := f.createTenant(t, "a-parts.tail0000.ts.net:443", 0x91)
	ctx := context.Background()
	cfg := f.config(t)
	repository, err := openMultiTenantRepository(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	process := newNodeProcess(cfg, repository, f.processKeys(repository))
	node, err := newTenantNode(ctx, tenantNodeDependencies{Process: process, Record: a.record, Lease: newRegistryTestLease(), Wakes: duework.NewWakes()})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("newTenantNode started no backfill")
	}
	resources := node.resources
	resources.runtime = fastEndingRuntime{}
	activated, err := initializeActivatedNode(ctx, activatedNodeDependencies{
		Resources: resources, Config: node.cfg,
		RestoreGate: func(context.Context, nodeResources) restoreReadiness { return &activationTestGate{} },
		RuntimeCtx:  node.runtimeCtx, Startup: newStartupReadiness(),
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-activated.runtimeStopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the runtime's stop waited for the backfill")
	}
	if returned.Load() {
		t.Fatal("the backfill ended with the runtime")
	}
	select {
	case <-node.runtimeExited():
		t.Fatal("the node reported exited while its backfill still ran")
	case <-time.After(100 * time.Millisecond):
	}
	stopCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := node.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if !returned.Load() {
		t.Fatal("Stop returned before the backfill did")
	}
	<-node.runtimeExited()
}
