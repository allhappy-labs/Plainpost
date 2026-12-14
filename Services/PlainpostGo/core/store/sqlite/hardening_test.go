//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Regression tests for the production-readiness audit's store findings (2026-11-16, STO-1 … STO-9).

const notADatabase = "this is not an SQLite file, not at all, no header here......"

// STO-1: an aside file that can't be copied no longer keeps a newer one out, and it is given up on after
// maxCarryOverAttempts opens: renamed .failed-<ts>, reported by CarryOverFailed, never tried again.
func TestAnUnreadableAsideNoLongerBlocksANewerOneAndIsGivenUpOn(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	path := filepath.Join(dir, store.FileName)
	oldVersionWithUserContent(t, dir, "ambiguous") // the newer file: a draft and a send request
	older := path + asideSuffix + "1"
	if err := os.WriteFile(older, []byte(notADatabase), 0o600); err != nil {
		t.Fatal(err)
	}

	db := openStore(t, dir, store.Writer)
	if n := count(t, db.db, `SELECT count(*) FROM drafts`); n != 1 {
		t.Fatalf("drafts = %d: the unreadable older aside kept the newer file's content out", n)
	}
	if n := count(t, db.db, `SELECT count(*) FROM send_requests`); n != 1 {
		t.Fatalf("send_requests = %d", n)
	}
	pending, err := db.CarryOverPending()
	if !pending || err == nil || !strings.Contains(err.Error(), "not a database") {
		t.Fatalf("CarryOverPending = %v, %v", pending, err)
	}
	if asides, _ := AsideFiles(path); len(asides) != 1 || asides[0] != older {
		t.Fatalf("asides = %v", asides)
	}
	_ = db.Close()

	for attempt := 2; attempt <= maxCarryOverAttempts; attempt++ {
		reopened, err := Open(context.Background(), dir, store.Writer)
		if err != nil {
			t.Fatal(err)
		}
		_ = reopened.Close()
	}
	db = openStore(t, dir, store.Writer)
	if asides, _ := AsideFiles(path); len(asides) != 0 {
		t.Fatalf("asides after %d attempts = %v", maxCarryOverAttempts, asides)
	}
	kept := path + failedSuffix + "1"
	if failed, _ := FailedFiles(path); len(failed) != 1 || failed[0] != kept {
		t.Fatalf("failed files = %v", failed)
	}
	gotKept, gotErr := db.CarryOverFailed()
	if gotKept != kept || gotErr == nil || !strings.Contains(gotErr.Error(), "not a database") {
		t.Fatalf("CarryOverFailed = %q, %v", gotKept, gotErr)
	}
	if pending, err := db.CarryOverPending(); pending || err != nil {
		t.Fatalf("CarryOverPending after giving up = %v, %v", pending, err)
	}
	if data, err := os.ReadFile(kept); err != nil || string(data) != notADatabase {
		t.Fatalf("the kept file changed: %q, %v", data, err)
	}
	if n := count(t, db.db, `SELECT count(*) FROM drafts`); n != 1 {
		t.Fatalf("drafts = %d", n)
	}
}

// STO-1, held files: CarryOverHeld copies a good held file past an unreadable older one, and gives the unreadable one
// up after maxCarryOverAttempts calls.
func TestCarryOverHeldGoesPastAnUnreadableHeldFile(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, store.FileName)
	old := openStore(t, dir, store.Writer)
	mustExec(t, old.db, `INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('d1', '{"body":"held"}', 'acc', 'account')`)
	_ = old.Close()
	if err := os.WriteFile(path+heldSuffix+"1", []byte(notADatabase), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := OpenWriterReset(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	carried, err := db.CarryOverHeld(ctx)
	if carried != 1 || err == nil {
		t.Fatalf("CarryOverHeld = %d, %v", carried, err)
	}
	if n := count(t, db.db, `SELECT count(*) FROM drafts WHERE id = 'd1'`); n != 1 {
		t.Fatalf("the good held file's draft didn't come over: %d", n)
	}
	for attempt := 2; attempt <= maxCarryOverAttempts; attempt++ {
		if carried, err := db.CarryOverHeld(ctx); carried != 0 || err == nil {
			t.Fatalf("attempt %d: CarryOverHeld = %d, %v", attempt, carried, err)
		}
	}
	if held, _ := HeldFiles(path); len(held) != 0 {
		t.Fatalf("held files after giving up = %v", held)
	}
	if kept, err := db.CarryOverFailed(); kept != path+failedSuffix+"1" || err == nil {
		t.Fatalf("CarryOverFailed = %q, %v", kept, err)
	}
	if pending, _ := db.CarryOverPending(); pending {
		t.Fatal("CarryOverPending after giving up")
	}
}

// STO-1: an open cancelled during the copy isn't counted against the file.
func TestACancelledCarryOverIsNotCounted(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	path := filepath.Join(dir, store.FileName)
	oldVersionWithUserContent(t, dir, "ambiguous")
	carryOverFault = func(string) error { return context.Canceled }
	t.Cleanup(func() { carryOverFault = nil })
	for i := 0; i < maxCarryOverAttempts+1; i++ {
		db, err := Open(context.Background(), dir, store.Writer)
		if err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
	}
	if asides, _ := AsideFiles(path); len(asides) != 1 {
		t.Fatalf("a cancelled copy counted: asides = %v", asides)
	}
}

// STO-2: an open that fails for a reason that says nothing about the file (here: permission, a cancelled context)
// returns the error and moves nothing; the next open finds the file as it was.
func TestATransientOpenFailureMovesNothing(t *testing.T) {
	requireSQLite(t)
	for _, name := range []string{"permission", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			if name == "permission" && os.Geteuid() == 0 {
				t.Skip("root reads a mode-0 file")
			}
			dir := t.TempDir()
			path := filepath.Join(dir, store.FileName)
			db := openStore(t, dir, store.Writer)
			mustExec(t, db.db, `INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('d1', '{}', 'acc', 'account')`)
			epoch := db.Epoch()
			_ = db.Close()

			ctx := context.Background()
			switch name {
			case "permission":
				if err := os.Chmod(path, 0); err != nil {
					t.Fatal(err)
				}
			case "cancelled":
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			}
			if failed, err := Open(ctx, dir, store.Writer); err == nil {
				_ = failed.Close()
				t.Fatal("Open succeeded")
			}
			if asides, _ := AsideFiles(path); len(asides) != 0 {
				t.Fatalf("a transient failure moved the store aside: %v", asides)
			}
			_ = os.Chmod(path, 0o600)
			reopened := openStore(t, dir, store.Writer)
			if reopened.WasReset() || reopened.Epoch() != epoch {
				t.Fatalf("reopen: WasReset = %v, epoch %q (was %q)", reopened.WasReset(), reopened.Epoch(), epoch)
			}
			if n := count(t, reopened.db, `SELECT count(*) FROM drafts`); n != 1 {
				t.Fatalf("drafts = %d", n)
			}
		})
	}
}

// STO-3, STO-4: the send barriers and the carry-over's copy commit with synchronous=FULL; other writes don't, and the
// writer is back at NORMAL afterwards.
func TestSendBarriersAndTheCarryOverCommitWithFullSync(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	var levels []int
	fullSyncObserved = func(level int) { levels = append(levels, level) }
	t.Cleanup(func() { fullSyncObserved = nil })
	durable := func(t *testing.T, what string, run func()) {
		t.Helper()
		levels = nil
		run()
		if len(levels) != 1 || levels[0] != 2 {
			t.Errorf("%s: synchronous levels %v, want one FULL (2) commit", what, levels)
		}
	}

	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	durable(t, "MarkSendSubmitting", func() { _ = db.MarkSendSubmitting(ctx, "draft", "hash", "acc") })
	durable(t, "ClaimSendRequest", func() { _, _ = db.ClaimSendRequest(ctx, "request", "actor", "hash", "") })
	durable(t, "ClaimUndoSend", func() { _, _ = db.ClaimUndoSend(ctx, "job", time.Now()) })
	reserve, _ := json.Marshal(map[string]any{"kind": "ReserveNodeSend", "accountID": "acc", "expectedGeneration": 1,
		"nodeID": "node", "logicalMailboxID": "lmb", "idempotencyKey": "key", "canonicalOperationSHA256": make([]byte, 32)})
	durable(t, "ApplyOps(ReserveNodeSend)", func() { _, _ = db.ApplyOps(ctx, FamilyJournal, []json.RawMessage{reserve}, nil) })

	levels = nil
	if err := db.SetClientMetaValue(ctx, "client.x", "y"); err != nil {
		t.Fatal(err)
	}
	settle, _ := json.Marshal(map[string]any{"kind": "SettleNodeSend", "accountID": "acc", "expectedGeneration": 1,
		"idempotencyKey": "key", "canonicalOperationSHA256": make([]byte, 32), "state": "applied"})
	_, _ = db.ApplyOps(ctx, FamilyJournal, []json.RawMessage{settle}, nil)
	if len(levels) != 0 {
		t.Errorf("ordinary writes ran at FULL: %v", levels)
	}
	if level := pragma[int](t, db.db, "synchronous"); level != 1 {
		t.Errorf("synchronous after a durable commit = %d, want NORMAL (1)", level)
	}
	_ = db.Close()

	oldVersionWithUserContent(t, dir, "ambiguous")
	durable(t, "carry-over", func() { _ = openStore(t, dir, store.Writer) })
}

// damageEnd overwrites the last pages of the (closed, checkpointed) file at path with garbage.
func damageEnd(t *testing.T, path string, pages int) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	garbage := make([]byte, 4096*pages)
	for i := range garbage {
		garbage[i] = byte(i*7 + 3)
	}
	offset := info.Size() - int64(len(garbage))
	if offset < 4096*2 {
		t.Fatalf("file too small to damage: %d bytes", info.Size())
	}
	if _, err := f.WriteAt(garbage, offset); err != nil {
		t.Fatal(err)
	}
}

// STO-5: damage that passes the open is classified store.ErrCorrupt once a write meets it, and the writer then
// refuses every write (more could spread it) until a reset replaces the file.
func TestADamagedFileStopsWritesUntilAReset(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, store.FileName)
	db := openStore(t, dir, store.Writer)
	payload := strings.Repeat("x", 3000)
	for i := 0; i < 400; i++ {
		mustExec(t, db.db, fmt.Sprintf(`INSERT INTO send_requests (id, payload_json) VALUES ('s%03d', '{"p":"%s"}')`, i, payload))
	}
	_ = db.Close()
	damageEnd(t, path, 35)

	db = openStore(t, dir, store.Writer)
	if db.WasReset() {
		t.Fatal("the open reset a file whose header is intact")
	}
	err := db.Update(ctx, func(tx *sql.Tx) error {
		var total int
		return tx.QueryRowContext(ctx, `SELECT sum(length(payload_json)) FROM send_requests`).Scan(&total)
	})
	if !errors.Is(err, store.ErrCorrupt) || !IsCorrupt(err) {
		t.Fatalf("a write over damaged pages: %v, want store.ErrCorrupt", err)
	}
	if !db.Corrupt() {
		t.Fatal("Corrupt() = false")
	}
	if err := db.SetClientMetaValue(ctx, "client.x", "y"); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("a write after the damage was seen: %v, want store.ErrCorrupt", err)
	}
	_ = db.Close()

	reset, err := OpenWriterReset(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reset.Close() })
	if reset.Corrupt() {
		t.Fatal("the new file inherited the damage mark")
	}
	if err := reset.SetClientMetaValue(ctx, "client.x", "y"); err != nil {
		t.Fatalf("a write to the new file: %v", err)
	}
}

// STO-5: a read in this process that found the file damaged (core/ffi's MarkCorrupt) stops the writer too.
func TestMarkCorruptStopsTheWriter(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	t.Cleanup(func() { forgetDamage(db.Path()) })
	MarkCorrupt(dir)
	if err := db.SetClientMetaValue(context.Background(), "client.x", "y"); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("write after MarkCorrupt: %v", err)
	}
}

// STO-5: damage at an open (a malformed file) is positive evidence: the file is moved aside, as one that isn't a
// database is.
func TestAMalformedFileIsMovedAsideAtOpen(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	path := filepath.Join(dir, store.FileName)
	db := openStore(t, dir, store.Writer)
	_ = db.Close()
	// Page 1 keeps its header; the schema's b-tree page (the rest of page 1) is garbage.
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	garbage := make([]byte, 4096-100)
	for i := range garbage {
		garbage[i] = 0xA5
	}
	if _, err := f.WriteAt(garbage, 100); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	reopened := openStore(t, dir, store.Writer)
	if !reopened.WasReset() {
		t.Fatal("WasReset = false")
	}
	if asides, _ := AsideFiles(path); len(asides) != 1 {
		t.Fatalf("asides = %v", asides)
	}
}

// STO-5, STO-9: the maintenance pass finds a damaged search index (integrity-check), rebuilds it from
// mail_search_documents, and keeps the store writable.
func TestMaintainRebuildsADamagedSearchIndex(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	if err := db.CheckSearchIndex(ctx); err != nil {
		t.Fatalf("a new index fails its check: %v", err)
	}
	// The index's structure record (id 10 in its %_data table) overwritten with garbage.
	mustExec(t, db.db, `INSERT INTO mail_search_fts (rowid, sender, to_value, cc_value, bcc_value, subject, filenames, labels,
		mailbox_names, identifiers, body_text) VALUES (999, 'ghost', '', '', '', 'ghost', '', '', '', '', 'ghost')`)
	mustExec(t, db.db, `UPDATE mail_search_fts_data SET block = X'0102030405060708' WHERE id = 10`)
	// SQLite reports this as SQLITE_CORRUPT_VTAB, worded by the build: "database disk image is malformed" (older,
	// Linux CI) or FTS5's own "fts5: corrupt structure record for table …" (macOS's 3.53). Both classify.
	err := db.CheckSearchIndex(ctx)
	if !IsCorrupt(err) || !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("CheckSearchIndex on a damaged index = %v", err)
	}
	if !isCorruptVTab(err) {
		t.Fatalf("search index damage not told apart from the file's: %v", err)
	}
	if _, scheduled := searchIndexDamaged.Load(db.path); !scheduled {
		t.Fatal("search index damage didn't schedule the index's rebuild")
	}
	if db.Corrupt() {
		t.Fatal("search index damage stopped the store's writes")
	}
	result, err := db.Maintain(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !result.SearchChecked || !result.SearchRebuilt || !result.SearchOptimized {
		t.Fatalf("Maintain = %+v", result)
	}
	if err := db.CheckSearchIndex(ctx); err != nil {
		t.Fatalf("after the rebuild: %v", err)
	}
}

// STO-5: an error that reaches the store (or core/ffi) as text only classifies by SQLite's wording, every build's:
// FTS5's own messages in newer SQLite, "database disk image is malformed" in older. Other FTS5 errors don't.
func TestCorruptionIsClassifiedByItsWording(t *testing.T) {
	for _, tc := range []struct {
		message       string
		corrupt, vtab bool
	}{
		{"database disk image is malformed", true, false},
		{"malformed database schema (messages) - near \"x\": syntax error", true, false},
		{`fts5: corrupt structure record for table "mail_search_fts"`, true, true},
		{`fts5: corruption found reading blob 137438953473 from table "mail_search_fts"`, true, true},
		{`fts5: corruption on page 1, segment 1, table "mail_search_fts"`, true, true},
		{`fts5: corruption in table "mail_search_fts"`, true, true},
		{`fts5: checksum mismatch for table "mail_search_fts"`, true, true},
		{`fts5: missing row 999 from content table 'main'.'mail_search_documents'`, true, true},
		{`fts5: syntax error near "AND"`, false, false},
		{"database is locked", false, false},
	} {
		err := fmt.Errorf("core store: search: %s", tc.message)
		if got := IsCorrupt(err); got != tc.corrupt {
			t.Errorf("IsCorrupt(%q) = %v", tc.message, got)
		}
		if got := CorruptMessage(err.Error()); got != tc.corrupt {
			t.Errorf("CorruptMessage(%q) = %v", tc.message, got)
		}
		if got := isCorruptVTab(err); got != tc.vtab {
			t.Errorf("isCorruptVTab(%q) = %v", tc.message, got)
		}
	}
	if IsCorrupt(nil) || isCorruptVTab(nil) {
		t.Error("nil classified as damage")
	}
}

// STO-9: the search index is optimized at most once per searchOptimizeInterval; a new file vacuums incrementally.
func TestMaintainOptimizesDailyAndVacuumsFreedPages(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	if mode := pragma[int](t, db.db, "auto_vacuum"); mode != 2 {
		t.Fatalf("auto_vacuum = %d, want INCREMENTAL (2)", mode)
	}
	now := time.Unix(1_800_000_000, 0)
	first, err := db.Maintain(ctx, now)
	if err != nil || !first.SearchOptimized {
		t.Fatalf("first pass = %+v, %v", first, err)
	}
	var last float64
	if err := db.db.QueryRow(`SELECT last_optimized_at FROM mail_search_maintenance`).Scan(&last); err != nil || int64(last) != now.Unix() {
		t.Fatalf("last_optimized_at = %v, %v", last, err)
	}
	if again, err := db.Maintain(ctx, now.Add(time.Hour)); err != nil || again.SearchChecked {
		t.Fatalf("an hour later = %+v, %v", again, err)
	}
	if later, err := db.Maintain(ctx, now.Add(25*time.Hour)); err != nil || !later.SearchOptimized {
		t.Fatalf("a day later = %+v, %v", later, err)
	}

	payload := strings.Repeat("y", 8000)
	for i := 0; i < 300; i++ {
		mustExec(t, db.db, fmt.Sprintf(`INSERT INTO drafts (id, payload_json) VALUES ('d%03d', '{"p":"%s"}')`, i, payload))
	}
	mustExec(t, db.db, `DELETE FROM drafts`)
	before := pragma[int](t, db.db, "freelist_count")
	if before == 0 {
		t.Fatal("no free pages to vacuum")
	}
	result, err := db.Maintain(ctx, now.Add(26*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	after := pragma[int](t, db.db, "freelist_count")
	if result.PagesFreed == 0 || after >= before {
		t.Fatalf("vacuum freed %d pages: freelist %d → %d", result.PagesFreed, before, after)
	}
}

// carriedOrphanWorld is a store carried from an old file holding one account's messages, each with a user label, a
// seen intent, rule history and a confirmed change, and the copies shapes gives it; the account lists mailboxes.
type carriedOrphanWorld struct {
	t  *testing.T
	db *DB
}

type carriedCopyShape struct {
	path string
	uid  int
}

func newCarriedOrphanWorld(t *testing.T, mailboxes []string, shapes map[string][]carriedCopyShape) *carriedOrphanWorld {
	t.Helper()
	dir := t.TempDir()
	old := openStore(t, dir, store.Writer)
	mustExec(t, old.db, `INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc', 'direct', 1, 1)`)
	mustExec(t, old.db, `INSERT INTO mail_labels (id, title, normalized_title, created_at, updated_at) VALUES ('lbl', 'Keep', 'keep', 1, 1)`)
	for id, copies := range shapes {
		mustExec(t, old.db, `INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category) VALUES ('`+id+`', 'acc', 'a@example.com', 'S', 'p', 'primary')`)
		for _, c := range copies {
			mustExec(t, old.db, fmt.Sprintf(`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES ('acc', '%s', 7, %d, '%s')`, c.path, c.uid, id))
		}
		mustExec(t, old.db, `INSERT INTO message_label_assignments (message_id, label_id, source_kind, created_at) VALUES ('`+id+`', 'lbl', 'user', 1)`)
		mustExec(t, old.db, `INSERT INTO message_seen_intents (message_id, desired_seen, updated_at) VALUES ('`+id+`', 1, 5)`)
		mustExec(t, old.db, `INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at) VALUES ('`+id+`', 'acc', 'archive', '["r"]', 1)`)
		mustExec(t, old.db, `INSERT INTO mail_rule_run_items (run_id, ordinal, message_id, account_id, actions_json, state) VALUES ('run-`+id+`', 0, '`+id+`', 'acc', '[]', 'done')`)
		mustExec(t, old.db, `INSERT INTO mail_confirmed_changes (message_id, account_id, operation_id, flagged, confirmed_at) VALUES ('`+id+`', 'acc', 'op-`+id+`', 1, 1)`)
	}
	mustExec(t, old.db, `PRAGMA user_version = 999`)
	_ = old.Close()
	w := &carriedOrphanWorld{t: t, db: openStore(t, dir, store.Writer)}
	for i, path := range mailboxes {
		mustExec(t, w.db.db, fmt.Sprintf(`INSERT INTO mailboxes (id, account_id, name, path) VALUES ('mbx%d', 'acc', '%s', '%s')`, i, path, path))
	}
	for id := range shapes {
		if got := w.rows(id); got != 5 {
			t.Fatalf("%s carried %d rows, want 5", id, got)
		}
	}
	return w
}

// rows is how many carried child rows name id.
func (w *carriedOrphanWorld) rows(id string) int {
	total := 0
	for _, table := range []string{"message_label_assignments", "message_seen_intents", "mail_rule_message_actions", "mail_rule_run_items", "mail_confirmed_changes"} {
		total += count(w.t, w.db.db, `SELECT count(*) FROM `+table+` WHERE message_id = ?`, id)
	}
	return total
}

// synced records a finished sync of path: its baseline done, down to floor (0: the whole mailbox).
func (w *carriedOrphanWorld) synced(path string, floor int) {
	history := 0
	if floor == 0 {
		history = 1
	}
	mustExec(w.t, w.db.db, fmt.Sprintf(`INSERT INTO core_sync_cursors (account_id, mailbox_path, uid_validity, floor, history_complete, baseline) VALUES ('acc', '%s', 7, %d, %d, 0)`, path, floor, history))
	mustExec(w.t, w.db.db, fmt.Sprintf(`INSERT INTO mailbox_sync_state (account_id, mailbox_path, uid_validity, baseline_complete, updated_at) VALUES ('acc', '%s', 7, 1, 1)`, path))
}

func (w *carriedOrphanWorld) back(id string) {
	mustExec(w.t, w.db.db, `INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category) VALUES ('`+id+`', 'acc', 'a@example.com', 'S', 'p', 'primary')`)
}

func (w *carriedOrphanWorld) sweep() int64 {
	w.t.Helper()
	n, err := w.db.SweepCarriedOrphans(context.Background(), time.Now().Add(400*24*time.Hour))
	if err != nil {
		w.t.Fatal(err)
	}
	return n
}

func (w *carriedOrphanWorld) recorded() int {
	return count(w.t, w.db.db, `SELECT count(*) FROM core_carried_messages`)
}

// STO-6, the owner's phone's shape: a Gmail account whose carried rows name messages in INBOX, [Gmail]/All Mail,
// [Gmail]/Trash and [Gmail]/Spam. The default resync covers INBOX, Sent and Drafts only, so the account isn't fully
// covered (All Mail, Trash and Spam aren't synced) and nothing goes: user labels, seen intents, rule history and
// confirmed changes all stay. A message that came back keeps its rows and leaves the record.
func TestCarriedOrphansStayWhileTheAccountIsNotFullyCovered(t *testing.T) {
	requireSQLite(t)
	gmail := []string{"INBOX", "[Gmail]/All Mail", "[Gmail]/Sent Mail", "[Gmail]/Drafts", "[Gmail]/Trash", "[Gmail]/Spam"}
	w := newCarriedOrphanWorld(t, gmail, map[string][]carriedCopyShape{
		"m-inbox-gone": {{"INBOX", 50}},
		"m-inbox-back": {{"INBOX", 60}},
		"m-archived":   {{"INBOX", 55}, {"[Gmail]/All Mail", 900}},
		"m-allmail":    {{"[Gmail]/All Mail", 901}},
		"m-trash":      {{"[Gmail]/Trash", 70}},
		"m-spam":       {{"[Gmail]/Spam", 71}},
		"m-nocopy":     nil,
	})
	if n := w.sweep(); n != 0 {
		t.Fatalf("sweep before any sync = %d", n)
	}
	w.back("m-inbox-back")
	w.synced("INBOX", 0)
	w.synced("[Gmail]/Sent Mail", 0)
	w.synced("[Gmail]/Drafts", 0)
	if n := w.sweep(); n != 0 {
		t.Fatalf("sweep with All Mail, Trash and Spam never synced = %d, want 0", n)
	}
	for _, id := range []string{"m-inbox-gone", "m-inbox-back", "m-archived", "m-allmail", "m-trash", "m-spam", "m-nocopy"} {
		if got := w.rows(id); got != 5 {
			t.Fatalf("%s lost rows: %d of 5 left", id, got)
		}
	}
	if got := w.recorded(); got != 6 {
		t.Fatalf("recorded = %d, want 6 (m-inbox-back came back)", got)
	}
}

// Once every mailbox of the account is synced to its bottom, a message that is nowhere is deleted on the server: its
// rows go. One still there (back), a copy whose mailbox kept its floor at the message's UID (the floor UID itself is
// never read), and a message with no recorded copy keep theirs.
func TestCarriedOrphansGoOnceTheServerIsKnownToHaveDeletedThem(t *testing.T) {
	requireSQLite(t)
	w := newCarriedOrphanWorld(t, []string{"INBOX", "Archive", "Trash"}, map[string][]carriedCopyShape{
		"m-gone":     {{"INBOX", 50}},
		"m-trashed":  {{"Trash", 9}},
		"m-at-floor": {{"Archive", 20}},
		"m-back":     {{"INBOX", 51}},
		"m-nocopy":   nil,
	})
	w.back("m-back")
	w.synced("INBOX", 0)
	w.synced("Trash", 0)
	w.synced("Archive", 20) // its window stops above UID 20
	if n := w.sweep(); n != 0 {
		t.Fatalf("sweep with Archive not synced to its bottom = %d, want 0", n)
	}
	mustExec(t, w.db.db, `UPDATE core_sync_cursors SET history_complete = 1 WHERE mailbox_path = 'Archive'`)
	if n := w.sweep(); n != 15 {
		t.Fatalf("sweep with every mailbox to its bottom = %d, want m-gone's, m-trashed's and m-at-floor's 15 rows", n)
	}
	for id, want := range map[string]int{"m-gone": 0, "m-trashed": 0, "m-at-floor": 0, "m-back": 5, "m-nocopy": 5} {
		if got := w.rows(id); got != want {
			t.Fatalf("%s has %d rows, want %d", id, got, want)
		}
	}
	if got := w.recorded(); got != 1 {
		t.Fatalf("recorded = %d, want m-nocopy only", got)
	}
}

// The floor UID itself is never read (provider.SyncRequest.Floor: nothing at or below it is read): a copy at the
// floor's UID isn't covered, one above it is. (Here the copies' mailbox is no longer listed, so only its cursor's
// window speaks for it; the listed mailbox is synced to its bottom.)
func TestACarriedCopyAtTheFloorUIDIsNotCovered(t *testing.T) {
	requireSQLite(t)
	w := newCarriedOrphanWorld(t, []string{"Archive"}, map[string][]carriedCopyShape{
		"m-at-floor": {{"INBOX", 30}},
		"m-above":    {{"INBOX", 31}},
	})
	w.synced("Archive", 0)
	w.synced("INBOX", 30)
	if n := w.sweep(); n != 5 {
		t.Fatalf("sweep = %d, want m-above's 5 rows", n)
	}
	if got := w.rows("m-at-floor"); got != 5 {
		t.Fatalf("the copy at the floor UID lost rows: %d of 5 left", got)
	}
	if got := w.rows("m-above"); got != 0 {
		t.Fatalf("the copy above the floor kept %d rows", got)
	}
}

// S2: the user archived a Gmail message (it left INBOX, stays in All Mail) while the store was reset. Its old copy was
// INBOX only; INBOX is synced and the message isn't there, but All Mail isn't synced: the rows stay. Once All Mail
// is synced and the message is there, it came back.
func TestAMessageArchivedDuringTheResetKeepsItsRows(t *testing.T) {
	requireSQLite(t)
	w := newCarriedOrphanWorld(t, []string{"INBOX", "[Gmail]/All Mail"}, map[string][]carriedCopyShape{
		"m-archived": {{"INBOX", 42}},
	})
	w.synced("INBOX", 0)
	if n := w.sweep(); n != 0 || w.rows("m-archived") != 5 {
		t.Fatalf("the archived message lost rows: sweep %d, %d left", n, w.rows("m-archived"))
	}
	w.back("m-archived") // All Mail synced: the message is there
	w.synced("[Gmail]/All Mail", 0)
	if n := w.sweep(); n != 0 || w.rows("m-archived") != 5 || w.recorded() != 0 {
		t.Fatalf("after All Mail's sync: sweep %d, %d rows, %d recorded", n, w.rows("m-archived"), w.recorded())
	}
}

// A second reset carries the record: what the first one hasn't resolved is kept, not forgotten.
func TestASecondResetKeepsTheCarriedRecord(t *testing.T) {
	requireSQLite(t)
	w := newCarriedOrphanWorld(t, []string{"INBOX", "[Gmail]/All Mail"}, map[string][]carriedCopyShape{
		"m-allmail": {{"[Gmail]/All Mail", 900}},
	})
	dir := filepath.Dir(w.db.path)
	mustExec(t, w.db.db, `PRAGMA user_version = 999`)
	_ = w.db.Close()
	again := openStore(t, dir, store.Writer)
	if got := count(t, again.db, `SELECT count(*) FROM core_carried_copies WHERE message_id = 'm-allmail' AND mailbox_path = '[Gmail]/All Mail' AND uid = 900`); got != 1 {
		t.Fatalf("the second reset lost the record: %d copies", got)
	}
	if got := count(t, again.db, `SELECT count(*) FROM message_seen_intents WHERE message_id = 'm-allmail'`); got != 1 {
		t.Fatalf("the second reset lost the rows: %d", got)
	}
}

// STO-6: PurgeAccountMail of the account takes its carried orphans with it, the ones with no recorded copy too.
func TestPurgeSweepsTheAccountsCarriedOrphans(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	w := newCarriedOrphanWorld(t, []string{"INBOX", "[Gmail]/All Mail"}, map[string][]carriedCopyShape{
		"m1": {{"[Gmail]/All Mail", 1}},
		"m2": nil,
	})
	op, _ := json.Marshal(map[string]any{"kind": "PurgeAccountMail", "accountID": "acc"})
	if _, err := w.db.ApplyOps(ctx, FamilyJournal, []json.RawMessage{op}, nil); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db.db, `SELECT count(*) FROM message_seen_intents`); n != 0 {
		t.Fatalf("orphaned seen intents left: %d", n)
	}
	if got := w.recorded(); got != 0 {
		t.Fatalf("the record stayed: %d", got)
	}
}

// STO-8: a file moved aside at a version change has its WAL checkpointed into it first, so the moved file holds its
// committed content even without its -wal (a reader process keeps the WAL alive past the writer's close).
func TestAMovedFileHasItsWALCheckpointedFirst(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	path := filepath.Join(dir, store.FileName)
	db := openStore(t, dir, store.Writer)
	reader := rawOpen(t, path)
	if err := reader.QueryRow(`SELECT count(*) FROM sqlite_schema`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db.db, `INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('d1', '{"body":"in the WAL"}', 'acc', 'account')`)
	mustExec(t, db.db, `PRAGMA user_version = 999`)
	_ = db.Close()
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("the WAL should hold the draft: %v", err)
	}
	carryOverFault = func(string) error { return errors.New("injected") }
	t.Cleanup(func() { carryOverFault = nil })
	_ = openStore(t, dir, store.Writer)
	asides, _ := AsideFiles(path)
	if len(asides) != 1 {
		t.Fatalf("asides = %v", asides)
	}
	_ = reader.Close()
	if info, err := os.Stat(asides[0] + "-wal"); err == nil && info.Size() > 0 {
		t.Fatalf("the moved file's WAL still holds %d bytes: the move didn't checkpoint first", info.Size())
	}
	_ = os.Remove(asides[0] + "-wal")
	_ = os.Remove(asides[0] + "-shm")
	check := rawOpen(t, asides[0])
	defer check.Close()
	if n := count(t, check, `SELECT count(*) FROM drafts WHERE id = 'd1'`); n != 1 {
		t.Fatalf("the moved file without its WAL has %d drafts", n)
	}
}

// STO-8: a move a crash interrupted between its renames (Reset Mail Storage's hold, with committed frames still in
// the WAL) is undone or finished at the next writer open, so the file never parts from its WAL's frames.
func TestAnInterruptedMoveIsRecovered(t *testing.T) {
	requireSQLite(t)
	copyFile := func(t *testing.T, from, to string) {
		t.Helper()
		data, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, crash := range []string{"the -wal moved, not the file", "the file moved, not the -wal"} {
		t.Run(crash, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, store.FileName)
			held := path + heldSuffix + "7"
			db := openStore(t, dir, store.Writer)
			mustExec(t, db.db, `PRAGMA wal_autocheckpoint = 0`)
			mustExec(t, db.db, `PRAGMA wal_checkpoint(TRUNCATE)`)
			mustExec(t, db.db, `INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('d1', '{"body":"only in the WAL"}', 'acc', 'account')`)
			// The file and its WAL as they were at the crash (the writer's close would checkpoint them).
			copyFile(t, path, path+".at-crash")
			copyFile(t, path+"-wal", path+".at-crash-wal")
			_ = db.Close()
			for _, suffix := range []string{"", "-wal", "-shm"} {
				_ = os.Remove(path + suffix)
			}
			if err := writeDurably(path+moveMarkerSuffix, filepath.Base(path)+"\n"+filepath.Base(held)); err != nil {
				t.Fatal(err)
			}
			switch crash {
			case "the -wal moved, not the file":
				copyFile(t, path+".at-crash", path)
				copyFile(t, path+".at-crash-wal", held+"-wal")
			case "the file moved, not the -wal":
				copyFile(t, path+".at-crash", held)
				copyFile(t, path+".at-crash-wal", path+"-wal")
			}

			reopened := openStore(t, dir, store.Writer)
			if _, err := os.Stat(path + moveMarkerSuffix); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the marker stayed: %v", err)
			}
			switch crash {
			case "the -wal moved, not the file": // undone: the live file has its draft
				if reopened.WasReset() {
					t.Fatal("WasReset after an undone move")
				}
				if n := count(t, reopened.db, `SELECT count(*) FROM drafts`); n != 1 {
					t.Fatalf("live drafts = %d, want 1", n)
				}
			case "the file moved, not the -wal": // finished: the held file and its WAL have the draft
				_ = reopened.Close()
				check := rawOpen(t, held)
				defer check.Close()
				if n := count(t, check, `SELECT count(*) FROM drafts`); n != 1 {
					t.Fatalf("held drafts = %d, want 1", n)
				}
			}
		})
	}
}
