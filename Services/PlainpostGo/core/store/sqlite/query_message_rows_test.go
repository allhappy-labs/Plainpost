//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Issue 97: MailboxRows by message (Sent, an account's folder, an account's Inbox split) and by newest (Starred).

// rowOrder is MailboxRows' order of rows: newest first (none last), the lesser id first among equal times.
func rowOrder(a, b store.MailboxListMessage) int {
	switch {
	case a.SentAt == nil && b.SentAt == nil, a.SentAt != nil && b.SentAt != nil && *a.SentAt == *b.SentAt:
		return strings.Compare(a.ID, b.ID)
	case b.SentAt == nil || (a.SentAt != nil && *a.SentAt > *b.SentAt):
		return -1
	}
	return 1
}

func listIDs(messages []store.MailboxListMessage) []string {
	ids := make([]string, len(messages))
	for i, m := range messages {
		ids[i] = m.ID
	}
	return ids
}

// wholeList is MailboxPage's whole list (the apps' rows of these lists before issue 97).
func wholeList(t *testing.T, db *DB, q store.MailboxQuery) []store.MailboxListMessage {
	t.Helper()
	q.Limit = 100_000
	messages, err := db.MailboxPage(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	return messages
}

// starredOracle is StarredMailbox.rows as Swift writes it, over the whole flagged list: the messages whose own path
// isn't Trash or Junk (here: acc-a's Archive, named in another case, so NOCASE counts), newest first by Swift's
// order (sent_at DESC, id DESC), the first of each conversation key; then in MailboxRows' row order.
func starredOracle(t *testing.T, db *DB, excluded func(store.MailboxListMessage) bool) []store.MailboxListMessage {
	t.Helper()
	all := wholeList(t, db, store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts()})
	slices.SortStableFunc(all, newerFirst)
	seen := map[string]bool{}
	var rows []store.MailboxListMessage
	for _, m := range all {
		if !m.IsFlagged || m.IsDeleted || excluded(m) || seen[rowKeyOf(m)] {
			continue
		}
		seen[rowKeyOf(m)] = true
		rows = append(rows, m)
	}
	slices.SortFunc(rows, rowOrder)
	return rows
}

// pageRows follows a list's cursors from page 1 and answers its rows.
func pageRows(t testing.TB, db *DB, q RowsQuery) []ConversationRow {
	t.Helper()
	var rows []ConversationRow
	after := ""
	for {
		page, err := db.MailboxRows(context.Background(), q, after, "fp")
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, page.Rows...)
		if page.Next == "" {
			return rows
		}
		if len(page.Rows) != q.Limit {
			t.Fatalf("a page of %d rows (limit %d) has a next", len(page.Rows), q.Limit)
		}
		after = page.Next
	}
}

// speaksAlone checks that each row is its message alone: count 1, its own unread state, pin and labels.
func speaksAlone(t *testing.T, name string, rows []ConversationRow) {
	t.Helper()
	for _, r := range rows {
		alone := buildRow([]store.MailboxListMessage{r.Newest})
		if r.Count != 1 || r.Unread != !r.Newest.IsSeen || r.Pinned != alone.Pinned || r.HasLabels != alone.HasLabels ||
			!slices.Equal(r.Labels, alone.Labels) {
			t.Fatalf("%s: row %s isn't its message alone: %+v", name, r.Newest.ID, r)
		}
	}
}

// TestMailboxRowsByMessageAreTheListsMessages: following next from page 1 by message lists every message of the list
// MailboxPage reads, once each, in row order, for each date list, read strategy and page size; each row is its
// message alone.
func TestMailboxRowsByMessageAreTheListsMessages(t *testing.T) {
	requireSQLite(t)
	db := rowsStore(t, 600, 3, true)
	lists := map[string]store.MailboxQuery{
		"inbox":          {Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts()},
		"inbox search":   {Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts(), Query: "Subject 1"},
		"folder inbox":   {Kind: store.ListFolder, AccountID: "acc-b", Path: "INBOX"},
		"folder archive": {Kind: store.ListFolder, AccountID: "acc-a", Path: "Archive"},
		"flagged":        {Kind: store.ListFlagged, Accounts: store.AllAccounts()},
		"sent":           {Kind: store.ListSent, Accounts: store.AllAccounts(), SentMailboxes: []store.SentMailbox{{AccountID: "acc-a", Path: "Archive"}, {AccountID: "acc-b", Path: "Archive"}}},
		"sent one":       {Kind: store.ListSent, Accounts: store.OnlyAccounts("acc-b"), SentMailboxes: []store.SentMailbox{{AccountID: "acc-a", Path: "Archive"}, {AccountID: "acc-b", Path: "Archive"}}},
	}
	for name, list := range lists {
		want := wholeList(t, db, list)
		slices.SortFunc(want, rowOrder)
		if len(want) < 20 {
			t.Fatalf("%s: only %d messages", name, len(want))
		}
		for _, strategy := range []listStrategy{strategyAuto, strategySparse, strategyDense} {
			db.strategy = strategy
			for _, limit := range []int{1, 7, 50, 1000} {
				rows := pageRows(t, db, RowsQuery{List: list, Limit: limit, Grouping: GroupMessages})
				got := make([]string, len(rows))
				for i, r := range rows {
					got[i] = r.Newest.ID
				}
				if !slices.Equal(got, listIDs(want)) {
					t.Fatalf("%s, strategy %d, limit %d: rows\n%v\nwant\n%v", name, strategy, limit, got, listIDs(want))
				}
				speaksAlone(t, name, rows)
			}
		}
		db.strategy = strategyAuto
	}
}

// TestMailboxRowsNewestIsStarred: flagged by newest with excludedPaths is StarredMailbox.rows of the whole flagged
// list, each row its message alone, for several page sizes; MailboxPage's flagged list leaves the same paths out.
func TestMailboxRowsNewestIsStarred(t *testing.T) {
	requireSQLite(t)
	db := rowsStore(t, 900, 13, true)
	excludedPaths := []store.AccountPaths{{AccountID: "acc-a", Paths: []string{"archive", "Junk"}}}
	excluded := func(m store.MailboxListMessage) bool {
		return m.AccountID != nil && *m.AccountID == "acc-a" && strings.EqualFold(m.MailboxPath, "Archive")
	}
	want := listIDs(starredOracle(t, db, excluded))
	if len(want) < 20 {
		t.Fatalf("only %d starred rows", len(want))
	}
	list := store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts(), ExcludedPaths: excludedPaths}
	for _, limit := range []int{1, 7, 50, 1000} {
		rows := pageRows(t, db, RowsQuery{List: list, Limit: limit, Grouping: GroupNewest})
		got := make([]string, len(rows))
		for i, r := range rows {
			got[i] = r.Newest.ID
		}
		if !slices.Equal(got, want) {
			t.Fatalf("limit %d: rows\n%v\nwant\n%v", limit, got, want)
		}
		speaksAlone(t, "starred", rows)
	}
	for _, m := range wholeList(t, db, list) {
		if excluded(m) {
			t.Fatalf("MailboxPage's flagged list keeps %s in %s", m.ID, m.MailboxPath)
		}
	}
	// Without the paths, the starred conversations in acc-a's Archive are listed too.
	all := pageRows(t, db, RowsQuery{List: store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts()}, Limit: 1000, Grouping: GroupNewest})
	if len(all) <= len(want) {
		t.Fatalf("without excludedPaths %d rows, with them %d", len(all), len(want))
	}
}

// TestMailboxRowsSplitByMessageIsTheTabsPage: an Inbox split tab by message lists SplitPage's messages, returned
// reminders first, in row order, each with its conversation's return, for several page sizes.
func TestMailboxRowsSplitByMessageIsTheTabsPage(t *testing.T) {
	requireSQLite(t)
	db := rowsStore(t, 400, 5, true)
	ctx := context.Background()
	for _, split := range []SplitQuery{
		{SplitID: triage.ImportantID, Accounts: store.AllAccounts()},
		{SplitID: triage.ImportantID, Accounts: store.OnlyAccounts("acc-a")},
		{SplitID: triage.ImportantID, Accounts: store.OnlyAccounts("acc-b"), Query: "Subject 1"},
	} {
		split.Triage = TriageContext{SmartInboxEnabled: true, Now: time.Unix(1_800_000_000, 0), Location: time.UTC,
			Stored: TriageParts{Splits: true, Overrides: true, Returns: true}}
		q := split
		q.Limit = 100_000
		want, err := db.SplitPage(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		slices.SortStableFunc(want, func(a, b store.MailboxListMessage) int {
			switch {
			case a.ReturnedReminderAt != nil && b.ReturnedReminderAt == nil:
				return -1
			case a.ReturnedReminderAt == nil && b.ReturnedReminderAt != nil:
				return 1
			case a.ReturnedReminderAt != nil && *a.ReturnedReminderAt != *b.ReturnedReminderAt:
				if *a.ReturnedReminderAt > *b.ReturnedReminderAt {
					return -1
				}
				return 1
			}
			return rowOrder(a, b)
		})
		name := fmt.Sprintf("%s %v", split.SplitID, split.Accounts)
		if len(want) < 10 {
			t.Fatalf("%s: only %d messages", name, len(want))
		}
		for _, limit := range []int{1, 9, 1000} {
			rows := pageRows(t, db, RowsQuery{Split: &split, Limit: limit, Grouping: GroupMessages})
			got := make([]string, len(rows))
			for i, r := range rows {
				got[i] = r.Newest.ID
				if w := want[min(i, len(want)-1)].ReturnedReminderAt; (w == nil) != (r.ReturnedReminderAt == nil) ||
					(w != nil && *w != *r.ReturnedReminderAt) {
					t.Fatalf("%s: row %s returns %v, SplitPage %v", name, r.Newest.ID, r.ReturnedReminderAt, w)
				}
			}
			if !slices.Equal(got, listIDs(want)) {
				t.Fatalf("%s, limit %d: rows\n%v\nwant\n%v", name, limit, got, listIDs(want))
			}
			speaksAlone(t, name, rows)
		}
	}
}

// TestPerMessageRowsPageTime measures page 9 of the per-message lists at the apps' 200 rows a page on a 30,000-message
// store: from its cursor (issue 97), against what "load more" did before, MailboxPage read again from zero with a
// limit of 9 pages (Starred then filtered and grouped what it read). Under -race the times mean nothing, so it skips.
func TestPerMessageRowsPageTime(t *testing.T) {
	requireSQLite(t)
	if raceEnabled || testing.Short() {
		t.Skip("timing is meaningless under -race (and slow in -short): go test -tags \"libsqlite3 sqlite_omit_load_extension\" -run TestPerMessageRowsPageTime -v ./core/store/sqlite")
	}
	db := readOnlyRowsStore(t, 30_000, 11, false)
	ctx := context.Background()
	sent := []store.SentMailbox{{AccountID: "acc-a", Path: "Archive"}, {AccountID: "acc-b", Path: "Archive"}}
	tc := TriageContext{SmartInboxEnabled: true, Now: time.Unix(1_800_000_000, 0), Location: time.UTC,
		Stored: TriageParts{Splits: true, Overrides: true, Returns: true}}
	split := SplitQuery{SplitID: triage.ImportantID, Accounts: store.OnlyAccounts("acc-a"), Triage: tc}
	const page, pages = 200, 9
	for _, list := range []struct {
		name   string
		query  RowsQuery
		before func() error
	}{
		{"sent", RowsQuery{List: store.MailboxQuery{Kind: store.ListSent, Accounts: store.AllAccounts(), SentMailboxes: sent}, Grouping: GroupMessages}, nil},
		{"folder", RowsQuery{List: store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-a", Path: "INBOX"}, Grouping: GroupMessages}, nil},
		{"starred", RowsQuery{List: store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts(),
			ExcludedPaths: []store.AccountPaths{{AccountID: "acc-a", Paths: []string{"Trash", "Junk"}}}}, Grouping: GroupNewest}, nil},
		{"account split", RowsQuery{Split: &split, Grouping: GroupMessages}, func() error {
			q := split
			q.Limit = page * pages
			_, err := db.SplitPage(ctx, q)
			return err
		}},
	} {
		list.query.Limit = page
		cursors := []string{""}
		for len(cursors) < pages {
			p, err := db.MailboxRows(ctx, list.query, cursors[len(cursors)-1], "fp")
			if err != nil {
				t.Fatal(err)
			}
			if p.Next == "" {
				t.Fatalf("%s: only %d pages", list.name, len(cursors))
			}
			cursors = append(cursors, p.Next)
		}
		median := func(n int, read func() error) time.Duration {
			times := make([]time.Duration, n)
			for i := range times {
				started := time.Now()
				if err := read(); err != nil {
					t.Fatal(err)
				}
				times[i] = time.Since(started)
			}
			slices.Sort(times)
			return times[n/2]
		}
		readPage := func(cursor string) func() error {
			return func() error {
				p, err := db.MailboxRows(ctx, list.query, cursor, "fp")
				if err == nil && len(p.Rows) != page {
					err = fmt.Errorf("%d rows", len(p.Rows))
				}
				return err
			}
		}
		first, ninth := median(7, readPage(cursors[0])), median(7, readPage(cursors[pages-1]))
		before := list.before
		if before == nil {
			before = func() error {
				q := list.query.List
				q.ExcludedPaths = nil // Swift filtered Starred's after the read
				q.Limit = page * pages
				_, err := db.MailboxPage(ctx, q)
				return err
			}
		}
		reread := median(5, before)
		t.Logf("%-14s page 1 %6.2f ms, page %d %6.2f ms from its cursor; MailboxPage limit %d (before) %6.2f ms",
			list.name, ms(first), pages, ms(ninth), page*pages, ms(reread))
		if ninth > 2*first+2*time.Millisecond {
			t.Errorf("%s: page %d took %v, page 1 %v", list.name, pages, ninth, first)
		}
	}
}
