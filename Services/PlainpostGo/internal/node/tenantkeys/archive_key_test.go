package tenantkeys

import (
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/openbaotest"
)

// An archive key wraps under the tenant's own Transit key, bound to the
// archive's nonce prefix: it opens only for that tenant and binding, never
// as a data key, and not at all once the tenant's key is destroyed.
func TestOpenBaoArchiveKeyWrap(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newMemStore()
	p := newTestOpenBao(t, fake, store, newFakeClock())
	ctx := t.Context()
	a, b := tenant.NewID(), tenant.NewID()
	for _, id := range []tenant.ID{a, b} {
		if err := p.Create(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	key := [32]byte{1, 2, 3, 4, 5, 6, 7, 8}
	binding := []byte("prefix-1")
	wrapped, err := p.WrapArchiveKey(ctx, a, &key, binding)
	if err != nil {
		t.Fatal(err)
	}
	var out [32]byte
	if err := p.UnwrapArchiveKey(ctx, a, wrapped, binding, &out); err != nil || out != key {
		t.Fatalf("UnwrapArchiveKey = %v (key equal %t)", err, out == key)
	}
	for name, open := range map[string]func() error{
		"other binding": func() error { return p.UnwrapArchiveKey(ctx, a, wrapped, []byte("prefix-2"), &out) },
		"other tenant":  func() error { return p.UnwrapArchiveKey(ctx, b, wrapped, binding, &out) },
		"not a wrap":    func() error { return p.UnwrapArchiveKey(ctx, a, "plain", binding, &out) },
		"no binding":    func() error { return p.UnwrapArchiveKey(ctx, a, wrapped, nil, &out) },
	} {
		if err := open(); !errors.Is(err, ErrCorrupt) || out != ([32]byte{}) {
			t.Fatalf("%s: UnwrapArchiveKey = %v (out wiped %t), want ErrCorrupt", name, err, out == ([32]byte{}))
		}
	}
	// The data key's wrap and an archive wrap never open as each other.
	row, _ := store.row(a)
	if err := p.UnwrapArchiveKey(ctx, a, row.Ciphertext, binding, &out); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("a data key wrap opened as an archive key: %v", err)
	}
	if err := p.transit.decrypt(ctx, TransitKeyName(a), wrapped, tenantKeyAAD(a), &out); err == nil {
		t.Fatal("an archive wrap opened as a data key")
	}

	if err := p.Destroy(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := p.UnwrapArchiveKey(ctx, a, wrapped, binding, &out); !errors.Is(err, ErrDestroyed) {
		t.Fatalf("UnwrapArchiveKey after Destroy = %v, want ErrDestroyed", err)
	}
	if _, err := p.WrapArchiveKey(ctx, a, &key, binding); !errors.Is(err, ErrDestroyed) {
		t.Fatalf("WrapArchiveKey after Destroy = %v, want ErrDestroyed", err)
	}
	// Wrapping never creates a Transit key for a tenant that has none.
	unknown := tenant.NewID()
	if _, err := p.WrapArchiveKey(ctx, unknown, &key, binding); !errors.Is(err, ErrDestroyed) {
		t.Fatalf("WrapArchiveKey of an unknown tenant = %v, want ErrDestroyed", err)
	}
	if fake.KeyExists(TransitKeyName(unknown)) || fake.KeyExists(TransitKeyName(a)) {
		t.Fatal("WrapArchiveKey created a Transit key")
	}
	fake.SetDown(true)
	if err := p.UnwrapArchiveKey(ctx, b, wrapped, binding, &out); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("UnwrapArchiveKey with Transit down = %v, want ErrUnavailable", err)
	}
}
