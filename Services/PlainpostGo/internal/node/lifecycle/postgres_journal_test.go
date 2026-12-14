package lifecycle_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPostgresJournalPersistsOnlyMonotonicAuthenticatedCheckpoints(t *testing.T) {
	repository, repositoryURL := liveCleanupJournalRepository(t)
	defer repository.Close()
	journal, err := repository.NewCleanupCheckpointJournal(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if checkpoint, err := journal.Load(); err != nil || checkpoint != nil {
		t.Fatalf("initial Load() = %#v, %v", checkpoint, err)
	}
	capability := cleanupCapability()
	prepared := cleanupCheckpoint(capability, lifecycle.PhasePrepared, [32]byte{})
	phases := []lifecycle.Checkpoint{
		prepared,
		cleanupCheckpoint(capability, lifecycle.PhaseStopped, [32]byte{}),
		cleanupCheckpoint(capability, lifecycle.PhasePurged, [32]byte{7}),
		cleanupCheckpoint(capability, lifecycle.PhaseAcknowledged, [32]byte{7}),
	}
	for _, next := range phases {
		if err := journal.Save(next); err != nil {
			t.Fatalf("Save(%s) = %v", next.Phase, err)
		}
		repository.Close()
		repository = reopenCleanupJournalRepository(t, repositoryURL)
		journal, err = repository.NewCleanupCheckpointJournal(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if checkpoint, loadErr := journal.Load(); loadErr != nil || checkpoint == nil || *checkpoint != next {
			t.Fatalf("Load() after %s repository restart = %#v, %v", next.Phase, checkpoint, loadErr)
		}
	}
	if err := journal.Save(prepared); !errors.Is(err, lifecycle.ErrConflict) {
		t.Fatalf("phase regression Save() = %v, want conflict", err)
	}
	if err := journal.Save(cleanupCheckpoint(capability, lifecycle.PhasePurged, [32]byte{1})); !errors.Is(err, lifecycle.ErrConflict) {
		t.Fatalf("skipped phase Save() = %v, want conflict", err)
	}
	acknowledged := phases[len(phases)-1]
	if checkpoint, err := journal.Load(); err != nil || checkpoint == nil || *checkpoint != acknowledged {
		t.Fatalf("final Load() = %#v, %v; want acknowledged checkpoint", checkpoint, err)
	}
	transplant := acknowledged
	transplant.TargetHandle[0]++
	if err := journal.Save(transplant); !errors.Is(err, lifecycle.ErrConflict) {
		t.Fatalf("handle transplant Save() = %v, want conflict", err)
	}
	transplant = acknowledged
	transplant.Generation++
	if err := journal.Save(transplant); !errors.Is(err, lifecycle.ErrConflict) {
		t.Fatalf("generation transplant Save() = %v, want conflict", err)
	}
	assertCleanupCredentialAbsentFromCheckpoint(t, repositoryURL, capability.Credential)
}

func TestPostgresJournalConcurrentIdenticalPreparedSaveIsOneDurableCheckpoint(t *testing.T) {
	repository, _ := liveCleanupJournalRepository(t)
	defer repository.Close()
	journal, err := repository.NewCleanupCheckpointJournal(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	capability := cleanupCapability()
	prepared := cleanupCheckpoint(capability, lifecycle.PhasePrepared, [32]byte{})
	var group sync.WaitGroup
	errorsCh := make(chan error, 8)
	for range 8 {
		group.Add(1)
		go func() { defer group.Done(); errorsCh <- journal.Save(prepared) }()
	}
	group.Wait()
	close(errorsCh)
	for err := range errorsCh {
		if err != nil {
			t.Fatalf("concurrent Save(prepared) = %v", err)
		}
	}
	if checkpoint, err := journal.Load(); err != nil || checkpoint == nil || *checkpoint != prepared {
		t.Fatalf("Load() after concurrent save = %#v, %v", checkpoint, err)
	}
}

func TestPostgresEraseJournalPersistsExactTransitionsAndRejectsInvalidState(t *testing.T) {
	repository, databaseURL := liveCleanupJournalRepository(t)
	defer repository.Close()
	pool := cleanupJournalPool(t, databaseURL)
	defer pool.Close()
	// The journal runs on the repository's tenant-setting pool, as in
	// production; pool (which bypasses RLS) only tampers with the row.
	journal, err := repository.NewEraseJournal(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	records := eraseRecords()
	for _, record := range records {
		if err := journal.Save(context.Background(), record); err != nil {
			t.Fatalf("save %s: %v", record.Phase, err)
		}
		if got, err := journal.Load(context.Background()); err != nil || got == nil || *got != record {
			t.Fatalf("load %s: %#v %v", record.Phase, got, err)
		}
		if err := journal.Save(context.Background(), record); err != nil {
			t.Fatalf("replay %s: %v", record.Phase, err)
		}
	}
	if err := journal.Save(context.Background(), records[0]); !errors.Is(err, lifecycle.ErrConflict) {
		t.Fatalf("regression: %v", err)
	}
	bad := records[len(records)-1]
	bad.TargetHandle[0]++
	if err := journal.Save(context.Background(), bad); !errors.Is(err, lifecycle.ErrConflict) {
		t.Fatalf("transplant: %v", err)
	}
	bad = records[0]
	bad.Generation = ^uint64(0)
	if err := journal.Save(context.Background(), bad); !errors.Is(err, lifecycle.ErrConflict) {
		t.Fatalf("out of range generation: %v", err)
	}
	if _, err := pool.Exec(context.Background(), "UPDATE node_erase_journal SET authentication_tag=set_byte(authentication_tag,0,7) WHERE singleton"); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Load(context.Background()); err != nil {
		t.Fatalf("journal storage incorrectly authenticates records: %v", err)
	}
}

func eraseRecords() []lifecycle.EraseRecord {
	base := lifecycle.EraseRecord{Version: 1, TargetHandle: [32]byte{9}, Generation: 3, AuthenticationTag: [32]byte{1}}
	values := make([]lifecycle.EraseRecord, 8)
	values[0] = base
	values[0].Phase = lifecycle.ErasePhasePrepared
	values[1] = base
	values[1].Phase = lifecycle.ErasePhaseWritersStopped
	values[2] = base
	values[2].Phase = lifecycle.ErasePhaseAttachmentsPurged
	values[3] = base
	values[3].Phase = lifecycle.ErasePhaseDatabasePurged
	values[3].RepositoryDigest = [32]byte{2}
	values[4] = values[3]
	values[4].Phase = lifecycle.ErasePhaseSecretsPurged
	values[5] = values[4]
	values[5].Phase = lifecycle.ErasePhaseBackupsPurged
	values[5].ResultDigest = [32]byte{3}
	values[5].OperatorAction = true
	values[6] = values[5]
	values[6].Phase = lifecycle.ErasePhaseReceiptWritten
	values[7] = values[6]
	values[7].Phase = lifecycle.ErasePhaseAcknowledged
	values[7].OuterResultDigest = [32]byte{4}
	return values
}

func TestPostgresJournalLiveFailClosedCorruptionStaleAndDependencyMatrix(t *testing.T) {
	t.Run("closed dependency is unavailable", func(t *testing.T) {
		repository, _ := liveCleanupJournalRepository(t)
		journal, err := repository.NewCleanupCheckpointJournal(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		repository.Close()
		if err := journal.Save(cleanupCheckpoint(cleanupCapability(), lifecycle.PhasePrepared, [32]byte{})); !errors.Is(err, lifecycle.ErrUnavailable) {
			t.Fatalf("Save(closed dependency) = %v, want unavailable", err)
		}
	})
	t.Run("malformed row fails closed without mutation", func(t *testing.T) {
		repository, databaseURL := liveCleanupJournalRepository(t)
		defer repository.Close()
		pool := cleanupJournalPool(t, databaseURL)
		defer pool.Close()
		capability := cleanupCapability()
		if _, err := pool.Exec(context.Background(), `INSERT INTO node_cleanup_checkpoint
            (singleton,version,target_handle,deletion_generation,phase,result_digest,authentication_tag)
            VALUES(TRUE,1,$1,$2,'prepared',$3,$3)`, capability.TargetHandle[:], int64(capability.Generation), make([]byte, 32)); err != nil {
			t.Fatal(err)
		}
		before := checkpointTimestamp(t, pool)
		journal, _ := repository.NewCleanupCheckpointJournal(context.Background())
		if _, err := journal.Load(); !errors.Is(err, lifecycle.ErrConflict) {
			t.Fatalf("Load(malformed) = %v, want conflict", err)
		}
		if after := checkpointTimestamp(t, pool); !after.Equal(before) {
			t.Fatal("malformed checkpoint load mutated the durable row")
		}
	})
	t.Run("authentication corruption fails gate before central or managed mutation", func(t *testing.T) {
		repository, databaseURL := liveCleanupJournalRepository(t)
		defer repository.Close()
		pool := cleanupJournalPool(t, databaseURL)
		defer pool.Close()
		journal, _ := repository.NewCleanupCheckpointJournal(context.Background())
		capability := cleanupCapability()
		if err := journal.Save(cleanupCheckpoint(capability, lifecycle.PhasePrepared, [32]byte{})); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(context.Background(), "UPDATE node_cleanup_checkpoint SET authentication_tag=set_byte(authentication_tag,1,get_byte(authentication_tag,1)#1) WHERE singleton=TRUE"); err != nil {
			t.Fatal(err)
		}
		before := checkpointTimestamp(t, pool)
		central := &checkpointCentral{}
		managed := &checkpointManaged{}
		gate, err := lifecycle.NewRestoreGate(journal, managed, central)
		if err != nil {
			t.Fatal(err)
		}
		if err := gate.CheckBeforeReady(context.Background(), capability); !errors.Is(err, lifecycle.ErrConflict) {
			t.Fatalf("CheckBeforeReady(authentication corruption) = %v, want conflict", err)
		}
		if central.checks != 0 || managed.stops != 0 || managed.purges != 0 {
			t.Fatalf("authentication corruption touched dependencies: checks=%d stops=%d purges=%d", central.checks, managed.stops, managed.purges)
		}
		if after := checkpointTimestamp(t, pool); !after.Equal(before) {
			t.Fatal("authentication corruption check mutated the durable row")
		}
	})
	t.Run("stale restored checkpoint remains unavailable without mutation", func(t *testing.T) {
		repository, databaseURL := liveCleanupJournalRepository(t)
		defer repository.Close()
		pool := cleanupJournalPool(t, databaseURL)
		defer pool.Close()
		journal, _ := repository.NewCleanupCheckpointJournal(context.Background())
		capability := cleanupCapability()
		stopping := &checkpointManaged{stopErr: errors.New("injected stop failure")}
		gate, err := lifecycle.NewRestoreGate(journal, stopping, &checkpointCentral{found: true, directive: lifecycle.Directive{Generation: capability.Generation, Status: lifecycle.StatusPending}})
		if err != nil {
			t.Fatal(err)
		}
		if err := gate.CheckBeforeReady(context.Background(), capability); !errors.Is(err, lifecycle.ErrErasurePending) {
			t.Fatalf("CheckBeforeReady(seed stale checkpoint) = %v, want pending", err)
		}
		before := checkpointTimestamp(t, pool)
		clean := &checkpointCentral{}
		gate, err = lifecycle.NewRestoreGate(journal, &checkpointManaged{}, clean)
		if err != nil {
			t.Fatal(err)
		}
		if err := gate.CheckBeforeReady(context.Background(), capability); !errors.Is(err, lifecycle.ErrErasurePending) {
			t.Fatalf("CheckBeforeReady(stale restored checkpoint) = %v, want pending", err)
		}
		if clean.checks != 1 {
			t.Fatalf("stale checkpoint central checks = %d, want one exact revalidation", clean.checks)
		}
		if after := checkpointTimestamp(t, pool); !after.Equal(before) {
			t.Fatal("stale checkpoint check mutated the durable row")
		}
	})
}

type checkpointCentral struct {
	directive lifecycle.Directive
	found     bool
	err       error
	checks    int
}

func (central *checkpointCentral) Check(context.Context, lifecycle.Capability) (lifecycle.Directive, bool, error) {
	central.checks++
	return central.directive, central.found, central.err
}
func (*checkpointCentral) Acknowledge(context.Context, lifecycle.Capability, [32]byte) error {
	return nil
}

type checkpointManaged struct {
	stopErr       error
	purgeErr      error
	stops, purges int
}

func (managed *checkpointManaged) Stop(context.Context) error {
	managed.stops++
	return managed.stopErr
}
func (managed *checkpointManaged) Purge(context.Context) ([32]byte, error) {
	managed.purges++
	return [32]byte{1}, managed.purgeErr
}

func cleanupJournalPool(t *testing.T, databaseURL string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

func checkpointTimestamp(t *testing.T, pool *pgxpool.Pool) time.Time {
	t.Helper()
	var value time.Time
	if err := pool.QueryRow(context.Background(), "SELECT updated_at FROM node_cleanup_checkpoint WHERE singleton=TRUE").Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func cleanupCapability() lifecycle.Capability {
	return lifecycle.Capability{TargetHandle: [32]byte{1}, Credential: [32]byte{2}, Generation: 4}
}

func cleanupCheckpoint(capability lifecycle.Capability, phase lifecycle.Phase, digest [32]byte) lifecycle.Checkpoint {
	checkpoint := lifecycle.Checkpoint{Version: 1, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: phase, ResultDigest: digest}
	checkpoint.AuthenticationTag[0] = 1
	return checkpoint
}

func liveCleanupJournalRepository(t *testing.T) (*nodepostgres.Repository, string) {
	t.Helper()
	baseURL := os.Getenv("TEST_POSTGRES_URL")
	if baseURL == "" {
		t.Skip("TEST_POSTGRES_URL is required for PostgreSQL journal tests")
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("cleanup_journal_%s_%x", strings.ReplaceAll(t.Name(), "/", "_"), time.Now().UnixNano())
	schema = strings.ToLower(strings.ReplaceAll(schema, "-", "_"))
	if len(schema) > 60 {
		suffix := schema[len(schema)-13:]
		schema = schema[:60-len(suffix)] + suffix
	}
	pool, err := pgxpool.New(context.Background(), baseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	repository, err := nodepostgres.Open(context.Background(), parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	if err := repository.Migrate(context.Background()); err != nil {
		repository.Close()
		t.Fatal(err)
	}
	return repository, parsed.String()
}

func reopenCleanupJournalRepository(t *testing.T, databaseURL string) *nodepostgres.Repository {
	t.Helper()
	repository, err := nodepostgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	if err := repository.Migrate(context.Background()); err != nil {
		repository.Close()
		t.Fatal(err)
	}
	return repository
}

// The cleanup checkpoint has no credential column. This count-only owner
// scans every retained representation and deliberately contaminates a rolled
// back transaction so the scanner itself cannot silently become a no-op.
func assertCleanupCredentialAbsentFromCheckpoint(t *testing.T, databaseURL string, credential [32]byte) {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	byteaSinks := `SELECT count(*) FROM node_cleanup_checkpoint WHERE position($1::bytea IN target_handle)>0 OR position($1::bytea IN result_digest)>0 OR position($1::bytea IN authentication_tag)>0`
	representations := []struct {
		name  string
		value []byte
		query string
	}{
		{"raw", credential[:], byteaSinks},
		{"base64url", []byte(base64.RawURLEncoding.EncodeToString(credential[:])), byteaSinks},
		{"Base64", []byte(base64.StdEncoding.EncodeToString(credential[:])), byteaSinks},
		{"hex", []byte(fmt.Sprintf("%x", credential)), byteaSinks},
	}
	for _, representation := range representations {
		var matches int
		if err := pool.QueryRow(context.Background(), representation.query, representation.value).Scan(&matches); err != nil || matches != 0 {
			t.Fatalf("checkpoint %s credential scan count=%d query_failed=%t", representation.name, matches, err != nil)
		}
	}
	for _, representation := range representations {
		tx, err := pool.Begin(context.Background())
		if err != nil {
			t.Fatalf("checkpoint %s contamination transaction failed", representation.name)
		}
		if _, err := tx.Exec(context.Background(), "ALTER TABLE node_cleanup_checkpoint DROP CONSTRAINT node_cleanup_checkpoint_target_handle_check"); err != nil {
			_ = tx.Rollback(context.Background())
			t.Fatalf("checkpoint %s contamination constraint setup failed", representation.name)
		}
		if _, err := tx.Exec(context.Background(), "UPDATE node_cleanup_checkpoint SET target_handle=$1 WHERE singleton=TRUE", representation.value); err != nil {
			_ = tx.Rollback(context.Background())
			t.Fatalf("checkpoint %s contamination write failed", representation.name)
		}
		var matches int
		if err := tx.QueryRow(context.Background(), representation.query, representation.value).Scan(&matches); err != nil || matches != 1 {
			_ = tx.Rollback(context.Background())
			t.Fatalf("checkpoint %s contamination count=%d query_failed=%t", representation.name, matches, err != nil)
		}
		if err := tx.Rollback(context.Background()); err != nil {
			t.Fatalf("checkpoint %s contamination rollback failed", representation.name)
		}
		if err := pool.QueryRow(context.Background(), representation.query, representation.value).Scan(&matches); err != nil || matches != 0 {
			t.Fatalf("checkpoint %s contamination rollback count=%d query_failed=%t", representation.name, matches, err != nil)
		}
	}
}

// TestPostgresJournalSaveStaysInItsTenant: a multi-mode repository
// whose role bypasses RLS (the superuser test role) advances one tenant's
// checkpoint without touching another tenant's.
func TestPostgresJournalSaveStaysInItsTenant(t *testing.T) {
	single, databaseURL := liveCleanupJournalRepository(t)
	single.Close()
	pool := cleanupJournalPool(t, databaseURL)
	defer pool.Close()
	// Single-mode Migrate created the installation tenant; a multi-mode
	// database holds none.
	deleteInstallationTenant(t, pool)
	repository, err := nodepostgres.OpenTenancy(context.Background(), databaseURL, tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	defer repository.Close()
	capability := cleanupCapability()
	journals := map[string]lifecycle.Journal{}
	for _, host := range []string{"a.tail0000.ts.net", "b.tail0000.ts.net"} {
		origin, err := tenant.CanonicalOrigin(host)
		if err != nil {
			t.Fatal(err)
		}
		record, err := repository.CreateTenant(context.Background(), origin)
		if err != nil {
			t.Fatal(err)
		}
		journal, err := repository.NewCleanupCheckpointJournal(tenant.WithID(context.Background(), record.ID))
		if err != nil {
			t.Fatal(err)
		}
		if err := journal.Save(cleanupCheckpoint(capability, lifecycle.PhasePrepared, [32]byte{})); err != nil {
			t.Fatalf("%s Save(prepared) = %v", host, err)
		}
		journals[host] = journal
	}
	stopped := cleanupCheckpoint(capability, lifecycle.PhaseStopped, [32]byte{})
	if err := journals["a.tail0000.ts.net"].Save(stopped); err != nil {
		t.Fatalf("A Save(stopped) = %v", err)
	}
	if checkpoint, err := journals["b.tail0000.ts.net"].Load(); err != nil || checkpoint == nil || checkpoint.Phase != lifecycle.PhasePrepared {
		t.Fatalf("B Load() after A advanced = %#v, %v; want B still prepared", checkpoint, err)
	}
	if checkpoint, err := journals["a.tail0000.ts.net"].Load(); err != nil || checkpoint == nil || *checkpoint != stopped {
		t.Fatalf("A Load() = %#v, %v; want stopped", checkpoint, err)
	}
}

// TestPostgresEraseJournalSaveStaysInItsTenant: a multi-mode repository
// whose role bypasses RLS (the superuser test role) advances one tenant's
// erase journal without touching another tenant's.
func TestPostgresEraseJournalSaveStaysInItsTenant(t *testing.T) {
	single, databaseURL := liveCleanupJournalRepository(t)
	single.Close()
	pool := cleanupJournalPool(t, databaseURL)
	defer pool.Close()
	// Single-mode Migrate created the installation tenant; a multi-mode
	// database holds none.
	deleteInstallationTenant(t, pool)
	repository, err := nodepostgres.OpenTenancy(context.Background(), databaseURL, tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	defer repository.Close()
	records := eraseRecords()
	journals := map[string]lifecycle.EraseJournal{}
	contexts := map[string]context.Context{}
	for _, host := range []string{"a.tail0000.ts.net", "b.tail0000.ts.net"} {
		origin, err := tenant.CanonicalOrigin(host)
		if err != nil {
			t.Fatal(err)
		}
		record, err := repository.CreateTenant(context.Background(), origin)
		if err != nil {
			t.Fatal(err)
		}
		ctx := tenant.WithID(context.Background(), record.ID)
		journal, err := repository.NewEraseJournal(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := journal.Save(ctx, records[0]); err != nil {
			t.Fatalf("%s Save(%s) = %v", host, records[0].Phase, err)
		}
		journals[host], contexts[host] = journal, ctx
	}
	var rows int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_erase_journal").Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("erase journal rows = %d, %v; want one per tenant", rows, err)
	}
	a, b := "a.tail0000.ts.net", "b.tail0000.ts.net"
	if err := journals[a].Save(contexts[a], records[1]); err != nil {
		t.Fatalf("A Save(%s) = %v", records[1].Phase, err)
	}
	if got, err := journals[b].Load(contexts[b]); err != nil || got == nil || *got != records[0] {
		t.Fatalf("B Load() after A advanced = %#v, %v; want B still %s", got, err, records[0].Phase)
	}
	if got, err := journals[a].Load(contexts[a]); err != nil || got == nil || *got != records[1] {
		t.Fatalf("A Load() = %#v, %v; want %s", got, err, records[1].Phase)
	}
}

// testContentKeys is the package tests' one content key provider: every
// repository a test opens seals under it.
var testContentKeys = tenantkeystest.NewEphemeral()

// deleteInstallationTenant deletes the installation tenant row, which the
// node_tenants_keep_installation trigger (0079) refuses: it is disabled by
// name around the delete and enabled again.
func deleteInstallationTenant(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	for _, statement := range []string{
		"ALTER TABLE node_tenants DISABLE TRIGGER node_tenants_keep_installation",
		"DELETE FROM node_tenants",
		"ALTER TABLE node_tenants ENABLE TRIGGER node_tenants_keep_installation",
	} {
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
}
