package sqlite

import (
	"context"
	"database/sql"
	"strings"
)

// Account deletion's calendar half (P7-u3). PurgeAccountMail erases an account's mail in this file; the core then
// erases its calendar in core-calendar.sqlite, a separate file and transaction. So the purge records the obligation
// in core_store_meta in its own transaction (a "client.carried." key: unlike other client values it is carried over
// a schema bump and a reset, carryover.go), and the core forgets it once the calendar erase committed. A purge that
// commits but whose calendar erase fails, or a process exit between the two, leaves the record for the next writer
// start's sweep. Idempotent: the purge's repeat records it again, the erase's repeat erases nothing more.

// carriedMetaPrefix marks the client values a carry-over keeps.
const carriedMetaPrefix = clientMetaPrefix + "carried."

const calendarErasurePrefix = carriedMetaPrefix + "calendar-erase."

func recordCalendarErasure(o *OpTx, accountID string) error {
	_, err := o.Exec(`INSERT INTO core_store_meta (key, value) VALUES (?, '1') ON CONFLICT(key) DO NOTHING`,
		calendarErasurePrefix+accountID)
	return err
}

// PendingCalendarErasure is a purged account whose calendar erase hasn't been confirmed (ForgetCalendarErasure).
// Live: the account has mail state again (a source or a mailbox: it was added again since, or a deletion recovery
// hasn't purged yet), so its calendar is no longer the deleted account's to erase.
type PendingCalendarErasure struct {
	AccountID string
	Live      bool
}

// PendingCalendarErasures lists the purged accounts whose calendar erase hasn't been confirmed.
func (d *DB) PendingCalendarErasures(ctx context.Context) ([]PendingCalendarErasure, error) {
	rows, err := d.query(ctx, `SELECT key, substr(key, ?) AS account,
		EXISTS(SELECT 1 FROM account_mail_sources WHERE account_id = substr(key, ?))
			OR EXISTS(SELECT 1 FROM mailboxes WHERE account_id = substr(key, ?))
		FROM core_store_meta WHERE key >= ? AND key < ? ORDER BY key`,
		len(calendarErasurePrefix)+1, len(calendarErasurePrefix)+1, len(calendarErasurePrefix)+1,
		calendarErasurePrefix, calendarErasurePrefix+"\xff")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingCalendarErasure
	for rows.Next() {
		var key string
		var p PendingCalendarErasure
		if err := rows.Scan(&key, &p.AccountID, &p.Live); err != nil {
			return nil, err
		}
		if strings.TrimPrefix(key, calendarErasurePrefix) == p.AccountID && p.AccountID != "" {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

// ForgetCalendarErasure drops an account's calendar-erase record (its calendar erase committed, or nothing is left
// to erase). One already gone is fine.
func (d *DB) ForgetCalendarErasure(ctx context.Context, accountID string) error {
	return d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM core_store_meta WHERE key = ?`, calendarErasurePrefix+accountID)
		return err
	})
}
