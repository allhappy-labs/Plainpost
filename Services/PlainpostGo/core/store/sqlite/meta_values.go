package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Named values in core_store_meta that a client package keeps (P6-sw: the switcher's pending switches). Such a key
// starts with "client." so it can't touch the file's own keys (epoch, search_cursor_key, search_repair,
// reset_floor). core_store_meta is core-only and never carried over a schema bump or a reset: a value here is
// state the client can rebuild (the switcher re-records a pending switch on its next catalog pass). The exception is a
// "client.carried." key (calendar_erasures.go): an obligation, which the carry-over copies.

const clientMetaPrefix = "client."

func clientMetaKey(key string) (string, error) {
	if !strings.HasPrefix(key, clientMetaPrefix) || len(key) == len(clientMetaPrefix) || len(key) > 256 {
		return "", fmt.Errorf("core store: %q isn't a client meta key", key)
	}
	return key, nil
}

// ClientMetaValue reads one client value; ok is false when it's absent.
func (d *DB) ClientMetaValue(ctx context.Context, key string) (value string, ok bool, err error) {
	if key, err = clientMetaKey(key); err != nil {
		return "", false, err
	}
	err = d.queryRow(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("core store: meta value: %w", err)
	}
	return value, true, nil
}

// SetClientMetaValue writes one client value; an empty value deletes it.
func (d *DB) SetClientMetaValue(ctx context.Context, key, value string) error {
	key, err := clientMetaKey(key)
	if err != nil {
		return err
	}
	return d.Update(ctx, func(tx *sql.Tx) error {
		if value == "" {
			_, err := tx.ExecContext(ctx, `DELETE FROM core_store_meta WHERE key = ?`, key)
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
		return err
	})
}
