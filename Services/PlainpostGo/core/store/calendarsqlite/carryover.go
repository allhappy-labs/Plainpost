package calendarsqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// A recreated calendar file (a reset, another epoch, a file the writer can't read) keeps its durable tables: the old
// file is moved aside (core-calendar.sqlite.reset-<ts> with its -wal and -shm), the new one created, and the durable
// tables' rows copied into it by their common column names in one transaction (phase 4's carry-over pattern). A
// durable table only a newer build knows is created from the old file's own statement first, so a downgrade and an
// upgrade lose nothing. The aside file is deleted once the copy committed; when the copy fails it stays, the store
// opens with empty tables, CarryOverPending reports it, and the next writer opens try again (ON CONFLICT DO NOTHING,
// so a repeat adds nothing twice). Each table must end with at least the old file's row count (less the erased rows
// below), or the copy fails.
//
// Bounded retries. A copy that fails maxCarryOverAttempts times (counted in calendar_carry_over_failures; an open
// cancelled or past its deadline doesn't count) gives up: the file is renamed core-calendar.sqlite.failed-<ts>, kept
// for good and never tried again, and CarryOverFailed reports it, so the host can say the calendar's journal was lost
// rather than retry an unreadable file at every open while the store runs on empty durable tables.
//
// Erasures. While a file waits aside, RemoveAccount and ForgetMessages record the account (message '') or messages
// they erased in calendar_carry_over_erasures; the copy skips every row of a recorded account (any table with an
// account_id) and of a recorded message (any table with a message_id too), so an erasure holds through a later
// carry-over. The record is durable (a second reset carries it into the next file) and cleared once no file waits.
// Several waiting files are copied newest first, and a failure stops the walk: a newer file's erasures are in main
// before an older file's rows are copied, and a newer row wins over an older copy of it. An erasure filters only the
// files older than the one it was recorded in: account IDs are derived from the mail account (and message IDs from
// it), so an account removed and added again has its old ID, and the rows it wrote after the erasure must come over.
// A file's own erasures are therefore copied after its rows. A file given up on takes its own erasures with it: an
// older file still waiting copies the rows those erased.
//
// Every unsettled step comes over. A step in flight can't still be running (its worker stopped before the file
// moved): it comes over the way an expired claim ends, a calendar write uncertain (read back before anything else),
// an SMTP submission uncertain (never sent again); a setup in flight is uncertain too. Leases are cleared, so the new
// file's first claim picks the work up.

const (
	asideSuffix  = ".reset-"
	failedSuffix = ".failed-"
	// maxCarryOverAttempts: a copy that fails on three writer opens (one fresh failure, and two more after a restart
	// or another open) won't succeed on a fourth. A transient cause (a full disk, an I/O error) gets two more chances;
	// a corrupt or foreign file costs three slow opens, not every open forever.
	maxCarryOverAttempts = 3
	erasuresTable        = "calendar_carry_over_erasures"
)

// carryOverFault, in tests, fails a carry-over of aside before it copies anything.
var carryOverFault func(aside string) error

// AsideFiles lists the moved-aside calendar files waiting for their carry-over, oldest first.
func AsideFiles(path string) ([]string, error) {
	matches, err := filepath.Glob(path + asideSuffix + "*")
	if err != nil {
		return nil, err
	}
	var asides []string
	for _, m := range matches {
		if strings.HasSuffix(m, "-wal") || strings.HasSuffix(m, "-shm") || strings.HasSuffix(m, "-journal") {
			continue
		}
		asides = append(asides, m)
	}
	sort.Strings(asides)
	return asides, nil
}

// CarryOverPending reports a moved-aside file whose durable rows didn't come over yet, and why this open's attempt
// failed (nil when none ran or it succeeded).
func (d *DB) CarryOverPending() (bool, error) {
	asides, err := AsideFiles(d.path)
	if err != nil {
		return true, err
	}
	return len(asides) > 0, d.carryOverErr
}

// CarryOverFailed reports the moved-aside file most recently given up on (kept as core-calendar.sqlite.failed-<ts>,
// never copied) and its copy's last error; "" and nil when none. Its durable rows (connections, setups, the
// operation journal) are not in this store: P7-e1 surfaces it as a diagnosable state.
func (d *DB) CarryOverFailed() (string, error) {
	return d.carryOverFailedPath, d.carryOverFailedErr
}

// runCarryOvers copies every waiting aside file, newest first, stopping at the first failure that isn't given up on
// (see above), and clears the erasure record once none waits.
func (d *DB) runCarryOvers(ctx context.Context) error {
	asides, err := AsideFiles(d.path)
	if err != nil {
		return err
	}
	for i := len(asides) - 1; i >= 0; i-- {
		aside := asides[i]
		name := filepath.Base(aside)
		kept := d.keptNameOf(name)
		err := carryOver(ctx, d.db, aside, kept)
		if err == nil {
			_, _ = d.db.ExecContext(ctx, `DELETE FROM calendar_carry_over_failures WHERE aside=?`, name)
			// Its erased accounts' secrets were retired in the copy's transaction (copyDurable), under either name: a
			// give-up whose rename was lost (power loss) left the file here and its records under the kept name.
			_, _ = d.db.ExecContext(ctx, `DELETE FROM `+failedErasuresTable+` WHERE kept IN (?,?)`, name, kept)
			continue
		}
		d.carryOverErr = err
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			break
		}
		gaveUp, recordErr := d.recordCarryOverFailure(ctx, aside, err)
		if recordErr != nil {
			d.carryOverErr = errors.Join(err, recordErr)
			break
		}
		if !gaveUp {
			break
		}
	}
	if remaining, err := AsideFiles(d.path); err == nil && len(remaining) == 0 {
		if _, err := d.db.ExecContext(ctx, `DELETE FROM `+erasuresTable); err != nil {
			return err
		}
	}
	return d.loadCarryOverFailed(ctx)
}

// recordCarryOverFailure counts a failed copy of aside; at maxCarryOverAttempts it renames the file to .failed-
// and reports that it gave up.
func (d *DB) recordCarryOverFailure(ctx context.Context, aside string, cause error) (bool, error) {
	name := filepath.Base(aside)
	var attempts int
	if err := d.db.QueryRowContext(ctx, `INSERT INTO calendar_carry_over_failures(aside,attempts,last_error,failed_at) VALUES(?,1,?,?)
 ON CONFLICT(aside) DO UPDATE SET attempts=attempts+1,last_error=excluded.last_error,failed_at=excluded.failed_at RETURNING attempts`,
		name, cause.Error(), d.now().UnixNano()).Scan(&attempts); err != nil {
		return false, err
	}
	if attempts < maxCarryOverAttempts {
		return false, nil
	}
	kept := d.path + failedSuffix + strings.TrimPrefix(name, filepath.Base(d.path)+asideSuffix)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Rename(aside+suffix, kept+suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("calendar store: keep aside: %w", err)
		}
	}
	_ = os.Remove(aside + "-journal")
	// The renames are durable before the records follow them (synchronous=NORMAL commits may outlive a lost rename).
	if err := syncDir(filepath.Dir(d.path)); err != nil {
		return false, fmt.Errorf("calendar store: keep aside: %w", err)
	}
	if _, err := d.db.ExecContext(ctx, `UPDATE calendar_carry_over_failures SET kept=? WHERE aside=?`, filepath.Base(kept), name); err != nil {
		return true, err
	}
	// Erasures recorded while it waited follow it (a crash before this: the sweep moves them, failed_files.go).
	if err := d.moveFailedFileErasures(ctx, name, filepath.Base(kept)); err != nil {
		return true, err
	}
	return true, nil
}

// loadCarryOverFailed reads the file most recently given up on.
func (d *DB) loadCarryOverFailed(ctx context.Context) error {
	var kept, lastError string
	err := d.db.QueryRowContext(ctx, `SELECT kept,last_error FROM calendar_carry_over_failures WHERE kept IS NOT NULL ORDER BY failed_at DESC, kept DESC LIMIT 1`).Scan(&kept, &lastError)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		d.carryOverFailedPath, d.carryOverFailedErr = "", nil
		return nil
	case err != nil:
		return err
	}
	d.carryOverFailedPath = filepath.Join(filepath.Dir(d.path), kept)
	d.carryOverFailedErr = fmt.Errorf("calendar store: carry-over of %s given up after %d attempts: %s", kept, maxCarryOverAttempts, lastError)
	return nil
}

// moveAside renames path and its sidecars to path.reset-<now>. The caller checkpointed the WAL where it could. The
// -wal and -shm go first, so a crash between the renames leaves the file at its live name with its committed content
// rather than a moved file without its WAL frames (STO-8); the directory is fsynced once all moved.
func moveAside(path string, now time.Time) (string, error) {
	aside := fmt.Sprintf("%s%s%d", path, asideSuffix, now.UnixNano())
	for _, suffix := range []string{"-wal", "-shm", ""} {
		if err := os.Rename(path+suffix, aside+suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("calendar store: move aside: %w", err)
		}
	}
	_ = os.Remove(path + "-journal")
	if err := syncDir(filepath.Dir(path)); err != nil {
		return "", fmt.Errorf("calendar store: move aside: %w", err)
	}
	return aside, nil
}

// syncDir fsyncs dir, so the renames in it survive power loss. A platform or file system that can't sync a directory
// (EINVAL, ENOTSUP, a Windows directory handle) is logged and ignored: there the rename is as durable as it gets.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, errors.ErrUnsupported) || errors.Is(err, os.ErrPermission) {
			log.Printf("calendar store: sync %s unsupported: %v", dir, err)
			return nil
		}
		return err
	}
	return nil
}

// carryOver copies aside into main; kept is the name aside takes if its carry-over is given up (its erasure records
// may be filed under either, see runCarryOvers).
func carryOver(ctx context.Context, db *sql.DB, aside, kept string) error {
	if carryOverFault != nil {
		if err := carryOverFault(aside); err != nil {
			return err
		}
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA foreign_keys = ON`) }()
	if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS old`, aside); err != nil {
		return fmt.Errorf("calendar store: carry over: attach: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), `DETACH DATABASE old`) }()
	// synchronous=FULL: the copy (and the secrets it retires) is durable before the aside file goes.
	if err := withFullSync(ctx, conn, func() error {
		return withConnTx(ctx, conn, func() error { return copyDurable(ctx, conn, filepath.Base(aside), kept) })
	}); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `DETACH DATABASE old`); err != nil {
		return fmt.Errorf("calendar store: carry over: detach: %w", err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(aside + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("calendar store: carry over: remove aside: %w", err)
		}
	}
	return nil
}

func copyDurable(ctx context.Context, conn *sql.Conn, aside, kept string) error {
	tables := append([]string(nil), opsTables...)
	// The old file's own durable list (a newer build's may name more).
	var oldList string
	if err := conn.QueryRowContext(ctx, `SELECT value FROM old.calendar_store_meta WHERE key='ops_tables'`).Scan(&oldList); err != nil &&
		!errors.Is(err, sql.ErrNoRows) && !strings.Contains(err.Error(), "no such table") {
		return fmt.Errorf("calendar store: carry over: %w", err)
	}
	var extra []string
	for _, t := range strings.Split(oldList, ",") {
		if t != "" && !isOpsTable(t) {
			tables = append(tables, t)
			extra = append(extra, t)
		}
	}
	for _, table := range extra {
		if err := createFromOld(ctx, conn, table); err != nil {
			return err
		}
	}
	for _, table := range tables {
		if table == erasuresTable {
			continue
		}
		if err := copyTable(ctx, conn, table); err != nil {
			return err
		}
	}
	// The old file's erasures last: they filter the older files copied after it, never its own rows. An erasure
	// deleted the erased rows from the file it was recorded in, so what that file still holds of the account (or
	// message) was written after it: the account added again under its derived ID.
	if err := copyTable(ctx, conn, erasuresTable); err != nil {
		return err
	}
	// Steps that were in flight: their worker stopped before the file moved (see above).
	for _, statement := range []string{
		`UPDATE main.calendar_operations SET calendar_state='uncertain',result_code='reconciliation_required' WHERE calendar_state='in_flight'`,
		`UPDATE main.calendar_operations SET delivery_state='uncertain',result_code='acceptance_unknown',sent_copy='unknown' WHERE delivery_state='in_flight'`,
		`UPDATE main.calendar_operations SET lease_owner=NULL,lease_until=NULL WHERE lease_owner IS NOT NULL OR lease_until IS NOT NULL`,
		`UPDATE main.calendar_setup SET state='uncertain' WHERE state='in_flight'`,
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("calendar store: carry over: %w", err)
		}
	}
	// The CalDAV connections of accounts erased (EraseAccount) while the file waited, which the copy skipped: their
	// passwords are retired here, in the copy's transaction, whether or not the sweep reached the file (failed_files.go).
	if oldColumns, err := tableColumns(ctx, conn, "old", "calendar_connections"); err != nil {
		return err
	} else if contains(oldColumns, "account_id") && contains(oldColumns, "provider_kind") {
		if _, err := conn.ExecContext(ctx, `INSERT INTO main.calendar_retired_secrets(device_account,connection_id)
 SELECT f.device_account, o.id FROM old.calendar_connections o JOIN main.`+failedErasuresTable+` f ON f.erased_account=o.account_id
 WHERE f.kept IN (?,?) AND f.device_account<>'' AND o.provider_kind='caldav' ON CONFLICT DO NOTHING`, aside, kept); err != nil {
			return fmt.Errorf("calendar store: carry over: retire secrets: %w", err)
		}
	}
	if len(extra) > 0 {
		if _, err := conn.ExecContext(ctx, `INSERT INTO main.calendar_store_meta(key,value) VALUES('ops_tables',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, opsTableList(extra)); err != nil {
			return err
		}
	}
	return nil
}

// createFromOld creates a durable table (and its indexes and triggers) only the old file's build knew.
func createFromOld(ctx context.Context, conn *sql.Conn, table string) error {
	rows, err := conn.QueryContext(ctx, `SELECT sql FROM old.sqlite_schema WHERE tbl_name=? AND sql IS NOT NULL ORDER BY type='table' DESC`, table)
	if err != nil {
		return err
	}
	var statements []string
	for rows.Next() {
		var statement string
		if err := rows.Scan(&statement); err != nil {
			rows.Close()
			return err
		}
		statements = append(statements, statement)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, statement := range statements {
		if _, err := conn.ExecContext(ctx, statement); err != nil && !strings.Contains(err.Error(), "already exists") {
			return fmt.Errorf("calendar store: carry over %s: %w", table, err)
		}
	}
	return nil
}

func copyTable(ctx context.Context, conn *sql.Conn, table string) error {
	oldColumns, err := tableColumns(ctx, conn, "old", table)
	if err != nil {
		return err
	}
	newColumns, err := tableColumns(ctx, conn, "main", table)
	if err != nil {
		return err
	}
	if len(oldColumns) == 0 || len(newColumns) == 0 {
		return nil
	}
	have := map[string]bool{}
	for _, c := range newColumns {
		have[c] = true
	}
	var common []string
	for _, c := range oldColumns {
		if have[c] {
			common = append(common, `"`+strings.ReplaceAll(c, `"`, `""`)+`"`)
		}
	}
	if len(common) == 0 {
		return nil
	}
	list := strings.Join(common, ", ")
	selected := "o." + strings.Join(common, ", o.")
	// Rows of an erased account or message stay behind.
	filter := "true"
	if table != erasuresTable && have["account_id"] && contains(oldColumns, "account_id") {
		message := ""
		if have["message_id"] && contains(oldColumns, "message_id") {
			message = " OR e.message_id=o.message_id"
		}
		filter = `NOT EXISTS (SELECT 1 FROM main.` + erasuresTable + ` e WHERE e.account_id=o.account_id AND (e.message_id=''` + message + `))`
	}
	var want, before int64
	if err := conn.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM old."%s" AS o WHERE %s`, table, filter)).Scan(&want); err != nil {
		return fmt.Errorf("calendar store: carry over %s: %w", table, err)
	}
	if err := conn.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM main."%s"`, table)).Scan(&before); err != nil {
		return fmt.Errorf("calendar store: carry over %s: %w", table, err)
	}
	result, err := conn.ExecContext(ctx, fmt.Sprintf(`INSERT INTO main."%s" (%s) SELECT %s FROM old."%s" AS o WHERE %s ON CONFLICT DO NOTHING`, table, list, selected, table, filter))
	if err != nil {
		return fmt.Errorf("calendar store: carry over %s: %w", table, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if before+inserted < want {
		return fmt.Errorf("calendar store: carry over %s: %d of %d rows came over (%d were already there)", table, inserted, want, before)
	}
	return nil
}

func tableColumns(ctx context.Context, conn *sql.Conn, schema, table string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM pragma_table_info(?, ?)`, table, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		columns = append(columns, name)
	}
	return columns, rows.Err()
}

func contains(list []string, value string) bool {
	for _, v := range list {
		if v == value {
			return true
		}
	}
	return false
}
