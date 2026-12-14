package tenantkeys

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/openbaotest"
)

// rotatingStore is replacingStore with the rotation's compare and swaps.
type rotatingStore struct{ replacingStore }

func newRotatingStore() rotatingStore { return rotatingStore{replacingStore{newMemStore()}} }

func (s rotatingStore) RotateTenantKey(ctx context.Context, current string, currentVersion uint64, next string, nextVersion uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := s.tenant(ctx)
	if err != nil {
		return err
	}
	row, ok := s.rows[id]
	if !ok || row.DestroyedAt != nil || row.Previous != nil || row.Ciphertext != current || row.KeyVersion() != currentVersion || nextVersion <= currentVersion {
		return ErrConflict
	}
	row.Previous = &PreviousWrappedKey{Ciphertext: row.Ciphertext, Version: row.KeyVersion()}
	row.Ciphertext, row.Version = next, nextVersion
	at := time.Now()
	row.RotatedAt = &at
	s.rows[id] = row
	return nil
}

func (s rotatingStore) RetirePreviousTenantKey(ctx context.Context, version uint64, previous string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := s.tenant(ctx)
	if err != nil {
		return err
	}
	row, ok := s.rows[id]
	if !ok || row.DestroyedAt != nil || row.KeyVersion() != version || row.Previous == nil || row.Previous.Ciphertext != previous {
		return ErrConflict
	}
	row.Previous = nil
	s.rows[id] = row
	return nil
}

// SEC-5: a rotation makes a fresh data key current at the next version and
// keeps the replaced one as the previous key, so values sealed under it still
// open; a second call resumes instead of making a third key; retiring the
// previous key leaves the new one alone.
func TestRotateTenantKeyMakesAFreshCurrentKeyAndKeepsThePrevious(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newRotatingStore()
	clock := newFakeClock()
	id := tenant.NewID()
	p := newTestOpenBao(t, fake, store, clock)
	if err := p.Create(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	before := providerKeyBytes(t, p, id)
	rotation, err := p.RotateTenantKey(t.Context(), id)
	if err != nil || !rotation.Started || rotation.Version != 2 || rotation.PreviousVersion != 1 || rotation.RotatedAt.IsZero() {
		t.Fatalf("RotateTenantKey = %+v, %v", rotation, err)
	}
	key, err := p.DataKey(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	previous, ok := key.Previous()
	if key.Version() != 2 || !ok || previous.Version() != 1 {
		t.Fatalf("rotated key versions = %d, previous %v", key.Version(), ok)
	}
	if keyBytes(t, previous) != before {
		t.Fatal("the previous key is not the replaced data key")
	}
	rotated := keyBytes(t, key)
	if rotated == before {
		t.Fatal("the rotated key is the replaced data key")
	}
	// Resumed: no third key.
	again, err := p.RotateTenantKey(t.Context(), id)
	if err != nil || again.Started || again.Version != 2 || again.PreviousVersion != 1 {
		t.Fatalf("second RotateTenantKey = %+v, %v; want the rotation under way", again, err)
	}
	// A fresh process loads both keys.
	fresh := newTestOpenBao(t, fake, store, clock)
	loaded, err := fresh.DataKey(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Version() != 2 || keyBytes(t, loaded) != rotated {
		t.Fatal("a fresh provider loads another current key")
	}
	if _, err := p.RetirePreviousKey(t.Context(), id, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("retire at the wrong version = %v, want ErrConflict", err)
	}
	if retired, err := p.RetirePreviousKey(t.Context(), id, 2); err != nil || !retired {
		t.Fatalf("RetirePreviousKey = %t, %v", retired, err)
	}
	if retired, err := p.RetirePreviousKey(t.Context(), id, 2); err != nil || retired {
		t.Fatalf("second RetirePreviousKey = %t, %v, want a no-op", retired, err)
	}
	after := newTestOpenBao(t, fake, store, clock)
	final, err := after.DataKey(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, has := final.Previous(); final.Version() != 2 || has || keyBytes(t, final) != rotated {
		t.Fatal("after the retirement the key is not the rotated one alone")
	}
	// The next rotation goes on from version 2.
	third, err := after.RotateTenantKey(t.Context(), id)
	if err != nil || !third.Started || third.Version != 3 || third.PreviousVersion != 2 {
		t.Fatalf("third rotation = %+v, %v", third, err)
	}
}

// Processes refresh: a provider holding the replaced key loads the rotated
// one at its next destroyed-state read (within DestroyedRecheck), and drops
// the previous key once it is retired.
func TestDataKeyReloadsARotatedKeyAtItsNextRecheck(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newRotatingStore()
	clock := newFakeClock()
	id := tenant.NewID()
	other := newTestOpenBao(t, fake, store, clock)
	if err := other.Create(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if key, err := other.DataKey(t.Context(), id); err != nil || key.Version() != 1 {
		t.Fatalf("before = %d, %v", key.Version(), err)
	}
	operator := newTestOpenBao(t, fake, store, clock)
	if _, err := operator.RotateTenantKey(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	clock.advance(DestroyedRecheck)
	key, err := other.DataKey(t.Context(), id)
	if err != nil || key.Version() != 2 {
		t.Fatalf("after a recheck = version %d, %v; want the rotated key", key.Version(), err)
	}
	if previous, ok := key.Previous(); !ok || previous.Version() != 1 {
		t.Fatal("the reloaded key has no previous key")
	}
	if _, err := operator.RetirePreviousKey(t.Context(), id, 2); err != nil {
		t.Fatal(err)
	}
	clock.advance(DestroyedRecheck)
	key, err = other.DataKey(t.Context(), id)
	if err != nil || key.Version() != 2 {
		t.Fatalf("after the retirement = %d, %v", key.Version(), err)
	}
	if _, ok := key.Previous(); ok {
		t.Fatal("the retired previous key is still served")
	}
	if RotationPropagation < verifiedBound+DestroyedRecheck {
		t.Fatalf("RotationPropagation %v is shorter than a process may keep a key", RotationPropagation)
	}
}

// The version is bound into each wrap: a row whose current and previous keys
// were swapped does not open, so the replaced key is never served as current.
func TestSwappedRotatedKeysDoNotOpen(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newRotatingStore()
	clock := newFakeClock()
	id := tenant.NewID()
	p := newTestOpenBao(t, fake, store, clock)
	if err := p.Create(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := p.RotateTenantKey(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	row, _ := store.row(id)
	swapped := row
	swapped.Ciphertext, swapped.Previous = row.Previous.Ciphertext, &PreviousWrappedKey{Ciphertext: row.Ciphertext, Version: 1}
	store.set(id, swapped)
	if _, err := newTestOpenBao(t, fake, store, clock).DataKey(t.Context(), id); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("DataKey of a swapped row = %v, want ErrCorrupt", err)
	}
	relabelled := row
	relabelled.Version = 3
	relabelled.Previous = &PreviousWrappedKey{Ciphertext: row.Previous.Ciphertext, Version: 1}
	store.set(id, relabelled)
	if _, err := newTestOpenBao(t, fake, store, clock).DataKey(t.Context(), id); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("DataKey of a relabelled row = %v, want ErrCorrupt", err)
	}
}

// A rewrap during a rotation covers the previous key too, so the old Transit
// version can be retired with both keys still opening.
func TestRewrapCoversTheRotationsPreviousKey(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	store := newRotatingStore()
	clock := newFakeClock()
	id := tenant.NewID()
	p := newTestOpenBao(t, fake, store, clock)
	if err := p.Create(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := p.RotateTenantKey(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	key, err := p.DataKey(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	previous, _ := key.Previous()
	current, old := keyBytes(t, key), keyBytes(t, previous)
	name := TransitKeyName(id)
	fake.Rotate(name)
	if rewrapped, err := p.RewrapTenantKey(t.Context(), id); err != nil || !rewrapped {
		t.Fatalf("RewrapTenantKey = %t, %v", rewrapped, err)
	}
	row, _ := store.row(id)
	if !strings.HasPrefix(row.Ciphertext, "vault:v2:") || !strings.HasPrefix(row.Previous.Ciphertext, "vault:v2:") {
		t.Fatalf("row after rewrap = %q / %q, want both under Transit v2", row.Ciphertext[:9], row.Previous.Ciphertext[:9])
	}
	fake.SetMinDecryptionVersion(name, 2)
	loaded, err := newTestOpenBao(t, fake, store, clock).DataKey(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	loadedPrevious, _ := loaded.Previous()
	if keyBytes(t, loaded) != current || keyBytes(t, loadedPrevious) != old {
		t.Fatal("a rewrapped key opens to another data key")
	}
}

func TestRotateTenantKeyRefusals(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	clock := newFakeClock()
	id := tenant.NewID()
	plain := replacingStore{newMemStore()}
	p := newTestOpenBao(t, fake, plain, clock)
	if err := p.Create(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := p.RotateTenantKey(t.Context(), id); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("rotate over a store without the swaps = %v", err)
	}
	if _, err := p.RetirePreviousKey(t.Context(), id, 1); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("retire over a store without the swaps = %v", err)
	}
	store := rotatingStore{plain}
	q := newTestOpenBao(t, fake, store, clock)
	if _, err := q.RotateTenantKey(t.Context(), tenant.NewID()); !errors.Is(err, ErrNotProvisioned) {
		t.Fatalf("rotate of an unprovisioned tenant = %v", err)
	}
	if err := q.Destroy(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := q.RotateTenantKey(t.Context(), id); !errors.Is(err, ErrDestroyed) {
		t.Fatalf("rotate of a destroyed tenant = %v, want ErrDestroyed", err)
	}
	if err := store.RotateTenantKey(tenant.WithID(context.Background(), id), "vault:v1:stale", 1, "vault:v1:new", 2); !errors.Is(err, ErrConflict) {
		t.Fatalf("rotate over a changed row = %v, want ErrConflict", err)
	}
}
