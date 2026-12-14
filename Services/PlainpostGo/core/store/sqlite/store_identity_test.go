//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// R4 go-core 9: one writer per data directory, across processes (flock), and here across handles.
func TestASecondWriterIsRefused(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	first := openStore(t, dir, store.Writer)
	if _, err := Open(context.Background(), dir, store.Writer); !errors.Is(err, ErrWriterLocked) {
		t.Fatalf("second writer: err = %v, want ErrWriterLocked", err)
	}
	// A reader is never refused.
	reader := openStore(t, dir, store.Reader)
	_ = reader.Close()
	_ = first.Close()
	again, err := Open(context.Background(), dir, store.Writer)
	if err != nil {
		t.Fatalf("after the first closed: %v", err)
	}
	_ = again.Close()
}

// R4 go-core 6 / M3: every file a writer creates has a new epoch; readers see the same one.
func TestEpochIsNewPerFileAndStableAcrossOpens(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	epoch := db.Epoch()
	if len(epoch) != 32 || db.ResetFloor() != 0 || db.WasReset() {
		t.Fatalf("fresh: epoch %q, floor %v, reset %v", epoch, db.ResetFloor(), db.WasReset())
	}
	reader := openStore(t, dir, store.Reader)
	if reader.Epoch() != epoch {
		t.Fatalf("reader epoch %q, writer %q", reader.Epoch(), epoch)
	}
	_ = reader.Close()
	_ = db.Close()
	again := openStore(t, dir, store.Writer)
	if again.Epoch() != epoch || again.WasReset() {
		t.Fatalf("reopen: epoch %q (was %q), reset %v", again.Epoch(), epoch, again.WasReset())
	}
	_ = again.Close()
}

// R4 M3: a file that went missing after a writer made one is a reset (StoreReset, a new epoch, a reset floor),
// not a quiet first open.
func TestAMissingFileAfterAWriterIsAReset(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	epoch := db.Epoch()
	_ = db.Close()
	if err := removeDatabaseFiles(filepath.Join(dir, store.FileName)); err != nil {
		t.Fatal(err)
	}
	again := openStore(t, dir, store.Writer)
	if !again.WasReset() {
		t.Fatal("a missing file came back without a reset")
	}
	if again.Epoch() == epoch || again.Epoch() == "" {
		t.Fatalf("epoch %q, was %q", again.Epoch(), epoch)
	}
	if again.ResetFloor() <= 0 {
		t.Fatal("no reset floor")
	}
}

// R4 M4: a file the writer can't read is moved aside (its bytes kept for the carry-over and for recovery), never
// deleted; the store starts over.
func TestAnUnreadableFileIsMovedAsideNeverDeleted(t *testing.T) {
	requireSQLite(t)
	for name, prepare := range map[string]func(t *testing.T, path string){
		"not a database": func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte(strings.Repeat("not an SQLite file ", 400)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"malformed": func(t *testing.T, path string) {
			db := openStore(t, filepath.Dir(path), store.Writer)
			mustExec(t, db.db, `INSERT INTO drafts (id, payload_json) VALUES ('d1', '{}')`)
			mustExec(t, db.db, `PRAGMA wal_checkpoint(TRUNCATE)`)
			_ = db.Close()
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// Keep the header (a database), wreck the schema page.
			for i := 100; i < 4096 && i < len(raw); i++ {
				raw[i] = 0xA5
			}
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, store.FileName)
			prepare(t, path)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			db := openStore(t, dir, store.Writer)
			if !db.WasReset() {
				t.Fatal("WasReset = false")
			}
			matches, _ := filepath.Glob(path + asideSuffix + "*")
			var kept []byte
			for _, m := range matches {
				if !strings.HasSuffix(m, "-wal") && !strings.HasSuffix(m, "-shm") {
					kept, _ = os.ReadFile(m)
				}
			}
			if kept == nil || string(kept) != string(before) {
				t.Fatalf("the unreadable file wasn't kept aside byte for byte (asides %v)", matches)
			}
			if pending, _ := db.CarryOverPending(); !pending {
				t.Error("CarryOverPending = false with an unreadable aside file")
			}
		})
	}
}

// ResetStore / Config.resetStore: the file is held aside, a new one starts (a new epoch, a floor), and the user
// content comes over at CarryOverHeld (R4-F4; held_test.go has the rest).
func TestOpenWriterResetHoldsTheFileAndCarriesUserContentLater(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	mustExec(t, db.db, `INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category) VALUES ('m1', 'acc', 'a@example.com', 'S', 'p', 'primary')`)
	mustExec(t, db.db, `INSERT INTO drafts (id, payload_json) VALUES ('d1', '{"body":"keep me"}')`)
	epoch := db.Epoch()
	_ = db.Close()
	reset, err := OpenWriterReset(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reset.Close()
	if !reset.WasReset() || reset.Epoch() == epoch || reset.ResetFloor() <= 0 {
		t.Fatalf("reset %v, epoch %q (was %q), floor %v", reset.WasReset(), reset.Epoch(), epoch, reset.ResetFloor())
	}
	if pending, err := reset.CarryOverPending(); !pending || err != nil {
		t.Fatalf("CarryOverPending before CarryOverHeld = %v, %v", pending, err)
	}
	if carried, err := reset.CarryOverHeld(context.Background()); carried != 1 || err != nil {
		t.Fatalf("CarryOverHeld = %d, %v", carried, err)
	}
	if n := count(t, reset.db, `SELECT count(*) FROM drafts`); n != 1 {
		t.Errorf("drafts = %d", n)
	}
	if n := count(t, reset.db, `SELECT count(*) FROM messages`); n != 0 {
		t.Errorf("messages = %d", n)
	}
	if pending, err := reset.CarryOverPending(); pending || err != nil {
		t.Fatalf("CarryOverPending = %v, %v", pending, err)
	}
}

// R4 go-core 4: a row the new schema refuses (here a NULL where the new table is NOT NULL) fails the carry-over
// and keeps the aside file. INSERT OR IGNORE dropped it silently and deleted the aside file.
func TestACarryOverRowTheNewSchemaRefusesFailsTheCopy(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	path := filepath.Join(dir, store.FileName)
	db := openStore(t, dir, store.Writer)
	mustExec(t, db.db, `DROP TABLE send_requests`)
	mustExec(t, db.db, `CREATE TABLE send_requests (id TEXT PRIMARY KEY NOT NULL, payload_json TEXT)`)
	mustExec(t, db.db, `INSERT INTO send_requests (id, payload_json) VALUES ('s1', NULL), ('s2', '{"status":"pending"}')`)
	mustExec(t, db.db, `INSERT INTO drafts (id, payload_json) VALUES ('d1', '{}')`)
	mustExec(t, db.db, `PRAGMA user_version = 999`)
	_ = db.Close()

	reopened := openStore(t, dir, store.Writer)
	pending, err := reopened.CarryOverPending()
	if !pending || err == nil || !strings.Contains(err.Error(), "send_requests") {
		t.Fatalf("CarryOverPending = %v, %v", pending, err)
	}
	if asides, _ := AsideFiles(path); len(asides) != 1 {
		t.Fatalf("aside files = %v", asides)
	}
	// All or nothing: the draft didn't come over either.
	if n := count(t, reopened.db, `SELECT count(*) FROM drafts`); n != 0 {
		t.Errorf("drafts = %d", n)
	}
}

// R4 go-core 4: a NOT NULL column without a DEFAULT in a carried table breaks the carry-over of every older file
// that lacks it. These are the ones the tables have always had; a new one needs a DEFAULT (or a carry-over test of
// its own and an entry here).
func TestCarriedTablesAddNoNotNullColumnWithoutADefault(t *testing.T) {
	requireSQLite(t)
	known := []string{
		"account_mail_sources.kind", "account_mail_sources.generation", "account_mail_sources.mode_changed_at",
		"mailbox_sync_preferences.mode", "mail_labels.title", "mail_labels.normalized_title", "mail_labels.created_at",
		"mail_labels.updated_at", "message_label_assignments.created_at", "message_label_exclusions.created_at",
		"message_seen_intents.desired_seen", "message_seen_intents.updated_at", "mail_queued_changes.message_id",
		"mail_queued_changes.kind", "mail_queued_changes.removed_keys", "mail_queued_changes.was_flagged",
		"mail_queued_changes.shown_at", "mail_confirmed_changes.account_id", "mail_confirmed_changes.operation_id",
		"mail_confirmed_changes.confirmed_at", "auto_done_log.label_id", "auto_done_log.account_id", "auto_done_log.done_at",
		"drafts.payload_json", "core_server_drafts.account_id", "core_server_drafts.mailbox_path",
		"core_server_drafts.uid_validity", "core_server_drafts.uid", "direct_send_intents.account_id",
		"direct_send_intents.state", "direct_send_intents.created_at", "direct_send_intents.updated_at",
		"send_requests.payload_json", "mail_intent_journal.account_id", "mail_intent_journal.kind",
		"mail_intent_journal.state", "mail_intent_journal.created_at", "mail_intent_journal.updated_at",
		"mail_intent_batch_operations.account_id", "mail_intent_batch_operations.canonical_operation",
		"mail_intent_batch_operations.created_at", "node_send_intents.source_generation",
		"node_send_intents.canonical_operation_sha256", "node_send_intents.state", "node_send_intents.created_at",
		"node_send_intents.updated_at", "node_bulk_jobs.account_id", "node_bulk_jobs.mailbox_path",
		"node_bulk_jobs.payload", "node_bulk_jobs.due_at", "node_bulk_jobs.created_at",
		"node_bulk_hidden.conversation_key", "mail_rule_message_actions.account_id",
		"mail_rule_message_actions.source_rule_ids_json", "mail_rule_message_actions.created_at",
		"mail_rule_run_items.message_id", "mail_rule_run_items.account_id", "mail_rule_run_items.actions_json",
		"mail_rule_run_items.state", "core_mutations.kind", "core_mutations.account_id",
		"core_mutations.idempotency_key", "core_mutations.payload_json", "core_mutations.state",
		"core_mutations.available_at", "core_mutations.created_at", "core_mutations.updated_at",
		// The definitions (schema 11, P6-u2): no file of an earlier version has these tables, so none of its rows
		// meets them; a later bump must add columns with defaults as above.
		"core_mail_rules.record_json", "core_mail_rules.updated_at", "core_mail_rule_status.revision",
		"core_inbox_splits.record_json", "core_inbox_splits.position", "core_inbox_splits.updated_at",
		"core_sender_split_overrides.record_id", "core_sender_split_overrides.target_split_id",
		"core_sender_split_overrides.updated_at", "core_reminder_returns.account_id",
		"core_reminder_returns.rfc_message_ids_json", "core_reminder_returns.subject", "core_reminder_returns.sender",
		"core_reminder_returns.returned_at", "core_reminder_return_messages.account_id",
		"core_inbox_notification_policies.policy", "core_definitions_import.imported_at",
		// The jobs (schema 13, P6-j): likewise new in their version.
		"core_jobs.kind", "core_jobs.account_id", "core_jobs.due_at", "core_jobs.run_at", "core_jobs.payload_json",
		"core_jobs.state", "core_jobs.created_at",
		// A Direct account's snoozes on the device (schema 14, P6-d1g): likewise.
		"core_direct_snoozes.account_id", "core_direct_snoozes.snoozed_at", "core_direct_snoozed_messages.position",
		// The user-record sync (schema 12, P6-u1): new tables, as the definitions above.
		"core_user_record_outbox.operation_id", "core_user_record_outbox.queued_seq", "core_user_record_remote.revision",
		"core_user_record_remote.deleted", "core_user_record_repull.account_ids_json", "core_user_record_sync_state.state_json",
		"core_user_record_kinds.active", "core_user_record_kinds.host", "core_user_record_inbox.kind",
		"core_user_record_inbox.entry",
		// The conversation objects (schema 23): new tables, as the definitions above.
		"core_conversation_state.conversation_key", "core_conversation_state.object_kind", "core_conversation_state.owner",
		"core_conversation_state.visibility", "core_conversation_object_outbox.payload",
		"core_conversation_object_outbox.operation_id",
		// The account registry (schema 27, CR-3): new tables, as the definitions above.
		"core_accounts.email", "core_accounts.username", "core_accounts.auth_kind", "core_accounts.imap_host",
		"core_accounts.imap_port", "core_accounts.imap_security", "core_accounts.smtp_host", "core_accounts.smtp_port",
		"core_accounts.smtp_security", "core_accounts.created_at", "core_accounts.updated_at",
		"core_account_deletions.created_at",
		// The activity log (schema 30, TF-14): a new table, as the definitions above.
		"core_activity.at", "core_activity.origin", "core_activity.action", "core_activity.target_kind",
		"core_activity.target_id", "core_activity.result",
		// Existing-mail runs (schema 32, #82): a new table, as the definitions above.
		"core_mail_rule_runs.rule_id", "core_mail_rule_runs.rule_revision", "core_mail_rule_runs.created_at",
		// The account purges (schema 34, ST-10): new tables, as the definitions above.
		"core_account_purges.started_at", "core_account_purge_messages.preserved",
	}
	db := openStore(t, t.TempDir(), store.Writer)
	for _, table := range carryOverTables {
		rows, err := db.db.Query(`SELECT name FROM pragma_table_info(?) WHERE "notnull" = 1 AND dflt_value IS NULL AND pk = 0`, table)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(known, table+"."+name) {
				t.Errorf("%s.%s is NOT NULL without a DEFAULT: an older file's rows can't carry over into it", table, name)
			}
		}
		rows.Close()
	}
}
