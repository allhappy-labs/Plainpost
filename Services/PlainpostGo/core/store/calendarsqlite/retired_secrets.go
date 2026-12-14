package calendarsqlite

import (
	"context"
	"database/sql"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A deleted account's CalDAV passwords (P7-u3 review): EraseAccount takes the account's connection rows, the only
// record of which passwords the host keeps, so the same transaction records each retired CalDAV connection here under
// the device account ID its secret is filed under (the store account ID is a hash of it, and the account is gone from
// the registry). The engine deletes the secret in the background and forgets the row only once the host confirmed
// it; its pass retries what is left, so a crash, a refusing vault or a lost callback never orphans a password.
//
// The table has no account_id column on purpose: RemoveAccount (accountTables) must not erase it with the account.
// It is durable (carried over by a reset).

const retiredSecretsTable = "calendar_retired_secrets"

func init() {
	addOpsMigration(7, `
CREATE TABLE IF NOT EXISTS calendar_retired_secrets (
 device_account TEXT NOT NULL CHECK(length(CAST(device_account AS BLOB)) BETWEEN 1 AND 512),
 connection_id TEXT NOT NULL CHECK(length(CAST(connection_id AS BLOB)) BETWEEN 1 AND 512),
 PRIMARY KEY(device_account,connection_id)
) WITHOUT ROWID;
`, retiredSecretsTable)
}

// RetiredSecret is a deleted account's CalDAV connection whose password the host may still keep.
type RetiredSecret struct {
	DeviceAccount string
	Connection    calendar.ConnectionID
}

// EraseAccount is RemoveAccount for account deletion: in the same transaction it records the account's CalDAV
// connections as retired secrets under deviceAccount (the account's device ID), until ForgetRetiredSecret.
func (d *DB) EraseAccount(ctx context.Context, account identity.AccountID, deviceAccount string) error {
	if deviceAccount == "" {
		return calendar.ErrInvalid
	}
	return d.removeAccount(ctx, account, deviceAccount)
}

// recordRetiredSecrets is EraseAccount's part inside removeAccount's transaction (before the rows go).
func recordRetiredSecrets(ctx context.Context, tx *sql.Tx, account identity.AccountID, deviceAccount string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO calendar_retired_secrets(device_account,connection_id)
 SELECT ?, id FROM calendar_connections WHERE account_id=? AND provider_kind='caldav' ON CONFLICT DO NOTHING`, deviceAccount, account.String())
	return err
}

// RetiredSecrets lists the retired secrets the host hasn't confirmed deleted yet (at most limit).
func (d *DB) RetiredSecrets(ctx context.Context, limit int) ([]RetiredSecret, error) {
	return d.RetiredSecretsAfter(ctx, limit, RetiredSecret{})
}

// RetiredSecretsAfter lists them in (device account, connection) order after the cursor (the zero cursor: from the
// first), so a pass that can't delete the first ones still reaches the rest on the next pass.
func (d *DB) RetiredSecretsAfter(ctx context.Context, limit int, after RetiredSecret) ([]RetiredSecret, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT device_account,connection_id FROM calendar_retired_secrets
 WHERE (device_account,connection_id) > (?,?) ORDER BY device_account,connection_id LIMIT ?`, after.DeviceAccount, string(after.Connection), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RetiredSecret
	for rows.Next() {
		var s RetiredSecret
		var id string
		if err := rows.Scan(&s.DeviceAccount, &id); err != nil {
			return nil, err
		}
		s.Connection = calendar.ConnectionID(id)
		out = append(out, s)
	}
	return out, rows.Err()
}

// ForgetRetiredSecret drops a retired secret the host confirmed deleted (one already gone is fine).
func (d *DB) ForgetRetiredSecret(ctx context.Context, deviceAccount string, connection calendar.ConnectionID) error {
	return d.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM calendar_retired_secrets WHERE device_account=? AND connection_id=?`, deviceAccount, string(connection))
		return err
	})
}
