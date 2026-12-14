package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

func createErasureTenant(t *testing.T, repository *Repository, host string) tenant.Record {
	t.Helper()
	origin, err := tenant.CanonicalOrigin(host)
	if err != nil {
		t.Fatal(err)
	}
	record, err := repository.CreateTenant(context.Background(), origin)
	if err != nil {
		t.Fatalf("CreateTenant(%s): %v", origin, err)
	}
	return record
}

// The receipt and the erasing lifecycle are written together, and a repeat
// returns the first receipt unchanged.
func TestLiveRequestTenantEraseWritesTheReceiptAndErasing(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	record := createErasureTenant(t, f.runtime, "erase-request.tail0000.ts.net")
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	erasure, err := f.runtime.RequestTenantErase(ctx, record.ID, now)
	if err != nil {
		t.Fatalf("RequestTenantErase: %v", err)
	}
	if erasure.Tenant != record.ID || erasure.Phase != TenantEraseRequested || !erasure.RequestedAt.Equal(now) ||
		!erasure.ProviderDeadline.Equal(now.Add(24*time.Hour)) || erasure.PurgeDeadline != nil || erasure.KeyDestroyedAt != nil ||
		erasure.KeyDestroyConfirmedAt != nil || erasure.PurgedAt != nil || erasure.Report != (EraseReport{}) {
		t.Fatalf("erasure = %+v", erasure)
	}
	stored, found, err := f.runtime.TenantDirectory(0).ByID(ctx, record.ID)
	if err != nil || !found || stored.Lifecycle != tenant.Erasing {
		t.Fatalf("tenant after the request = %+v, %t, %v; want erasing", stored, found, err)
	}
	again, err := f.runtime.RequestTenantErase(ctx, record.ID, now.Add(time.Hour))
	if err != nil || !again.RequestedAt.Equal(now) || again.Phase != TenantEraseRequested {
		t.Fatalf("repeat = %+v, %v; want the first receipt", again, err)
	}
	read, found, err := f.runtime.TenantErasure(ctx, record.ID)
	if err != nil || !found || !read.RequestedAt.Equal(now) {
		t.Fatalf("TenantErasure = %+v, %t, %v", read, found, err)
	}
	if _, err := f.runtime.RequestTenantErase(ctx, tenant.NewID(), now); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("RequestTenantErase(unknown) = %v, want ErrTenantNotFound", err)
	}
	if _, found, err := f.runtime.TenantErasure(ctx, tenant.NewID()); err != nil || found {
		t.Fatalf("TenantErasure(unknown) = %t, %v", found, err)
	}
	// Erasing is terminal: the admin lifecycle routes are refused.
	if err := f.runtime.SetTenantLifecycle(ctx, record.ID, tenant.Active); !errors.Is(err, ErrTenantErasing) {
		t.Fatalf("SetTenantLifecycle(active) = %v, want ErrTenantErasing", err)
	}
}

// The claim is fenced: a holder whose claim expired and moved on can no
// longer advance the erase.
func TestLiveTenantEraseClaimIsFenced(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	record := createErasureTenant(t, f.runtime, "erase-claim.tail0000.ts.net")
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	if _, _, err := f.runtime.ClaimTenantErase(ctx, "h1", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runtime.RequestTenantErase(ctx, record.ID, now); err != nil {
		t.Fatal(err)
	}
	first, claimed, err := f.runtime.ClaimTenantErase(ctx, "h1", 300*time.Millisecond)
	if err != nil || !claimed || first.Tenant != record.ID || first.Fence != 1 {
		t.Fatalf("h1 claim = %+v, %t, %v", first, claimed, err)
	}
	if _, claimed, err := f.runtime.ClaimTenantErase(ctx, "h2", time.Minute); err != nil || claimed {
		t.Fatalf("h2 claim while h1 holds = %t, %v", claimed, err)
	}
	report := EraseReport{SnoozesReturned: 1}
	if err := f.runtime.AdvanceTenantErase(ctx, "h1", first, TenantEraseWorkersStopped, report, now); err != nil {
		t.Fatalf("advance: %v", err)
	}
	// A skipped phase is refused.
	first.Phase = TenantEraseWorkersStopped
	if err := f.runtime.AdvanceTenantErase(ctx, "h1", first, TenantEraseKeyDestroyed, report, now); err == nil || errors.Is(err, ErrEraseClaimLost) {
		t.Fatalf("skipping a phase = %v, want an invalid advance", err)
	}
	time.Sleep(400 * time.Millisecond)
	second, claimed, err := f.runtime.ClaimTenantErase(ctx, "h2", time.Minute)
	if err != nil || !claimed || second.Fence != 2 || second.Phase != TenantEraseWorkersStopped || second.Report != report {
		t.Fatalf("h2 claim after expiry = %+v, %t, %v", second, claimed, err)
	}
	if err := f.runtime.AdvanceTenantErase(ctx, "h1", first, TenantEraseProviderDrained, report, now); !errors.Is(err, ErrEraseClaimLost) {
		t.Fatalf("h1 advance after losing the claim = %v, want ErrEraseClaimLost", err)
	}
	if err := f.runtime.AdvanceTenantErase(ctx, "h2", second, TenantEraseProviderDrained, report, now); err != nil {
		t.Fatal(err)
	}
	second.Phase = TenantEraseProviderDrained
	destroyedAt := now.Add(2 * time.Hour)
	if err := f.runtime.AdvanceTenantErase(ctx, "h2", second, TenantEraseKeyDestroyed, report, destroyedAt); err != nil {
		t.Fatal(err)
	}
	read, _, err := f.runtime.TenantErasure(ctx, record.ID)
	if err != nil || read.Phase != TenantEraseKeyDestroyed || read.KeyDestroyedAt == nil || !read.KeyDestroyedAt.Equal(destroyedAt) ||
		read.PurgeDeadline == nil || !read.PurgeDeadline.Equal(destroyedAt.Add(24*time.Hour)) {
		t.Fatalf("after key_destroyed = %+v, %v", read, err)
	}
	read.Phase = TenantEraseKeyDestroyed
	read.Fence = second.Fence
	if err := f.runtime.DeleteTenant(ctx, record.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.AdvanceTenantErase(ctx, "h2", read, TenantErasePurged, report, destroyedAt); err != nil {
		t.Fatalf("advance to purged: %v", err)
	}
	// The receipt outlives the tenant row, and a purged erase is never
	// claimed again.
	purged, found, err := f.runtime.TenantErasure(ctx, record.ID)
	if err != nil || !found || purged.Phase != TenantErasePurged || purged.PurgedAt == nil {
		t.Fatalf("receipt after the purge = %+v, %t, %v", purged, found, err)
	}
	if _, claimed, err := f.runtime.ClaimTenantErase(ctx, "h3", time.Minute); err != nil || claimed {
		t.Fatalf("claim after purge = %t, %v", claimed, err)
	}
	if again, err := f.runtime.RequestTenantErase(ctx, record.ID, now.Add(48*time.Hour)); err != nil || again.Phase != TenantErasePurged {
		t.Fatalf("RequestTenantErase(purged) = %+v, %v; want the purged receipt", again, err)
	}
}

func TestLiveConfirmTenantKeyDestroyed(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	record := createErasureTenant(t, f.runtime, "erase-confirm.tail0000.ts.net")
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	if _, err := f.runtime.ConfirmTenantKeyDestroyed(ctx, record.ID, now); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("confirm without a receipt = %v, want ErrTenantNotFound", err)
	}
	if _, err := f.runtime.RequestTenantErase(ctx, record.ID, now); err != nil {
		t.Fatal(err)
	}
	// Before provider_drained the erase still needs the key.
	claim, _, err := f.runtime.ClaimTenantErase(ctx, "h1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, to := range []TenantErasePhase{TenantEraseRequested, TenantEraseWorkersStopped, TenantEraseProviderDrained} {
		if to != claim.Phase {
			if err := f.runtime.AdvanceTenantErase(ctx, "h1", claim, to, EraseReport{}, now); err != nil {
				t.Fatal(err)
			}
			claim.Phase = to
		}
		if to == TenantEraseProviderDrained {
			break
		}
		if _, err := f.runtime.ConfirmTenantKeyDestroyed(ctx, record.ID, now); !errors.Is(err, ErrEraseNotDrained) {
			t.Fatalf("confirm at %s = %v, want ErrEraseNotDrained", to, err)
		}
	}
	confirmed, err := f.runtime.ConfirmTenantKeyDestroyed(ctx, record.ID, now.Add(time.Minute))
	if err != nil || confirmed.KeyDestroyConfirmedAt == nil || !confirmed.KeyDestroyConfirmedAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("confirm = %+v, %v", confirmed, err)
	}
	again, err := f.runtime.ConfirmTenantKeyDestroyed(ctx, record.ID, now.Add(time.Hour))
	if err != nil || !again.KeyDestroyConfirmedAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("second confirm = %+v, %v; want the first time kept", again, err)
	}
}

// An erased tenant's ID never comes back: plainpost_create_tenant refuses an
// ID with a receipt, whatever the origin.
func TestLiveCreateRefusesAnErasedTenantID(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	record := createErasureTenant(t, f.runtime, "erase-create.tail0000.ts.net")
	if _, err := f.runtime.RequestTenantErase(ctx, record.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.DeleteTenant(ctx, record.ID); err != nil {
		t.Fatal(err)
	}
	for _, origin := range []string{record.Origin, "https://another-origin.tail0000.ts.net:443"} {
		_, err := f.runtime.raw.Exec(ctx, "SELECT plainpost_create_tenant($1, $2)", record.ID.String(), origin)
		var pgError *pgconn.PgError
		if !errors.As(err, &pgError) || pgError.Code != "P0001" || pgError.Message != "plainpost: tenant erased" {
			t.Fatalf("create of an erased ID at %s = %v, want P0001 plainpost: tenant erased", origin, err)
		}
	}
}

// The runtime role reaches the receipts only through the definer
// functions.
func TestLiveRuntimeRoleCannotReadErasuresDirectly(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	var count int
	err := f.runtime.raw.QueryRow(ctx, "SELECT count(*) FROM node_tenant_erasures").Scan(&count)
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) || pgError.Code != "42501" {
		t.Fatalf("runtime SELECT on node_tenant_erasures = %v, want 42501", err)
	}
}

func TestLiveTenantErasuresOverdue(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	stuck := createErasureTenant(t, f.runtime, "erase-stuck.tail0000.ts.net")
	idle := createErasureTenant(t, f.runtime, "erase-idle.tail0000.ts.net")
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	if _, err := f.runtime.RequestTenantErase(ctx, stuck.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runtime.RequestTenantErase(ctx, idle.ID, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// The oldest erase (stuck) reaches key_destroyed at once; idle never
	// moves.
	claim, claimed, err := f.runtime.ClaimTenantErase(ctx, "h1", time.Minute)
	if err != nil || !claimed || claim.Tenant != stuck.ID {
		t.Fatalf("claim = %+v, %t, %v; want the oldest erase", claim, claimed, err)
	}
	for _, to := range []TenantErasePhase{TenantEraseWorkersStopped, TenantEraseProviderDrained, TenantEraseKeyDestroyed} {
		if err := f.runtime.AdvanceTenantErase(ctx, "h1", claim, to, EraseReport{}, now); err != nil {
			t.Fatalf("advance to %s: %v", to, err)
		}
		claim.Phase = to
	}
	for _, check := range []struct {
		at          time.Time
		key, purged int
	}{
		{now.Add(24 * time.Hour), 0, 0},
		{now.Add(25*time.Hour + 2*time.Second), 1, 1},
	} {
		key, purge, err := f.runtime.OverdueTenantErasures(ctx, check.at, time.Hour)
		if err != nil || key != check.key || purge != check.purged {
			t.Fatalf("overdue at %s = key %d purge %d, %v; want %d, %d", check.at, key, purge, err, check.key, check.purged)
		}
	}
}

// Claims take turns: the erase worked least recently is claimed next, a
// released claim is free at once, and a renewal extends a live claim only.
func TestLiveTenantEraseClaimsTakeTurns(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	first := createErasureTenant(t, f.runtime, "erase-turn-a.tail0000.ts.net")
	second := createErasureTenant(t, f.runtime, "erase-turn-b.tail0000.ts.net")
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	for _, id := range []tenant.ID{first.ID, second.ID} {
		if _, err := f.runtime.RequestTenantErase(ctx, id, now); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
	}
	var order []tenant.ID
	for range 4 {
		claim, claimed, err := f.runtime.ClaimTenantErase(ctx, "h1", time.Minute)
		if err != nil || !claimed {
			t.Fatalf("claim = %t, %v", claimed, err)
		}
		if err := f.runtime.RenewTenantErase(ctx, "h1", claim, time.Minute); err != nil {
			t.Fatalf("renew = %v", err)
		}
		if err := f.runtime.ReleaseTenantErase(ctx, "h1", claim); err != nil {
			t.Fatal(err)
		}
		if err := f.runtime.RenewTenantErase(ctx, "h1", claim, time.Minute); !errors.Is(err, ErrEraseClaimLost) {
			t.Fatalf("renew after release = %v, want ErrEraseClaimLost", err)
		}
		order = append(order, claim.Tenant)
	}
	if order[0] != first.ID || order[1] != second.ID || order[2] != first.ID || order[3] != second.ID {
		t.Fatalf("claim order = %v; want the two erases in turn", order)
	}
}
