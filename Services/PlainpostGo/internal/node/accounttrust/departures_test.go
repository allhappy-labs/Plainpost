package accounttrust

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestPersonChangeCountsAPersonPresentWhileAnyRecordRemains: a person leaves
// only with their last record (a device or a recovery key); the Node record
// carries no person.
func TestPersonChangeCountsAPersonPresentWhileAnyRecordRemains(t *testing.T) {
	w := newWorld(t)
	w.seedGenesis()
	w.join(w.a, w.c, "Pixel")
	second := trusttest.NewDevice(w.c.PersonID, "windows", account.RoleMember)
	w.join(w.c, second, "Surface")
	var changes []PersonChange
	store := &PostgresStore{}
	store.SetPersonEffects(func(_ context.Context, _ pgx.Tx, change PersonChange) error {
		changes = append(changes, change)
		return nil
	})
	apply := func(previous *Head, next Head) PersonChange {
		t.Helper()
		changes = nil
		effects := store.personEffectsOf(previous, next)
		if effects == nil || effects(context.Background(), nil) != nil || len(changes) != 1 {
			t.Fatalf("effects = %v, changes %v", effects != nil, changes)
		}
		return changes[0]
	}
	full, _ := w.head()
	seeded := apply(nil, full)
	if len(seeded.Departed) != 0 || len(seeded.Present) != 2 {
		t.Fatalf("seed = %+v; want both persons present, none departed", seeded)
	}

	oneLeft := w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.c.ID}}))
	if change := apply(&full, oneLeft); len(change.Departed) != 0 || len(change.Present) != 2 {
		t.Fatalf("one of two devices removed = %+v", change)
	}
	key := trusttest.NewRecoveryKey(w.c.PersonID, account.RoleMember)
	withKey := w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{key}}))
	noDevice := w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{second.ID}}))
	if change := apply(&withKey, noDevice); len(change.Departed) != 0 {
		t.Fatalf("a recovery key left = %+v; the person is still present", change)
	}
	gone := w.writeNext(w.store, w.next(w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{key.ID}}))
	change := apply(&noDevice, gone)
	if len(change.Departed) != 1 || change.Departed[0] != w.c.PersonID || len(change.Present) != 1 || change.Present[0] != w.a.PersonID {
		t.Fatalf("last record removed = %+v", change)
	}
	if (&PostgresStore{}).personEffectsOf(&noDevice, gone) != nil {
		t.Fatal("a store without effects has some")
	}
}
