//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The scale fixture: 10,000 messages over three accounts, as a synced store holds them: about a third in the
// Inbox, the rest in Archive, Sent, Trash and a few folders (Gmail's copies in All Mail too), threads of one to
// five messages, some starred, some held by a rule or a Node bulk job, a few attachments.
const scaleMessages = 10_000

// scaleBody is each message's text: 200 bytes, or PLAINPOST_SCALE_BODY_BYTES of them, to time the reads over mail
// with real bodies (ST-8: a read that selects no body must not get slower with them).
func scaleBody() string {
	if n, err := strconv.Atoi(os.Getenv("PLAINPOST_SCALE_BODY_BYTES")); err == nil && n > 0 {
		return strings.Repeat("body ", n/5)
	}
	return strings.Repeat("body ", 40)
}

var scaleAccounts = []struct {
	id      string
	share   float64
	sent    string
	archive string
	gmail   bool
}{
	{"acc-a", 0.5, "Sent", "Archive", false},
	{"acc-b", 0.4, "[Gmail]/Sent Mail", "[Gmail]/All Mail", true},
	{"acc-c", 0.1, "Sent", "Archive", false},
}

// scaleStore is a writer seeded with the scale fixture, its file in a temp dir.
func scaleStore(tb testing.TB) *DB {
	tb.Helper()
	db, err := Open(context.Background(), tb.TempDir(), store.Writer)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	rng := rand.New(rand.NewPCG(1, 2))
	err = db.Update(context.Background(), func(tx *sql.Tx) error {
		prepare := func(q string) *sql.Stmt {
			s, err := tx.Prepare(q)
			if err != nil {
				tb.Fatal(err)
			}
			return s
		}
		message := prepare(`INSERT INTO messages (id, thread_id, account_id, from_email, from_display_name, subject,
            preview, smart_category, labels_json, is_seen, mailbox_path, is_deleted, sent_at, rfc_message_id,
            to_emails) VALUES (?, ?, ?, ?, ?, ?, ?, 'personal', '[]', ?, ?, ?, ?, ?, ?)`)
		body := prepare(`INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)`)
		member := prepare(`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags)
            VALUES (?, ?, 1, ?, ?, ?)`)
		thread := prepare(`INSERT OR IGNORE INTO threads (id, account_id, subject_normalized, participant_emails)
            VALUES (?, ?, ?, '')`)
		rule := prepare(`INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at)
            VALUES (?, ?, 'skipInbox', '[]', 0)`)
		hidden := prepare(`INSERT INTO node_bulk_hidden (job_id, message_id, conversation_key) VALUES ('job', ?, ?)`)
		attachment := prepare(`INSERT INTO incoming_message_attachments (message_id, part_path, ordinal, filename,
            mime_type, byte_count, sha256, payload) VALUES (?, '2', 0, 'file.pdf', 'application/pdf', 4, ?, zeroblob(4))`)
		if _, err := tx.Exec(`INSERT INTO node_bulk_jobs (job_id, account_id, mailbox_path, payload, due_at, created_at)
            VALUES ('job', 'acc-a', 'INBOX', x'00', 0, 0)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at)
            VALUES ('acc-a', 'direct', 1, 0)`); err != nil {
			return err
		}
		for _, a := range scaleAccounts {
			for i, path := range []string{"INBOX", a.sent, a.archive, "Trash", "Folder1", "Folder2", "Folder3"} {
				if _, err := tx.Exec(`INSERT INTO mailboxes (id, account_id, name, path) VALUES (?, ?, ?, ?)`,
					fmt.Sprintf("mbx-%s-%d", a.id, i), a.id, path, path); err != nil {
					return err
				}
			}
		}
		uid := 0
		threadSize, threadID := 0, ""
		start := 1_700_000_000.0
		for i := range scaleMessages {
			var acct = scaleAccounts[0]
			switch r := float64(i%100) / 100; {
			case r < scaleAccounts[0].share:
			case r < scaleAccounts[0].share+scaleAccounts[1].share:
				acct = scaleAccounts[1]
			default:
				acct = scaleAccounts[2]
			}
			id := fmt.Sprintf("msg_%05d", i)
			if threadSize == 0 {
				threadSize = 1 + rng.IntN(5)
				threadID = fmt.Sprintf("thr_%s_%05d", acct.id, i)
			}
			threadSize--
			if _, err := thread.Exec(threadID, acct.id, "subject"); err != nil {
				return err
			}
			var path string
			switch r := rng.Float64(); {
			case r < 0.33:
				path = "INBOX"
			case r < 0.73:
				path = acct.archive
			case r < 0.88:
				path = acct.sent
			case r < 0.93:
				path = "Trash"
			default:
				path = fmt.Sprintf("Folder%d", 1+rng.IntN(3))
			}
			seen := rng.Float64() < 0.8
			deleted := rng.Float64() < 0.01
			sentAt := start + float64(i)*60 + float64(rng.IntN(30))
			subject := fmt.Sprintf("Subject %d about things", i)
			if _, err := message.Exec(id, threadID, acct.id, fmt.Sprintf("sender%d@example.com", i%300), "Sender",
				subject, "A short preview of the message", seen, path, deleted, sentAt,
				"<"+id+"@example.com>", "me@example.com"); err != nil {
				return err
			}
			if _, err := body.Exec(id, scaleBody()); err != nil {
				return err
			}
			flags := ""
			if seen {
				flags = `\Seen`
			}
			if rng.Float64() < 0.02 {
				flags += ` \Flagged`
			}
			uid++
			if _, err := member.Exec(acct.id, path, uid, id, flags); err != nil {
				return err
			}
			if acct.gmail && path != acct.archive && path != "Trash" {
				uid++
				if _, err := member.Exec(acct.id, acct.archive, uid, id, flags); err != nil {
					return err
				}
			}
			if path == "INBOX" && rng.Float64() < 0.01 {
				if _, err := rule.Exec(id, acct.id); err != nil {
					return err
				}
			}
			if acct.id == "acc-a" && path == "INBOX" && rng.Float64() < 0.005 {
				if _, err := hidden.Exec(id, threadID); err != nil {
					return err
				}
			}
			if rng.Float64() < 0.05 {
				if _, err := attachment.Exec(id, strings.Repeat("ab", 32)); err != nil {
					return err
				}
			}
		}
		// P5-r2's label list: every 20th message is labelled, every 200th excluded again.
		if _, err := tx.Exec(`INSERT INTO mail_labels (id, title, normalized_title, created_at, updated_at)
            VALUES ('lbl-scale', 'Scale', 'scale', 0, 0)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO message_label_assignments (message_id, label_id, source_kind, created_at)
            SELECT id, 'lbl-scale', 'user', 0 FROM messages WHERE CAST(substr(id, 5) AS INTEGER) % 20 = 0`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO message_label_exclusions (message_id, label_id, created_at)
            SELECT id, 'lbl-scale', 0 FROM messages WHERE CAST(substr(id, 5) AS INTEGER) % 200 = 0`); err != nil {
			return err
		}
		for i := range 200 {
			if _, err := AppendChange(context.Background(), tx, "messagesChanged", []string{fmt.Sprintf("msg_%05d", i)}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := db.db.Exec(`SELECT 1`); err != nil {
		tb.Fatal(err)
	}
	return db
}

// scaleRead is one read the core serves, as the app makes it.
type scaleRead struct {
	name string
	// page: the 2 ms budget for a 50-row first page applies; an aggregate or a search has its own.
	budget time.Duration
	run    func(ctx context.Context, db *DB) error
}

// The budgets. A 50-row first page: 2 ms (phase 4 plan, P4-a2). The Done page and a LIKE search read every
// candidate's thread or text until the page fills, and a count or unread total reads the whole folder, so theirs
// are regression guards rather than the page target (their measured times are in the batch report).
const (
	pageBudget      = 2 * time.Millisecond
	doneBudget      = 10 * time.Millisecond
	aggregateBudget = 15 * time.Millisecond
	// The Done rows walk for a small account reads past most of the store's Done candidates before its 50 rows
	// fill; it measured 8.9-10.9 ms alone on a busy Mac and failed the release build at its old 10 ms (#132).
	doneSmallAccountRowsBudget = 15 * time.Millisecond
)

func scaleReads() []scaleRead {
	list := func(q store.MailboxQuery) func(context.Context, *DB) error {
		return func(ctx context.Context, db *DB) error {
			rows, err := db.MailboxPage(ctx, q)
			if err == nil && len(rows) == 0 {
				err = fmt.Errorf("%+v: no rows", q)
			}
			return err
		}
	}
	sent := []store.SentMailbox{}
	for _, a := range scaleAccounts {
		sent = append(sent, store.SentMailbox{AccountID: a.id, Path: a.sent})
	}
	// Client-runtime C1: a MailboxRows page and the page after it (from page 1's cursor).
	rows := func(q RowsQuery) func(context.Context, *DB) error {
		return func(ctx context.Context, db *DB) error {
			first, err := db.MailboxRows(ctx, q, "", "fp")
			if err == nil && first.Next == "" {
				err = fmt.Errorf("%+v: one page", q)
			}
			if err == nil {
				_, err = db.MailboxRows(ctx, q, first.Next, "fp")
			}
			return err
		}
	}
	// A split tab's rows rank the whole Inbox first, as SplitPage does (not listed here either); TestRowsPageTimeIsFlat
	// times them.
	return []scaleRead{
		{"rows inbox all", doneBudget, rows(RowsQuery{List: store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts()}, Limit: 50})},
		{"rows inbox one account", doneBudget, rows(RowsQuery{List: store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("acc-a")}, Limit: 50})},
		{"rows inbox small account", doneBudget, rows(RowsQuery{List: store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("acc-c")}, Limit: 50})},
		{"rows folder sparse", doneBudget, rows(RowsQuery{List: store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-c", Path: "Folder3"}, Limit: 5})},
		{"rows folder inbox", doneBudget, rows(RowsQuery{List: store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-a", Path: "INBOX"}, Limit: 50})},
		{"rows flagged", doneBudget, rows(RowsQuery{List: store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts()}, Limit: 50})},
		{"rows sent", doneBudget, rows(RowsQuery{List: store.MailboxQuery{Kind: store.ListSent, Accounts: store.AllAccounts(), SentMailboxes: sent}, Limit: 50})},
		{"rows done small account", doneSmallAccountRowsBudget, rows(RowsQuery{List: store.MailboxQuery{Kind: store.ListDone, Done: []store.DonePaths{
			{AccountID: "acc-c", Archive: "Archive", Excluded: []string{"INBOX", "Trash"}, Sent: ptr("Sent")}}}, Limit: 50})},
		{"page inbox all", pageBudget, list(store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts(), Limit: 50})},
		{"page inbox one account", pageBudget, list(store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("acc-a"), Limit: 50})},
		{"page inbox small account", pageBudget, list(store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("acc-c"), Limit: 50})},
		{"page inbox two accounts", pageBudget, list(store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("acc-a", "acc-b"), Limit: 50})},
		{"page archive all", pageBudget, list(store.MailboxQuery{Kind: store.ListMailbox, Path: "Archive", Accounts: store.AllAccounts(), Limit: 50})},
		{"page folder inbox", pageBudget, list(store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-a", Path: "INBOX", Limit: 50})},
		{"page folder sparse", pageBudget, list(store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-c", Path: "Folder3", Limit: 50})},
		{"page flagged", pageBudget, list(store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts(), Limit: 50})},
		{"page sent", pageBudget, list(store.MailboxQuery{Kind: store.ListSent, Accounts: store.AllAccounts(), SentMailboxes: sent, Limit: 50})},
		{"page done", doneBudget, list(store.MailboxQuery{Kind: store.ListDone, Limit: 50, Done: []store.DonePaths{
			{AccountID: "acc-a", Archive: "Archive", Excluded: []string{"INBOX", "Trash"}, Sent: ptr("Sent")},
			{AccountID: "acc-c", Archive: "Archive", Excluded: []string{"INBOX", "Trash"}, Sent: ptr("Sent")},
		}})},
		{"page sent small account", pageBudget, list(store.MailboxQuery{Kind: store.ListSent, Accounts: store.OnlyAccounts("acc-c"), SentMailboxes: sent, Limit: 50})},
		{"page done small account", doneBudget, list(store.MailboxQuery{Kind: store.ListDone, Limit: 50, Done: []store.DonePaths{
			{AccountID: "acc-c", Archive: "Archive", Excluded: []string{"INBOX", "Trash"}, Sent: ptr("Sent")},
		}})},
		{"page inbox search", doneBudget, list(store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts(), Limit: 50, Query: "about"})},
		{"count inbox all", aggregateBudget, func(ctx context.Context, db *DB) error {
			_, err := db.MailboxCount(ctx, store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts()})
			return err
		}},
		{"count inbox one account", aggregateBudget, func(ctx context.Context, db *DB) error {
			_, err := db.MailboxCount(ctx, store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("acc-a")})
			return err
		}},
		{"count sent", aggregateBudget, func(ctx context.Context, db *DB) error {
			_, err := db.MailboxCount(ctx, store.MailboxQuery{Kind: store.ListSent, Accounts: store.AllAccounts(), SentMailboxes: sent})
			return err
		}},
		{"unread conversations inbox all", aggregateBudget, func(ctx context.Context, db *DB) error {
			_, err := db.UnreadConversationCount(ctx, "INBOX", store.AllAccounts(), "")
			return err
		}},
		{"unread conversations inbox one account", aggregateBudget, func(ctx context.Context, db *DB) error {
			_, err := db.UnreadConversationCount(ctx, "INBOX", store.OnlyAccounts("acc-b"), "")
			return err
		}},
		{"folder unread counts", 2 * aggregateBudget, func(ctx context.Context, db *DB) error {
			_, err := db.FolderUnreadCounts(ctx, "acc-a")
			return err
		}},
		{"thread detail", pageBudget, func(ctx context.Context, db *DB) error {
			list, err := db.ThreadDetail(ctx, "msg_05000", store.AllAccounts())
			if err == nil && len(list) == 0 {
				err = fmt.Errorf("no messages")
			}
			return err
		}},
		{"thread detail with drafts", pageBudget, func(ctx context.Context, db *DB) error {
			list, _, err := db.ThreadDetailWithDrafts(ctx, "msg_05000", store.AllAccounts())
			if err == nil && len(list) == 0 {
				err = fmt.Errorf("no messages")
			}
			return err
		}},
		{"message attachments", pageBudget, func(ctx context.Context, db *DB) error {
			_, err := db.MessageAttachments(ctx, "msg_05000")
			return err
		}},
		{"thread row", pageBudget, func(ctx context.Context, db *DB) error {
			_, err := db.Thread(ctx, "thr_acc-a_05000")
			return err
		}},
		{"mailboxes", pageBudget, func(ctx context.Context, db *DB) error {
			_, err := db.Mailboxes(ctx, store.OnlyAccounts("acc-b"), 500)
			return err
		}},
		{"mail sources", pageBudget, func(ctx context.Context, db *DB) error {
			_, err := db.MailSources(ctx)
			return err
		}},
		// P5-r2's lists.
		{"page label", doneBudget, list(store.MailboxQuery{Kind: store.ListLabel, LabelID: "lbl-scale", Accounts: store.AllAccounts(), Limit: 50})},
		{"page muted", aggregateBudget, list(store.MailboxQuery{Kind: store.ListMuted, Roots: []string{"msg_05000@example.com", "msg_09990@example.com"}, Accounts: store.OnlyAccounts("acc-a"), Limit: 50})},
		{"page contact", pageBudget, list(store.MailboxQuery{Kind: store.ListContact, Address: "sender7@example.com", OwnAddresses: []string{"me@example.com"}, Accounts: store.OnlyAccounts("acc-a", "acc-b"), Limit: 50})},
		{"mailbox message ids inbox", aggregateBudget, func(ctx context.Context, db *DB) error {
			_, err := db.MailboxMessageIDs(ctx, "INBOX", nil)
			return err
		}},
		{"mailbox message ids folder of one account", pageBudget, func(ctx context.Context, db *DB) error {
			_, err := db.MailboxMessageIDs(ctx, "Folder3", ptr("acc-c"))
			return err
		}},
		// Every Inbox conversation, as folder unread counts read every folder.
		{"inbox older than", 2 * aggregateBudget, func(ctx context.Context, db *DB) error {
			_, err := db.InboxOlderThan(ctx, 1_700_300_000, true, true, store.AllAccounts())
			return err
		}},
		{"correspondents", aggregateBudget, func(ctx context.Context, db *DB) error {
			_, err := db.Correspondents(ctx, "acc-a", 2000)
			return err
		}},
		{"conversation siblings inbox", pageBudget, func(ctx context.Context, db *DB) error {
			_, err := db.ConversationSiblings(ctx, []string{"msg_05000", "msg_05001", "msg_09000"},
				SiblingCopies{Kind: "mailbox", Path: "INBOX", RequireMember: true}, SiblingsLeftOut{})
			return err
		}},
		{"conversation siblings done", pageBudget, func(ctx context.Context, db *DB) error {
			_, err := db.ConversationSiblings(ctx, []string{"msg_05000", "msg_05001"}, SiblingCopies{Kind: "done",
				Done: []store.DonePaths{{AccountID: "acc-a", Archive: "Archive", Excluded: []string{"INBOX", "Trash"}, Sent: ptr("Sent")}}},
				SiblingsLeftOut{Folders: map[string][]string{"acc-a": {"Folder1"}}, OwnAddresses: []string{"me@example.com"}})
			return err
		}},
		{"unsubscribe candidates", pageBudget, func(ctx context.Context, db *DB) error {
			_, err := db.UnsubscribeCandidates(ctx, "sender7@example.com", []string{"acc-a", "acc-b"})
			return err
		}},
		{"attachment messages", pageBudget, func(ctx context.Context, db *DB) error {
			rows, err := db.MessagesQuery(ctx, MessagesFilter{Kind: FilterAttachmentsFrom, Sender: "sender7@example.com",
				AccountIDs: []string{"acc-a", "acc-b"}}, OrderNewestFirst, 10, true)
			if err == nil && len(rows) == 0 {
				err = fmt.Errorf("no messages")
			}
			return err
		}},
		{"changes since", pageBudget, func(ctx context.Context, db *DB) error {
			_, err := db.ChangesSince(ctx, 100, 50)
			return err
		}},
	}
}

// TestListPlansAgree: a list with two plans (its memberships, or the date walk) gives the same rows both ways
// over the scale store, at page sizes on either side of the switch.
func TestListPlansAgree(t *testing.T) {
	requireSQLite(t)
	db := scaleStore(t)
	ctx := context.Background()
	sent := []store.SentMailbox{}
	for _, a := range scaleAccounts {
		sent = append(sent, store.SentMailbox{AccountID: a.id, Path: a.sent})
	}
	done := []store.DonePaths{
		{AccountID: "acc-a", Archive: "Archive", Excluded: []string{"INBOX", "Trash"}, Sent: ptr("Sent")},
		{AccountID: "acc-b", Archive: "[Gmail]/All Mail", Excluded: []string{"INBOX"}, Sent: ptr("[Gmail]/Sent Mail")},
		{AccountID: "acc-c", Archive: "Archive", Excluded: nil, Sent: nil},
	}
	queries := []store.MailboxQuery{
		{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts()},
		{Kind: store.ListMailbox, Path: "inbox", Accounts: store.OnlyAccounts("acc-a", "acc-c")},
		{Kind: store.ListMailbox, Path: "Folder2", Accounts: store.OnlyAccounts("acc-b")},
		{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts(), Query: "1 about"},
		// One account: the dense plan walks that account's own date index (ST-6).
		{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("acc-c")},
		{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("acc-a"), Query: "about"},
		{Kind: store.ListSent, Accounts: store.OnlyAccounts("acc-c"), SentMailboxes: sent},
		{Kind: store.ListDone, Done: done[:1]},
		{Kind: store.ListSent, Accounts: store.AllAccounts(), SentMailboxes: sent},
		{Kind: store.ListSent, Accounts: store.OnlyAccounts("acc-b"), SentMailboxes: sent, Query: "9"},
		{Kind: store.ListDone, Done: done},
		{Kind: store.ListDone, Done: done[2:]},
	}
	for _, q := range queries {
		for _, limit := range []int{1, 50, 400, 20_000} {
			q.Limit = limit
			db.strategy = strategySparse
			sparse, err := db.MailboxPage(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			db.strategy = strategyDense
			dense, err := db.MailboxPage(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			db.strategy = strategyAuto
			if len(sparse) == 0 && limit > 1 {
				t.Errorf("%+v: no rows", q)
			}
			if !slices.EqualFunc(sparse, dense, func(a, b store.MailboxListMessage) bool {
				return string(mustJSON(t, a)) == string(mustJSON(t, b))
			}) {
				t.Errorf("%+v limit %d: sparse %d rows %v…, dense %d rows %v…", q, limit, len(sparse),
					ids(sparse)[:min(5, len(sparse))], len(dense), ids(dense)[:min(5, len(dense))])
			}
		}
	}
}

// scanned matches a plan step that reads a whole table or index: "SCAN m", "SCAN mm USING COVERING INDEX x".
var scanned = regexp.MustCompile(`^SCAN (\S+)(?: USING (?:COVERING )?INDEX (\S+))?`)

// orderedWalks are the indexes a list may walk in its ORDER BY order: the walk stops at the page's last row.
var orderedWalks = []string{"messages_mailbox_list_page", "messages_flagged_page"}

// mailTables are the names the queries give messages and mailbox_messages.
var mailTables = []string{"m", "messages", "message", "t", "mm", "mailbox_messages", "copy", "sent", "kept",
	"remote", "archived"}

// TestQueryPlansUseIndexes: no read the core serves scans messages or mailbox_messages; a list walks its date
// index only in ORDER BY order (it stops after the page). The membership probe (`LIMIT 1`) is the one other
// scan, and reads one row.
func TestQueryPlansUseIndexes(t *testing.T) {
	requireSQLite(t)
	db := scaleStore(t)
	ctx := context.Background()
	type traced struct {
		query string
		args  []any
	}
	for _, read := range scaleReads() {
		t.Run(read.name, func(t *testing.T) {
			var queries []traced
			db.trace = func(query string, args []any) { queries = append(queries, traced{query, args}) }
			defer func() { db.trace = nil }()
			if err := read.run(ctx, db); err != nil {
				t.Fatal(err)
			}
			db.trace = nil
			for _, q := range queries {
				if strings.Contains(q.query, "SELECT EXISTS(SELECT 1 FROM mailbox_messages LIMIT 1)") {
					continue
				}
				plan := explain(t, db, q.query, q.args)
				for _, step := range plan {
					match := scanned.FindStringSubmatch(step)
					if match == nil || !slices.Contains(mailTables, match[1]) {
						continue
					}
					if !slices.Contains(orderedWalks, match[2]) || !inDateOrder(q.query) {
						t.Errorf("scan %q in plan:\n  %s\nof:\n%s", step, strings.Join(plan, "\n  "), q.query)
					}
				}
				if testing.Verbose() {
					t.Logf("plan:\n  %s", strings.Join(plan, "\n  "))
				}
			}
		})
	}
}

// ST-6: a dense list of one account walks that account's date index and stops at its page: it neither walks
// every account's mail (messages_mailbox_list_page) nor sorts the account's whole list.
func TestOneAccountListsWalkTheAccountsOwnDateIndex(t *testing.T) {
	requireSQLite(t)
	db := scaleStore(t)
	ctx := context.Background()
	sent := []store.SentMailbox{}
	for _, a := range scaleAccounts {
		sent = append(sent, store.SentMailbox{AccountID: a.id, Path: a.sent})
	}
	for name, q := range map[string]store.MailboxQuery{
		"mailbox": {Kind: store.ListMailbox, Path: "INBOX", Accounts: store.OnlyAccounts("acc-c"), Limit: 50},
		"sent":    {Kind: store.ListSent, Accounts: store.OnlyAccounts("acc-c"), SentMailboxes: sent, Limit: 50},
		"done": {Kind: store.ListDone, Limit: 50, Done: []store.DonePaths{
			{AccountID: "acc-c", Archive: "Archive", Excluded: []string{"INBOX", "Trash"}, Sent: ptr("Sent")}}},
	} {
		t.Run(name, func(t *testing.T) {
			type traced struct {
				query string
				args  []any
			}
			var lists []traced
			db.strategy = strategyDense
			db.trace = func(query string, args []any) {
				if strings.Contains(query, "ORDER BY m.sent_at DESC, m.id DESC") {
					lists = append(lists, traced{query, args})
				}
			}
			defer func() { db.strategy, db.trace = strategyAuto, nil }()
			if _, err := db.MailboxPage(ctx, q); err != nil {
				t.Fatal(err)
			}
			db.trace = nil
			if len(lists) != 1 {
				t.Fatalf("%d list queries", len(lists))
			}
			plan := strings.Join(explain(t, db, lists[0].query, lists[0].args), "\n  ")
			if !strings.Contains(plan, "SEARCH m USING INDEX messages_account_sent_at (account_id=?)") {
				t.Errorf("the list does not walk the account's date index:\n  %s", plan)
			}
			if strings.Contains(plan, "messages_mailbox_list_page") || strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
				t.Errorf("the list walks every account's mail, or sorts the whole list:\n  %s", plan)
			}
		})
	}
}

// inDateOrder: a list statement that walks its date index in its ORDER BY order, MailboxPage's or (client-runtime
// C1) MailboxRows' (the lesser id first among equal times, a sort of each time's few rows).
func inDateOrder(query string) bool {
	return strings.Contains(query, "ORDER BY m.sent_at DESC, m.id DESC") || strings.Contains(query, "ORDER BY m.sent_at DESC, m.id ASC")
}

func explain(t *testing.T, db *DB, query string, args []any) []string {
	t.Helper()
	rows, err := db.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain: %v\n%s", err, query)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	return plan
}

// TestQueryTiming: over the 10,000-message store, the median of 21 runs of each read is within its budget; a
// 50-row first page within 2 ms (phase 4 plan, P4-a2). Under -race the times mean nothing, so it skips.
func TestQueryTiming(t *testing.T) {
	requireSQLite(t)
	if raceEnabled {
		t.Skip("timing is meaningless under -race; run without it: go test -tags \"libsqlite3 sqlite_omit_load_extension\" -run TestQueryTiming ./core/store/sqlite")
	}
	db := scaleStore(t)
	ctx := context.Background()
	for _, read := range scaleReads() {
		if err := read.run(ctx, db); err != nil { // warm the cache and the statement
			t.Fatalf("%s: %v", read.name, err)
		}
		// A read over its budget is measured again, up to twice, and fails only when each round's median is over:
		// another process's load that comes and goes during one round doesn't fail the gate (#111).
		var times []time.Duration
		var median time.Duration
		for round := 0; round < 3; round++ {
			times = make([]time.Duration, 21)
			for i := range times {
				started := time.Now()
				if err := read.run(ctx, db); err != nil {
					t.Fatalf("%s: %v", read.name, err)
				}
				times[i] = time.Since(started)
			}
			slices.Sort(times)
			if m := times[len(times)/2]; round == 0 || m < median {
				median = m
			}
			if median <= read.budget {
				break
			}
		}
		t.Logf("%-40s median %8.3f ms  max %8.3f ms  (budget %v)", read.name,
			float64(median.Microseconds())/1000, float64(times[len(times)-1].Microseconds())/1000, read.budget)
		if median > read.budget {
			t.Errorf("%s: median %v over its %v budget", read.name, median, read.budget)
		}
	}
}

// A MailboxRows walk reads batches of one and a half times its page, but its list's sparse test measures the list
// against the page: the scale store's Sent lists 1,500 messages, which a 50-row page (a 1,000 bound) reads by the
// date walk, and a 77-message batch (a 1,540 bound) would have read by sorting all of them (10 ms, issue #73).
func TestRowsWalkIsDenseWhereThePageIs(t *testing.T) {
	requireSQLite(t)
	db := scaleStore(t)
	ctx := context.Background()
	sent := []store.SentMailbox{}
	for _, a := range scaleAccounts {
		sent = append(sent, store.SentMailbox{AccountID: a.id, Path: a.sent})
	}
	q := store.MailboxQuery{Kind: store.ListSent, Accounts: store.AllAccounts(), SentMailboxes: sent}
	type traced struct {
		query string
		args  []any
	}
	var walks []traced
	db.trace = func(query string, args []any) {
		if strings.Contains(query, "ORDER BY m.sent_at DESC, m.id ASC") {
			walks = append(walks, traced{query, args})
		}
	}
	defer func() { db.trace = nil }()
	if _, err := db.MailboxRows(ctx, RowsQuery{List: q, Limit: 50}, "", "fp"); err != nil {
		t.Fatal(err)
	}
	db.trace = nil
	if len(walks) == 0 {
		t.Fatal("no list walk was read")
	}
	for _, w := range walks {
		plan := strings.Join(explain(t, db, w.query, w.args), "\n  ")
		if strings.Contains(plan, "USE TEMP B-TREE FOR DISTINCT") || strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
			t.Errorf("the Sent walk sorts the whole list (the sparse statement) where the page walks the date index:\n  %s", plan)
		}
	}
}
