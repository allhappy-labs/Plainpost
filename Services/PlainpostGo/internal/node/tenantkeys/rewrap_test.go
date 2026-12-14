package tenantkeys

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/openbaotest"
)

// replacingStore is memStore with the compare-and-swap rewrap.
type replacingStore struct{ *memStore }

func (s replacingStore) ReplaceTenantKey(ctx context.Context, old, rewrapped string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := s.tenant(ctx)
	if err != nil {
		return err
	}
	row, ok := s.rows[id]
	if !ok || row.DestroyedAt != nil {
		return ErrConflict
	}
	switch {
	case row.Ciphertext == old:
		row.Ciphertext = rewrapped
	case row.Previous != nil && row.Previous.Ciphertext == old:
		previous := *row.Previous
		previous.Ciphertext = rewrapped
		row.Previous = &previous
	default:
		return ErrConflict
	}
	s.rows[id] = row
	return nil
}

func providerKeyBytes(t *testing.T, p *openBaoProvider, id tenant.ID) [32]byte {
	t.Helper()
	key, err := p.DataKey(context.Background(), id)
	if err != nil {
		t.Fatalf("DataKey = %v", err)
	}
	var out [32]byte
	if err := key.With(func(k *[32]byte) error { out = *k; return nil }); err != nil {
		t.Fatal(err)
	}
	return out
}

// SEC-5: rotating the tenant's Transit key leaves the stored row under the old
// version (raising min_decryption_version then breaks the tenant). RewrapTenantKey
// re-encrypts the same data key under the latest version, after which the old
// version can be retired and the tenant's key still opens, unchanged.
func TestRewrapTenantKeyMakesTransitRotationCoverTheStoredRow(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := replacingStore{newMemStore()}
	clock := newFakeClock()
	id := tenant.ID{0x11, 0x22}
	first := newTestOpenBao(t, fake, store, clock)
	if err := first.Create(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	before := providerKeyBytes(t, first, id)
	name := TransitKeyName(id)
	fake.Rotate(name)
	row, _ := store.row(id)
	if !strings.HasPrefix(row.Ciphertext, "vault:v1:") {
		t.Fatalf("row after rotation = %q, want still v1 (rotation alone rewraps nothing)", row.Ciphertext[:9])
	}
	rewrapped, err := first.RewrapTenantKey(context.Background(), id)
	if err != nil || !rewrapped {
		t.Fatalf("RewrapTenantKey = %t, %v", rewrapped, err)
	}
	row, _ = store.row(id)
	if !strings.HasPrefix(row.Ciphertext, "vault:v2:") {
		t.Fatalf("row after rewrap = %q, want v2", row.Ciphertext[:9])
	}
	fake.SetMinDecryptionVersion(name, 2)
	fresh := newTestOpenBao(t, fake, store, clock)
	if after := providerKeyBytes(t, fresh, id); after != before {
		t.Fatal("the rewrapped row opens to a different data key")
	}
	// Already under the latest version: nothing to do.
	if rewrapped, err := fresh.RewrapTenantKey(context.Background(), id); err != nil || rewrapped {
		t.Fatalf("second RewrapTenantKey = %t, %v, want a no-op", rewrapped, err)
	}
}

// Without the rewrap, retiring the old version breaks the tenant: the hazard the
// openbao.go comment now names.
func TestRetiringTheOldTransitVersionWithoutRewrapBreaksTheTenant(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := replacingStore{newMemStore()}
	clock := newFakeClock()
	id := tenant.ID{0x33}
	p := newTestOpenBao(t, fake, store, clock)
	if err := p.Create(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	fake.Rotate(TransitKeyName(id))
	fake.SetMinDecryptionVersion(TransitKeyName(id), 2)
	fresh := newTestOpenBao(t, fake, store, clock)
	if _, err := fresh.DataKey(context.Background(), id); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("DataKey of an unrewrapped row after retiring v1 = %v, want ErrCorrupt", err)
	}
}

// A destroyed tenant is never rewrapped, a store without the swap is refused,
// and a row that changed under the rewrap is not overwritten.
func TestRewrapTenantKeyRefusals(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	clock := newFakeClock()
	plain := newMemStore()
	id := tenant.ID{0x44}
	p := newTestOpenBao(t, fake, plain, clock)
	if err := p.Create(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := p.RewrapTenantKey(context.Background(), id); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("rewrap over a store without ReplaceTenantKey = %v", err)
	}
	store := replacingStore{plain}
	q := newTestOpenBao(t, fake, store, clock)
	fake.Rotate(TransitKeyName(id))
	if err := q.Destroy(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := q.RewrapTenantKey(context.Background(), id); !errors.Is(err, ErrDestroyed) {
		t.Fatalf("rewrap of a destroyed tenant = %v, want ErrDestroyed", err)
	}
	if _, err := q.RewrapTenantKey(context.Background(), tenant.ID{0x55}); !errors.Is(err, ErrNotProvisioned) {
		t.Fatalf("rewrap of an unprovisioned tenant = %v", err)
	}
	if err := store.ReplaceTenantKey(tenant.WithID(context.Background(), id), "vault:v1:stale", "vault:v2:new"); !errors.Is(err, ErrConflict) {
		t.Fatalf("swap over a changed row = %v, want ErrConflict", err)
	}
}
