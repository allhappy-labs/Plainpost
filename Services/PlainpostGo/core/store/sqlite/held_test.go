//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Reset Mail Storage (R4-F4): OpenWriterReset holds the old file aside, an open never carries a held file, and
// CarryOverHeld copies its user content over what the host imported meanwhile (the held row wins a key conflict),
// then deletes it.
func TestResetHoldsTheFileUntilCarryOverHeld(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, store.FileName)
	old := openStore(t, dir, store.Writer)
	mustExec(t, old.db, `INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category) VALUES ('m1', 'acc', 'a@example.com', 'S', 'p', 'primary')`)
	mustExec(t, old.db, `INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('d1', '{"body":"newest"}', 'acc', 'account')`)
	mustExec(t, old.db, `INSERT INTO send_requests (id, payload_json) VALUES ('s1', '{"status":"pending"}')`)
	_ = old.Close()

	db, err := OpenWriterReset(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !db.WasReset() {
		t.Fatal("WasReset = false")
	}
	held, _ := HeldFiles(path)
	if asides, _ := AsideFiles(path); len(held) != 1 || len(asides) != 0 {
		t.Fatalf("held %v, aside %v", held, asides)
	}
	if pending, err := db.CarryOverPending(); !pending || err != nil {
		t.Fatalf("CarryOverPending = %v, %v", pending, err)
	}
	if n := count(t, db.db, `SELECT count(*) FROM drafts`); n != 0 {
		t.Fatalf("drafts in the new file before CarryOverHeld = %d", n)
	}
	_ = db.Close()

	// A crash before CarryOverHeld: the next open leaves the held file alone (the host's split imports first).
	reopened := openStore(t, dir, store.Writer)
	if n := count(t, reopened.db, `SELECT count(*) FROM drafts`); n != 0 {
		t.Fatalf("an open carried the held file: drafts = %d", n)
	}
	if held, _ := HeldFiles(path); len(held) != 1 {
		t.Fatalf("held files after reopen = %v", held)
	}
	// The host's import: an older copy of d1, and d2 only it has.
	mustExec(t, reopened.db, `INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('d1', '{"body":"older"}', 'acc', 'account')`)
	mustExec(t, reopened.db, `INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('d2', '{"body":"imported"}', 'acc', 'account')`)

	carried, err := reopened.CarryOverHeld(ctx)
	if carried != 1 || err != nil {
		t.Fatalf("CarryOverHeld = %d, %v", carried, err)
	}
	var payload string
	if err := reopened.db.QueryRow(`SELECT payload_json FROM drafts WHERE id = 'd1'`).Scan(&payload); err != nil || payload != `{"body":"newest"}` {
		t.Fatalf("d1 = %q, %v (the held row should win)", payload, err)
	}
	if n := count(t, reopened.db, `SELECT count(*) FROM drafts WHERE id = 'd2'`); n != 1 {
		t.Fatalf("the imported draft went: %d", n)
	}
	if n := count(t, reopened.db, `SELECT count(*) FROM send_requests WHERE id = 's1'`); n != 1 {
		t.Fatalf("send_requests = %d", n)
	}
	if n := count(t, reopened.db, `SELECT count(*) FROM messages`); n != 0 {
		t.Fatalf("a cache came over: messages = %d", n)
	}
	if held, _ := HeldFiles(path); len(held) != 0 {
		t.Fatalf("held file kept after its carry-over: %v", held)
	}
	if pending, err := reopened.CarryOverPending(); pending || err != nil {
		t.Fatalf("CarryOverPending after = %v, %v", pending, err)
	}
	if carried, err := reopened.CarryOverHeld(ctx); carried != 0 || err != nil {
		t.Fatalf("a second CarryOverHeld = %d, %v", carried, err)
	}
}

// A held file that can't be copied stays held, the store stays as it was, and a later CarryOverHeld tries again.
func TestAHeldFileThatCantBeCopiedStaysHeld(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, store.FileName)
	db, err := OpenWriterReset(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	unreadable := path + heldSuffix + "1"
	if err := os.WriteFile(unreadable, []byte("not a database, not at all, sixteen+ bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	carried, err := db.CarryOverHeld(ctx)
	if carried != 0 || err == nil {
		t.Fatalf("CarryOverHeld = %d, %v", carried, err)
	}
	if _, statErr := os.Stat(unreadable); statErr != nil {
		t.Fatalf("the held file went: %v", statErr)
	}
	if pending, _ := db.CarryOverPending(); !pending {
		t.Fatal("CarryOverPending = false with a held file left")
	}
}
