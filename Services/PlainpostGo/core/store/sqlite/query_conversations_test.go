//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// rowsStore is a writer seeded through SeedMailbox with n messages over two accounts: conversations of one to six
// messages spread over days (so a conversation's messages fall on different pages of its list), about two thirds in
// the Inbox and the rest in Archive, a few undated, a few with equal times, messages without a thread, labels (Pinned
// among them), and some seen; with legacy, some legacy per-UID threads (thr_uid_, grouped by subject), which a store
// the core threaded no longer has.
func rowsStore(tb testing.TB, n int, seed uint64, legacy bool) *DB {
	tb.Helper()
	db, err := Open(context.Background(), tb.TempDir(), store.Writer)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	rng := rand.New(rand.NewPCG(seed, 7))
	var messages []store.MailboxListMessage
	start := 1_790_000_000.0
	for i := 0; len(messages) < n; i++ {
		size := 1 + rng.IntN(6)
		account := []string{"acc-a", "acc-b"}[rng.IntN(2)]
		thread := fmt.Sprintf("thr-%05d", i)
		base := start + float64(rng.IntN(n))*600
		for k := 0; k < size && len(messages) < n; k++ {
			m := store.MailboxListMessage{
				ID: fmt.Sprintf("m%06d-%d", i, k), From: fmt.Sprintf("s%d@x.test", i%50), Subject: fmt.Sprintf("Subject %d", i),
				Preview: "preview", SmartCategory: "personal", SmartPriority: "normal", Labels: []string{},
				IsSeen: rng.Float64() < 0.7, MailboxPath: "INBOX", AccountID: &account,
			}
			switch r := rng.Float64(); {
			case r < 0.03:
				m.ThreadID = nil
			case r < 0.06 && legacy:
				uid := fmt.Sprintf("thr_uid_%d_%d", i, k)
				m.ThreadID, m.Subject = &uid, fmt.Sprintf([]string{"Re: Lunch %d", "lunch %d", "FW: Lunch %d"}[k%3], i%40)
			default:
				m.ThreadID = &thread
			}
			if rng.Float64() < 0.33 {
				m.MailboxPath = "Archive"
			}
			switch r := rng.Float64(); {
			case r < 0.02: // undated
			case r < 0.06:
				at := start + 3600 // a crowd of equal times
				m.SentAt = &at
			default:
				at := base + float64(k)*float64(1+rng.IntN(5000))*60
				m.SentAt = &at
			}
			if rng.Float64() < 0.1 {
				m.Labels = []string{[]string{"Work", "work", "Pinned", "Receipts"}[rng.IntN(4)]}
			}
			m.IsFlagged = rng.Float64() < 0.1
			messages = append(messages, m)
		}
	}
	for start := 0; start < len(messages); start += 1000 {
		if _, err := db.SeedMailbox(context.Background(), messages[start:min(start+1000, len(messages))], 1); err != nil {
			tb.Fatal(err)
		}
	}
	return db
}

// threadedRowsOracle is MessageRowModel.threadedRows as Swift wrote it, over the whole list MailboxPage reads: group
// by the conversation key, the newest message names the row, rows by date (none last), the lesser id first.
func threadedRowsOracle(t *testing.T, db *DB, q store.MailboxQuery) []string {
	t.Helper()
	q.Limit = 100_000
	messages, err := db.MailboxPage(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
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
		switch {
		case a.SentAt == nil && b.SentAt == nil, a.SentAt != nil && b.SentAt != nil && *a.SentAt == *b.SentAt:
			return strings.Compare(a.ID, b.ID)
		case b.SentAt == nil || (a.SentAt != nil && *a.SentAt > *b.SentAt):
			return -1
		}
		return 1
	})
	ids := make([]string, len(newest))
	for i, m := range newest {
		ids[i] = m.ID
	}
	return ids
}

// pageThrough follows a list's cursors from page 1 and answers each page's row IDs.
func pageThrough(t testing.TB, db *DB, q RowsQuery, fingerprint string) [][]string {
	t.Helper()
	var pages [][]string
	after := ""
	for {
		page, err := db.MailboxRows(context.Background(), q, after, fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(page.Rows))
		for i, r := range page.Rows {
			ids[i] = r.Newest.ID
		}
		pages = append(pages, ids)
		if page.Next == "" {
			return pages
		}
		if len(page.Rows) != q.Limit {
			t.Fatalf("a page of %d rows (limit %d) has a next", len(page.Rows), q.Limit)
		}
		after = page.Next
	}
}

// TestMailboxRowsPagesAreThreadedRows: over a store whose conversations spread across pages, with ties, undated
// messages, legacy threads and messages without one, following next from page 1 lists threadedRows' rows of the
// whole list, in order, each once, for every list kind and several page sizes; each row counts its conversation's
// messages in the whole list.
func TestMailboxRowsPagesAreThreadedRows(t *testing.T) {
	requireSQLite(t)
	db := rowsStore(t, 600, 3, true)
	lists := map[string]store.MailboxQuery{
		"inbox":          {Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts()},
		"inbox one":      {Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("acc-b")},
		"inbox search":   {Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts(), Query: "Subject 1"},
		"folder archive": {Kind: store.ListFolder, AccountID: "acc-a", Path: "Archive"},
		"flagged":        {Kind: store.ListFlagged, Accounts: store.AllAccounts()},
		"sent":           {Kind: store.ListSent, Accounts: store.AllAccounts(), SentMailboxes: []store.SentMailbox{{AccountID: "acc-a", Path: "Archive"}}},
	}
	for name, list := range lists {
		want := threadedRowsOracle(t, db, list)
		if len(want) < 10 {
			t.Fatalf("%s: only %d rows", name, len(want))
		}
		for _, strategy := range []listStrategy{strategyAuto, strategySparse, strategyDense} {
			db.strategy = strategy
			for _, limit := range []int{1, 7, 50, 1000} {
				pages := pageThrough(t, db, RowsQuery{List: list, Limit: limit}, "fp")
				if got := slices.Concat(pages...); !slices.Equal(got, want) {
					t.Fatalf("%s, strategy %d, limit %d: rows\n%v\nwant\n%v", name, strategy, limit, got, want)
				}
			}
		}
		db.strategy = strategyAuto
	}
	// The counts are the whole list's.
	list := lists["inbox"]
	all, err := db.MailboxPage(context.Background(), store.MailboxQuery{Kind: list.Kind, Path: list.Path, Accounts: list.Accounts, Limit: 100_000})
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, m := range all {
		counts[rowKeyOf(m)]++
	}
	page, err := db.MailboxRows(context.Background(), RowsQuery{List: list, Limit: 5}, "", "fp")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range page.Rows {
		if r.Count != counts[rowKeyOf(r.Newest)] {
			t.Errorf("%s counts %d, the list holds %d", r.Newest.ID, r.Count, counts[rowKeyOf(r.Newest)])
		}
	}
}

// TestMailboxRowsSplitPagesFollowTheTab: the Important tab's pages concatenate to its unpaged rows, returned
// reminders first.
func TestMailboxRowsSplitPagesFollowTheTab(t *testing.T) {
	requireSQLite(t)
	db := rowsStore(t, 300, 5, true)
	split := SplitQuery{SplitID: triage.ImportantID, Accounts: store.AllAccounts(),
		Triage: TriageContext{SmartInboxEnabled: true, Now: time.Unix(1_800_000_000, 0), Location: time.UTC,
			Stored: TriageParts{Splits: true, Overrides: true, Returns: true}}}
	whole := slices.Concat(pageThrough(t, db, RowsQuery{Split: &split, Limit: 1000}, "fp")...)
	if len(whole) < 20 {
		t.Fatalf("%d rows", len(whole))
	}
	for _, limit := range []int{1, 9} {
		if got := slices.Concat(pageThrough(t, db, RowsQuery{Split: &split, Limit: limit}, "fp")...); !slices.Equal(got, whole) {
			t.Fatalf("limit %d: %v, want %v", limit, got, whole)
		}
	}
}

// TestListCursorsAreStale: a cursor answers ErrStaleCursor for another fingerprint, after a write, when tampered
// with, and from another store file.
func TestListCursorsAreStale(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := rowsStore(t, 40, 1, true)
	q := RowsQuery{List: store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts()}, Limit: 2}
	page, err := db.MailboxRows(ctx, q, "", "fp")
	if err != nil || page.Next == "" {
		t.Fatalf("%v, next %q", err, page.Next)
	}
	if _, err := db.MailboxRows(ctx, q, page.Next, "fp"); err != nil {
		t.Fatalf("the cursor itself: %v", err)
	}
	other := rowsStore(t, 40, 1, true)
	tampered := page.Next[:len(page.Next)-2] + "AA"
	for name, run := range map[string]func() error{
		"another query": func() error { _, err := db.MailboxRows(ctx, q, page.Next, "other"); return err },
		"tampered":      func() error { _, err := db.MailboxRows(ctx, q, tampered, "fp"); return err },
		"another file":  func() error { _, err := other.MailboxRows(ctx, q, page.Next, "fp"); return err },
		"a messages cursor": func() error {
			_, next, _, err := db.MessagesPage(ctx, MessagesFilter{Kind: FilterAllMessages}, OrderByID, 1, false, "", "fp", PageBudget{})
			if err != nil {
				return err
			}
			_, err = db.MailboxRows(ctx, q, next, "fp")
			return err
		},
	} {
		if err := run(); !errors.Is(err, ErrStaleCursor) {
			t.Errorf("%s: %v, want ErrStaleCursor", name, err)
		}
	}
	if _, err := db.SeedMailbox(ctx, []store.MailboxListMessage{{ID: "late", From: "a@x.test", Subject: "S", SmartCategory: "personal",
		SmartPriority: "normal", Labels: []string{}, MailboxPath: "Trash"}}, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.MailboxRows(ctx, q, page.Next, "fp"); !errors.Is(err, ErrStaleCursor) {
		t.Errorf("after a write: %v, want ErrStaleCursor", err)
	}
}

// TestMessagesPagesJoinToTheWholeQuery: MessagesPage's pages, followed through next, are MessagesQuery's whole
// answer in each order, undated messages included; a write between pages doesn't stale the cursor.
func TestMessagesPagesJoinToTheWholeQuery(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := rowsStore(t, 300, 9, true)
	for _, order := range []MessagesOrder{OrderByID, OrderOldestFirst, OrderNewestFirst, OrderSentAt} {
		whole, err := db.MessagesQuery(ctx, MessagesFilter{Kind: FilterAllMessages}, order, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		after := ""
		for {
			page, next, _, err := db.MessagesPage(ctx, MessagesFilter{Kind: FilterAllMessages}, order, 7, false, after, "fp", PageBudget{})
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range page {
				got = append(got, m.ID)
			}
			if next == "" {
				break
			}
			after = next
		}
		want := make([]string, len(whole))
		for i, m := range whole {
			want[i] = m.ID
		}
		if !slices.Equal(got, want) {
			t.Errorf("order %s: pages %v\nwant %v", order, got, want)
		}
	}
	_, next, _, err := db.MessagesPage(ctx, MessagesFilter{Kind: FilterAllMessages}, OrderByID, 3, false, "", "fp", PageBudget{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SeedMailbox(ctx, []store.MailboxListMessage{{ID: "late", From: "a@x.test", Subject: "S", SmartCategory: "personal",
		SmartPriority: "normal", Labels: []string{}, MailboxPath: "INBOX"}}, 1); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := db.MessagesPage(ctx, MessagesFilter{Kind: FilterAllMessages}, OrderByID, 3, false, next, "fp", PageBudget{}); err != nil {
		t.Errorf("after a write: %v", err)
	}
}

// TestRowsPageTimeIsFlat measures MailboxRows page N for N = 1…25 (client-runtime design §7.1 item 6) at the apps'
// 200 rows a page, over an Inbox of 6,000+ conversations in a 30,000-message store: each page's time (the median of
// 7 reads of it from its cursor) stays near page 1's, as a keyset should, where today's limit growth re-reads every
// earlier page. Under -race the times mean nothing, so it skips.
func TestRowsPageTimeIsFlat(t *testing.T) {
	requireSQLite(t)
	if raceEnabled || testing.Short() {
		t.Skip("timing is meaningless under -race (and slow in -short): go test -tags \"libsqlite3 sqlite_omit_load_extension\" -run TestRowsPageTimeIsFlat -v ./core/store/sqlite")
	}
	db := readOnlyRowsStore(t, 30_000, 11, false)
	ctx := context.Background()
	for _, list := range []struct {
		name  string
		pages int // full pages the list has at least
		query RowsQuery
	}{
		{"inbox", 25, RowsQuery{List: store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts()}, Limit: 200}},
		{"inbox one account", 15, RowsQuery{List: store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("acc-a")}, Limit: 200}},
		{"split important", 25, RowsQuery{Split: &SplitQuery{SplitID: triage.ImportantID, Accounts: store.AllAccounts(),
			Triage: TriageContext{SmartInboxEnabled: true, Now: time.Unix(1_800_000_000, 0), Location: time.UTC,
				Stored: TriageParts{Splits: true, Overrides: true, Returns: true}}}, Limit: 200}},
	} {
		cursors := []string{""} // each full page's
		for len(cursors) < 25 {
			page, err := db.MailboxRows(ctx, list.query, cursors[len(cursors)-1], "fp")
			if err != nil {
				t.Fatal(err)
			}
			if page.Next == "" {
				break
			}
			cursors = append(cursors, page.Next)
		}
		if page, err := db.MailboxRows(ctx, list.query, cursors[len(cursors)-1], "fp"); err != nil || len(page.Rows) < 200 {
			cursors = cursors[:len(cursors)-1] // the last page is short
		}
		// The pages the log reports, and the first and last the assertion compares: the others only name the cursors.
		measured := map[int]bool{1: true, 5: true, 10: true, 15: true, 20: true, 25: true, len(cursors): true}
		medianOf := func(n int) time.Duration {
			times := make([]time.Duration, 7)
			for i := range times {
				started := time.Now()
				page, err := db.MailboxRows(ctx, list.query, cursors[n], "fp")
				times[i] = time.Since(started)
				if err != nil || len(page.Rows) != 200 {
					t.Fatalf("%s page %d: %d rows, %v", list.name, n+1, len(page.Rows), err)
				}
			}
			slices.Sort(times)
			return times[len(times)/2]
		}
		medians := make([]time.Duration, len(cursors))
		for n := range cursors {
			if measured[n+1] {
				medians[n] = medianOf(n)
			}
		}
		var line strings.Builder
		for _, n := range []int{1, 5, 10, 15, 20, 25} {
			if n <= len(medians) {
				fmt.Fprintf(&line, "  page %2d %6.2f ms", n, float64(medians[n-1].Microseconds())/1000)
			}
		}
		t.Logf("%-18s %d full pages of 200:%s", list.name, len(medians), line.String())
		if len(medians) < list.pages {
			t.Errorf("%s: only %d full pages of 200 rows, want %d", list.name, len(medians), list.pages)
			continue
		}
		if list.query.Split == nil {
			// Today's "load more" for comparison: the list read again from zero with 200 more messages each time.
			line.Reset()
			for _, n := range []int{1, 5, 10, 25} {
				q := list.query.List
				q.Limit = 200 * n
				times := make([]time.Duration, 5)
				for i := range times {
					started := time.Now()
					if _, err := db.MailboxPage(ctx, q); err != nil {
						t.Fatal(err)
					}
					times[i] = time.Since(started)
				}
				slices.Sort(times)
				fmt.Fprintf(&line, "  limit %4d %6.2f ms", q.Limit, float64(times[2].Microseconds())/1000)
			}
			t.Logf("%-18s MailboxPage (no grouping):%s", list.name, line.String())
		}
		// Flat: the last page within twice page 1's time, plus a millisecond for a loaded host's noise.
		// A load that came and went between the two reads shows as a difference, so a page that looks slow is read
		// again, twice, with page 1, and it fails only when it is slow every time.
		last, first := medians[len(medians)-1], medians[0]
		for retry := 0; retry < 2 && last > 2*first+time.Millisecond; retry++ {
			first, last = min(first, medianOf(0)), min(last, medianOf(len(cursors)-1))
		}
		if last > 2*first+time.Millisecond {
			t.Errorf("%s: page %d took %v, page 1 %v", list.name, len(medians), last, first)
		}
	}
}
