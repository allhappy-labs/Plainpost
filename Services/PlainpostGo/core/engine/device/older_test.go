package device

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Older mail on a Direct account (scroll past the window, decision 3): PageOlder reads one page below a windowed
// mailbox's floor, and later passes keep it as the mailbox's own.

// datedInbox is count Inbox messages o0…, an hour apart, o0 the oldest (UID 1).
func datedInbox(count int) []providertest.Message {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var messages []providertest.Message
	for i := range count {
		at := start.Add(time.Duration(i) * time.Hour)
		raw := fmt.Sprintf("Message-ID: <o%d@example.test>\r\nFrom: old@example.test\r\nTo: %s\r\nSubject: Old %d\r\n"+
			"Date: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nbody %d\r\n",
			i, testEmail, i, at.Format(time.RFC1123Z), i)
		messages = append(messages, providertest.Message{Raw: []byte(raw), InternalDate: at})
	}
	return messages
}

func olderMessageID(i int) string {
	return identity.CanonicalMessageID(testAccount, fmt.Sprintf("<o%d@example.test>", i))
}

func (f *fixture) inboxEdge() (sqlite.OlderMailEdge, bool) {
	f.t.Helper()
	edges, err := f.store.OlderMailEdges(context.Background(), []sqlite.AccountFolder{{AccountID: testAccount, Path: "INBOX"}})
	if err != nil {
		f.t.Fatal(err)
	}
	return sqlite.BlockingEdge(edges)
}

func (f *fixture) pageOlder() OlderPageResult {
	f.t.Helper()
	result, err := f.engine.PageOlder(context.Background(), testAccount, "INBOX")
	if err != nil {
		f.t.Fatalf("PageOlder: %v", err)
	}
	return result
}

func (f *fixture) inboxCopies() int64 {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id
        WHERE mm.mailbox_path = 'INBOX' AND m.is_deleted = 0`)
}

func TestPageOlderReadsBelowTheFloorAndPassesKeepIt(t *testing.T) {
	f := newFixture(t, defaultMailboxes(datedInbox(180), nil))
	f.sync(Request{})
	if n := f.inboxCopies(); n != 100 {
		t.Fatalf("the first sync kept %d, want the newest 100", n)
	}
	edge, open := f.inboxEdge()
	if !open || edge.Cut != unixSeconds(time.Date(2026, 1, 1, 80, 0, 0, 0, time.UTC)) || edge.FailedAt != nil {
		t.Fatalf("the window's edge = %+v (open %t), want o80's date", edge, open)
	}
	changesBefore := f.count(`SELECT count(*) FROM core_changes WHERE kind = 'newMail'`)

	page := f.pageOlder()
	if page.Loaded != 50 || page.Exhausted {
		t.Fatalf("first older page = %+v, want 50 and more to come", page)
	}
	cursor, _, _ := f.store.SyncCursor(context.Background(), testAccount, "INBOX")
	if n := f.inboxCopies(); n != 150 || cursor.Floor != 30 || cursor.HistoryComplete {
		t.Fatalf("after a page: %d copies, cursor %+v; want 150 and floor 30", n, cursor)
	}
	if edge, open := f.inboxEdge(); !open || edge.Cut != unixSeconds(time.Date(2026, 1, 1, 30, 0, 0, 0, time.UTC)) {
		t.Fatalf("the edge after a page = %+v (open %t), want o30's date", edge, open)
	}
	if n := f.count(`SELECT count(*) FROM core_changes WHERE kind = 'newMail'`); n != changesBefore || len(f.events.newMail) != 0 {
		t.Fatalf("paged mail raised new mail: %d changes, events %v", n, f.events.newMail)
	}

	// A refresh keeps the paged mail and its floor; another client's flag on a paged message and its expunge of
	// another reach the device as they would in the window.
	account, _ := f.accounts.Account(testAccount)
	session, err := openSession(context.Background(), account, testPassword, false)
	if err != nil {
		t.Fatal(err)
	}
	ref := provider.MailboxRef{Logical: logicalMailbox(testAccount), Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1},
		ExpectedUIDValidity: f.server.UIDValidity("INBOX")}
	if _, err := session.Apply(context.Background(), provider.Operation{ID: "flag", Kind: provider.OperationSetFlags,
		SetFlags: &provider.SetFlagsOperation{Ref: provider.ProviderMessageRef{Mailbox: ref, RawID: "41"},
			Add: []provider.MessageFlag{provider.FlagFlagged}}}); err != nil {
		t.Fatalf("flag: %v", err)
	}
	_ = session.Close()
	if !f.server.Remove("INBOX", 51) {
		t.Fatal("remove UID 51")
	}
	f.sync(Request{})
	cursor, _, _ = f.store.SyncCursor(context.Background(), testAccount, "INBOX")
	if n := f.inboxCopies(); n != 149 || cursor.Floor != 30 {
		t.Fatalf("after a refresh: %d copies, floor %d; want 149 (one expunged) and floor 30", n, cursor.Floor)
	}
	if got := f.rows(`SELECT is_flagged FROM messages WHERE id = ?`, olderMessageID(40))[0]["is_flagged"]; got != int64(1) {
		t.Fatalf("the paged message's flag = %v", got)
	}
	if got := f.rows(`SELECT is_deleted FROM messages WHERE id = ?`, olderMessageID(50))[0]["is_deleted"]; got != int64(1) {
		t.Fatalf("the expunged paged message is_deleted = %v", got)
	}
	// New mail is still new mail, and only it.
	f.server.Deliver("INBOX", rawMessage("<fresh@example.test>", "new@example.test", "Fresh", "x"))
	f.sync(Request{Trigger: TriggerChange})
	if len(f.events.newMail) != 1 || len(f.events.newMail[0]) != 1 {
		t.Fatalf("new mail after paging = %v, want the one new message", f.events.newMail)
	}

	// The last page reads the 30 left and completes the mailbox: no edge, nothing more to read.
	page = f.pageOlder()
	cursor, _, _ = f.store.SyncCursor(context.Background(), testAccount, "INBOX")
	if page.Loaded != 30 || !page.Exhausted || cursor.Floor != 0 || !cursor.HistoryComplete {
		t.Fatalf("last older page = %+v, cursor %+v; want 30, the history complete", page, cursor)
	}
	if _, open := f.inboxEdge(); open {
		t.Fatal("a whole mailbox still has an edge")
	}
	if page := f.pageOlder(); page.Loaded != 0 || !page.Exhausted {
		t.Fatalf("a step on a whole mailbox = %+v", page)
	}
	f.sync(Request{})
	if n := f.inboxCopies(); n != 180 {
		t.Fatalf("after the history: %d copies, want 180 (179 old and the new one)", n)
	}
}

// Paged mail is old mail the user went to: the AI classification leaves it out, as it does a Node account's.
func TestPagedDirectMailIsNotClassified(t *testing.T) {
	f := newFixture(t, defaultMailboxes(datedInbox(130), nil))
	f.sync(Request{})
	before, err := f.store.SmartInboxInputs(context.Background(), nil, nil, nil, nil, 0)
	if err != nil || len(before) != 100 {
		t.Fatalf("inputs before paging = %d, %v", len(before), err)
	}
	if page := f.pageOlder(); page.Loaded != 30 || !page.Exhausted {
		t.Fatalf("older page = %+v", page)
	}
	after, err := f.store.SmartInboxInputs(context.Background(), nil, nil, nil, nil, 0)
	if err != nil || len(after) != 100 {
		t.Fatalf("inputs after paging = %d, %v; want the window's 100", len(after), err)
	}
	for _, input := range after {
		if input.Message.ID == olderMessageID(0) {
			t.Fatal("a paged message is classified")
		}
	}
	// Downloading the whole history makes it the account's mail like any other.
	if err := f.store.ExecForTest(context.Background(), `INSERT INTO sync_preferences (account_id, download_complete_history) VALUES (?, 1)`, testAccount); err != nil {
		t.Fatal(err)
	}
	if all, err := f.store.SmartInboxInputs(context.Background(), nil, nil, nil, nil, 0); err != nil || len(all) != 130 {
		t.Fatalf("inputs with the whole history = %d, %v", len(all), err)
	}
}

// A step that can't reach the server is recorded on the folder (its lists answer failed); a page read clears it. A
// mailbox the account downloads whole has no edge.
func TestPageOlderRecordsAFailure(t *testing.T) {
	f := newFixture(t, defaultMailboxes(datedInbox(200), nil))
	f.sync(Request{})
	f.server.SetDown(true)
	if _, err := f.engine.PageOlder(context.Background(), testAccount, "INBOX"); err == nil {
		t.Fatal("a step against a server that is down succeeded")
	}
	if edge, open := f.inboxEdge(); !open || edge.FailedAt == nil {
		t.Fatalf("edge after a failure = %+v (open %t), want failedAt", edge, open)
	}
	f.server.SetDown(false)
	if page := f.pageOlder(); page.Loaded != 50 || page.Exhausted {
		t.Fatalf("older page = %+v", page)
	}
	if edge, open := f.inboxEdge(); !open || edge.FailedAt != nil {
		t.Fatalf("edge after a page = %+v (open %t), want no failure", edge, open)
	}

	g := newFixture(t, defaultMailboxes(datedInbox(120), nil))
	g.sync(Request{})
	if err := g.store.ExecForTest(context.Background(), `INSERT INTO mailbox_sync_preferences (account_id, mailbox_path, mode) VALUES (?, 'INBOX', 'complete')`, testAccount); err != nil {
		t.Fatal(err)
	}
	if _, open := g.inboxEdge(); open {
		t.Fatal("a mailbox the device downloads whole has an edge")
	}
	if page := g.pageOlder(); page.Loaded != 0 || !page.Exhausted {
		t.Fatalf("a step on a mailbox downloaded whole = %+v", page)
	}
}

func (f *fixture) viewEdges(view string) []sqlite.OlderMailEdge {
	f.t.Helper()
	edges, err := f.store.OlderMailEdges(context.Background(), []sqlite.AccountFolder{{AccountID: testAccount, View: view}})
	if err != nil {
		f.t.Fatal(err)
	}
	return edges
}

// A view pages a windowed mailbox below its own floor (device views page too): the view's search, the page size's
// highest matches, committed as older mail; the mailbox's cursor and its folder's edge stay, the view's floor moves
// until the view is whole there.
func TestPageOlderViewReadsAViewBelowItsFloor(t *testing.T) {
	messages := datedInbox(180)
	for _, i := range []int{5, 25, 45, 65, 85} {
		messages[i].Flags = []string{`\Flagged`}
	}
	f := newFixture(t, defaultMailboxes(messages, nil))
	f.sync(Request{})
	before, err := f.store.SmartInboxInputs(context.Background(), nil, nil, nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	folderCut := unixSeconds(time.Date(2026, 1, 1, 80, 0, 0, 0, time.UTC))
	if edges := f.viewEdges(sqlite.ViewFlagged); len(edges) != 1 || edges[0].Path != "INBOX" || edges[0].Cut != folderCut {
		t.Fatalf("the starred view's edges = %+v, want Inbox's at the window", edges)
	}
	f.engine.cfg.PageSize = 2
	page, err := f.engine.PageOlderView(context.Background(), testAccount, "INBOX", sqlite.ViewFlagged, provider.OlderSearch{Flagged: true})
	if err != nil || page.Loaded != 2 || page.Exhausted {
		t.Fatalf("first view page = %+v, %v; want o45 and o65", page, err)
	}
	cursor, _, _ := f.store.SyncCursor(context.Background(), testAccount, "INBOX")
	if cursor.Floor != 80 || cursor.HistoryComplete {
		t.Fatalf("the mailbox's cursor after a view page = %+v, want floor 80", cursor)
	}
	if edge, open := f.inboxEdge(); !open || edge.Cut != folderCut {
		t.Fatalf("the folder's edge after a view page = %+v, want o80's date", edge)
	}
	if edges := f.viewEdges(sqlite.ViewFlagged); len(edges) != 1 || edges[0].Cut != unixSeconds(time.Date(2026, 1, 1, 45, 0, 0, 0, time.UTC)) {
		t.Fatalf("the starred view's edge = %+v, want o45's date", edges)
	}
	page, err = f.engine.PageOlderView(context.Background(), testAccount, "INBOX", sqlite.ViewFlagged, provider.OlderSearch{Flagged: true})
	if err != nil || page.Loaded != 2 || !page.Exhausted {
		t.Fatalf("last view page = %+v, %v; want o5 and o25 and the view whole", page, err)
	}
	if edges := f.viewEdges(sqlite.ViewFlagged); len(edges) != 0 {
		t.Fatalf("a whole view's edges = %+v", edges)
	}
	if len(f.events.newMail) != 0 {
		t.Fatalf("view pages raised new mail: %v", f.events.newMail)
	}
	if after, err := f.store.SmartInboxInputs(context.Background(), nil, nil, nil, nil, 0); err != nil || len(after) != len(before) {
		t.Fatalf("inputs after view pages = %d, %v; want the window's %d", len(after), err, len(before))
	}

	// A muted view searches its roots' headers; the folder's own page then holds what the views brought.
	page, err = f.engine.PageOlderView(context.Background(), testAccount, "INBOX", "muted:0000000000000000",
		provider.OlderSearch{HeaderRoots: []string{"o10@example.test", "o25@example.test"}})
	if err != nil || page.Loaded != 1 || !page.Exhausted {
		t.Fatalf("muted page = %+v, %v; want o10 (o25 held)", page, err)
	}
	f.engine.cfg.PageSize = 50
	if page := f.pageOlder(); page.Loaded != 48 || page.Exhausted {
		t.Fatalf("the folder's page after the views = %+v, want 48 (o45 and o65 held)", page)
	}
	if edge, open := f.inboxEdge(); !open || edge.Cut != unixSeconds(time.Date(2026, 1, 1, 30, 0, 0, 0, time.UTC)) {
		t.Fatalf("the folder's edge after its page = %+v, want o30's date", edge)
	}

	// A failed view step is the view's.
	f.server.SetDown(true)
	if _, err := f.engine.PageOlderView(context.Background(), testAccount, "INBOX", sqlite.ViewUnseen, provider.OlderSearch{Unseen: true}); err == nil {
		t.Fatal("a view step against a server that is down succeeded")
	}
	f.server.SetDown(false)
	edges, err := f.store.OlderMailEdges(context.Background(), []sqlite.AccountFolder{{AccountID: testAccount, Path: "INBOX", View: sqlite.ViewUnseen}})
	if err != nil || len(edges) != 1 || edges[0].FailedAt == nil {
		t.Fatalf("the unseen view after a failure = %+v, %v", edges, err)
	}
	if edge, _ := f.inboxEdge(); edge.FailedAt != nil {
		t.Fatalf("the folder beside a failed view = %+v", edge)
	}
}

// A view page's messages sit below the mailbox's floor. On a QRESYNC server the steady passes learn of expunges from
// VANISHED, not from a comparison: one of those messages expunged on the server leaves the device with the next pass,
// an IDLE wake's or a refresh's, not with the next full check hours later; a flag changed on one reaches it too.
func TestAViewPagedMessageBelowTheFloorFollowsTheServer(t *testing.T) {
	for _, qresync := range []bool{true, false} {
		t.Run(fmt.Sprintf("qresync=%t", qresync), func(t *testing.T) { testViewPagedBelowTheFloor(t, qresync) })
	}
}

// Without QRESYNC an expunge shows as EXISTS short of the cursor's count, and the pass compares the membership.
func testViewPagedBelowTheFloor(t *testing.T, qresync bool) {
	messages := datedInbox(180)
	for _, i := range []int{5, 25, 45, 65, 85} {
		messages[i].Flags = []string{`\Flagged`}
	}
	f := newFixtureWith(t, providertest.Options{Mailboxes: defaultMailboxes(messages, nil), Condstore: true, QResync: qresync}, nil)
	f.sync(Request{})
	f.sync(Request{})
	f.engine.cfg.PageSize = 2
	if page, err := f.engine.PageOlderView(context.Background(), testAccount, "INBOX", sqlite.ViewFlagged, provider.OlderSearch{Flagged: true}); err != nil || page.Loaded != 2 {
		t.Fatalf("view page = %+v, %v; want o45 and o65", page, err)
	}
	f.engine.cfg.PageSize = DefaultPageSize
	deleted := func(i int) any {
		return f.rows(`SELECT is_deleted FROM messages WHERE id = ?`, olderMessageID(i))[0]["is_deleted"]
	}
	if deleted(45) != int64(0) || deleted(65) != int64(0) {
		t.Fatal("the view page's messages are not on the device")
	}

	// An IDLE wake (incremental) reads the expunge of o65 (UID 66): from VANISHED, or from the counts and a comparison.
	if !f.server.Remove("INBOX", 66) {
		t.Fatal("remove UID 66")
	}
	f.sync(Request{Trigger: TriggerChange})
	if got := deleted(65); got != int64(1) {
		t.Fatalf("after an IDLE wake, the expunged view-paged o65 is_deleted = %v, want 1", got)
	}

	// A refresh (reconcile) reads o45's (UID 46) expunge, and another client unflagging o5 after a view page
	// brought it.
	f.engine.cfg.PageSize = 2
	if page, err := f.engine.PageOlderView(context.Background(), testAccount, "INBOX", sqlite.ViewFlagged, provider.OlderSearch{Flagged: true}); err != nil || page.Loaded != 2 {
		t.Fatalf("second view page = %+v, %v; want o5 and o25", page, err)
	}
	f.engine.cfg.PageSize = DefaultPageSize
	account, _ := f.accounts.Account(testAccount)
	session, err := openSession(context.Background(), account, testPassword, false)
	if err != nil {
		t.Fatal(err)
	}
	ref := provider.MailboxRef{Logical: logicalMailbox(testAccount), Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1},
		ExpectedUIDValidity: f.server.UIDValidity("INBOX")}
	if _, err := session.Apply(context.Background(), provider.Operation{ID: "unflag", Kind: provider.OperationSetFlags,
		SetFlags: &provider.SetFlagsOperation{Ref: provider.ProviderMessageRef{Mailbox: ref, RawID: "6"},
			Remove: []provider.MessageFlag{provider.FlagFlagged}}}); err != nil {
		t.Fatalf("unflag: %v", err)
	}
	_ = session.Close()
	if !f.server.Remove("INBOX", 46) {
		t.Fatal("remove UID 46")
	}
	f.sync(Request{})
	if got := deleted(45); got != int64(1) {
		t.Fatalf("after a refresh, the expunged view-paged o45 is_deleted = %v, want 1", got)
	}
	if got := f.rows(`SELECT is_flagged FROM messages WHERE id = ?`, olderMessageID(5))[0]["is_flagged"]; got != int64(0) {
		t.Fatalf("o5 unflagged on the server is_flagged = %v, want 0", got)
	}
}
