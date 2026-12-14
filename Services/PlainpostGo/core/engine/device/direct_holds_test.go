package device

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Direct sync honours held changes (client-runtime design §2.2 item 5, slice A3): an archive or star shown before it
// reached the provider (offline) survives every kind of pass against a real IMAP fixture that still has the old
// state, and the pass after the provider made it shows the provider's copy. The rule itself is
// Protocol/direct-sync-holds-v1 (core/store/sqlite TestVectorDirectSyncHolds).

const heldOperation = "00000000-0000-4000-8000-0000000000a3"

// showOffline shows a change as the router does before it leaves (journal and show; the provider has none of it).
func (f *fixture) showOffline(kind, messageID string) {
	f.t.Helper()
	f.queuedOp(map[string]any{"kind": "ShowQueuedMailChange", "operationID": heldOperation, "intentKind": kind, "messageID": messageID,
		"now": sqlite.TimeSeconds(time.Now())})
}

func (f *fixture) queuedOp(op map[string]any) {
	f.t.Helper()
	raw, _ := json.Marshal(op)
	if _, err := f.store.ApplyOps(context.Background(), sqlite.FamilyQueued, []json.RawMessage{raw}, nil); err != nil {
		f.t.Fatalf("%s: %v", op["kind"], err)
	}
}

// everyPass runs each kind of pass a Direct account makes: a refresh (reconcile), an IDLE change (incremental) and a
// historical sync (a reconcile that compares the whole membership).
func (f *fixture) everyPass(check func(pass string)) {
	f.t.Helper()
	for _, pass := range []struct {
		name    string
		request Request
	}{{"refresh", Request{}}, {"change", Request{Trigger: TriggerChange}}, {"historical", Request{Historical: true}}, {"refresh again", Request{}}} {
		f.sync(pass.request)
		check(pass.name)
	}
}

func (f *fixture) copiesIn(messageID, mailbox string) (provider, local int64) {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = ? AND uid_validity > 0`, messageID, mailbox),
		f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = ? AND uid_validity = 0`, messageID, mailbox)
}

// moveOnServer moves the INBOX message with uid to destination through another session, as the Direct dispatch (or
// another client) would.
func (f *fixture) moveOnServer(uid, destination string) {
	f.t.Helper()
	account, _ := f.accounts.Account(testAccount)
	session, err := openSession(context.Background(), account, testPassword, false)
	if err != nil {
		f.t.Fatal(err)
	}
	defer session.Close()
	source := provider.MailboxRef{Logical: logicalMailbox(testAccount), Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1},
		ExpectedUIDValidity: f.server.UIDValidity("INBOX")}
	target := provider.MailboxRef{Logical: source.Logical, Provider: mail.ProviderMailbox{ID: destination, Epoch: 1},
		ExpectedUIDValidity: f.server.UIDValidity(destination)}
	if _, err := session.Apply(context.Background(), provider.Operation{ID: "move", Kind: provider.OperationMove,
		Move: &provider.MoveOperation{Ref: provider.ProviderMessageRef{Mailbox: source, RawID: uid}, Destination: target}}); err != nil {
		f.t.Fatalf("move: %v", err)
	}
}

// markSeenOnServer stores \Seen on the INBOX message with uid through another session (another client reads it), so the
// next pass reports that message's flags, without \Flagged.
func (f *fixture) markSeenOnServer(uid string) {
	f.t.Helper()
	account, _ := f.accounts.Account(testAccount)
	session, err := openSession(context.Background(), account, testPassword, false)
	if err != nil {
		f.t.Fatal(err)
	}
	defer session.Close()
	ref := provider.MailboxRef{Logical: logicalMailbox(testAccount), Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1},
		ExpectedUIDValidity: f.server.UIDValidity("INBOX")}
	if _, err := session.Apply(context.Background(), provider.Operation{ID: "seen", Kind: provider.OperationSetFlags,
		SetFlags: &provider.SetFlagsOperation{Ref: provider.ProviderMessageRef{Mailbox: ref, RawID: uid}, Add: []provider.MessageFlag{provider.FlagSeen}}}); err != nil {
		f.t.Fatalf("seen: %v", err)
	}
}

func TestOfflineArchiveStaysGoneAcrossDirectSyncs(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(
		rawMessage("<held@example.test>", "a@example.test", "Archive me offline", "x"),
		rawMessage("<other@example.test>", "b@example.test", "Stay", "y")), Condstore: true}, nil)
	id := identity.CanonicalMessageID(testAccount, "<held@example.test>")
	other := identity.CanonicalMessageID(testAccount, "<other@example.test>")
	f.showOffline("archive", id)
	if inbox, _ := f.copiesIn(id, "INBOX"); inbox != 0 {
		t.Fatal("the archive didn't show")
	}
	f.everyPass(func(pass string) {
		if inbox, _ := f.copiesIn(id, "INBOX"); inbox != 0 {
			t.Fatalf("%s: the offline archive's row came back to INBOX", pass)
		}
		if _, local := f.copiesIn(id, "Archive"); local != 1 {
			t.Fatalf("%s: the Archive placeholder is gone", pass)
		}
		if deleted := f.count(`SELECT is_deleted FROM messages WHERE id = ?`, id); deleted != 0 {
			t.Fatalf("%s: the archived message was deleted", pass)
		}
		if inbox, _ := f.copiesIn(other, "INBOX"); inbox != 1 {
			t.Fatalf("%s: another message was held back", pass)
		}
	})
	if serverHas(f, "INBOX", "<held@example.test>") != 1 {
		t.Fatal("the fixture moved the message: the passes didn't face the stale state")
	}
	// The change reaches the provider (as the Direct route's dispatch would) and settles; the next pass sees the
	// INBOX copy gone (ending the hold) and the Archive copy replaces the placeholder.
	f.moveOnServer("1", "Archive")
	f.queuedOp(map[string]any{"kind": "SettleQueuedMailChange", "operationID": heldOperation})
	f.sync(Request{Historical: true})
	f.sync(Request{})
	if inbox, _ := f.copiesIn(id, "INBOX"); inbox != 0 {
		t.Fatal("INBOX copy after the provider moved it")
	}
	if archived, local := f.copiesIn(id, "Archive"); archived != 1 || local != 0 {
		t.Fatalf("Archive copies after the move: provider %d, local %d", archived, local)
	}
	if n := f.count(`SELECT count(*) FROM mail_confirmed_changes WHERE message_id = ? AND removed_keys IS NOT NULL`, id); n != 0 {
		t.Fatal("the hold outlived the INBOX copy's expunge")
	}
}

func TestOfflineStarHoldsUntilTheServerShowsIt(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<star@example.test>", "a@example.test", "Star me", "x")), Condstore: true}, nil)
	id := identity.CanonicalMessageID(testAccount, "<star@example.test>")
	f.showOffline("flag", id)
	f.markSeenOnServer("1")
	f.everyPass(func(pass string) {
		if flagged := f.count(`SELECT is_flagged FROM messages WHERE id = ?`, id); flagged != 1 {
			t.Fatalf("%s: the offline star was undone by the server's flags", pass)
		}
	})
	f.act(ActionRequest{MessageID: id, Action: ActionFlag})
	f.queuedOp(map[string]any{"kind": "SettleQueuedMailChange", "operationID": heldOperation})
	f.sync(Request{})
	if n := f.count(`SELECT count(*) FROM mail_confirmed_changes WHERE message_id = ? AND flagged IS NOT NULL`, id); n != 0 {
		t.Fatal("the star's hold outlived a read that shows it")
	}
}

func TestOfflineGmailArchiveHoldsOnlyTheInboxCopy(t *testing.T) {
	gmail := providertest.DefaultMailboxes(true)
	raw := rawMessage("<g@example.test>", "a@example.test", "Gmail", "x")
	for i := range gmail {
		if gmail[i].Name == "INBOX" || gmail[i].Name == "[Gmail]/All Mail" {
			gmail[i].Messages = []providertest.Message{{Raw: raw}}
		}
	}
	f := newFixtureWith(t, providertest.Options{Gmail: true, GmailAllMail: true, Mailboxes: gmail}, func(a *accounts.Account) { a.IMAP.Host = "imap.gmail.com" })
	imapEndpoint, smtpEndpoint := f.server.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imapEndpoint, smtpEndpoint))
	// All Mail syncs too, so its copy is the one a pass must keep writing.
	if err := f.store.ExecForTest(context.Background(), `INSERT INTO mailbox_sync_preferences (account_id, mailbox_path, mode)
		VALUES (?, '[Gmail]/All Mail', 'recent')`, testAccount); err != nil {
		t.Fatal(err)
	}
	f.sync(Request{})
	id := identity.CanonicalMessageID(testAccount, "<g@example.test>")
	if allMail, _ := f.copiesIn(id, "[Gmail]/All Mail"); allMail != 1 {
		t.Fatalf("All Mail copies before = %d", allMail)
	}
	f.showOffline("archive", id)
	f.everyPass(func(pass string) {
		if inbox, _ := f.copiesIn(id, "INBOX"); inbox != 0 {
			t.Fatalf("%s: the INBOX copy came back", pass)
		}
		if allMail, _ := f.copiesIn(id, "[Gmail]/All Mail"); allMail != 1 {
			t.Fatalf("%s: the All Mail copy was held too", pass)
		}
	})
}

// DS-1: the read-back of an interrupted archive must not take the Gmail All Mail copy for proof that the archive
// ran: All Mail holds every Inbox message. While the message is still in its source the change did not take effect.
func TestLocateAnswersSourceWhileTheMessageIsStillThere(t *testing.T) {
	gmail := providertest.DefaultMailboxes(true)
	raw := rawMessage("<g@example.test>", "a@example.test", "Gmail", "x")
	for i := range gmail {
		if gmail[i].Name == "INBOX" || gmail[i].Name == "[Gmail]/All Mail" {
			gmail[i].Messages = []providertest.Message{{Raw: raw}}
		}
	}
	f := newFixtureWith(t, providertest.Options{Gmail: true, GmailAllMail: true, Mailboxes: gmail}, func(a *accounts.Account) { a.IMAP.Host = "imap.gmail.com" })
	imapEndpoint, smtpEndpoint := f.server.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imapEndpoint, smtpEndpoint))
	f.sync(Request{})
	id := identity.CanonicalMessageID(testAccount, "<g@example.test>")
	locate := func() string {
		t.Helper()
		where, _, err := f.engine.LocateMessage(context.Background(), LocateRequest{AccountID: testAccount, MessageID: id, Action: ActionArchive, Source: "INBOX"})
		if err != nil {
			t.Fatal(err)
		}
		return where
	}
	if where := locate(); where != LocatedSource {
		t.Fatalf("an archive that never ran was located at %q, want %q", where, LocatedSource)
	}
	f.moveOnServer("1", "[Gmail]/All Mail")
	if where := locate(); where != LocatedDestination {
		t.Fatalf("an archive that ran was located at %q, want %q", where, LocatedDestination)
	}
}

// DS-3: Mark Read, then another client moves the message before the push runs. The store on the old UID answers OK
// and changes nothing; the job must not count that as done. After the sync that finds the copy's new place the push
// is sent again, the server has \Seen there, and the intent ends.
func TestMarkReadOnACopyThatMovedIsSentAgainAfterTheSync(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<mv@example.test>", "a@example.test", "Read then moved", "x")), Condstore: true}, nil)
	id := identity.CanonicalMessageID(testAccount, "<mv@example.test>")
	f.act(ActionRequest{MessageID: id, Action: ActionMarkRead})
	f.moveOnServer("1", "Archive")
	f.engine.RunJournal()
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE kind = 'seen' AND state = 'completed'`); n != 0 {
		t.Fatal("a store on a UID that is gone counted as done")
	}
	if n := f.count(`SELECT count(*) FROM message_seen_intents WHERE message_id = ?`, id); n != 1 {
		t.Fatal("the intent was dropped before the server had it")
	}
	for pass := 0; pass < 3; pass++ {
		f.sync(Request{})
		f.engine.RunJournal()
	}
	if !slices.Contains(serverFlags(f, "Archive", "<mv@example.test>"), `\Seen`) {
		t.Fatalf("the moved copy never got \\Seen: %v", serverFlags(f, "Archive", "<mv@example.test>"))
	}
	if n := f.count(`SELECT count(*) FROM message_seen_intents WHERE message_id = ?`, id); n != 0 {
		t.Fatal("the intent stayed after the server showed it")
	}
}

// DS-3, the star: a store-first star on a copy another client moved meanwhile reaches no message. It answers the
// copy gone, so the router reads the message's place back, and never settles a star the server doesn't have.
func TestAStoreFirstStarOnACopyThatMovedAnswersGone(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<st@example.test>", "a@example.test", "Star then moved", "x")), Condstore: true}, nil)
	id := identity.CanonicalMessageID(testAccount, "<st@example.test>")
	at := sqlite.Membership{AccountID: testAccount, MailboxPath: "INBOX", UIDValidity: int64(f.server.UIDValidity("INBOX")), UID: 1}
	f.moveOnServer("1", "Archive")
	_, err := f.engine.PerformAction(context.Background(), ActionRequest{AccountID: testAccount, MessageID: id, Action: ActionFlag, At: &at})
	if !errors.Is(err, ErrMessageGone) {
		t.Fatalf("a star on a UID that is gone answered %v, want ErrMessageGone", err)
	}
}

// DS-4: mail to yourself is unread in the Inbox and read in Sent. It is one message with one read state, the Inbox
// copy's, whichever folder synced last; and Mark Read reaches every server copy.
func TestReadStateOfAMessageInTwoFoldersFollowsTheInboxCopyAndMarkReadReachesBoth(t *testing.T) {
	boxes := providertest.DefaultMailboxes(false)
	raw := rawMessage("<self@example.test>", "me@example.test", "To myself", "x")
	for i := range boxes {
		switch boxes[i].Name {
		case "INBOX":
			boxes[i].Messages = []providertest.Message{{Raw: raw}}
		case "Sent":
			boxes[i].Messages = []providertest.Message{{Raw: raw, Flags: []string{`\Seen`}}}
		}
	}
	f := actionFixture(t, providertest.Options{Mailboxes: boxes, Condstore: true}, nil)
	if err := f.store.ExecForTest(context.Background(), `INSERT OR REPLACE INTO mailbox_sync_preferences (account_id, mailbox_path, mode)
		VALUES (?, 'Sent', 'recent')`, testAccount); err != nil {
		t.Fatal(err)
	}
	id := identity.CanonicalMessageID(testAccount, "<self@example.test>")
	for pass := 0; pass < 2; pass++ {
		f.sync(Request{})
		if inbox, _ := f.copiesIn(id, "INBOX"); inbox != 1 {
			t.Fatal("no Inbox copy")
		}
		if sent, _ := f.copiesIn(id, "Sent"); sent != 1 {
			t.Fatal("the Sent copy did not sync")
		}
		if n := f.count(`SELECT is_seen FROM messages WHERE id = ?`, id); n != 0 {
			t.Fatalf("pass %d: the message shows read, its Inbox copy is unread", pass)
		}
	}
	f.act(ActionRequest{MessageID: id, Action: ActionMarkRead})
	f.engine.RunJournal()
	for _, folder := range []string{"INBOX", "Sent"} {
		if !slices.Contains(serverFlags(f, folder, "<self@example.test>"), `\Seen`) {
			t.Fatalf("Mark Read did not reach the %s copy", folder)
		}
	}
}

// DS-5: a sync preference for a folder the server no longer has selects nothing. It used to fail every pass with
// not-found, the account showed as failed, and every folder after it in the pass stopped syncing.
func TestAPreferenceForAGoneFolderDoesNotFailThePass(t *testing.T) {
	boxes := providertest.DefaultMailboxes(false)
	for i := range boxes {
		if boxes[i].Name == "Sent" {
			boxes[i].Messages = []providertest.Message{{Raw: rawMessage("<sent@example.test>", "me@example.test", "Sent mail", "x")}}
		}
	}
	f := actionFixture(t, providertest.Options{Mailboxes: boxes, Condstore: true}, nil)
	if err := f.store.ExecForTest(context.Background(), `INSERT OR REPLACE INTO mailbox_sync_preferences (account_id, mailbox_path, mode)
		VALUES (?, 'Gone', 'recent'), (?, 'Sent', 'recent')`, testAccount, testAccount); err != nil {
		t.Fatal(err)
	}
	f.sync(Request{})
	id := identity.CanonicalMessageID(testAccount, "<sent@example.test>")
	if sent, _ := f.copiesIn(id, "Sent"); sent != 1 {
		t.Fatal("the folder after the gone one did not sync")
	}
}

// DS-6: an IDLE wake runs a quick pass that reads new mail only. When another client archived a message meanwhile,
// that pass sees the Inbox hold fewer messages than it should and reads the removal at once; the message used to stay
// in the Inbox until the next full refresh.
func TestAChangeTriggeredPassReadsARemovalMadeElsewhere(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(
		rawMessage("<gone@example.test>", "a@example.test", "Archived elsewhere", "x"),
		rawMessage("<stay@example.test>", "b@example.test", "Stays", "y")), Condstore: true}, nil)
	gone := identity.CanonicalMessageID(testAccount, "<gone@example.test>")
	stay := identity.CanonicalMessageID(testAccount, "<stay@example.test>")
	f.sync(Request{})
	f.moveOnServer("1", "Archive")
	f.sync(Request{Trigger: TriggerChange})
	if inbox, _ := f.copiesIn(gone, "INBOX"); inbox != 0 {
		t.Fatal("the message archived by another client is still in the Inbox after the change-triggered pass")
	}
	if inbox, _ := f.copiesIn(stay, "INBOX"); inbox != 1 {
		t.Fatal("the message that stayed was removed")
	}
}

// DS-8: a mailbox whose whole history the device holds keeps it across a UIDVALIDITY change (a server migration, a
// recreated mailbox). The re-baseline used to restart at the recent window: everything older stayed soft-deleted.
func TestAUIDValidityChangeKeepsAFullyLoadedMailboxWhole(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(
		rawMessage("<old1@example.test>", "a@example.test", "Oldest", "x"),
		rawMessage("<old2@example.test>", "a@example.test", "Older", "y"),
		rawMessage("<new@example.test>", "a@example.test", "Newest", "z")), Condstore: true}, nil)
	ctx := context.Background()
	if err := f.store.ExecForTest(ctx, `INSERT INTO sync_preferences (account_id, download_complete_history, recent_message_limit, real_time_monitoring_enabled)
		VALUES (?, 0, 1, 1) ON CONFLICT(account_id) DO UPDATE SET recent_message_limit = excluded.recent_message_limit`, testAccount); err != nil {
		t.Fatal(err)
	}
	live := func() int64 {
		return f.count(`SELECT count(*) FROM messages WHERE account_id = ? AND is_deleted = 0`, testAccount)
	}
	// The fixture's first sync read the mailbox to its bottom: the device holds its whole history. The window is
	// one message from here on.
	if n := live(); n != 3 {
		t.Fatalf("the mailbox holds %d messages before the change, want 3", n)
	}
	f.server.RenewUIDValidity("INBOX")
	f.sync(Request{})
	if n := live(); n != 3 {
		t.Fatalf("after the UIDVALIDITY change the mailbox holds %d messages, want all 3", n)
	}
}

// DS-7: a message without a Message-ID is named by its folder and UID. Archived by the device, it keeps its name:
// the Archive sync finds its new coordinate already owned and imports it as that message, not as a second one that
// search would list beside it.
func TestAnArchivedMessageWithoutAMessageIDStaysOneMessage(t *testing.T) {
	raw := []byte("From: a@example.test\r\nTo: me@example.test\r\nSubject: No identifier\r\nDate: Mon, 2 Nov 2026 10:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nplain body\r\n")
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(raw), Condstore: true}, nil)
	ctx := context.Background()
	if err := f.store.ExecForTest(ctx, `INSERT OR REPLACE INTO mailbox_sync_preferences (account_id, mailbox_path, mode)
		VALUES (?, 'Archive', 'recent')`, testAccount); err != nil {
		t.Fatal(err)
	}
	rows := f.rows(`SELECT id FROM messages WHERE account_id = ?`, testAccount)
	if len(rows) != 1 {
		t.Fatalf("%d messages before the archive, want 1", len(rows))
	}
	id := rows[0]["id"].(string)
	f.act(ActionRequest{MessageID: id, Action: ActionArchive})
	f.sync(Request{})
	f.sync(Request{})
	if n := f.count(`SELECT count(*) FROM messages WHERE account_id = ?`, testAccount); n != 1 {
		t.Fatalf("the archived message became %d messages", n)
	}
	if n := f.count(`SELECT count(*) FROM mail_search_documents WHERE account_id = ?`, testAccount); n != 1 {
		t.Fatalf("search lists the archived message %d times", n)
	}
	if archived, _ := f.copiesIn(id, "Archive"); archived != 1 {
		t.Fatalf("the message has %d Archive copies under its own ID, want 1", archived)
	}
}

// DS-7 on a server without COPYUID: the device does not learn where its archive put the message, so the move leaves
// it a placeholder in Archive and the Archive sync reads the copy under a coordinate nobody owns. The copy's
// fingerprint (no Message-ID, the same sender, subject, sent date, preview and INTERNALDATE) finds the placeholder's
// message: it stays one message, and the placeholder gives way to the real coordinate.
func TestAnArchivedMessageWithoutAMessageIDStaysOneMessageWithoutCopyUID(t *testing.T) {
	raw := []byte("From: a@example.test\r\nTo: me@example.test\r\nSubject: No identifier\r\nDate: Mon, 2 Nov 2026 10:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nplain body\r\n")
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(raw), Condstore: true, NoCopyUID: true}, nil)
	ctx := context.Background()
	if err := f.store.ExecForTest(ctx, `INSERT OR REPLACE INTO mailbox_sync_preferences (account_id, mailbox_path, mode)
		VALUES (?, 'Archive', 'recent')`, testAccount); err != nil {
		t.Fatal(err)
	}
	rows := f.rows(`SELECT id FROM messages WHERE account_id = ?`, testAccount)
	if len(rows) != 1 {
		t.Fatalf("%d messages before the archive, want 1", len(rows))
	}
	id := rows[0]["id"].(string)
	f.act(ActionRequest{MessageID: id, Action: ActionArchive})
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'Archive' AND uid_validity = 0`, id); n != 1 {
		t.Fatalf("the archive left %d placeholders, want 1 (the server named no copy)", n)
	}
	f.sync(Request{})
	f.sync(Request{})
	if n := f.count(`SELECT count(*) FROM messages WHERE account_id = ?`, testAccount); n != 1 {
		t.Fatalf("the archived message became %d messages", n)
	}
	if n := f.count(`SELECT count(*) FROM mail_search_documents WHERE account_id = ?`, testAccount); n != 1 {
		t.Fatalf("search lists the archived message %d times", n)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'Archive' AND uid_validity > 0`, id); n != 1 {
		t.Fatalf("the message has %d real Archive coordinates under its own ID, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'Archive' AND uid_validity = 0`); n != 0 {
		t.Fatalf("%d placeholders stayed in Archive", n)
	}
}

// A look-alike already in the destination (a sender sent the same text twice, one copy filed earlier) is a message of
// its own: it owns its coordinate, so the moved copy is matched to the moved message only, and Archive ends with the
// two messages it should hold.
func TestALookAlikeInTheDestinationKeepsItsOwnMessage(t *testing.T) {
	raw := []byte("From: a@example.test\r\nTo: me@example.test\r\nSubject: No identifier\r\nDate: Mon, 2 Nov 2026 10:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nplain body\r\n")
	received := time.Date(2026, 11, 2, 10, 0, 5, 0, time.UTC)
	boxes := defaultMailboxes([]providertest.Message{{Raw: raw, InternalDate: received}}, nil)
	for i := range boxes {
		if boxes[i].Name == "Archive" {
			boxes[i].Messages = []providertest.Message{{Raw: raw, InternalDate: received}}
		}
	}
	f := actionFixture(t, providertest.Options{Mailboxes: boxes, Condstore: true, NoCopyUID: true}, nil)
	ctx := context.Background()
	if err := f.store.ExecForTest(ctx, `INSERT OR REPLACE INTO mailbox_sync_preferences (account_id, mailbox_path, mode)
		VALUES (?, 'Archive', 'recent')`, testAccount); err != nil {
		t.Fatal(err)
	}
	f.sync(Request{})
	inbox := f.rows(`SELECT message_id FROM mailbox_messages WHERE account_id = ? AND mailbox_path = 'INBOX'`, testAccount)
	if len(inbox) != 1 {
		t.Fatalf("%d Inbox messages, want 1", len(inbox))
	}
	id := inbox[0]["message_id"].(string)
	f.act(ActionRequest{MessageID: id, Action: ActionArchive})
	f.sync(Request{})
	f.sync(Request{})
	if n := f.count(`SELECT count(DISTINCT message_id) FROM mailbox_messages WHERE account_id = ? AND mailbox_path = 'Archive' AND uid_validity > 0`, testAccount); n != 2 {
		t.Fatalf("Archive's two copies are %d messages, want 2", n)
	}
	if n := f.count(`SELECT count(*) FROM messages WHERE account_id = ?`, testAccount); n != 2 {
		t.Fatalf("%d messages, want 2", n)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'Archive' AND uid_validity > 0`, id); n != 1 {
		t.Fatalf("the moved message has %d real Archive coordinates, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'Archive' AND uid_validity = 0`); n != 0 {
		t.Fatalf("%d placeholders stayed in Archive", n)
	}
}

// Two look-alikes moved together leave two placeholders the two copies both match: nothing tells which copy is which
// message, so neither is adopted (each copy is a message of its own, as before) rather than merged on a guess.
func TestLookAlikesMovedTogetherAreNotPairedOnAGuess(t *testing.T) {
	raw := []byte("From: a@example.test\r\nTo: me@example.test\r\nSubject: No identifier\r\nDate: Mon, 2 Nov 2026 10:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nplain body\r\n")
	received := time.Date(2026, 11, 2, 10, 0, 5, 0, time.UTC)
	f := actionFixture(t, providertest.Options{Mailboxes: defaultMailboxes([]providertest.Message{{Raw: raw, InternalDate: received}, {Raw: raw, InternalDate: received}}, nil),
		Condstore: true, NoCopyUID: true}, nil)
	ctx := context.Background()
	if err := f.store.ExecForTest(ctx, `INSERT OR REPLACE INTO mailbox_sync_preferences (account_id, mailbox_path, mode)
		VALUES (?, 'Archive', 'recent')`, testAccount); err != nil {
		t.Fatal(err)
	}
	inbox := f.rows(`SELECT message_id FROM mailbox_messages WHERE account_id = ? AND mailbox_path = 'INBOX'`, testAccount)
	if len(inbox) != 2 {
		t.Fatalf("%d Inbox messages, want 2", len(inbox))
	}
	for _, row := range inbox {
		f.act(ActionRequest{MessageID: row["message_id"].(string), Action: ActionArchive})
	}
	f.sync(Request{})
	f.sync(Request{})
	for _, row := range inbox {
		if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'Archive' AND uid_validity > 0`, row["message_id"]); n != 0 {
			t.Fatalf("a moved look-alike was paired with a copy on a guess")
		}
	}
}
