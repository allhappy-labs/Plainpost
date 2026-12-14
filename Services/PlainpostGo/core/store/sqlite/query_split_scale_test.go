//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// TestSplitReadsAtScale times the Inbox split reads over an Inbox of PLAINPOST_SPLIT_SCALE_MESSAGES messages (issue
// #58, ST-4: the audit's 200,000), each from the ranking and as the store reads it now, in turn. With
// PLAINPOST_SPLIT_SCALE_UNREAD (a percentage) it first marks mail read until that share is unread, as a kept Inbox
// is; the fixture's own share is 75. It only reports: the gate's budget is TestSplitCountsStayFastOnALargeInbox's.
//
//	PLAINPOST_SPLIT_SCALE_MESSAGES=200000 go test -tags "libsqlite3 sqlite_omit_load_extension" \
//	    -run TestSplitReadsAtScale -v ./core/store/sqlite
func TestSplitReadsAtScale(t *testing.T) {
	requireSQLite(t)
	n, err := strconv.Atoi(os.Getenv("PLAINPOST_SPLIT_SCALE_MESSAGES"))
	if err != nil || n < 10_000 || raceEnabled {
		t.Skip("set PLAINPOST_SPLIT_SCALE_MESSAGES (10000 or more) to time the split reads; not under -race")
	}
	db, tc := splitScaleInboxOf(t, n)
	ctx := context.Background()
	unread := "the fixture's 75"
	if percent, err := strconv.Atoi(os.Getenv("PLAINPOST_SPLIT_SCALE_UNREAD")); err == nil && percent >= 0 && percent < 75 {
		unread = strconv.Itoa(percent)
		if err := db.Update(ctx, func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE messages SET is_seen = 1
                WHERE is_seen = 0 AND (CAST(substr(id, 4) AS INTEGER) * 7919) % 75 >= ?`, percent)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("SPLIT_SCALE n=%d, %s%% unread", n, unread)
	page := func(split string) func() (int, error) {
		return func() (int, error) {
			rows, err := db.SplitPage(ctx, SplitQuery{Triage: tc, Accounts: store.AllAccounts(), SplitID: split, Limit: 200})
			return len(rows), err
		}
	}
	rows := func(split string, pages int) func() (int, error) {
		return func() (int, error) {
			q := RowsQuery{Split: &SplitQuery{Triage: tc, Accounts: store.AllAccounts(), SplitID: split}, Limit: 200}
			after, total := "", 0
			for range pages {
				got, err := db.MailboxRows(ctx, q, after, "fp")
				if err != nil {
					return 0, err
				}
				total, after = len(got.Rows), got.Next
				if after == "" {
					break
				}
			}
			return total, nil
		}
	}
	for _, read := range []struct {
		name string
		run  func() (int, error)
	}{
		{"unread counts, every tab", func() (int, error) {
			counts, err := db.SplitCounts(ctx, tc, store.AllAccounts(), "", SplitCountOverlay{})
			return len(counts), err
		}},
		{"message page, Important", page(triage.ImportantID)},
		{"message page, Newsletters", page("newsletters")},
		{"message page, a label split", page("label.trips")},
		{"message page, a sparse query split", page("q")},
		{"row page 1, Important", rows(triage.ImportantID, 1)},
		{"row page 1, Newsletters", rows("newsletters", 1)},
		{"row page 1, a sparse query split", rows("q", 1)},
		{"row pages 1 to 5, Important", rows(triage.ImportantID, 5)},
		{"message count, Important", func() (int, error) {
			return db.SplitMessageCount(ctx, SplitQuery{Triage: tc, Accounts: store.AllAccounts(), SplitID: triage.ImportantID})
		}},
		{"message count, Newsletters", func() (int, error) {
			return db.SplitMessageCount(ctx, SplitQuery{Triage: tc, Accounts: store.AllAccounts(), SplitID: "newsletters"})
		}},
	} {
		// Both ways in turn, so the machine's load weighs on each alike: from the ranking, and as the store reads now.
		measure := func(plan splitPlan) (time.Duration, int) {
			db.splitPlan = plan
			defer func() { db.splitPlan = splitPlanAuto }()
			started := time.Now()
			size, err := read.run()
			if err != nil {
				t.Fatalf("%s: %v", read.name, err)
			}
			return time.Since(started), size
		}
		measure(splitPlanRanked) // warm the cache and the statements
		measure(splitPlanAuto)
		ranked, now := make([]time.Duration, 5), make([]time.Duration, 5)
		size := 0
		for i := range ranked {
			ranked[i], _ = measure(splitPlanRanked)
			now[i], size = measure(splitPlanAuto)
		}
		slices.Sort(ranked)
		slices.Sort(now)
		ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
		t.Logf("SPLIT_SCALE n=%d %-36s ranked %8.1f ms  now %8.1f ms  (%.1fx, %d)", n, read.name,
			ms(ranked[2]), ms(now[2]), ms(ranked[2])/ms(now[2]), size)
	}
}
