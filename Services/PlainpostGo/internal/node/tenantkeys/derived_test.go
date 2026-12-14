package tenantkeys

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// countingDerive is a toy derivation, key XOR version, that counts its
// calls so a test can tell a fresh derivation from a cached one.
func countingDerive(calls *int) func(key *[32]byte, version uint64, out *[32]byte) error {
	return func(key *[32]byte, version uint64, out *[32]byte) error {
		*calls++
		for i := range out {
			out[i] = key[i] ^ byte(version)
		}
		return nil
	}
}

func derivedCache(t *testing.T) (*cache, tenant.ID, DataKey) {
	t.Helper()
	unwrap := func(context.Context, tenant.ID) ([32]byte, uint64, *[32]byte, uint64, error) {
		var current, previous [32]byte
		for i := range current {
			current[i], previous[i] = 0xA0, 0x50
		}
		return current, 7, &previous, 6, nil
	}
	c := newCache(unwrap, 0, 0, time.Now)
	id := tenant.NewID()
	key, err := c.get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return c, id, key
}

func TestWithDerivedDerivesOncePerKey(t *testing.T) {
	c, id, key := derivedCache(t)
	defer c.evict(id)
	calls := 0
	derive := countingDerive(&calls)
	var got [32]byte
	for range 3 {
		if err := key.WithDerived("label", derive, func(derived *[32]byte) error {
			got = *derived
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 || got[0] != 0xA0^7 {
		t.Fatalf("calls = %d, derived[0] = %#x", calls, got[0])
	}
	// The previous key has its own cell, derived with its own version.
	previous, _ := key.Previous()
	if err := previous.WithDerived("label", derive, func(derived *[32]byte) error {
		got = *derived
		return nil
	}); err != nil || calls != 2 || got[0] != 0x50^6 {
		t.Fatalf("previous: err = %v, calls = %d, derived[0] = %#x", err, calls, got[0])
	}
	// Another label replaces the cell.
	if err := key.WithDerived("other", derive, func(*[32]byte) error { return nil }); err != nil || calls != 3 {
		t.Fatalf("other label: err = %v, calls = %d", err, calls)
	}
}

func TestWithDerivedIsWipedWithTheKey(t *testing.T) {
	c, id, key := derivedCache(t)
	calls := 0
	if err := key.WithDerived("label", countingDerive(&calls), func(*[32]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	previous, _ := key.Previous()
	if err := previous.WithDerived("label", countingDerive(&calls), func(*[32]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	derived, previousDerived := key.slot.derived, previous.slot.derived
	if *derived == ([32]byte{}) || *previousDerived == ([32]byte{}) {
		t.Fatal("derived keys empty before evict")
	}
	c.evict(id)
	if *derived != ([32]byte{}) || *previousDerived != ([32]byte{}) {
		t.Fatal("derived key bytes not wiped by evict")
	}
	called := false
	err := key.WithDerived("label", countingDerive(&calls), func(*[32]byte) error {
		called = true
		return nil
	})
	if !errors.Is(err, ErrUnavailable) || called {
		t.Fatalf("evicted key: err = %v, fn called = %v", err, called)
	}
	// A reused slot never hands out the earlier tenant's derived key.
	reused, err := keyArena.allocate()
	if err != nil {
		t.Fatal(err)
	}
	defer keyArena.release(reused)
	if reused.derivedLabel != "" {
		t.Fatal("released slot keeps its derived label")
	}
}

func TestWithDerivedFailedDerivationCachesNothing(t *testing.T) {
	c, id, key := derivedCache(t)
	defer c.evict(id)
	failure := errors.New("derive failed")
	err := key.WithDerived("label", func(_ *[32]byte, _ uint64, out *[32]byte) error {
		out[0] = 1
		return failure
	}, func(*[32]byte) error {
		t.Fatal("fn called after a failed derivation")
		return nil
	})
	if !errors.Is(err, failure) || *key.slot.derived != ([32]byte{}) || key.slot.derivedLabel != "" {
		t.Fatalf("err = %v, derived kept after failure", err)
	}
	calls := 0
	if err := key.WithDerived("label", countingDerive(&calls), func(*[32]byte) error { return nil }); err != nil || calls != 1 {
		t.Fatalf("retry: err = %v, calls = %d", err, calls)
	}
}
