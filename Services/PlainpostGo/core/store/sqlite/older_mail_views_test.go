//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Device views page too (the scroll-past-window design's addendum): Starred, Muted and a list's Unread only wait at
// edges of their own, views of each account's mail.

// viewMessage is a seeded message of account in path, sent at sent.
func viewMessage(id, account, path string, sent float64, flagged, seen bool) store.MailboxListMessage {
	thread := "t-" + id
	return store.MailboxListMessage{ID: id, From: "a@x.test", Subject: "S", Preview: "p", SmartCategory: "personal",
		SmartPriority: "normal", Labels: []string{}, IsSeen: seen, IsFlagged: flagged, MailboxPath: path,
		AccountID: &account, ThreadID: &thread, SentAt: &sent}
}

func viewStore(t *testing.T, messages ...store.MailboxListMessage) *DB {
	t.Helper()
	db, err := Open(context.Background(), t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.SeedMailbox(context.Background(), messages, 1); err != nil {
		t.Fatal(err)
	}
	return db
}

func rowIDs(t *testing.T, db *DB, q RowsQuery) ([]string, *OlderMail) {
	t.Helper()
	page := lastPage(t, db, q)
	ids := make([]string, 0, len(page.Rows))
	for _, row := range page.Rows {
		ids = append(ids, row.Newest.ID)
	}
	return ids, page.Older
}

func TestListFoldersNamesEachListsViews(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := viewStore(t)
	if err := db.SeedOlderMail(ctx, []OlderMailSeed{{AccountID: "acc-a", Cut: 1}, {AccountID: "acc-b", Cut: 1}}); err != nil {
		t.Fatal(err)
	}
	tooMany := make([]string, mailmode.MaxViewFilterRoots+1)
	for index := range tooMany {
		tooMany[index] = fmt.Sprintf("<R%03d@x.test>", index)
	}
	rootsA := mailmode.ViewFilterRoots([]string{"<B@x.test>", "a@x.test", " b@x.test"})
	tc := TriageContext{Now: time.Unix(1_800_000_000, 0), Location: time.UTC}
	cases := []struct {
		name string
		q    RowsQuery
		want []AccountFolder
	}{
		{"starred", RowsQuery{List: store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts()}},
			[]AccountFolder{{AccountID: "acc-a", View: ViewFlagged}, {AccountID: "acc-b", View: ViewFlagged}}},
		{"muted by account", RowsQuery{List: store.MailboxQuery{Kind: store.ListMuted, Accounts: store.AllAccounts(),
			AccountRoots: []store.AccountRoots{{AccountID: "acc-b", Roots: tooMany}, {AccountID: "acc-a", Roots: []string{"<B@x.test>", "a@x.test"}},
				{AccountID: "acc-a", Roots: []string{" b@x.test"}}, {AccountID: "acc-c", Roots: []string{}}}}},
			[]AccountFolder{{AccountID: "acc-a", View: MutedView(rootsA)}}},
		{"muted roots", RowsQuery{List: store.MailboxQuery{Kind: store.ListMuted, Accounts: store.OnlyAccounts("acc-b"),
			Roots: []string{"a@x.test", "<B@x.test>"}}},
			[]AccountFolder{{AccountID: "acc-b", View: MutedView(rootsA)}}},
		{"unread only folder", RowsQuery{List: store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-a", Path: "Archive", UnreadOnly: true}},
			[]AccountFolder{{AccountID: "acc-a", Path: "Archive", View: ViewUnseen}}},
		{"unread only inboxes", RowsQuery{List: store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts(), UnreadOnly: true}},
			[]AccountFolder{{AccountID: "acc-a", Path: "INBOX", View: ViewUnseen}, {AccountID: "acc-b", Path: "INBOX", View: ViewUnseen}}},
		{"unread only split", RowsQuery{Split: &SplitQuery{Triage: tc, Accounts: store.OnlyAccounts("acc-b"), SplitID: "important", UnreadOnly: true}},
			[]AccountFolder{{AccountID: "acc-b", Path: "INBOX", View: ViewUnseen}}},
		{"unread only starred", RowsQuery{List: store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.OnlyAccounts("acc-a"), UnreadOnly: true}},
			[]AccountFolder{{AccountID: "acc-a", View: ViewFlagged}}},
		{"label", RowsQuery{List: store.MailboxQuery{Kind: store.ListLabel, LabelID: "work", Accounts: store.AllAccounts()}}, nil},
		{"contact", RowsQuery{List: store.MailboxQuery{Kind: store.ListContact, Address: "a@x.test", Accounts: store.AllAccounts()}}, nil},
	}
	for _, c := range cases {
		got, err := db.ListFolders(ctx, c.q)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, c.want) {
			t.Fatalf("%s: folders %+v, want %+v", c.name, got, c.want)
		}
	}
	if MutedView(rootsA) == MutedView(rootsA[:1]) || !IsMutedView(MutedView(rootsA)) || len(MutedView(rootsA)) != len("muted:")+16 {
		t.Fatalf("muted views: %s, %s", MutedView(rootsA), MutedView(rootsA[:1]))
	}
}

// A Sync Node account's views wait at the window's floor (an account view) or the folder's edge (unseen), then at
// their own horizon below it; an exhausted view is whole, and a Node that doesn't page views leaves them whole.
func TestOlderMailNodeViewEdges(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := viewStore(t,
		viewMessage("a1", "acc-a", "INBOX", 1000, true, true),
		viewMessage("a2", "acc-a", "INBOX", 900, false, false),
		viewMessage("a3", "acc-a", "INBOX", 800, true, false),
		viewMessage("a4", "acc-a", "INBOX", 700, false, false),
		viewMessage("a5", "acc-a", "INBOX", 600, true, false),
		viewMessage("a6", "acc-a", "Archive", 500, true, true))
	starred := RowsQuery{List: store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts()}, Grouping: GroupNewest}
	inbox := RowsQuery{List: store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-a", Path: "INBOX"}}
	unread := inbox
	unread.List.UnreadOnly = true
	seed := func(folders ...OlderMailFolderSeed) {
		t.Helper()
		if err := db.SeedOlderMail(ctx, []OlderMailSeed{{AccountID: "acc-a", Cut: 750, Folders: folders}}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name string, q RowsQuery, want []string, older bool) {
		t.Helper()
		got, state := rowIDs(t, db, q)
		if !slices.Equal(got, want) || (state != nil) != older {
			t.Fatalf("%s: rows %v, older %+v; want %v, older %t", name, got, state, want, older)
		}
	}
	seed()
	check("starred at the floor", starred, []string{"a1", "a3"}, true)
	check("unread only at the folder's edge", unread, []string{"a1", "a2", "a3"}, true)
	seed(OlderMailFolderSeed{Path: "INBOX", View: ViewFlagged, Cut: f64(550)}, OlderMailFolderSeed{Path: "INBOX", Cut: f64(680)},
		OlderMailFolderSeed{Path: "INBOX", View: ViewUnseen, Cut: f64(650)})
	check("starred at its horizon", starred, []string{"a1", "a3", "a5"}, true)
	check("the folder at its own edge", inbox, []string{"a1", "a2", "a3", "a4"}, true)
	check("unread only at its horizon", unread, []string{"a1", "a2", "a3", "a4"}, true)
	// An unseen horizon above the folder's edge starts again at the edge.
	seed(OlderMailFolderSeed{Path: "INBOX", Cut: f64(650)}, OlderMailFolderSeed{Path: "INBOX", View: ViewUnseen, Cut: f64(720)})
	check("unread only at the folder's lower edge", unread, []string{"a1", "a2", "a3", "a4"}, true)
	// Exhausted views are whole; a whole folder's unseen view too.
	seed(OlderMailFolderSeed{Path: "INBOX", View: ViewFlagged, Exhausted: true}, OlderMailFolderSeed{Path: "INBOX", Exhausted: true})
	check("an exhausted starred view", starred, []string{"a1", "a3", "a5", "a6"}, false)
	check("a whole folder's unread only", unread, []string{"a1", "a2", "a3", "a4", "a5"}, false)
	// A failed view answers failed; failures are recorded on the view, not the folder.
	seed()
	if err := db.RecordOlderMailFailure(ctx, AccountFolder{AccountID: "acc-a", View: ViewFlagged}, 1_800_000_000); err != nil {
		t.Fatal(err)
	}
	if _, older := rowIDs(t, db, starred); older == nil || !older.Failed || older.RetryAfter != 1_800_000_000+OlderMailRetryDelay {
		t.Fatalf("a failed view's older = %+v", older)
	}
	if _, older := rowIDs(t, db, inbox); older == nil || older.Failed {
		t.Fatalf("the folder beside a failed view: older %+v", older)
	}
	// A Node that pages mailboxes but not views: Starred and Muted end at the device's mail; Unread only pages its
	// folder whole.
	if _, err := db.SetNodeFeatures(ctx, seedOlderMailNode, []string{NodeMailboxPagesFeature}); err != nil {
		t.Fatal(err)
	}
	check("starred under an older Node", starred, []string{"a1", "a3", "a5", "a6"}, false)
	check("the folder under an older Node", inbox, []string{"a1", "a2", "a3"}, true)
	check("unread only under an older Node waits at the folder's edge", unread, []string{"a1", "a2", "a3"}, true)
	if edges, err := db.OlderMailEdges(ctx, []AccountFolder{{AccountID: "acc-a", Path: "INBOX", View: ViewUnseen}}); err != nil ||
		len(edges) != 1 || edges[0].View != "" {
		t.Fatalf("unread only's edge under an older Node = %+v, %v; want the folder's own", edges, err)
	}
	// Contact never waits.
	contact := RowsQuery{List: store.MailboxQuery{Kind: store.ListContact, Address: "a@x.test", Accounts: store.AllAccounts()}}
	if folders, err := db.ListFolders(ctx, contact); err != nil || folders != nil {
		t.Fatalf("contact folders = %v, %v", folders, err)
	}
}

// A Direct account's view has an edge in each windowed mailbox it covers, cut at the oldest held message above the
// view's floor (the lower of the mailbox's and its own). The folder's own cut reads only messages above the folder's
// floor: a view's page leaves messages below it.
func TestOlderMailDirectViewEdges(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	// UIDs follow the seeding order per mailbox: d0 1, d1 2, d2 3, d3 4; e0 1, e1 2.
	db := viewStore(t,
		viewMessage("d0", "acc-d", "INBOX", 100, true, true),
		viewMessage("d1", "acc-d", "INBOX", 300, true, false),
		viewMessage("d2", "acc-d", "INBOX", 500, false, true),
		viewMessage("d3", "acc-d", "INBOX", 700, true, true),
		viewMessage("e0", "acc-d", "Archive", 200, true, true),
		viewMessage("e1", "acc-d", "Archive", 400, true, true))
	if err := db.SeedOlderMail(ctx, []OlderMailSeed{{AccountID: "acc-d", Direct: true, Folders: []OlderMailFolderSeed{{Path: "INBOX"}, {Path: "Archive"}}}}); err != nil {
		t.Fatal(err)
	}
	edges := func(q RowsQuery) []OlderMailEdge {
		t.Helper()
		found, err := db.ListOlderMailEdges(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	starred := RowsQuery{List: store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts()}}
	want := []OlderMailEdge{{AccountFolder: AccountFolder{AccountID: "acc-d", Path: "Archive", View: ViewFlagged}, Cut: 400},
		{AccountFolder: AccountFolder{AccountID: "acc-d", Path: "INBOX", View: ViewFlagged}, Cut: 300}}
	if got := edges(starred); !slices.Equal(got, want) {
		t.Fatalf("starred edges %+v, want %+v", got, want)
	}
	// The folder's floor moves to UID 2 (as a folder page leaves it); the view's own floor stays at 1 (a view page read
	// below 2): the folder cuts above 2, the view above 1. A Starred list leaving Archive out has only Inbox's edge.
	if err := db.ExecForTest(ctx, `UPDATE core_sync_cursors SET floor = 2 WHERE account_id = 'acc-d' AND mailbox_path = 'INBOX'`); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(ctx, func(tx *sql.Tx) error {
		return updateDirectPaging(ctx, tx, "acc-d", "INBOX", 1, func(state directFolderPaging) directFolderPaging {
			state.Views = map[string]directViewPaging{ViewFlagged: {Floor: 1}}
			return state
		})
	}); err != nil {
		t.Fatal(err)
	}
	inbox := RowsQuery{List: store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-d", Path: "INBOX"}}
	if got := edges(inbox); len(got) != 1 || got[0].Cut != 500 {
		t.Fatalf("the folder's edge above its floor: %+v, want cut 500", got)
	}
	starred.List.ExcludedPaths = []store.AccountPaths{{AccountID: "acc-d", Paths: []string{"archive"}}}
	if got := edges(starred); len(got) != 1 || got[0].Path != "INBOX" || got[0].Cut != 300 {
		t.Fatalf("starred without Archive: %+v, want Inbox's edge at 300", got)
	}
	unread := RowsQuery{List: store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-d", Path: "INBOX", UnreadOnly: true}}
	if got := edges(unread); len(got) != 1 || got[0].View != ViewUnseen || got[0].Cut != 500 {
		t.Fatalf("unread only: %+v, want the unseen view at the folder's 500", got)
	}
	// A view's failure and its exhaustion are its own.
	if err := db.RecordOlderMailFailure(ctx, AccountFolder{AccountID: "acc-d", Path: "INBOX", View: ViewFlagged}, 1_800_000_000); err != nil {
		t.Fatal(err)
	}
	if got := edges(starred); len(got) != 1 || got[0].FailedAt == nil || *got[0].FailedAt != 1_800_000_000 {
		t.Fatalf("a failed view: %+v", got)
	}
	if got := edges(inbox); got[0].FailedAt != nil {
		t.Fatalf("the folder beside a failed view: %+v", got)
	}
	if err := db.Update(ctx, func(tx *sql.Tx) error {
		return commitOlderPage(ctx, tx, store.SyncPageCommit{AccountID: "acc-d", MailboxPath: "INBOX", UIDValidity: 1,
			Older: &store.OlderPage{WindowFloor: 2, View: ViewFlagged}}, 0)
	}); err != nil {
		t.Fatal(err)
	}
	starred.List.ExcludedPaths = nil
	if got := edges(starred); len(got) != 1 || got[0].Path != "Archive" {
		t.Fatalf("an exhausted Inbox view: %+v, want only Archive's edge", got)
	}
	if got := edges(inbox); len(got) != 1 || got[0].Cut != 500 {
		t.Fatalf("the folder beside an exhausted view: %+v", got)
	}
}
