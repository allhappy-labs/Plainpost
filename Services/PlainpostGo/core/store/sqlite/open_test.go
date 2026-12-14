//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// openStore opens dir's store. A writer on an empty directory starts from a copy of a fresh store's file (freshStoreFile)
// instead of creating its schema again: a test that wants the creation itself opens a directory that doesn't exist
// yet or calls Open (TestWriterCreatesSchemaWithSettings, TestAFreshStoreIsTheCopiedOne).
func openStore(t *testing.T, dir string, role store.Role) *DB {
	t.Helper()
	requireSQLite(t)
	if role == store.Writer {
		seedFreshStore(t, dir)
	}
	db, err := Open(context.Background(), dir, role)
	if err != nil {
		t.Fatalf("Open(%v): %v", role, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestAFreshStoreIsTheCopiedOne: what openStore gives a test on an empty directory is the store Open creates there,
// schema, settings and all but its random keys, so the tests that open one that way read what a new file is.
func TestAFreshStoreIsTheCopiedOne(t *testing.T) {
	created, err := Open(context.Background(), filepath.Join(t.TempDir(), "new"), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer created.Close()
	copied := openStore(t, t.TempDir(), store.Writer)
	if copied.WasReset() || copied.Epoch() == "" || created.Epoch() == "" {
		t.Errorf("copied: reset %v, epoch %q; created: epoch %q", copied.WasReset(), copied.Epoch(), created.Epoch())
	}
	schema := func(db *DB) (rows []string) {
		var err error
		if rows, err = db.queryStrings(context.Background(), `SELECT type || ' ' || name || ' ' || coalesce(sql, '') FROM sqlite_schema ORDER BY type, name`); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if a, b := schema(created), schema(copied); len(a) == 0 || !slices.Equal(a, b) {
		t.Errorf("the copied store's schema (%d objects) differs from the created one's (%d)", len(b), len(a))
	}
	for _, name := range []string{"user_version", "journal_mode", "auto_vacuum", "page_size", "synchronous", "foreign_keys"} {
		if a, b := pragma[string](t, created.db, name), pragma[string](t, copied.db, name); a != b {
			t.Errorf("PRAGMA %s: created %s, copied %s", name, a, b)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(copied.Path()), "core-mail.sqlite-wal")); err != nil {
		t.Errorf("the copied store has no WAL: %v", err)
	}
}

func pragma[T any](t *testing.T, db *sql.DB, name string) T {
	t.Helper()
	var v T
	if err := db.QueryRow("PRAGMA " + name).Scan(&v); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return v
}

func TestWriterCreatesSchemaWithSettings(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "data dir?#%")
	db := openStore(t, dir, store.Writer)
	if db.WasReset() {
		t.Error("a fresh file reports a reset")
	}
	if got := db.Path(); got != filepath.Join(dir, "core-mail.sqlite") {
		t.Errorf("Path = %q", got)
	}
	if _, err := os.Stat(db.Path()); err != nil {
		t.Fatalf("file: %v", err)
	}
	if v := pragma[int](t, db.db, "user_version"); v != SchemaVersion {
		t.Errorf("user_version = %d, want %d", v, SchemaVersion)
	}
	if v := pragma[string](t, db.db, "journal_mode"); v != "wal" {
		t.Errorf("journal_mode = %q, want wal", v)
	}
	if v := pragma[int](t, db.db, "synchronous"); v != 1 {
		t.Errorf("synchronous = %d, want 1 (NORMAL)", v)
	}
	if v := pragma[int](t, db.db, "foreign_keys"); v != 1 {
		t.Errorf("foreign_keys = %d, want 1", v)
	}
	if v := pragma[int](t, db.db, "busy_timeout"); v != int(BusyTimeout.Milliseconds()) {
		t.Errorf("busy_timeout = %d, want %d", v, BusyTimeout.Milliseconds())
	}
	for _, table := range append(movedTables(), "core_changes", "core_sync_cursors", "core_mutations") {
		var n int
		if err := db.db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = ?`, table).Scan(&n); err != nil || n != 1 {
			t.Errorf("table %s: count %d, err %v", table, n, err)
		}
	}
}

func TestWriterReopenKeepsData(t *testing.T) {
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	if _, err := db.db.Exec(`INSERT INTO core_changes (kind, ids, created) VALUES ('mailbox', '["a"]', 1)`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	again := openStore(t, dir, store.Writer)
	if again.WasReset() {
		t.Error("reopening the same version reports a reset")
	}
	var n int
	if err := again.db.QueryRow(`SELECT count(*) FROM core_changes`).Scan(&n); err != nil || n != 1 {
		t.Errorf("core_changes rows = %d, err %v; want 1", n, err)
	}
}

func TestWriterWipesOtherSchemaVersion(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, path string){
		"other version": func(t *testing.T, path string) {
			db := openStore(t, filepath.Dir(path), store.Writer)
			mustExec(t, db.db, `INSERT INTO core_changes (kind, ids, created) VALUES ('mailbox', '[]', 1)`)
			mustExec(t, db.db, `PRAGMA user_version = 999`)
			_ = db.Close()
		},
		"half-made schema": func(t *testing.T, path string) {
			raw := rawOpen(t, path)
			mustExec(t, raw, `CREATE TABLE leftover (x)`)
			_ = raw.Close()
		},
		"not a database": func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte("this is not an SQLite file, not at all, no header here......"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, store.FileName)
			prepare(t, path)
			if err := os.WriteFile(path+"-journal", []byte("stale"), 0o600); err != nil {
				t.Fatal(err)
			}
			db := openStore(t, dir, store.Writer)
			if !db.WasReset() {
				t.Fatal("WasReset = false")
			}
			if v := pragma[int](t, db.db, "user_version"); v != SchemaVersion {
				t.Errorf("user_version = %d", v)
			}
			var n int
			if err := db.db.QueryRow(`SELECT count(*) FROM core_changes`).Scan(&n); err != nil || n != 0 {
				t.Errorf("core_changes rows after reset = %d, err %v", n, err)
			}
			var leftovers int
			_ = db.db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name = 'leftover'`).Scan(&leftovers)
			if leftovers != 0 {
				t.Error("the old schema survived the reset")
			}
			if _, err := os.Stat(path + "-journal"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("stale journal: %v", err)
			}
		})
	}
}

func TestReaderNeverCreatesOrWipes(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	path := filepath.Join(dir, store.FileName)

	_, err := Open(context.Background(), dir, store.Reader)
	var mismatch *store.SchemaMismatchError
	if !errors.As(err, &mismatch) || mismatch.Found != 0 || mismatch.Want != SchemaVersion {
		t.Fatalf("missing file: err = %v, want a SchemaMismatchError{Found: 0}", err)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("the reader created the file: %v", statErr)
	}

	writer := openStore(t, dir, store.Writer)
	mustExec(t, writer.db, `INSERT INTO core_changes (kind, ids, created) VALUES ('mailbox', '[]', 1)`)
	mustExec(t, writer.db, `PRAGMA user_version = 99`)
	_, err = Open(context.Background(), dir, store.Reader)
	if !errors.As(err, &mismatch) || mismatch.Found != 99 {
		t.Fatalf("other version: err = %v, want a SchemaMismatchError{Found: 99}", err)
	}
	var n int
	if err := writer.db.QueryRow(`SELECT count(*) FROM core_changes`).Scan(&n); err != nil || n != 1 {
		t.Errorf("the reader's open changed the file: rows %d, err %v", n, err)
	}
}

func TestReaderAndWriterShareTheFile(t *testing.T) {
	dir := t.TempDir()
	writer := openStore(t, dir, store.Writer)
	reader := openStore(t, dir, store.Reader)
	if reader.WasReset() || reader.Role() != store.Reader || writer.Role() != store.Writer {
		t.Fatal("roles")
	}
	if v := pragma[int](t, reader.db, "foreign_keys"); v != 1 {
		t.Errorf("reader foreign_keys = %d", v)
	}

	// A read transaction open on the reader doesn't block the writer (WAL), and sees its snapshot.
	ctx := context.Background()
	readTx, err := reader.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var before int
	if err := readTx.QueryRow(`SELECT count(*) FROM core_changes`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	mustExec(t, writer.db, `INSERT INTO core_changes (kind, ids, created) VALUES ('mailbox', '["m1"]', 1)`)
	var during int
	if err := readTx.QueryRow(`SELECT count(*) FROM core_changes`).Scan(&during); err != nil {
		t.Fatal(err)
	}
	if during != before {
		t.Errorf("the read transaction saw a later write: %d → %d", before, during)
	}
	_ = readTx.Rollback()
	var after int
	if err := reader.db.QueryRow(`SELECT count(*) FROM core_changes`).Scan(&after); err != nil || after != before+1 {
		t.Errorf("after: %d, err %v; want %d", after, err, before+1)
	}

	if _, err := reader.db.Exec(`INSERT INTO core_changes (kind, ids, created) VALUES ('x', '[]', 1)`); err == nil {
		t.Error("the reader wrote")
	}
}

func TestCoreChangesSeqNeverReused(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	mustExec(t, db.db, `INSERT INTO core_changes (kind, ids, created) VALUES ('a', '[]', 1)`)
	mustExec(t, db.db, `INSERT INTO core_changes (kind, ids, created) VALUES ('b', '[]', 2)`)
	mustExec(t, db.db, `DELETE FROM core_changes`) // trimmed below the lowest acknowledged seq
	mustExec(t, db.db, `INSERT INTO core_changes (kind, ids, created) VALUES ('c', '[]', 3)`)
	var seq int
	if err := db.db.QueryRow(`SELECT seq FROM core_changes WHERE kind = 'c'`).Scan(&seq); err != nil || seq != 3 {
		t.Errorf("seq after a trim = %d, err %v; want 3", seq, err)
	}
	if _, err := db.db.Exec(`INSERT INTO core_changes (kind, ids, created) VALUES ('d', 'not json', 4)`); err == nil {
		t.Error("ids accepted invalid JSON")
	}
}

func mustExec(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// rawOpen opens a file for a test to craft or inspect by hand, with synchronous off: a test's file is never read back
// after a power loss, and the default FULL makes each statement of a frozen schema's hundreds a committed
// transaction with its own fsyncs (TestDurableTablesOnlyGrow took 55 s of them, #111).
func rawOpen(t *testing.T, path string) *sql.DB {
	t.Helper()
	requireSQLite(t)
	db, err := sql.Open("sqlite3", "file:"+path+"?_synchronous=OFF")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// TestReaderOpensAfterWriterClosed: a reader opens the file while no writer has it (its -wal and -shm are gone
// after the writer's last close), as the Mac app does while the service restarts.
func TestReaderOpensAfterWriterClosed(t *testing.T) {
	dir := t.TempDir()
	writer := openStore(t, dir, store.Writer)
	mustExec(t, writer.db, `INSERT INTO core_changes (kind, ids, created) VALUES ('mailbox', '[]', 1)`)
	_ = writer.Close()
	reader := openStore(t, dir, store.Reader)
	var n int
	if err := reader.db.QueryRow(`SELECT count(*) FROM core_changes`).Scan(&n); err != nil || n != 1 {
		t.Errorf("rows = %d, err %v; want 1", n, err)
	}
}

// ST-7, ST-11: the readers map the file and keep their connections; the writer's WAL goes back to its
// limit after a large transaction instead of staying that large for as long as the app runs.
func TestConnectionsCarryTheirTuning(t *testing.T) {
	dir := t.TempDir()
	writer := openStore(t, dir, store.Writer)
	reader := openStore(t, dir, store.Reader)
	if got := pragma[int64](t, writer.db, "journal_size_limit"); got != journalSizeLimit {
		t.Fatalf("the writer's journal_size_limit = %d, want %d", got, journalSizeLimit)
	}
	if got := pragma[int64](t, reader.db, "mmap_size"); got != readerMmapSize {
		t.Fatalf("a reader's mmap_size = %d, want %d", got, readerMmapSize)
	}
	if got := reader.db.Stats().MaxOpenConnections; got != 0 {
		t.Fatalf("the readers' pool is capped at %d connections", got)
	}
}

func TestTheWALShrinksBackAfterALargeTransaction(t *testing.T) {
	dir := t.TempDir()
	writer := openStore(t, dir, store.Writer)
	ctx := context.Background()
	if err := writer.ExecForTest(ctx, `CREATE TABLE wal_bulk (id INTEGER PRIMARY KEY, body BLOB)`); err != nil {
		t.Fatal(err)
	}
	// One transaction of about 64 MiB: twice the limit.
	if err := writer.ExecForTest(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 64)
		INSERT INTO wal_bulk(body) SELECT randomblob(1048576) FROM n`); err != nil {
		t.Fatal(err)
	}
	wal := filepath.Join(dir, store.FileName+"-wal")
	before, err := os.Stat(wal)
	if err != nil {
		t.Fatal(err)
	}
	if before.Size() <= journalSizeLimit {
		t.Fatalf("the WAL is only %d bytes after the large transaction: the test proves nothing", before.Size())
	}
	// A checkpoint that reaches the end of the WAL resets it, and the next write starts it over.
	if err := writer.ExecForTest(ctx, `PRAGMA wal_checkpoint(RESTART)`); err != nil {
		t.Fatal(err)
	}
	if err := writer.ExecForTest(ctx, `INSERT INTO wal_bulk(body) VALUES (x'00')`); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(wal)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() > journalSizeLimit {
		t.Fatalf("the WAL stayed %d bytes (it was %d), want at most %d", after.Size(), before.Size(), journalSizeLimit)
	}
}
