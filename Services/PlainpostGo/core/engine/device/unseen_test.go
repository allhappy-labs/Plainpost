package device

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// A windowed Direct mailbox counts the server's unseen mail (the scroll-past-window design, decision 11): the folder
// shows STATUS UNSEEN moved by what the device reads, and the Inbox the device's unread conversations plus each
// unread message only the server holds. An older page leaves both where they were.
func (f *fixture) inboxCounts() (folder, conversations int) {
	f.t.Helper()
	counts, err := f.store.FolderUnreadCounts(context.Background(), testAccount)
	if err != nil {
		f.t.Fatal(err)
	}
	conversations, err = f.store.UnreadConversationCount(context.Background(), "INBOX", store.OnlyAccounts(testAccount), "")
	if err != nil {
		f.t.Fatal(err)
	}
	// The split tabs' All tab is the same Inbox, so it counts the same conversations.
	tabs, err := f.store.SplitCounts(context.Background(), sqlite.TriageContext{
		Stored: sqlite.TriageParts{Splits: true, Overrides: true, Returns: true}, Now: time.Now(), Location: time.UTC,
	}, store.OnlyAccounts(testAccount), "", sqlite.SplitCountOverlay{})
	if err != nil {
		f.t.Fatal(err)
	}
	if all := tabs[len(tabs)-1]; all.Unread != conversations {
		f.t.Fatalf("the All tab counts %d, the Inbox %d", all.Unread, conversations)
	}
	return counts["INBOX"], conversations
}

func TestAWindowedDirectInboxCountsTheServersUnseenMail(t *testing.T) {
	f := newFixture(t, defaultMailboxes(datedInbox(180), nil))
	f.sync(Request{})
	if n := f.inboxCopies(); n != 100 {
		t.Fatalf("the first sync kept %d, want the newest 100", n)
	}
	if folder, conversations := f.inboxCounts(); folder != 180 || conversations != 180 {
		t.Fatalf("Inbox counts %d messages, %d conversations; want the server's 180", folder, conversations)
	}
	// A search counts what the device holds.
	if searched, err := f.store.UnreadConversationCount(context.Background(), "INBOX", store.OnlyAccounts(testAccount), "Old"); err != nil || searched > 100 {
		t.Fatalf("a search counts %d (%v), want at most the device's 100", searched, err)
	}

	if page := f.pageOlder(); page.Loaded != 50 {
		t.Fatalf("older page = %+v", page)
	}
	if folder, conversations := f.inboxCounts(); folder != 180 || conversations != 180 {
		t.Fatalf("after a page: %d messages, %d conversations; want 180", folder, conversations)
	}

	// Read here: both drop at once, before the next pass asks the server.
	if err := f.store.ExecForTest(context.Background(), `UPDATE messages SET is_seen = 1 WHERE id = '`+olderMessageID(150)+`'`); err != nil {
		t.Fatal(err)
	}
	if folder, conversations := f.inboxCounts(); folder != 179 || conversations != 179 {
		t.Fatalf("after a read here: %d messages, %d conversations; want 179", folder, conversations)
	}
}

// A mailbox the device holds whole counts its own mail, and the pass asks the server nothing for it.
func TestAWholeDirectInboxCountsItsOwnMail(t *testing.T) {
	f := newFixture(t, defaultMailboxes(datedInbox(20), nil))
	f.sync(Request{})
	if folder, conversations := f.inboxCounts(); folder != 20 || conversations != 20 {
		t.Fatalf("Inbox counts %d messages, %d conversations; want the device's 20", folder, conversations)
	}
	if n := f.count(`SELECT count(*) FROM core_store_meta WHERE key LIKE 'direct\_sync.paging.%' ESCAPE '\' AND value LIKE '%unseen%'`); n != 0 {
		t.Fatalf("%d unseen counts kept for a whole mailbox", n)
	}
}
