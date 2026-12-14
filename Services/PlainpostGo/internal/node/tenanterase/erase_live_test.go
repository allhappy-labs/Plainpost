package tenanterase

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/openbaotest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const liveLeaseTTL = 30 * time.Second

func claimRuntimes(t *testing.T, repository *nodepostgres.Repository, holder string) []nodepostgres.TenantRuntimeClaim {
	t.Helper()
	claims, err := repository.ClaimTenantRuntimes(context.Background(), holder, "https://"+holder+".cell.test:8443", liveLeaseTTL, 8, nil)
	if err != nil {
		t.Fatalf("ClaimTenantRuntimes(%s): %v", holder, err)
	}
	return claims
}

func claimOf(claims []nodepostgres.TenantRuntimeClaim, id tenant.ID) (nodepostgres.TenantRuntimeClaim, bool) {
	for _, claim := range claims {
		if claim.Tenant == id {
			return claim, true
		}
	}
	return nodepostgres.TenantRuntimeClaim{}, false
}

// The erase waits while a process holds the tenant's runtime lease, and
// moves on once none does.
func TestEraseWaitsForTheRuntimeLeaseToGo(t *testing.T) {
	f := newEraseLive(t)
	record := f.createTenant(t, "erase-lease.tail0000.ts.net")
	held, ok := claimOf(claimRuntimes(t, f.runtime, "p1"), record.ID)
	if !ok {
		t.Fatal("p1 did not claim the tenant")
	}
	f.requestErase(t, record.ID)
	saga := f.saga("eraser")
	for range 3 {
		tick(t, saga)
		if phase := f.phase(t, record.ID); phase != nodepostgres.TenantEraseRequested {
			t.Fatalf("phase with a live holder = %s, want requested", phase)
		}
	}
	if err := f.runtime.ReleaseTenantRuntime(context.Background(), "p1", held); err != nil {
		t.Fatal(err)
	}
	f.keys.failDestroys(tenantkeys.ErrUnavailable)
	tick(t, saga)
	if phase := f.phase(t, record.ID); phase != nodepostgres.TenantEraseProviderDrained {
		t.Fatalf("phase once no holder runs it = %s, want provider_drained (the key destroy failed once)", phase)
	}
}

// Process P holds A: the erase waits while P's stop blocks (P's rounds
// omit A but P still holds its lease), and moves on once P released its
// tenure after the stop. Another tenant's lease keeps renewing, and P never
// gets A back.
func TestLiveEraseWaitsUntilTheOldHolderStopped(t *testing.T) {
	f := newEraseLive(t)
	ctx := context.Background()
	a := f.createTenant(t, "erase-stop-a.tail0000.ts.net")
	b := f.createTenant(t, "erase-stop-b.tail0000.ts.net")
	claims := claimRuntimes(t, f.runtime, "p")
	heldA, okA := claimOf(claims, a.ID)
	heldB, okB := claimOf(claims, b.ID)
	if !okA || !okB {
		t.Fatalf("p claims = %+v, want both tenants", claims)
	}
	f.requestErase(t, a.ID)
	saga := f.saga("eraser")
	// P's next round omits A; its stop of A has not returned yet.
	round := claimRuntimes(t, f.runtime, "p")
	if _, still := claimOf(round, a.ID); still {
		t.Fatalf("p's round after the erase still returns A: %+v", round)
	}
	if again, ok := claimOf(round, b.ID); !ok || again.Fence != heldB.Fence {
		t.Fatalf("p's round lost B: %+v", round)
	}
	if address, found, err := f.runtime.TenantRuntimeHolder(ctx, a.ID); err != nil || !found || !strings.Contains(address, "p.cell.test") {
		t.Fatalf("holder of A while P stops = %q, %t, %v; want P", address, found, err)
	}
	for range 2 {
		tick(t, saga)
		if phase := f.phase(t, a.ID); phase != nodepostgres.TenantEraseRequested {
			t.Fatalf("phase while P's stop blocks = %s, want requested", phase)
		}
	}
	// The stop returns: P releases its tenure.
	if err := f.runtime.ReleaseTenantRuntime(ctx, "p", heldA); err != nil {
		t.Fatal(err)
	}
	f.keys.failDestroys(tenantkeys.ErrUnavailable)
	tick(t, saga)
	if phase := f.phase(t, a.ID); phase != nodepostgres.TenantEraseProviderDrained {
		t.Fatalf("phase after P released A = %s, want provider_drained", phase)
	}
	for range 2 {
		round := claimRuntimes(t, f.runtime, "p")
		if _, back := claimOf(round, a.ID); back {
			t.Fatalf("p claimed A again: %+v", round)
		}
		if again, ok := claimOf(round, b.ID); !ok || again.Fence != heldB.Fence {
			t.Fatalf("B's lease did not renew: %+v", round)
		}
	}
	if others := claimRuntimes(t, f.runtime, "q"); len(others) != 0 {
		t.Fatalf("q claims %+v, want none (A is erasing, B is P's)", others)
	}
}

// openerFunc is a SessionOpener.
type openerFunc func(context.Context, provider.SessionConfig, host.SecretStore) (provider.ProviderSession, error)

func (f openerFunc) Open(ctx context.Context, config provider.SessionConfig, store host.SecretStore) (provider.ProviderSession, error) {
	return f(ctx, config, store)
}

// A tenant that never finished genesis has no account: the provider steps
// open no session, and the erase runs to purged in one tick.
func TestEraseOfATenantWithoutAccountSkipsProviderSteps(t *testing.T) {
	f := newEraseLive(t)
	record := f.createTenant(t, "erase-no-account.tail0000.ts.net")
	f.requestErase(t, record.ID)
	saga := f.saga("eraser")
	opened := 0
	saga.Opener = openerFunc(func(context.Context, provider.SessionConfig, host.SecretStore) (provider.ProviderSession, error) {
		opened++
		return nil, errors.New("no session expected")
	})
	saga.SecretStore = func(context.Context, tenant.ID) (*secrets.PostgresSecretStore, error) {
		t.Error("the secret store was opened for a tenant without an account")
		return nil, errors.New("unexpected")
	}
	tick(t, saga)
	erasure := f.erasure(t, record.ID)
	if erasure.Phase != nodepostgres.TenantErasePurged || erasure.KeyDestroyedAt == nil || erasure.PurgedAt == nil || erasure.Report != (nodepostgres.EraseReport{}) {
		t.Fatalf("erasure = %+v", erasure)
	}
	if opened != 0 {
		t.Fatalf("%d sessions opened", opened)
	}
	if calls, succeeded := f.keys.destroyCalls(record.ID); calls != 1 || succeeded != 1 {
		t.Fatalf("Destroy calls = %d (%d succeeded), want 1", calls, succeeded)
	}
	if rows := f.tenantRows(t, record.ID); len(rows) != 0 {
		t.Fatalf("rows left after the purge: %v", rows)
	}
	if _, found, err := f.directory.ByID(context.Background(), record.ID); err != nil || found {
		t.Fatalf("directory after the purge = %t, %v; want a miss", found, err)
	}
}

// staticDestroyer reports each call's result from its list, then done.
type staticDestroyer struct {
	results []bool
	calls   int
}

func (d *staticDestroyer) DestroyTenantKey(context.Context, tenant.ID) (bool, error) {
	d.calls++
	if len(d.results) > 0 {
		done := d.results[0]
		d.results = d.results[1:]
		return done, nil
	}
	return true, nil
}

// h1's claim expires and h2 takes the erase over at a higher fence: h1 can
// no longer advance it, and a tick of h1 still holding its old copy never
// reaches the destroyer.
func TestLiveEraseClaimIsFencedAcrossProcesses(t *testing.T) {
	f := newEraseLive(t)
	ctx := context.Background()
	record := f.createTenant(t, "erase-fence.tail0000.ts.net")
	held, _ := claimOf(claimRuntimes(t, f.runtime, "p1"), record.ID)
	f.requestErase(t, record.ID)
	h1, h2 := f.saga("h1"), f.saga("h2")
	h1Destroyer, h2Destroyer := &staticDestroyer{}, &staticDestroyer{results: []bool{false}}
	h1.Destroyer, h2.Destroyer = h1Destroyer, h2Destroyer
	h1.ClaimTTL = 300 * time.Millisecond
	tick(t, h1) // claims (fence 1); the holder keeps it at requested
	stale, claimed, err := f.runtime.ClaimTenantErase(ctx, "h1", 300*time.Millisecond)
	if err != nil || !claimed || stale.Fence != 2 {
		t.Fatalf("h1's renewed claim = %+v, %t, %v", stale, claimed, err)
	}
	if err := f.runtime.ReleaseTenantRuntime(ctx, "p1", held); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	tick(t, h2) // claims at fence 3; advances to provider_drained, its destroyer not done yet, and releases
	taken := f.erasure(t, record.ID)
	if taken.Phase != nodepostgres.TenantEraseProviderDrained || taken.Fence < 3 {
		t.Fatalf("after h2's tick = %+v", taken)
	}
	if err := f.runtime.AdvanceTenantErase(ctx, "h1", stale, nodepostgres.TenantEraseWorkersStopped, nodepostgres.EraseReport{}, f.clock.Now()); !errors.Is(err, nodepostgres.ErrEraseClaimLost) {
		t.Fatalf("h1's advance after the takeover = %v, want ErrEraseClaimLost", err)
	}
	// h1, still holding its old copy at provider_drained, checks its claim
	// before destroying anything.
	stale.Phase = nodepostgres.TenantEraseProviderDrained
	if err := h1.run(ctx, &stale); !errors.Is(err, nodepostgres.ErrEraseClaimLost) {
		t.Fatalf("h1's run on its old claim = %v, want ErrEraseClaimLost", err)
	}
	if h1Destroyer.calls != 0 {
		t.Fatalf("h1 called its destroyer %d times after losing the claim", h1Destroyer.calls)
	}
	tick(t, h2)
	if phase := f.phase(t, record.ID); phase != nodepostgres.TenantErasePurged {
		t.Fatalf("phase after h2's second tick = %s, want purged", phase)
	}
	if h2Destroyer.calls != 2 || h1Destroyer.calls != 0 {
		t.Fatalf("destroyer calls h1 %d, h2 %d", h1Destroyer.calls, h2Destroyer.calls)
	}
}

// failingBlobs fails DeleteNamespace while fail is set.
type failingBlobs struct {
	attachment.BlobStore
	fail *bool
}

func (b failingBlobs) DeleteNamespace(ctx context.Context, ns attachment.Namespace) error {
	if *b.fail {
		return attachment.ErrUnavailable
	}
	return b.BlobStore.DeleteNamespace(ctx, ns)
}

func (b failingBlobs) Close() error {
	if closer, ok := b.BlobStore.(interface{ Close() error }); ok {
		return closer.Close()
	}
	return nil
}

// A process stopped in any phase leaves the erase to another, which
// finishes it once the claim expired; the key is destroyed once.
func TestEraseResumesAfterACrashInEveryPhase(t *testing.T) {
	for _, stop := range []nodepostgres.TenantErasePhase{nodepostgres.TenantEraseRequested, nodepostgres.TenantEraseWorkersStopped, nodepostgres.TenantEraseProviderDrained, nodepostgres.TenantEraseKeyDestroyed} {
		t.Run(string(stop), func(t *testing.T) {
			f := newEraseLive(t)
			ctx := context.Background()
			record := f.createTenant(t, "erase-crash.tail0000.ts.net")
			// An account makes the provider phase real (and blockable).
			if err := f.runtime.EnsureAccount(tenant.WithID(ctx, record.ID), eraseTestAccount(t, 1)); err != nil {
				t.Fatal(err)
			}
			f.seedObject(t, record.ID)
			var held nodepostgres.TenantRuntimeClaim
			if stop == nodepostgres.TenantEraseRequested {
				held, _ = claimOf(claimRuntimes(t, f.runtime, "p1"), record.ID)
			}
			f.requestErase(t, record.ID)
			first := f.saga("first")
			first.ClaimTTL = 300 * time.Millisecond
			fail := true
			switch stop {
			case nodepostgres.TenantEraseWorkersStopped:
				first.SecretStore = func(context.Context, tenant.ID) (*secrets.PostgresSecretStore, error) {
					return nil, tenantkeys.ErrUnavailable
				}
			case nodepostgres.TenantEraseProviderDrained:
				first.Destroyer = &staticDestroyer{results: []bool{false}}
			case nodepostgres.TenantEraseKeyDestroyed:
				first.Blobs = func(ctx context.Context, id tenant.ID) (attachment.BlobStore, error) {
					store, err := f.blobs(ctx, id)
					return failingBlobs{BlobStore: store, fail: &fail}, err
				}
			}
			tick(t, first)
			if phase := f.phase(t, record.ID); phase != stop {
				t.Fatalf("first process stopped at %s, want %s", phase, stop)
			}
			if stop == nodepostgres.TenantEraseRequested {
				if err := f.runtime.ReleaseTenantRuntime(ctx, "p1", held); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(400 * time.Millisecond)
			second := f.saga("second")
			f.runUntil(t, second, record.ID, nodepostgres.TenantErasePurged, 3)
			if calls, succeeded := f.keys.destroyCalls(record.ID); succeeded != 1 || calls != 1 {
				t.Fatalf("Destroy calls = %d (%d succeeded), want one", calls, succeeded)
			}
			if rows := f.tenantRows(t, record.ID); len(rows) != 0 {
				t.Fatalf("rows left: %v", rows)
			}
			f.assertNamespaceGone(t, record.ID)
		})
	}
}

// A repeated request returns the same receipt; a purged tenant's request
// returns its purged receipt.
func TestEraseIsIdempotent(t *testing.T) {
	f := newEraseLive(t)
	record := f.createTenant(t, "erase-twice.tail0000.ts.net")
	first := f.requestErase(t, record.ID)
	f.clock.Advance(time.Hour)
	again := f.requestErase(t, record.ID)
	if !again.RequestedAt.Equal(first.RequestedAt) || !again.ProviderDeadline.Equal(first.ProviderDeadline) {
		t.Fatalf("repeat = %+v, want %+v", again, first)
	}
	tick(t, f.saga("eraser"))
	purged := f.requestErase(t, record.ID)
	if purged.Phase != nodepostgres.TenantErasePurged || !purged.RequestedAt.Equal(first.RequestedAt) {
		t.Fatalf("request after the purge = %+v", purged)
	}
}

// The Node's destroyer retries until Destroy returns nil; an error is never
// done.
func TestNodeDestroyerRetriesUntilDestroyReturnsNil(t *testing.T) {
	f := newEraseLive(t)
	record := f.createTenant(t, "erase-retry.tail0000.ts.net")
	f.requestErase(t, record.ID)
	f.keys.failDestroys(tenantkeys.ErrUnavailable, tenantkeys.ErrUnavailable)
	saga := f.saga("eraser")
	for round := range 2 {
		tick(t, saga)
		if phase := f.phase(t, record.ID); phase != nodepostgres.TenantEraseProviderDrained {
			t.Fatalf("tick %d: phase = %s, want provider_drained while Destroy fails", round, phase)
		}
	}
	tick(t, saga)
	if phase := f.phase(t, record.ID); phase != nodepostgres.TenantErasePurged {
		t.Fatalf("phase once Destroy returned nil = %s, want purged", phase)
	}
	if calls, succeeded := f.keys.destroyCalls(record.ID); calls != 3 || succeeded != 1 {
		t.Fatalf("Destroy calls = %d (%d succeeded), want 3 (1)", calls, succeeded)
	}
}

// eraseOpenBao is the fixture with an OpenBao provider over a fake Transit.
func eraseOpenBao(t *testing.T) (*eraseLive, *openbaotest.Transit) {
	t.Helper()
	f := newEraseLive(t)
	transit := openbaotest.NewTransit(t)
	f.useKeys(newCountingKeys(f.openBaoKeys(t, transit, nil)))
	return f, transit
}

// The external destroyer: the erase stays at provider_drained until both
// the Transit key is gone and Sync Control confirmed it; then it finishes,
// and the Node never destroys the key itself.
func TestEraseWithExternalDestroyerWaitsForIt(t *testing.T) {
	f, transit := eraseOpenBao(t)
	ctx := context.Background()
	record := f.createTenant(t, "erase-external.tail0000.ts.net")
	f.requestErase(t, record.ID)
	saga := f.saga("eraser")
	saga.Destroyer = ExternalKeyDestroyer(f.keys, f.runtime)
	for range 2 {
		tick(t, saga)
		if phase := f.phase(t, record.ID); phase != nodepostgres.TenantEraseProviderDrained {
			t.Fatalf("phase before the external destroyer = %s", phase)
		}
	}
	deleteTransitKey(t, transit, record.ID)
	if _, err := f.runtime.ConfirmTenantKeyDestroyed(ctx, record.ID, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	tick(t, saga)
	erasure := f.erasure(t, record.ID)
	if erasure.Phase != nodepostgres.TenantErasePurged || erasure.KeyDestroyedAt == nil {
		t.Fatalf("erasure = %+v", erasure)
	}
	if calls, _ := f.keys.destroyCalls(record.ID); calls != 0 {
		t.Fatalf("Keys.Destroy called %d times with the external destroyer", calls)
	}
}

// A missing Transit key alone (it could be a wrong mount) is not done, nor
// a confirmation while the key still exists: only both are.
func TestExternalDestroyerIgnoresA404WithoutConfirmation(t *testing.T) {
	ctx := context.Background()
	t.Run("missing key without confirmation", func(t *testing.T) {
		f, transit := eraseOpenBao(t)
		record := f.createTenant(t, "erase-404.tail0000.ts.net")
		f.requestErase(t, record.ID)
		deleteTransitKey(t, transit, record.ID)
		saga := f.saga("eraser")
		saga.Destroyer = ExternalKeyDestroyer(f.keys, f.runtime)
		for range 2 {
			tick(t, saga)
		}
		if phase := f.phase(t, record.ID); phase != nodepostgres.TenantEraseProviderDrained {
			t.Fatalf("phase with only a 404 = %s, want provider_drained", phase)
		}
		if _, err := f.runtime.ConfirmTenantKeyDestroyed(ctx, record.ID, f.clock.Now()); err != nil {
			t.Fatal(err)
		}
		tick(t, saga)
		if phase := f.phase(t, record.ID); phase != nodepostgres.TenantErasePurged {
			t.Fatalf("phase with both = %s, want purged", phase)
		}
	})
	t.Run("confirmation with the key present", func(t *testing.T) {
		f, transit := eraseOpenBao(t)
		record := f.createTenant(t, "erase-early.tail0000.ts.net")
		f.requestErase(t, record.ID)
		// Before provider_drained the confirmation is refused.
		if _, err := f.runtime.ConfirmTenantKeyDestroyed(ctx, record.ID, f.clock.Now()); !errors.Is(err, nodepostgres.ErrEraseNotDrained) {
			t.Fatalf("early confirmation = %v, want ErrEraseNotDrained", err)
		}
		saga := f.saga("eraser")
		saga.Destroyer = ExternalKeyDestroyer(f.keys, f.runtime)
		tick(t, saga)
		if _, err := f.runtime.ConfirmTenantKeyDestroyed(ctx, record.ID, f.clock.Now()); err != nil {
			t.Fatal(err)
		}
		tick(t, saga)
		if phase := f.phase(t, record.ID); phase != nodepostgres.TenantEraseProviderDrained {
			t.Fatalf("phase with the key still there = %s, want provider_drained", phase)
		}
		deleteTransitKey(t, transit, record.ID)
		tick(t, saga)
		if phase := f.phase(t, record.ID); phase != nodepostgres.TenantErasePurged {
			t.Fatalf("phase with both = %s, want purged", phase)
		}
	})
}

// The external destroyer marks the key row destroyed, so another process
// that cached the key drops it within DestroyedRecheck.
func TestExternalDestroyerMarksTheRowSoOtherProcessesDropTheKey(t *testing.T) {
	f, transit := eraseOpenBao(t)
	ctx := context.Background()
	record := f.createTenant(t, "erase-cached.tail0000.ts.net")
	otherClock := &fakeClock{now: time.Now()}
	other := f.openBaoKeys(t, transit, otherClock.Now)
	if _, err := other.DataKey(tenant.WithID(ctx, record.ID), record.ID); err != nil {
		t.Fatalf("the other process's DataKey: %v", err)
	}
	f.requestErase(t, record.ID)
	saga := f.saga("eraser")
	saga.Destroyer = ExternalKeyDestroyer(f.keys, f.runtime)
	saga.Blobs = func(ctx context.Context, id tenant.ID) (attachment.BlobStore, error) {
		store, err := f.blobs(ctx, id)
		blocked := true
		return failingBlobs{BlobStore: store, fail: &blocked}, err
	}
	tick(t, saga) // provider_drained, waiting for the external destroyer
	deleteTransitKey(t, transit, record.ID)
	if _, err := f.runtime.ConfirmTenantKeyDestroyed(ctx, record.ID, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	tick(t, saga)
	if phase := f.phase(t, record.ID); phase != nodepostgres.TenantEraseKeyDestroyed {
		t.Fatalf("phase = %s, want key_destroyed (the purge is held back)", phase)
	}
	otherClock.Advance(tenantkeys.DestroyedRecheck)
	if _, err := other.DataKey(tenant.WithID(ctx, record.ID), record.ID); !errors.Is(err, tenantkeys.ErrDestroyed) {
		t.Fatalf("the other process's DataKey after the recheck = %v, want ErrDestroyed", err)
	}
}

// A tenant whose key was never provisioned (no key row, so Destroy writes
// no tombstone) is still erased to purged, its receipt says the key is
// destroyed, and its ID can never be created again.
func TestDestroyOfATenantWithNoKeyRowStillLeavesTheReceipt(t *testing.T) {
	f, _ := eraseOpenBao(t)
	ctx := context.Background()
	record := f.createTenantWithoutKey(t, "erase-no-key.tail0000.ts.net")
	f.requestErase(t, record.ID)
	tick(t, f.saga("eraser"))
	erasure := f.erasure(t, record.ID)
	if erasure.Phase != nodepostgres.TenantErasePurged || erasure.KeyDestroyedAt == nil {
		t.Fatalf("erasure = %+v", erasure)
	}
	_, err := f.owner.Exec(ctx, "SELECT plainpost_create_tenant($1, $2)", record.ID.String(), record.Origin)
	if err == nil || !strings.Contains(err.Error(), "plainpost: tenant erased") {
		t.Fatalf("create of the erased ID = %v, want plainpost: tenant erased", err)
	}
}

// tenantDestroyer destroys through the Node's keys, except for the tenants
// in never, whose destroyer never reports done (an external destroyer that
// never confirms).
type tenantDestroyer struct {
	node  KeyDestroyer
	never map[tenant.ID]bool
	calls map[tenant.ID]int
}

func (d *tenantDestroyer) DestroyTenantKey(ctx context.Context, id tenant.ID) (bool, error) {
	d.calls[id]++
	if d.never[id] {
		return false, nil
	}
	return d.node.DestroyTenantKey(ctx, id)
}

// The overdue gauge counts an erase whose key is still not destroyed an
// hour past the provider deadline (stage key) and a purge blocked past its
// deadline (stage purge), with no tenant label.
func TestEraseOverdueGaugeStages(t *testing.T) {
	f := newEraseLive(t)
	idle := f.createTenant(t, "erase-idle.tail0000.ts.net")
	blocked := f.createTenant(t, "erase-blocked.tail0000.ts.net")
	f.requestErase(t, idle.ID)
	f.requestErase(t, blocked.ID)
	saga := f.saga("eraser")
	saga.Destroyer = &tenantDestroyer{node: NodeKeyDestroyer(f.keys), never: map[tenant.ID]bool{idle.ID: true}, calls: map[tenant.ID]int{}}
	fail := true
	saga.Blobs = func(ctx context.Context, id tenant.ID) (attachment.BlobStore, error) {
		store, err := f.blobs(ctx, id)
		return failingBlobs{BlobStore: store, fail: &fail}, err
	}
	for range 4 {
		tick(t, saga)
	}
	if f.phase(t, idle.ID) != nodepostgres.TenantEraseProviderDrained || f.phase(t, blocked.ID) != nodepostgres.TenantEraseKeyDestroyed {
		t.Fatalf("phases = %s, %s", f.phase(t, idle.ID), f.phase(t, blocked.ID))
	}
	if key, purge := saga.Overdue(); key != 0 || purge != 0 {
		t.Fatalf("gauge before the deadlines = %d, %d", key, purge)
	}
	f.clock.Advance(nodepostgres.TenantEraseProviderWindow + KeyOverdueAfter + time.Second)
	tick(t, saga)
	key, purge := saga.Overdue()
	if key != 1 || purge != 1 {
		t.Fatalf("gauge = key %d purge %d, want 1 and 1", key, purge)
	}
	metrics := string(saga.Metrics())
	if !strings.Contains(metrics, `plainpost_node_tenant_erase_overdue{stage="key"} 1`) || !strings.Contains(metrics, `plainpost_node_tenant_erase_overdue{stage="purge"} 1`) {
		t.Fatalf("metrics = %q", metrics)
	}
	for _, id := range []tenant.ID{idle.ID, blocked.ID} {
		if strings.Contains(metrics, id.String()) {
			t.Fatal("the gauge names a tenant")
		}
	}
}

// One erase that never moves on (its external destroyer never confirms)
// does not block another in the same process: the claims take turns.
func TestOneStuckEraseDoesNotBlockAnother(t *testing.T) {
	f := newEraseLive(t)
	stuck := f.createTenant(t, "erase-stuck.tail0000.ts.net")
	f.requestErase(t, stuck.ID)
	saga := f.saga("only-process")
	destroyer := &tenantDestroyer{node: NodeKeyDestroyer(f.keys), never: map[tenant.ID]bool{stuck.ID: true}, calls: map[tenant.ID]int{}}
	saga.Destroyer = destroyer
	for range 3 {
		tick(t, saga)
	}
	if phase := f.phase(t, stuck.ID); phase != nodepostgres.TenantEraseProviderDrained {
		t.Fatalf("stuck erase at %s, want provider_drained", phase)
	}
	later := f.createTenant(t, "erase-later.tail0000.ts.net")
	f.requestErase(t, later.ID)
	for range 4 {
		tick(t, saga)
	}
	if phase := f.phase(t, later.ID); phase != nodepostgres.TenantErasePurged {
		t.Fatalf("the later erase is at %s behind the stuck one, want purged", phase)
	}
	if phase := f.phase(t, stuck.ID); phase != nodepostgres.TenantEraseProviderDrained || destroyer.calls[stuck.ID] < 2 {
		t.Fatalf("stuck erase at %s with %d destroyer calls; want still tried in turn", phase, destroyer.calls[stuck.ID])
	}
}

// seedObject leaves an open stage and a stored object file in the tenant's
// attachment namespace.
func (f *eraseLive) seedObject(t *testing.T, id tenant.ID) {
	t.Helper()
	ctx := context.Background()
	store, err := f.blobs(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	limit, err := attachment.NewStageLimit(64)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := store.Begin(ctx, limit)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Write(bytes.Repeat([]byte{0x5a}, 64)); err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Seal(ctx); err != nil {
		t.Fatal(err)
	}
	_ = store.(interface{ Close() error }).Close()
	shard := filepath.Join(f.root, "plainpost", "tenants", id.String(), "attachments", "v1", "ab")
	if err := os.Mkdir(shard, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shard, strings.Repeat("ab", 32)+".blob"), bytes.Repeat([]byte{0x5b}, 96), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *eraseLive) assertNamespaceGone(t *testing.T, id tenant.ID) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(f.root, "plainpost", "tenants", id.String())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the tenant's object namespace after the purge: %v", err)
	}
}

func eraseTestAccount(t *testing.T, seed byte) identity.AccountID {
	t.Helper()
	account, err := identity.ParseAccountID(fmt.Sprintf("%02x%02x%02x%02x-0000-4000-8000-0000000000%02x", seed, seed, seed, seed, seed))
	if err != nil {
		t.Fatal(err)
	}
	return account
}
