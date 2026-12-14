//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// R5's heavy reads (the reads a call answered uncancelled whose cost grew with the store or the request): their time
// over the search benchmark's synthetic store (100,000 messages by default), each workload's median of a few runs.
// Opt-in: PLAINPOST_HEAVY_READ_TIMING=1; PLAINPOST_HEAVY_READ_MESSAGES sets the store's size and
// PLAINPOST_HEAVY_READ_WORKLOADS (comma-separated names) picks workloads and PLAINPOST_HEAVY_READ_RUNS sets the runs
// of each, for the slow "before" runs. It prints one
// HEAVY_READ_TIMING line per workload.
func TestHeavyReadTiming(t *testing.T) {
	if os.Getenv("PLAINPOST_HEAVY_READ_TIMING") != "1" {
		t.Skip("opt-in: PLAINPOST_HEAVY_READ_TIMING=1")
	}
	messages := 100_000
	if n, err := strconv.Atoi(os.Getenv("PLAINPOST_HEAVY_READ_MESSAGES")); err == nil && n > 0 {
		messages = n
	}
	var picked []string
	if w := os.Getenv("PLAINPOST_HEAVY_READ_WORKLOADS"); w != "" {
		picked = strings.Split(w, ",")
	}
	writer, reader := seedHeavyReadStore(t, messages)
	ctx := context.Background()
	strs := func(query string, args ...any) []string {
		out, err := writer.queryStrings(ctx, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// Muted roots: thread roots (every fifth message starts a thread), normalized as the Mute rule writes them.
	roots := strs(`SELECT rfc_message_id FROM messages WHERE CAST(substr(id, 9) AS INTEGER) % 5 = 0 ORDER BY id LIMIT 1000`)
	for i, r := range roots {
		roots[i] = triage.NormalizedMessageID(r)
	}
	inboxRFC := strs(`SELECT rfc_message_id FROM messages WHERE mailbox_path = 'INBOX' ORDER BY sent_at DESC LIMIT 1000`)
	returns := make([]ReminderReturn, len(inboxRFC))
	for i, rfc := range inboxRFC {
		returns[i] = ReminderReturn{AccountID: "account-" + strconv.Itoa(i%2), RFCMessageID: rfc, ReturnedAt: float64(1_767_000_000 + i)}
	}
	messageIDs := strs(`SELECT id FROM messages ORDER BY id LIMIT 250`)
	threadIDs := strs(`SELECT id FROM threads ORDER BY id LIMIT 250`)
	labelIDs := strs(`SELECT id FROM mail_labels ORDER BY id`)
	subjects := strs(`SELECT DISTINCT lower(subject) FROM messages ORDER BY 1 LIMIT 100`)
	var mixed []ConversationQuery
	for i, thread := range threadIDs {
		account := "account-" + strconv.Itoa(i%2)
		mixed = append(mixed, ConversationQuery{Key: thread, AccountID: &account})
	}
	legacy := func(n int) []ConversationQuery {
		out := make([]ConversationQuery, n)
		for i := range out {
			account := "account-" + strconv.Itoa(i%2)
			subject := fmt.Sprintf("missing subject %d", i)
			if i < len(subjects) {
				subject = subjects[i]
			}
			out[i] = ConversationQuery{Key: "legacy_subject_" + subject, AccountID: &account}
		}
		return out
	}
	draftIDs := strs(`SELECT id FROM drafts ORDER BY id`)
	split := TriageContext{Returns: returns[:100], Now: time.Unix(1_767_225_600, 0), Location: time.UTC,
		Accounts: []TriageAccount{{AccountID: "account-0", Address: "me0@example.com"}, {AccountID: "account-1", Address: "me1@example.com"}}}
	mutedPage := func(n int) func() (int, error) {
		return func() (int, error) {
			rows, err := reader.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListMuted, Roots: roots[:n],
				Accounts: store.AllAccounts(), Limit: 50})
			return len(rows), err
		}
	}
	owners := func(q MessageOwnersQuery) func() (int, error) {
		return func() (int, error) {
			out, err := reader.MessageOwners(ctx, q)
			return len(out.Messages) + len(out.Threads) + len(out.Labels) + len(out.Conversations), err
		}
	}
	workloads := []struct {
		name string
		runs int
		run  func() (int, error)
	}{
		{"muted_1_root", 5, mutedPage(1)},
		{"muted_100_roots", 3, mutedPage(100)},
		{"muted_1000_roots", 3, mutedPage(1000)},
		{"muted_crossover", 1, func() (int, error) {
			defer func(kept int) { mutedInstrRoots = kept }(mutedInstrRoots)
			for _, n := range []int{1, 4, 8, 16, 32} {
				for _, way := range []struct {
					name  string
					roots int
				}{{"instr", 1 << 30}, {"pass", 0}} {
					mutedInstrRoots = way.roots
					var samples []float64
					for range 3 {
						start := time.Now()
						if _, err := mutedPage(n)(); err != nil {
							return 0, err
						}
						samples = append(samples, float64(time.Since(start).Microseconds())/1000)
					}
					fmt.Printf("HEAVY_READ_TIMING muted_%d_roots_%s p50=%.2fms\n", n, way.name, percentile(samples, 0.5))
				}
			}
			return 0, nil
		}},
		{"split_page_0_returns", 3, func() (int, error) {
			none := split
			none.Returns = nil
			rows, err := reader.SplitPage(ctx, SplitQuery{Triage: none, Accounts: store.AllAccounts(),
				SplitID: triage.ImportantID, Limit: 50})
			return len(rows), err
		}},
		{"split_page_100_returns", 3, func() (int, error) {
			rows, err := reader.SplitPage(ctx, SplitQuery{Triage: split, Accounts: store.AllAccounts(),
				SplitID: triage.ImportantID, Limit: 50})
			return len(rows), err
		}},
		{"split_page_1000_returns", 3, func() (int, error) {
			many := split
			many.Returns = returns
			rows, err := reader.SplitPage(ctx, SplitQuery{Triage: many, Accounts: store.AllAccounts(),
				SplitID: triage.ImportantID, Limit: 50})
			return len(rows), err
		}},
		{"split_counts_100_returns", 3, func() (int, error) {
			counts, err := reader.SplitCounts(ctx, split, store.AllAccounts(), "", SplitCountOverlay{})
			return len(counts), err
		}},
		{"message_owners_1000_mixed", 3, owners(MessageOwnersQuery{MessageIDs: messageIDs, ThreadIDs: threadIDs,
			LabelIDs: labelIDs, Conversations: mixed})},
		{"message_owners_10_legacy", 3, owners(MessageOwnersQuery{Conversations: legacy(10)})},
		{"message_owners_1000_legacy", 3, owners(MessageOwnersQuery{Conversations: legacy(1000)})},
		{"drafts_answers_100", 5, func() (int, error) {
			rows, err := reader.DraftsByID(ctx, draftIDs, true)
			n := 0
			for _, r := range rows {
				n += len(r.AnsweredMessageIDs)
			}
			return n, err
		}},
		{"notification_all", 5, func() (int, error) {
			ids, err := reader.NotificationMessageIDs(ctx, store.AllAccounts(), nil, 256)
			return len(ids), err
		}},
		{"notification_2_accounts", 5, func() (int, error) {
			ids, err := reader.NotificationMessageIDs(ctx, store.OnlyAccounts("account-0", "account-1"), nil, 256)
			return len(ids), err
		}},
		{"notification_100_accounts", 5, func() (int, error) {
			accounts := []string{"account-0", "account-1"}
			for i := range 98 {
				accounts = append(accounts, fmt.Sprintf("account-none-%d", i))
			}
			ids, err := reader.NotificationMessageIDs(ctx, store.OnlyAccounts(accounts...), nil, 256)
			return len(ids), err
		}},
	}
	for _, w := range workloads {
		if picked != nil && !slices.Contains(picked, w.name) {
			continue
		}
		runs := w.runs
		if n, err := strconv.Atoi(os.Getenv("PLAINPOST_HEAVY_READ_RUNS")); err == nil && n > 0 {
			runs = n
		}
		samples := make([]float64, 0, runs)
		rows := 0
		for range runs {
			start := time.Now()
			n, err := w.run()
			if err != nil {
				t.Fatalf("%s: %v", w.name, err)
			}
			samples = append(samples, float64(time.Since(start).Microseconds())/1000)
			rows = n
		}
		fmt.Printf("HEAVY_READ_TIMING %s messages=%d rows=%d p50=%.2fms samples=%v\n", w.name, messages, rows,
			percentile(samples, 0.5), samples)
	}
}

// seedHeavyReadStore is the synthetic search store plus what the heavy reads read: References (each reply names
// its parent), legacy UID threads (every 50th message), labels, and 100 reply drafts.
func seedHeavyReadStore(t *testing.T, count int) (writer, reader *DB) {
	t.Helper()
	writer, reader = seedSyntheticSearchStore(t, count)
	script := `
UPDATE messages SET references_json = json_array(in_reply_to) WHERE in_reply_to IS NOT NULL;
UPDATE messages SET thread_id = 'thr_uid_' || id WHERE CAST(substr(id, 9) AS INTEGER) % 50 = 0;
WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 249)
INSERT INTO mail_labels (id, title, normalized_title, created_at, updated_at)
SELECT printf('label-%03d', i), printf('Label %d', i), printf('label %d', i), 0, 0 FROM n;
WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 99)
INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind)
SELECT printf('drf_%03d', i),
       json_object('sourceThreadID', printf('thread-%08d', i * 37), 'inReplyTo', m.rfc_message_id,
                   'accountID', m.account_id, 'createdBy', 'user'),
       m.account_id, 'account'
FROM n JOIN messages m ON m.id = printf('message-%08d', i * 911 + 3);
PRAGMA optimize;`
	if err := writer.ExecScript(context.Background(), script); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return writer, reader
}
