// Package calendarsqlite is the device calendar's store: core-calendar.sqlite (store.CalendarFileName), beside
// core-mail.sqlite in the core's data directory (phase 7 plan, decisions 6 and 7). It is a port of the Sync Node's
// Postgres calendar adapter behind the same core/calendar interfaces (Store, SetupStore, InvitationStore, …), so the
// calendar engine's Worker, Coordinator and services run on it unchanged: single-user (no tenant columns), but with
// the same generation fences, operation journal and lease columns. core/calendar/storetest runs one conformance
// suite against both adapters.
//
// It is, with core/store/sqlite, one of the two core packages allowed database/sql and the SQLite driver
// (internal/boundary). The rules both adapters apply are core/calendar/storerules.
//
// Mail lives in the other file, and there are no cross-file foreign keys: what the calendar needs to know about a
// message (is it present, its provider coordinates, its thread, its addresses) comes through the Mail port, and
// RemoveAccount and ForgetMessages clean this file when the core erases an account or a message.
//
// Tests run with the archive's tags: go test -tags "libsqlite3 sqlite_omit_load_extension" ./core/store/calendarsqlite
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
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3" // registers "sqlite3"; build tags: libsqlite3 sqlite_omit_load_extension

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// BusyTimeout is how long a connection waits for another connection's lock before SQLITE_BUSY.
const BusyTimeout = 5 * time.Second

// CloseTimeout bounds how long Close waits for the connections database/sql closes on its own goroutines.
var CloseTimeout = 5 * time.Second

// ErrWriterLocked: another writer holds this data directory's calendar store.
var ErrWriterLocked = errors.New("calendar store: another writer has this store open")

// EpochMismatchError is a reader's open of a calendar file that belongs to another mail file (the writer hasn't
// followed a reset yet). The reader retries once the writer has; it never mixes one epoch's mail with another's
// calendar.
type EpochMismatchError struct {
	Path        string
	Found, Want string
}

func (e *EpochMismatchError) Error() string {
	return fmt.Sprintf("calendar store %s: epoch %q, want %q; the writer resets it", e.Path, e.Found, e.Want)
}

// MailMessage is what the calendar knows about one present message of the mail file.
type MailMessage struct {
	// Ref is the message's provider coordinates in an active mailbox (the first, by logical and provider mailbox).
	Ref        provider.ProviderMessageRef
	ThreadID   string
	From       []string
	Recipients []string // To, Cc and Bcc
}

// Mail is the calendar store's view of core-mail.sqlite (P7-e1 implements it over the mail store; message IDs are
// the core's stable message keys). It must not call back into this store.
type Mail interface {
	// Messages answers the ids that are present for account: imported, in an active mailbox and not erased. An
	// absent id is left out. ids holds at most 500.
	Messages(ctx context.Context, account identity.AccountID, ids []string) (map[string]MailMessage, error)
	// VerifiedAliases are the account's verified sending identities.
	VerifiedAliases(ctx context.Context, account identity.AccountID) ([]string, error)
}

// Options configure an open.
type Options struct {
	// Epoch is the mail file's epoch (core_store_meta): the calendar file belongs to it. Required.
	Epoch string
	// NodeScope resolves a current Node-backed account to its Node ID. Empty means no Node.
	NodeScope func(context.Context, string) (string, error)
	// NodeIntentHeir chooses a same-Node account before account erasure; moved intents are announced after commit.
	NodeIntentHeir   func(context.Context, string) (string, error)
	NodeIntentsMoved func(account string, operations []string)
	// Mail answers message questions (required for the invitation reads and writes; they fail without it).
	Mail Mail
	// Now is the clock (time.Now when nil).
	Now func() time.Time
	// SecretsRetired, when set, hears (after commit) the connections whose credentials nothing may use again: a
	// disconnect, a failed creation and the attempts it superseded, a removed account. The host deletes their
	// calendar-scope secrets (the Node's store deletes node_secrets in the same transaction; the device's secrets
	// are in the host's SecretStore).
	SecretsRetired func(account identity.AccountID, connections []calendar.ConnectionID)
}

// DB is an open calendar store.
type DB struct {
	db    *sql.DB
	path  string
	role  store.Role
	epoch string
	opts  Options
	// reset: this writer open started the calendar over (the cache tables, or the whole file with the durable
	// tables carried over). The engine resyncs and the host hears calendarChanged.
	reset        bool
	carryOverErr error
	// carryOverFailedPath/Err: the aside file most recently given up on (CarryOverFailed).
	carryOverFailedPath string
	carryOverFailedErr  error
	unlock              func()
	closeOnce           sync.Once
	closeErr            error
	// published: what the read-time publications last wrote (published.go).
	published publishedMemo
	// versionConn: a reader's connection for its data_version (ReadVersion), closed before the pool.
	versionMu     sync.Mutex
	versionConn   *sql.Conn
	versionClosed bool
	// unsettled: UnsettledInvitationMessages's last answer and its key (account, identity, version, ids).
	unsettledMu   sync.Mutex
	unsettledKey  string
	unsettledMemo map[string]bool
}

// Role is how the store was opened.
func (d *DB) Role() store.Role { return d.role }

// WasReset reports that this writer's open dropped the cache or recreated the file (always false for a reader).
func (d *DB) WasReset() bool { return d.reset }

// Epoch is the mail file's epoch this calendar file belongs to.
func (d *DB) Epoch() string { return d.epoch }

// Path is the database file.
func (d *DB) Path() string { return d.path }

func (d *DB) now() time.Time {
	if d.opts.Now != nil {
		return d.opts.Now()
	}
	return time.Now()
}

// Open opens dataDir/core-calendar.sqlite for the mail file of opts.Epoch.
//
// A writer takes the calendar's single-writer lock, then creates or brings up to date the file:
//   - a missing or empty file gets both groups;
//   - a file of another epoch (the mail file was reset without the calendar following, say a crash in between),
//     or one it can't read, is recreated: moved aside, made new, its durable tables carried over (carryover.go);
//   - an older durable version migrates additively in place;
//   - another cache version drops and recreates only the cache tables.
//
// The last two keep the file. WasReset reports a dropped cache or a recreated file.
//
// A reader opens an existing file read-only. A missing file, a file without a schema or with another cache version
// (or an older durable one) is a *store.SchemaMismatchError; a file of another epoch an *EpochMismatchError. The
// host retries once the writer has opened it.
func Open(ctx context.Context, dataDir string, role store.Role, opts Options) (*DB, error) {
	if dataDir == "" {
		return nil, errors.New("calendar store: empty data directory")
	}
	if opts.Epoch == "" {
		return nil, errors.New("calendar store: no mail epoch")
	}
	path := filepath.Join(dataDir, store.CalendarFileName)
	switch role {
	case store.Writer:
		return openWriter(ctx, dataDir, path, opts, false)
	case store.Reader:
		d, err := openReader(ctx, path, opts)
		if err == nil {
			// CarryOverFailed on a reader too (the writer's record; a failed read only hides it).
			_ = d.loadCarryOverFailed(ctx)
		}
		return d, err
	default:
		return nil, fmt.Errorf("calendar store: unknown role %v", role)
	}
}

// OpenWriterReset is ResetStore's calendar half (decision 6), after the mail file was recreated under opts.Epoch:
// the calendar file is moved aside, made new, and its durable tables carried over (every unsettled step kept; a
// step in flight comes over uncertain, its worker having stopped). The caller has closed its writer first.
func OpenWriterReset(ctx context.Context, dataDir string, opts Options) (*DB, error) {
	if dataDir == "" || opts.Epoch == "" {
		return nil, errors.New("calendar store: empty data directory or epoch")
	}
	return openWriter(ctx, dataDir, filepath.Join(dataDir, store.CalendarFileName), opts, true)
}

func openWriter(ctx context.Context, dataDir, path string, opts Options, forceReset bool) (*DB, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("calendar store: %w", err)
	}
	unlock, err := lockWriter(path)
	if err != nil {
		return nil, err
	}
	d, err := openWriterFile(ctx, path, opts, forceReset)
	if err != nil {
		unlock()
		return nil, err
	}
	d.unlock = unlock
	// Durable tables of a file moved aside, by this open or an earlier one whose copy failed.
	if err := d.runCarryOvers(ctx); err != nil {
		_ = d.Close()
		return nil, err
	}
	// Erasures a kept file couldn't take yet (failed_files.go): FailedFileErasures reports what is left.
	_ = d.sweepFailedFiles(ctx)
	return d, nil
}

// openWriterFile opens the writer on a file of opts.Epoch with this build's groups.
func openWriterFile(ctx context.Context, path string, opts Options, forceReset bool) (*DB, error) {
	_, statErr := os.Stat(path)
	missing := errors.Is(statErr, os.ErrNotExist)
	if forceReset && !missing {
		// Its writer closed, but another process's reader may keep its WAL: checkpoint it before it moves (STO-8).
		checkpointFile(ctx, path)
		if _, err := moveAside(path, time.Now()); err != nil {
			return nil, err
		}
		return createWriterFile(ctx, path, opts, true)
	}
	db, err := openSQL(path, store.Writer)
	if err != nil {
		return nil, err
	}
	d := &DB{db: db, path: path, role: store.Writer, epoch: opts.Epoch, opts: opts}
	m, objects, err := readMeta(ctx, db)
	switch {
	case err != nil && !(isNotADatabase(err) || isCorrupt(err)):
		// Another connection's lock, an open cancelled or past its deadline, or a failure that says nothing about the
		// file (can't open, I/O, permission, no memory, a full disk): the file may be fine; the caller retries. Only a
		// file this open read and found foreign, not a database, or damaged is moved aside (STO-2).
		_ = closeSQL(db, CloseTimeout)
		return nil, err
	case err == nil && objects == 0:
		// A new or empty file. A first open isn't a reset; an empty file where one was is the same as new here:
		// there was nothing to keep.
		if err := createSchema(ctx, db, opts.Epoch); err != nil {
			_ = closeSQL(db, CloseTimeout)
			return nil, err
		}
		return d, nil
	case err == nil && m.epoch == opts.Epoch && m.opsVersion > 0:
		if err := d.bringUpToDate(ctx, m); err != nil {
			_ = closeSQL(db, CloseTimeout)
			return nil, err
		}
		return d, nil
	}
	// Another epoch, no meta, or a file that isn't a database or is damaged: recreate it, carrying the durable tables
	// over. A readable file's WAL goes into it first (STO-8).
	if err == nil {
		checkpointTruncate(ctx, db)
	}
	if err := closeSQL(db, CloseTimeout); errors.Is(err, errConnectionsOpen) {
		return nil, err
	}
	if _, err := moveAside(path, time.Now()); err != nil {
		return nil, err
	}
	return createWriterFile(ctx, path, opts, true)
}

func createWriterFile(ctx context.Context, path string, opts Options, reset bool) (*DB, error) {
	db, err := openSQL(path, store.Writer)
	if err != nil {
		return nil, err
	}
	if err := createSchema(ctx, db, opts.Epoch); err != nil {
		_ = closeSQL(db, CloseTimeout)
		return nil, err
	}
	return &DB{db: db, path: path, role: store.Writer, epoch: opts.Epoch, opts: opts, reset: reset}, nil
}

// bringUpToDate migrates the durable group additively and, on another cache version, starts the cache over.
func (d *DB) bringUpToDate(ctx context.Context, m meta) error {
	if m.opsVersion < CalendarOpsSchemaVersion {
		if err := withTx(ctx, d.db, func(tx *sql.Tx) error {
			for _, v := range opsVersions() {
				if v <= m.opsVersion {
					continue
				}
				if _, err := tx.ExecContext(ctx, opsMigrations[v]); err != nil {
					return fmt.Errorf("calendar store: durable version %d: %w", v, err)
				}
			}
			return writeMeta(ctx, tx, map[string]string{"ops_version": strconv.Itoa(CalendarOpsSchemaVersion), "ops_tables": opsTableList(m.opsTables)})
		}); err != nil {
			return err
		}
	}
	if m.cacheVersion != CalendarCacheSchemaVersion {
		if err := d.dropCache(ctx, m.opsTables); err != nil {
			return err
		}
		d.reset = true
	}
	return nil
}

// dropCache drops every table that isn't durable (this build's, or one a newer build listed) and creates the cache
// group again, in one transaction with foreign keys off (a cache table may be the parent of another).
func (d *DB) dropCache(ctx context.Context, fileOps []string) error {
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA foreign_keys = ON`) }()
	keep := map[string]bool{}
	for _, t := range fileOps {
		keep[t] = true
	}
	return withConnTx(ctx, conn, func() error {
		rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
		if err != nil {
			return err
		}
		var drop []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return err
			}
			if !isOpsTable(name) && !keep[name] {
				drop = append(drop, name)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, name := range drop {
			if _, err := conn.ExecContext(ctx, `DROP TABLE "`+strings.ReplaceAll(name, `"`, `""`)+`"`); err != nil {
				return fmt.Errorf("calendar store: drop cache table %s: %w", name, err)
			}
		}
		if _, err := conn.ExecContext(ctx, cacheSQL()); err != nil {
			return fmt.Errorf("calendar store: create cache: %w", err)
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO calendar_store_meta(key,value) VALUES('cache_version',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, strconv.Itoa(CalendarCacheSchemaVersion))
		return err
	})
}

func openReader(ctx context.Context, path string, opts Options) (*DB, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, &store.SchemaMismatchError{Path: path, Want: CalendarCacheSchemaVersion}
	} else if err != nil {
		return nil, fmt.Errorf("calendar store: %w", err)
	}
	db, err := openSQL(path, store.Reader)
	if err != nil {
		return nil, err
	}
	m, _, err := readMeta(ctx, db)
	if err != nil {
		_ = closeSQL(db, CloseTimeout)
		if isNotADatabase(err) {
			return nil, &store.SchemaMismatchError{Path: path, Want: CalendarCacheSchemaVersion}
		}
		return nil, err
	}
	// A newer durable version is additive, so this build reads it; an older one lacks what this build reads.
	if m.cacheVersion != CalendarCacheSchemaVersion || m.opsVersion < CalendarOpsSchemaVersion {
		_ = closeSQL(db, CloseTimeout)
		return nil, &store.SchemaMismatchError{Path: path, Found: m.cacheVersion, Want: CalendarCacheSchemaVersion}
	}
	if m.epoch != opts.Epoch {
		_ = closeSQL(db, CloseTimeout)
		return nil, &EpochMismatchError{Path: path, Found: m.epoch, Want: opts.Epoch}
	}
	return &DB{db: db, path: path, role: store.Reader, epoch: m.epoch, opts: opts}, nil
}

// openSQL opens a pool on path. The writer has one connection (writes are serialized, BEGIN is IMMEDIATE), WAL and
// synchronous=NORMAL; readers are read-only.
func openSQL(path string, role store.Role) (*sql.DB, error) {
	params := url.Values{}
	params.Set("_busy_timeout", fmt.Sprint(BusyTimeout.Milliseconds()))
	params.Set("_foreign_keys", "1")
	if role == store.Writer {
		params.Set("mode", "rwc")
		params.Set("_journal_mode", "WAL")
		params.Set("_synchronous", "NORMAL")
		params.Set("_txlock", "immediate")
	} else {
		params.Set("mode", "ro")
	}
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?" + params.Encode()
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("calendar store: open %s: %w", path, err)
	}
	if role == store.Writer {
		db.SetMaxOpenConns(1)
	}
	db.SetConnMaxIdleTime(0)
	return db, nil
}

type meta struct {
	epoch                    string
	cacheVersion, opsVersion int
	// opsTables is the durable table list the file's writer recorded (a newer build's may be longer).
	opsTables []string
}

// readMeta reads the file's meta and how many schema objects it has (a file without the meta table has none of it).
func readMeta(ctx context.Context, db *sql.DB) (meta, int, error) {
	var m meta
	var objects int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema`).Scan(&objects); err != nil {
		return m, 0, fmt.Errorf("calendar store: read schema: %w", err)
	}
	if objects == 0 {
		return m, 0, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT key, value FROM calendar_store_meta`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return m, objects, nil
		}
		return m, objects, fmt.Errorf("calendar store: read meta: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return m, objects, err
		}
		switch key {
		case "epoch":
			m.epoch = value
		case "cache_version":
			m.cacheVersion, _ = strconv.Atoi(value)
		case "ops_version":
			m.opsVersion, _ = strconv.Atoi(value)
		case "ops_tables":
			if value != "" {
				m.opsTables = strings.Split(value, ",")
			}
		}
	}
	return m, objects, rows.Err()
}

// opsTableList is this build's durable tables plus extra (a newer build's), sorted, comma-separated.
func opsTableList(extra []string) string {
	seen := map[string]bool{}
	var all []string
	for _, t := range append(append([]string(nil), opsTables...), extra...) {
		if t != "" && !seen[t] {
			seen[t] = true
			all = append(all, t)
		}
	}
	sort.Strings(all)
	return strings.Join(all, ",")
}

func writeMeta(ctx context.Context, tx *sql.Tx, values map[string]string) error {
	for key, value := range values {
		if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_store_meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value); err != nil {
			return err
		}
	}
	return nil
}

// createSchema creates both groups and the meta in a new file.
func createSchema(ctx context.Context, db *sql.DB, epoch string) error {
	return withTx(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, metaDDL); err != nil {
			return fmt.Errorf("calendar store: create schema: %w", err)
		}
		for _, v := range opsVersions() {
			if _, err := tx.ExecContext(ctx, opsMigrations[v]); err != nil {
				return fmt.Errorf("calendar store: durable version %d: %w", v, err)
			}
		}
		if _, err := tx.ExecContext(ctx, cacheSQL()); err != nil {
			return fmt.Errorf("calendar store: create cache: %w", err)
		}
		return writeMeta(ctx, tx, map[string]string{
			"epoch":         epoch,
			"cache_version": strconv.Itoa(CalendarCacheSchemaVersion),
			"ops_version":   strconv.Itoa(CalendarOpsSchemaVersion),
			"ops_tables":    opsTableList(nil),
		})
	})
}

// Close closes every connection and then releases a writer's lock; it may be called more than once. As
// core/store/sqlite's Close (the store-close race fix): (*sql.DB).Close doesn't wait for a connection in use, and
// a late close of one would delete the -wal and -shm of a file a reopen made meanwhile, so Close returns only once
// every connection is closed, and the writer's lock, which every reopen takes first, is released only then.
func (d *DB) Close() error {
	d.closeOnce.Do(func() { d.closeErr = d.close() })
	return d.closeErr
}

func (d *DB) close() error {
	d.closeVersion()
	err := closeSQL(d.db, CloseTimeout)
	if d.unlock == nil {
		return err
	}
	if errors.Is(err, errConnectionsOpen) {
		go func() {
			waitForConnections(d.db, 0)
			d.unlock()
		}()
		return err
	}
	d.unlock()
	return err
}

var errConnectionsOpen = errors.New("calendar store: connections still open after close")

func closeSQL(db *sql.DB, timeout time.Duration) error {
	err := db.Close()
	if !waitForConnections(db, timeout) {
		return errors.Join(err, fmt.Errorf("%w: %d after %v", errConnectionsOpen, db.Stats().OpenConnections, timeout))
	}
	return err
}

func waitForConnections(db *sql.DB, timeout time.Duration) bool {
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	for pause := 100 * time.Microsecond; db.Stats().OpenConnections > 0; pause = min(2*pause, 10*time.Millisecond) {
		if !deadline.IsZero() && time.Now().After(deadline) {
			return false
		}
		time.Sleep(pause)
	}
	return true
}

func isBusy(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "database is locked") || strings.Contains(message, "database table is locked") ||
		strings.Contains(message, "database is busy")
}

// isNotADatabase matches SQLITE_NOTADB by message ("file is not a database", or older SQLite's "file is encrypted or
// is not a database").
func isNotADatabase(err error) bool {
	return err != nil && strings.Contains(err.Error(), "is not a database")
}

// isCorrupt matches SQLITE_CORRUPT by message: "database disk image is malformed", or "malformed database schema".
func isCorrupt(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "database disk image is malformed") || strings.Contains(message, "malformed database schema")
}

// checkpointTruncate copies the WAL into the main file and empties it (best effort) before the file moves (STO-8).
// It never waits for a reader (busy_timeout 0): ResetStore doesn't wait for reads; a reader still in a transaction
// leaves the WAL, which then moves with the file. db is about to be closed.
func checkpointTruncate(ctx context.Context, db *sql.DB) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout = 0`); err != nil {
		return
	}
	_, _ = conn.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
}

// checkpointFile checkpoints path on its own connection (best effort): a file no pool of this process has open.
func checkpointFile(ctx context.Context, path string) {
	db, err := openSQL(path, store.Writer)
	if err != nil {
		return
	}
	checkpointTruncate(ctx, db)
	_ = closeSQL(db, CloseTimeout)
}

// IsBusy reports SQLITE_BUSY or SQLITE_LOCKED: a lock another connection holds, worth a retry.
func IsBusy(err error) bool { return isBusy(err) }

// withTx runs fn in a transaction (IMMEDIATE on the writer) and commits it.
func withTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// withConnTx runs fn between BEGIN IMMEDIATE and COMMIT on conn (for work that needs a connection pragma).
func withConnTx(ctx context.Context, conn *sql.Conn, fn func() error) (err error) {
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()
	if err := fn(); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `COMMIT`)
	return err
}

// writerLockSuffix names the single-writer lock file beside the calendar file.
const writerLockSuffix = ".writer-lock"
