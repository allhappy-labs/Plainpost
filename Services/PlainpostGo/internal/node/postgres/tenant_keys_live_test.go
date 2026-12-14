package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

func liveWrappedKey(id tenant.ID, fill string) tenantkeys.WrappedKey {
	return tenantkeys.WrappedKey{TransitKey: tenantkeys.TransitKeyName(id), Ciphertext: "vault:v1:" + strings.Repeat(fill, 40)}
}

// TestLiveTenantKeysAreTenantScoped runs as the multi-mode runtime role, which
// does not bypass row-level security.
func TestLiveTenantKeysAreTenantScoped(t *testing.T) {
	f := newTenantIsolationLive(t)
	var store tenantkeys.WrappedKeyStore = f.runtime
	// The fixture's seeded tenants already hold keys: two tenants without one.
	type keyTenant struct {
		ctx    context.Context
		record struct{ ID tenant.ID }
	}
	fresh := func() keyTenant {
		ctx := freshKeyTenant(t, f)
		id, _ := tenant.IDFrom(ctx)
		var k keyTenant
		k.ctx, k.record.ID = ctx, id
		return k
	}
	a, b := fresh(), fresh()

	if _, found, err := store.TenantKey(a.ctx); err != nil || found {
		t.Fatalf("TenantKey(A) before Put = %t, %v; want none", found, err)
	}
	keyA := liveWrappedKey(a.record.ID, "A")
	if err := store.PutTenantKey(a.ctx, keyA); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.TenantKey(b.ctx); err != nil || found {
		t.Fatalf("TenantKey(B) after Put in A = %t, %v; want none", found, err)
	}
	got, found, err := store.TenantKey(a.ctx)
	if err != nil || !found || got.TransitKey != keyA.TransitKey || got.Ciphertext != keyA.Ciphertext || got.CreatedAt.IsZero() || got.DestroyedAt != nil {
		t.Fatalf("TenantKey(A) = %+v, %t, %v", got, found, err)
	}

	// A second Put keeps the first row (ON CONFLICT DO NOTHING).
	if err := store.PutTenantKey(a.ctx, liveWrappedKey(a.record.ID, "Z")); err != nil {
		t.Fatal(err)
	}
	if again, _, _ := store.TenantKey(a.ctx); again.Ciphertext != keyA.Ciphertext {
		t.Fatal("a second PutTenantKey replaced the wrapped key")
	}

	keyB := liveWrappedKey(b.record.ID, "B")
	if err := store.PutTenantKey(b.ctx, keyB); err != nil {
		t.Fatal(err)
	}
	// Marking A destroyed leaves B alone, and a second mark keeps the first time.
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	if err := store.MarkTenantKeyDestroyed(a.ctx, at); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkTenantKeyDestroyed(a.ctx, at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, _, _ = store.TenantKey(a.ctx)
	if got.DestroyedAt == nil || !got.DestroyedAt.Equal(at) {
		t.Fatalf("A destroyed_at = %v, want %v", got.DestroyedAt, at)
	}
	gotB, found, err := store.TenantKey(b.ctx)
	if err != nil || !found || gotB.Ciphertext != keyB.Ciphertext || gotB.DestroyedAt != nil {
		t.Fatalf("TenantKey(B) after marking A = %+v, %t, %v", gotB, found, err)
	}
	// Marking a tenant with no row is a no-op.
	empty := freshKeyTenant(t, f)
	if err := store.MarkTenantKeyDestroyed(empty, at); err != nil {
		t.Fatalf("MarkTenantKeyDestroyed without a row = %v", err)
	}
	if _, found, err := store.TenantKey(empty); err != nil || found {
		t.Fatalf("TenantKey after marking a tenant with no row = %t, %v", found, err)
	}

	// Malformed rows and another tenant's Transit key name are refused.
	for _, bad := range []tenantkeys.WrappedKey{
		{TransitKey: "plainpost-tenant-NOT-A-UUID", Ciphertext: keyA.Ciphertext},
		{TransitKey: keyA.TransitKey, Ciphertext: "not-a-vault-ciphertext"},
		{TransitKey: keyA.TransitKey, Ciphertext: "vault:v1:" + strings.Repeat("x", 600)},
	} {
		fresh := freshKeyTenant(t, f)
		if err := store.PutTenantKey(fresh, bad); !errors.Is(err, tenantkeys.ErrCorrupt) {
			t.Errorf("PutTenantKey(%.40q) = %v, want ErrCorrupt", bad.TransitKey+" "+bad.Ciphertext, err)
		}
	}
	if err := store.PutTenantKey(freshKeyTenant(t, f), tenantkeys.WrappedKey{TransitKey: keyB.TransitKey, Ciphertext: keyB.Ciphertext}); !errors.Is(err, tenantkeys.ErrCorrupt) {
		t.Errorf("PutTenantKey with another tenant's Transit key name = %v, want ErrCorrupt", err)
	}
	// A tenant whose directory row is gone: the foreign key refuses it for good.
	gone := tenant.NewID()
	if err := store.PutTenantKey(tenant.WithID(context.Background(), gone), liveWrappedKey(gone, "G")); !errors.Is(err, tenantkeys.ErrCorrupt) {
		t.Errorf("PutTenantKey for a tenant with no directory row = %v, want ErrCorrupt", err)
	}
}

// freshKeyTenant creates a tenant through the runtime role and returns its context.
func freshKeyTenant(t *testing.T, f *tenantIsolationLive) context.Context {
	t.Helper()
	origin, err := tenant.CanonicalOrigin("K" + strings.ReplaceAll(tenant.NewID().String()[:8], "-", "") + ".tail0000.ts.net")
	if err != nil {
		t.Fatal(err)
	}
	record, err := f.runtime.CreateTenant(context.Background(), origin)
	if err != nil {
		t.Fatal(err)
	}
	return tenant.WithID(context.Background(), record.ID)
}

// TestLiveTenantKeysSingleMode stores the installation tenant's key through a
// single-mode repository, which accepts only the installation tenant.
func TestLiveTenantKeysSingleMode(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	record, err := repository.InstallationTenant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	installation := record.ID
	tenantCtx := tenant.WithID(ctx, installation)
	if err := repository.PutTenantKey(tenantCtx, liveWrappedKey(installation, "I")); err != nil {
		t.Fatal(err)
	}
	if got, found, err := repository.TenantKey(tenantCtx); err != nil || !found || got.TransitKey != tenantkeys.TransitKeyName(installation) {
		t.Fatalf("TenantKey = %+v, %t, %v", got, found, err)
	}
	if _, _, err := repository.TenantKey(tenant.WithID(ctx, tenant.NewID())); err == nil {
		t.Fatal("single mode served another tenant's key")
	}
}
