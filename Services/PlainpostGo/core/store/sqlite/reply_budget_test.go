//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// A conversation's reply budget counts each of its rows once (issue #7 review): ThreadDetail reads the selected
// message, then the thread's messages (the selected one among them), then its drafts' summaries (also among them).
// Charging every read spent the opened message and each draft twice, so a thread under the bound, by the bytes its
// reply carries, was refused. Under a budget of exactly its rows' bytes it is answered; a byte less, refused.
func TestThreadDetailSpendsEachRowOnce(t *testing.T) {
	db := threadDraftsStore(t)
	var rows int
	// The bytes querySummaries counts per row: the body as stored, the HTML, the preview and the subject.
	if err := db.queryRow(context.Background(), `SELECT SUM(length(CAST(COALESCE((SELECT body_text FROM message_bodies WHERE message_id = messages.id), '') AS BLOB)) +
            length(CAST(COALESCE((SELECT body_html FROM message_bodies WHERE message_id = messages.id), '') AS BLOB)) + length(CAST(preview AS BLOB)) + length(CAST(subject AS BLOB)))
        FROM messages WHERE thread_id = 'thr_d' AND account_id = 'acc-d' AND is_deleted = 0`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	ctx := store.WithReplyBudget(context.Background(), rows)
	messages, drafts, err := db.ThreadDetailWithDrafts(ctx, "d1", store.AllAccounts())
	if err != nil || len(messages) == 0 || len(drafts) == 0 {
		t.Fatalf("a thread of %d bytes under a %d-byte budget = %d messages, %d drafts, %v", rows, rows, len(messages), len(drafts), err)
	}
	var tooLarge *store.ReplyTooLargeError
	if _, _, err := db.ThreadDetailWithDrafts(store.WithReplyBudget(context.Background(), rows-1), "d1", store.AllAccounts()); !errors.As(err, &tooLarge) {
		t.Fatalf("a byte under its size = %v, want ReplyTooLargeError", err)
	}
}

// Knowledge search keeps a read stopped at the reply bound as that (reply_too_large in the core), not as a search
// the store couldn't run (search_failed, SEARCH_UNAVAILABLE).
func TestKnowledgeSearchOverTheBudgetIsReplyTooLarge(t *testing.T) {
	inbox := `\Inbox`
	thread := "thread-k"
	_, reader := openCorpusStore(t, []corpusMailbox{{ID: "mb-inbox", AccountID: "a1", Name: "Inbox", Path: "INBOX", SpecialUse: &inbox}},
		[]corpusMessage{{ID: "k1", AccountID: "a1", ThreadID: &thread, From: "noreply@airline.example", Subject: "Flight confirmation",
			Preview: "Your flight to Lisbon departs at 9:40.", Body: "Your flight to Lisbon departs at 9:40.", Labels: []string{},
			To: []string{"me@example.com"}, Cc: []string{}, Bcc: []string{}, Attachments: []corpusAttachment{}, Identifiers: []string{},
			SmartCategory: "travel", Memberships: []corpusMembership{{MailboxPath: "INBOX", UID: 1}}}})
	query := KnowledgeQuery{Text: "flight Lisbon", Scope: "all_mail", Filter: KnowledgeFilter{Mailbox: "any"}, Limit: 24}
	if found, err := reader.KnowledgeSearch(context.Background(), query); err != nil || len(found) != 1 {
		t.Fatalf("the search without a budget = %v, %v", found, err)
	}
	var tooLarge *store.ReplyTooLargeError
	if _, err := reader.KnowledgeSearch(store.WithReplyBudget(context.Background(), 8), query); !errors.As(err, &tooLarge) {
		t.Fatalf("the search over its budget = %v, want ReplyTooLargeError", err)
	}
}
