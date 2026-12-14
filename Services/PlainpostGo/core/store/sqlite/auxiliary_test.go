package sqlite

import (
	"context"
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// swiftFolderUnreadSQL is the query FolderUnreadCounts ported from Swift: every membership of the account,
// counted per folder. The reference for the cheaper one.
var swiftFolderUnreadSQL = `SELECT ` + folderKeySQL("mm.mailbox_path") + ` AS path,
        COUNT(DISTINCT CASE WHEN ` + unreadCondition("mm.mailbox_path") + ` THEN m.id END) AS unread
    FROM mailbox_messages mm
    JOIN messages m ON m.id = mm.message_id AND m.account_id = mm.account_id
    WHERE mm.account_id = ?
    GROUP BY 1`

// ST-3: the folder unread counts, driven from the account's unread messages, are Swift's rows exactly: every
// folder of the account (one with nothing unread too) with its count.
func TestFolderUnreadCountsMatchTheMembershipScan(t *testing.T) {
	requireSQLite(t)
	db := scaleStore(t)
	ctx := context.Background()
	// A folder whose mail is all read, a membership of another account's message, and one of a message that is gone:
	// the first is a row with 0, the others give their folder no row.
	for _, statement := range []string{
		`UPDATE messages SET is_seen = 1 WHERE id IN (SELECT message_id FROM mailbox_messages WHERE account_id = 'acc-c' AND mailbox_path = 'Folder3')`,
		`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) SELECT 'acc-c', 'Elsewhere', 1, 1, id FROM messages WHERE account_id = 'acc-a' LIMIT 1`,
		`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES ('acc-c', 'Gone', 1, 1, 'no-such-message')`,
		`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) SELECT 'acc-c', 'inbox', 9, 1, id FROM messages WHERE account_id = 'acc-c' AND is_seen = 0 LIMIT 1`,
	} {
		if err := db.ExecForTest(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, account := range []string{"acc-a", "acc-b", "acc-c", "acc-none"} {
		want := map[string]int{}
		rows, err := db.db.QueryContext(ctx, swiftFolderUnreadSQL, account)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var path string
			var unread int
			if err := rows.Scan(&path, &unread); err != nil {
				t.Fatal(err)
			}
			want[path] += unread
		}
		rows.Close()
		got, err := db.FolderUnreadCounts(ctx, account)
		if err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", account, got, want)
		}
		if account == "acc-c" {
			if unread, listed := got["Folder3"]; !listed || unread != 0 {
				t.Errorf("a folder with nothing unread: %d, listed %v", unread, listed)
			}
			if _, listed := got["Gone"]; listed {
				t.Error("a folder whose only membership has no message is listed")
			}
			if _, listed := got["Elsewhere"]; listed {
				t.Error("a folder whose only membership is another account's message is listed")
			}
		}
	}
}

// ST-3: the paths-only read lists the folders the counts do, with no count read behind it.
func TestFolderPathsAreTheFoldersOfTheCounts(t *testing.T) {
	requireSQLite(t)
	db := scaleStore(t)
	ctx := context.Background()
	for _, statement := range []string{
		`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) SELECT 'acc-c', 'Elsewhere', 1, 1, id FROM messages WHERE account_id = 'acc-a' LIMIT 1`,
		`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES ('acc-c', 'Gone', 1, 1, 'no-such-message')`,
		`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) SELECT 'acc-c', 'inbox', 9, 1, id FROM messages WHERE account_id = 'acc-c' AND is_seen = 0 LIMIT 1`,
	} {
		if err := db.ExecForTest(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	var paths []string
	db.trace = func(q string, _ []any) { paths = append(paths, q) }
	defer func() { db.trace = nil }()
	for _, account := range []string{"acc-a", "acc-b", "acc-c", "acc-none"} {
		counts, err := db.FolderUnreadCounts(ctx, account)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{}
		for path := range counts {
			want = append(want, path)
		}
		sort.Strings(want)
		paths = nil
		got, err := db.FolderPaths(ctx, account)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: folder paths %v, the counts' folders %v", account, got, want)
		}
		for _, q := range paths {
			if strings.Contains(q, "node_mirror_unread_counts") || strings.Contains(q, "is_seen") {
				t.Errorf("%s: the paths-only read counts unread mail:\n%s", account, q)
			}
		}
	}
}

func TestFolderUnreadCountsReadTheUnreadIndex(t *testing.T) {
	requireSQLite(t)
	db := scaleStore(t)
	var query string
	var args []any
	db.trace = func(q string, a []any) {
		if strings.Contains(q, "WITH RECURSIVE folders") {
			query, args = q, a
		}
	}
	if _, err := db.FolderUnreadCounts(context.Background(), "acc-a"); err != nil {
		t.Fatal(err)
	}
	db.trace = nil
	plan := strings.Join(explain(t, db, query, args), "\n  ")
	if !strings.Contains(plan, "messages_account_unread") {
		t.Errorf("the counts are not driven from the unread messages:\n  %s", plan)
	}
	if strings.Contains(plan, "SCAN mm") || strings.Contains(plan, "SCAN m ") {
		t.Errorf("the counts scan a table:\n  %s", plan)
	}
}

// A file made before an auxiliary index existed gets it from the maintenance pass, with no schema bump.
func TestMaintenanceAddsAMissingAuxiliaryIndex(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()
	// Schema 25 took the list into the schema, so the test names an index of its own: the file was made before it.
	previous := auxiliaryIndexes
	auxiliaryIndexes = append(append([]struct{ name, sql string }{}, previous...), struct{ name, sql string }{
		"messages_auxiliary_for_test", `CREATE INDEX IF NOT EXISTS messages_auxiliary_for_test ON messages (smart_category)`})
	t.Cleanup(func() { auxiliaryIndexes = previous })
	has := func() bool {
		var found bool
		if err := db.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name = 'messages_auxiliary_for_test')`).Scan(&found); err != nil {
			t.Fatal(err)
		}
		return found
	}
	if has() {
		t.Fatal("the file has an index it was made before")
	}
	result, err := db.Maintain(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if result.IndexesAdded != 1 || !has() {
		t.Fatalf("IndexesAdded=%d, index there %v", result.IndexesAdded, has())
	}
	if result, err = db.Maintain(ctx, time.Now()); err != nil || result.IndexesAdded != 0 {
		t.Fatalf("a second pass: %+v %v", result, err)
	}
	if version := pragma[int](t, db.db, "user_version"); version != SchemaVersion {
		t.Fatalf("the schema version moved to %d", version)
	}
}

// ST-9: an account's message count as two index-backed counts is the ownership rule's count, legacy rows without
// an account included, and no longer reads every message of the store.
func TestAccountMessageCountsMatchTheOwnershipRule(t *testing.T) {
	requireSQLite(t)
	db := scaleStore(t)
	ctx := context.Background()
	// Legacy rows (no account on the message): owned through their memberships, through their thread, shared by
	// two accounts (owned by neither), and deleted.
	for _, statement := range []string{
		`INSERT INTO threads (id, account_id, subject_normalized, participant_emails) VALUES ('legacy-thread', 'acc-b', 'legacy', '')`,
		`INSERT INTO messages (id, thread_id, from_email, subject, preview, smart_category, labels_json, mailbox_path, is_deleted) VALUES
			('legacy-member', NULL, 'a@example.test', 's', 'p', 'personal', '[]', 'INBOX', 0),
			('legacy-thread-owned', 'legacy-thread', 'a@example.test', 's', 'p', 'personal', '[]', 'INBOX', 0),
			('legacy-shared', NULL, 'a@example.test', 's', 'p', 'personal', '[]', 'INBOX', 0),
			('legacy-deleted', NULL, 'a@example.test', 's', 'p', 'personal', '[]', 'INBOX', 1)`,
		`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES
			('acc-a', 'Legacy', 1, 1, 'legacy-member'),
			('acc-a', 'Legacy', 1, 2, 'legacy-shared'),
			('acc-b', 'Legacy', 1, 2, 'legacy-shared'),
			('acc-a', 'Legacy', 1, 3, 'legacy-deleted')`,
	} {
		if err := db.ExecForTest(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	accounts := []string{"acc-a", "acc-b", "acc-c", "acc-none"}
	_, perAccount, err := db.MessageCounts(ctx, accounts)
	if err != nil {
		t.Fatal(err)
	}
	for index, account := range accounts {
		var want int
		if err := db.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages m LEFT JOIN threads t ON t.id = m.thread_id
			WHERE m.is_deleted = 0 AND `+accountOwnership, ownershipArgs(account)...).Scan(&want); err != nil {
			t.Fatal(err)
		}
		got, err := db.AccountActiveMessageCount(ctx, account)
		if err != nil {
			t.Fatal(err)
		}
		if got != want || perAccount[index] != want {
			t.Errorf("%s: %d (in MessageCounts %d), want the ownership rule's %d", account, got, perAccount[index], want)
		}
	}
	plan := strings.Join(explain(t, db, accountActiveCountSQL, ownershipArgs("acc-a")), "\n  ")
	if strings.Contains(plan, "SCAN m") {
		t.Errorf("the count reads every message:\n  %s", plan)
	}
}
