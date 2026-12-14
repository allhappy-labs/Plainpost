package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type liveViewMessage struct {
	id         string
	mailbox    string
	uid        uint32
	receivedAt time.Time
	flags      []mail.MessageFlag
	rfcID      string
	inReplyTo  []string
	references []string
}

// seedLiveViewMessage commits one membership of a message with its flags and threading headers, as a provider page.
func seedLiveViewMessage(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, seed liveViewMessage) {
	t.Helper()
	ctx := context.Background()
	checkpoint, err := repository.LoadMailboxCheckpoint(ctx, liveAccount, logical, seed.mailbox)
	if errors.Is(err, mail.ErrNotFound) {
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, seed.mailbox, 1); err != nil {
			t.Fatal(err)
		}
		checkpoint, err = repository.LoadMailboxCheckpoint(ctx, liveAccount, logical, seed.mailbox)
	}
	if err != nil {
		t.Fatal(err)
	}
	rawID := fmt.Sprint(seed.uid)
	delta := testDelta(logical, checkpoint.Provider.Epoch, seed.id, "thread-"+seed.id, rawID, "view "+seed.id, checkpoint.Revision)
	delta.Provider.ID, delta.Memberships[0].Provider.ID = seed.mailbox, seed.mailbox
	delta.ExpectedCursor, delta.Cursor = checkpoint.Cursor, checkpoint.Cursor+"+"+rawID
	delta.BaselineComplete, delta.ObservedUIDValidity = true, 7
	delta.Messages[0].ReceivedAt = seed.receivedAt
	delta.Messages[0].RFCMessageID, delta.Messages[0].InReplyTo, delta.Messages[0].References = seed.rfcID, seed.inReplyTo, seed.references
	delta.Memberships[0].Flags = seed.flags
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, delta); err != nil {
		t.Fatal(err)
	}
}

// Flagged lists a message flagged in any served folder, once; unseen lists one folder's unread mail (INBOX in any
// case); thread matches a Message-ID, In-Reply-To or References entry however it is bracketed or cased. Each walks
// newest received first, continues exactly, and starts below a device's edge at the wire's second.
func TestLiveViewPageFiltersTheAccountsMessages(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	flagged, seen := []mail.MessageFlag{mail.FlagFlagged}, []mail.MessageFlag{mail.FlagSeen}
	for _, seed := range []liveViewMessage{
		{id: "f1", mailbox: "Inbox", uid: 1, receivedAt: mailboxPageAt(12, 0), flags: flagged, rfcID: "<Root-A@Example.Test>"},
		{id: "u1", mailbox: "Inbox", uid: 2, receivedAt: mailboxPageAt(11, 0), references: []string{"<other@x.test>", " <ROOT-a@example.test> "}},
		{id: "f2", mailbox: "Archive", uid: 1, receivedAt: mailboxPageAt(10, 0), flags: []mail.MessageFlag{mail.FlagFlagged, mail.FlagSeen}},
		{id: "f2", mailbox: "Inbox", uid: 3, receivedAt: mailboxPageAt(10, 0), flags: flagged}, // flagged in two folders: once
		{id: "s1", mailbox: "Inbox", uid: 4, receivedAt: mailboxPageAt(9, 0), flags: seen, inReplyTo: []string{"<<root-b@example.test>>"}},
		{id: "d1", mailbox: "Inbox", uid: 5, receivedAt: mailboxPageAt(8, 0), flags: []mail.MessageFlag{mail.FlagDeleted}, rfcID: "root-a@example.test"},
		{id: "u2", mailbox: "Archive", uid: 2, receivedAt: mailboxPageAt(7, 0), inReplyTo: []string{"<root-a@example.test.not>"}},
		{id: "f3", mailbox: "Archive", uid: 3, receivedAt: mailboxPageAt(6, 0), flags: flagged, rfcID: "<f3@example.test>"},
	} {
		seedLiveViewMessage(t, repository, logical, seed)
	}
	read := func(filter ClientProjectionViewFilter, limit int, before, after *ClientProjectionSnapshotBoundary) ClientProjectionSnapshotPage {
		t.Helper()
		page, err := repository.ClientProjectionViewPage(ctx, liveAccount, ClientProjectionViewPageRequest{LogicalMailbox: logical, Filter: filter, Limit: limit, Before: before, After: after})
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	flaggedFilter := ClientProjectionViewFilter{Kind: ClientProjectionViewFlagged}
	whole := read(flaggedFilter, 20, nil, nil)
	if got := liveMailboxPageIDs(t, whole); got != "f1,f2,f3" {
		t.Fatalf("flagged = %s", got)
	}
	if len(whole.Scope) != 2 || whole.Head == 0 {
		t.Fatalf("flagged scope = %+v; want the account's two folders", whole.Scope)
	}
	first := read(flaggedFilter, 2, nil, nil)
	last := first.Messages[1].Message
	if got := liveMailboxPageIDs(t, read(flaggedFilter, 2, nil, &ClientProjectionSnapshotBoundary{ReceivedAt: last.ReceivedAt, MessageID: last.ID})); got != "f3" {
		t.Fatalf("flagged continuation = %s", got)
	}
	if got := liveMailboxPageIDs(t, read(flaggedFilter, 20, &ClientProjectionSnapshotBoundary{ReceivedAt: mailboxPageAt(10, 0), MessageID: "f2"}, nil)); got != "f3" {
		t.Fatalf("flagged below f2 = %s", got)
	}
	for _, path := range []string{"INBOX", "inbox", "Inbox"} {
		if got := liveMailboxPageIDs(t, read(ClientProjectionViewFilter{Kind: ClientProjectionViewUnseen, MailboxPath: path}, 20, nil, nil)); got != "f1,u1,f2" {
			t.Fatalf("unseen %s = %s", path, got)
		}
	}
	if got := liveMailboxPageIDs(t, read(ClientProjectionViewFilter{Kind: ClientProjectionViewUnseen, MailboxPath: "Archive"}, 20, nil, nil)); got != "u2,f3" {
		t.Fatalf("unseen Archive = %s", got)
	}
	if page := read(ClientProjectionViewFilter{Kind: ClientProjectionViewUnseen, MailboxPath: "Nowhere"}, 20, nil, nil); len(page.Messages) != 0 {
		t.Fatalf("unseen in an unknown folder = %s", liveMailboxPageIDs(t, page))
	}
	if got := liveMailboxPageIDs(t, read(ClientProjectionViewFilter{Kind: ClientProjectionViewThread, Roots: []string{"root-a@example.test", "root-b@example.test"}}, 20, nil, nil)); got != "f1,u1,s1,d1" {
		t.Fatalf("thread = %s", got)
	}
	if got := liveMailboxPageIDs(t, read(ClientProjectionViewFilter{Kind: ClientProjectionViewThread, Roots: []string{"root-a@example.test"}}, 1, nil, &ClientProjectionSnapshotBoundary{ReceivedAt: mailboxPageAt(11, 0), MessageID: "u1"})); got != "d1" {
		t.Fatalf("thread continuation = %s", got)
	}
	if _, err := repository.ClientProjectionViewPage(ctx, liveAccount, ClientProjectionViewPageRequest{LogicalMailbox: logicalMailboxID(t, []byte("view-page-not-this-accounts-0000")), Filter: flaggedFilter, Limit: 5}); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("unknown logical mailbox = %v; want not found", err)
	}
	for name, filter := range map[string]ClientProjectionViewFilter{
		"flagged with a path":  {Kind: ClientProjectionViewFlagged, MailboxPath: "INBOX"},
		"unseen without one":   {Kind: ClientProjectionViewUnseen},
		"thread without roots": {Kind: ClientProjectionViewThread},
		"unknown kind":         {Kind: "muted"},
	} {
		if _, err := repository.ClientProjectionViewPage(ctx, liveAccount, ClientProjectionViewPageRequest{LogicalMailbox: logical, Filter: filter, Limit: 5}); !errors.Is(err, mail.ErrConflict) {
			t.Fatalf("%s = %v; want conflict", name, err)
		}
	}
}

// referenceViewRoot is the request codec's NormalizedViewRoot (clientapi, core/nodeclient/wire/mailmode), which the
// postgres package cannot import: the SQL must agree with it on every shape.
func referenceViewRoot(value string) string {
	trim := func(value string) string { return strings.Trim(value, " \t") }
	id := trim(value)
	for len(id) >= 2 && id[0] == '<' && id[len(id)-1] == '>' {
		id = trim(id[1 : len(id)-1])
	}
	out := []byte(id)
	for index, character := range out {
		if character >= 'A' && character <= 'Z' {
			out[index] = character + ('a' - 'A')
		}
	}
	return string(out)
}

func TestLiveViewRootSQLNormalizesAsTheCodec(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	values := []string{
		"<A@B.test>", "a@b.test", "A@B.TEST", " <A@B> ", "\t<x@y>\t", "<<a@b>>", "< <a@b> >", "<a@b", "a@b>", "<>", "< >", " ", "",
		"<<<a>", "<a>>>", "<a> <b>", "<a\tb>", "<a b>", "a<b>", "<É@X.test>", "Ünïcödé@X", "<" + strings.Repeat("<", 300) + "Deep@X" + strings.Repeat(">", 300) + ">",
		"<" + strings.Repeat(" <", 40) + "a" + strings.Repeat("> ", 39) + ">", "<", ">", "<<", ">>", "\t", "<\t>", "x", " x ",
	}
	for _, value := range values {
		var got string
		if err := repository.pool.QueryRow(ctx, "SELECT "+viewRootSQL("$1::text"), value).Scan(&got); err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		if want := referenceViewRoot(value); got != want {
			t.Errorf("viewRootSQL(%q) = %q; want %q", value, got, want)
		}
		// A value's key is its root's, or the cheap test would rule out a match.
		var key string
		if err := repository.pool.QueryRow(ctx, "SELECT "+viewRootKeySQL("$1::text"), value).Scan(&key); err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		if keys := viewRootKeys([]string{referenceViewRoot(value)}); len(keys) != 1 || keys[0] != key {
			t.Errorf("viewRootKeySQL(%q) = %q; the root %q's key is %v", value, key, referenceViewRoot(value), keys)
		}
	}
}

// The membership-driven filters read memberships first (decision 1 of the scroll-past-window design, as the mailbox
// page): flagged the account's memberships, unseen the folder's unread ones by the unread index; then the messages by
// primary key. Neither walks the account's messages by date. (Thread has no index to start from; its cost is measured,
// TestViewPageTiming.)
func TestLiveViewPageReadsMembershipsFirst(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedLiveMailboxPageMessage(t, repository, logical, "a1", "Archive", 1, mailboxPageAt(11, 0))
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO node_threads(account_id,id) SELECT $1, 'bulk-t'||n FROM generate_series(1,5000) AS n`,
		`INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document) SELECT $1, 'bulk-'||n, 'bulk-t'||n, timestamptz '2026-12-14 12:00:00+00'-n*interval '1 hour', to_tsvector('simple','') FROM generate_series(1,5000) AS n`,
		`INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id,flags) SELECT $1, $2, 'INBOX', 1, 'r'||n, 'bulk-'||n, CASE WHEN n%50=0 THEN '["flagged"]'::jsonb ELSE '["seen"]'::jsonb END FROM generate_series(1,5000) AS n`,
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
	paths, epochs := []string{"Archive", "INBOX"}, []uint64{1, 1}
	plans := map[string]struct {
		sql   string
		args  []any
		index string
	}{
		"flagged first":  {clientProjectionViewFlaggedSQL.first, []any{liveAccount.String(), logical.Bytes(), paths, epochs, 51}, "on node_memberships"},
		"flagged before": {clientProjectionViewFlaggedSQL.before, []any{liveAccount.String(), logical.Bytes(), paths, epochs, 51, mailboxPageAt(10, 0), "a1"}, "on node_memberships"},
		"flagged after":  {clientProjectionViewFlaggedSQL.after, []any{liveAccount.String(), logical.Bytes(), paths, epochs, 51, mailboxPageAt(10, 0), "a1"}, "on node_memberships"},
		"unseen first":   {clientProjectionViewUnseenSQL.first, []any{liveAccount.String(), logical.Bytes(), []string{"INBOX"}, []uint64{1}, 51}, "node_memberships_unread"},
		"unseen before":  {clientProjectionViewUnseenSQL.before, []any{liveAccount.String(), logical.Bytes(), []string{"INBOX"}, []uint64{1}, 51, mailboxPageAt(10, 0), "a1"}, "node_memberships_unread"},
	}
	for name, statement := range plans {
		plan := liveExplain(t, repository, statement.sql, statement.args...)
		text := strings.Join(plan, "\n")
		if !strings.Contains(text, statement.index) {
			t.Errorf("%s does not read %s:\n%s", name, statement.index, text)
		}
		if strings.Contains(text, "node_messages_account_received") {
			t.Errorf("%s walks the account's messages by date:\n%s", name, text)
		}
		// The planner guesses half of the memberships unread (it can't estimate ?|), so for unseen it may hash the
		// account's messages instead of probing each; flagged's few matches probe the primary key.
		if strings.HasPrefix(name, "flagged") && !strings.Contains(text, "node_messages_pkey") {
			t.Errorf("%s does not read the messages by primary key:\n%s", name, text)
		}
	}
}

func liveExplain(t *testing.T, repository *Repository, statement string, args ...any) []string {
	t.Helper()
	ctx := context.Background()
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The test schema holds one account, so a sequential scan of it is as good as any index; a Node holds many.
	// Without that choice the planner shows the index path a page takes there, as TestLiveUnreadCountsReadTheUnreadIndex.
	if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan=off; SET LOCAL enable_bitmapscan=off"); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN "+statement, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan
}
