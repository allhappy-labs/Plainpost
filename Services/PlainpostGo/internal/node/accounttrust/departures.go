package accounttrust

import (
	"bytes"
	"context"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
)

// PersonChange is what a head write does to the account's persons
// (crypto-ops hygiene design §2.6, O5 A): Present is every person with a
// record in the new head, Departed every person of the replaced head with no
// record left in it. A person who still has one device, or another record of
// any kind, is present, not departed. Both are sorted and hold no zero ID.
type PersonChange struct {
	Present  []account.PersonID
	Departed []account.PersonID
}

// SetPersonEffects sets what applies a head's PersonChange in the head's own
// transaction: the write and its effects commit together or not at all, so a
// crash never leaves a departed person's private data behind a head that no
// longer lists them. An error fails the write. Call before the store is
// shared.
func (store *PostgresStore) SetPersonEffects(effects func(ctx context.Context, tx pgx.Tx, change PersonChange) error) {
	store.personEffects = effects
}

// personEffectsOf is the in-transaction effect of replacing previous (nil when
// the write seeds the store) with next, or nil when no effects are set or
// next's state can't be read (checkWrite refuses such a head).
func (store *PostgresStore) personEffectsOf(previous *Head, next Head) func(ctx context.Context, tx pgx.Tx) error {
	if store.personEffects == nil {
		return nil
	}
	present, ok := headPersons(next.CommitWire)
	if !ok {
		return nil
	}
	change := PersonChange{Present: present}
	if previous != nil {
		if before, ok := headPersons(previous.CommitWire); ok {
			change.Departed = departedPersons(before, present)
		}
	}
	effects := store.personEffects
	return func(ctx context.Context, tx pgx.Tx) error { return effects(ctx, tx, change) }
}

// headPersons is every person with a record in a head's state, sorted and
// deduplicated; the Node's record (zero person) is left out.
func headPersons(commitWire []byte) ([]account.PersonID, bool) {
	state, err := ParseHeadState(commitWire)
	if err != nil {
		return nil, false
	}
	seen := make(map[account.PersonID]struct{}, len(state.Members))
	persons := make([]account.PersonID, 0, len(state.Members))
	for _, member := range state.Members {
		if member.PersonID.IsZero() {
			continue
		}
		if _, dup := seen[member.PersonID]; dup {
			continue
		}
		seen[member.PersonID] = struct{}{}
		persons = append(persons, member.PersonID)
	}
	sortPersons(persons)
	return persons, true
}

// departedPersons is every person of before not in after (both sorted).
func departedPersons(before, after []account.PersonID) []account.PersonID {
	kept := make(map[account.PersonID]struct{}, len(after))
	for _, person := range after {
		kept[person] = struct{}{}
	}
	var departed []account.PersonID
	for _, person := range before {
		if _, ok := kept[person]; !ok {
			departed = append(departed, person)
		}
	}
	return departed
}

func sortPersons(persons []account.PersonID) {
	sort.Slice(persons, func(i, j int) bool { return bytes.Compare(persons[i][:], persons[j][:]) < 0 })
}
