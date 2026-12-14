package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

const liveLeaseTTL = 30 * time.Second

// liveLeaseTenants migrates a fresh schema in multi mode and creates count
// tenants. The repository's session role is the migrator; the lease functions
// read and write only the directory tables.
func liveLeaseTenants(t *testing.T, count int) (*Repository, []tenant.ID) {
	t.Helper()
	_, schema := liveSchema(t)
	ctx := context.Background()
	repository := openLiveSchemaRepository(t, schema, tenant.Multi, nil)
	if err := repository.Migrate(ctx); err != nil {
		t.Fatalf("multi-mode Migrate: %v", err)
	}
	ids := make([]tenant.ID, 0, count)
	for index := range count {
		origin, err := tenant.CanonicalOrigin(fmt.Sprintf("lease-%d.tail0000.ts.net", index))
		if err != nil {
			t.Fatal(err)
		}
		record, err := repository.CreateTenant(ctx, origin)
		if err != nil {
			t.Fatalf("CreateTenant(%s): %v", origin, err)
		}
		ids = append(ids, record.ID)
	}
	return repository, ids
}

func claimLeases(t *testing.T, repository *Repository, holder string, ttl time.Duration, maxNew int) []TenantRuntimeClaim {
	t.Helper()
	claims, err := repository.ClaimTenantRuntimes(context.Background(), holder, "https://"+holder+".cell.test:8443", ttl, maxNew, nil)
	if err != nil {
		t.Fatalf("ClaimTenantRuntimes(%s): %v", holder, err)
	}
	return claims
}

func TestLiveLeasesSpreadAcrossHolders(t *testing.T) {
	repository, ids := liveLeaseTenants(t, 6)
	held := map[string][]TenantRuntimeClaim{}
	// h1 and h2 take turns from the first round, one new tenant each.
	for round := range 3 {
		for _, holder := range []string{"h1", "h2"} {
			claims := claimLeases(t, repository, holder, liveLeaseTTL, 1)
			if len(claims) != round+1 {
				t.Fatalf("round %d: %s holds %d tenants, want %d", round, holder, len(claims), round+1)
			}
			held[holder] = claims
		}
	}
	// Both are at the cap (6 tenants / 2 holders): a further round claims none.
	for _, holder := range []string{"h1", "h2"} {
		claims := claimLeases(t, repository, holder, liveLeaseTTL, 1)
		if len(claims) != 3 {
			t.Fatalf("%s after the cap holds %d tenants, want 3", holder, len(claims))
		}
	}
	owners := map[tenant.ID]string{}
	for holder, claims := range held {
		for _, claim := range claims {
			if previous, twice := owners[claim.Tenant]; twice {
				t.Fatalf("tenant held by %s and %s", previous, holder)
			}
			if claim.Fence != 1 {
				t.Fatalf("first claim fence = %d, want 1", claim.Fence)
			}
			owners[claim.Tenant] = holder
			address, found, err := repository.TenantRuntimeHolder(context.Background(), claim.Tenant)
			if err != nil || !found || address != "https://"+holder+".cell.test:8443" {
				t.Fatalf("TenantRuntimeHolder = %q, %t, %v; want %s's address", address, found, err, holder)
			}
		}
	}
	if len(owners) != len(ids) {
		t.Fatalf("held %d distinct tenants, want all %d", len(owners), len(ids))
	}
}

// Holders claiming at the same time never share a tenant: a round skips the
// tenants another round locked, and a claim never takes a live lease.
func TestLiveConcurrentLeaseClaimsNeverShareATenant(t *testing.T) {
	repository, ids := liveLeaseTenants(t, 12)
	holders := []string{"c1", "c2", "c3", "c4"}
	results := make([][]TenantRuntimeClaim, len(holders))
	for round := range 5 {
		var wait sync.WaitGroup
		errs := make([]error, len(holders))
		for index, holder := range holders {
			wait.Add(1)
			go func() {
				defer wait.Done()
				results[index], errs[index] = repository.ClaimTenantRuntimes(context.Background(), holder, "https://"+holder+".cell.test:8443", liveLeaseTTL, 2, nil)
			}()
		}
		wait.Wait()
		owners := map[tenant.ID]string{}
		for index, claims := range results {
			if errs[index] != nil {
				t.Fatalf("round %d: %s: %v", round, holders[index], errs[index])
			}
			for _, claim := range claims {
				if previous, twice := owners[claim.Tenant]; twice {
					t.Fatalf("round %d: tenant held by %s and %s", round, previous, holders[index])
				}
				owners[claim.Tenant] = holders[index]
			}
		}
		if round == 4 && len(owners) != len(ids) {
			t.Fatalf("after %d rounds %d of %d tenants are held", round+1, len(owners), len(ids))
		}
	}
}

func claimWanted(t *testing.T, repository *Repository, holder string, maxNew int, exclude, want []tenant.ID) map[tenant.ID]bool {
	t.Helper()
	claims, err := repository.ClaimWantedTenantRuntimes(context.Background(), holder, "https://"+holder+".cell.test:8443", liveLeaseTTL, maxNew, exclude, want)
	if err != nil {
		t.Fatalf("ClaimWantedTenantRuntimes(%s): %v", holder, err)
	}
	held := map[tenant.ID]bool{}
	for _, claim := range claims {
		held[claim.Tenant] = true
	}
	return held
}

// A wanted tenant (a device waits for it on this process) is claimed while
// it is free even when the holder is at its fair share; a tenant another
// holder holds live, an excluded one, or any with maxNew 0 is not.
func TestLiveWantedTenantIsClaimedPastTheFairShare(t *testing.T) {
	repository, ids := liveLeaseTenants(t, 5)
	// The fifth tenant is erasing: it counts toward no share and no round,
	// wanted or not, ever claims it.
	erasing := ids[4]
	ids = ids[:4]
	if err := repository.SetTenantLifecycle(context.Background(), erasing, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	first := claimWanted(t, repository, "h1", 2, nil, nil)
	second := claimWanted(t, repository, "h2", 1, nil, nil)
	if len(first) != 2 || len(second) != 1 {
		t.Fatalf("h1 holds %d, h2 holds %d; want 2 and 1", len(first), len(second))
	}
	var free, others tenant.ID
	for _, id := range ids {
		switch {
		case !first[id] && !second[id]:
			free = id
		case second[id]:
			others = id
		}
	}
	// 4 tenants over 2 holders: h1 is at its share of 2.
	if held := claimWanted(t, repository, "h1", 8, nil, nil); len(held) != 2 {
		t.Fatalf("h1 at its share took %d tenants in a plain round, want 2", len(held))
	}
	if held := claimWanted(t, repository, "h1", 0, nil, []tenant.ID{free}); held[free] {
		t.Fatal("a wanted tenant was claimed with maxNew 0")
	}
	if held := claimWanted(t, repository, "h1", 8, []tenant.ID{free}, []tenant.ID{free}); held[free] {
		t.Fatal("a wanted tenant was claimed while excluded")
	}
	held := claimWanted(t, repository, "h1", 8, nil, []tenant.ID{free, others, erasing})
	if !held[free] || held[others] || held[erasing] || len(held) != 3 {
		t.Fatalf("h1 wanting the free tenant, h2's and the erasing one holds %v; want its 2 plus the free one, never h2's or the erasing one", held)
	}
	if under := claimWanted(t, repository, "h2", 8, nil, []tenant.ID{erasing}); under[erasing] {
		t.Fatal("h2 under its share claimed the wanted erasing tenant")
	}
	if again := claimWanted(t, repository, "h2", 8, nil, []tenant.ID{free}); again[free] || !again[others] {
		t.Fatalf("h2 wanting h1's live tenant holds %v; want only its own", again)
	}
}

// Concurrent wanting rounds over the same tenants never share one.
func TestLiveConcurrentWantedClaimsNeverShareATenant(t *testing.T) {
	repository, ids := liveLeaseTenants(t, 6)
	holders := []string{"w1", "w2", "w3"}
	results := make([][]TenantRuntimeClaim, len(holders))
	errs := make([]error, len(holders))
	var wait sync.WaitGroup
	for index, holder := range holders {
		wait.Add(1)
		go func() {
			defer wait.Done()
			results[index], errs[index] = repository.ClaimWantedTenantRuntimes(context.Background(), holder, "https://"+holder+".cell.test:8443", liveLeaseTTL, 8, nil, ids)
		}()
	}
	wait.Wait()
	owners := map[tenant.ID]string{}
	for index, claims := range results {
		if errs[index] != nil {
			t.Fatalf("%s: %v", holders[index], errs[index])
		}
		for _, claim := range claims {
			if previous, twice := owners[claim.Tenant]; twice {
				t.Fatalf("tenant held by %s and %s", previous, holders[index])
			}
			owners[claim.Tenant] = holders[index]
		}
	}
	if len(owners) != len(ids) {
		t.Fatalf("%d of %d wanted tenants are held", len(owners), len(ids))
	}
}

// A process that joins late takes only free or expired tenants: no holder
// sheds a lease to make room (Decision 5, known gap).
func TestLiveLateHolderTakesOnlyFreeTenants(t *testing.T) {
	repository, _ := liveLeaseTenants(t, 6)
	if claims := claimLeases(t, repository, "h1", liveLeaseTTL, 8); len(claims) != 6 {
		t.Fatalf("h1 alone holds %d tenants, want 6", len(claims))
	}
	if claims := claimLeases(t, repository, "h2", liveLeaseTTL, 8); len(claims) != 0 {
		t.Fatalf("late h2 holds %d tenants, want 0", len(claims))
	}
	if claims := claimLeases(t, repository, "h1", liveLeaseTTL, 8); len(claims) != 6 {
		t.Fatalf("h1 after h2 joined holds %d tenants, want all 6 still", len(claims))
	}
}

func TestLiveExpiredLeaseMovesWithHigherFence(t *testing.T) {
	repository, ids := liveLeaseTenants(t, 1)
	ctx := context.Background()
	claims := claimLeases(t, repository, "h1", time.Second, 8)
	if len(claims) != 1 || claims[0].Tenant != ids[0] || claims[0].Fence != 1 {
		t.Fatalf("h1 claims = %+v, want the tenant at fence 1", claims)
	}
	old := claims[0]
	if held, err := repository.TenantRuntimeHeld(ctx, "h1", old); err != nil || !held {
		t.Fatalf("TenantRuntimeHeld(h1) before expiry = %t, %v", held, err)
	}
	if claims := claimLeases(t, repository, "h2", liveLeaseTTL, 8); len(claims) != 0 {
		t.Fatalf("h2 before expiry claims %+v, want none", claims)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, found, err := repository.TenantRuntimeHolder(ctx, ids[0]); err != nil || found {
		t.Fatalf("TenantRuntimeHolder after expiry found=%t, %v; want no live holder", found, err)
	}
	moved := claimLeases(t, repository, "h2", liveLeaseTTL, 8)
	if len(moved) != 1 || moved[0].Tenant != ids[0] || moved[0].Fence != old.Fence+1 {
		t.Fatalf("h2 claims after expiry = %+v, want the tenant at fence %d", moved, old.Fence+1)
	}
	if held, err := repository.TenantRuntimeHeld(ctx, "h1", old); err != nil || held {
		t.Fatalf("TenantRuntimeHeld(h1, old fence) after the move = %t, %v; want false", held, err)
	}
	if held, err := repository.TenantRuntimeHeld(ctx, "h2", TenantRuntimeClaim{Tenant: ids[0], Fence: old.Fence}); err != nil || held {
		t.Fatalf("TenantRuntimeHeld(h2, old fence) = %t, %v; want false", held, err)
	}
	if held, err := repository.TenantRuntimeHeld(ctx, "h2", moved[0]); err != nil || !held {
		t.Fatalf("TenantRuntimeHeld(h2, new fence) = %t, %v; want true", held, err)
	}
	// The old holder's next round neither renews nor retakes it.
	if claims := claimLeases(t, repository, "h1", time.Second, 8); len(claims) != 0 {
		t.Fatalf("h1 after the move claims %+v, want none", claims)
	}
	// Releasing is the holder's own act; another holder's release is a no-op.
	if err := repository.ReleaseTenantRuntime(ctx, "h1", old); err != nil {
		t.Fatal(err)
	}
	if held, err := repository.TenantRuntimeHeld(ctx, "h2", moved[0]); err != nil || !held {
		t.Fatalf("TenantRuntimeHeld(h2) after h1's release = %t, %v; want true", held, err)
	}
	// A release is scoped to its tenure: h2 releasing a fence it does not
	// hold leaves its current tenure live.
	if err := repository.ReleaseTenantRuntime(ctx, "h2", TenantRuntimeClaim{Tenant: ids[0], Fence: old.Fence}); err != nil {
		t.Fatal(err)
	}
	if held, err := repository.TenantRuntimeHeld(ctx, "h2", moved[0]); err != nil || !held {
		t.Fatalf("TenantRuntimeHeld(h2) after releasing an older fence = %t, %v; want true", held, err)
	}
	if err := repository.ReleaseTenantRuntime(ctx, "h2", moved[0]); err != nil {
		t.Fatal(err)
	}
	if _, found, err := repository.TenantRuntimeHolder(ctx, ids[0]); err != nil || found {
		t.Fatalf("TenantRuntimeHolder after release found=%t, %v; want none", found, err)
	}
	// A released lease is free at once and the fence keeps rising.
	again := claimLeases(t, repository, "h3", liveLeaseTTL, 8)
	if len(again) != 1 || again[0].Fence != moved[0].Fence+1 {
		t.Fatalf("h3 claims after release = %+v, want fence %d", again, moved[0].Fence+1)
	}
}

// An erasing tenant's lease is neither renewed, returned nor deleted: it
// lapses at its expiry, or earlier when its holder, having stopped the
// runtime, releases it (0080). Until then the holder is still the tenant's
// live holder, so the erase saga waits for it.
func TestLiveErasingTenantLeaseLapses(t *testing.T) {
	repository, ids := liveLeaseTenants(t, 2)
	ctx := context.Background()
	held := claimLeases(t, repository, "h1", liveLeaseTTL, 8)
	if len(held) != 2 {
		t.Fatalf("h1 holds %d tenants, want 2", len(held))
	}
	if err := repository.SetTenantLifecycle(ctx, ids[0], tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	var before, after time.Time
	if err := repository.raw.QueryRow(ctx, "SELECT expires_at FROM node_tenant_runtime_leases WHERE tenant_id = $1", ids[0].String()).Scan(&before); err != nil {
		t.Fatal(err)
	}
	claims := claimLeases(t, repository, "h1", liveLeaseTTL, 8)
	if len(claims) != 1 || claims[0].Tenant != ids[1] {
		t.Fatalf("h1 after erasing holds %+v, want only the other tenant", claims)
	}
	if err := repository.raw.QueryRow(ctx, "SELECT expires_at FROM node_tenant_runtime_leases WHERE tenant_id = $1", ids[0].String()).Scan(&after); err != nil {
		t.Fatalf("the erasing tenant's lease row is gone: %v", err)
	}
	if !after.Equal(before) {
		t.Fatalf("the erasing tenant's lease was renewed: %s -> %s", before, after)
	}
	if address, found, err := repository.TenantRuntimeHolder(ctx, ids[0]); err != nil || !found || address != "https://h1.cell.test:8443" {
		t.Fatalf("holder of the erasing tenant = %q, %t, %v; want h1 until it releases", address, found, err)
	}
	var erasing TenantRuntimeClaim
	for _, claim := range held {
		if claim.Tenant == ids[0] {
			erasing = claim
		}
	}
	if err := repository.ReleaseTenantRuntime(ctx, "h1", erasing); err != nil {
		t.Fatal(err)
	}
	if _, found, err := repository.TenantRuntimeHolder(ctx, ids[0]); err != nil || found {
		t.Fatalf("holder after the release = %t, %v; want none", found, err)
	}
	if claims := claimLeases(t, repository, "h2", liveLeaseTTL, 8); len(claims) != 0 {
		t.Fatalf("h2 claims %+v, want none: the erasing tenant is never claimed", claims)
	}
	// Erasing is terminal: every move out of erasing is refused, so the
	// tenant is never claimed again.
	for _, to := range []tenant.Lifecycle{tenant.Active, tenant.Paused, tenant.Suspended} {
		if err := repository.SetTenantLifecycle(ctx, ids[0], to); !errors.Is(err, ErrTenantErasing) {
			t.Fatalf("SetTenantLifecycle(erasing -> %s) = %v, want ErrTenantErasing", to, err)
		}
	}
	if err := repository.SetTenantLifecycle(ctx, ids[0], tenant.Erasing); err != nil {
		t.Fatalf("SetTenantLifecycle(erasing -> erasing) = %v", err)
	}
	if claims := claimLeases(t, repository, "h2", liveLeaseTTL, 8); len(claims) != 0 {
		t.Fatalf("h2 claims %+v after the refused moves, want none", claims)
	}
}

// TestLiveRecoveryAfterTenantMoveTreatsOldLeaseAsDead (Decision 10): the old
// holder of tenant A left an unexpired execution lease. The new holder's
// process never claimed with that owner, so its restart recovery repairs the
// row instead of waiting for the lease. Tenant B's operation, claimed in the
// new process with its own owner, stays a barrier.
func TestLiveRecoveryAfterTenantMoveTreatsOldLeaseAsDead(t *testing.T) {
	isolateProcessOperationLeaseOwners(t)
	serving, tenantA, tenantB := liveMultiModeServing(t)
	ctxA, ctxB := tenant.WithID(context.Background(), tenantA), tenant.WithID(context.Background(), tenantB)
	logical := logicalMailboxID(t, []byte("01234567890123456789tenant-moves"))
	canonical := []byte("tenant-move-operation")
	entry := mail.OperationJournal{
		ID: "tenant-move-operation", Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1, Kind: provider.OperationDelete, Canonical: canonical,
		RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "91"},
	}
	for _, ctx := range []context.Context{ctxA, ctxB} {
		if err := serving.EnsureAccount(ctx, liveAccount); err != nil {
			t.Fatal(err)
		}
		if err := serving.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
			t.Fatal(err)
		}
		if _, err := serving.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond).Add(time.Second)
	oldOwner := uniqueLiveLeaseOwner(t, "old-holder-mutation-owner")
	if claimed, acquired, err := serving.ClaimMailboxOperation(ctxA, liveAccount, logical, oldOwner, now, now.Add(mail.OperationClaimLease)); err != nil || !acquired || claimed.ID != entry.ID {
		t.Fatalf("ClaimMailboxOperation(A, old holder) = %#v acquired=%t err=%v", claimed, acquired, err)
	}
	// Tenant A moves: the new holder is another process, whose owner set has
	// never seen the old holder's owner.
	processOperationLeaseOwners.reset()
	newOwner := uniqueLiveLeaseOwner(t, "new-holder-mutation-owner")
	if claimed, acquired, err := serving.ClaimMailboxOperation(ctxB, liveAccount, logical, newOwner, now, now.Add(mail.OperationClaimLease)); err != nil || !acquired || claimed.ID != entry.ID {
		t.Fatalf("ClaimMailboxOperation(B, new holder) = %#v acquired=%t err=%v", claimed, acquired, err)
	}
	repaired, err := serving.RecoverDurableOperation(ctxA, liveAccount, entry.ID, entry.Digest, now.Add(time.Second))
	if err != nil || repaired.State != mail.OperationPending || repaired.LeaseOwner != "" || repaired.LeaseExpiresAt != nil {
		t.Fatalf("RecoverDurableOperation(A, old holder's live lease) = %#v, %v; want pending", repaired, err)
	}
	held, err := serving.RecoverDurableOperation(ctxB, liveAccount, entry.ID, entry.Digest, now.Add(time.Second))
	if err != nil || held.State != mail.OperationExecuting || held.LeaseOwner != newOwner {
		t.Fatalf("RecoverDurableOperation(B, this process's lease) = %#v, %v; want the executing row untouched", held, err)
	}
}

// A claim does not skip, or wait for, a tenant whose rows are being written:
// every tenant-table insert holds KEY SHARE on the tenant's directory row
// through its foreign key, which the claim's NO KEY UPDATE does not conflict
// with.
func TestLiveClaimTakesATenantWithAnOpenInsert(t *testing.T) {
	repository, ids := liveLeaseTenants(t, 1)
	ctx := context.Background()
	tx, err := repository.raw.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT set_config('plainpost.tenant_id', $1, true)", ids[0].String()); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO node_accounts(tenant_id, id) VALUES ($1, $2)", ids[0].String(), liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	claims, err := repository.ClaimTenantRuntimes(claimCtx, "h1", "https://h1.cell.test:8443", liveLeaseTTL, 8, nil)
	if err != nil {
		t.Fatalf("ClaimTenantRuntimes while an insert is open = %v, want no wait", err)
	}
	if len(claims) != 1 || claims[0].Tenant != ids[0] {
		t.Fatalf("claims while an insert is open = %+v, want the tenant", claims)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("the insert after the claim = %v", err)
	}
}

// A shed tenant (p_exclude) is neither renewed, returned nor claimed by its
// holder, so its lease lapses at expiry and another holder takes it over at
// the next fence; the holder's other leases renew as usual.
func TestLiveExcludedTenureLapses(t *testing.T) {
	repository, ids := liveLeaseTenants(t, 2)
	ctx := context.Background()
	claims := claimLeases(t, repository, "h1", time.Second, 8)
	if len(claims) != 2 {
		t.Fatalf("h1 claims = %+v, want both tenants", claims)
	}
	var shed TenantRuntimeClaim
	for _, claim := range claims {
		if claim.Tenant == ids[0] {
			shed = claim
		}
	}
	kept, err := repository.ClaimTenantRuntimes(ctx, "h1", "https://h1.cell.test:8443", time.Second, 8, []tenant.ID{ids[0]})
	if err != nil || len(kept) != 1 || kept[0].Tenant != ids[1] {
		t.Fatalf("h1 round shedding A = %+v, %v; want only B", kept, err)
	}
	// Still live until its own expiry: nobody else can take it yet.
	if claims := claimLeases(t, repository, "h2", liveLeaseTTL, 8); len(claims) != 0 {
		t.Fatalf("h2 before the lapse claims %+v, want none", claims)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, found, err := repository.TenantRuntimeHolder(ctx, ids[0]); err != nil || found {
		t.Fatalf("shed tenant holder after its ttl found=%t, %v; want lapsed", found, err)
	}
	// h1 keeps renewing B and does not take A back while it sheds it.
	again, err := repository.ClaimTenantRuntimes(ctx, "h1", "https://h1.cell.test:8443", liveLeaseTTL, 8, []tenant.ID{ids[0]})
	if err != nil || len(again) != 0 {
		// B lapsed too (1 s ttl without renewal); re-claimed is fine, A is not.
		for _, claim := range again {
			if claim.Tenant == ids[0] {
				t.Fatalf("h1 re-claimed the tenant it sheds: %+v", again)
			}
		}
	}
	moved := claimLeases(t, repository, "h2", liveLeaseTTL, 8)
	found := false
	for _, claim := range moved {
		if claim.Tenant == ids[0] {
			found = claim.Fence == shed.Fence+1
		}
	}
	if !found {
		t.Fatalf("h2 claims after the lapse = %+v; want A at fence %d", moved, shed.Fence+1)
	}
}

// sameBalance compares the counts, and the size of the free sample.
func sameBalance(got TenantRuntimeBalance, want TenantRuntimeBalance, free int) bool {
	return got.Tenants == want.Tenants && got.Holders == want.Holders && got.Held == want.Held && got.ReadyOthers == want.ReadyOthers && len(got.FreeSample) == free
}

func liveBalance(t *testing.T, repository *Repository, holder string, ttl time.Duration) TenantRuntimeBalance {
	t.Helper()
	balance, err := repository.TenantRuntimeBalance(context.Background(), holder, ttl, true)
	if err != nil {
		t.Fatalf("TenantRuntimeBalance(%s): %v", holder, err)
	}
	return balance
}

// A process that holds no lease still counts once it checked in: that is the
// process a restart leaves empty-handed, while another holds every tenant.
func TestLiveBalanceCountsAHolderWithNoLease(t *testing.T) {
	repository, ids := liveLeaseTenants(t, 4)
	claimLeases(t, repository, "h1", liveLeaseTTL, 4)
	if got, want := liveBalance(t, repository, "h1", liveLeaseTTL), (TenantRuntimeBalance{Tenants: int64(len(ids)), Holders: 1, Held: 4}); !sameBalance(got, want, 0) {
		t.Fatalf("alone: %+v, want %+v", got, want)
	}
	if got, want := liveBalance(t, repository, "h2", liveLeaseTTL), (TenantRuntimeBalance{Tenants: 4, Holders: 2, Held: 0, ReadyOthers: 1}); !sameBalance(got, want, 0) {
		t.Fatalf("the newcomer: %+v, want %+v", got, want)
	}
	if got, want := liveBalance(t, repository, "h1", liveLeaseTTL), (TenantRuntimeBalance{Tenants: 4, Holders: 2, Held: 4, ReadyOthers: 1}); !sameBalance(got, want, 0) {
		t.Fatalf("after the newcomer checked in: %+v, want %+v", got, want)
	}
}

// A process that died drops out one ttl after its last check-in, and its row
// goes with the next call. A clean shutdown drops out at once.
func TestLiveBalanceDropsADeadHolderAfterItsTTL(t *testing.T) {
	repository, _ := liveLeaseTenants(t, 2)
	claimLeases(t, repository, "h1", liveLeaseTTL, 2)
	liveBalance(t, repository, "dead", 200*time.Millisecond)
	if got := liveBalance(t, repository, "h1", liveLeaseTTL); got.Holders != 2 {
		t.Fatalf("holders while checked in = %d, want 2", got.Holders)
	}
	time.Sleep(300 * time.Millisecond)
	if got := liveBalance(t, repository, "h1", liveLeaseTTL); got.Holders != 1 {
		t.Fatalf("holders after the ttl = %d, want 1", got.Holders)
	}
	var rows int
	if err := repository.raw.QueryRow(context.Background(), "SELECT count(*) FROM node_tenant_runtime_holders WHERE holder = 'dead'").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("the dead holder's row stayed (%d)", rows)
	}
	liveBalance(t, repository, "leaving", liveLeaseTTL)
	if got := liveBalance(t, repository, "h1", liveLeaseTTL); got.Holders != 2 {
		t.Fatalf("holders with the leaver = %d, want 2", got.Holders)
	}
	if got := liveBalance(t, repository, "leaving", 0); got.Held != 0 {
		t.Fatalf("check-out: %+v", got)
	}
	if got := liveBalance(t, repository, "h1", liveLeaseTTL); got.Holders != 1 {
		t.Fatalf("holders after the check-out = %d, want 1", got.Holders)
	}
}

// The balance counts what a claim may take: no erasing tenant, and no lease on
// one, nor a lease that expired or was released.
func TestLiveBalanceCountsWhatAClaimMayTake(t *testing.T) {
	repository, ids := liveLeaseTenants(t, 3)
	ctx := context.Background()
	claims := claimLeases(t, repository, "h1", liveLeaseTTL, 3)
	if err := repository.ReleaseTenantRuntime(ctx, "h1", claims[0]); err != nil {
		t.Fatal(err)
	}
	if got, want := liveBalance(t, repository, "h1", liveLeaseTTL), (TenantRuntimeBalance{Tenants: 3, Holders: 1, Held: 2}); !sameBalance(got, want, 1) {
		t.Fatalf("after a release: %+v, want %+v", got, want)
	}
	if err := repository.SetTenantLifecycle(ctx, claims[1].Tenant, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	if got, want := liveBalance(t, repository, "h1", liveLeaseTTL), (TenantRuntimeBalance{Tenants: 2, Holders: 1, Held: 1}); !sameBalance(got, want, 1) {
		t.Fatalf("with an erasing tenant: %+v, want %+v (of %d)", got, want, len(ids))
	}
}

// The runtime role reaches the check-in only through the function, and
// validates what it is given.
func TestLiveBalanceRefusesInvalidArguments(t *testing.T) {
	repository, _ := liveLeaseTenants(t, 1)
	ctx := context.Background()
	if _, err := repository.TenantRuntimeBalance(ctx, "", liveLeaseTTL, true); err == nil {
		t.Fatal("an empty holder was accepted")
	}
	if _, err := repository.TenantRuntimeBalance(ctx, "h1", -time.Second, true); err == nil {
		t.Fatal("a negative ttl was accepted")
	}
	if _, err := repository.raw.Exec(ctx, "SELECT * FROM plainpost_tenant_runtime_balance('h1', interval '-1 second', true)"); err == nil {
		t.Fatal("the function accepted a negative ttl")
	}
}

// A released lease with a second holder present goes to that holder, at the
// next fence, however the first process's rounds run in between: no tenant
// ever has two live holders.
func TestLiveReleasedLeaseMovesToTheCheckedInHolder(t *testing.T) {
	repository, _ := liveLeaseTenants(t, 4)
	ctx := context.Background()
	claims := claimLeases(t, repository, "h1", liveLeaseTTL, 4)
	liveBalance(t, repository, "h2", liveLeaseTTL)
	if err := repository.ReleaseTenantRuntime(ctx, "h1", claims[0]); err != nil {
		t.Fatal(err)
	}
	moved := claimWanted(t, repository, "h1", 4, []tenant.ID{claims[0].Tenant}, nil)
	if moved[claims[0].Tenant] {
		t.Fatal("the shedding process took the excluded tenant back")
	}
	received := claimLeases(t, repository, "h2", liveLeaseTTL, 4)
	if len(received) != 1 || received[0].Tenant != claims[0].Tenant || received[0].Fence != claims[0].Fence+1 {
		t.Fatalf("the receiver holds %+v, want the released tenant at fence %d", received, claims[0].Fence+1)
	}
	held, err := repository.TenantRuntimeHeld(ctx, "h1", claims[0])
	if err != nil || held {
		t.Fatalf("the old tenure is held = %t, %v", held, err)
	}
}

// A round whose transaction began before a release has an earlier now(). The
// release must still end the lease for it: otherwise the round renews a
// released lease at the same fence, while another process may claim it.
func TestLiveReleaseEndsTheLeaseForARoundThatStartedEarlier(t *testing.T) {
	repository, _ := liveLeaseTenants(t, 1)
	ctx := context.Background()
	claims := claimLeases(t, repository, "h1", liveLeaseTTL, 1)
	round, err := repository.raw.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer round.Rollback(ctx)
	// now() is fixed at the transaction's first statement.
	if _, err := round.Exec(ctx, "SELECT now()"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := repository.ReleaseTenantRuntime(ctx, "h1", claims[0]); err != nil {
		t.Fatal(err)
	}
	rows, err := round.Query(ctx, "SELECT tenant_id::text, fence FROM plainpost_claim_tenant_runtimes('h1', 'https://h1.cell.test:8443', interval '30 seconds', 0, '{}'::uuid[], '{}'::uuid[])")
	if err != nil {
		t.Fatal(err)
	}
	returned := 0
	for rows.Next() {
		returned++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if returned != 0 {
		t.Fatalf("a round that started before the release renewed %d released leases", returned)
	}
}

// The check-in's ttl is capped: a wrong value must not keep a dead process in
// everyone's fair share for long.
func TestLiveBalanceRefusesATTLPastTheCap(t *testing.T) {
	repository, _ := liveLeaseTenants(t, 1)
	ctx := context.Background()
	if _, err := repository.raw.Exec(ctx, "SELECT * FROM plainpost_tenant_runtime_balance('h1', interval '5 minutes 1 second', true)"); err == nil {
		t.Fatal("the function accepted a ttl past the cap")
	}
	if _, err := repository.TenantRuntimeBalance(ctx, "h1", 5*time.Minute+time.Second, true); err == nil {
		t.Fatal("the repository accepted a ttl past the cap")
	}
	liveBalance(t, repository, "h1", 5*time.Minute)
}

// A process that cannot activate is no receiver: it does not count even while
// it holds leases, so nobody sheds toward it. It counts again once it can.
func TestLiveBalanceDoesNotCountAnUnreadyHolder(t *testing.T) {
	repository, _ := liveLeaseTenants(t, 4)
	ctx := context.Background()
	claimLeases(t, repository, "h1", liveLeaseTTL, 4)
	claims := claimLeases(t, repository, "h1", liveLeaseTTL, 4)
	if err := repository.ReleaseTenantRuntime(ctx, "h1", claims[0]); err != nil {
		t.Fatal(err)
	}
	claimLeases(t, repository, "h2", liveLeaseTTL, 4)
	if got := liveBalance(t, repository, "h1", liveLeaseTTL); got.Holders != 2 {
		t.Fatalf("a lease holder that never checked in: holders = %d, want 2 (an earlier binary counts)", got.Holders)
	}
	if _, err := repository.TenantRuntimeBalance(ctx, "h2", liveLeaseTTL, false); err != nil {
		t.Fatal(err)
	}
	if got := liveBalance(t, repository, "h1", liveLeaseTTL); got.Holders != 1 {
		t.Fatalf("holders with an unready holder holding a lease = %d, want 1", got.Holders)
	}
	if got, err := repository.TenantRuntimeBalance(ctx, "h2", liveLeaseTTL, false); err != nil || got.Holders != 2 {
		t.Fatalf("the unready holder itself: %+v, %v; want itself counted", got, err)
	}
	liveBalance(t, repository, "h2", liveLeaseTTL)
	if got := liveBalance(t, repository, "h1", liveLeaseTTL); got.Holders != 2 {
		t.Fatalf("holders once ready again = %d, want 2", got.Holders)
	}
}

// A healthy receiver's claim counts holders as the balance does: a process that
// cannot activate does not lower its share, or the tenants between its cap and
// the shedder's share would stay free with nobody to claim them.
func TestLiveClaimShareIgnoresAnUnreadyHolder(t *testing.T) {
	repository, _ := liveLeaseTenants(t, 6)
	ctx := context.Background()
	if _, err := repository.ClaimWantedTenantRuntimes(ctx, "n", "https://n.cell.test:8443", liveLeaseTTL, 1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.TenantRuntimeBalance(ctx, "n", liveLeaseTTL, false); err != nil {
		t.Fatal(err)
	}
	liveBalance(t, repository, "b", liveLeaseTTL)
	// Six tenants, one ready holder: b's share is all six, and five are free.
	if claims := claimLeases(t, repository, "b", liveLeaseTTL, 6); len(claims) != 5 {
		t.Fatalf("the receiver holds %d, want 5", len(claims))
	}
}

// Without the fair-share claims a holder renews and takes wants, nothing else, and
// a want it cannot have does not turn into a fair-share claim.
func TestLiveClaimOnlyWantedTakesOnlyWants(t *testing.T) {
	repository, ids := liveLeaseTenants(t, 3)
	ctx := context.Background()
	other := claimLeases(t, repository, "other", liveLeaseTTL, 1)
	var free []tenant.ID
	for _, id := range ids {
		if id != other[0].Tenant {
			free = append(free, id)
		}
	}
	claims, err := repository.ClaimOnlyWantedTenantRuntimes(ctx, "n", "https://n.cell.test:8443", liveLeaseTTL, 3, nil, []tenant.ID{other[0].Tenant})
	if err != nil || len(claims) != 0 {
		t.Fatalf("a want held elsewhere: %+v, %v; want nothing", claims, err)
	}
	claims, err = repository.ClaimOnlyWantedTenantRuntimes(ctx, "n", "https://n.cell.test:8443", liveLeaseTTL, 3, nil, []tenant.ID{free[0]})
	if err != nil || len(claims) != 1 || claims[0].Tenant != free[0] {
		t.Fatalf("a free want: %+v, %v", claims, err)
	}
	if err := repository.ReleaseTenantRuntime(ctx, "n", claims[0]); err != nil {
		t.Fatal(err)
	}
	claims, err = repository.ClaimOnlyWantedTenantRuntimes(ctx, "n", "https://n.cell.test:8443", liveLeaseTTL, 3, nil, nil)
	if err != nil || len(claims) != 0 {
		t.Fatalf("no want: %+v, %v", claims, err)
	}
}

// A rollout's stranded tenants: an earlier binary's claim (0085) stops at a share
// that still counts the not-ready process's leases, so with A=15, O=10, N=1 four
// tenants stay free. The balance shows them, and N's fair-share claim takes them.
func TestLiveBalanceShowsTenantsLeftFreeAndAClaimTakesThem(t *testing.T) {
	repository, _ := liveLeaseTenants(t, 30)
	ctx := context.Background()
	if got := claimLeases(t, repository, "a", liveLeaseTTL, 15); len(got) != 15 {
		t.Fatalf("A holds %d", len(got))
	}
	if got := claimLeases(t, repository, "n", liveLeaseTTL, 1); len(got) != 1 {
		t.Fatalf("N holds %d", len(got))
	}
	if _, err := repository.TenantRuntimeBalance(ctx, "n", liveLeaseTTL, false); err != nil {
		t.Fatal(err)
	}
	rows, err := repository.raw.Query(ctx, "SELECT tenant_id::text FROM plainpost_claim_tenant_runtimes('o', 'https://o.cell.test:8443', interval '30 seconds', 30, '{}'::uuid[], '{}'::uuid[])")
	if err != nil {
		t.Fatal(err)
	}
	earlier := 0
	for rows.Next() {
		earlier++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if earlier != 10 {
		t.Fatalf("the earlier binary holds %d, want 10 (ceil(30/3))", earlier)
	}
	balance, err := repository.TenantRuntimeBalance(ctx, "n", liveLeaseTTL, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(balance.FreeSample) != 4 || balance.ReadyOthers != 2 {
		t.Fatalf("balance = %+v; want 4 free and 2 ready others", balance)
	}
	if got := claimLeases(t, repository, "n", liveLeaseTTL, 8); len(got) != 5 {
		t.Fatalf("N holds %d after its claim, want 5", len(got))
	}
	after, err := repository.TenantRuntimeBalance(ctx, "n", liveLeaseTTL, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.FreeSample) != 0 {
		t.Fatalf("free after the claim = %d", len(after.FreeSample))
	}
}

// The sample is the lowest free IDs, capped, and never a held one.
func TestLiveBalanceFreeSampleIsBoundedAndLowestFirst(t *testing.T) {
	repository, ids := liveLeaseTenants(t, 20)
	balance := liveBalance(t, repository, "h1", liveLeaseTTL)
	if len(balance.FreeSample) != 16 {
		t.Fatalf("sample size = %d, want 16", len(balance.FreeSample))
	}
	sorted := append([]tenant.ID(nil), ids...)
	slices.SortFunc(sorted, func(a, b tenant.ID) int { return strings.Compare(a.String(), b.String()) })
	if !slices.Equal(balance.FreeSample, sorted[:16]) {
		t.Fatalf("sample = %v, want the lowest IDs", balance.FreeSample)
	}
	claims := claimLeases(t, repository, "h1", liveLeaseTTL, 20)
	if len(claims) != 20 {
		t.Fatalf("claimed %d", len(claims))
	}
	if balance := liveBalance(t, repository, "h1", liveLeaseTTL); len(balance.FreeSample) != 0 {
		t.Fatalf("sample with every tenant held = %v", balance.FreeSample)
	}
}

// A batch release ends exactly the given tenures of the caller: not another
// holder's lease, not a later fence of its own, not a tenure it did not name.
// The released tenants are free for a peer at once, at the next fence.
func TestLiveBatchReleaseEndsExactlyTheGivenTenures(t *testing.T) {
	repository, ids := liveLeaseTenants(t, 6)
	ctx := context.Background()
	mine := claimLeases(t, repository, "h1", liveLeaseTTL, 4)
	theirs := claimLeases(t, repository, "h2", liveLeaseTTL, 8)
	if len(mine) != 4 || len(theirs) != 2 {
		t.Fatalf("h1 holds %d and h2 %d, want 4 and 2", len(mine), len(theirs))
	}
	stale := TenantRuntimeClaim{Tenant: mine[2].Tenant, Fence: mine[2].Fence + 1}
	// mine[0] and mine[1] twice (a retried batch), a fence h1 does not hold,
	// and h2's tenure under h1's name.
	batch := []TenantRuntimeClaim{mine[1], theirs[0], mine[0], stale, mine[1]}
	if err := repository.ReleaseTenantRuntimes(ctx, "h1", batch); err != nil {
		t.Fatal(err)
	}
	for index, claim := range mine {
		held, err := repository.TenantRuntimeHeld(ctx, "h1", claim)
		if err != nil {
			t.Fatal(err)
		}
		if want := index >= 2; held != want {
			t.Fatalf("h1 holds mine[%d] = %t after the batch, want %t", index, held, want)
		}
	}
	for _, claim := range theirs {
		if held, err := repository.TenantRuntimeHeld(ctx, "h2", claim); err != nil || !held {
			t.Fatalf("h2's tenure after h1's batch = %t, %v; want still held", held, err)
		}
	}
	if err := repository.ReleaseTenantRuntimes(ctx, "h1", nil); err != nil {
		t.Fatalf("an empty batch = %v", err)
	}
	if err := repository.ReleaseTenantRuntimes(ctx, "", mine); err == nil {
		t.Fatal("a batch without a holder succeeded")
	}
	peer := map[tenant.ID]int64{}
	for _, claim := range claimLeases(t, repository, "h3", liveLeaseTTL, 8) {
		peer[claim.Tenant] = claim.Fence
	}
	if len(peer) != 2 || peer[mine[0].Tenant] != mine[0].Fence+1 || peer[mine[1].Tenant] != mine[1].Fence+1 {
		t.Fatalf("h3 claimed %v, want exactly the two released tenants at their next fence", peer)
	}
	_ = ids
}
