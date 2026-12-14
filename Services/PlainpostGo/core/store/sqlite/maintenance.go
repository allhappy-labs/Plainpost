package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The writer's low-priority maintenance pass (STO-5, STO-6, STO-9), which core/ffi runs some time after open and
// then periodically. Each step is short, or bounded, and holds the writer's one connection only while it runs:
//
//   - the carried-orphan sweep (orphans.go);
//   - once per file, the HTML preview backfill (preview_backfill.go), in batches of PreviewBackfillBatch;
//   - every 24 hours (mail_search_maintenance.last_optimized_at, as Swift's search service did), or at once after a
//     write saw the search index damaged (SQLITE_CORRUPT_VTAB): the FTS5 index's integrity check against
//     mail_search_documents, on a read connection of its own (the writer stays free), and a rebuild when it fails;
//   - the index's segments merged into one (what 'optimize' did in one transaction) in steps of searchMergePages
//     pages, each its own transaction, at most searchMergeStepsPerPass a pass; a passed check or a finished purge
//     starts them (core_store_meta "search_merge_pending"), and the next pass goes on where this one stopped;
//   - an incremental vacuum of at most vacuumPagesPerPass free pages, on a file made with auto_vacuum=INCREMENTAL.
//
// auto_vacuum. A file is created with auto_vacuum=INCREMENTAL (createSchema), which can only be set before its first
// table: schemaSQL and SchemaVersion don't change, so no bump is needed and no reader cares. A file made before this
// build keeps auto_vacuum=NONE, where incremental_vacuum does nothing; it gets INCREMENTAL at its next reset or schema
// bump. Freed pages are returned to the OS a bounded batch at a time (after PurgeAccountMail, and each pass).

// searchOptimizeInterval is how often the search index is checked and optimized.
const searchOptimizeInterval = 24 * time.Hour

// searchMergePages is one merge step's work in index pages (about 4 KB each), searchMergeStepsPerPass a pass's.
const (
	searchMergePages        = 256
	searchMergeStepsPerPass = 64
	searchMergePendingKey   = "search_merge_pending"
)

// vacuumPagesPerStep and vacuumStepsPerPass bound an incremental vacuum: each step is one statement on the writer,
// so other writes run between them.
const (
	vacuumPagesPerStep = 1024
	vacuumStepsPerPass = 16
)

// MaintenanceResult is what one pass did.
type MaintenanceResult struct {
	// IndexesAdded: auxiliary indexes a file made before them lacked (auxiliary.go).
	IndexesAdded   int
	OrphansDeleted int64
	// SearchChecked: the search index's integrity check ran; SearchRebuilt: it failed and the index was rebuilt
	// from mail_search_documents; SearchOptimized: the index's segments are merged into one again.
	SearchChecked, SearchRebuilt, SearchOptimized bool
	// PagesFreed: free pages the incremental vacuum returned to the OS.
	PagesFreed int64
	// PreviewsFilled: HTML-only messages an older build stored without a preview that got one (preview_backfill.go).
	PreviewsFilled int
}

// Maintain runs one maintenance pass on the writer (see above) at now. A step that fails doesn't stop the ones after
// it (a sweep that fails must not hold back the search index or the vacuum): their errors return joined. A pending
// account purge isn't the pass's: its recorded deletion resumes it at the writer's open (account_purge.go).
func (d *DB) Maintain(ctx context.Context, now time.Time) (MaintenanceResult, error) {
	var result MaintenanceResult
	if d.role != store.Writer {
		return result, ErrReadOnly
	}
	if err := d.writable(); err != nil {
		return result, err
	}
	var failures []error
	var err error
	if result.IndexesAdded, err = d.ensureAuxiliaryIndexes(ctx); err != nil {
		failures = append(failures, err)
	}
	if result.OrphansDeleted, err = d.SweepCarriedOrphans(ctx, now); err != nil {
		failures = append(failures, err)
	}
	if err := ctx.Err(); err != nil {
		return result, errors.Join(append(failures, err)...)
	}
	if result.PreviewsFilled, err = d.FillHTMLPreviews(ctx); err != nil {
		return result, err
	}
	if err := d.maintainSearchIndex(ctx, now, &result); err != nil {
		failures = append(failures, err)
	}
	if result.PagesFreed, err = d.incrementalVacuum(ctx, vacuumStepsPerPass); err != nil {
		failures = append(failures, err)
	}
	return result, errors.Join(failures...)
}

// maintainSearchIndex checks and repairs the FTS5 index when it's due, then merges its segments a step at a time.
func (d *DB) maintainSearchIndex(ctx context.Context, now time.Time, result *MaintenanceResult) error {
	_, damagedIndex := searchIndexDamaged.Load(d.path)
	due := damagedIndex
	if !damagedIndex {
		var last sql.NullFloat64
		err := d.db.QueryRowContext(ctx, `SELECT last_optimized_at FROM mail_search_maintenance WHERE singleton = 1`).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("core store: search maintenance: %w", err)
		}
		due = !last.Valid || now.Sub(time.Unix(0, int64(last.Float64*1e9))) >= searchOptimizeInterval
	}
	if due {
		result.SearchChecked = true
		if err := d.CheckSearchIndex(ctx); err != nil {
			if !isCorrupt(err) {
				return err
			}
			if err := d.RebuildSearchIndex(ctx); err != nil {
				return err
			}
			result.SearchRebuilt = true
		}
		if err := d.Update(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO mail_search_maintenance (singleton, last_optimized_at) VALUES (1, ?)
				ON CONFLICT(singleton) DO UPDATE SET last_optimized_at = excluded.last_optimized_at`, TimeSeconds(now)); err != nil {
				return err
			}
			return markSearchMergePending(ctx, tx)
		}); err != nil {
			return fmt.Errorf("core store: search maintenance: %w", err)
		}
		searchIndexDamaged.Delete(d.path)
	}
	var pending bool
	if err := d.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_store_meta WHERE key = ?)`, searchMergePendingKey).Scan(&pending); err != nil {
		return fmt.Errorf("core store: search maintenance: %w", err)
	}
	if !pending {
		return nil
	}
	merged, err := d.mergeSearchIndex(ctx, searchMergeStepsPerPass)
	if err != nil {
		return fmt.Errorf("core store: search merge: %w", err)
	}
	result.SearchOptimized = merged
	return nil
}

// markSearchMergePending asks the maintenance passes to merge the index's segments.
func markSearchMergePending(ctx context.Context, tx sqlTx) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES (?, '1') ON CONFLICT(key) DO NOTHING`, searchMergePendingKey)
	return err
}

// mergeSearchIndex runs at most steps merge steps ('merge' with a negative page count: every segment towards one,
// as 'optimize' does, searchMergePages pages a step), each in its own transaction. True: the index is one segment
// (a step changed less than 2 rows, FTS5's documented end), and the pending mark is gone.
func (d *DB) mergeSearchIndex(ctx context.Context, steps int) (bool, error) {
	for range steps {
		done := false
		if err := d.Update(ctx, func(tx *sql.Tx) error {
			var before, after int64
			if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&before); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO mail_search_fts(mail_search_fts, rank) VALUES('merge', ?)`, -searchMergePages); err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&after); err != nil {
				return err
			}
			if done = after-before < 2; done {
				_, err := tx.ExecContext(ctx, `DELETE FROM core_store_meta WHERE key = ?`, searchMergePendingKey)
				return err
			}
			return nil
		}); err != nil {
			return false, err
		}
		if done {
			return true, nil
		}
	}
	return false, nil
}

// ftsPragmaCheckVersion: from SQLite 3.44 `PRAGMA integrity_check(<fts5 table>)` runs FTS5's own check (xIntegrity)
// as a read; before it the pragma skips the table and only the 'integrity-check' command (a write) checks it.
const ftsPragmaCheckVersion = 3_044_000

// CheckSearchIndex checks the FTS5 index. A damaged index answers an error IsCorrupt matches, and schedules its
// rebuild. On SQLite 3.44 and later it runs on a read connection of its own (PRAGMA integrity_check, FTS5's
// xIntegrity), so the writer and other writes aren't held for the index's whole read: that checks the index's own
// structure and that its entries agree with each other, not its rows against mail_search_documents. Comparing them
// (the 'integrity-check' command with rank 1, as an external-content table needs) is a write that holds the writer
// for the whole read (230 ms at 40k messages on the Linux worker, ST-10), so it runs only where the check is a write
// anyway: before 3.44, where the pragma skips FTS5 tables.
func (d *DB) CheckSearchIndex(ctx context.Context) error {
	if sqliteVersionNumber(ctx, d.db) < ftsPragmaCheckVersion {
		return d.Update(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO mail_search_fts(mail_search_fts, rank) VALUES('integrity-check', 1)`)
			return err
		})
	}
	reader, err := openSQL(d.path, store.Reader)
	if err != nil {
		return err
	}
	defer reader.Close()
	conn, err := reader.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	damage := func(detail string) error {
		searchIndexDamaged.Store(d.path, struct{}{})
		return fmt.Errorf("%w (search index; it is rebuilt): fts5: corrupt index: %s", store.ErrCorrupt, detail)
	}
	// The pragma checks a virtual table this connection has opened; opening a damaged one fails as damage.
	if _, err := conn.ExecContext(ctx, `SELECT 1 FROM mail_search_fts WHERE rowid = 0`); err != nil {
		if isCorrupt(err) || strings.Contains(err.Error(), "vtable constructor failed") {
			return damage(err.Error())
		}
		return err
	}
	rows, err := conn.QueryContext(ctx, `PRAGMA integrity_check(mail_search_fts)`)
	if err != nil {
		if isCorrupt(err) {
			return damage(err.Error())
		}
		return err
	}
	defer rows.Close()
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err
		}
		if line != "ok" {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		if isCorrupt(err) {
			return damage(err.Error())
		}
		return err
	}
	if len(problems) > 0 {
		return damage(strings.Join(problems, "; "))
	}
	return nil
}

// sqliteVersionNumber is SQLite's version as SQLITE_VERSION_NUMBER (3.44.0: 3044000), 0 if unknown.
func sqliteVersionNumber(ctx context.Context, db *sql.DB) int {
	var text string
	if err := db.QueryRowContext(ctx, `SELECT sqlite_version()`).Scan(&text); err != nil {
		return 0
	}
	var major, minor, patch int
	if _, err := fmt.Sscanf(text, "%d.%d.%d", &major, &minor, &patch); err != nil {
		return 0
	}
	return major*1_000_000 + minor*1_000 + patch
}

// RebuildSearchIndex rebuilds the FTS5 index from mail_search_documents (Swift's repair, SQLiteMailSearchSchema).
func (d *DB) RebuildSearchIndex(ctx context.Context) error {
	if err := d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO mail_search_fts(mail_search_fts) VALUES('rebuild')`)
		return err
	}); err != nil {
		return fmt.Errorf("core store: rebuild search index: %w", err)
	}
	searchIndexDamaged.Delete(d.path)
	return nil
}

// incrementalVacuum returns up to steps × vacuumPagesPerStep free pages to the OS, on a file with
// auto_vacuum=INCREMENTAL (nothing otherwise); it returns how many pages went.
func (d *DB) incrementalVacuum(ctx context.Context, steps int) (int64, error) {
	if d.role != store.Writer {
		return 0, ErrReadOnly
	}
	var mode int
	if err := d.db.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode); err != nil || mode != 2 {
		return 0, err
	}
	var freed int64
	for step := 0; step < steps && ctx.Err() == nil; step++ {
		var before, after int64
		if err := d.db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&before); err != nil {
			return freed, err
		}
		if before == 0 {
			break
		}
		if _, err := d.db.ExecContext(ctx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, vacuumPagesPerStep)); err != nil {
			return freed, d.noteError(err)
		}
		if err := d.db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&after); err != nil {
			return freed, err
		}
		freed += before - after
		if after >= before {
			break
		}
	}
	return freed, nil
}

// SearchOptimizedAt is when the maintenance pass last optimized the search index (ok false: never, in this file).
func (d *DB) SearchOptimizedAt(ctx context.Context) (at time.Time, ok bool, err error) {
	var last sql.NullFloat64
	err = d.queryRow(ctx, `SELECT last_optimized_at FROM mail_search_maintenance WHERE singleton = 1`).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !last.Valid) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return time.Unix(0, int64(last.Float64*1e9)), true, nil
}
