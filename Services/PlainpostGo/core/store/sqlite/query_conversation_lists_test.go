//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The per-conversation lists (label, muted, contact) on MailboxRows (#32, C3): docs/plans/2026-11-21-core-api-cursors-design.md.

// listsStore is rowsStore with the label "L" on every fourth message (by id) and answers each message's account and
// normalized Message-ID (SeedMailbox writes <id@seed.invalid>).
func listsStore(tb testing.TB, n int, seed uint64) (*DB, []store.MailboxListMessage) {
	tb.Helper()
	db := rowsStore(tb, n, seed, true)
	all, err := db.MailboxPage(context.Background(), store.MailboxQuery{Kind: store.ListSmartInbox, Accounts: store.AllAccounts(), Limit: 100_000})
	if err != nil {
		tb.Fatal(err)
	}
	var labelled []string
	for i, m := range all {
		if i%4 == 0 {
			labelled = append(labelled, m.ID)
		}
	}
	if _, err := db.SeedMailboxLabels(context.Background(), nil, []LabelSeed{{LabelID: "L", MessageIDs: labelled}}, 1); err != nil {
		tb.Fatal(err)
	}
	// smartInbox has no owner: read the accounts.
	owners, err := db.queryStrings(context.Background(), `SELECT id || ' ' || account_id FROM messages ORDER BY id`)
	if err != nil {
		tb.Fatal(err)
	}
	accounts := map[string]string{}
	for _, row := range owners {
		id, account, _ := strings.Cut(row, " ")
		accounts[id] = account
	}
	for i := range all {
		account := accounts[all[i].ID]
		all[i].AccountID = &account
	}
	return db, all
}

func seedRoot(id string) string { return id + "@seed.invalid" }

// rowsOracle is threadedRows over messages (threadedRowsOracle's grouping and order).
func rowsOracle(messages []store.MailboxListMessage) []string {
	groups := map[string][]store.MailboxListMessage{}
	for _, m := range messages {
		groups[rowKeyOf(m)] = append(groups[rowKeyOf(m)], m)
	}
	var newest []store.MailboxListMessage
	for _, g := range groups {
		slices.SortStableFunc(g, newerFirst)
		newest = append(newest, g[0])
	}
	slices.SortFunc(newest, func(a, b store.MailboxListMessage) int {
		if c := byDateNoneLast(a, b); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	ids := make([]string, len(newest))
	for i, m := range newest {
		ids[i] = m.ID
	}
	return ids
}

// TestMailboxRowsPerConversationListsAreThreadedRows: the label, muted (one roots list, few or many roots, and each
// account's own) and contact lists, followed through next from page 1, are threadedRows over the whole list
// MailboxPage reads, for several page sizes; with accountRoots, a root finds only its own account's mail.
func TestMailboxRowsPerConversationListsAreThreadedRows(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db, all := listsStore(t, 700, 9)
	var manyRoots, fewRoots []string
	byAccount := map[string][]string{}
	for i, m := range all {
		if i%5 == 0 {
			manyRoots = append(manyRoots, seedRoot(m.ID))
			byAccount[*m.AccountID] = append(byAccount[*m.AccountID], seedRoot(m.ID))
		}
	}
	fewRoots = manyRoots[:3]
	entries := []store.AccountRoots{{AccountID: "acc-a", Roots: byAccount["acc-a"]}, {AccountID: "acc-b", Roots: byAccount["acc-b"]}}
	lists := map[string]store.MailboxQuery{
		"label":            {Kind: store.ListLabel, LabelID: "L", Accounts: store.AllAccounts()},
		"label one":        {Kind: store.ListLabel, LabelID: "L", Accounts: store.OnlyAccounts("acc-a")},
		"muted many":       {Kind: store.ListMuted, Roots: manyRoots, Accounts: store.AllAccounts()},
		"muted few":        {Kind: store.ListMuted, Roots: fewRoots, Accounts: store.AllAccounts()},
		"muted by account": {Kind: store.ListMuted, AccountRoots: entries, Accounts: store.AllAccounts()},
		"muted by one":     {Kind: store.ListMuted, AccountRoots: entries, Accounts: store.OnlyAccounts("acc-b")},
		"contact":          {Kind: store.ListContact, Address: "s3@x.test", OwnAddresses: []string{"s7@x.test"}, Accounts: store.AllAccounts()},
	}
	for name, list := range lists {
		q := list
		q.Limit = 100_000
		whole, err := db.MailboxPage(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		want := rowsOracle(whole)
		if len(want) < 3 {
			t.Fatalf("%s: only %d rows", name, len(want))
		}
		for _, limit := range []int{1, 7, 50, 1000} {
			pages := pageThrough(t, db, RowsQuery{List: list, Limit: limit}, "fp")
			if got := slices.Concat(pages...); !slices.Equal(got, want) {
				t.Fatalf("%s, limit %d: rows\n%v\nwant\n%v", name, limit, got, want)
			}
		}
	}
	// accountRoots is each account's own read, merged.
	var perAccount []store.MailboxListMessage
	for _, entry := range entries {
		found, err := db.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListMuted, Roots: entry.Roots,
			Accounts: store.OnlyAccounts(entry.AccountID), Limit: 100_000})
		if err != nil {
			t.Fatal(err)
		}
		perAccount = append(perAccount, found...)
	}
	merged, err := db.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListMuted, AccountRoots: entries, Accounts: store.AllAccounts(), Limit: 100_000})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rowsOracle(merged), rowsOracle(perAccount); !slices.Equal(got, want) {
		t.Fatalf("accountRoots: %v, want each account's %v", got, want)
	}
	// Another account's roots find nothing.
	swapped := []store.AccountRoots{{AccountID: "acc-a", Roots: byAccount["acc-b"]}, {AccountID: "acc-b", Roots: byAccount["acc-a"]}}
	if none, err := db.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListMuted, AccountRoots: swapped, Accounts: store.AllAccounts(), Limit: 100}); err != nil || len(none) != 0 {
		t.Errorf("another account's roots: %d rows, %v", len(none), err)
	}
	// A row of these lists speaks for its message alone.
	rows, err := db.MailboxRows(ctx, RowsQuery{List: lists["contact"], Limit: 50}, "", "fp")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows.Rows {
		if r.Count != 1 || r.Unread != !r.Newest.IsSeen {
			t.Errorf("%s: count %d, unread %v (seen %v)", r.Newest.ID, r.Count, r.Unread, r.Newest.IsSeen)
		}
	}
	// MailboxPage with accountRoots keeps its order (newest first, the greater id first) and its limit.
	page, err := db.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListMuted, AccountRoots: entries, Accounts: store.AllAccounts(), Limit: 10})
	if err != nil || len(page) != 10 {
		t.Fatalf("%d rows, %v", len(page), err)
	}
	if !slices.EqualFunc(page, merged[:10], func(a, b store.MailboxListMessage) bool { return a.ID == b.ID }) {
		t.Errorf("limit 10 isn't the list's first 10")
	}
	for i := 1; i < len(merged); i++ {
		if c := byDateNoneLast(merged[i-1], merged[i]); c > 0 || c == 0 && merged[i-1].ID < merged[i].ID {
			t.Fatalf("MailboxPage order broken at %d: %s, %s", i, merged[i-1].ID, merged[i].ID)
		}
	}
}

// TestPerConversationRowsPageTime logs page 1 and page N of the label, muted and contact lists on a 30,000-message
// store, beside MailboxPage re-read from zero as "load more" does today. These statements compute their candidates
// in full each read, so it checks page N within twice page 1, not that page 1 is small.
func TestPerConversationRowsPageTime(t *testing.T) {
	requireSQLite(t)
	if raceEnabled || testing.Short() {
		t.Skip("timing is meaningless under -race (and slow in -short): go test -tags \"libsqlite3 sqlite_omit_load_extension\" -run TestPerConversationRowsPageTime -v ./core/store/sqlite")
	}
	ctx := context.Background()
	db, all := listsStore(t, 30_000, 11)
	var roots []string
	for i, m := range all {
		if i%3 == 0 {
			roots = append(roots, seedRoot(m.ID))
		}
	}
	for _, list := range []struct {
		name string
		q    store.MailboxQuery
	}{
		{"label", store.MailboxQuery{Kind: store.ListLabel, LabelID: "L", Accounts: store.AllAccounts()}},
		{"muted", store.MailboxQuery{Kind: store.ListMuted, Roots: roots[:400], Accounts: store.AllAccounts()}},
		{"contact", store.MailboxQuery{Kind: store.ListContact, Address: "s3@x.test", Accounts: store.AllAccounts()}},
	} {
		limit := 200
		if list.q.Kind != store.ListLabel {
			limit = 40 // a person's conversations, and the muted ones, are few
		}
		cursors := []string{""}
		for len(cursors) < 10 {
			page, err := db.MailboxRows(ctx, RowsQuery{List: list.q, Limit: limit}, cursors[len(cursors)-1], "fp")
			if err != nil {
				t.Fatal(err)
			}
			if page.Next == "" {
				break
			}
			cursors = append(cursors, page.Next)
		}
		if len(cursors) < 3 {
			t.Fatalf("%s: %d pages", list.name, len(cursors))
		}
		median := func(run func()) time.Duration {
			times := make([]time.Duration, 5)
			for i := range times {
				started := time.Now()
				run()
				times[i] = time.Since(started)
			}
			slices.Sort(times)
			return times[2]
		}
		n := len(cursors) - 1 // the last full page's cursor
		first := median(func() { _, _ = db.MailboxRows(ctx, RowsQuery{List: list.q, Limit: limit}, "", "fp") })
		last := median(func() { _, _ = db.MailboxRows(ctx, RowsQuery{List: list.q, Limit: limit}, cursors[n-1], "fp") })
		q := list.q
		q.Limit = limit * n
		reread := median(func() { _, _ = db.MailboxPage(ctx, q) })
		t.Logf("%-8s pages of %d: page 1 %6.2f ms, page %d %6.2f ms; MailboxPage limit %d (today's load more) %6.2f ms",
			list.name, limit, ms(first), n, ms(last), q.Limit, ms(reread))
		if last > 2*first+2*time.Millisecond {
			t.Errorf("%s: page %d took %v, page 1 %v", list.name, n, last, first)
		}
	}
}

// byDateNoneLast orders two list messages by sent_at descending, the undated last (SQLite's DESC); 0 on equal times.
func byDateNoneLast(a, b store.MailboxListMessage) int {
	switch {
	case a.SentAt == nil && b.SentAt == nil:
		return 0
	case a.SentAt == nil:
		return 1
	case b.SentAt == nil:
		return -1
	case *a.SentAt > *b.SentAt:
		return -1
	case *a.SentAt < *b.SentAt:
		return 1
	}
	return 0
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
