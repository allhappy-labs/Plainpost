package main

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// A graceful shutdown hands every tenant over at once: the process stops each
// runtime, then releases its lease (batched), so a peer's next round claims
// every tenant, at the next fence, long before the lease ttl could have
// lapsed. No tenant runs in two places: each lease was released only after
// its node's stop succeeded (the ledger counts a node until then).
func TestLiveGracefulShutdownLetsAPeerClaimAtOnce(t *testing.T) {
	f := newMultiTenantLive(t)
	ids := createRebalanceTenants(t, f, "shutdown", 6)
	ledger := newRuntimeLedger()
	const ttl = 30 * time.Second
	p1 := f.startProcess(t, f.config(t), func(process *nodeProcess) {
		// A lapse cannot explain a takeover within the test's bound.
		process.leaser.ttl = ttl
		ledger.watch(process)
	})
	p1.waitReady(t)
	waitForTenant(t, 60*time.Second, "p1 to hold every tenant", func() bool { return p1.localCount(ids) == len(ids) })
	ctx := context.Background()
	fences := map[tenant.ID]int64{}
	for _, id := range ids {
		lease, held := p1.process.leaser.Lease(id)
		if !held {
			t.Fatalf("p1 does not hold %s", id)
		}
		fences[id] = lease.(*tenantLease).Claim().Fence
	}
	stopping := time.Now()
	p1.stop()
	stopped := time.Since(stopping)
	if _, worst := ledger.totals(); worst > 1 {
		t.Fatalf("a tenant ran on %d nodes at once", worst)
	}
	ledger.mu.Lock()
	for id, running := range ledger.running {
		if running != 0 {
			ledger.mu.Unlock()
			t.Fatalf("tenant %s still has %d running nodes after the shutdown", id, running)
		}
	}
	ledger.mu.Unlock()
	claimed := time.Now()
	claims, err := f.runtime.ClaimTenantRuntimes(ctx, "peer", "https://peer.cell.test:8443", ttl, 64, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(claims) != len(ids) {
		t.Fatalf("the peer claimed %d of %d tenants right after the shutdown (%s); the rest wait for the ttl", len(claims), len(ids), stopped)
	}
	for _, claim := range claims {
		if want := fences[claim.Tenant] + 1; claim.Fence != want {
			t.Fatalf("tenant %s claimed at fence %d, want %d (the next tenure)", claim.Tenant, claim.Fence, want)
		}
	}
	t.Logf("graceful shutdown of %d tenants took %s; the peer claimed all %s after it", len(ids), stopped.Round(time.Millisecond), time.Since(claimed).Round(time.Millisecond))
}
