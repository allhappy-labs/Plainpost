package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// DumpRows runs a read query and returns its rows as column → value maps: INTEGER as int64, REAL as float64, TEXT
// as string, NULL as nil and BLOB as {"sha256": hex, "length": n}. It is for tests and diagnostics outside this
// package (the device engine's parity check), which may not use database/sql themselves.
func (d *DB) DumpRows(ctx context.Context, query string, args ...any) ([]map[string]any, error) {
	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: dump: %w", err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(columns))
		for i, column := range columns {
			switch v := values[i].(type) {
			case []byte:
				digest := sha256.Sum256(v)
				row[column] = map[string]any{"sha256": hex.EncodeToString(digest[:]), "length": int64(len(v))}
			default:
				row[column] = v
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// MessagesWithBodies is the messages table with each message's bodies beside its row, as the app DB has it and as
// the core had it before schema 25: `SELECT * FROM `+MessagesWithBodies. For a dump compared with the Swift store's.
const MessagesWithBodies = `(SELECT m.*, COALESCE(b.body_text, '') AS body_text, b.body_html AS body_html
    FROM messages m LEFT JOIN message_bodies b ON b.message_id = m.id)`

// ExecForTest runs one write statement on the writer, outside any op (tests and debug seeding only, like
// DumpRows: callers outside this package may not use database/sql). A statement that names body_text or body_html
// writes messages as the app DB shapes them (ExecAppScript).
func (d *DB) ExecForTest(ctx context.Context, query string, args ...any) error {
	if d.role != store.Writer {
		return ErrReadOnly
	}
	if strings.Contains(query, "body_text") || strings.Contains(query, "body_html") {
		return d.Update(ctx, func(tx *sql.Tx) error { return execAppScript(ctx, tx, query, args...) })
	}
	_, err := d.db.ExecContext(ctx, query, args...)
	return err
}
