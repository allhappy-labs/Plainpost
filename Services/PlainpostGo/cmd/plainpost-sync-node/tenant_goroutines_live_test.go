package main

import (
	"context"
	"net/http"
	"runtime/pprof"
	"strings"
	"testing"
	"time"
)

// tenantGoroutineFrames are functions only a tenant's node runs: a goroutine
// whose stack holds one belongs to a held tenant.
var tenantGoroutineFrames = []string{
	"main.(*tenantNode)",
	"main.initializeActivatedNode",
	"main.(*overrunGuard)",
	"internal/node/duework.(*Task)",
	"internal/node/sync.(*Runtime)",
	"internal/node/scheduler.(*Worker)",
	"internal/node/centrallink.(*Manager)",
	"internal/node/accounttrust.(*LocalAuthority)",
	"internal/node/attachment.(*Repository)",
	"internal/node/contentseal.(*Backfill)",
	"internal/node/search.(*Rebuilder)",
}

// tenantGoroutines returns the stacks of the goroutines a tenant node runs.
func tenantGoroutines() []string {
	var dump strings.Builder
	_ = pprof.Lookup("goroutine").WriteTo(&dump, 2)
	var held []string
	for _, stack := range strings.Split(dump.String(), "\n\n") {
		for _, frame := range tenantGoroutineFrames {
			if strings.Contains(stack, frame) {
				held = append(held, stack)
				break
			}
		}
	}
	return held
}

// A tenant node leaves no goroutine behind: not when its tenure ends (the
// lease moves to another holder), and not when the process stops. While it
// is held and idle it runs only what is inherent to it.
func TestLiveTenantReleaseAndShutdownLeaveNoTenantGoroutines(t *testing.T) {
	f := newMultiTenantLive(t)
	if before := tenantGoroutines(); len(before) != 0 {
		t.Fatalf("tenant goroutines before any process:\n%s", strings.Join(before, "\n\n"))
	}
	a := f.createTenant(t, "a-9.tail0000.ts.net:443", 0x69)
	p1 := f.startProcess(t, f.config(t), nil)
	p1.waitReady(t)
	node := p1.waitLocal(t, a.record.ID)
	body, account := nodeAccountGenesisBodyFor(t, a.identity, a.credential.CapabilityID, a.record.Origin)
	var response *http.Response
	waitForTenant(t, 30*time.Second, "the genesis", func() bool {
		response = p1.post(t, a.host, "/v1/bootstrap/genesis", a.credential, body)
		_ = response.Body.Close()
		return response.StatusCode != http.StatusNotFound
	})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("genesis = %d", response.StatusCode)
	}
	waitForTenant(t, 30*time.Second, "the activated tenant", func() bool {
		got, active := node.Account()
		return active && got == account
	})
	// Held and idle (no mail account): the runtime's own loop and its
	// publication loop, nothing that only waits for a timer or a wake.
	time.Sleep(2 * time.Second)
	held := tenantGoroutines()
	t.Logf("an idle held tenant runs %d goroutines", len(held))
	if len(held) > 3 {
		t.Errorf("an idle held tenant runs %d goroutines, want at most 3:\n%s", len(held), strings.Join(held, "\n\n"))
	}

	// The tenure ends: another holder takes the lease.
	if _, err := f.base.Exec(context.Background(), `UPDATE `+schemaOf(t, f.ownerURL)+`.node_tenant_runtime_leases
SET holder = 'node-elsewhere', address = 'http://elsewhere.invalid', fence = fence + 1, expires_at = now() + interval '1 hour' WHERE tenant_id = $1`, a.record.ID.String()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-node.stopped():
	case <-time.After(30 * time.Second):
		t.Fatal("the tenant node did not stop after its tenure ended")
	}
	if err := node.Stop(context.Background()); err != nil {
		t.Fatalf("tenant node stop = %v", err)
	}
	waitForTenant(t, 30*time.Second, "the released tenant's goroutines to end", func() bool { return len(tenantGoroutines()) == 0 })

	// The tenant comes back and the process stops with it held.
	if _, err := f.base.Exec(context.Background(), `UPDATE `+schemaOf(t, f.ownerURL)+`.node_tenant_runtime_leases
SET expires_at = now() - interval '1 second' WHERE tenant_id = $1`, a.record.ID.String()); err != nil {
		t.Fatal(err)
	}
	again := p1.waitLocal(t, a.record.ID)
	waitForTenant(t, 30*time.Second, "the resumed tenant", func() bool {
		got, active := again.Account()
		return active && got == account
	})
	p1.stop()
	deadline := time.Now().Add(30 * time.Second)
	for {
		held := tenantGoroutines()
		if len(held) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d tenant goroutines outlived the process:\n%s", len(held), strings.Join(held, "\n\n"))
		}
		time.Sleep(25 * time.Millisecond)
	}
}
