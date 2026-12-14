//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Scroll past the window (phase 2): a folder-backed list leaves out the rows older than the highest edge among its
// account-folders and says on its last page whether older mail can be loaded.

// cutOracle is the list's rows without a cut (whole, page by page), keeping those whose newest message is at or after
// cut: what a list cut at cut lists.
// A cut of -Inf keeps every row (an undated one too).
func cutOracle(t *testing.T, db *DB, q RowsQuery, cut float64) []string {
	t.Helper()
	all, err := db.listRows(context.Background(), q, nil, 100_000)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range all {
		if math.IsInf(cut, -1) || r.key.returned != nil || r.key.sentAt != nil && *r.key.sentAt >= cut {
			ids = append(ids, r.row.Newest.ID)
		}
	}
	return ids
}

func lastPage(t *testing.T, db *DB, q RowsQuery) RowsPage {
	t.Helper()
	q.Limit = 1000
	page, err := db.MailboxRows(context.Background(), q, "", "fp")
	if err != nil {
		t.Fatal(err)
	}
	if page.Next != "" {
		t.Fatal("the list has more than one page")
	}
	return page
}

func f64(v float64) *float64 { return &v }

func TestOlderMailCutsTheFolderBackedLists(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := rowsStore(t, 600, 5, false)
	// acc-a's window reaches further back than acc-b's: All Inboxes cuts at acc-b's (the higher one).
	cutA, cutB := 1_790_000_000.0+120*600, 1_790_000_000.0+200*600
	if err := db.SeedOlderMail(ctx, []OlderMailSeed{{AccountID: "acc-a", Cut: cutA},
		{AccountID: "acc-b", Cut: cutB, Folders: []OlderMailFolderSeed{{Path: "Archive", Cut: f64(cutB - 100*600)}}}}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		list store.MailboxQuery
		cut  float64
	}{
		{"all inboxes", store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts()}, cutB},
		{"one inbox", store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("acc-a")}, cutA},
		{"a paged folder", store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-b", Path: "Archive"}, cutB - 100*600},
		{"done", store.MailboxQuery{Kind: store.ListDone, Done: []store.DonePaths{{AccountID: "acc-a", Archive: "Archive", Excluded: []string{"INBOX"}}}}, cutA},
	}
	for _, c := range cases {
		for _, grouping := range []Grouping{GroupConversations, GroupMessages} {
			if grouping == GroupMessages && c.list.Kind == store.ListDone {
				continue
			}
			q := RowsQuery{List: c.list, Grouping: grouping}
			want := cutOracle(t, db, q, c.cut)
			whole, err := db.listRows(ctx, q, nil, 100_000)
			if err != nil {
				t.Fatal(err)
			}
			if len(want) < 5 || len(want) == len(whole) {
				t.Fatalf("%s: %d of %d rows above the cut: not a test", c.name, len(want), len(whole))
			}
			for _, limit := range []int{1, 7, 1000} {
				q.Limit = limit
				if got := slices.Concat(pageThrough(t, db, q, "fp")...); !slices.Equal(got, want) {
					t.Fatalf("%s (grouping %d, limit %d): rows\n%v\nwant\n%v", c.name, grouping, limit, got, want)
				}
			}
			page := lastPage(t, db, q)
			if page.Older == nil || page.Older.Failed {
				t.Fatalf("%s: older = %+v; want available", c.name, page.Older)
			}
		}
	}
	// An Inbox split tab (Important, with every message there: Smart Inbox off), by conversation and by message.
	tc := TriageContext{Now: time.Unix(1_800_000_000, 0), Location: time.UTC}
	for _, grouping := range []Grouping{GroupConversations, GroupMessages} {
		q := RowsQuery{Split: &SplitQuery{Triage: tc, Accounts: store.AllAccounts(), SplitID: "important"}, Grouping: grouping}
		want := cutOracle(t, db, q, cutB)
		if len(want) < 5 {
			t.Fatalf("split (grouping %d): %d rows above the cut: not a test", grouping, len(want))
		}
		for _, limit := range []int{1, 7, 1000} {
			q.Limit = limit
			if got := slices.Concat(pageThrough(t, db, q, "fp")...); !slices.Equal(got, want) {
				t.Fatalf("split (grouping %d, limit %d): rows\n%v\nwant\n%v", grouping, limit, got, want)
			}
		}
		if older := lastPage(t, db, q).Older; older == nil {
			t.Fatalf("split (grouping %d) answers no older mail", grouping)
		}
	}
	// A page with a next says nothing about older mail.
	page, err := db.MailboxRows(ctx, RowsQuery{List: cases[0].list, Limit: 2}, "", "fp")
	if err != nil || page.Next == "" || page.Older != nil {
		t.Fatalf("a first page = next %q, older %+v, %v", page.Next, page.Older, err)
	}
	// Starred pages too (device views page too): each account's starred view waits at its window's floor, so the
	// list waits at the higher one.
	flagged := RowsQuery{List: store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts()}}
	if got, want := slices.Concat(pageThrough(t, db, RowsQuery{List: flagged.List, Limit: 1000}, "fp")...), cutOracle(t, db, flagged, cutB); !slices.Equal(got, want) {
		t.Fatalf("flagged rows\n%v\nwant\n%v", got, want)
	}
	if older := lastPage(t, db, flagged).Older; older == nil || older.Failed {
		t.Fatalf("flagged older = %+v; want available", older)
	}
}

func TestOlderMailStates(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := rowsStore(t, 200, 9, false)
	cut := 1_790_000_000.0 + 60*600
	failedAt := 1_800_000_000.0
	if err := db.SeedOlderMail(ctx, []OlderMailSeed{{AccountID: "acc-a", Cut: cut, Folders: []OlderMailFolderSeed{
		{Path: "INBOX", FailedAt: &failedAt}, {Path: "Archive", Exhausted: true}}}}); err != nil {
		t.Fatal(err)
	}
	inbox := RowsQuery{List: store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-a", Path: "INBOX"}}
	archive := RowsQuery{List: store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-a", Path: "Archive"}}
	other := RowsQuery{List: store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-b", Path: "INBOX"}}
	if older := lastPage(t, db, inbox).Older; older == nil || !older.Failed || older.RetryAfter != failedAt+OlderMailRetryDelay {
		t.Fatalf("a failed folder's older = %+v", older)
	}
	if older := lastPage(t, db, archive).Older; older != nil {
		t.Fatalf("an exhausted folder's older = %+v", older)
	}
	if got, want := len(lastPage(t, db, archive).Rows), len(cutOracle(t, db, archive, math.Inf(-1))); got != want {
		t.Fatalf("an exhausted folder lists %d of %d rows", got, want)
	}
	if older := lastPage(t, db, other).Older; older != nil {
		t.Fatalf("an account without a window's older = %+v", older)
	}
	// Rows between two cuts: what a step that moved the edge made appear.
	between, err := db.HasRowsBetween(ctx, inbox, cut-3600*24*30, cut)
	if err != nil || !between {
		t.Fatalf("rows between = %v, %v", between, err)
	}
	if between, err = db.HasRowsBetween(ctx, inbox, cut, cut); err != nil || between {
		t.Fatalf("rows between equal cuts = %v, %v", between, err)
	}
	// A Node that stopped paging mailboxes (an older Node after a restore): the list is whole again.
	if _, err := db.SetNodeFeatures(ctx, seedOlderMailNode, []string{}); err != nil {
		t.Fatal(err)
	}
	if older := lastPage(t, db, inbox).Older; older != nil {
		t.Fatalf("an older Node's older = %+v", older)
	}
}

// The device's AI classification reads only mail inside a windowed Node account's window: below the window's floor is
// mail the user paged in or searched for.
func TestSmartInboxInputsLeaveOutMailBelowTheWindow(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := rowsStore(t, 200, 11, false)
	before, err := db.SmartInboxInputs(ctx, nil, nil, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	floor := 1_790_000_000.0 + 60*600
	if err := db.SeedOlderMail(ctx, []OlderMailSeed{{AccountID: "acc-a", Cut: floor}}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateNodeMirrorPaging(ctx, "acc-a", func(current *NodeMirrorPaging, _ NodeMirrorAccountBootstrap) *NodeMirrorPaging {
		current.FloorSentAt = &floor
		return current
	}); err != nil {
		t.Fatal(err)
	}
	after, err := db.SmartInboxInputs(ctx, nil, nil, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := db.query(ctx, `SELECT id FROM messages WHERE account_id = 'acc-a' AND sent_at < ?`, floor)
	if err != nil {
		t.Fatal(err)
	}
	below := map[string]bool{}
	for ids.Next() {
		var id string
		if err := ids.Scan(&id); err != nil {
			t.Fatal(err)
		}
		below[id] = true
	}
	ids.Close()
	if len(below) == 0 {
		t.Fatal("no mail below the floor: not a test")
	}
	var want []string
	for _, input := range before {
		if !below[input.Message.ID] {
			want = append(want, input.Message.ID)
		}
	}
	var got []string
	for _, input := range after {
		got = append(got, input.Message.ID)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("inputs below the window: got %d, want %d", len(got), len(want))
	}
}

// A windowed Direct mailbox's cut reads every message the device holds there; a list reads it on every page. It is
// read again only once the change log moves (every write that changes a list logs a change in its transaction).
func TestDirectOlderMailCutIsReadAgainOnlyAfterAChange(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := rowsStore(t, 600, 5, false)
	if err := db.SeedOlderMail(ctx, []OlderMailSeed{{AccountID: "acc-a", Direct: true, Folders: []OlderMailFolderSeed{{Path: "INBOX"}}}}); err != nil {
		t.Fatal(err)
	}
	cut := func() float64 {
		t.Helper()
		folder, err := db.DirectOlderMailFolder(ctx, "acc-a", "INBOX")
		if err != nil || folder == nil {
			t.Fatalf("windowed folder = %+v, %v", folder, err)
		}
		return folder.Cut
	}
	first := cut()
	if first == 0 {
		t.Fatal("no cut: not a test")
	}
	// A write the change log doesn't see (only a test makes one): the cut read before stands.
	if err := db.ExecForTest(ctx, `UPDATE messages SET sent_at = ? WHERE id IN (SELECT message_id FROM mailbox_messages
        WHERE account_id = 'acc-a' AND mailbox_path = 'INBOX') AND sent_at = ?`, first-86_400, first); err != nil {
		t.Fatal(err)
	}
	if got := cut(); got != first {
		t.Fatalf("cut before a change = %v; want the one read before, %v", got, first)
	}
	if err := db.ExecForTest(ctx, `INSERT INTO core_changes (kind, created) VALUES ('mailboxChanged', 0)`); err != nil {
		t.Fatal(err)
	}
	if got := cut(); got != first-86_400 {
		t.Fatalf("cut after a change = %v; want %v", got, first-86_400)
	}
}

// The memo follows only the changes that can move a cut: a change in another account leaves an account's cuts, a
// change naming messages updates them from those messages alone (a newly older one lowers the cut, the oldest one's
// going reads it again), and a change that names no message reads it again whole.
func TestDirectOlderMailCutFollowsItsAccountsChanges(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := rowsStore(t, 600, 5, false)
	if err := db.SeedOlderMail(ctx, []OlderMailSeed{{AccountID: "acc-a", Direct: true, Folders: []OlderMailFolderSeed{{Path: "INBOX"}}}}); err != nil {
		t.Fatal(err)
	}
	cut := func() float64 {
		t.Helper()
		folder, err := db.DirectOlderMailFolder(ctx, "acc-a", "INBOX")
		if err != nil || folder == nil {
			t.Fatalf("windowed folder = %+v, %v", folder, err)
		}
		return folder.Cut
	}
	inbox := func(order string) string {
		t.Helper()
		var id string
		if err := db.db.QueryRowContext(ctx, `SELECT m.id FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id
            WHERE mm.account_id = 'acc-a' AND mm.mailbox_path = 'INBOX' AND m.sent_at IS NOT NULL
            ORDER BY m.sent_at `+order+`, m.id LIMIT 1`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	change := func(kind, ids, accounts string) {
		t.Helper()
		if err := db.ExecForTest(ctx, `INSERT INTO core_changes (kind, ids, account_ids, created) VALUES (?, ?, ?, 0)`, kind, ids, accounts); err != nil {
			t.Fatal(err)
		}
	}
	silently := func(query string, args ...any) {
		t.Helper()
		if err := db.ExecForTest(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	first, oldest, newest := cut(), inbox("ASC"), inbox("DESC")
	if first == 0 {
		t.Fatal("no cut: not a test")
	}
	// Writes the change log doesn't name (only a test makes them) show which changes read the cut again.
	silently(`UPDATE messages SET sent_at = ? WHERE id = ?`, first-86_400, oldest)
	change("mailboxChanged", `["other"]`, `["acc-other"]`)
	if got := cut(); got != first {
		t.Fatalf("after another account's change: cut %v, want %v standing", got, first)
	}
	change("mailboxChanged", `["`+newest+`"]`, `["acc-a"]`)
	if got := cut(); got != first {
		t.Fatalf("after a change naming a newer message: cut %v, want %v standing", got, first)
	}
	silently(`UPDATE messages SET sent_at = ? WHERE id = ?`, first-2*86_400, newest)
	change("mailboxChanged", `["`+newest+`"]`, `["acc-a"]`)
	if got := cut(); got != first-2*86_400 {
		t.Fatalf("after a change naming a message now older: cut %v, want %v", got, first-2*86_400)
	}
	silently(`UPDATE messages SET is_deleted = 1 WHERE id = ?`, newest)
	change("mailboxChanged", `["`+newest+`"]`, `["acc-a"]`)
	if got := cut(); got != first-86_400 {
		t.Fatalf("after the oldest one went: cut %v, want %v read again", got, first-86_400)
	}
	silently(`UPDATE messages SET sent_at = ? WHERE id = ?`, first-3*86_400, oldest)
	change("labelsChanged", `[]`, `[]`)
	if got := cut(); got != first-3*86_400 {
		t.Fatalf("after a change naming no message: cut %v, want %v read again", got, first-3*86_400)
	}
}

// The memo keeps a bounded number of cuts however often a mailbox's floor moves.
func TestDirectOlderMailCutMemoIsBounded(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := rowsStore(t, 600, 5, false)
	if err := db.SeedOlderMail(ctx, []OlderMailSeed{{AccountID: "acc-a", Direct: true, Folders: []OlderMailFolderSeed{{Path: "INBOX"}}}}); err != nil {
		t.Fatal(err)
	}
	for floor := 300; floor > 100; floor-- {
		if err := db.ExecForTest(ctx, `UPDATE core_sync_cursors SET floor = ? WHERE account_id = 'acc-a' AND mailbox_path = 'INBOX'`, floor); err != nil {
			t.Fatal(err)
		}
		if folder, err := db.DirectOlderMailFolder(ctx, "acc-a", "INBOX"); err != nil || folder == nil {
			t.Fatalf("windowed folder = %+v, %v", folder, err)
		}
	}
	if n := directCutEntries(db); n > directCutsPerAccount {
		t.Fatalf("the memo holds %d cuts after 200 floors, want at most %d", n, directCutsPerAccount)
	}
}

// directCutEntries is how many cuts db's memo holds.
func directCutEntries(db *DB) int {
	db.directCuts.mu.Lock()
	defer db.directCuts.mu.Unlock()
	n := 0
	for _, account := range db.directCuts.accounts {
		n += len(account.cuts)
	}
	return n
}
