//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// oldVersionWithUserContent leaves a core file of another schema version holding user content (a draft, an
// outbox row, a queued change) and a cache row (a message), with drafts' columns changed the way a schema bump
// would: one renamed (owner_account_id → owner_account) and one only the old version has (legacy_note).
func oldVersionWithUserContent(t *testing.T, dir string, draftKind string) {
	t.Helper()
	db := openStore(t, dir, store.Writer)
	mustExec(t, db.db, `INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category) VALUES ('m1', 'acc', 'a@example.com', 'S', 'p', 'primary')`)
	mustExec(t, db.db, `INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('d1', '{"body":"keep me"}', 'acc', 'account')`)
	mustExec(t, db.db, `INSERT INTO send_requests (id, payload_json) VALUES ('s1', '{"status":"pending"}')`)
	mustExec(t, db.db, `INSERT INTO mail_queued_changes (operation_id, message_id, kind, removed_keys, was_flagged, shown_at) VALUES ('op1', 'm1', 'archive', '[]', 0, 5)`)
	mustExec(t, db.db, `INSERT INTO core_changes (kind, ids, created) VALUES ('mailbox', '[]', 1)`)
	mustExec(t, db.db, `DROP TRIGGER drafts_ownership_validate_insert`)
	mustExec(t, db.db, `DROP TRIGGER drafts_ownership_validate_update`)
	mustExec(t, db.db, `ALTER TABLE drafts RENAME COLUMN owner_account_id TO owner_account`)
	mustExec(t, db.db, `ALTER TABLE drafts ADD COLUMN legacy_note TEXT DEFAULT 'old only'`)
	mustExec(t, db.db, "UPDATE drafts SET ownership_kind = '"+draftKind+"'")
	mustExec(t, db.db, `PRAGMA user_version = 999`)
	_ = db.Close()
}

func count(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestVersionBumpCarriesUserContentOverByColumnName(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	path := filepath.Join(dir, store.FileName)
	oldVersionWithUserContent(t, dir, "ambiguous")

	db := openStore(t, dir, store.Writer)
	if !db.WasReset() {
		t.Fatal("WasReset = false")
	}
	if pending, err := db.CarryOverPending(); pending || err != nil {
		t.Fatalf("CarryOverPending = %v, %v", pending, err)
	}
	if v := pragma[int](t, db.db, "user_version"); v != SchemaVersion {
		t.Errorf("user_version = %d", v)
	}
	// User content came over by column name: the renamed column's value stays behind (its new name takes its
	// default), the old-only column is dropped, the rest keeps its values.
	var payload, kind string
	var owner sql.NullString
	if err := db.db.QueryRow(`SELECT payload_json, owner_account_id, ownership_kind FROM drafts WHERE id = 'd1'`).Scan(&payload, &owner, &kind); err != nil {
		t.Fatalf("draft: %v", err)
	}
	if payload != `{"body":"keep me"}` || owner.Valid || kind != "ambiguous" {
		t.Errorf("draft = %q, %v, %q", payload, owner, kind)
	}
	if n := count(t, db.db, `SELECT count(*) FROM send_requests WHERE id = 's1'`); n != 1 {
		t.Errorf("send_requests = %d", n)
	}
	if n := count(t, db.db, `SELECT count(*) FROM mail_queued_changes`); n != 1 {
		t.Errorf("mail_queued_changes = %d", n)
	}
	// Caches and the change log start over.
	if n := count(t, db.db, `SELECT count(*) FROM messages`); n != 0 {
		t.Errorf("messages = %d", n)
	}
	if n := count(t, db.db, `SELECT count(*) FROM core_changes`); n != 0 {
		t.Errorf("core_changes = %d", n)
	}
	// The aside file went once the copy committed.
	if asides, _ := AsideFiles(path); len(asides) != 0 {
		t.Errorf("aside files left: %v", asides)
	}
	matches, _ := filepath.Glob(path + asideSuffix + "*")
	if len(matches) != 0 {
		t.Errorf("aside sidecars left: %v", matches)
	}
}

func TestAFailedCarryOverKeepsTheAsideFileAndRetries(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	path := filepath.Join(dir, store.FileName)
	// The draft says it belongs to an account but its owner column was renamed away: the new schema's
	// ownership trigger refuses it, so the copy fails.
	oldVersionWithUserContent(t, dir, "account")

	db := openStore(t, dir, store.Writer)
	pending, err := db.CarryOverPending()
	if !pending || err == nil {
		t.Fatalf("CarryOverPending = %v, %v", pending, err)
	}
	asides, _ := AsideFiles(path)
	if len(asides) != 1 {
		t.Fatalf("aside files = %v", asides)
	}
	// The open store is the new, empty one; nothing half copied.
	if n := count(t, db.db, `SELECT count(*) FROM send_requests`); n != 0 {
		t.Errorf("send_requests = %d", n)
	}
	// The aside file still has everything.
	old := rawOpen(t, asides[0])
	if n := count(t, old, `SELECT count(*) FROM drafts`); n != 1 {
		t.Errorf("aside drafts = %d", n)
	}
	_ = old.Close()
	_ = db.Close()

	// Fixed (here: the owner restored in the aside file), the next writer open carries it over.
	fix := rawOpen(t, asides[0])
	mustExec(t, fix, `UPDATE drafts SET ownership_kind = 'ambiguous'`)
	_ = fix.Close()
	reopened := openStore(t, dir, store.Writer)
	if pending, err := reopened.CarryOverPending(); pending || err != nil {
		t.Fatalf("after the fix: CarryOverPending = %v, %v", pending, err)
	}
	if n := count(t, reopened.db, `SELECT count(*) FROM drafts`); n != 1 {
		t.Errorf("drafts = %d", n)
	}
	if _, err := os.Stat(asides[0]); !os.IsNotExist(err) {
		t.Errorf("aside file kept after a successful carry-over: %v", err)
	}
}

func TestAnOldFileWithoutUserContentIsWipedAsBefore(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	path := filepath.Join(dir, store.FileName)
	db := openStore(t, dir, store.Writer)
	mustExec(t, db.db, `INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category) VALUES ('m1', 'acc', 'a@example.com', 'S', 'p', 'primary')`)
	mustExec(t, db.db, `PRAGMA user_version = 999`)
	_ = db.Close()

	reopened := openStore(t, dir, store.Writer)
	if !reopened.WasReset() {
		t.Fatal("WasReset = false")
	}
	if asides, _ := AsideFiles(path); len(asides) != 0 {
		t.Errorf("a cache-only file was moved aside: %v", asides)
	}
	if n := count(t, reopened.db, `SELECT count(*) FROM messages`); n != 0 {
		t.Errorf("messages = %d", n)
	}
}

// R5: a Sync Node account's confirmed change (mail_confirmed_changes) is user intent, as message_seen_intents and
// mail_queued_changes are: without it, a Node read that hasn't caught up shows a deleted message back in the Inbox
// (or a set flag cleared) until the Node's next reconcile. It comes over at a version change and at CarryOverHeld,
// and still leaves the resynced message's stale coordinate out.
func TestCarryOverKeepsAConfirmedNodeChangeHolding(t *testing.T) {
	requireSQLite(t)
	for _, held := range []bool{false, true} {
		t.Run(map[bool]string{false: "version change", true: "held"}[held], func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			old := openStore(t, dir, store.Writer)
			cqExec(t, old, `INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES
				('mb-inbox', ?, 'INBOX', 'INBOX', NULL), ('mb-trash', ?, 'Trash', 'Trash', '\trash')`, cqAccount, cqAccount)
			cqMessageIn(t, old, cqMessage, "INBOX", 1, 5, `\Seen`)
			cqApply(t, old, map[string]any{
				"kind": "RecordConfirmedMailChange", "operationID": cqOp1, "intentKind": "delete", "messageID": cqMessage,
				"route": "node", "before": []StableMessageKey{cqKey("INBOX", 1, 5)}, "now": 10,
			})
			want := cqConfirmed(t, old, cqMessage)
			if want == nil {
				t.Fatal("no confirmed change recorded")
			}
			var db *DB
			if held {
				_ = old.Close()
				var err error
				if db, err = OpenWriterReset(ctx, dir); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				if n, err := db.CarryOverHeld(ctx); n != 1 || err != nil {
					t.Fatalf("CarryOverHeld = %d, %v", n, err)
				}
			} else {
				mustExec(t, old.db, `PRAGMA user_version = 999`)
				_ = old.Close()
				db = openStore(t, dir, store.Writer)
				if pending, err := db.CarryOverPending(); pending || err != nil {
					t.Fatalf("CarryOverPending = %v, %v", pending, err)
				}
			}
			if got := cqConfirmed(t, db, cqMessage); got == nil || !reflect.DeepEqual(*got, *want) {
				t.Fatalf("confirmed change after the carry-over = %+v, want %+v", got, want)
			}
			// The mirror resyncs the message (a cache, started over) from a Node read that still lists its INBOX copy.
			stale := []MirroredMembership{
				NewMirroredMembership(cqKey("INBOX", 1, 5), []string{"seen"}),
				NewMirroredMembership(cqKey("Trash", 3, 9), []string{"seen"}),
			}
			cqWithOp(t, db, func(o *OpTx) error {
				kept, err := holdingConfirmedChanges(o, cqMessage, stale)
				if len(kept) != 1 || kept[0].Key.MailboxPath != "Trash" {
					t.Fatalf("kept = %v", kept)
				}
				return err
			})
		})
	}
}
