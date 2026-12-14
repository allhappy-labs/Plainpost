//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// seededStore is a writer over testdata/query-fixture-seed.sql (the rows the Swift cross-check loads too).
func seededStore(t *testing.T) *DB {
	t.Helper()
	db := openStore(t, t.TempDir(), store.Writer)
	seed, err := os.ReadFile("testdata/query-fixture-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(context.Background(), func(tx *sql.Tx) error {
		return execAppScript(context.Background(), tx, string(seed))
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return db
}

// fixtureSent is query-fixture-accounts.sql's Sent folders.
var fixtureSent = []store.SentMailbox{
	{AccountID: "acc-a", Path: "Sent"}, {AccountID: "acc-b", Path: "[Gmail]/Sent Mail"}, {AccountID: "acc-n", Path: "Sent"},
}

func ids(list []store.MailboxListMessage) []string {
	out := []string{}
	for _, m := range list {
		out = append(out, m.ID)
	}
	return out
}

func summaryIDs(list []store.MessageSummary) []string {
	out := []string{}
	for _, m := range list {
		out = append(out, m.ID)
	}
	return out
}

func page(t *testing.T, db *DB, q store.MailboxQuery) []string {
	t.Helper()
	list, err := db.MailboxPage(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	return ids(list)
}

func TestMailboxPageInbox(t *testing.T) {
	requireSQLite(t)
	db := seededStore(t)
	inbox := func(accounts store.AccountFilter, limit int, query string) []string {
		return page(t, db, store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: accounts, Limit: limit, Query: query})
	}
	// Newest first, ties by id descending, no date last; a5 (held by a rule), a7 (deleted), a8 (Node bulk job)
	// and a21 (no membership) left out; a3's membership path is "inbox".
	want := []string{"a23", "a22", "a20", "a16", "a11", "a10", "a9", "shared", "a6", "b3", "a3", "n2", "n1", "b1", "a1", "a4"}
	if got := inbox(store.AllAccounts(), 50, ""); !slices.Equal(got, want) {
		t.Errorf("all accounts:\n got %v\nwant %v", got, want)
	}
	if got := inbox(store.AllAccounts(), 0, ""); !slices.Equal(got, want[:1]) {
		t.Errorf("limit 0 reads one row: %v", got)
	}
	// A filter needs the membership to be the message's own account's: a20 has no owner, shared is acc-a's
	// message filed in acc-b.
	if got := inbox(store.OnlyAccounts("acc-a"), 50, ""); !slices.Equal(got,
		[]string{"a23", "a22", "a16", "a11", "a10", "a9", "a6", "a3", "a1", "a4"}) {
		t.Errorf("acc-a: %v", got)
	}
	if got := inbox(store.OnlyAccounts("acc-b"), 50, ""); !slices.Equal(got, []string{"b3", "b1"}) {
		t.Errorf("acc-b: %v", got)
	}
	if got := inbox(store.AccountFilter{}, 50, ""); len(got) != 0 {
		t.Errorf("no accounts: %v", got)
	}
	// The search escapes LIKE's wildcards.
	if got := inbox(store.AllAccounts(), 50, " invoice 42_% "); !slices.Equal(got, []string{"a9"}) {
		t.Errorf("search: %v", got)
	}
	if got := inbox(store.AllAccounts(), 50, "invoice 42%_"); len(got) != 0 {
		t.Errorf("search with swapped wildcards: %v", got)
	}

	count, err := db.MailboxCount(context.Background(), store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts()})
	if err != nil || count != len(want) {
		t.Errorf("count = %d, %v; want %d", count, err, len(want))
	}
}

func TestMailboxPageRowDecoding(t *testing.T) {
	requireSQLite(t)
	db := seededStore(t)
	list, err := db.MailboxPage(context.Background(), store.MailboxQuery{Kind: store.ListMailbox, Path: "INBOX", Accounts: store.AllAccounts(), Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]store.MailboxListMessage{}
	for _, m := range list {
		byID[m.ID] = m
	}
	a1, a3, a9 := byID["a1"], byID["a3"], byID["a9"]
	if a1.SmartPriority != "high" || !a1.SmartRequiresAction || a1.SmartConfidence == nil || *a1.SmartConfidence != 0.75 ||
		!slices.Equal(a1.Labels, []string{"Work"}) || a1.AccountID == nil || *a1.AccountID != "acc-a" || a1.IsSeen {
		t.Errorf("a1 = %+v", a1)
	}
	if a3.SmartCategory != "unknown" || a3.SmartPriority != "normal" || len(a3.Labels) != 0 || a3.Labels == nil {
		t.Errorf("a3 falls back to unknown/normal/[]: %+v", a3)
	}
	if !a9.IsFlagged || !slices.Equal(a9.Labels, []string{"Bills", "Paid"}) {
		t.Errorf("a9 = %+v", a9)
	}
	if byID["a4"].SentAt != nil || byID["a4"].ThreadID != nil {
		t.Errorf("a4 = %+v", byID["a4"])
	}
}

func TestMailboxPageOtherLists(t *testing.T) {
	requireSQLite(t)
	db := seededStore(t)
	for _, c := range []struct {
		name  string
		query store.MailboxQuery
		want  []string
	}{
		{"folder acc-a INBOX (sparse)", store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-a", Path: "inbox", Limit: 50},
			[]string{"a23", "a22", "a16", "a11", "a10", "a9", "a6", "a3", "a1", "a4"}},
		{"folder missing", store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-a", Path: "Nope", Limit: 50}, []string{}},
		{"folder Archive (no rule hold outside the Inbox)", store.MailboxQuery{Kind: store.ListFolder, AccountID: "acc-a", Path: "Archive", Limit: 50},
			[]string{"a19", "a15", "a13", "a14", "a5"}},
		{"flagged", store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts(), Limit: 50}, []string{"a14", "a9", "b1"}},
		{"flagged acc-b", store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.OnlyAccounts("acc-b"), Limit: 50}, []string{"b1"}},
		// a17 is a local copy of a send in flight; acc-n is a Sync Node account.
		{"sent", store.MailboxQuery{Kind: store.ListSent, Accounts: store.AllAccounts(), SentMailboxes: fixtureSent, Limit: 50},
			[]string{"a19", "a18", "a12", "b2", "a2"}},
		{"sent acc-b", store.MailboxQuery{Kind: store.ListSent, Accounts: store.OnlyAccounts("acc-b"), SentMailboxes: fixtureSent, Limit: 50},
			[]string{"b2"}},
		{"sent without folders", store.MailboxQuery{Kind: store.ListSent, Accounts: store.AllAccounts(), Limit: 50}, []string{}},
		// thr_t6 has an Inbox message, thr_t7 is sent mail alone; thr_t5 shows its newest.
		{"done", store.MailboxQuery{Kind: store.ListDone, Limit: 50, Done: []store.DonePaths{{
			AccountID: "acc-a", Archive: "Archive", Excluded: []string{"INBOX", "Junk", "Trash"}, Sent: ptr("Sent"),
		}}}, []string{"a13"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := page(t, db, c.query); !slices.Equal(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
	n, err := db.MailboxCount(context.Background(), store.MailboxQuery{Kind: store.ListSent, Accounts: store.AllAccounts(), SentMailboxes: fixtureSent})
	if err != nil || n != 5 {
		t.Errorf("sent count = %d, %v", n, err)
	}
	if _, err := db.MailboxCount(context.Background(), store.MailboxQuery{Kind: store.ListLabel}); err == nil {
		t.Error("a label count isn't a count the core makes")
	}
	// The Starred count is the rows the newest grouping lists, counted without them (issue 108).
	starred := store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts()}
	counted, err := db.MailboxCount(context.Background(), starred)
	if err != nil {
		t.Fatal(err)
	}
	listed, err := db.MailboxRows(context.Background(),
		RowsQuery{List: starred, Limit: 1000, Grouping: GroupNewest}, "", "starred")
	if err != nil || listed.Next != "" || counted == 0 || counted != len(listed.Rows) {
		t.Errorf("flagged count = %d, rows = %d (next %q), %v", counted, len(listed.Rows), listed.Next, err)
	}
}

func ptr(s string) *string { return &s }

func TestUnreadCounts(t *testing.T) {
	requireSQLite(t)
	db := seededStore(t)
	ctx := context.Background()
	// Conversations: thr_t1, a4, thr_t3 (a6), thr_t6, a23, a20, legacy "lunch plans" (a10 + a11), shared,
	// n1, n2, b1; a3, a9, a22 are read.
	if n, err := db.UnreadConversationCount(ctx, "INBOX", store.AllAccounts(), ""); err != nil || n != 11 {
		t.Errorf("all = %d, %v", n, err)
	}
	if n, err := db.UnreadConversationCount(ctx, "INBOX", store.OnlyAccounts("acc-a"), ""); err != nil || n != 6 {
		t.Errorf("acc-a = %d, %v", n, err)
	}
	if n, err := db.UnreadConversationCount(ctx, "INBOX", store.AccountFilter{}, ""); err != nil || n != 0 {
		t.Errorf("none = %d, %v", n, err)
	}

	counts, err := db.FolderUnreadCounts(ctx, "acc-b")
	if err != nil {
		t.Fatal(err)
	}
	// shared is acc-a's message, so acc-b's INBOX doesn't count it.
	if want := map[string]int{"INBOX": 1, "[Gmail]/All Mail": 1, "[Gmail]/Sent Mail": 0, "Work": 1, "WORK": 1}; !mapsEqual(counts, want) {
		t.Errorf("acc-b = %v, want %v", counts, want)
	}
	// acc-n's INBOX shows the Node's 40, moved by the local change (2 now, 1 then); Archive's count is for
	// another Node binding.
	counts, err = db.FolderUnreadCounts(ctx, "acc-n")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int{"INBOX": 41, "Archive": 1, "Sent": 0}; !mapsEqual(counts, want) {
		t.Errorf("acc-n = %v, want %v", counts, want)
	}
}

func mapsEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func TestThreadDetail(t *testing.T) {
	requireSQLite(t)
	db := seededStore(t)
	ctx := context.Background()
	detail := func(id string, scope store.AccountFilter) []string {
		list, err := db.ThreadDetail(ctx, id, scope)
		if err != nil {
			t.Fatal(err)
		}
		return summaryIDs(list)
	}
	if got := detail("a1", store.AllAccounts()); !slices.Equal(got, []string{"a1", "a2"}) {
		t.Errorf("a1: %v", got)
	}
	if got := detail("a1", store.OnlyAccounts("acc-b")); len(got) != 0 {
		t.Errorf("a1 outside the scope: %v", got)
	}
	// A legacy UID thread gathers the Inbox's same-subject messages, plus the selected Sent copy.
	if got := detail("a12", store.AllAccounts()); !slices.Equal(got, []string{"a10", "a11", "a12"}) {
		t.Errorf("a12: %v", got)
	}
	// No membership: the thread's account owns it.
	if got := detail("a21", store.OnlyAccounts("acc-a")); !slices.Equal(got, []string{"a21"}) {
		t.Errorf("a21: %v", got)
	}
	if got := detail("zzz", store.AllAccounts()); len(got) != 0 {
		t.Errorf("missing: %v", got)
	}

	one, err := db.MessageSummary(ctx, "a1")
	if err != nil || one == nil {
		t.Fatal(one, err)
	}
	if !slices.Equal(one.Bcc, []string{"secret@example.com"}) || !slices.Equal(one.To, []string{"a@example.com", "bob@example.com"}) ||
		one.ListUnsubscribe == nil || !one.ListUnsubscribe.OneClick || one.ListUnsubscribe.HTTPSURL == nil {
		t.Errorf("a1 = %+v", one)
	}
	two, _ := db.MessageSummary(ctx, "a2")
	if two.ListUnsubscribe == nil || two.ListUnsubscribe.HTTPSURL != nil || two.ListUnsubscribe.OneClick ||
		!slices.Equal(two.Cc, []string{"carol@example.com"}) || !slices.Equal(two.References, []string{"<a1@x>"}) {
		t.Errorf("a2 drops the http link and one-click: %+v %+v", two, two.ListUnsubscribe)
	}
	thread, err := db.Thread(ctx, "thr_t1")
	if err != nil || thread == nil || !slices.Equal(thread.ParticipantEmails, []string{"alice@example.com", "a@example.com"}) {
		t.Errorf("thread = %+v, %v", thread, err)
	}
	if missing, err := db.Thread(ctx, "zzz"); missing != nil || err != nil {
		t.Errorf("missing thread = %+v, %v", missing, err)
	}
}

func TestMessageAttachments(t *testing.T) {
	requireSQLite(t)
	db := seededStore(t)
	ctx := context.Background()
	list, err := db.MessageAttachments(ctx, "a1")
	if err != nil || len(list) != 2 {
		t.Fatalf("a1 = %+v, %v", list, err)
	}
	if list[0].ContentID != nil || list[1].ContentID == nil || *list[1].ContentID != "<logo@x>" || list[1].MIMEType != nil {
		t.Errorf("a1 = %+v", list)
	}
	if _, err := db.MessageAttachments(ctx, "a9"); !errors.Is(err, store.ErrInvalidAttachments) {
		t.Errorf("a9 (ordinal gap) = %v", err)
	}
	if list, err := db.MessageAttachments(ctx, "a2"); err != nil || len(list) != 0 {
		t.Errorf("a2 = %+v, %v", list, err)
	}
}

func TestValidAttachment(t *testing.T) {
	good := store.AttachmentMetadata{PartPath: "1.2", Filename: "a.pdf", MIMEType: ptr("application/pdf"), ByteCount: 1,
		SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	if !validAttachment(good) {
		t.Fatal("good attachment rejected")
	}
	for name, change := range map[string]func(*store.AttachmentMetadata){
		"leading zero":       func(a *store.AttachmentMetadata) { a.PartPath = "01" },
		"empty segment":      func(a *store.AttachmentMetadata) { a.PartPath = "1..2" },
		"zero segment":       func(a *store.AttachmentMetadata) { a.PartPath = "0" },
		"dot name":           func(a *store.AttachmentMetadata) { a.Filename = ".." },
		"slash":              func(a *store.AttachmentMetadata) { a.Filename = "a/b" },
		"control":            func(a *store.AttachmentMetadata) { a.Filename = "a\u0007" },
		"padded":             func(a *store.AttachmentMetadata) { a.Filename = " a" },
		"decomposed":         func(a *store.AttachmentMetadata) { a.Filename = "é.txt" },
		"mime not canonical": func(a *store.AttachmentMetadata) { a.MIMEType = ptr("Application/PDF") },
		"mime parameters":    func(a *store.AttachmentMetadata) { a.MIMEType = ptr("text/plain; charset=utf-8") },
		"uppercase digest": func(a *store.AttachmentMetadata) {
			a.SHA256 = "0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef"
		},
		"short digest": func(a *store.AttachmentMetadata) { a.SHA256 = "0123" },
		"too big":      func(a *store.AttachmentMetadata) { a.ByteCount = maxBytesPerAttachment + 1 },
	} {
		a := good
		change(&a)
		if validAttachment(a) {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestMailboxesAndSources(t *testing.T) {
	requireSQLite(t)
	db := seededStore(t)
	ctx := context.Background()
	list, err := db.Mailboxes(ctx, store.OnlyAccounts("acc-b"), 100)
	if err != nil || len(list) != 3 || list[0].ID != "mbx-b-gmail" || list[0].IsSelectable {
		t.Errorf("acc-b mailboxes = %+v, %v", list, err)
	}
	if list, _ := db.Mailboxes(ctx, store.AllAccounts(), 0); len(list) != 0 {
		t.Errorf("limit 0 = %+v", list)
	}
	sources, err := db.MailSources(ctx)
	if err != nil || len(sources) != 2 || sources[0].AccountID != "acc-a" || sources[0].Generation != 3 ||
		sources[1].Kind != "node_backed" || *sources[1].Mode != "node" {
		t.Errorf("sources = %+v, %v", sources, err)
	}
}

func TestChangeLog(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	ctx := context.Background()
	var seqs []int64
	for i, kind := range []string{"messagesChanged", "removed", "draftSaved"} {
		if err := db.Update(ctx, func(tx *sql.Tx) error {
			seq, err := AppendChange(ctx, tx, kind, []string{kind + "-id"}[:i%2+0])
			seqs = append(seqs, seq)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// A rolled-back change leaves no entry.
	_ = db.Update(ctx, func(tx *sql.Tx) error {
		if _, err := AppendChange(ctx, tx, "rolledBack", nil); err != nil {
			return err
		}
		return errors.New("roll back")
	})
	all, err := db.ChangesSince(ctx, 0, 10)
	if err != nil || len(all) != 3 || all[0].Seq != seqs[0] || all[2].Kind != "draftSaved" || all[1].IDs[0] != "removed-id" ||
		len(all[0].IDs) != 0 || all[0].IDs == nil || all[0].Created <= 0 {
		t.Fatalf("changes = %+v, %v", all, err)
	}
	if after, _ := db.ChangesSince(ctx, seqs[0], 1); len(after) != 1 || after[0].Seq != seqs[1] {
		t.Errorf("after the first, limit 1 = %+v", after)
	}
	if n, err := db.TrimChanges(ctx, seqs[2]); err != nil || n != 2 {
		t.Errorf("trim = %d, %v", n, err)
	}
	if rest, _ := db.ChangesSince(ctx, 0, 10); len(rest) != 1 || rest[0].Seq != seqs[2] {
		t.Errorf("after trim = %+v", rest)
	}
	if _, err := AppendChange(ctx, nil, "", nil); err == nil {
		t.Error("a change without a kind")
	}

	reader := openStore(t, dir, store.Reader)
	if got, err := reader.ChangesSince(ctx, 0, 10); err != nil || len(got) != 1 {
		t.Errorf("reader changes = %+v, %v", got, err)
	}
	if _, err := reader.TrimChanges(ctx, 100); !errors.Is(err, ErrReadOnly) {
		t.Errorf("reader trim = %v", err)
	}
}

func TestNormalizedSubject(t *testing.T) {
	for in, want := range map[string]string{
		"  Re: Fwd: Lunch Plans ": "lunch plans",
		"RE [2]: FW:Hello":        "hello",
		"Re: Re : x":              "x",
		"Return policy":           "return policy",
		"Ünïcode":                 "ünïcode",
		"İstanbul":                "i̇stanbul",
		"":                        "",
	} {
		if got := normalizedSubject(in); got != want {
			t.Errorf("normalizedSubject(%q) = %q, want %q", in, got, want)
		}
	}
	if !sqlSubjectMatches("Re: Café", "café") || sqlSubjectMatches(nil, "x") || sqlNormalizedSubject(nil) != nil {
		t.Error("subject matching compares canonically and passes NULL through")
	}
}
