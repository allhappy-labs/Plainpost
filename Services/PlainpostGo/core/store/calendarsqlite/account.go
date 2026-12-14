package calendarsqlite

import (
	"context"
	"database/sql"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// No cross-file foreign keys (decision 6): when the core erases an account or a message in core-mail.sqlite, it
// cleans this file too.

// messageTables hold rows keyed by a message.
var messageTables = []string{"calendar_invitation_events", "calendar_invitation_jobs", "calendar_invitations", "calendar_mail_parts", "calendar_mail_discovery", "calendar_invitation_ingests"}

// removeAccount is EraseAccount (retired_secrets.go): it erases every calendar row of an account, in both groups (the
// account's sources and grants are mail's to revoke). SecretsRetired hears its connections. While a moved-aside file
// waits for its carry-over, the account is recorded as erased too, so a later carry-over doesn't copy its rows back.
func (d *DB) removeAccount(ctx context.Context, account identity.AccountID, deviceAccount string) error {
	if account.IsZero() {
		return calendar.ErrInvalid
	}
	var heir, node string
	var err error
	if d.opts.NodeIntentHeir != nil {
		heir, err = d.opts.NodeIntentHeir(ctx, account.String())
		if err != nil {
			return err
		}
		if heir != "" {
			node, err = d.nodeIntentScope(ctx, heir)
			if err != nil {
				return err
			}
		}
	}
	var moved []string
	var retired []calendar.ConnectionID
	err = d.update(ctx, func(tx *sql.Tx) error {
		if heir != "" && node != "" {
			var err error
			moved, err = moveNodeIntents(ctx, tx, account.String(), heir, node)
			if err != nil {
				return err
			}
		}
		if deviceAccount != "" {
			if err := recordRetiredSecrets(ctx, tx, account, deviceAccount); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM calendar_connections WHERE account_id=?`, account.String())
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			retired = append(retired, calendar.ConnectionID(id))
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		tables, err := accountTables(ctx, tx)
		if err != nil {
			return err
		}
		// Children before parents (the reverse of creation order), with foreign keys on.
		for i := len(tables) - 1; i >= 0; i-- {
			if _, err := tx.ExecContext(ctx, `DELETE FROM "`+tables[i]+`" WHERE account_id=?`, account.String()); err != nil {
				return err
			}
		}
		if err := d.recordFailedFileErasures(ctx, tx, account, deviceAccount); err != nil {
			return err
		}
		return d.recordErasures(ctx, tx, account, []string{""})
	})
	if err == nil {
		// The kept files given up on (failed_files.go); one it can't read keeps its record for the next open.
		_ = d.sweepFailedFiles(context.WithoutCancel(ctx))
		d.secretsRetired(account, retired...)
		if len(moved) > 0 && d.opts.NodeIntentsMoved != nil {
			d.opts.NodeIntentsMoved(heir, moved)
		}
	}
	return err
}

// accountTables are the file's tables with an account_id column, in creation order.
func accountTables(ctx context.Context, q querier) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT s.name FROM sqlite_schema s WHERE s.type='table' AND s.name NOT LIKE 'sqlite_%'
 AND EXISTS(SELECT 1 FROM pragma_table_info(s.name) p WHERE p.name='account_id') ORDER BY s.rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, strings.ReplaceAll(name, `"`, `""`))
	}
	return out, rows.Err()
}

// ForgetMessages erases what this file keeps about erased messages: their invitations, reconciliation jobs, links,
// calendar parts and discovery markers. While a moved-aside file waits for its carry-over, the messages are recorded
// as erased too, so a later carry-over copies no durable row of theirs back.
func (d *DB) ForgetMessages(ctx context.Context, account identity.AccountID, ids []string) error {
	if account.IsZero() {
		return calendar.ErrInvalid
	}
	if len(ids) == 0 {
		return nil
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		for _, batch := range chunks(ids, mailBatch) {
			args := append([]any{account.String()}, stringArgs(batch)...)
			for _, table := range messageTables {
				if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE account_id=? AND message_id IN (`+placeholders(len(batch))+`)`, args...); err != nil {
					return err
				}
			}
		}
		return d.recordErasures(ctx, tx, account, ids)
	})
}

// MessageRows counts, per table, the rows this file keeps of one account's message (every table ForgetMessages
// erases; tests and diagnostics: whatever the Mail port says of the message).
func (d *DB) MessageRows(ctx context.Context, account identity.AccountID, id string) (map[string]int, error) {
	out := map[string]int{}
	for _, table := range messageTables {
		var n int
		if err := d.db.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE account_id=? AND message_id=?`, account.String(), id).Scan(&n); err != nil {
			return nil, err
		}
		out[table] = n
	}
	return out, nil
}

// AccountRows counts, per table, the rows this file keeps of one account (every table EraseAccount erases; tests and
// diagnostics). A table with none is listed with 0.
func (d *DB) AccountRows(ctx context.Context, account identity.AccountID) (map[string]int, error) {
	tables, err := accountTables(ctx, d.db)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int, len(tables))
	for _, table := range tables {
		var n int
		if err := d.db.QueryRowContext(ctx, `SELECT count(*) FROM "`+table+`" WHERE account_id=?`, account.String()).Scan(&n); err != nil {
			return nil, err
		}
		out[table] = n
	}
	return out, nil
}

// recordErasures notes erased accounts (message "") or messages while a moved-aside file waits for its carry-over
// (carryover.go). Without one there is nothing to filter, and nothing is recorded: a carry-over of a file moved aside
// later copies only what that file still had.
func (d *DB) recordErasures(ctx context.Context, tx *sql.Tx, account identity.AccountID, messages []string) error {
	asides, err := AsideFiles(d.path)
	if err != nil {
		return err
	}
	if len(asides) == 0 {
		return nil
	}
	for _, message := range messages {
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+erasuresTable+`(account_id,message_id) VALUES(?,?) ON CONFLICT DO NOTHING`, account.String(), message); err != nil {
			return err
		}
	}
	return nil
}

// UnsettledSteps counts the steps in flight: operation steps (calendar write or delivery) and setups between their
// CAS to in_flight and a durable outcome. ResetStore's calendar half waits, bounded, for none (decision 6), and
// answers calendarBusy{steps} with this count past the bound.
//
// Each count reads a partial index of the rows in flight, never the journal.
func (d *DB) UnsettledSteps(ctx context.Context) (int, error) {
	var steps int
	err := d.db.QueryRowContext(ctx, unsettledStepsQuery).Scan(&steps)
	return steps, err
}

const unsettledStepsQuery = `SELECT
 (SELECT count(*) FROM calendar_operations INDEXED BY calendar_operations_calendar_in_flight WHERE calendar_state='in_flight')
 + (SELECT count(*) FROM calendar_operations INDEXED BY calendar_operations_delivery_in_flight WHERE delivery_state='in_flight')
 + (SELECT count(*) FROM calendar_setup INDEXED BY calendar_setup_in_flight WHERE state='in_flight')`
