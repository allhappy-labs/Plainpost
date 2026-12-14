package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Carried orphans (STO-6). The carry-over copies child rows (label assignments and exclusions, seen intents, queued
// and confirmed changes, rule bookkeeping) with foreign keys off, before the messages they name resync. A message
// whose rows were carried but that hasn't come back may be deleted on the server, or merely not synced: in a mailbox
// outside the sync selection (Gmail's All Mail, Trash, Spam), older than a recent-mail window, or moved while the
// store was reset (archived in Gmail: only in All Mail now). Only the first may lose its rows, so the sweep asks for
// proof that the server no longer has the message anywhere:
//
//   - the carry-over records each carried message (core_carried_messages: its old account column) and its old copies
//     (core_carried_copies: account, path, UIDVALIDITY, UID) from the old file;
//   - a message's rows go only when it is still absent, it had at least one copy, each copy is in a mailbox synced
//     since down to that UID (the same UIDVALIDITY, the cursor's baseline done, and its history complete or the UID
//     above its floor: the floor UID itself is never read), and each copy's account is fully covered: it lists
//     selectable mailboxes, and every one of them (All Mail too, where the provider has one) is synced to the bottom
//     (history complete, or no floor). A message moved anywhere in such an account would be there again;
//   - a message with no recorded copy, an account with a mailbox never synced (a Node-backed account's included: the
//     core keeps no per-mailbox cursor for its mirror), or a copy outside the synced window keeps its rows, and they
//     attach again when the message syncs.
//
// The record only shrinks: a message that came back or was swept leaves it, so it is bounded by what the carry-over
// copied, and the record is user content itself (carried over at a later reset, so a second reset keeps it). The
// sweep is a few set queries, with nothing written unless something changed; with no record, one probe. An account's
// purge (PurgeAccountMail) counts that account as gone. The maintenance pass and the purge run it.

// recordCarriedReferences adds the old file's carried messages and their copies to the record, inside the carry-over's
// transaction (old is attached; the record's own rows were carried with the other tables). An old file without
// mailbox_messages records the messages with no copy.
func recordCarriedReferences(ctx context.Context, conn *sql.Conn) error {
	memberships, err := tableColumns(ctx, conn, "old", "mailbox_messages")
	if err != nil {
		return err
	}
	oldMessages, err := tableColumns(ctx, conn, "old", "messages")
	if err != nil {
		return err
	}
	owner := `NULL`
	if contains(oldMessages, "account_id") {
		owner = `(SELECT om.account_id FROM old.messages om WHERE om.id = r.id)`
	}
	for _, table := range carryOverTables {
		oldColumns, err := tableColumns(ctx, conn, "old", table)
		if err != nil {
			return err
		}
		if len(oldColumns) == 0 {
			continue
		}
		columns, err := messageReferences(ctx, conn, table)
		if err != nil {
			return err
		}
		for _, column := range columns {
			if !contains(oldColumns, column) {
				continue
			}
			ids := fmt.Sprintf(`SELECT DISTINCT %s AS id FROM old.%s WHERE %s IS NOT NULL`, quoteIdent(column), quoteIdent(table), quoteIdent(column))
			if _, err := conn.ExecContext(ctx, `INSERT INTO main.core_carried_messages (message_id, account_id)
				SELECT r.id, `+owner+` FROM (`+ids+`) r WHERE true ON CONFLICT(message_id) DO NOTHING`); err != nil {
				return fmt.Errorf("core store: carry over %s: record: %w", table, err)
			}
			if len(memberships) == 0 {
				continue
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO main.core_carried_copies (message_id, account_id, mailbox_path, uid_validity, uid)
				SELECT mm.message_id, mm.account_id, mm.mailbox_path, mm.uid_validity, mm.uid
				FROM (`+ids+`) r JOIN old.mailbox_messages mm ON mm.message_id = r.id WHERE true ON CONFLICT DO NOTHING`); err != nil {
				return fmt.Errorf("core store: carry over %s: record copies: %w", table, err)
			}
		}
	}
	return nil
}

func contains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// carriedOrphanProof selects the recorded messages the server is known to have deleted (see above); ?1 is the purged
// account (” for none): its copies, and its messages with none, count as gone.
const carriedOrphanProof = `
WITH covered_mailbox AS (
	SELECT k.account_id, k.mailbox_path, k.uid_validity, k.floor, k.history_complete
	FROM core_sync_cursors k
	JOIN mailbox_sync_state s ON s.account_id = k.account_id AND s.mailbox_path = k.mailbox_path
	WHERE k.baseline = 0 AND s.baseline_complete = 1
),
uncovered_account AS (
	SELECT DISTINCT c.account_id FROM core_carried_copies c
	WHERE c.account_id != ?1 AND (
		NOT EXISTS (SELECT 1 FROM mailboxes m WHERE m.account_id = c.account_id AND m.is_selectable = 1)
		OR EXISTS (SELECT 1 FROM mailboxes m WHERE m.account_id = c.account_id AND m.is_selectable = 1
			AND NOT EXISTS (SELECT 1 FROM covered_mailbox x WHERE x.account_id = m.account_id
				AND x.mailbox_path = m.path COLLATE NOCASE AND (x.history_complete = 1 OR x.floor = 0))))
)
SELECT r.message_id FROM core_carried_messages r
WHERE NOT EXISTS (SELECT 1 FROM messages WHERE messages.id = r.message_id)
	AND (
		(NOT EXISTS (SELECT 1 FROM core_carried_copies c WHERE c.message_id = r.message_id) AND ?1 != '' AND r.account_id = ?1)
		OR (EXISTS (SELECT 1 FROM core_carried_copies c WHERE c.message_id = r.message_id)
			AND NOT EXISTS (SELECT 1 FROM core_carried_copies c WHERE c.message_id = r.message_id AND c.account_id != ?1 AND (
				c.account_id IN (SELECT account_id FROM uncovered_account)
				OR NOT EXISTS (SELECT 1 FROM covered_mailbox x WHERE x.account_id = c.account_id
					AND x.mailbox_path = c.mailbox_path COLLATE NOCASE AND x.uid_validity = c.uid_validity
					AND (x.history_complete = 1 OR c.uid > x.floor))))))`

// sweepCarriedOrphans deletes the carried child rows of each recorded message the server is known to have deleted,
// drops from the record the messages that came back or went, and returns how many child rows went. purgedAccount
// (PurgeAccountMail): that account counts as gone.
func sweepCarriedOrphans(ctx context.Context, tx sqlTx, _ time.Time, purgedAccount string) (int64, error) {
	var recorded bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_carried_messages)`).Scan(&recorded); err != nil || !recorded {
		return 0, err
	}
	// Came back: the rows are attached again, and the message leaves the record.
	for _, table := range []string{"core_carried_copies", "core_carried_messages"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE message_id IN (SELECT id FROM messages)`); err != nil {
			return 0, fmt.Errorf("core store: sweep carried: %w", err)
		}
	}
	rows, err := tx.QueryContext(ctx, carriedOrphanProof, purgedAccount)
	if err != nil {
		return 0, fmt.Errorf("core store: sweep carried: %w", err)
	}
	var gone []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		gone = append(gone, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var deleted int64
	for start := 0; start < len(gone); start += 400 {
		chunk := gone[start:min(start+400, len(gone))]
		list := strings.TrimSuffix(strings.Repeat("?, ", len(chunk)), ", ")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		for _, table := range carryOverTables {
			columns, err := messageReferences(ctx, tx, table)
			if err != nil {
				return 0, err
			}
			for _, column := range columns {
				result, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE %s IN (%s)`, quoteIdent(table), quoteIdent(column), list), args...)
				if err != nil {
					return 0, fmt.Errorf("core store: sweep carried %s: %w", table, err)
				}
				n, _ := result.RowsAffected()
				deleted += n
			}
		}
		for _, table := range []string{"core_carried_copies", "core_carried_messages"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE message_id IN (`+list+`)`, args...); err != nil {
				return 0, fmt.Errorf("core store: sweep carried: %w", err)
			}
		}
	}
	return deleted, nil
}

// messageReferences are table's columns with a foreign key to messages(id).
func messageReferences(ctx context.Context, tx sqlTx, table string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT "from" FROM pragma_foreign_key_list(?) WHERE "table" = 'messages'`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return nil, err
		}
		columns = append(columns, column)
	}
	return columns, rows.Err()
}

func quoteIdent(name string) string {
	out := []byte{'"'}
	for i := 0; i < len(name); i++ {
		if name[i] == '"' {
			out = append(out, '"')
		}
		out = append(out, name[i])
	}
	return string(append(out, '"'))
}

// SweepCarriedOrphans runs the orphan sweep now (the maintenance pass runs it too); it returns how many rows went.
func (d *DB) SweepCarriedOrphans(ctx context.Context, now time.Time) (int64, error) {
	var deleted int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		var err error
		deleted, err = sweepCarriedOrphans(ctx, tx, now, "")
		return err
	})
	return deleted, err
}
