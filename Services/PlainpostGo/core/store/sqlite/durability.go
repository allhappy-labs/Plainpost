package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Durability and damage (production-readiness audit 2026-11-16, STO-2 … STO-5, STO-8). The writer runs WAL with
// synchronous=NORMAL: a commit is durable at the next checkpoint, so a power loss (not an app crash) can roll back
// the last commits. That is fine for caches and most user content, but not for a commit something irreversible
// follows: an SMTP submission (the send barrier) or the delete of a moved-aside file whose rows the commit copied.
// Those commit through durableUpdate (synchronous=FULL, F_FULLFSYNC where the platform has it), and file moves are
// followed by a directory fsync, as calendarsqlite does.

// durableUpdate is Update committed with synchronous=FULL (and fullfsync on Darwin): durable on return, before
// whatever the caller does next outside this file. It costs one fsync more than Update; use it only for such steps.
func (d *DB) durableUpdate(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if d.role != store.Writer {
		return ErrReadOnly
	}
	if err := d.writable(); err != nil {
		return err
	}
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("core store: begin: %w", err)
	}
	defer conn.Close()
	return withFullSync(ctx, conn, func() error {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("core store: begin: %w", d.noteError(err))
		}
		defer func() { _ = tx.Rollback() }()
		if err := fn(tx); err != nil {
			return d.noteError(err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("core store: commit: %w", d.noteError(err))
		}
		return nil
	})
}

// withFullSync runs fn with conn's main database at synchronous=FULL and fullfsync on (F_FULLFSYNC: a plain
// fsync on Darwin doesn't flush the drive's cache; elsewhere the pragma does nothing), then puts the writer's
// NORMAL back. A connection whose reset fails is closed rather than returned to the pool at FULL (harmless anyway).
func withFullSync(ctx context.Context, conn *sql.Conn, fn func() error) error {
	if _, err := conn.ExecContext(ctx, `PRAGMA main.synchronous = FULL`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA fullfsync = ON`); err != nil {
		return err
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA fullfsync = OFF`)
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA main.synchronous = NORMAL`)
	}()
	if fullSyncObserved != nil {
		var level int
		_ = conn.QueryRowContext(ctx, `PRAGMA main.synchronous`).Scan(&level)
		fullSyncObserved(level)
	}
	return fn()
}

// fullSyncObserved, in tests, hears the synchronous level each withFullSync runs its work at (2: FULL).
var fullSyncObserved func(synchronous int)

// syncDir fsyncs dir, so a rename, create or remove in it survives a power loss. A platform or file system that
// can't sync a directory (EINVAL, ENOTSUP, a permission refusal) is logged and ignored: there the change is as
// durable as it gets.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, errors.ErrUnsupported) || errors.Is(err, os.ErrPermission) {
			log.Printf("core store: sync %s unsupported: %v", dir, err)
			return nil
		}
		return err
	}
	return nil
}

// checkpointTruncate copies the WAL into the main file and empties it (best effort): before a file moves, so the
// move can't separate committed frames from their file (STO-8). It never waits: TRUNCATE would otherwise run the
// busy handler until every reader let go, and ResetStore must not wait for a read it cancelled (a long search). A
// reader still in a transaction (another process's, or one ending) leaves the WAL as it is; the move then still
// renames the -wal with the file. db is about to be closed (its connection's busy timeout is changed).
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

// --- Damage (STO-5). ---

// isCorrupt reports SQLite's damage: store.ErrCorrupt, any SQLITE_CORRUPT result code (_VTAB, _SEQUENCE and _INDEX
// too) where the typed error survives, else the message, for an error that reached here as text only:
// "database disk image is malformed", "malformed database schema (…)" for a schema SQLite can't parse, or FTS5's own
// wording (ftsCorruptMessage).
func isCorrupt(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, store.ErrCorrupt) || sqliteCorrupt(err) {
		return true
	}
	return CorruptMessage(err.Error())
}

// CorruptMessage reports SQLite's wording for damage, for an error that is text only (core/ffi reads responses).
func CorruptMessage(message string) bool {
	return strings.Contains(message, "database disk image is malformed") || strings.Contains(message, "malformed database schema") ||
		ftsCorruptMessage(message)
}

// isCorruptVTab is damage to the search index alone: SQLITE_CORRUPT_VTAB, or FTS5's own wording.
func isCorruptVTab(err error) bool {
	return err != nil && (sqliteCorruptVTab(err) || ftsCorruptMessage(err.Error()))
}

// ftsCorruptMessage matches the messages FTS5 gives SQLITE_CORRUPT_VTAB in newer SQLite (3.4x on, macOS's 3.53):
// "fts5: corrupt structure record for table …", "fts5: corruption found reading blob …", "fts5: corruption on page
// …", "fts5: corruption in table …", "fts5: checksum mismatch for table …" (a failed integrity-check), "fts5: missing
// row … from content table …". Older SQLite says "database disk image is malformed" for them.
func ftsCorruptMessage(message string) bool {
	return strings.Contains(message, "fts5: corrupt") || strings.Contains(message, "fts5: checksum mismatch") ||
		strings.Contains(message, "fts5: missing row")
}

// IsCorrupt reports an error that says the file (or its search index) is damaged: see isCorrupt.
func IsCorrupt(err error) bool { return isCorrupt(err) }

// unreadable is an open's positive evidence that the file isn't a usable store: not a database, or damaged. Only
// such a file (or a readable one of another version or a half-made schema) is moved aside; any other open error
// (busy, CANTOPEN, I/O, permission, out of memory, a full disk, a cancelled context) says nothing about the file and
// fails the open for the host to retry (STO-2).
func unreadable(err error) bool { return isNotADatabase(err) || isCorrupt(err) }

// damaged holds the files this process has seen damaged (by path): their writer stops writing (STO-5).
var damaged sync.Map // path → struct{}

// searchIndexDamaged holds the files whose search index (FTS5) reported damage: the maintenance pass checks and
// rebuilds it at once rather than after its 24 hours (maintenance.go).
var searchIndexDamaged sync.Map // path → struct{}

// MarkCorrupt records that dataDir's store is damaged (a read in this process found it, core/ffi): its writer in
// this process writes no more until Reset Mail Storage replaces the file.
func MarkCorrupt(dataDir string) {
	damaged.Store(filepath.Join(dataDir, store.FileName), struct{}{})
}

// Corrupt reports that this file was found damaged in this process (writes are refused).
func (d *DB) Corrupt() bool {
	_, ok := damaged.Load(d.path)
	return ok
}

// writable refuses a write to a file found damaged.
func (d *DB) writable() error {
	if d.Corrupt() {
		return fmt.Errorf("%w: writes stopped once the file was found damaged; Reset Mail Storage carries the user content over", store.ErrCorrupt)
	}
	return nil
}

// noteError classifies a write's error. Damage to the search index alone (SQLITE_CORRUPT_VTAB, which the FTS5
// table reports) schedules the index's check and rebuild and keeps the store writable; other damage marks the file,
// so later writes are refused. Either comes back as store.ErrCorrupt.
func (d *DB) noteError(err error) error {
	if err == nil || !isCorrupt(err) {
		return err
	}
	if errors.Is(err, store.ErrCorrupt) {
		return err
	}
	if isCorruptVTab(err) {
		searchIndexDamaged.Store(d.path, struct{}{})
		return fmt.Errorf("%w (search index; it is rebuilt): %w", store.ErrCorrupt, err)
	}
	damaged.Store(d.path, struct{}{})
	log.Printf("core store: %s is damaged, writes stop: %v", d.path, err)
	return fmt.Errorf("%w: %w", store.ErrCorrupt, err)
}

// forgetDamage clears the marks of a file that was just replaced (a reset): the new file is a different one.
func forgetDamage(path string) {
	damaged.Delete(path)
	searchIndexDamaged.Delete(path)
}
