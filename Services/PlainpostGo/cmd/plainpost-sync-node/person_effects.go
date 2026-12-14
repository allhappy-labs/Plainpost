package main

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// personEffects applies a trust head's person change in the head's own
// transaction (crypto-ops hygiene design §2.6, O5 A): a person whose last
// record left the chain loses their private conversation objects and member
// records; a person the head lists again leaves the departed list.
func personEffects(repository *nodepostgres.Repository, accountID identity.AccountID) func(ctx context.Context, tx pgx.Tx, change accounttrust.PersonChange) error {
	return func(ctx context.Context, tx pgx.Tx, change accounttrust.PersonChange) error {
		result, err := repository.ApplyPersonChange(ctx, tx, accountID, principals(change.Present), principals(change.Departed))
		if err != nil {
			return err
		}
		if len(change.Departed) > 0 {
			slog.Info("trust head removes departed members' private data", "event", "node_member_departed", "persons", len(change.Departed),
				"objects", result.Objects, "records", result.Records)
		}
		return nil
	}
}

func principals(persons []account.PersonID) []string {
	ids := make([]string, 0, len(persons))
	for _, person := range persons {
		ids = append(ids, convobject.Person(person))
	}
	return ids
}
