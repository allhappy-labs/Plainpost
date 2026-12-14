package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func mailboxPageAt(hour, minute int) time.Time {
	return time.Date(2026, 9, 14, hour, minute, 0, 0, time.UTC)
}

func liveMailboxPageIDs(t *testing.T, page ClientProjectionSnapshotPage) string {
	t.Helper()
	ids := make([]string, 0, len(page.Messages))
	for _, message := range page.Messages {
		ids = append(ids, string(message.Message.ID))
	}
	return strings.Join(ids, ",")
}

func seedLiveMailboxPageMessage(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, id, mailbox string, uid uint32, receivedAt time.Time) {
	t.Helper()
	seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{MessageID: mail.MessageID(id), Mailbox: mailbox, UIDValidity: 7, UID: uid, ReceivedAt: receivedAt})
}

// A folder's page holds the messages with an active membership in that folder, newest received first, each once,
// without provider-confirmed tombstones; a continuation goes on exactly after the last one, and a device's edge
// (before) is compared at the wire's whole second.
func TestLiveMailboxPageOrdersOneFolderAndContinues(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedLiveMailboxPageMessage(t, repository, logical, "i1", "INBOX", 1, mailboxPageAt(12, 0))
	seedLiveMailboxPageMessage(t, repository, logical, "a1", "Archive", 1, mailboxPageAt(11, 0))
	seedLiveMailboxPageMessage(t, repository, logical, "a2", "Archive", 2, mailboxPageAt(10, 0))
	seedLiveMailboxPageMessage(t, repository, logical, "a2", "INBOX", 2, mailboxPageAt(10, 0))
	seedLiveMailboxPageMessage(t, repository, logical, "a3", "Archive", 3, mailboxPageAt(9, 0))
	seedLiveMailboxPageMessage(t, repository, logical, "a3", "Archive", 4, mailboxPageAt(9, 0)) // listed twice
	seedLiveMailboxPageMessage(t, repository, logical, "t1", "Archive", 5, mailboxPageAt(8, 30))
	seedLiveMailboxPageMessage(t, repository, logical, "a4", "Archive", 6, mailboxPageAt(8, 0))
	// The same second, a sub-second apart: ordered by the stored time, compared to a device's edge by the second.
	seedLiveMailboxPageMessage(t, repository, logical, "s-c", "Archive", 7, mailboxPageAt(7, 0).Add(900*time.Millisecond))
	seedLiveMailboxPageMessage(t, repository, logical, "s-a", "Archive", 8, mailboxPageAt(7, 0).Add(100*time.Millisecond))
	seedLiveMailboxPageMessage(t, repository, logical, "s-b", "Archive", 9, mailboxPageAt(7, 0).Add(500*time.Millisecond))
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_tombstones(account_id,message_id,purge_at,provider_confirmed,retained_until,confirmed_at) VALUES($1,'t1',$2,true,$3,clock_timestamp())", liveAccount.String(), time.Now().Add(time.Hour), time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	read := func(request ClientProjectionMailboxPageRequest) ClientProjectionSnapshotPage {
		t.Helper()
		request.LogicalMailbox = logical
		if request.MailboxPath == "" {
			request.MailboxPath = "Archive"
		}
		page, err := repository.ClientProjectionMailboxPage(ctx, liveAccount, request)
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	whole := read(ClientProjectionMailboxPageRequest{Limit: 20})
	if got := liveMailboxPageIDs(t, whole); got != "a1,a2,a3,a4,s-c,s-b,s-a" {
		t.Fatalf("Archive = %s", got)
	}
	if len(whole.Scope) != 1 || whole.Scope[0].ProviderMailboxID != "Archive" || whole.Scope[0].LogicalMailbox != logical || whole.Head == 0 {
		t.Fatalf("page scope = %+v head %d; want the Archive view", whole.Scope, whole.Head)
	}
	first := read(ClientProjectionMailboxPageRequest{Limit: 2})
	if got := liveMailboxPageIDs(t, first); got != "a1,a2" {
		t.Fatalf("first page = %s", got)
	}
	last := first.Messages[1].Message
	if got := liveMailboxPageIDs(t, read(ClientProjectionMailboxPageRequest{Limit: 3, After: &ClientProjectionSnapshotBoundary{ReceivedAt: last.ReceivedAt, MessageID: last.ID}})); got != "a3,a4,s-c" {
		t.Fatalf("continuation = %s", got)
	}
	// The edge at a2: strictly older. An edge of a message the folder doesn't hold works by position.
	if got := liveMailboxPageIDs(t, read(ClientProjectionMailboxPageRequest{Limit: 20, Before: &ClientProjectionSnapshotBoundary{ReceivedAt: mailboxPageAt(10, 0), MessageID: "a2"}})); got != "a3,a4,s-c,s-b,s-a" {
		t.Fatalf("below a2 = %s", got)
	}
	if got := liveMailboxPageIDs(t, read(ClientProjectionMailboxPageRequest{Limit: 20, Before: &ClientProjectionSnapshotBoundary{ReceivedAt: mailboxPageAt(9, 30), MessageID: "zz"}})); got != "a3,a4,s-c,s-b,s-a" {
		t.Fatalf("below 09:30 = %s", got)
	}
	// The device holds s-b at 07:00:00 (the wire's second): s-c, a greater ID of that second, is below it, s-a is not,
	// whatever their stored sub-seconds.
	if got := liveMailboxPageIDs(t, read(ClientProjectionMailboxPageRequest{Limit: 20, Before: &ClientProjectionSnapshotBoundary{ReceivedAt: mailboxPageAt(7, 0), MessageID: "s-b"}})); got != "s-c" {
		t.Fatalf("below s-b = %s", got)
	}
	if got := liveMailboxPageIDs(t, read(ClientProjectionMailboxPageRequest{Limit: 20, MailboxPath: "INBOX"})); got != "i1,a2" {
		t.Fatalf("INBOX = %s", got)
	}

	// A folder the account doesn't have: an empty page with no scope. Another Plainpost account's logical mailbox,
	// or one that doesn't exist: not found.
	if page := read(ClientProjectionMailboxPageRequest{Limit: 20, MailboxPath: "Nowhere"}); len(page.Messages) != 0 || len(page.Scope) != 0 {
		t.Fatalf("unknown folder = %+v", page)
	}
	if _, err := repository.ClientProjectionMailboxPage(ctx, liveAccount, ClientProjectionMailboxPageRequest{LogicalMailbox: logicalMailboxID(t, []byte("mailbox-page-not-this-accounts-0")), MailboxPath: "Archive", Limit: 5}); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("unknown logical mailbox = %v; want not found", err)
	}
	if _, err := repository.ClientProjectionMailboxPage(ctx, freshLiveAccount(t, repository), ClientProjectionMailboxPageRequest{LogicalMailbox: logical, MailboxPath: "Archive", Limit: 5}); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("another account's read = %v; want not found", err)
	}
	if _, err := repository.ClientProjectionMailboxPage(ctx, liveAccount, ClientProjectionMailboxPageRequest{LogicalMailbox: logical, MailboxPath: "Archive", Limit: 5,
		Before: &ClientProjectionSnapshotBoundary{ReceivedAt: mailboxPageAt(9, 0), MessageID: "a3"}, After: &ClientProjectionSnapshotBoundary{ReceivedAt: mailboxPageAt(9, 0), MessageID: "a3"}}); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("before and after together = %v; want conflict", err)
	}
}

// A UIDVALIDITY change gives the folder a new epoch: the page's scope names it, and the retired epoch's memberships
// are not served. A folder whose (new) baseline is still importing is unavailable, not empty.
func TestLiveMailboxPageServesTheActiveEpochOnly(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedLiveMailboxPageMessage(t, repository, logical, "old-1", "Archive", 1, mailboxPageAt(11, 0))
	seedLiveMailboxPageMessage(t, repository, logical, "old-2", "Archive", 2, mailboxPageAt(10, 0))
	request := ClientProjectionMailboxPageRequest{LogicalMailbox: logical, MailboxPath: "Archive", Limit: 10}
	before, err := repository.ClientProjectionMailboxPage(ctx, liveAccount, request)
	if err != nil || liveMailboxPageIDs(t, before) != "old-1,old-2" {
		t.Fatalf("before the change = %s, %v", liveMailboxPageIDs(t, before), err)
	}
	checkpoint, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "Archive")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResetMailboxCheckpoint(ctx, liveAccount, checkpoint, 8); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ClientProjectionMailboxPage(ctx, liveAccount, request); !errors.Is(err, ErrProjectionUnavailable) {
		t.Fatalf("while the new epoch imports = %v; want unavailable", err)
	}
	successor, err := repository.LoadMailboxCheckpoint(ctx, liveAccount, logical, "Archive")
	if err != nil {
		t.Fatal(err)
	}
	delta := testDelta(logical, successor.Provider.Epoch, "old-1", "thread-old-1", "1", "re-listed", successor.Revision)
	delta.Provider.ID, delta.Memberships[0].Provider.ID = "Archive", "Archive"
	delta.ExpectedCursor, delta.Cursor = successor.Cursor, successor.Cursor+"+1"
	delta.BaselineComplete, delta.ObservedUIDValidity = true, 8
	delta.Messages[0].ReceivedAt = mailboxPageAt(11, 0)
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, delta); err != nil {
		t.Fatal(err)
	}
	after, err := repository.ClientProjectionMailboxPage(ctx, liveAccount, request)
	if err != nil || liveMailboxPageIDs(t, after) != "old-1" {
		t.Fatalf("after the change = %s, %v; want the new epoch's one message", liveMailboxPageIDs(t, after), err)
	}
	if len(after.Scope) != 1 || len(before.Scope) != 1 || after.Scope[0].ProviderEpoch == before.Scope[0].ProviderEpoch {
		t.Fatalf("scopes before %+v after %+v; want a new epoch", before.Scope, after.Scope)
	}
}

// The design's memberships-first plan (scroll past the window, decision 1): a page reads the folder's memberships
// through node_memberships' primary key, bounded by the folder and its epoch, and the messages by theirs; it never
// walks the account's messages by date (node_messages_account_received), which a sparse folder would pay for with
// the whole account.
func TestLiveMailboxPageReadsTheFoldersMembershipsFirst(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedLiveMailboxPageMessage(t, repository, logical, "a1", "Archive", 1, mailboxPageAt(11, 0))
	// A sparse folder in a large account: three Archive messages among 5,000 Inbox ones, an hour apart on both sides
	// of the device's edge.
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO node_threads(account_id,id) SELECT $1, 'bulk-t'||n FROM generate_series(1,5000) AS n`,
		`INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document) SELECT $1, 'bulk-'||n, 'bulk-t'||n, timestamptz '2026-12-14 12:00:00+00'-n*interval '1 hour', to_tsvector('simple','') FROM generate_series(1,5000) AS n`,
		`INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id) SELECT $1, $2, 'INBOX', 1, 'r'||n, 'bulk-'||n FROM generate_series(1,5000) AS n`,
		`INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id) SELECT $1, $2, 'Archive', 1, 'r'||n, 'bulk-'||n FROM generate_series(1,2) AS n`,
	} {
		args := []any{liveAccount.String()}
		if strings.Contains(statement, "node_memberships") {
			args = append(args, logical.Bytes())
		}
		if _, err := repository.pool.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repository.pool.Exec(ctx, "ANALYZE node_messages; ANALYZE node_memberships"); err != nil {
		t.Fatal(err)
	}
	for name, statement := range map[string]struct {
		sql  string
		args []any
	}{
		"first":  {clientProjectionMailboxPageFirstSQL, []any{liveAccount.String(), logical.Bytes(), "Archive", uint64(1), 51}},
		"before": {clientProjectionMailboxPageBeforeSQL, []any{liveAccount.String(), logical.Bytes(), "Archive", uint64(1), 51, mailboxPageAt(10, 0), "a1"}},
		"after":  {clientProjectionMailboxPageAfterSQL, []any{liveAccount.String(), logical.Bytes(), "Archive", uint64(1), 51, mailboxPageAt(10, 0), "a1"}},
	} {
		tx, err := repository.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(ctx, "EXPLAIN "+statement.sql, statement.args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var plan []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, line)
		}
		rows.Close()
		_ = tx.Rollback(ctx)
		text := strings.Join(plan, "\n")
		if strings.Contains(text, "node_messages_account_received") {
			t.Errorf("%s walks the account's messages by date:\n%s", name, text)
		}
		membership := -1
		for index, line := range plan {
			if strings.Contains(line, "on node_memberships") {
				membership = index
				break
			}
		}
		if membership < 0 || !strings.Contains(plan[membership], "node_memberships_pkey") || !strings.Contains(strings.Join(plan[membership:min(len(plan), membership+3)], " "), "provider_mailbox_id") {
			t.Errorf("%s does not read the folder's memberships by its primary key:\n%s", name, text)
		}
		if !strings.Contains(text, "node_messages_pkey") {
			t.Errorf("%s does not read the messages by primary key:\n%s", name, text)
		}
	}
}
