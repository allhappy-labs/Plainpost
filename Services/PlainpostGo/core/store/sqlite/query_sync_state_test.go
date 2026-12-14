//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// syncStateCase is one case of testdata/query-fixture-sync-state-expected.json (CoreSyncStateQueryFixtureTests).
// The rows cases are what the Swift store's statements read; the store cases (its methods' answers) are Swift's
// own, checked again through the core by SyncStateCoreReadsTests.
type syncStateCase struct {
	Name       string          `json:"name"`
	Kind       string          `json:"kind"`
	Op         string          `json:"op"`
	AccountID  string          `json:"accountID"`
	AccountIDs []string        `json:"accountIDs"`
	Result     json.RawMessage `json:"result"`
}

func loadSyncStateFixture(t testing.TB) []syncStateCase {
	t.Helper()
	text, err := os.ReadFile("testdata/query-fixture-sync-state-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []syncStateCase `json:"cases"`
	}
	if err := json.Unmarshal(text, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture.Cases
}

// TestSyncStateQueriesMatchSwiftStore answers every rows case of the Swift dump with the core's sync-state reads,
// over the same rows, and compares them as JSON values.
func TestSyncStateQueriesMatchSwiftStore(t *testing.T) {
	requireSQLite(t)
	db := openStore(t, t.TempDir(), store.Writer)
	seed, err := os.ReadFile("testdata/query-fixture-sync-state-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := db.Update(ctx, func(tx *sql.Tx) error {
		return execAppScript(context.Background(), tx, string(seed))
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	ran := map[string]int{}
	for _, c := range loadSyncStateFixture(t) {
		if c.Kind != "rows" {
			continue
		}
		t.Run(c.Name, func(t *testing.T) {
			var got any
			switch c.Op {
			case "syncPreferences":
				preferences, modes, err := db.StoredSyncPreferences(ctx, c.AccountID)
				if err != nil {
					t.Fatal(err)
				}
				mailboxes := []any{}
				for _, m := range modes {
					mailboxes = append(mailboxes, map[string]any{"mailboxPath": m.MailboxPath, "mode": m.Mode})
				}
				answer := map[string]any{"mailboxes": mailboxes}
				if preferences != nil {
					answer["preferences"] = map[string]any{
						"downloadCompleteHistory":   preferences.DownloadCompleteHistory,
						"recentMessageLimit":        preferences.RecentMessageLimit,
						"realTimeMonitoringEnabled": preferences.RealTimeMonitoringEnabled,
					}
				}
				got = answer
			case "syncStatus":
				states, err := db.SyncStatus(ctx, c.AccountIDs)
				if err != nil {
					t.Fatal(err)
				}
				accounts := []any{}
				for _, s := range states {
					mailboxes := []any{}
					for _, m := range s.Mailboxes {
						row := map[string]any{"mailboxPath": m.MailboxPath, "phase": m.Phase, "downloaded": m.Downloaded,
							"complete": m.Complete, "baselineComplete": m.BaselineComplete, "updatedAt": m.UpdatedAt}
						if m.EstimatedTotal != nil {
							row["estimatedTotal"] = *m.EstimatedTotal
						}
						if m.LastError != nil {
							row["lastError"] = *m.LastError
						}
						mailboxes = append(mailboxes, row)
					}
					account := map[string]any{"accountID": s.AccountID, "mailboxes": mailboxes}
					if s.SourceChangedAt != nil {
						account["sourceChangedAt"] = *s.SourceChangedAt
					}
					if s.MirrorBootstrapUpdatedAt != nil {
						account["mirrorBootstrapUpdatedAt"] = *s.MirrorBootstrapUpdatedAt
					}
					accounts = append(accounts, account)
				}
				got = accounts
			default:
				t.Fatalf("unknown op %q", c.Op)
			}
			gotJSON, _ := json.Marshal(got)
			var left, right any
			_ = json.Unmarshal(gotJSON, &left)
			_ = json.Unmarshal(c.Result, &right)
			l, _ := json.Marshal(left)
			r, _ := json.Marshal(right)
			if string(l) != string(r) {
				t.Errorf("differs from Swift:\nswift: %s\ncore:  %s", r, l)
			}
		})
		ran[c.Op]++
	}
	if ran["syncPreferences"] < 8 || ran["syncStatus"] < 3 {
		t.Fatalf("ran %v", ran)
	}
}

// TestSyncStatusReadsTheNodeMirrorProgress pins the P6-f fields: the bootstrap row's flags (absent without the row)
// and the links listed in its current snapshot generation (generation 0 without the row), per account.
func TestSyncStatusReadsTheNodeMirrorProgress(t *testing.T) {
	requireSQLite(t)
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()
	for _, id := range []string{"m1", "m2", "m3", "m4"} {
		execArgs(t, db.db, `INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category) VALUES (?, 'acc', 'a@example.com', 'S', 'p', 'primary')`, id)
	}
	lmb := "0123456789012345678901234567890123456789012"
	execArgs(t, db.db, `INSERT INTO node_mirror_account_bootstrap (account_id, node_id, logical_mailbox_id, snapshot_cursor,
        complete, snapshot_generation, ever_complete, updated_at) VALUES ('acc', 'node', ?, '', 0, 2, 1, 10)`, lmb)
	links := []struct {
		account, node, message string
		generation             int
	}{{"acc", "n1", "m1", 2}, {"acc", "n2", "m2", 2}, {"acc", "n3", "m3", 1}, {"other", "n4", "m4", 0}}
	for _, l := range links {
		execArgs(t, db.db, `INSERT INTO node_mirror_message_links (account_id, node_message_id, message_id, hydration_state,
            snapshot_generation) VALUES (?, ?, ?, 'complete', ?)`, l.account, l.node, l.message, l.generation)
	}
	states, err := db.SyncStatus(ctx, []string{"acc", "other", "none"})
	if err != nil {
		t.Fatal(err)
	}
	acc, other, none := states[0], states[1], states[2]
	if acc.MirrorBootstrapComplete == nil || *acc.MirrorBootstrapComplete || acc.MirrorBootstrapEverComplete == nil ||
		!*acc.MirrorBootstrapEverComplete || acc.MirrorListedCount != 2 {
		t.Fatalf("acc: complete %v ever %v listed %d, want false true 2", acc.MirrorBootstrapComplete,
			acc.MirrorBootstrapEverComplete, acc.MirrorListedCount)
	}
	if other.MirrorBootstrapComplete != nil || other.MirrorBootstrapEverComplete != nil || other.MirrorListedCount != 1 {
		t.Fatalf("other (no bootstrap row, generation 0): %+v", other)
	}
	if none.MirrorBootstrapComplete != nil || none.MirrorListedCount != 0 {
		t.Fatalf("none: %+v", none)
	}
}

func execArgs(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}
