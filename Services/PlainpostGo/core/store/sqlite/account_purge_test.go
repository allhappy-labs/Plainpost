package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// seedPurgeStore is the synthetic search store of count messages over account-0 and account-1 (even and odd
// message numbers). ownThreads: each thread holds one account's messages, as real mail does; otherwise each
// account's threads also hold the other's messages, so a purge moves those (the worst case).
func seedPurgeStore(t testing.TB, count int, ownThreads bool) (writer, reader *DB) {
	t.Helper()
	writer, reader = seedSyntheticSearchStore(t, count)
	if ownThreads {
		if err := writer.ExecScript(context.Background(), `
UPDATE messages SET thread_id = printf('thread-%08d', (CAST(substr(id, 9) AS INTEGER) / 10) * 2 + CAST(substr(id, 9) AS INTEGER) % 2);
DELETE FROM threads;
INSERT INTO threads (id, account_id, subject_normalized, participant_emails)
    SELECT DISTINCT thread_id, account_id, 'team schedule discussion', '' FROM messages;
UPDATE mail_search_documents SET thread_id = (SELECT thread_id FROM messages WHERE id = message_id);
INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('account-0', 'direct', 4, 0);`); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	return writer, reader
}

func purgeOp(t testing.TB, accountID string, generation *int64) json.RawMessage {
	t.Helper()
	op := map[string]any{"kind": "PurgeAccountMail", "accountID": accountID}
	if generation != nil {
		op["expectedDirectGeneration"] = *generation
	}
	raw, err := json.Marshal(op)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func purge(t testing.TB, db *DB, accountID string, generation *int64) (PurgeAccountMailResult, error) {
	t.Helper()
	var result PurgeAccountMailResult
	results, err := db.ApplyOps(context.Background(), FamilyJournal, []json.RawMessage{purgeOp(t, accountID, generation)}, nil)
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(results[0], &result); err != nil {
		t.Fatal(err)
	}
	return result, nil
}

// crashPurgeAt makes the next purge stop before its batch n (from 0), as a crash or a quit would.
func crashPurgeAt(t *testing.T, n int) {
	t.Helper()
	purgeBatchGate = func(_ string, batch int) error {
		if batch == n {
			return errors.New("crash")
		}
		return nil
	}
	t.Cleanup(func() { purgeBatchGate = nil })
}

func removedInChangeLog(t *testing.T, db *DB) []string {
	t.Helper()
	var out []string
	for _, c := range changeKinds(t, db) {
		if c.Kind == store.ChangeRemoved {
			out = append(out, c.IDs...)
		}
	}
	slices.Sort(out)
	return out
}

func accountMessages(t *testing.T, db *DB, accountID string) []string {
	t.Helper()
	return queryStrings(t, db, `SELECT id FROM messages WHERE account_id = ? ORDER BY id`, accountID)
}

func evenMessage(id string) bool {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "message-"))
	return err == nil && n%2 == 0
}

// The account's mail goes from every read at the hide's commit, while its rows go a batch at a time; the hide records
// the account's deletion (CR-5), whose resume (PurgeAccountMail again, as core/ffi finishAccountDeletion sends it at
// the writer's next open) finishes a purge a crash stopped between batches; every removed message is logged.
func TestPurgeAccountMailHidesAtOnceAndResumesAfterACrash(t *testing.T) {
	writer, reader := seedPurgeStore(t, 2400, true)
	ctx := context.Background()
	before := accountMessages(t, writer, "account-0")
	keep := len(accountMessages(t, writer, "account-1"))
	crashPurgeAt(t, 1)
	generation := int64(4)
	if _, err := purge(t, writer, "account-0", &generation); err == nil {
		t.Fatal("the crashed purge reported success")
	}
	pending, err := writer.PendingAccountPurges(ctx)
	if err != nil || !slices.Equal(pending, []string{"account-0"}) {
		t.Fatalf("pending = %v %v", pending, err)
	}
	if left := len(accountMessages(t, writer, "account-0")); left != len(before)-purgeBatchSize {
		t.Fatalf("after one batch %d of %d messages are left", left, len(before))
	}
	if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM account_mail_sources WHERE account_id = 'account-0'`); got != 0 {
		t.Fatalf("the hide left the source: %d", got)
	}
	deletion, recorded, err := writer.AccountDeletion(ctx, "account-0")
	if err != nil || !recorded || deletion.SourceGeneration == nil || *deletion.SourceGeneration != generation ||
		len(deletion.SecretKinds) != len(MailSecretKinds) || deletion.Purge != nil {
		t.Fatalf("the hide's recorded deletion = %+v %v %v", deletion, recorded, err)
	}
	if maintained, err := writer.Maintain(ctx, time.Now()); err != nil || !maintained.SearchChecked {
		t.Fatalf("Maintain = %+v %v", maintained, err)
	}
	if left := len(accountMessages(t, writer, "account-0")); left != len(before)-purgeBatchSize {
		t.Fatalf("the maintenance pass resumed the purge (%d left): only the deletion does", left)
	}

	// Every read leaves account-0 out, half removed as it is.
	assertHidden := func(label string, ids []string) {
		t.Helper()
		for _, id := range ids {
			if evenMessage(id) {
				t.Fatalf("%s shows account-0's %s", label, id)
			}
		}
	}
	page, err := reader.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts(), Limit: 500})
	if err != nil || len(page) == 0 {
		t.Fatalf("inbox = %d %v", len(page), err)
	}
	var pageIDs []string
	for _, m := range page {
		pageIDs = append(pageIDs, m.ID)
	}
	assertHidden("the inbox", pageIDs)
	onlyHidden, err := reader.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("account-0"), Limit: 50})
	if err != nil || len(onlyHidden) != 0 {
		t.Fatalf("account-0's own inbox = %d %v", len(onlyHidden), err)
	}
	count, err := reader.MailboxCount(ctx, store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("account-0")})
	if err != nil || count != 0 {
		t.Fatalf("account-0's inbox count = %d %v", count, err)
	}
	unread, err := reader.UnreadConversationCount(ctx, "INBOX", store.OnlyAccounts("account-0"), "")
	if err != nil || unread != 0 {
		t.Fatalf("account-0's unread = %d %v", unread, err)
	}
	folders, err := reader.FolderUnreadCounts(ctx, "account-0")
	if err != nil {
		t.Fatal(err)
	}
	for path, n := range folders {
		if n != 0 {
			t.Fatalf("account-0's %s counts %d unread", path, n)
		}
	}
	if active, err := reader.ActiveMessageCount(ctx); err != nil || active != keep {
		t.Fatalf("active = %d %v, want %d", active, err, keep)
	}
	if mailboxes, err := reader.Mailboxes(ctx, store.OnlyAccounts("account-0"), 50); err != nil || len(mailboxes) != 0 {
		t.Fatalf("account-0's mailboxes = %v %v", mailboxes, err)
	}
	left := accountMessages(t, writer, "account-0")
	if summary, err := reader.MessageSummary(ctx, left[0]); err != nil || summary != nil {
		t.Fatalf("summary of a hidden message = %v %v", summary, err)
	}
	if summaries, err := reader.MessageSummaries(ctx, left[:3]); err != nil || len(summaries) != 0 {
		t.Fatalf("summaries of hidden messages = %v %v", summaries, err)
	}
	if thread, err := reader.ThreadDetail(ctx, left[0], store.AllAccounts()); err != nil || len(thread) != 0 {
		t.Fatalf("thread of a hidden message = %v %v", thread, err)
	}
	for _, query := range []string{"project", "is:unread in:inbox"} {
		found, err := reader.Search(ctx, timingRequest(query, SearchMessages, 200))
		if err != nil || len(found.Hits) == 0 {
			t.Fatalf("search %q = %d %v", query, len(found.Hits), err)
		}
		var hits []string
		for _, hit := range found.Hits {
			hits = append(hits, hit.Message.MessageID)
		}
		assertHidden("search "+query, hits)
	}
	set, err := reader.ChangeSetSince(ctx, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(set.Unnamed, store.ScopeMailbox) {
		t.Fatalf("the hide didn't reload the views: %+v", set.Unnamed)
	}
	for _, m := range set.Messages {
		if evenMessage(m.MessageID) && !m.Removed {
			t.Fatalf("change set shows hidden %s", m.MessageID)
		}
	}

	// The deletion's resume finishes it, unfenced as finishAccountDeletion sends it, and reports what both runs
	// removed (the log), once.
	purgeBatchGate = nil
	resumed, err := purge(t, writer, "account-0", nil)
	if err != nil || !slices.Equal(resumed.RemovedMessageIDs, before) || len(resumed.PreservedMessageIDs) != 0 {
		t.Fatalf("resume = %d removed %v, want %d", len(resumed.RemovedMessageIDs), err, len(before))
	}
	if left := accountMessages(t, writer, "account-0"); len(left) != 0 {
		t.Fatalf("%d messages left", len(left))
	}
	for _, table := range []string{"threads", "mailbox_messages", "mail_search_documents", "mail_search_state", "mailboxes"} {
		if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM `+table+` WHERE account_id = 'account-0'`); got != 0 {
			t.Fatalf("%s keeps %d rows of account-0", table, got)
		}
	}
	if pending, _ := writer.PendingAccountPurges(ctx); len(pending) != 0 {
		t.Fatalf("pending after the resume = %v", pending)
	}
	if got := removedInChangeLog(t, writer); !slices.Equal(got, before) {
		t.Fatalf("the change log names %d removed messages, want the %d the account had", len(got), len(before))
	}
	// The index is whole, and agrees with its content table (the rank-1 check compares an external-content table's
	// rows; the structural ones don't).
	if err := writer.CheckSearchIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.db.ExecContext(ctx, `INSERT INTO mail_search_fts(mail_search_fts, rank) VALUES('integrity-check', 1)`); err != nil {
		t.Fatal(err)
	}
	if active, err := reader.ActiveMessageCount(ctx); err != nil || active != keep {
		t.Fatalf("active after = %d %v, want %d", active, err, keep)
	}
	// A fenced retry after it (the host's own PurgeAccountMail): the source is gone, which passes the fence.
	if third, err := purge(t, writer, "account-0", &generation); err != nil || len(third.RemovedMessageIDs)+len(third.PreservedMessageIDs) != 0 {
		t.Fatalf("third run = %+v %v", third, err)
	}
}

// The other reads run, and leave the purging account out, while its purge is pending.
func TestReadsLeaveAPurgingAccountOut(t *testing.T) {
	writer, reader := seedHeavyReadStore(t, 3000)
	ctx := context.Background()
	mmExec(t, writer, `INSERT INTO core_account_purges (account_id, started_at) VALUES ('account-0', 0)`)
	split := TriageContext{Now: time.Unix(1_767_225_600, 0), Location: time.UTC,
		Accounts: []TriageAccount{{AccountID: "account-0", Address: "me0@example.com"}, {AccountID: "account-1", Address: "me1@example.com"}}}
	pages := map[string]func() ([]store.MailboxListMessage, error){
		"split": func() ([]store.MailboxListMessage, error) {
			return reader.SplitPage(ctx, SplitQuery{Triage: split, Accounts: store.AllAccounts(), SplitID: "important", Limit: 200})
		},
		"flagged": func() ([]store.MailboxListMessage, error) {
			return reader.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts(), Limit: 200})
		},
		"folder": func() ([]store.MailboxListMessage, error) {
			return reader.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListFolder, Path: "Archive", AccountID: "account-0", Limit: 200})
		},
		"contact": func() ([]store.MailboxListMessage, error) {
			return reader.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListContact, Address: "sender002@example.com",
				Accounts: store.AllAccounts(), Limit: 200})
		},
	}
	for name, page := range pages {
		rows, err := page()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, m := range rows {
			if evenMessage(m.ID) {
				t.Fatalf("%s shows account-0's %s", name, m.ID)
			}
		}
	}
	if _, err := reader.SplitCounts(ctx, split, store.AllAccounts(), "", SplitCountOverlay{}); err != nil {
		t.Fatal(err)
	}
	ids, err := reader.NotificationMessageIDs(ctx, store.AllAccounts(), nil, 256)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if evenMessage(id) {
			t.Fatalf("notifications name account-0's %s", id)
		}
	}
	if active, perAccount, err := reader.MessageCounts(ctx, []string{"account-0", "account-1"}); err != nil || perAccount[0] != 0 || active != perAccount[1] {
		t.Fatalf("counts = %d %v %v", active, perAccount, err)
	}
	if sections, err := reader.SearchSuggestions(ctx, SuggestionRequest{Query: "sender"}); err != nil {
		t.Fatalf("suggestions = %v %v", sections, err)
	}
	if found, err := reader.KnowledgeSearch(ctx, KnowledgeQuery{Text: "project milestones", Limit: 50}); err != nil {
		t.Fatal(err)
	} else {
		for _, c := range found {
			if evenMessage(c.MessageID) {
				t.Fatalf("knowledge search finds account-0's %s", c.MessageID)
			}
		}
	}
	if open, err := reader.ConversationOpen(ctx, "message-00000002", store.AllAccounts(), 4096, NoOpenBudget); err != nil || len(open.Messages) != 0 {
		t.Fatalf("open = %d %v", len(open.Messages), err)
	}
	if open, err := reader.ConversationOpen(ctx, "message-00000003", store.AllAccounts(), 4096, NoOpenBudget); err != nil || len(open.Messages) == 0 {
		t.Fatalf("account-1's open = %d %v", len(open.Messages), err)
	}
}

// The app's retry of the deletion resumes the purge: its result names everything every run removed (the log), so the
// Swift part clears its rows of the first run's messages too; the change log names all of it.
func TestPurgeAccountMailRetryResumesAPendingPurge(t *testing.T) {
	writer, _ := seedPurgeStore(t, 2400, true)
	before := accountMessages(t, writer, "account-0")
	crashPurgeAt(t, 2)
	generation := int64(4)
	if _, err := purge(t, writer, "account-0", &generation); err == nil {
		t.Fatal("the crashed purge reported success")
	}
	purgeBatchGate = nil
	// The source went with the hide; the pending purge passed its fence, so a stale generation doesn't refuse it.
	stale := int64(9)
	result, err := purge(t, writer, "account-0", &stale)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.RemovedMessageIDs, before) {
		t.Fatalf("the retry reports %d removed, want all %d the account had", len(result.RemovedMessageIDs), len(before))
	}
	if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM core_account_purge_messages`); got != 0 {
		t.Fatalf("the reported log keeps %d rows", got)
	}
	if got := removedInChangeLog(t, writer); !slices.Equal(got, before) {
		t.Fatalf("the change log names %d removed messages, want %d", len(got), len(before))
	}
}

// The account's search state goes with its purge, not only at the hide: each batch's search-document delete fires
// mail_search_documents_after_delete, which writes the account's row again.
func TestAPurgeLeavesNoSearchStateOfTheAccount(t *testing.T) {
	writer, _ := seedPurgeStore(t, 1200, true)
	if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM mail_search_state WHERE account_id = 'account-0'`); got != 1 {
		t.Fatalf("the seed has %d search state rows of account-0, want 1", got)
	}
	generation := int64(4)
	if _, err := purge(t, writer, "account-0", &generation); err != nil {
		t.Fatal(err)
	}
	if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM mail_search_state WHERE account_id = 'account-0'`); got != 0 {
		t.Fatalf("the purge left %d search state rows of account-0", got)
	}
	if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM mail_search_state WHERE account_id = 'account-1'`); got != 1 {
		t.Fatalf("account-1 has %d search state rows, want 1", got)
	}
}

// Adding a purging account again finishes its purge first: the new account starts empty, nothing of the old one
// comes back or mixes in. Adopting implicit sources leaves a purging account without one.
func TestAddingAPurgingAccountAgainFinishesItsPurgeFirst(t *testing.T) {
	writer, reader := seedPurgeStore(t, 1600, true)
	ctx := context.Background()
	crashPurgeAt(t, 1)
	generation := int64(4)
	if _, err := purge(t, writer, "account-0", &generation); err == nil {
		t.Fatal("the crashed purge reported success")
	}
	purgeBatchGate = nil
	var adopted AdoptImplicitDirectSourcesResult
	if err := applyJournal(t, writer, "AdoptImplicitDirectSources", map[string]any{"accountIDs": []string{"account-0", "account-1"}}, &adopted); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(adopted.AdoptedAccountIDs, []string{"account-1"}) {
		t.Fatalf("adopted = %v", adopted.AdoptedAccountIDs)
	}
	if len(accountMessages(t, writer, "account-0")) == 0 {
		t.Fatal("the test needs the purge still pending")
	}
	var setup CacheAccountSetupResult
	if err := applyJournal(t, writer, "CacheAccountSetup", map[string]any{"accountID": "account-0", "directSource": true,
		"inbox": map[string]any{"id": "account-0-inbox-new", "name": "INBOX", "path": "INBOX"}}, &setup); err != nil {
		t.Fatal(err)
	}
	if !setup.CreatedSource {
		t.Fatal("the account added again got no source")
	}
	if left := accountMessages(t, writer, "account-0"); len(left) != 0 {
		t.Fatalf("the old account's %d messages outlived its re-adding", len(left))
	}
	if pending, _ := writer.PendingAccountPurges(ctx); len(pending) != 0 {
		t.Fatalf("pending = %v", pending)
	}
	if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM core_account_purge_messages WHERE account_id = 'account-0'`); got != 0 {
		t.Fatalf("the old account's purge log outlived its re-adding: %d rows", got)
	}
	// The new account's mail shows.
	mmExec(t, writer, `INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id, mailbox_path, sent_at)
		VALUES ('fresh', 'a@example.com', 'Hello', 'p', 'personal', 'account-0', 'INBOX', 1)`)
	mmExec(t, writer, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES ('account-0', 'INBOX', 1, 1, 'fresh')`)
	page, err := reader.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("account-0"), Limit: 10})
	if err != nil || len(page) != 1 || page[0].ID != "fresh" {
		t.Fatalf("the new account's inbox = %+v %v", page, err)
	}
}

// Moving messages another account holds costs about ten times a removal: a batch moves at most
// purgeMovesPerBatch, and every move still happens.
func TestPurgeAccountMailBoundsTheMovesPerBatch(t *testing.T) {
	writer, _ := seedPurgeStore(t, 600, false) // account-0's threads hold account-1's messages
	moved := mmScalar[int](t, writer, `SELECT COUNT(*) FROM messages m JOIN threads t ON t.id = m.thread_id
		WHERE t.account_id = 'account-0' AND m.account_id = 'account-1'`)
	if moved <= purgeMovesPerBatch {
		t.Fatalf("the test needs more than %d moves, has %d", purgeMovesPerBatch, moved)
	}
	batches := 0
	purgeBatchHook = func(string, time.Duration) { batches++ }
	t.Cleanup(func() { purgeBatchHook = nil })
	result, err := purge(t, writer, "account-0", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.PreservedMessageIDs) != moved || len(result.RemovedMessageIDs) != 300 {
		t.Fatalf("moved %d removed %d, want %d and 300", len(result.PreservedMessageIDs), len(result.RemovedMessageIDs), moved)
	}
	if want := (moved + purgeMovesPerBatch - 1) / purgeMovesPerBatch; batches < want {
		t.Fatalf("%d batches for %d moves", batches, moved)
	}
	if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM threads WHERE account_id = 'account-0'`); got != 0 {
		t.Fatalf("%d threads of account-0 left", got)
	}
}

// Two pending purges (B1, the 2026-11-22 review): account-1's purge stopped after its hide, and account-0's purge
// meets messages only account-1 holds or owns. An account being purged keeps nothing, so they go with account-0's
// purge (logged for both deletions) instead of failing every batch on account-1's missing mailboxes; account-1's
// deletion then finishes its own.
func TestAPurgingAccountKeepsNothingOfAnotherPurge(t *testing.T) {
	writer, _ := seedPurgeStore(t, 2400, false) // account-0's threads hold account-1's messages
	ctx := context.Background()
	shared := queryStrings(t, writer, `SELECT m.id FROM messages m JOIN threads t ON t.id = m.thread_id
		WHERE t.account_id = 'account-0' AND m.account_id = 'account-1' ORDER BY m.id`)
	if len(shared) == 0 {
		t.Fatal("the test needs account-1's messages in account-0's threads")
	}
	crashPurgeAt(t, 0)
	if _, err := purge(t, writer, "account-1", nil); err == nil {
		t.Fatal("the gate didn't stop account-1's purge")
	}
	purgeBatchGate = nil
	result, err := purge(t, writer, "account-0", nil)
	if err != nil {
		t.Fatalf("account-0's purge with account-1's pending: %v", err)
	}
	if len(result.PreservedMessageIDs) != 0 {
		t.Fatalf("moved %d messages to an account being purged", len(result.PreservedMessageIDs))
	}
	removed := map[string]bool{}
	for _, id := range result.RemovedMessageIDs {
		removed[id] = true
	}
	for _, id := range shared {
		if !removed[id] {
			t.Fatalf("account-1's %s in account-0's thread isn't reported removed", id)
		}
	}
	if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM core_account_purge_messages WHERE account_id = 'account-1' AND preserved = 0`); got < len(shared) {
		t.Fatalf("account-1's log names %d of the %d messages account-0's purge removed for it", got, len(shared))
	}
	if _, err := purge(t, writer, "account-1", nil); err != nil {
		t.Fatalf("account-1's resume: %v", err)
	}
	if pending, _ := writer.PendingAccountPurges(ctx); len(pending) != 0 {
		t.Fatalf("pending = %v", pending)
	}
	if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM messages`); got != 0 {
		t.Fatalf("%d messages outlived both purges", got)
	}
}

// A message no batch can move (B1): the batch halves down to that one message, which is then dropped (removed as if
// no other account held it), so the purge ends; the drop is logged, and reported as removed.
func TestAPurgeDropsAMessageItCannotMove(t *testing.T) {
	writer, _ := seedPurgeStore(t, 600, false)
	ctx := context.Background()
	stuck := queryStrings(t, writer, `SELECT m.id FROM messages m JOIN threads t ON t.id = m.thread_id
		WHERE t.account_id = 'account-0' AND m.account_id = 'account-1' ORDER BY m.id LIMIT 1`)[0]
	purgeSurgeryFault = func(id string) error {
		if id == stuck {
			return errors.New("this message can't move")
		}
		return nil
	}
	t.Cleanup(func() { purgeSurgeryFault = nil })
	crashPurgeAt(t, 0)
	if _, err := purge(t, writer, "account-0", nil); err == nil {
		t.Fatal("the gate didn't stop the purge")
	}
	purgeBatchGate = nil
	drain, err := writer.drainAccountPurge(ctx, "account-0", nil)
	if err != nil || !slices.Equal(drain.dropped, []string{stuck}) {
		t.Fatalf("drain = %+v %v, want %s dropped", drain, err, stuck)
	}
	if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM messages WHERE id = ?`, stuck); got != 0 {
		t.Fatal("the dropped message is still there")
	}
	result, err := purge(t, writer, "account-0", nil)
	if err != nil || !slices.Contains(result.RemovedMessageIDs, stuck) || slices.Contains(result.PreservedMessageIDs, stuck) {
		t.Fatalf("the deletion's retry doesn't report the drop as removed: %v", err)
	}
	if moved := len(result.PreservedMessageIDs); moved == 0 {
		t.Fatal("the other moves didn't happen")
	}
}

// The maintenance pass leaves a pending purge to its deletion (one resume path, at the writer's open) and runs every
// step past it: the hidden account's rows don't stop the sweep or the search check.
func TestMaintainLeavesAPendingPurgeToItsDeletion(t *testing.T) {
	writer, _ := seedPurgeStore(t, 600, true)
	ctx := context.Background()
	crashPurgeAt(t, 0)
	if _, err := purge(t, writer, "account-0", nil); err == nil {
		t.Fatal("the gate didn't stop account-0's purge")
	}
	purgeBatchGate = nil
	before := len(accountMessages(t, writer, "account-0"))
	result, err := writer.Maintain(ctx, time.Now())
	if err != nil || !result.SearchChecked {
		t.Fatalf("Maintain = %+v %v", result, err)
	}
	if pending, _ := writer.PendingAccountPurges(ctx); !slices.Equal(pending, []string{"account-0"}) {
		t.Fatalf("pending = %v", pending)
	}
	if left := len(accountMessages(t, writer, "account-0")); left != before {
		t.Fatalf("the pass removed %d of the purge's messages", before-left)
	}
	if _, recorded, err := writer.AccountDeletion(ctx, "account-0"); err != nil || !recorded {
		t.Fatalf("the purge's deletion isn't recorded: %v", err)
	}
}

// nodeBackedAccount0 makes seedPurgeStore's account-0 (own threads) Node-backed: its source, and a mirror link of
// each of its messages and copies.
func nodeBackedAccount0(t *testing.T, writer *DB) {
	t.Helper()
	mmExec(t, writer, `UPDATE account_mail_sources SET kind = 'node_backed', mode = 'node', node_id = 'node-1',
		logical_mailbox_id = 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', provider_identity = 'me0@example.com'
		WHERE account_id = 'account-0'`)
	mmExec(t, writer, `INSERT INTO node_mirror_message_links (account_id, node_message_id, message_id, hydration_state)
		SELECT 'account-0', 'n-' || id, id, 'complete' FROM messages WHERE account_id = 'account-0'`)
	mmExec(t, writer, `INSERT INTO node_mirror_membership_links (account_id, node_message_id, mailbox_path, uid_validity, uid)
		SELECT mm.account_id, 'n-' || mm.message_id, mm.mailbox_path, mm.uid_validity, mm.uid
		FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id AND m.account_id = mm.account_id
		WHERE mm.account_id = 'account-0'`)
}

// A Node-backed account's mirror links (one per message and copy) go with the batches, not the hide, which stays
// short; none is left once the purge ends.
func TestAPurgeRemovesANodeAccountsMirrorLinksInBatches(t *testing.T) {
	writer, _ := seedPurgeStore(t, 1600, true)
	nodeBackedAccount0(t, writer)
	links := mmScalar[int](t, writer, `SELECT COUNT(*) FROM node_mirror_message_links WHERE account_id = 'account-0'`)
	if links == 0 {
		t.Fatal("the test needs mirror links")
	}
	crashPurgeAt(t, 0)
	if _, err := purge(t, writer, "account-0", nil); err == nil {
		t.Fatal("the gate didn't stop the purge")
	}
	if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM node_mirror_message_links WHERE account_id = 'account-0'`); got != links {
		t.Fatalf("the hide removed mirror links: %d of %d left", got, links)
	}
	purgeBatchGate = nil
	if _, err := purge(t, writer, "account-0", nil); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"node_mirror_message_links", "node_mirror_membership_links"} {
		if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM `+table+` WHERE account_id = 'account-0'`); got != 0 {
			t.Fatalf("%s keeps %d rows of account-0", table, got)
		}
	}
}

// After a purge the maintenance passes merge the index a step at a time until it is one segment again.
func TestMaintainMergesTheSearchIndexInSteps(t *testing.T) {
	writer, _ := seedPurgeStore(t, 1200, true)
	ctx := context.Background()
	if _, err := purge(t, writer, "account-0", nil); err != nil {
		t.Fatal(err)
	}
	if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM core_store_meta WHERE key = ?`, searchMergePendingKey); got != 1 {
		t.Fatal("the purge didn't ask for the index's merge")
	}
	steps := 0
	for ; steps < 1000; steps++ {
		done, err := writer.mergeSearchIndex(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
	}
	if steps == 0 || steps == 1000 {
		t.Fatalf("merged in %d steps", steps)
	}
	if got := mmScalar[int](t, writer, `SELECT COUNT(*) FROM core_store_meta WHERE key = ?`, searchMergePendingKey); got != 0 {
		t.Fatal("the finished merge left its mark")
	}
	// One segment: 'optimize' finds nothing left to do.
	var before, after int64
	conn, err := writer.db.Conn(ctx) // the writer's one connection: total_changes() is per connection
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&before)
	if _, err := conn.ExecContext(ctx, `INSERT INTO mail_search_fts(mail_search_fts) VALUES('optimize')`); err != nil {
		t.Fatal(err)
	}
	_ = conn.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&after)
	_ = conn.Close()
	if after-before > 1 {
		t.Fatalf("optimize after the merge changed %d rows", after-before)
	}
	if err := writer.CheckSearchIndex(ctx); err != nil {
		t.Fatal(err)
	}
}

// ST-10's measurement (opt-in: PLAINPOST_PURGE_TIMING=1): purging an account of 20k messages, the longest writer
// hold and the total, with each account's own threads and with threads shared across the accounts (every message of
// the other account in them moves, the worst case).
func TestPurgeAccountMailTiming(t *testing.T) {
	if os.Getenv("PLAINPOST_PURGE_TIMING") != "1" {
		t.Skip("opt-in: PLAINPOST_PURGE_TIMING=1")
	}
	for _, run := range []struct{ ownThreads, node bool }{{true, false}, {true, true}, {false, false}} {
		ownThreads := run.ownThreads
		writer, _ := seedPurgeStore(t, 40_000, ownThreads)
		if run.node {
			nodeBackedAccount0(t, writer)
		}
		// The hide alone (the purge stopped before its first batch), then the batches (the retry resumes it).
		purgeBatchGate = func(_ string, n int) error { return errors.New("stop after the hide") }
		start := time.Now()
		if _, err := purge(t, writer, "account-0", nil); err == nil {
			t.Fatal("the gate didn't stop the purge")
		}
		hide := time.Since(start)
		purgeBatchGate = nil
		var longest time.Duration
		transactions := 0
		purgeBatchHook = func(_ string, held time.Duration) { transactions++; longest = max(longest, held) }
		// Another write every few milliseconds while the batches run (a sync page, an action): it waits for one batch
		// at most, never for the whole purge.
		probeDone, probeStopped := make(chan struct{}), make(chan struct{})
		var longestWait time.Duration
		probes := 0
		go func() {
			defer close(probeStopped)
			for {
				select {
				case <-probeDone:
					return
				case <-time.After(5 * time.Millisecond):
				}
				asked := time.Now()
				if err := writer.Update(context.Background(), func(tx *sql.Tx) error {
					longestWait = max(longestWait, time.Since(asked))
					_, err := tx.Exec(`INSERT OR REPLACE INTO core_store_meta (key, value) VALUES ('purge-timing-probe', ?)`, probes)
					return err
				}); err != nil {
					t.Error(err)
					return
				}
				probes++
			}
		}()
		batchesStart := time.Now()
		result, err := purge(t, writer, "account-0", nil)
		batches := time.Since(batchesStart)
		close(probeDone)
		<-probeStopped
		purgeBatchHook = nil
		if err != nil {
			t.Fatal(err)
		}
		if probes == 0 || longestWait >= batches {
			t.Fatalf("other writes: %d, longest wait %v of the batches' %v: the purge held the writer throughout", probes, longestWait, batches)
		}
		total := time.Since(start)
		// The index's merge after it, a step per transaction.
		var longestMerge time.Duration
		merges := 0
		for done := false; !done; merges++ {
			stepStart := time.Now()
			if done, err = writer.mergeSearchIndex(context.Background(), 1); err != nil {
				t.Fatal(err)
			}
			longestMerge = max(longestMerge, time.Since(stepStart))
		}
		fmt.Printf("GO_PURGE_TIMING {\"node\":%v,\"ownThreads\":%v,\"removed\":%d,\"moved\":%d,\"batches\":%d,\"hideMs\":%.1f,\"longestBatchMs\":%.1f,\"totalMs\":%d,\"otherWrites\":%d,\"longestOtherWriteWaitMs\":%.1f,\"mergeSteps\":%d,\"longestMergeMs\":%.1f}\n",
			run.node, ownThreads, len(result.RemovedMessageIDs), len(result.PreservedMessageIDs), transactions,
			float64(hide.Microseconds())/1000, float64(longest.Microseconds())/1000, total.Milliseconds(),
			probes, float64(longestWait.Microseconds())/1000, merges, float64(longestMerge.Microseconds())/1000)
	}
}
