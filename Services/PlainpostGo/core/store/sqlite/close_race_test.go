//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// closeRaceIterations is how many cancel → Close → reset-reopen rounds TestCloseWaitsForCancelledWrites runs
// (PLAINPOST_CLOSE_RACE_ITERATIONS overrides it, to measure a rate).
func closeRaceIterations() int {
	if n, err := strconv.Atoi(os.Getenv("PLAINPOST_CLOSE_RACE_ITERATIONS")); err == nil && n > 0 {
		return n
	}
	return 20
}

// The store-close race (P7-a1 review): a write transaction running on a context that's cancelled as the store
// closes is rolled back by database/sql on its own goroutine, which closes that connection after (*sql.DB).Close
// returns. A writer reopening with a reset at once moved the file and its -wal/-shm aside under that connection;
// when it finally closed, SQLite deleted its sidecars by their original names, the new file's -shm among them,
// and the new writer's first read failed with "disk I/O error". Close now returns only once every connection is
// closed (and the writer lock is released only then).
//
// The property is that Close waits, not how fast that connection closes: its last close checkpoints the large WAL,
// which on a loaded machine (the race run of the whole core) takes seconds and once outlasted CloseTimeout. So the
// test lifts the bound (0: Close waits as long as it takes; go test's -timeout catches a hang). The bound has its
// own test below.
func TestCloseWaitsForCancelledWrites(t *testing.T) {
	requireSQLite(t)
	saved := CloseTimeout
	CloseTimeout = 0
	t.Cleanup(func() { CloseTimeout = saved })
	dir := t.TempDir()
	iterations := closeRaceIterations()
	failures := 0
	for i := 0; i < iterations; i++ {
		db, err := OpenWriterReset(context.Background(), dir)
		if err != nil {
			t.Fatalf("round %d: open: %v", i, err)
		}
		if err := closeDuringCancelledWrite(db); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		if stats := db.db.Stats(); stats.OpenConnections != 0 {
			t.Fatalf("round %d: Close returned with %d connections open", i, stats.OpenConnections)
		}
		reopened, err := OpenWriterReset(context.Background(), dir)
		if err != nil {
			t.Fatalf("round %d: reopen: %v", i, err)
		}
		if err := useStore(reopened); err != nil {
			failures++
			t.Logf("round %d: the reopened store: %v", i, err)
		}
		if err := reopened.Close(); err != nil {
			t.Fatalf("round %d: close the reopened store: %v", i, err)
		}
		// Each round's held file would otherwise pile up (the reset holds the previous file aside).
		held, _ := HeldFiles(reopened.Path())
		for _, file := range held {
			_ = removeDatabaseFiles(file)
		}
	}
	t.Logf("%d of %d reopened stores failed", failures, iterations)
	if failures > 0 {
		t.Fatalf("%d of %d reopened stores failed (a connection outlived Close)", failures, iterations)
	}
}

// closeDuringCancelledWrite starts a large write transaction on a context, cancels it while the transaction is
// open, and closes db at once, as the core does when it stops.
func closeDuringCancelledWrite(db *DB) error {
	// A large committed WAL that isn't checkpointed: the connection's last close checkpoints it, which keeps that
	// close (the window the race needs) open for milliseconds.
	if _, err := db.db.Exec(`PRAGMA wal_autocheckpoint = 0`); err != nil {
		return err
	}
	if _, err := db.db.Exec(`CREATE TABLE close_race_committed(x BLOB)`); err != nil {
		return err
	}
	if _, err := db.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 8000)
		INSERT INTO close_race_committed SELECT randomblob(1024) FROM n`); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tx, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE close_race(x BLOB)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 4000)
		INSERT INTO close_race SELECT randomblob(512) FROM n`); err != nil {
		return err
	}
	cancel() // database/sql rolls the transaction back, and closes its connection, on its own goroutine
	return db.Close()
}

// useStore reads and writes the store the way a reopened core first does.
func useStore(db *DB) error {
	ctx := context.Background()
	if _, _, err := schemaState(ctx, db.db); err != nil {
		return err
	}
	if _, err := db.db.ExecContext(ctx, `CREATE TABLE close_race_after(x)`); err != nil {
		return err
	}
	if _, err := db.db.ExecContext(ctx, `INSERT INTO close_race_after VALUES (1)`); err != nil {
		return err
	}
	var n int
	if err := db.db.QueryRowContext(ctx, `SELECT count(*) FROM close_race_after`).Scan(&n); err != nil {
		return err
	}
	// The core's reads go through a read-only connection, which can't recreate a -shm deleted under it.
	reader, err := openSQL(db.Path(), store.Reader)
	if err != nil {
		return err
	}
	defer reader.Close()
	return reader.QueryRowContext(ctx, `SELECT count(*) FROM close_race_after`).Scan(&n)
}

// Close can't hang: a connection that stays open past CloseTimeout fails Close (every caller's), and the writer
// lock stays held until it closes, so a reopen meanwhile is refused (ErrWriterLocked) rather than moving the file
// under it. Once it closes, the lock is released.
func TestCloseIsBoundedAndKeepsTheLockWhileAConnectionStaysOpen(t *testing.T) {
	requireSQLite(t)
	saved := CloseTimeout
	CloseTimeout = 50 * time.Millisecond
	t.Cleanup(func() { CloseTimeout = saved })
	dir := t.TempDir()
	db, err := Open(context.Background(), dir, store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	held, err := db.db.Conn(context.Background()) // a connection nobody gives back yet
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = db.Close() }()
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close took %v with a 50ms bound", elapsed)
	}
	for i, err := range errs {
		if !errors.Is(err, errConnectionsOpen) {
			t.Fatalf("Close %d = %v, want the connections-open error", i, err)
		}
	}
	if _, err := OpenWriterReset(context.Background(), dir); !errors.Is(err, ErrWriterLocked) {
		t.Fatalf("a reset reopen while the connection is open = %v, want ErrWriterLocked", err)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		reopened, err := OpenWriterReset(context.Background(), dir)
		if err == nil {
			if err := useStore(reopened); err != nil {
				t.Fatalf("the reopened store: %v", err)
			}
			if err := reopened.Close(); err != nil {
				t.Fatal(err)
			}
			return
		}
		if !errors.Is(err, ErrWriterLocked) || time.Now().After(deadline) {
			t.Fatalf("reopen after the connection closed: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}
