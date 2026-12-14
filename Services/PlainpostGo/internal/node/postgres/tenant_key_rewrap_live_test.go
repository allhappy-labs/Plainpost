package postgres

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// SEC-5: ReplaceTenantKey swaps the wrapped key only over the exact row read,
// never for a destroyed tenant, and only within the tenant (runtime role, RLS).
func TestLiveReplaceTenantKeyIsACompareAndSwapWithinTheTenant(t *testing.T) {
	f := newTenantIsolationLive(t)
	a, b := freshKeyTenant(t, f), freshKeyTenant(t, f)
	idA, _ := tenant.IDFrom(a)
	idB, _ := tenant.IDFrom(b)
	keyA, keyB := liveWrappedKey(idA, "A"), liveWrappedKey(idB, "B")
	for ctx, key := range map[string]tenantkeys.WrappedKey{"a": keyA, "b": keyB} {
		target := a
		if ctx == "b" {
			target = b
		}
		if err := f.runtime.PutTenantKey(target, key); err != nil {
			t.Fatal(err)
		}
	}
	rewrapped := "vault:v2:" + keyA.Ciphertext[len("vault:v1:"):]
	// B's context cannot replace A's row, even naming A's ciphertext.
	if err := f.runtime.ReplaceTenantKey(b, keyA.Ciphertext, rewrapped); !errors.Is(err, tenantkeys.ErrConflict) {
		t.Fatalf("replace across tenants = %v, want ErrConflict", err)
	}
	if err := f.runtime.ReplaceTenantKey(a, "vault:v1:stale-stale-stale", rewrapped); !errors.Is(err, tenantkeys.ErrConflict) {
		t.Fatalf("replace over a changed row = %v, want ErrConflict", err)
	}
	if err := f.runtime.ReplaceTenantKey(a, keyA.Ciphertext, rewrapped); err != nil {
		t.Fatalf("replace = %v", err)
	}
	if got, _, _ := f.runtime.TenantKey(a); got.Ciphertext != rewrapped {
		t.Fatalf("A's row = %q, want the rewrapped key", got.Ciphertext)
	}
	if got, _, _ := f.runtime.TenantKey(b); got.Ciphertext != keyB.Ciphertext {
		t.Fatal("B's row changed")
	}
	if err := f.runtime.MarkTenantKeyDestroyed(b, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.ReplaceTenantKey(b, keyB.Ciphertext, "vault:v2:"+keyB.Ciphertext[len("vault:v1:"):]); !errors.Is(err, tenantkeys.ErrConflict) {
		t.Fatalf("replace of a destroyed tenant's key = %v, want ErrConflict", err)
	}
}

// SEC-5: RotateTenantKey moves the current key to previous and stores the new
// one only over the exact row read, never twice without a retirement, never
// for a destroyed tenant and only within the tenant; the rewrap swap reaches
// the previous key too; RetirePreviousTenantKey drops it only at the right
// version. The row's constraints refuse a malformed previous key.
func TestLiveRotateTenantKeyIsACompareAndSwapWithinTheTenant(t *testing.T) {
	f := newTenantIsolationLive(t)
	a, b := freshKeyTenant(t, f), freshKeyTenant(t, f)
	idA, _ := tenant.IDFrom(a)
	idB, _ := tenant.IDFrom(b)
	keyA, keyB := liveWrappedKey(idA, "A"), liveWrappedKey(idB, "B")
	if err := f.runtime.PutTenantKey(a, keyA); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.PutTenantKey(b, keyB); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := f.runtime.TenantKey(a); got.KeyVersion() != 1 || got.Version != 1 || got.Previous != nil || got.RotatedAt != nil {
		t.Fatalf("a stored key = %+v, want version 1 with no previous", got)
	}
	next := "vault:v1:" + strings.Repeat("N", 40)
	if err := f.runtime.RotateTenantKey(b, keyA.Ciphertext, 1, next, 2); !errors.Is(err, tenantkeys.ErrConflict) {
		t.Fatalf("rotate across tenants = %v, want ErrConflict", err)
	}
	if err := f.runtime.RotateTenantKey(a, keyA.Ciphertext, 2, next, 3); !errors.Is(err, tenantkeys.ErrConflict) {
		t.Fatalf("rotate at the wrong version = %v, want ErrConflict", err)
	}
	if err := f.runtime.RotateTenantKey(a, keyA.Ciphertext, 1, "not-a-wrap", 2); !errors.Is(err, tenantkeys.ErrCorrupt) {
		t.Fatalf("rotate to a malformed key = %v, want ErrCorrupt", err)
	}
	if err := f.runtime.RotateTenantKey(a, keyA.Ciphertext, 1, next, 2); err != nil {
		t.Fatalf("rotate = %v", err)
	}
	got, _, err := f.runtime.TenantKey(a)
	if err != nil || got.Ciphertext != next || got.KeyVersion() != 2 || got.Previous == nil || got.Previous.Ciphertext != keyA.Ciphertext || got.Previous.Version != 1 || got.RotatedAt == nil {
		t.Fatalf("A after the rotation = %+v, %v", got, err)
	}
	if err := f.runtime.RotateTenantKey(a, next, 2, "vault:v1:"+strings.Repeat("M", 40), 3); !errors.Is(err, tenantkeys.ErrConflict) {
		t.Fatalf("a second rotation before the retirement = %v, want ErrConflict", err)
	}
	// The rewrap reaches the previous key.
	rewrapped := "vault:v2:" + keyA.Ciphertext[len("vault:v1:"):]
	if err := f.runtime.ReplaceTenantKey(a, keyA.Ciphertext, rewrapped); err != nil {
		t.Fatalf("rewrap of the previous key = %v", err)
	}
	if got, _, _ := f.runtime.TenantKey(a); got.Ciphertext != next || got.Previous.Ciphertext != rewrapped {
		t.Fatalf("A after rewrapping its previous key = %+v", got)
	}
	if err := f.runtime.RetirePreviousTenantKey(a, 1, rewrapped); !errors.Is(err, tenantkeys.ErrConflict) {
		t.Fatalf("retire at the wrong version = %v, want ErrConflict", err)
	}
	if err := f.runtime.RetirePreviousTenantKey(b, 2, rewrapped); !errors.Is(err, tenantkeys.ErrConflict) {
		t.Fatalf("retire across tenants = %v, want ErrConflict", err)
	}
	if err := f.runtime.RetirePreviousTenantKey(a, 2, rewrapped); err != nil {
		t.Fatalf("retire = %v", err)
	}
	if got, _, _ := f.runtime.TenantKey(a); got.Previous != nil || got.KeyVersion() != 2 || got.Ciphertext != next {
		t.Fatalf("A after the retirement = %+v", got)
	}
	if got, _, _ := f.runtime.TenantKey(b); got.Ciphertext != keyB.Ciphertext || got.KeyVersion() != 1 || got.Previous != nil {
		t.Fatal("B's row changed")
	}
	if err := f.runtime.MarkTenantKeyDestroyed(b, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.RotateTenantKey(b, keyB.Ciphertext, 1, "vault:v1:"+strings.Repeat("D", 40), 2); !errors.Is(err, tenantkeys.ErrConflict) {
		t.Fatalf("rotate of a destroyed tenant's key = %v, want ErrConflict", err)
	}
	// The constraints: a previous key needs its version, below the current one.
	for _, statement := range []string{
		"UPDATE node_tenant_keys SET previous_wrapped_key = wrapped_key",
		"UPDATE node_tenant_keys SET previous_wrapped_key = wrapped_key, previous_key_version = key_version",
		"UPDATE node_tenant_keys SET key_version = 0",
	} {
		if _, err := f.runtime.pool.Exec(a, statement); err == nil {
			t.Fatalf("%q was accepted", statement)
		}
	}
}
