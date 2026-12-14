package tenantkeystest

import (
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

func bytesOf(t *testing.T, k tenantkeys.DataKey) [32]byte {
	t.Helper()
	var out [32]byte
	if err := k.With(func(key *[32]byte) error { out = *key; return nil }); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestEphemeralKeysPerTenant(t *testing.T) {
	ctx := context.Background()
	p := NewEphemeral()
	a, b := tenant.NewID(), tenant.NewID()
	ka, err := p.DataKey(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := p.DataKey(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if bytesOf(t, ka) == bytesOf(t, kb) || bytesOf(t, ka) == ([32]byte{}) {
		t.Fatal("tenants share a key")
	}
	if ka.Version() != 1 {
		t.Fatal("version")
	}
	want := bytesOf(t, ka)
	p.Forget(a)
	again, err := p.DataKey(ctx, a)
	if err != nil || bytesOf(t, again) != want {
		t.Fatal("key changed after Forget")
	}
	if err := p.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := p.Destroy(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := again.With(func(*[32]byte) error { return nil }); !errors.Is(err, tenantkeys.ErrUnavailable) {
		t.Fatal("destroyed key still opens")
	}
	if _, err := p.DataKey(ctx, a); !errors.Is(err, tenantkeys.ErrDestroyed) {
		t.Fatalf("DataKey after Destroy = %v", err)
	}
	if err := p.Create(ctx, a); !errors.Is(err, tenantkeys.ErrDestroyed) {
		t.Fatalf("Create after Destroy = %v", err)
	}
	if err := p.Destroy(ctx, a); err != nil {
		t.Fatal("Destroy is not idempotent")
	}
	if _, err := p.DataKey(ctx, b); err != nil {
		t.Fatal("B affected by A's destroy")
	}
}
