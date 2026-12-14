package postgres

import (
	"context"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

// ledgerSets returns the embedded migration set and a copy extended with one
// further migration whose body is given.
func ledgerSets(t *testing.T, extra string) (embedded, extended []nodeMigration) {
	t.Helper()
	embedded, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	files := fstest.MapFS{}
	for _, migration := range embedded {
		files["migrations/"+migration.name] = &fstest.MapFile{Data: migration.contents}
	}
	files[fmt.Sprintf("migrations/%04d_x.sql", len(embedded)+1)] = &fstest.MapFile{Data: []byte(extra)}
	extended, err = loadNodeMigrations(fs.FS(files), "migrations")
	if err != nil {
		t.Fatal(err)
	}
	return embedded, extended
}

func migrateLiveSet(t *testing.T, repository *Repository, migrations []nodeMigration) {
	t.Helper()
	if err := repository.migrateNodeSet(context.Background(), migrations); err != nil {
		t.Fatal(err)
	}
}

func TestLiveReadyAcceptsNewerExpandMigrations(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	embedded, extended := ledgerSets(t, "-- plainpost:expand\nCREATE TABLE node_x_probe(id INT);")
	// 0070 has no expand header; the extra migration has one.
	if !extended[len(extended)-1].expand || embedded[tenantMigrationVersion-1].expand {
		t.Fatal("expand header was not detected exactly on the extra migration")
	}
	migrateLiveSet(t, repository, extended)
	if err := validateNodeMigrations(ctx, repository.pool, embedded); err != nil {
		t.Fatalf("validateNodeMigrations() = %v, want nil for N+1 expand", err)
	}
	if err := repository.migrateNodeSet(ctx, embedded); err != nil {
		t.Fatalf("Migrate over N+1 expand = %v, want nil", err)
	}
	if err := repository.Ready(ctx); err != nil {
		t.Fatalf("Ready() = %v", err)
	}
	connection, err := repository.raw.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	if err := upgradeLegacyNodeLedger(ctx, connection, embedded); err != nil {
		t.Fatalf("upgradeLegacyNodeLedger() = %v, want nil for N+1 expand", err)
	}
	var count int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_schema_migrations").Scan(&count); err != nil || count != len(extended) {
		t.Fatalf("ledger entries = %d, %v; Migrate must apply nothing and keep %d", count, err, len(extended))
	}
}

func TestLiveReadyRefusesNewerContractMigration(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	embedded, extended := ledgerSets(t, "CREATE TABLE node_x_probe(id INT);")
	migrateLiveSet(t, repository, extended)
	err := validateNodeMigrations(ctx, repository.pool, embedded)
	if err == nil || err.Error() != "node database schema is ahead of embedded migrations" {
		t.Fatalf("validateNodeMigrations() = %v, want ahead-of-embedded refusal", err)
	}
	if err := repository.migrateNodeSet(ctx, embedded); err == nil || !strings.Contains(err.Error(), "ahead of embedded migrations") {
		t.Fatalf("Migrate over N+1 contract = %v, want refusal", err)
	}
	if err := repository.Ready(ctx); err == nil {
		t.Fatal("Ready() accepted a newer contract migration")
	}
}

func TestLiveReadyRefusesDriftEvenWhenNewer(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	embedded, extended := ledgerSets(t, "-- plainpost:expand\nCREATE TABLE node_x_probe(id INT);")
	migrateLiveSet(t, repository, extended)
	if _, err := repository.pool.Exec(ctx, "UPDATE node_schema_migrations SET checksum='\\x00' WHERE version=3"); err != nil {
		t.Fatal(err)
	}
	err := validateNodeMigrations(ctx, repository.pool, embedded)
	if err == nil || err.Error() != "node migration drift at version 3" {
		t.Fatalf("validateNodeMigrations() = %v, want drift at version 3", err)
	}
}

func TestLiveReadyRefusesNonContiguousExpandGap(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	embedded, extended := ledgerSets(t, "-- plainpost:expand\nCREATE TABLE node_x_probe(id INT);")
	migrateLiveSet(t, repository, extended)
	if _, err := repository.pool.Exec(ctx, "UPDATE node_schema_migrations SET version=version+1 WHERE version=$1", len(extended)); err != nil {
		t.Fatal(err)
	}
	if err := validateNodeMigrations(ctx, repository.pool, embedded); err == nil {
		t.Fatal("validateNodeMigrations() accepted a gap before the expand entry")
	}
}

func TestLegacyLedgerGainsExpandColumn(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, "CREATE TABLE node_schema_migrations(version INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if err := ensureNodeLedgerColumns(ctx, repository.pool); err != nil {
		t.Fatal(err)
	}
	if err := ensureNodeLedgerColumns(ctx, repository.pool); err != nil {
		t.Fatalf("second ensure = %v", err)
	}
	var nullable, defaultValue string
	if err := repository.pool.QueryRow(ctx, "SELECT is_nullable, column_default FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='node_schema_migrations' AND column_name='expand'").Scan(&nullable, &defaultValue); err != nil {
		t.Fatal(err)
	}
	if nullable != "NO" || defaultValue != "false" {
		t.Fatalf("expand column nullable=%s default=%s, want NOT NULL DEFAULT false", nullable, defaultValue)
	}
}

func TestLiveAdmissionReadyReusesOnlyAPass(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	embedded, _ := ledgerSets(t, "-- plainpost:expand\nSELECT 1;")
	migrateLiveSet(t, repository, embedded)
	if err := repository.AdmissionReady(ctx); err != nil {
		t.Fatalf("AdmissionReady() = %v", err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_schema_migrations SET checksum='\\x00' WHERE version=3"); err != nil {
		t.Fatal(err)
	}
	if err := repository.Ready(ctx); err == nil {
		t.Fatal("Ready() accepted ledger drift")
	}
	if err := repository.AdmissionReady(ctx); err != nil {
		t.Fatalf("AdmissionReady() within its reuse = %v, want the reused pass", err)
	}
	repository.admissionReadyUntil.Store(1)
	if err := repository.AdmissionReady(ctx); err == nil {
		t.Fatal("AdmissionReady() after the reuse accepted ledger drift")
	}
	if repository.admissionReadyUntil.Load() != 0 {
		t.Fatal("a failed check was kept for reuse")
	}
}
