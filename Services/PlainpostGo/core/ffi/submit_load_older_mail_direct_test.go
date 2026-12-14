package ffi

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// LoadOlderMail on a Direct account end to end through the bridge (scroll past the window, decision 3): the writer's
// device sync keeps the Inbox's newest 100, MailboxRows answers older and LoadOlderMail reads a page at a time below
// the floor through the engine, until the folder is whole. The call is the one a Sync Node account's list makes.
func TestLoadOlderMailPagesADirectAccountsFolder(t *testing.T) {
	server, err := providertest.Serve(providertest.Options{User: "me@example.com", Password: "pw",
		Mailboxes: providertest.SpikeMailboxes(170), Condstore: true},
		providertest.ServeConfig{IMAPAddress: "127.0.0.1:0", SMTPAddress: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	w := newAccountWorld(t, nil)
	w.vault.mu.Lock()
	w.vault.secrets["acc_me/imapPassword"], w.vault.secrets["acc_me/smtpPassword"] = "pw", "pw"
	w.vault.mu.Unlock()
	imap, smtp := server.Endpoints()
	w.ok(w.call(fmt.Sprintf(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",`+
		`"servers":{"imap":{"host":%q,"port":%d,"security":"ssl"},"smtp":{"host":%q,"port":%d,"security":"startTLS"}},`+
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":"acc_me","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_me","kind":"smtpPassword"}}}`,
		imap.Host, imap.Port, smtp.Host, smtp.Port)))
	w.ok(w.submitWithin(`{"kind":"SyncNow","accountID":"acc_me"}`, 60e9))

	query := `{"list":"mailbox","path":"INBOX","accounts":{"all":false,"ids":["acc_me"]},"limit":1000}`
	rows := func() *api.MailboxRowsResult {
		t.Helper()
		return w.ok(w.call(`{"kind":"MailboxRows","query":` + query + `,"grouping":"message"}`)).MailboxRowsResult
	}
	load := func(force bool) *api.LoadOlderMailResult {
		t.Helper()
		return w.ok(w.submitWithin(fmt.Sprintf(`{"kind":"LoadOlderMail","query":%s,"force":%t}`, query, force), 60e9)).LoadOlderMailResult
	}
	if got := rows(); len(got.Rows) != 100 || olderState(got.Older) != "available" {
		t.Fatalf("the window's Inbox: %d rows, older %s; want 100 and available", len(got.Rows), olderState(got.Older))
	}
	first := load(false)
	if first.Loaded != 50 || olderState(first.Older) != "available" {
		t.Fatalf("first LoadOlderMail = %d, older %s; want 50 and available", first.Loaded, olderState(first.Older))
	}
	if got := rows(); len(got.Rows) != 150 {
		t.Fatalf("after a page: %d rows, want 150", len(got.Rows))
	}
	// A step that can't reach the server: the list answers failed with its retry time, and a scroll's call within it
	// answers so at once without trying; a tap tries again.
	server.SetDown(true)
	failed := load(false)
	if failed.Loaded != 0 || failed.Older == nil || failed.Older.State != api.OlderMailStateFailed || failed.Older.RetryAfter == nil {
		t.Fatalf("LoadOlderMail against a server that is down = %+v", failed)
	}
	server.SetDown(false)
	if got := rows(); got.Older == nil || got.Older.State != api.OlderMailStateFailed {
		t.Fatalf("the list after a failed step: older %s", olderState(got.Older))
	}
	if scroll := load(false); scroll.Loaded != 0 || scroll.Older == nil || scroll.Older.State != api.OlderMailStateFailed {
		t.Fatalf("a scroll's LoadOlderMail within the retry delay = %+v", scroll)
	}
	last := load(true)
	if last.Loaded != 20 || last.Older != nil {
		t.Fatalf("last LoadOlderMail = %d, older %s; want 20 and whole", last.Loaded, olderState(last.Older))
	}
	if got := rows(); len(got.Rows) != 170 || got.Older != nil {
		t.Fatalf("the whole Inbox: %d rows, older %s", len(got.Rows), olderState(got.Older))
	}
	if again := load(false); again.Loaded != 0 || again.Older != nil {
		t.Fatalf("LoadOlderMail on a whole list = %+v", again)
	}
}

// Device views page too on a Direct account: Starred pages each windowed mailbox with UID SEARCH FLAGGED below the
// view's floor, a mailbox with nothing to find costing a step of the same call (up to 8 while no row appears); Muted
// searches its roots' headers, Unread only UNSEEN in its folder.
func TestLoadOlderMailPagesADirectAccountsViews(t *testing.T) {
	mailboxes := providertest.SpikeMailboxes(170) // INBOX: spike-0 (UID 1, the oldest) … spike-169; two in three unread
	for index := range mailboxes {
		switch mailboxes[index].Name {
		case "INBOX":
			for _, i := range []int{3, 40} {
				mailboxes[index].Messages[i].Flags = append(mailboxes[index].Messages[i].Flags, `\Flagged`)
			}
		case "Archive":
			// Newer than the Inbox's window: Starred waits at Archive's edge first, and Archive has nothing starred.
			for i := range 120 {
				at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Hour)
				raw := fmt.Sprintf("Message-ID: <arch-%d@example.test>\r\nFrom: a@example.test\r\nTo: me@example.com\r\nSubject: Archived %d\r\n"+
					"Date: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nbody\r\n", i, i, at.Format(time.RFC1123Z))
				mailboxes[index].Messages = append(mailboxes[index].Messages, providertest.Message{Raw: []byte(raw), Flags: []string{`\Seen`}, InternalDate: at})
			}
		}
	}
	server, err := providertest.Serve(providertest.Options{User: "me@example.com", Password: "pw", Mailboxes: mailboxes, Condstore: true},
		providertest.ServeConfig{IMAPAddress: "127.0.0.1:0", SMTPAddress: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	w := newAccountWorld(t, nil)
	w.vault.mu.Lock()
	w.vault.secrets["acc_me/imapPassword"], w.vault.secrets["acc_me/smtpPassword"] = "pw", "pw"
	w.vault.mu.Unlock()
	imap, smtp := server.Endpoints()
	w.ok(w.call(fmt.Sprintf(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",`+
		`"servers":{"imap":{"host":%q,"port":%d,"security":"ssl"},"smtp":{"host":%q,"port":%d,"security":"startTLS"}},`+
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":"acc_me","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_me","kind":"smtpPassword"}}}`,
		imap.Host, imap.Port, smtp.Host, smtp.Port)))
	w.ok(w.submitWithin(`{"kind":"SyncNow","accountID":"acc_me"}`, 60e9))
	db := lookup(w.handle).sync.store
	clientWaitUntil(t, "the Archive's window", func() bool {
		folder, err := db.DirectOlderMailFolder(context.Background(), "acc_me", "Archive")
		return err == nil && folder != nil
	})

	accounts := `"accounts":{"all":false,"ids":["acc_me"]}`
	rows := func(query string) *api.MailboxRowsResult {
		t.Helper()
		return w.ok(w.call(`{"kind":"MailboxRows","query":` + query + `,"grouping":"message"}`)).MailboxRowsResult
	}
	load := func(query string) *api.LoadOlderMailResult {
		t.Helper()
		return w.ok(w.submitWithin(`{"kind":"LoadOlderMail","query":`+query+`}`, 60e9)).LoadOlderMailResult
	}
	starred := `{"list":"flagged",` + accounts + `,"limit":1000}`
	if got := rows(starred); len(got.Rows) != 0 || olderState(got.Older) != "available" {
		t.Fatalf("the window's starred: %d rows, older %s", len(got.Rows), olderState(got.Older))
	}
	// Archive's view first (nothing starred there), then the Inbox's in the same call.
	if got := load(starred); got.Loaded != 2 || got.Older != nil {
		t.Fatalf("a starred call = loaded %d, older %s; want 2 and whole", got.Loaded, olderState(got.Older))
	}
	if view, err := db.DirectOlderMailView(context.Background(), "acc_me", "Archive", "flagged"); err != nil || view != nil {
		t.Fatalf("Archive's starred view after the call = %+v, %v; want whole", view, err)
	}
	if got := rows(starred); len(got.Rows) != 2 || got.Older != nil {
		t.Fatalf("a whole starred: %d rows, older %s", len(got.Rows), olderState(got.Older))
	}
	inbox := `{"list":"folder","accountID":"acc_me","path":"INBOX",` + accounts + `,"limit":1000}`
	if got := rows(inbox); len(got.Rows) != 100 || olderState(got.Older) != "available" {
		t.Fatalf("the Inbox beside its starred view: %d rows, older %s", len(got.Rows), olderState(got.Older))
	}

	muted := `{"list":"muted",` + accounts + `,"limit":1000,"accountRoots":[{"accountID":"acc_me","roots":["spike-13@fixture.plainpost.test"]}]}`
	if got := load(muted); got.Loaded != 2 {
		t.Fatalf("a muted call = loaded %d, older %+v; want spike-13 and its reply spike-14", got.Loaded, got.Older)
	}

	// 46 of spike-0 … spike-69 are unread; spike-40 and spike-13 came in already, spike-14 too: 43 more.
	unread := `{"list":"folder","accountID":"acc_me","path":"INBOX",` + accounts + `,"limit":1000,"unreadOnly":true}`
	if got := load(unread); got.Loaded != 43 || got.Older != nil {
		t.Fatalf("an unread-only call = loaded %d, older %s; want 43 and whole", got.Loaded, olderState(got.Older))
	}
	if got := rows(inbox); len(got.Rows) != 100 || olderState(got.Older) != "available" {
		t.Fatalf("the Inbox after its views: %d rows, older %s; want the window's 100", len(got.Rows), olderState(got.Older))
	}
	// The folder's own page (spike-20 … spike-69) holds what the views brought: only its 17 read messages are new.
	if got := load(inbox); got.Loaded != 17 {
		t.Fatalf("the Inbox's first page = loaded %d", got.Loaded)
	}
}
