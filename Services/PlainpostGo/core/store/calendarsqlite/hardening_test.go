package calendarsqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Regression tests for the production-readiness audit's calendar-store items (2026-11-16: STO-2, STO-7, STO-8).

// STO-7: each durable migration is frozen in testdata/calendar-ops-v<N>.sql. The migrations are append-only: an
// in-place edit of an earlier one (which files already at that version never run) fails here. A new version is
// frozen with PLAINPOST_FREEZE_CALENDAR_OPS=1 go test -tags "libsqlite3 sqlite_omit_load_extension" -run
// TestDurableMigrationsAreFrozen ./core/store/calendarsqlite (it writes missing fixtures, never changes one).
func TestDurableMigrationsAreFrozen(t *testing.T) {
	freeze := os.Getenv("PLAINPOST_FREEZE_CALENDAR_OPS") == "1"
	for _, v := range opsVersions() {
		path := filepath.Join("testdata", fmt.Sprintf("calendar-ops-v%d.sql", v))
		got, err := os.ReadFile(path)
		if os.IsNotExist(err) && freeze {
			if err := os.MkdirAll("testdata", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(opsMigrations[v]), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err != nil {
			t.Errorf("durable version %d has no frozen fixture %s (freeze it: PLAINPOST_FREEZE_CALENDAR_OPS=1): %v", v, path, err)
			continue
		}
		if string(got) != opsMigrations[v] {
			t.Errorf("opsMigrations[%d] differs from %s: a shipped migration never changes; add version %d instead", v, path, CalendarOpsSchemaVersion+1)
		}
	}
	if len(opsVersions()) != CalendarOpsSchemaVersion {
		t.Errorf("%d migrations for CalendarOpsSchemaVersion %d", len(opsVersions()), CalendarOpsSchemaVersion)
	}
}

// STO-7: a populated file made with the frozen version-1 DDL comes up to date in place: its rows stay.
func TestAFrozenVersionOneFileComesUpToDate(t *testing.T) {
	requireSQLite(t)
	v1, err := os.ReadFile(filepath.Join("testdata", "calendar-ops-v1.sql"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, store.CalendarFileName)
	raw, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{metaDDL, string(v1), cacheSQL()} {
		if _, err := raw.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	for key, value := range map[string]string{"epoch": testEpoch, "cache_version": strconv.Itoa(CalendarCacheSchemaVersion), "ops_version": "1", "ops_tables": opsTableList(nil)} {
		if _, err := raw.Exec(`INSERT INTO calendar_store_meta(key,value) VALUES(?,?)`, key, value); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := raw.Exec(`INSERT INTO calendar_connections (account_id, id, generation, enabled, provider_kind, endpoint, username, attendee_address, delivery_owner)
		VALUES (?, 'conn-1', 1, 1, 'caldav', 'https://dav.example.test', 'me', 'me@example.test', 'email')`, testAccount.String()); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	d, err := Open(bg, dir, store.Writer, Options{Epoch: testEpoch})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if d.WasReset() {
		t.Fatal("a version-1 file of this epoch was recreated instead of migrated")
	}
	var version string
	if err := d.db.QueryRow(`SELECT value FROM calendar_store_meta WHERE key='ops_version'`).Scan(&version); err != nil || version != strconv.Itoa(CalendarOpsSchemaVersion) {
		t.Fatalf("ops_version = %q, %v", version, err)
	}
	var n int
	if err := d.db.QueryRow(`SELECT count(*) FROM calendar_connections WHERE id='conn-1'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the version-1 connection = %d, %v", n, err)
	}
}

// STO-2: an open that fails for a reason that says nothing about the file moves nothing.
func TestATransientCalendarOpenFailureMovesNothing(t *testing.T) {
	requireSQLite(t)
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-0 file")
	}
	d, dir := openTestWriter(t, Options{})
	seedConnection(t, d, "email")
	_ = d.Close()
	path := filepath.Join(dir, store.CalendarFileName)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if failed, err := Open(bg, dir, store.Writer, Options{Epoch: testEpoch}); err == nil {
		_ = failed.Close()
		t.Fatal("Open succeeded")
	}
	if asides, _ := AsideFiles(path); len(asides) != 0 {
		t.Fatalf("a permission failure moved the calendar aside: %v", asides)
	}
	_ = os.Chmod(path, 0o600)
	reopened, err := Open(bg, dir, store.Writer, Options{Epoch: testEpoch})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if reopened.WasReset() {
		t.Fatal("WasReset after a transient failure")
	}
	if conns, _ := reopened.Connections(bg, testAccount); len(conns) != 1 {
		t.Fatalf("connections = %+v", conns)
	}
}

// STO-8: ResetStore's calendar half checkpoints the file before moving it, so the moved file holds its committed
// rows even without its -wal (here a reader keeps the WAL alive past the writer's close).
func TestAMovedCalendarFileHasItsWALCheckpointedFirst(t *testing.T) {
	requireSQLite(t)
	d, dir := openTestWriter(t, Options{})
	path := filepath.Join(dir, store.CalendarFileName)
	reader, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.QueryRow(`SELECT count(*) FROM sqlite_schema`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	seedConnection(t, d, "email")
	_ = d.Close()
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("the WAL should hold the connection: %v", err)
	}
	carryOverFault = func(string) error { return errors.New("injected") }
	t.Cleanup(func() { carryOverFault = nil })
	reset, err := OpenWriterReset(context.Background(), dir, Options{Epoch: testEpoch})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reset.Close() })
	_ = reader.Close()
	asides, _ := AsideFiles(path)
	if len(asides) != 1 {
		t.Fatalf("asides = %v", asides)
	}
	if info, err := os.Stat(asides[0] + "-wal"); err == nil && info.Size() > 0 {
		t.Fatalf("the moved file's WAL still holds %d bytes", info.Size())
	}
	_ = os.Remove(asides[0] + "-wal")
	_ = os.Remove(asides[0] + "-shm")
	check, err := sql.Open("sqlite3", "file:"+asides[0])
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var n int
	if err := check.QueryRow(`SELECT count(*) FROM calendar_connections`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the moved file without its WAL: connections = %d, %v", n, err)
	}
}
