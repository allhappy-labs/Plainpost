//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// A Direct Gmail account joining its Node keeps the raw Gmail rule for every row (phase 6, decision 12).
func TestADirectAccountJoiningItsNodeKeepsTheGmailRuleForEveryRow(t *testing.T) {
	db := mmOpen(t)
	ctx := context.Background()
	gmail := func(uid uint32, rfc, irt, thread string) store.IncomingMessage {
		m := threadMessage(uid, rfc, irt, nil, "ann@example.com")
		m.ProviderThreadID = thread
		return m
	}
	// Gmail split b (and c, its reply) off a's conversation.
	page := []store.IncomingMessage{gmail(1, "<a@x>", "", "1"), gmail(2, "<b@x>", "<a@x>", "2"), gmail(3, "<c@x>", "<b@x>", "2")}
	if _, err := db.CommitSyncPage(ctx, store.SyncPageCommit{AccountID: mmAccount, MailboxPath: "INBOX", UIDValidity: 1,
		Messages: page, Cursor: store.MailboxSyncCursor{UIDValidity: 1}}, nil); err != nil {
		t.Fatal(err)
	}
	header := threading.ThreadID(mmAccount, "<a@x>", "", nil, "", "")
	split := threading.SplitThreadID(mmAccount, "2")
	threadOf := func(id string) string { return threadOfMessage(t, db, id) }
	if a, b, c := threadOf(page[0].ID), threadOf(page[1].ID), threadOf(page[2].ID); a != header || b != split || c != split {
		t.Fatalf("Direct: a %s, b %s, c %s; want %s, %s, %s", a, b, c, header, split, split)
	}

	after := lastSeq(t, db)
	mmApplyFamily(t, db, FamilyJournal, map[string]any{"kind": "ReplaceMailSource",
		"source": map[string]any{"accountID": mmAccount, "kind": "node_backed", "mode": "node", "nodeID": testNodeID,
			"logicalMailboxID": testLogical, "providerIdentity": "imap:x", "generation": 1},
		"expectedGeneration": 0, "deliveryJobsUnresolved": false, "jobsUnresolved": false, "deletionPending": false})
	if err := providerRuleIsPure(db, mmAccount); err != nil {
		t.Fatal(err)
	}
	if moves := rethreads(t, db, after); len(moves) != 0 {
		t.Fatalf("switch changed raw Gmail IDs: %+v", moves)
	}

	// Only c is mirrored: it stays with b.
	reply := mmMessage(page[2].ID)
	reply["rfcMessageID"] = "<c@x>"
	reply["inReplyTo"] = "<b@x>"
	mmApply(t, db, mmCommit{message: reply, nodeMessage: "n-c", memberships: []map[string]any{mmMembership("INBOX", 7, 3)},
		providerThread: "2", scope: mmScope(mmAccount, testNodeID, testLogical)}.op())
	if b, c := threadOf(page[1].ID), threadOf(page[2].ID); b != c || c != split {
		t.Fatalf("mirrored: b %s, c %s; want both %s", b, c, split)
	}
	if err := providerRuleIsPure(db, mmAccount); err != nil {
		t.Fatal(err)
	}
}

// assertHeaderRuleIsPure checks a Sync Node account's stored thread and header IDs against the header rule alone.
func assertHeaderRuleIsPure(t *testing.T, db *DB, account string) {
	t.Helper()
	set, threads, headers, err := storedThreadingSet(db, account)
	if err != nil {
		t.Fatal(err)
	}
	want := threading.HeaderThreadIDs(account, set)
	if !reflect.DeepEqual(threads, want) || !reflect.DeepEqual(headers, want) {
		t.Fatalf("threads %v, header IDs %v; the header rule gives %v", threads, headers, want)
	}
}

// A message written again with another Message-ID gives up its children: the ones below it take the rule's threads
// over the set without it.
func TestAMessageIDChangeRethreadsTheOldIDsChildren(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	root := threadMessage(1, "<r@x>", "", nil, "ann@example.com")
	middle := threadMessage(2, "<a@x>", "<r@x>", nil, "bob@example.com")
	child := threadMessage(3, "<c@x>", "<a@x>", nil, "cy@example.com")
	commitThreadPage(t, db, root, middle, child)
	if got := threadOfMessage(t, db, child.ID); got != thr("<r@x>") {
		t.Fatalf("child in %s, want %s", got, thr("<r@x>"))
	}
	after := lastSeq(t, db)
	renamed := threadMessage(2, "<a2@x>", "<r@x>", nil, "bob@example.com")
	renamed.ID = middle.ID
	commitThreadPage(t, db, renamed)
	// The child's chain now ends at itself: its formula names <a@x>.
	want := threading.ThreadID(threadAccount, "<c@x>", "<a@x>", nil, "", "")
	if got := threadOfMessage(t, db, child.ID); got != want {
		t.Fatalf("child in %s after its parent's Message-ID changed, want %s", got, want)
	}
	moves := rethreads(t, db, after)
	if len(moves) != 1 || moves[0].Detail.Message != child.ID || moves[0].Detail.To != want {
		t.Fatalf("moves %+v", moves)
	}
	assertStoredIDsArePure(t, db, threadAccount)
}

// A write outside the account's engine lock between two batches of the existing-rows pass (here a purge of another
// account preserving a message into this one, which rethreads its reply) makes the next batch plan again: the pass
// never moves a message back to an ID computed over the set before that write.
func TestThePassPlansAgainAfterAWriteBetweenItsBatches(t *testing.T) {
	db := journalStore(t)
	ctx := context.Background()
	for _, s := range []string{
		`INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc', 'direct', 1, 0), ('keep', 'direct', 1, 0)`,
		`INSERT INTO mailboxes (id, account_id, name, path) VALUES ('mbx_acc_inbox', 'acc', 'INBOX', 'INBOX'), ('mbx_keep_inbox', 'keep', 'INBOX', 'INBOX')`,
		`INSERT INTO threads (id, account_id, subject_normalized, participant_emails) VALUES ('thr_acc', 'acc', 's', ''),
			('thr_uid_0', 'keep', 's', ''), ('thr_uid_5', 'keep', 's', '')`,
		// keep's rows as an ImportPending copy left them (legacy threads, no header IDs); m5 names m2, which only
		// acc holds, as its parent and <root@x> as its References root.
		`INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id, thread_id, mailbox_path, sent_at, rfc_message_id, in_reply_to, references_json) VALUES
			('m0', 'a', 's', 'p', 'personal', 'keep', 'thr_uid_0', 'INBOX', 1, '<m0@x>', NULL, '[]'),
			('m5', 'b', 'Re: s', 'p', 'personal', 'keep', 'thr_uid_5', 'INBOX', 2, '<m5@x>', NULL, '["<root@x>","<m2@x>"]'),
			('m2', 'a', 's', 'p', 'personal', 'acc', 'thr_acc', 'INBOX', 0, '<m2@x>', NULL, '[]')`,
		`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES
			('keep', 'INBOX', 1, 1, 'm0'), ('keep', 'INBOX', 1, 5, 'm5'), ('acc', 'INBOX', 1, 2, 'm2'), ('keep', 'INBOX', 1, 2, 'm2')`,
	} {
		mmExec(t, db, s)
	}
	defer func(previous int) { threadPassBatch = previous }(threadPassBatch)
	threadPassBatch = 1
	purged := false
	regroupBatchDone = func() {
		if purged {
			return
		}
		purged = true
		if err := applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": "acc"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { regroupBatchDone = nil }()
	if _, err := db.ThreadStoredMail(ctx, "keep"); err != nil {
		t.Fatal(err)
	}
	if !purged {
		t.Fatal("the pass ran in one batch")
	}
	want := threading.ThreadID("keep", "<m2@x>", "", nil, "", "")
	if got := threadOfMessage(t, db, "m5"); got != want {
		t.Fatalf("m5 in %s, want m2's %s", got, want)
	}
	set, threads, _, err := storedThreadingSet(db, "keep")
	if err != nil {
		t.Fatal(err)
	}
	if rule, _ := threading.Assign("keep", set); !reflect.DeepEqual(threads, rule) {
		t.Fatalf("threads %v, the rule gives %v", threads, rule)
	}
}

// sentCopyOf stands in for device.SentCopy (which reads the rendered bytes) in this package's tests: the headers
// compose.Render writes from the draft, as the sync's reader gives them back.
func sentCopyOf(draft DraftRecord) store.IncomingMessage {
	rfc := "<" + draft.ID + "@plainpost.local>"
	identifiers := append([]string{rfc}, draft.References...)
	if draft.InReplyTo != nil {
		identifiers = append(identifiers, *draft.InReplyTo)
	}
	return store.IncomingMessage{FromEmail: draft.From, Subject: draft.Subject, Preview: draft.BodyPlain,
		BodyText: draft.BodyPlain, SmartCategory: "personal", IsSeen: true, RFCMessageID: &rfc, InReplyTo: draft.InReplyTo,
		References: draft.References, To: draft.To, CC: draft.Cc, ThreadSubject: "plans",
		Participants: append([]string{draft.From}, draft.To...), Flags: []string{"\\seen"}, SearchIdentifiers: identifiers}
}

// The local Sent copy takes the account's rule like every other message, whatever sourceThreadID its draft carries
// (an autosave can write a stale one back): after a split it joins the conversation its parent is in, after a merge
// the merged thread (which has a row).
func TestTheLocalSentCopyIsThreadedByTheRule(t *testing.T) {
	ctx := context.Background()
	send := func(t *testing.T, db *DB, draftID, stale, inReplyTo string, references ...string) string {
		t.Helper()
		id := "msg_sent_" + draftID
		draft := DraftRecord{ID: draftID, AccountID: threadAccount, From: "me@example.com", To: []string{"ann@example.com"},
			Subject: "Re: Plans", BodyPlain: "reply", SourceThreadID: &stale, InReplyTo: &inReplyTo, References: references}
		if _, err := db.RecordSent(ctx, SentRecord{Draft: draft, Copy: sentCopyOf(draft), MessageID: id, SentMailbox: "Sent"},
			time.Unix(1_800_000_000, 0)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	threadRows := func(t *testing.T, db *DB, thread string) int {
		return mmScalar[int](t, db, `SELECT COUNT(*) FROM threads WHERE id = ?`, thread)
	}

	t.Run("split", func(t *testing.T) {
		db := openStore(t, t.TempDir(), store.Writer)
		gmail := func(uid uint32, rfc, irt, thread string) store.IncomingMessage {
			m := threadMessage(uid, rfc, irt, nil, "ann@example.com")
			m.ProviderThreadID = thread
			return m
		}
		// Gmail split b off a's conversation; the draft still names a's thread.
		commitThreadPage(t, db, gmail(1, "<a@x>", "", "1"), gmail(2, "<b@x>", "<a@x>", "2"))
		split := threading.SplitThreadID(threadAccount, "2")
		id := send(t, db, "d1", thr("<a@x>"), "<b@x>", "<a@x>", "<b@x>")
		if got := threadOfMessage(t, db, id); got != split {
			t.Fatalf("sent copy in %s, want b's %s", got, split)
		}
		if threadRows(t, db, split) != 1 {
			t.Fatal("no thread row")
		}
		assertStoredIDsArePure(t, db, threadAccount)
	})
	t.Run("merge", func(t *testing.T) {
		db := openStore(t, t.TempDir(), store.Writer)
		// m named a parent the store didn't have; it arrived and joined m to r's thread. The draft names m's old one.
		commitThreadPage(t, db, threadMessage(1, "<r@x>", "", nil, "ann@example.com"),
			threadMessage(2, "<m@x>", "<p@x>", nil, "ann@example.com"))
		old := threadOfMessage(t, db, "msg_m@x_2")
		commitThreadPage(t, db, threadMessage(3, "<p@x>", "<r@x>", nil, "ann@example.com"))
		if threadRows(t, db, old) != 0 {
			t.Fatalf("the merged-away thread %s still has a row", old)
		}
		id := send(t, db, "d2", old, "<m@x>", "<p@x>", "<m@x>")
		if got := threadOfMessage(t, db, id); got != thr("<r@x>") {
			t.Fatalf("sent copy in %s, want %s", got, thr("<r@x>"))
		}
		if threadRows(t, db, thr("<r@x>")) != 1 || threadRows(t, db, old) != 0 {
			t.Fatal("thread rows")
		}
		assertStoredIDsArePure(t, db, threadAccount)
	})
}
