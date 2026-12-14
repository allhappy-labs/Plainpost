package postgres

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	nodeconfig "github.com/allhappy-labs/plainpost/services/internal/node/config"
)

// withMigrationLockTimeout runs the test with each migration's lock wait set
// to timeout, attempts tries per migration and backoff before the second.
func withMigrationLockTimeout(t *testing.T, timeout time.Duration, attempts int, backoff time.Duration) {
	t.Helper()
	previous := databaseTimeouts.Load()
	savedAttempts, savedBackoff := migrationLockAttempts, migrationLockBackoff
	timeouts := nodeconfig.DefaultDatabaseTimeouts()
	timeouts.MigrationLock = timeout
	SetDatabaseTimeouts(timeouts)
	migrationLockAttempts, migrationLockBackoff = attempts, backoff
	t.Cleanup(func() {
		databaseTimeouts.Store(previous)
		migrationLockAttempts, migrationLockBackoff = savedAttempts, savedBackoff
	})
}

// holdAccessShare opens a transaction that reads node_accounts and keeps it
// open, as a long export or a slow request does, until the returned release.
func holdAccessShare(t *testing.T, repository *Repository) func() {
	t.Helper()
	ctx := context.Background()
	tx, err := repository.raw.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SELECT count(*) FROM node_accounts"); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release := func() { once.Do(func() { _ = tx.Rollback(ctx) }) }
	t.Cleanup(release)
	return release
}

func ledgerEntries(t *testing.T, repository *Repository) int {
	t.Helper()
	var count int
	if err := repository.raw.QueryRow(context.Background(), "SELECT count(*) FROM node_schema_migrations").Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// A migration that cannot get its lock gives up after its bounded tries,
// and while it waits a plain reader of the table is held back only for one
// lock wait, not for the long transaction's life (PG-2).
func TestLiveMigrationLockTimeoutBoundsTheQueueAndGivesUp(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	embedded, extended := ledgerSets(t, "ALTER TABLE node_accounts ADD COLUMN zz_probe INT;")
	migrateLiveSet(t, repository, embedded)
	withMigrationLockTimeout(t, 200*time.Millisecond, 3, 50*time.Millisecond)
	release := holdAccessShare(t, repository)
	defer release()

	readers := make(chan time.Duration, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		started := time.Now()
		var count int
		_ = repository.raw.QueryRow(ctx, "SELECT count(*) FROM node_accounts").Scan(&count)
		readers <- time.Since(started)
	}()
	started := time.Now()
	err := repository.migrateNodeSet(ctx, extended)
	if !isLockTimeout(err) {
		t.Fatalf("migrate behind a long transaction = %v, want a lock timeout", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("migrate gave up after %s", elapsed)
	}
	if waited := <-readers; waited > 2*time.Second {
		t.Fatalf("a reader queued behind the migration for %s", waited)
	}
	if got := ledgerEntries(t, repository); got != len(embedded) {
		t.Fatalf("ledger entries = %d, want %d (nothing applied)", got, len(embedded))
	}
	// The migration connection went back to the pool with its timeouts.
	var statement string
	if err := repository.raw.QueryRow(ctx, "SELECT current_setting('statement_timeout')").Scan(&statement); err != nil || statement == "0" {
		t.Fatalf("pooled statement_timeout = %q, %v", statement, err)
	}
}

// A lock wait that times out is retried, and the migration applies once the
// long transaction ends.
func TestLiveMigrationRetriesALockTimeoutAndApplies(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	embedded, extended := ledgerSets(t, "ALTER TABLE node_accounts ADD COLUMN zz_probe INT;")
	migrateLiveSet(t, repository, embedded)
	withMigrationLockTimeout(t, 200*time.Millisecond, 5, 100*time.Millisecond)
	release := holdAccessShare(t, repository)
	time.AfterFunc(350*time.Millisecond, release)
	if err := repository.migrateNodeSet(ctx, extended); err != nil {
		t.Fatalf("migrate after the transaction ended = %v", err)
	}
	if got := ledgerEntries(t, repository); got != len(extended) {
		t.Fatalf("ledger entries = %d, want %d", got, len(extended))
	}
	var exists bool
	if err := repository.raw.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='node_accounts' AND column_name='zz_probe')").Scan(&exists); err != nil || !exists {
		t.Fatalf("column applied = %t, %v", exists, err)
	}
}

// A no-transaction migration runs CREATE INDEX CONCURRENTLY (refused inside
// a transaction), is recorded with its expand flag, and an N+1 binary reads
// the schema as ready.
func TestLiveNoTransactionMigrationBuildsAnIndexConcurrently(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	embedded, extended := ledgerSets(t, `-- plainpost:expand
-- plainpost:no-transaction
DROP INDEX CONCURRENTLY IF EXISTS node_accounts_zz_probe;
CREATE INDEX CONCURRENTLY node_accounts_zz_probe
  ON node_accounts(id);
`)
	if !extended[len(extended)-1].noTransaction || !extended[len(extended)-1].expand {
		t.Fatal("the probe migration's header was not read")
	}
	migrateLiveSet(t, repository, extended)
	var valid bool
	if err := repository.raw.QueryRow(ctx, "SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass('node_accounts_zz_probe')").Scan(&valid); err != nil || !valid {
		t.Fatalf("concurrent index valid = %t, %v", valid, err)
	}
	var expand bool
	if err := repository.raw.QueryRow(ctx, "SELECT expand FROM node_schema_migrations WHERE version=$1", len(extended)).Scan(&expand); err != nil || !expand {
		t.Fatalf("ledger expand = %t, %v", expand, err)
	}
	if err := repository.migrateNodeSet(ctx, extended); err != nil {
		t.Fatalf("second migrate = %v", err)
	}
	if err := validateNodeMigrations(ctx, repository.raw, embedded); err != nil {
		t.Fatalf("N binary on the N+1 expand schema = %v", err)
	}
	if got := ledgerEntries(t, repository); got != len(extended) {
		t.Fatalf("ledger entries = %d, want %d", got, len(extended))
	}
}

// Several processes migrating one schema at once (Nodes starting together,
// or a migrator and a Node) serialize on the migration lock: each succeeds
// and every migration is applied once (PG-6).
func TestLiveConcurrentMigrateOnOneSchema(t *testing.T) {
	first, schema := liveSchema(t)
	ctx := context.Background()
	repositories := []*Repository{first}
	for range 3 {
		repository, err := openSchema(ctx, os.Getenv("TEST_POSTGRES_URL"), schema)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(repository.Close)
		repositories = append(repositories, repository)
	}
	errs := make(chan error, len(repositories))
	var start sync.WaitGroup
	start.Add(1)
	for _, repository := range repositories {
		go func() {
			start.Wait()
			errs <- repository.Migrate(ctx)
		}()
	}
	start.Done()
	for range repositories {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent Migrate = %v", err)
		}
	}
	migrations, err := embeddedMigrationSet()
	if err != nil {
		t.Fatal(err)
	}
	if got := ledgerEntries(t, first); got != len(migrations) {
		t.Fatalf("ledger entries = %d, want %d", got, len(migrations))
	}
	for _, repository := range repositories {
		if err := repository.Ready(ctx); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Ready = %v", err)
		}
	}
}
