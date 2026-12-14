//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"regexp"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// metaValue reads one core_store_meta row ("" when absent).
func metaValue(t *testing.T, db *DB, key string) string {
	t.Helper()
	var value string
	rows, err := db.db.Query(`SELECT value FROM core_store_meta WHERE key = ?`, key)
	if err != nil {
		t.Fatalf("core_store_meta %s: %v", key, err)
	}
	defer rows.Close()
	if rows.Next() {
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
	}
	return value
}

// Phase 5 (P5-r0a, decisions 2 and 9): the DDL gives every file a random search cursor key and the search repair
// marker, as it does the epoch. A reader sees the writer's key, and a reset makes a new key with the marker set.
func TestStoreMetaHasSearchCursorKeyAndRepairMarker(t *testing.T) {
	dir := t.TempDir()
	writer := openStore(t, dir, store.Writer)
	key := metaValue(t, writer, "search_cursor_key")
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(key) {
		t.Fatalf("search_cursor_key = %q, want 64 lowercase hex digits", key)
	}
	if got := metaValue(t, writer, "search_repair"); got != "done" {
		t.Fatalf("search_repair = %q, want done", got)
	}
	reader := openStore(t, dir, store.Reader)
	if got := metaValue(t, reader, "search_cursor_key"); got != key {
		t.Fatalf("the reader's key = %q, want the writer's %q", got, key)
	}
	_ = reader.Close()
	_ = writer.Close()

	reset, err := OpenWriterReset(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reset.Close() })
	if got := metaValue(t, reset, "search_cursor_key"); got == key || len(got) != 64 {
		t.Fatalf("after a reset search_cursor_key = %q, want a new key (old %q)", got, key)
	}
	if got := metaValue(t, reset, "search_repair"); got != "done" {
		t.Fatalf("after a reset search_repair = %q, want done", got)
	}
}
