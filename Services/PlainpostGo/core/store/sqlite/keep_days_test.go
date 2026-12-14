package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// H7 + L1 + L13: keep_days is stored under client.carried. so it survives a schema-bump carry-over,
// saving SaveSyncPreferences with KeepDays == nil deletes it, and DirectWindowedSearchAccounts
// matches lowercase "inbox" scopes case-insensitively.
func TestKeepDaysCarryOverClearAndLowercaseInboxScope(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(ctx, dir, store.Writer)
	if err != nil {
		t.Fatal(err)
	}

	if err := applyJournal(t, db, "SaveSyncPreferences", map[string]any{
		"accountID":                 "acc-1",
		"downloadCompleteHistory":   false,
		"recentMessageLimit":        100,
		"realTimeMonitoringEnabled": true,
		"keepDays":                  180,
	}, nil); err != nil {
		t.Fatal(err)
	}

	got, err := db.SyncKeepDays(ctx, "acc-1")
	if err != nil || got == nil || *got != 180 {
		t.Fatalf("SyncKeepDays = %v, %v; want 180", got, err)
	}

	// H7: Verify the stored key sits under carriedMetaPrefix and survives a real schema-bump carry-over.
	var storedKey string
	if err := db.db.QueryRowContext(ctx, `SELECT key FROM core_store_meta WHERE key = ?`,
		syncKeepDaysMetaPrefix+"acc-1").Scan(&storedKey); err != nil {
		t.Fatalf("keep_days key missing under carriedMetaPrefix: %v", err)
	}
	if err := db.ExecForTest(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, SchemaVersion-1)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Reopening after a version downgrade triggers the real carry-over into a fresh store file.
	reopened, err := Open(ctx, dir, store.Writer)
	if err != nil {
		t.Fatalf("reopen after schema bump: %v", err)
	}
	defer reopened.Close()
	carried, err := reopened.SyncKeepDays(ctx, "acc-1")
	if err != nil || carried == nil || *carried != 180 {
		t.Fatalf("H7: SyncKeepDays after carry-over = %v, %v; want 180", carried, err)
	}

	// L1: Saving with KeepDays omitted (nil) removes the stored key so count-based mode can be restored.
	if err := applyJournal(t, reopened, "SaveSyncPreferences", map[string]any{
		"accountID":                 "acc-1",
		"downloadCompleteHistory":   false,
		"recentMessageLimit":        50,
		"realTimeMonitoringEnabled": true,
	}, nil); err != nil {
		t.Fatal(err)
	}
	cleared, err := reopened.SyncKeepDays(ctx, "acc-1")
	if err != nil || cleared != nil {
		t.Fatalf("L1: SyncKeepDays after clearing = %v, %v; want nil", cleared, err)
	}

	// L13: Lowercase "inbox" mailbox path in scope matches "INBOX" cursor case-insensitively.
	if err := reopened.ExecForTest(ctx, `
		INSERT INTO account_mail_sources (account_id, kind, mode, generation, mode_changed_at)
		VALUES ('acc-1', 'direct', NULL, 1, 0);
		INSERT INTO mailboxes (id, account_id, name, path, special_use, is_selectable)
		VALUES ('mb-inbox', 'acc-1', 'Inbox', 'inbox', '\Inbox', 1);
		INSERT INTO core_sync_cursors (account_id, mailbox_path, uid_validity, cursor, floor, history_complete, baseline)
		VALUES ('acc-1', 'INBOX', 10, 'c1', 50, 0, 0);
	`); err != nil {
		t.Fatal(err)
	}
	found, err := reopened.DirectWindowedSearchAccounts(ctx, SearchScope{MailboxIDs: []string{"mb-inbox"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].AccountID != "acc-1" || len(found[0].Folders) != 1 {
		b, _ := json.Marshal(found)
		t.Fatalf("L13: DirectWindowedSearchAccounts(lowercase inbox) = %s, want acc-1 INBOX", string(b))
	}
}
