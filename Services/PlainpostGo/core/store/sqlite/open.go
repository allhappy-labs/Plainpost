// Package sqlite is the mail core's store on a device: `core-mail.sqlite`, opened through the platform's SQLite
// (github.com/mattn/go-sqlite3 with the build tags "libsqlite3 sqlite_omit_load_extension", Spec A, A3). It is the
// one core package allowed that driver and database/sql (internal/boundary), and nothing outside the core depends
// on it: the Sync Node builds with CGO_ENABLED=0.
//
// The schema is in schema.go. Without the libsqlite3 tag the driver compiles its bundled SQLite, which lacks FTS5
// unless the sqlite_fts5 tag is set, so tests run with the archive's tags:
//
//	go test -tags "libsqlite3 sqlite_omit_load_extension" ./core/store/...
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3" // registers "sqlite3"; build tags: libsqlite3 sqlite_omit_load_extension

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// BusyTimeout is how long a connection waits for another connection's lock before SQLITE_BUSY.
const BusyTimeout = 5 * time.Second

// DB is an open core store.
type DB struct {
	db    *sql.DB
	path  string
	role  store.Role
	reset bool
	// epoch is the file's core_store_meta epoch ("" for a file made without one, such as the Swift tests' copy
	// of the schema before it had the table); resetFloor its reset_floor (0: never started over).
	epoch      string
	resetFloor float64
	// unlock releases a writer's single-writer lock (writer_lock_unix.go); Close calls it once its connections are
	// gone.
	unlock    func()
	closeOnce sync.Once
	closeErr  error
	// carryOverErr is why this writer open couldn't carry a moved-aside file's user content over (carryover.go).
	carryOverErr error
	// carryOverFailedPath/Err: the moved-aside or held file most recently given up on (CarryOverFailed).
	carryOverFailedPath string
	carryOverFailedErr  error
	// trace, when set (tests), sees every read query and its arguments before it runs.
	trace func(query string, args []any)
	// strategy, when set (tests), picks a list's plan instead of its size: the equivalence tests run each list
	// both ways.
	strategy listStrategy
	// splitPlan pins how the Inbox split reads find their conversations (query_split_walk.go); the tests read both
	// ways.
	splitPlan splitPlan
	// splitTuning, when set (tests), replaces the split reads' limits for this store.
	splitTuning *splitTuning
	// directCuts remembers windowed Direct mailboxes' cuts until the change log moves (direct_older_mail.go).
	directCuts directCutMemo
}

// listStrategy is how a list that has two plans reads: by its memberships (sparse) or by the date walk (dense).
type listStrategy int

const (
	strategyAuto listStrategy = iota
	strategySparse
	strategyDense
)

// pick is the plan for a list with members memberships (counted up to bound).
func (d *DB) pick(sparse bool) listStrategy {
	if d.strategy != strategyAuto {
		return d.strategy
	}
	if sparse {
		return strategySparse
	}
	return strategyDense
}

func (d *DB) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if d.trace != nil {
		d.trace(query, args)
	}
	return d.db.QueryContext(ctx, query, args...)
}

func (d *DB) queryRow(ctx context.Context, query string, args ...any) *sql.Row {
	if d.trace != nil {
		d.trace(query, args)
	}
	return d.db.QueryRowContext(ctx, query, args...)
}

var _ store.Store = (*DB)(nil)

// Role is how the store was opened.
func (d *DB) Role() store.Role { return d.role }

// WasReset reports that this writer's open started the file over: another schema version, a file it couldn't
// read, an explicit reset (OpenWriterReset), or a file that went missing since an earlier writer made one. The host
// hears StoreReset.
func (d *DB) WasReset() bool { return d.reset }

// Epoch identifies this file: a new one for every file a writer creates. A host compares it with the epoch its
// acknowledged change-log seq belongs to (ChangesSinceResult.epoch).
func (d *DB) Epoch() string { return d.epoch }

// ResetFloor is when a writer started this file over (Unix seconds), or 0. Mail that arrived before it was
// already in the file it replaced: the sync re-imports it without running rules or raising alerts (R4 M7).
func (d *DB) ResetFloor() float64 { return d.resetFloor }

// CarryOverPending reports a moved-aside or held file whose user content didn't come over yet (the apps show "Mail
// storage update didn't finish"), and why this open's attempt failed (nil when no attempt ran).
func (d *DB) CarryOverPending() (bool, error) {
	asides, err := AsideFiles(d.path)
	if err != nil {
		return true, err
	}
	held, err := HeldFiles(d.path)
	if err != nil {
		return true, err
	}
	return len(asides)+len(held) > 0, d.carryOverErr
}

// CarryOverHeld copies each held file's user content into this writer's file, oldest first, and deletes each held
// file whose copy committed (carryover.go). A file that can't be copied stays held and the next ones are still
// tried; one that failed maxCarryOverAttempts times is given up on (CarryOverFailed). Returns how many came over,
// and the last failure's error.
func (d *DB) CarryOverHeld(ctx context.Context) (int, error) {
	if d.role != store.Writer {
		return 0, errors.New("core store: CarryOverHeld needs the writer")
	}
	held, err := HeldFiles(d.path)
	if err != nil {
		return 0, err
	}
	carried, err := d.carryOverFiles(ctx, held, true)
	if loadErr := d.loadCarryOverFailed(ctx); loadErr != nil && err == nil {
		err = loadErr
	}
	return carried, err
}

// CarryOverFailed reports the moved-aside or held file most recently given up on (kept beside the store as
// core-mail.sqlite.failed-<ts>, never copied again) and why its last copy failed; "" and nil when there is none.
// Its user content (drafts, the outbox, queued changes, labels, jobs) is not in this store (STO-1).
func (d *DB) CarryOverFailed() (string, error) {
	return d.carryOverFailedPath, d.carryOverFailedErr
}

// Path is the database file.
func (d *DB) Path() string { return d.path }

// CloseTimeout bounds how long Close waits for the connections database/sql closes on its own goroutines (0: no
// bound).
var CloseTimeout = 5 * time.Second

// Close closes every connection and then releases a writer's lock. It may be called more than once, concurrently;
// every call returns once the first one is done, with its error.
//
// (*sql.DB).Close doesn't wait for a connection in use: a transaction whose context is cancelled as the store
// closes is rolled back, and its connection closed, on database/sql's own goroutine, tens of milliseconds later. A
// writer that reopened the directory in that window (ResetStore, Config.resetStore) moved the file and its -wal and
// -shm aside under that connection, and its late close deleted the sidecars by their names: the new file's (the
// P7-a1 review's "disk I/O error" on the first read). So Close returns only once every connection is closed, and a
// writer's lock, which every reopen takes before it touches the files, is released only then. A connection still
// open after CloseTimeout fails Close; the lock stays held until that connection closes, so a reopen meanwhile
// gets ErrWriterLocked instead of moving the file under it.
func (d *DB) Close() error {
	d.closeOnce.Do(func() { d.closeErr = d.close() })
	return d.closeErr
}

func (d *DB) close() error {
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

// errConnectionsOpen: closeSQL's wait ran out with a connection still open.
var errConnectionsOpen = errors.New("core store: connections still open after close")

// closeSQL closes db and waits, up to timeout, until its last connection is closed.
func closeSQL(db *sql.DB, timeout time.Duration) error {
	err := db.Close()
	if !waitForConnections(db, timeout) {
		return errors.Join(err, fmt.Errorf("%w: %d after %v", errConnectionsOpen, db.Stats().OpenConnections, timeout))
	}
	return err
}

// waitForConnections waits until db, closed, has no connection open; at most timeout (0: as long as it takes).
// It reports whether none is.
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

// ErrWriterLocked: another writer holds this data directory's store (R4 go-core 9).
var ErrWriterLocked = errors.New("core store: another writer has this store open")

// writerLockSuffix names the single-writer lock file beside the store. It stays after the writer closes, so it
// also tells a later writer that a store existed here (a missing file is then a reset, not a first open).
const writerLockSuffix = ".writer-lock"

// Open opens dataDir/core-mail.sqlite.
//
// A writer takes the store's single-writer lock (ErrWriterLocked while another writer holds it), then creates the
// directory, the file and its schema. When the file has another schema version than SchemaVersion, the writer
// starts it over and WasReset reports true: a file holding user content is moved aside and its user-content tables
// carried over into the new one (carryover.go; the aside file stays, and CarryOverPending says so, while that
// fails); a file that verifiably holds none is deleted with its -wal, -shm and -journal files. A file the writer
// can't read (not a database, malformed) is always moved aside, never deleted (R4 M4); any other failure to read it
// (busy, locked, can't open, an I/O or permission error, a full disk, a cancelled context) fails the open for the
// host to retry and moves nothing (STO-2). A file that is missing although a writer made one
// before (its lock file is there) is a reset too (R4 M3). The core has no migration code (decision 11); the
// engine emits StoreReset. The writer has a single connection: writes are serialized, and BEGIN is IMMEDIATE.
//
// A reader opens an existing file read-only and checks its version. A missing file, a file without a schema or
// one with another version is a *store.SchemaMismatchError; the host retries once the writer has opened it.
func Open(ctx context.Context, dataDir string, role store.Role) (*DB, error) {
	if dataDir == "" {
		return nil, errors.New("core store: empty data directory")
	}
	path := filepath.Join(dataDir, store.FileName)
	switch role {
	case store.Writer:
		return openWriter(ctx, dataDir, path, false)
	case store.Reader:
		return openReader(ctx, path)
	default:
		return nil, fmt.Errorf("core store: unknown role %v", role)
	}
}

// OpenWriterReset opens dataDir's store as the writer after moving its file aside (never deleting it): Reset Mail
// Storage (ResetStore, Config.resetStore). The new file is empty, WasReset reports true, and the aside file's user
// content is carried over as after a version change, so drafts and the outbox survive when the file is readable.
func OpenWriterReset(ctx context.Context, dataDir string) (*DB, error) {
	if dataDir == "" {
		return nil, errors.New("core store: empty data directory")
	}
	return openWriter(ctx, dataDir, filepath.Join(dataDir, store.FileName), true)
}

func openWriter(ctx context.Context, dataDir, path string, forceReset bool) (*DB, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("core store: %w", err)
	}
	_, statErr := os.Stat(path + writerLockSuffix)
	hadWriter := statErr == nil
	unlock, err := lockWriter(path)
	if err != nil {
		return nil, err
	}
	// A move of the file (or an aside file) a crash interrupted is finished or undone first (STO-8).
	if err := recoverMove(dataDir); err != nil {
		unlock()
		return nil, err
	}
	d, err := openWriterSchema(ctx, path, hadWriter, forceReset)
	if err != nil {
		unlock()
		return nil, err
	}
	d.unlock = unlock
	if d.reset {
		// A new file: what this process saw of the old one's damage doesn't apply to it.
		forgetDamage(path)
	}
	if err := d.loadMeta(ctx); err != nil {
		_ = d.Close()
		return nil, err
	}
	// User content of a file with another version, moved aside by this open or an earlier one (carryover.go). Each
	// file is tried on its own: one that never copies no longer keeps the newer ones out (STO-1).
	asides, err := AsideFiles(path)
	if err != nil {
		_ = d.Close()
		return nil, err
	}
	if _, err := d.carryOverFiles(ctx, asides, false); err != nil {
		d.carryOverErr = err
	}
	if err := d.loadCarryOverFailed(ctx); err != nil {
		_ = d.Close()
		return nil, err
	}
	return d, nil
}

// openWriterSchema opens the writer on a file with this SchemaVersion: as it is, created, or started over. A file
// of another version that holds user content, or that can't be read, is moved aside first, for the carry-over.
// hadWriter: a writer opened a store here before, so a missing file is a reset. forceReset holds any file aside.
func openWriterSchema(ctx context.Context, path string, hadWriter, forceReset bool) (*DB, error) {
	_, statErr := os.Stat(path)
	missing := errors.Is(statErr, os.ErrNotExist)
	if forceReset && !missing {
		// Reset Mail Storage holds the file: its content comes over only at CarryOverHeld (carryover.go). Its WAL (which
		// another process's reader may keep alive) moves with it, under the move marker (STO-8).
		if _, err := holdAside(path, time.Now()); err != nil {
			return nil, err
		}
		return createWriterFile(ctx, path, true)
	}
	db, err := openSQL(path, store.Writer)
	if err != nil {
		return nil, err
	}
	version, tables, err := schemaState(ctx, db)
	switch {
	case err == nil && version == SchemaVersion:
		return &DB{db: db, path: path, role: store.Writer}, nil
	case err == nil && version == 0 && tables == 0:
		// A new (or empty) file: the first writer here, or one whose file went missing or empty since (a reset,
		// with a new epoch).
		reset := forceReset || hadWriter
		if err := createSchema(ctx, db, reset); err != nil {
			_ = db.Close()
			return nil, err
		}
		return &DB{db: db, path: path, role: store.Writer, reset: reset}, nil
	case err != nil && !unreadable(err):
		// Busy, locked, can't open, an I/O or permission error, no memory, a full disk, a cancelled open: none says
		// the file is bad (STO-2). The host retries; nothing is moved.
		_ = closeSQL(db, CloseTimeout)
		return nil, err
	}
	// Another version, a half-made schema, or a file that isn't a database or is damaged: start over, keeping user
	// content aside.
	keep := true
	if err == nil {
		held, heldErr := holdsUserContent(ctx, db)
		// A file that can't be read for it is kept: nothing is deleted on a guess.
		keep = held || heldErr != nil
		if keep {
			// The WAL's committed frames go into the file before it moves (STO-8).
			checkpointTruncate(ctx, db)
		}
	}
	// Every connection on the file is gone before it moves (Close's comment).
	if err := closeSQL(db, CloseTimeout); errors.Is(err, errConnectionsOpen) {
		return nil, err
	}
	if keep {
		if _, err := moveAside(path, time.Now()); err != nil {
			return nil, err
		}
	} else if err := removeDatabaseFiles(path); err != nil {
		return nil, err
	}
	return createWriterFile(ctx, path, true)
}

// createWriterFile creates the schema in a new file at path.
func createWriterFile(ctx context.Context, path string, reset bool) (*DB, error) {
	db, err := openSQL(path, store.Writer)
	if err != nil {
		return nil, err
	}
	if err := createSchema(ctx, db, reset); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &DB{db: db, path: path, role: store.Writer, reset: reset}, nil
}

// loadMeta reads the file's epoch and reset floor (a file without core_store_meta has neither).
func (d *DB) loadMeta(ctx context.Context) error {
	rows, err := d.db.QueryContext(ctx, `SELECT key, value FROM core_store_meta WHERE key IN ('epoch', 'reset_floor')`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil
		}
		return fmt.Errorf("core store: read store meta: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return err
		}
		switch key {
		case "epoch":
			d.epoch = value
		case "reset_floor":
			_, _ = fmt.Sscan(value, &d.resetFloor)
		}
	}
	return rows.Err()
}

func openReader(ctx context.Context, path string) (*DB, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, &store.SchemaMismatchError{Path: path, Want: SchemaVersion}
	} else if err != nil {
		return nil, fmt.Errorf("core store: %w", err)
	}
	db, err := openSQL(path, store.Reader)
	if err != nil {
		return nil, err
	}
	version, _, err := schemaState(ctx, db)
	if err != nil {
		_ = db.Close()
		if isNotADatabase(err) {
			return nil, &store.SchemaMismatchError{Path: path, Want: SchemaVersion}
		}
		return nil, err
	}
	if version != SchemaVersion {
		_ = db.Close()
		return nil, &store.SchemaMismatchError{Path: path, Found: version, Want: SchemaVersion}
	}
	d := &DB{db: db, path: path, role: store.Reader}
	if err := d.loadMeta(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return d, nil
}

// openSQL opens a pool on path. Every connection gets the busy timeout and foreign keys; the writer's also
// get WAL (persistent in the file) and synchronous=NORMAL, the readers' are read-only.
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
	driver := driverName
	if role != store.Writer {
		driver = readerDriverName
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("core store: open %s: %w", path, err)
	}
	if role == store.Writer {
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxIdleConns(readerIdleConns)
	}
	db.SetConnMaxIdleTime(0)
	return db, nil
}

// schemaState is the file's user_version and how many schema objects it has.
func schemaState(ctx context.Context, db *sql.DB) (version, objects int, err error) {
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return 0, 0, fmt.Errorf("core store: read schema version: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema`).Scan(&objects); err != nil {
		return 0, 0, fmt.Errorf("core store: read schema: %w", err)
	}
	return version, objects, nil
}

// createSchema creates the schema (with a new epoch); reset also records the reset floor (now). A new file gets
// auto_vacuum=INCREMENTAL first, which only a file without tables takes (maintenance.go; schemaSQL doesn't change).
func createSchema(ctx context.Context, db *sql.DB, reset bool) error {
	if err := setIncrementalVacuum(ctx, db); err != nil {
		return fmt.Errorf("core store: create schema: %w", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("core store: create schema: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
		if strings.Contains(err.Error(), "no such module: fts5") {
			return fmt.Errorf("core store: create schema: %w (this SQLite has no FTS5: build with -tags %q)",
				err, "libsqlite3 sqlite_omit_load_extension")
		}
		return fmt.Errorf("core store: create schema: %w", err)
	}
	if err := createAuxiliaryIndexes(ctx, tx); err != nil {
		return err
	}
	if reset {
		if _, err := tx.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES ('reset_floor', ?)`,
			// Whole seconds: INTERNALDATE has no fraction, so mail delivered in the reset's second still counts as new.
			fmt.Sprint(time.Now().Unix())); err != nil {
			return fmt.Errorf("core store: create schema: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion)); err != nil {
		return fmt.Errorf("core store: set schema version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("core store: create schema: %w", err)
	}
	return nil
}

// setIncrementalVacuum turns auto_vacuum=INCREMENTAL on in a file without tables. Once the WAL switch has written
// the file's first page the pragma alone doesn't take: a VACUUM (instant on an empty file) applies it.
func setIncrementalVacuum(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `PRAGMA auto_vacuum = INCREMENTAL`); err != nil {
		return err
	}
	var mode int
	if err := db.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		return err
	}
	if mode != 2 {
		if _, err := db.ExecContext(ctx, `VACUUM`); err != nil {
			return err
		}
	}
	return nil
}

func removeDatabaseFiles(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("core store: reset: %w", err)
		}
	}
	return nil
}

// isBusy matches SQLITE_BUSY and SQLITE_LOCKED by message (see isNotADatabase): a lock another connection holds,
// worth a retry, never a reason to move the file aside.
func isBusy(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "database is locked") || strings.Contains(message, "database table is locked") ||
		strings.Contains(message, "database is busy")
}

// isNotADatabase matches SQLITE_NOTADB by its message ("file is not a database"; older SQLite said "file is
// encrypted or is not a database"): the driver's typed errors don't exist in a CGO_ENABLED=0 build, and this package
// has to build there (the Node runs go vet ./... without cgo).
func isNotADatabase(err error) bool {
	return err != nil && strings.Contains(err.Error(), "is not a database")
}

// IsBusy reports SQLITE_BUSY or SQLITE_LOCKED: a lock another connection holds, worth a retry.
func IsBusy(err error) bool { return isBusy(err) }
