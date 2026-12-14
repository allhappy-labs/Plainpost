package sqlite

import (
	"context"
	"database/sql"
	"fmt"
)

// Auxiliary indexes are indexes outside schemaSQL. An index changes no result, only the plan a read gets, and no
// reader depends on one being there, so adding one needs no schema bump: a bump wipes every device's mail cache
// and syncs it again (decision 11), which is far too much to pay for a faster count.
//
// A new file gets them with its schema (createSchema). A file made before one existed gets it from the writer's
// maintenance pass (Maintain), in the background; until then its reads use the plans they had. Every statement is
// CREATE INDEX IF NOT EXISTS, and a query never names one with INDEXED BY.
//
// A schema bump takes the list into schemaSQL and empties it. Schema 25 did that for the first two:
// messages_account_unread (ST-3: the folder unread counts are driven from an account's unread messages, 200k
// messages: 254 ms to 47 ms) and threads_account (ST-10: an account's threads, for a purge in batches).
var auxiliaryIndexes = []struct{ name, sql string }{}

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// createAuxiliaryIndexes creates every auxiliary index that is missing.
func createAuxiliaryIndexes(ctx context.Context, db sqlExecer) error {
	for _, index := range auxiliaryIndexes {
		if _, err := db.ExecContext(ctx, index.sql); err != nil {
			return fmt.Errorf("core store: auxiliary index %s: %w", index.name, err)
		}
	}
	return nil
}

// ensureAuxiliaryIndexes creates the auxiliary indexes a file made before them lacks, and reports how many it
// made. A file that has them all costs one read.
func (d *DB) ensureAuxiliaryIndexes(ctx context.Context) (int, error) {
	missing := 0
	for _, index := range auxiliaryIndexes {
		var found bool
		if err := d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'index' AND name = ?)`, index.name).Scan(&found); err != nil {
			return 0, fmt.Errorf("core store: auxiliary index %s: %w", index.name, err)
		}
		if !found {
			missing++
		}
	}
	if missing == 0 {
		return 0, nil
	}
	return missing, createAuxiliaryIndexes(ctx, d.db)
}
