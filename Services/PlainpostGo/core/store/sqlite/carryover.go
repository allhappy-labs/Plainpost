package sqlite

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
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Since the store split (P4-f0) the core's file holds user content, not only caches: drafts, the outbox, queued
// changes, label definitions and assignments, the accounts' source settings. A writer that finds another schema
// version (decision 11) no longer wipes it outright. It moves the old file aside (core-mail.sqlite.reset-<ts>,
// with its -wal and -shm), creates the new schema, and copies the rows of the user-content tables below into it
// by their common column names, in one transaction: a generic carry-over, with no per-version code. Columns the
// new schema dropped are left behind, new columns take their defaults; a table the new schema no longer has is
// skipped. The aside file is deleted only once the copy committed. Caches (messages, memberships, search, sync
// state, the Node mirror) are not carried and resync as before.
//
// When the copy fails the aside file stays, the store opens empty, and CarryOverPending reports it: the apps show
// "Mail storage update didn't finish" (Swift sees the same aside file beside the core file). Every writer open
// with an aside file present tries the copy again (ON CONFLICT DO NOTHING, so a repeat after a crash adds nothing
// twice). Only a uniqueness conflict is skipped: a row the new schema refuses (a NOT NULL column without a default,
// a narrower CHECK) fails the copy and keeps the aside file, rather than being dropped (R4 go-core 4); and each
// table must end with at least as many rows as the old file had, or the copy fails too.

// Reset Mail Storage (ResetStore, Config.resetStore; R4-F4) holds the file aside instead, as
// core-mail.sqlite.held-<ts>: a held file is never carried at open. The host first finishes its own storage (the app
// DB's store split imports into the new file only while it is empty, and would delete what a carry-over put there),
// then asks for CarryOverHeld, which copies the same tables with the held row winning a key conflict: the held file
// is the core's last state, newer than anything the host imported since.
//
// Each waiting file is tried on its own, oldest first: a file that fails doesn't keep the newer ones out (STO-1). A
// failed copy is counted (core_store_meta "carry_over.attempts.<file>"; an open cancelled or past its deadline doesn't
// count), and at maxCarryOverAttempts the file is given up on, as calendarsqlite does: renamed
// core-mail.sqlite.failed-<ts> (with its sidecars), kept for support and never tried again, and CarryOverFailed
// reports it. The count lives in this file's core_store_meta, which isn't carried: a reset meanwhile starts it over.
//
// Durability (STO-3): the copy commits with synchronous=FULL and the directory is fsynced before the aside file is
// removed (and after), so a power loss can't keep the delete and lose the copy. A move fsyncs the directory too, and
// renames the -wal and -shm before the file itself, after a checkpoint emptied the WAL (STO-8).
//
// Orphans (STO-6): the copy runs with foreign keys off, before the messages its child rows name have resynced. A
// committed copy records when it ran ("carry_over.orphans_since"); the maintenance pass (and PurgeAccountMail) then
// deletes the carried rows whose message never came back, once every account synced after the copy (orphans.go).

// carryOverTables are the durable tables (tables.go: tableClasses), in copy order, parents first. A table is durable
// when it is declared so there; TestDurableTablesAreCarriedOver fails until this list and the classes agree.
var carryOverTables = []string{
	"account_mail_sources", "sync_preferences", "mailbox_sync_preferences",
	"mail_labels", "message_label_assignments", "message_label_exclusions", "message_seen_intents",
	// mail_confirmed_changes: a Sync Node change its provider or Node confirmed, held against Node reads that haven't
	// caught up (node_confirmed.go); without it a resync shows the message's old placement or flag again (R5).
	"mail_queued_changes", "mail_confirmed_changes", "auto_done_log",
	"drafts", "core_server_drafts", "direct_send_intents", "send_requests",
	"mail_intent_journal", "mail_intent_batch_operations", "node_send_intents", "node_bulk_jobs", "node_bulk_hidden",
	"mail_rule_message_actions", "mail_rule_run_items", "core_mail_rule_runs",
	"core_mutations",
	// The definitions (P6-u2), parents first.
	"core_mail_rules", "core_mail_rule_status", "core_inbox_splits", "core_sender_split_overrides",
	"core_reminder_returns", "core_reminder_return_messages", "core_inbox_notification_policies", "core_definitions_import",
	// The local job runner's jobs (P6-j): an Undo Send waiting to go out survives a schema bump.
	"core_jobs",
	// A Direct account's snoozes on this device (P6-d1g): what they hide stays hidden across a bump.
	"core_direct_snoozes", "core_direct_snoozed_messages",
	// The user-record sync (P6-u1).
	"core_user_record_outbox", "core_user_record_remote", "core_user_record_repull", "core_user_record_sync_state",
	"core_user_record_kinds", "core_user_record_inbox", "core_reminder_removed_mailboxes",
	// The carried-orphan record (schema 18, orphans.go): a later reset keeps what an earlier one hasn't resolved.
	"core_carried_messages", "core_carried_copies",
	// The undo stack (schema 19): an entry still open after a bump can still be undone.
	"undo_entries",
	// PerformAction's keys and spent tokens (schema 22): a key stays bound to the action whose journal rows it names.
	"action_requests", "action_tokens",
	// The local agent grants (schema 24): a person's approvals, and the sequence that keeps a signed request from
	// running twice.
	"agent_grants",
	// The approval queue (schema 26): a held change and a person's answer to it, and the repeated requests' keys.
	"action_approvals", "action_approval_keys",
	// Direct-local conversation objects and unsent object writes (schema 23, conversation-state design §5.1).
	"core_conversation_state", "core_conversation_object_outbox",
	// The account registry and its deletion intents (schema 27, accounts_registry.go): without them a bump would
	// forget every account, and a deletion a crash interrupted.
	"core_accounts", "core_account_deletions",
	// The activity log (schema 30, activity.go): a bump keeps who did what for its 400 days.
	"core_activity",
	// A Node account's bulk intents (schema 33, #46): a job that left keeps reading its outcomes after a bump.
	"mail_intent_bulk_jobs", "mail_intent_bulk_members",
	// Account purges (schema 34, ST-10): a purge pending across a bump resumes, and still reports what it removed.
	"core_account_purges", "core_account_purge_messages",
}

// asideSuffix names a moved-aside file: core-mail.sqlite.reset-<unix nanoseconds>.
const asideSuffix = ".reset-"

// heldSuffix names a file Reset Mail Storage held aside: core-mail.sqlite.held-<unix nanoseconds>.
const heldSuffix = ".held-"

// failedSuffix names an aside or held file given up on: core-mail.sqlite.failed-<unix nanoseconds>.
const failedSuffix = ".failed-"

// maxCarryOverAttempts: a copy that failed on three writer opens (or CarryOverHeld calls) won't succeed on a
// fourth. A transient cause (a full disk, an I/O error) gets two more chances; a file that isn't a database or whose
// rows the schema refuses costs three slow opens, not every open forever.
const maxCarryOverAttempts = 3

// carryOverMetaPrefix: core_store_meta keys of the carry-over's bookkeeping (core-only, never carried).
const (
	carryOverAttemptsKey = "carry_over.attempts." // + file name: "<attempts>\n<last error>"
	carryOverFailedKey   = "carry_over.failed."   // + kept file name: the last error
)

// carryOverFault, in tests, fails a carry-over of file before it copies anything.
var carryOverFault func(file string) error

// FailedFiles lists the files given up on (core-mail.sqlite.failed-<ts>), oldest first.
func FailedFiles(path string) ([]string, error) { return filesWithSuffix(path, failedSuffix) }

// AsideFiles lists the moved-aside files waiting for their carry-over in dataDir, oldest first.
func AsideFiles(path string) ([]string, error) { return filesWithSuffix(path, asideSuffix) }

// HeldFiles lists the files Reset Mail Storage held aside, waiting for CarryOverHeld, oldest first.
func HeldFiles(path string) ([]string, error) { return filesWithSuffix(path, heldSuffix) }

func filesWithSuffix(path, suffix string) ([]string, error) {
	matches, err := filepath.Glob(path + suffix + "*")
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

// holdsUserContent reports whether the open old file has a row in any carry-over table or a carried client value.
func holdsUserContent(ctx context.Context, db *sql.DB) (bool, error) {
	for _, table := range carryOverTables {
		var exists int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = ?`, table).Scan(&exists); err != nil {
			return false, err
		}
		if exists == 0 {
			continue
		}
		var any int
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM "`+table+`")`).Scan(&any); err != nil {
			return false, err
		}
		if any == 1 {
			return true, nil
		}
	}
	// A carried client value (calendar_erasures.go) is user content too.
	var meta int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'core_store_meta'`).Scan(&meta); err != nil || meta == 0 {
		return false, err
	}
	var carried int
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_store_meta WHERE key >= ? AND key < ?)`,
		carriedMetaPrefix, carriedMetaPrefix+"\xff").Scan(&carried); err != nil {
		return false, err
	}
	return carried == 1, nil
}

// moveAside renames path and its sidecars to path.reset-<now>; returns the aside path.
func moveAside(path string, now time.Time) (string, error) { return moveTo(path, asideSuffix, now) }

// holdAside renames path and its sidecars to path.held-<now>; returns the held path.
func holdAside(path string, now time.Time) (string, error) { return moveTo(path, heldSuffix, now) }

// moveTo renames path and its sidecars to path<suffix><now> (renameDatabaseFiles: a crash between the renames is
// finished or undone by the next writer open, so the file never parts from its WAL frames; STO-8).
func moveTo(path, suffix string, now time.Time) (string, error) {
	aside := fmt.Sprintf("%s%s%d", path, suffix, now.UnixNano())
	if err := renameDatabaseFiles(path, aside); err != nil {
		return "", fmt.Errorf("core store: move aside: %w", err)
	}
	return aside, nil
}

// moveMarkerSuffix names the marker of a move in progress beside the store: "<from>\n<to>" (base names).
const moveMarkerSuffix = ".move"

// renameDatabaseFiles renames from's -wal, -shm and then from itself to to's names, drops a stale -journal, and
// fsyncs the directory. The three renames aren't atomic together: a crash between them would leave committed WAL
// frames apart from their file (a moved file without its -wal, or a stale -wal at the live name that SQLite drops
// when it opens the new file; STO-8). So a marker naming the move is made durable first and removed after, and
// recoverMove, at the next writer open, finishes a move whose file was renamed and undoes one whose file wasn't.
// (No checkpoint is needed for this: Reset Mail Storage's move stays as fast as the renames, whatever the WAL holds.)
func renameDatabaseFiles(from, to string) error {
	if filepath.Dir(from) != filepath.Dir(to) {
		return fmt.Errorf("core store: move %s across directories", from)
	}
	dir := filepath.Dir(from)
	marker := filepath.Join(dir, store.FileName+moveMarkerSuffix)
	if err := writeDurably(marker, filepath.Base(from)+"\n"+filepath.Base(to)); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm", ""} {
		if err := os.Rename(from+suffix, to+suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	_ = os.Remove(from + "-journal")
	if err := syncDir(dir); err != nil {
		return err
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// writeDurably writes path (fsynced) and fsyncs its directory.
func writeDurably(path, content string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// recoverMove completes or undoes a move a crash interrupted (renameDatabaseFiles' marker in dataDir): when its file
// reached the new name, the sidecars still at the old name follow it; when it didn't, the sidecars already moved go
// back. A marker it can't read, or that names files outside the store's own, is left for support and logged.
func recoverMove(dataDir string) error {
	marker := filepath.Join(dataDir, store.FileName+moveMarkerSuffix)
	data, err := os.ReadFile(marker)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("core store: read move marker: %w", err)
	}
	names := strings.Split(string(data), "\n")
	if len(names) != 2 || !strings.HasPrefix(names[0], store.FileName) || !strings.HasPrefix(names[1], store.FileName) ||
		strings.ContainsAny(names[0]+names[1], `/\`) {
		log.Printf("core store: unreadable move marker %q left in place", data)
		return nil
	}
	from, to := filepath.Join(dataDir, names[0]), filepath.Join(dataDir, names[1])
	src, dst := from, to // the file reached to: finish the move
	if _, err := os.Stat(to); errors.Is(err, os.ErrNotExist) {
		src, dst = to, from // it didn't: undo it
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(src + suffix); err != nil {
			continue
		}
		if _, err := os.Stat(dst + suffix); err == nil {
			// Both names have one: the one at the file's own name belongs to it.
			_ = os.Remove(src + suffix)
			continue
		}
		if err := os.Rename(src+suffix, dst+suffix); err != nil {
			return fmt.Errorf("core store: recover move: %w", err)
		}
	}
	log.Printf("core store: recovered an interrupted move of %s to %s", names[0], names[1])
	if err := syncDir(dataDir); err != nil {
		return err
	}
	return os.Remove(marker)
}

// carryOverFiles copies each of files (aside files, or held files with heldWins) into d, oldest first, each on its
// own. A failure is counted and the walk goes on; at maxCarryOverAttempts the file is given up on. A cancelled open
// stops the walk without counting. It returns how many came over and the last failure's error.
func (d *DB) carryOverFiles(ctx context.Context, files []string, heldWins bool) (int, error) {
	carried := 0
	var last error
	for _, file := range files {
		err := copyFile(ctx, d.db, file, heldWins)
		if err == nil {
			carried++
			_, _ = d.db.ExecContext(ctx, `DELETE FROM core_store_meta WHERE key = ?`, carryOverAttemptsKey+filepath.Base(file))
			continue
		}
		last = err
		if isContextError(ctx, err) {
			break
		}
		if _, recordErr := d.recordCarryOverFailure(ctx, file, err); recordErr != nil {
			last = errors.Join(err, recordErr)
		}
	}
	return carried, last
}

// isContextError: err came from ctx ending (cancelled or past its deadline), not from the file.
func isContextError(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(err.Error(), "interrupted")
}

// recordCarryOverFailure counts a failed copy of file; at maxCarryOverAttempts it renames the file (with its
// sidecars) to path.failed-<ts>, records why, and reports that it gave up.
func (d *DB) recordCarryOverFailure(ctx context.Context, file string, cause error) (bool, error) {
	name := filepath.Base(file)
	var value string
	err := d.db.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, carryOverAttemptsKey+name).Scan(&value)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	attempts := 0
	_, _ = fmt.Sscan(strings.SplitN(value, "\n", 2)[0], &attempts)
	attempts++
	if attempts < maxCarryOverAttempts {
		_, err := d.db.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, carryOverAttemptsKey+name, fmt.Sprintf("%d\n%s", attempts, cause))
		return false, err
	}
	stamp := name[strings.LastIndex(name, "-")+1:]
	kept := d.path + failedSuffix + stamp
	if err := renameDatabaseFiles(file, kept); err != nil {
		return false, fmt.Errorf("core store: keep %s: %w", name, err)
	}
	log.Printf("core store: carry-over of %s given up after %d attempts, kept as %s: %v", name, attempts, filepath.Base(kept), cause)
	_, err = d.db.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, carryOverFailedKey+filepath.Base(kept), cause.Error())
	if err == nil {
		_, err = d.db.ExecContext(ctx, `DELETE FROM core_store_meta WHERE key = ?`, carryOverAttemptsKey+name)
	}
	return true, err
}

// loadCarryOverFailed finds the newest file given up on, and its recorded error (a generic one when this file's
// meta doesn't have it: given up on before a later reset).
func (d *DB) loadCarryOverFailed(ctx context.Context) error {
	failed, err := FailedFiles(d.path)
	if err != nil {
		return err
	}
	if len(failed) == 0 {
		d.carryOverFailedPath, d.carryOverFailedErr = "", nil
		return nil
	}
	kept := failed[len(failed)-1]
	var cause string
	err = d.db.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, carryOverFailedKey+filepath.Base(kept)).Scan(&cause)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if cause == "" {
		cause = "its last error wasn't recorded in this file"
	}
	d.carryOverFailedPath = kept
	d.carryOverFailedErr = fmt.Errorf("core store: carry-over of %s given up after %d attempts: %s", filepath.Base(kept), maxCarryOverAttempts, cause)
	return nil
}

// copyFile copies the carry-over tables' rows from aside into db by common column name, in one transaction with
// foreign keys off (the parents in the caches resync with the same IDs) committed with synchronous=FULL, then
// deletes the aside files. A row db already has (by a unique key) stays; with heldWins (a held file) the held row
// replaces it.
func copyFile(ctx context.Context, db *sql.DB, aside string, heldWins bool) error {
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
		return fmt.Errorf("core store: carry over: attach: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), `DETACH DATABASE old`) }()
	// synchronous=FULL: the copy is durable before the aside file goes (STO-3).
	if err := withFullSync(ctx, conn, func() error { return copyCarryOverTables(ctx, conn, heldWins) }); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `DETACH DATABASE old`); err != nil {
		return fmt.Errorf("core store: carry over: detach: %w", err)
	}
	// The new file's own directory entry (made by this open) is durable before its source goes.
	dir := filepath.Dir(aside)
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("core store: carry over: %w", err)
	}
	for _, suffix := range []string{"-wal", "-shm", ""} {
		if err := os.Remove(aside + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("core store: carry over: remove aside: %w", err)
		}
	}
	_ = os.Remove(aside + "-journal")
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("core store: carry over: %w", err)
	}
	return nil
}

func copyCarryOverTables(ctx context.Context, conn *sql.Conn, heldWins bool) (err error) {
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()
	for _, table := range carryOverTables {
		oldColumns, err := tableColumns(ctx, conn, "old", table)
		if err != nil {
			return err
		}
		newColumns, err := tableColumns(ctx, conn, "main", table)
		if err != nil {
			return err
		}
		if len(oldColumns) == 0 || len(newColumns) == 0 {
			continue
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
			continue
		}
		list := strings.Join(common, ", ")
		order := ""
		if table == "mail_intent_journal" {
			// Its insert trigger restamps an older updated_at: copy oldest first, so nothing is restamped.
			order = ` ORDER BY updated_at`
		}
		var want, before int64
		if err := conn.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM old."%s"`, table)).Scan(&want); err != nil {
			return fmt.Errorf("core store: carry over %s: %w", table, err)
		}
		if err := conn.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM main."%s"`, table)).Scan(&before); err != nil {
			return fmt.Errorf("core store: carry over %s: %w", table, err)
		}
		// WHERE true: SQLite needs a WHERE in an upsert's SELECT to parse ON CONFLICT. OR REPLACE (a held file's) deletes
		// the row in the way without firing delete triggers (recursive_triggers is off) and, with foreign keys off,
		// without cascading.
		query := fmt.Sprintf(`INSERT INTO main."%s" (%s) SELECT %s FROM old."%s" WHERE true%s ON CONFLICT DO NOTHING`, table, list, list, table, order)
		if heldWins {
			query = fmt.Sprintf(`INSERT OR REPLACE INTO main."%s" (%s) SELECT %s FROM old."%s"%s`, table, list, list, table, order)
		}
		result, err := conn.ExecContext(ctx, query)
		if err != nil {
			return fmt.Errorf("core store: carry over %s: %w", table, err)
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("core store: carry over %s: %w", table, err)
		}
		// Every old row is either copied or matches (by a unique key) a row the new file already has.
		if before+inserted < want {
			return fmt.Errorf("core store: carry over %s: %d of %d rows came over (%d were already there)", table, inserted, want, before)
		}
	}
	// The client values a carry-over keeps ("client.carried.", calendar_erasures.go): obligations, not caches.
	if columns, err := tableColumns(ctx, conn, "old", "core_store_meta"); err != nil {
		return err
	} else if len(columns) > 0 {
		if _, err := conn.ExecContext(ctx, `INSERT INTO main.core_store_meta (key, value) SELECT key, value FROM old.core_store_meta
			WHERE key >= ? AND key < ? ON CONFLICT(key) DO NOTHING`, carriedMetaPrefix, carriedMetaPrefix+"\xff"); err != nil {
			return fmt.Errorf("core store: carry over core_store_meta: %w", err)
		}
	}
	// The carried child rows wait for their messages to resync; the orphan sweep starts from here (orphans.go), with
	// each carried message's old copies, so it deletes only the rows of messages the server no longer has.
	if err := recordCarriedReferences(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("core store: carry over: commit: %w", err)
	}
	return nil
}

// tableColumns is a table's column names in schema, or none when it has no such table.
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
