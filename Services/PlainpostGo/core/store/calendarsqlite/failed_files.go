package calendarsqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Account erasure reaches the files given up on and the files still waiting aside (R7). A kept
// core-calendar.sqlite.failed-<ts>, or a core-calendar.sqlite.reset-<ts> waiting for its carry-over, holds durable rows
// that aren't in main: a deleted account's connections, journal and setups would live on in it, and the CalDAV
// passwords of its connections would stay in the host's vault with no row naming them (calendar_retired_secrets is
// filled from main's rows only). So EraseAccount records, in their own transaction, one row per such
// file here. After the commit, and at every writer open, the sweep takes each recorded file in three steps, each one
// on a single file and safe to repeat (a multi-file transaction is atomic per file only in WAL mode):
//
//  1. the account's CalDAV connections in the file are filed into main's calendar_retired_secrets under the device account
//     EraseAccount was given (a record an older build left with none: rows only), committed with synchronous=FULL, so the rows naming
//     those passwords never go before the record of them is durable;
//  2. every row of the account is deleted from the file's tables with an account_id, in a transaction on that file;
//  3. the record goes.
//
// The file is opened on its own connection with a short busy timeout, never attached to main: a file another process
// holds locked, or one the sweep can't read, costs the writer at most keptBusyTimeout and keeps its record.
// FailedFileErasures reports what is left, so the host can say a deleted account's calendar data (and maybe passwords)
// remains in such a file, and the sweep tries again at the next open. A waiting file whose carry-over gives up takes
// its records to its kept name; one whose carry-over succeeds retires the recorded accounts' CalDAV connections in
// the copy's own transaction (carryOver), so a sweep that never reached it loses nothing.
//
// The table names its account erased_account, not account_id, on purpose: EraseAccount (accountTables) must not
// erase the record with the account. It is durable (a reset carries it over).

const failedErasuresTable = "calendar_failed_file_erasures"

func init() {
	addOpsMigration(8, `
CREATE TABLE IF NOT EXISTS calendar_failed_file_erasures (
 kept TEXT NOT NULL CHECK(length(CAST(kept AS BLOB)) BETWEEN 1 AND 512),
 erased_account TEXT NOT NULL CHECK(length(CAST(erased_account AS BLOB)) BETWEEN 1 AND 512),
 device_account TEXT NOT NULL CHECK(length(CAST(device_account AS BLOB)) <= 512),
 PRIMARY KEY(kept,erased_account)
) WITHOUT ROWID;
`, failedErasuresTable)
}

// FailedFiles lists the moved-aside calendar files given up on (core-calendar.sqlite.failed-<ts>), oldest first.
func FailedFiles(path string) ([]string, error) {
	matches, err := filepath.Glob(path + failedSuffix + "*")
	if err != nil {
		return nil, err
	}
	var kept []string
	for _, m := range matches {
		if strings.HasSuffix(m, "-wal") || strings.HasSuffix(m, "-shm") || strings.HasSuffix(m, "-journal") {
			continue
		}
		kept = append(kept, m)
	}
	sort.Strings(kept)
	return kept, nil
}

// erasureFiles are the files an erased account must be erased from besides main: the kept files and the files
// waiting aside.
func erasureFiles(path string) ([]string, error) {
	kept, err := FailedFiles(path)
	if err != nil {
		return nil, err
	}
	asides, err := AsideFiles(path)
	if err != nil {
		return nil, err
	}
	return append(kept, asides...), nil
}

// keptBusyTimeout bounds how long the sweep waits for another connection's lock on a kept or waiting file.
var keptBusyTimeout = 250 * time.Millisecond

// sweepFault, in tests, fails the sweep of file at step ("read" or "delete").
var sweepFault func(file, step string) error

// recordFailedFileErasures is removeAccount's part inside its transaction: the account is to be erased from every
// kept or waiting file too (under deviceAccount, which its secrets are retired under).
func (d *DB) recordFailedFileErasures(ctx context.Context, tx *sql.Tx, account identity.AccountID, deviceAccount string) error {
	files, err := erasureFiles(d.path)
	if err != nil {
		return err
	}
	for _, file := range files {
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+failedErasuresTable+`(kept,erased_account,device_account) VALUES(?,?,?)
 ON CONFLICT(kept,erased_account) DO UPDATE SET device_account=CASE WHEN excluded.device_account<>'' THEN excluded.device_account ELSE device_account END`,
			filepath.Base(file), account.String(), deviceAccount); err != nil {
			return err
		}
	}
	return nil
}

// moveFailedFileErasures moves the records of a waiting file to its kept name (its carry-over gave up).
func (d *DB) moveFailedFileErasures(ctx context.Context, from, to string) error {
	return d.update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+failedErasuresTable+`(kept,erased_account,device_account)
 SELECT ?,erased_account,device_account FROM `+failedErasuresTable+` WHERE kept=? ORDER BY erased_account
 ON CONFLICT(kept,erased_account) DO UPDATE SET device_account=CASE WHEN excluded.device_account<>'' THEN excluded.device_account ELSE device_account END`, to, from); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM `+failedErasuresTable+` WHERE kept=?`, from)
		return err
	})
}

// FailedFileErasures counts the deleted accounts whose rows (and retired secrets) a kept or waiting file still holds
// because the sweep couldn't erase them yet.
func (d *DB) FailedFileErasures(ctx context.Context) (int, error) {
	var n int
	err := d.db.QueryRowContext(ctx, `SELECT count(DISTINCT erased_account) FROM `+failedErasuresTable).Scan(&n)
	return n, err
}

type failedErasure struct{ account, deviceAccount string }

// sweepFailedFiles runs the recorded erasures of kept and waiting files (see above). A file it can't take keeps its
// records and the error is returned (the caller's erase already committed: the sweep never fails it).
func (d *DB) sweepFailedFiles(ctx context.Context) error {
	if d.role != store.Writer {
		return nil
	}
	rows, err := d.db.QueryContext(ctx, `SELECT kept,erased_account,device_account FROM `+failedErasuresTable+` ORDER BY kept,erased_account`)
	if err != nil {
		return err
	}
	byFile := map[string][]failedErasure{}
	var files []string
	for rows.Next() {
		var kept string
		var e failedErasure
		if err := rows.Scan(&kept, &e.account, &e.deviceAccount); err != nil {
			rows.Close()
			return err
		}
		if _, ok := byFile[kept]; !ok {
			files = append(files, kept)
		}
		byFile[kept] = append(byFile[kept], e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, kept := range files {
		if err := d.eraseInFailedFile(ctx, kept, byFile[kept]); err != nil {
			errs = append(errs, fmt.Errorf("calendar store: erase in %s: %w", kept, err))
		}
	}
	return errors.Join(errs...)
}

// keptNameOf is the name a waiting file takes when its carry-over gives up ("" for any other name).
func (d *DB) keptNameOf(name string) string {
	prefix := filepath.Base(d.path) + asideSuffix
	if !strings.HasPrefix(name, prefix) {
		return ""
	}
	return filepath.Base(d.path) + failedSuffix + strings.TrimPrefix(name, prefix)
}

// asideNameOf is the waiting file a kept name came from ("" for any other name).
func (d *DB) asideNameOf(name string) string {
	prefix := filepath.Base(d.path) + failedSuffix
	if !strings.HasPrefix(name, prefix) {
		return ""
	}
	return filepath.Base(d.path) + asideSuffix + strings.TrimPrefix(name, prefix)
}

func (d *DB) eraseInFailedFile(ctx context.Context, name string, erasures []failedErasure) error {
	base := filepath.Base(d.path)
	if name != filepath.Base(name) || (!strings.HasPrefix(name, base+failedSuffix) && !strings.HasPrefix(name, base+asideSuffix)) {
		return errors.New("not a kept calendar file")
	}
	path := filepath.Join(filepath.Dir(d.path), name)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		// A waiting file given up on whose records didn't move yet (a crash after the rename) takes them along.
		if kept := d.keptNameOf(name); kept != "" {
			if _, err := os.Stat(filepath.Join(filepath.Dir(d.path), kept)); err == nil {
				if err := d.moveFailedFileErasures(ctx, name, kept); err != nil {
					return err
				}
				return d.eraseInFailedFile(ctx, kept, erasures)
			}
		}
		// A give-up whose rename was lost (power loss after its records moved): the file still waits under its aside
		// name, so its records go back there (a later carry-over retires them, or the file is swept as it waits).
		if aside := d.asideNameOf(name); aside != "" {
			if _, err := os.Stat(filepath.Join(filepath.Dir(d.path), aside)); err == nil {
				if err := d.moveFailedFileErasures(ctx, name, aside); err != nil {
					return err
				}
				return d.eraseInFailedFile(ctx, aside, erasures)
			}
		}
		// Removed (carried over, support, a wipe): nothing of the account is left in it.
		_, err := d.db.ExecContext(ctx, `DELETE FROM `+failedErasuresTable+` WHERE kept=?`, name)
		return err
	} else if err != nil {
		return err
	}
	kdb, err := openKeptFile(path)
	if err != nil {
		return err
	}
	defer kdb.Close()
	tables, err := accountTables(ctx, kdb)
	if err != nil {
		return err
	}
	hasConnections := false
	for _, t := range tables {
		hasConnections = hasConnections || t == "calendar_connections"
	}
	// 1. Secrets first, durably, in main: the rows naming them go next.
	if sweepFault != nil {
		if err := sweepFault(name, "read"); err != nil {
			return err
		}
	}
	var secrets []RetiredSecret
	for _, e := range erasures {
		if e.deviceAccount == "" || !hasConnections {
			continue
		}
		ids, err := caldavConnections(ctx, kdb, e.account)
		if err != nil {
			return err
		}
		for _, id := range ids {
			secrets = append(secrets, RetiredSecret{DeviceAccount: e.deviceAccount, Connection: calendar.ConnectionID(id)})
		}
	}
	if len(secrets) > 0 {
		if err := d.durableUpdate(ctx, func(conn *sql.Conn) error {
			for _, s := range secrets {
				if _, err := conn.ExecContext(ctx, `INSERT INTO calendar_retired_secrets(device_account,connection_id) VALUES(?,?) ON CONFLICT DO NOTHING`,
					s.DeviceAccount, string(s.Connection)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	// 2. The account's rows, in a transaction on the file alone.
	if sweepFault != nil {
		if err := sweepFault(name, "delete"); err != nil {
			return err
		}
	}
	if err := withTx(ctx, kdb, func(tx *sql.Tx) error {
		for _, e := range erasures {
			for i := len(tables) - 1; i >= 0; i-- {
				if _, err := tx.ExecContext(ctx, `DELETE FROM "`+tables[i]+`" WHERE account_id=?`, e.account); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	// 3. The records.
	return d.update(ctx, func(tx *sql.Tx) error {
		for _, e := range erasures {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+failedErasuresTable+` WHERE kept=? AND erased_account=?`, name, e.account); err != nil {
				return err
			}
		}
		return nil
	})
}

// openKeptFile opens a kept or waiting file on its own: one connection, read-write but never created, a short busy
// timeout, foreign keys off (children go before parents anyway) and synchronous=FULL.
func openKeptFile(path string) (*sql.DB, error) {
	params := url.Values{}
	params.Set("mode", "rw")
	params.Set("_busy_timeout", fmt.Sprint(keptBusyTimeout.Milliseconds()))
	params.Set("_synchronous", "FULL")
	params.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite3", "file:"+(&url.URL{Path: path}).EscapedPath()+"?"+params.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// caldavConnections are an account's CalDAV connections in q's calendar_connections.
func caldavConnections(ctx context.Context, q querier, account string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT id FROM calendar_connections WHERE account_id=? AND provider_kind='caldav' ORDER BY id`, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// durableUpdate runs fn in an IMMEDIATE transaction on main committed with synchronous=FULL (the writer runs NORMAL:
// a commit it may lose on power loss is fine for everything but what must be durable before another file changes).
func (d *DB) durableUpdate(ctx context.Context, fn func(*sql.Conn) error) error {
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return withFullSync(ctx, conn, func() error { return withConnTx(ctx, conn, func() error { return fn(conn) }) })
}

// withFullSync runs fn with conn's main at synchronous=FULL and puts the writer's NORMAL back.
func withFullSync(ctx context.Context, conn *sql.Conn, fn func() error) error {
	if _, err := conn.ExecContext(ctx, `PRAGMA main.synchronous = FULL`); err != nil {
		return err
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA main.synchronous = NORMAL`) }()
	return fn()
}
