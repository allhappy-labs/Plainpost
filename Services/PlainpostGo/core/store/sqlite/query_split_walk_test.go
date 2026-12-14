//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// splitReadsAgree reads every Inbox split read both ways, from the ranking and without it (issue #58), and fails
// where they differ: each tab's message page at several limits, its message count, the tab counts under overlays,
// and its conversation rows page by page.
func splitReadsAgree(t *testing.T, db *DB, tc TriageContext, accounts store.AccountFilter, query string, overlays []SplitCountOverlay) {
	t.Helper()
	ctx := context.Background()
	both := bothSplitPlans(t, db)
	plan := triage.NewPlan(tc.Splits, tc.Overrides)
	for _, tab := range plan.Tabs() {
		q := SplitQuery{Triage: tc, Accounts: accounts, Query: query, SplitID: tab}
		for _, limit := range []int{1, 7, 200, 100_000} {
			q.Limit = limit
			ranked, walked := both(func() (any, error) { return db.SplitPage(ctx, q) })
			if !reflect.DeepEqual(ranked, walked) {
				r, w := ranked.([]store.MailboxListMessage), walked.([]store.MailboxListMessage)
				t.Fatalf("page of %s at %d: ranked %d messages, walked %d; first difference at %d", tab, limit, len(r), len(w), firstDifference(r, w))
			}
		}
		ranked, walked := both(func() (any, error) { return db.SplitMessageCount(ctx, q) })
		if ranked != walked {
			t.Fatalf("message count of %s: ranked %v, walked %v", tab, ranked, walked)
		}
		pages := func() (any, error) {
			var rows []ConversationRow
			after := ""
			for {
				page, err := db.MailboxRows(ctx, RowsQuery{Split: &q, Limit: 37}, after, "fp")
				if err != nil {
					return nil, err
				}
				rows = append(rows, page.Rows...)
				if after = page.Next; after == "" {
					return rows, nil
				}
			}
		}
		ranked, walked = both(pages)
		if !reflect.DeepEqual(ranked, walked) {
			r, w := ranked.([]ConversationRow), walked.([]ConversationRow)
			at := 0
			for at < len(r) && at < len(w) && reflect.DeepEqual(r[at], w[at]) {
				at++
			}
			t.Fatalf("rows of %s: ranked %d rows, walked %d; first difference at %d", tab, len(r), len(w), at)
		}
	}
	splitCountsAgree(t, db, tc, accounts, query, overlays)
}

// bothSplitPlans runs a read from the ranking and without it.
func bothSplitPlans(t *testing.T, db *DB) func(read func() (any, error)) (ranked, walked any) {
	return func(read func() (any, error)) (ranked, walked any) {
		t.Helper()
		defer func() { db.splitPlan = splitPlanAuto }()
		var err error
		db.splitPlan = splitPlanRanked
		if ranked, err = read(); err != nil {
			t.Fatalf("ranked: %v", err)
		}
		db.splitPlan = splitPlanWalk
		if walked, err = read(); err != nil {
			t.Fatalf("walked: %v", err)
		}
		return ranked, walked
	}
}

// splitCountsAgree is the tab counts' part of splitReadsAgree, under each overlay. Only the counts read the limits
// that pick how they start (splitTuning's unreadBound and unreadShare), so the runs that turn those read no more.
func splitCountsAgree(t *testing.T, db *DB, tc TriageContext, accounts store.AccountFilter, query string, overlays []SplitCountOverlay) {
	t.Helper()
	ctx := context.Background()
	both := bothSplitPlans(t, db)
	for i, overlay := range overlays {
		ranked, walked := both(func() (any, error) { return db.SplitCounts(ctx, tc, accounts, query, overlay) })
		if !reflect.DeepEqual(ranked, walked) {
			t.Fatalf("counts under overlay %d: ranked %v, walked %v", i, ranked, walked)
		}
	}
}

func firstDifference(a, b []store.MailboxListMessage) int {
	at := 0
	for at < len(a) && at < len(b) && reflect.DeepEqual(a[at], b[at]) {
		at++
	}
	return at
}

// The 10k Inbox of the split tests: threads of three over three accounts, the default splits with a label and a
// query split, pinned senders, skipped-Inbox messages, and returns that name a conversation's newest message, an
// older one in another account (no return for the conversation), and a message that isn't there.
//
// Each case reads its own copy of the fixture, in parallel with the others (#111): the cases turn a store's split
// plan and limits, which belong to one store.
func TestSplitReadsWithoutTheRankingAgreeOnTheScaleInbox(t *testing.T) {
	requireSQLite(t)
	if testing.Short() {
		t.Skip("seeds 10k messages")
	}
	db, tc := splitScaleInbox(t)
	tc.Returns = append(tc.Returns,
		ReminderReturn{AccountID: "c", RFCMessageID: "<big00302@x>", ReturnedAt: 7},
		ReminderReturn{AccountID: "c", RFCMessageID: "<big09998@x>", ReturnedAt: 9},
		ReminderReturn{AccountID: "a", RFCMessageID: "<big00027@x>", ReturnedAt: 8},
		ReminderReturn{AccountID: "a", RFCMessageID: "<gone@x>", ReturnedAt: 4})
	overlays := []SplitCountOverlay{
		{},
		{Hidden: []string{"big00302", "big09998", "big00010", "big00011"}},
		{Seen: map[string]bool{"big00001": true, "big00002": true, "big00004": false, "big00008": false, "big09999": true}},
		{Hidden: []string{"big00005"}, Seen: map[string]bool{"big00003": true, "big00005": false, "big00012": false}},
	}
	// The tab counts start from the unread messages, one conversation at a time (three quarters of the fixture
	// are unread, so the runs above grouped the Inbox).
	if from, err := db.countsFromUnread(context.Background()); err != nil || from {
		t.Fatalf("an Inbox three quarters unread: counts from the unread messages %v, %v", from, err)
	}
	template := freezeStore(t, db)
	for name, accounts := range map[string]store.AccountFilter{
		"every account": store.AllAccounts(), "one account": store.OnlyAccounts("b"), "two accounts": store.OnlyAccounts("a", "c"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			splitReadsAgree(t, template.open(t), tc, accounts, "", overlays)
		})
	}
	// A page budget far below the tabs' share of the Inbox: every tab reads as a sparse one.
	t.Run("a small budget", func(t *testing.T) {
		t.Parallel()
		db := template.open(t)
		db.splitTuning = &splitTuning{walkBudget: 50, unreadBound: splitUnreadBound, unreadShare: splitUnreadShare}
		splitReadsAgree(t, db, tc, store.AllAccounts(), "", overlays[:1])
	})
	t.Run("counts from the unread messages", func(t *testing.T) {
		t.Parallel()
		db := template.open(t)
		db.splitTuning = &splitTuning{walkBudget: splitWalkBudget, unreadBound: 1 << 30, unreadShare: 0}
		if from, err := db.countsFromUnread(context.Background()); err != nil || !from {
			t.Fatalf("counts from the unread messages: %v, %v", from, err)
		}
		splitCountsAgree(t, db, tc, store.AllAccounts(), "", overlays)
	})
}

// A mixed Inbox: conversations of one to six messages in one account each, messages without a thread or a date,
// a crowd at one time, a third of the mail outside the Inbox; a split by sender, one by subject, senders pinned to
// Important and to a split, the account's own address, and returns over newest and older messages.
//
// Each seed's store is built once, and each read of it (all accounts, one, a query, no returns, a small budget, the
// two ways to count) runs on a copy of its own, in parallel (#111).
func TestSplitReadsWithoutTheRankingAgreeOnAMixedInbox(t *testing.T) {
	requireSQLite(t)
	if testing.Short() {
		t.Skip("seeds 9k messages")
	}
	for _, seed := range []uint64{3, 17} {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()
			db := rowsStore(t, 9_000, seed, false)
			ctx := context.Background()
			tc := TriageContext{
				SmartInboxEnabled: true, Now: time.Unix(1_800_000_000, 0).UTC(), Location: time.UTC,
				Accounts: []TriageAccount{{AccountID: "acc-a", Address: "s7@x.test"}, {AccountID: "acc-b", Address: "S9@X.test"}},
				Splits: []triage.Split{
					{ID: "sender", Title: "Sender", Position: 1, Source: triage.Source{Kind: triage.SourceFilter,
						Criteria: []triage.Criterion{{Field: triage.FieldSender, Value: "s11@x.test"}}}},
					{ID: "subject", Title: "Subject", Position: 2, AlsoShowInImportant: true, Source: triage.Source{Kind: triage.SourceFilter,
						Criteria: []triage.Criterion{{Field: triage.FieldSubjectContains, Value: "Subject 12"}}}},
					{ID: "pinned", Title: "Pinned", Position: 3, Source: triage.Source{Kind: triage.SourceFilter,
						Criteria: []triage.Criterion{{Field: triage.FieldSender, Value: "nobody@x.test"}}}},
				},
				Overrides: []triage.Override{{Address: "s3@x.test", Target: triage.ImportantID}, {Address: "S5@x.test", Target: "pinned"}},
			}
			// Returns over live Inbox messages (newest and older ones of their conversations) and archived ones.
			rows, err := db.query(ctx, `SELECT account_id, rfc_message_id FROM messages
                WHERE rfc_message_id IS NOT NULL AND (abs(random()) % 60 = 0) ORDER BY id LIMIT 80`)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var r ReminderReturn
				if err := rows.Scan(&r.AccountID, &r.RFCMessageID); err != nil {
					t.Fatal(err)
				}
				r.ReturnedAt = float64(1_799_000_000 + len(tc.Returns)%7)
				tc.Returns = append(tc.Returns, r)
			}
			rows.Close()
			if len(tc.Returns) < 20 {
				t.Fatalf("%d returns", len(tc.Returns))
			}
			var some []string
			ids, err := db.query(ctx, `SELECT id FROM messages ORDER BY id LIMIT 40 OFFSET 500`)
			if err != nil {
				t.Fatal(err)
			}
			for ids.Next() {
				var id string
				if err := ids.Scan(&id); err != nil {
					t.Fatal(err)
				}
				some = append(some, id)
			}
			ids.Close()
			seen := map[string]bool{}
			for i, id := range some[10:30] {
				seen[id] = i%2 == 0
			}
			overlays := []SplitCountOverlay{{}, {Hidden: some[:10]}, {Seen: seen}, {Hidden: some[30:], Seen: seen}}
			withoutReturns := tc
			withoutReturns.Returns = nil
			template := freezeStore(t, db)
			// The runs from the small budget on read under it, and the counts' two ways under it (whatever this
			// Inbox's share of unread mail picked).
			const small = 30
			for _, c := range []struct {
				name     string
				tuning   *splitTuning
				tc       TriageContext
				accounts store.AccountFilter
				query    string
				overlays []SplitCountOverlay
				counts   bool // only the tab counts, which are what the unread limits change
			}{
				{"every account", nil, tc, store.AllAccounts(), "", overlays, false},
				{"one account", nil, tc, store.OnlyAccounts("acc-b"), "", overlays[:2], false},
				{"a query", nil, tc, store.AllAccounts(), "Subject 1", overlays[:1], false},
				{"no returns", nil, withoutReturns, store.AllAccounts(), "", overlays[:1], false},
				{"a small budget", &splitTuning{small, splitUnreadBound, splitUnreadShare}, tc, store.AllAccounts(), "", overlays[:1], false},
				{"counts grouped", &splitTuning{small, 0, 0}, tc, store.AllAccounts(), "", overlays, true},
				{"counts from unread", &splitTuning{small, 1 << 30, 0}, tc, store.AllAccounts(), "", overlays, true},
			} {
				t.Run(c.name, func(t *testing.T) {
					t.Parallel()
					clone := template.open(t)
					clone.splitTuning = c.tuning
					if c.counts {
						splitCountsAgree(t, clone, c.tc, c.accounts, c.query, c.overlays)
						return
					}
					splitReadsAgree(t, clone, c.tc, c.accounts, c.query, c.overlays)
				})
			}
		})
	}
}

// A store with a legacy per-UID thread, or without a membership row, reads the ranking whatever is asked: the
// reads without it don't know a conversation that is a subject's.
func TestSplitReadsKeepTheRankingForLegacyThreads(t *testing.T) {
	requireSQLite(t)
	db := rowsStore(t, 600, 5, true)
	db.splitPlan = splitPlanWalk
	if ok, err := db.splitReadApplies(context.Background(), store.AllAccounts(), 200); err != nil || ok {
		t.Fatalf("a store with legacy threads: applies %v, %v", ok, err)
	}
	plain := rowsStore(t, 600, 5, false)
	plain.splitPlan = splitPlanWalk
	if ok, err := plain.splitReadApplies(context.Background(), store.AllAccounts(), 200); err != nil || !ok {
		t.Fatalf("a store without them: applies %v, %v", ok, err)
	}
}
