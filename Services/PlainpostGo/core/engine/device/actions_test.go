package device

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Direct mailbox actions against the providertest IMAP fixture: each test syncs, acts through the engine, and
// checks both the server (the fixture's mailboxes) and the store (Swift's applyConfirmedMailboxAction rows).

func actionFixture(t *testing.T, options providertest.Options, account func(*accounts.Account)) *fixture {
	t.Helper()
	f := newFixtureWith(t, options, account)
	f.sync(Request{})
	return f
}

func inboxOf(messages ...[]byte) []providertest.Mailbox {
	var inbox []providertest.Message
	for _, raw := range messages {
		inbox = append(inbox, providertest.Message{Raw: raw})
	}
	return defaultMailboxes(inbox, nil)
}

func (f *fixture) act(request ActionRequest) ActionResult {
	f.t.Helper()
	if request.AccountID == "" {
		request.AccountID = testAccount
	}
	result, err := f.engine.PerformAction(context.Background(), request)
	if err != nil {
		f.t.Fatalf("%s: %v", request.Action, err)
	}
	return result
}

func serverHas(f *fixture, mailbox, messageID string) int {
	n := 0
	for _, m := range f.server.Messages(mailbox) {
		if bytes.Contains(m.Raw, []byte("Message-ID: "+messageID)) {
			n++
		}
	}
	return n
}

func serverFlags(f *fixture, mailbox, messageID string) []string {
	for _, m := range f.server.Messages(mailbox) {
		if bytes.Contains(m.Raw, []byte("Message-ID: "+messageID)) {
			return m.Flags
		}
	}
	return nil
}

func TestMarkReadIsLocalFirstThenPushedByTheJournal(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<r1@example.test>", "a@example.test", "Read me", "x")), Condstore: true}, nil)
	id := identity.CanonicalMessageID(testAccount, "<r1@example.test>")
	result := f.act(ActionRequest{MessageID: id, Action: ActionMarkRead})
	if result.Seen == nil || !*result.Seen {
		t.Fatalf("result %+v", result)
	}
	if n := f.count(`SELECT is_seen FROM messages WHERE id = ?`, id); n != 1 {
		t.Fatal("is_seen not written locally")
	}
	if n := f.count(`SELECT count(*) FROM message_seen_intents WHERE message_id = ? AND desired_seen = 1`, id); n != 1 {
		t.Fatal("no seen intent")
	}
	if slices.Contains(serverFlags(f, "INBOX", "<r1@example.test>"), `\Seen`) {
		t.Fatal("the server saw \\Seen before the journal ran")
	}
	f.engine.RunJournal()
	if !slices.Contains(serverFlags(f, "INBOX", "<r1@example.test>"), `\Seen`) {
		t.Fatalf("server flags %v", serverFlags(f, "INBOX", "<r1@example.test>"))
	}
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE kind = 'seen' AND state = 'completed'`); n != 1 {
		t.Fatalf("seen jobs completed = %d", n)
	}
	// A sync observes it and drops the intent (acknowledgeDesiredSeenIfObserved).
	f.sync(Request{})
	if n := f.count(`SELECT count(*) FROM message_seen_intents`); n != 0 {
		t.Fatal("intent kept after the sync observed it")
	}
	f.act(ActionRequest{MessageID: id, Action: ActionMarkUnread})
	f.engine.RunJournal()
	if slices.Contains(serverFlags(f, "INBOX", "<r1@example.test>"), `\Seen`) {
		t.Fatal("unread didn't reach the server")
	}
}

func TestFlagIsProviderFirst(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<f1@example.test>", "a@example.test", "Star", "x")), Condstore: true}, nil)
	id := identity.CanonicalMessageID(testAccount, "<f1@example.test>")
	result := f.act(ActionRequest{MessageID: id, Action: ActionFlag})
	if result.MailboxPath != "" || result.Deleted {
		t.Fatalf("result %+v", result)
	}
	if !slices.Contains(serverFlags(f, "INBOX", "<f1@example.test>"), `\Flagged`) {
		t.Fatal("server not flagged")
	}
	if n := f.count(`SELECT is_flagged FROM messages WHERE id = ?`, id); n != 1 {
		t.Fatal("is_flagged not set by the membership trigger")
	}
	f.act(ActionRequest{MessageID: id, Action: ActionUnflag})
	if slices.Contains(serverFlags(f, "INBOX", "<f1@example.test>"), `\Flagged`) || f.count(`SELECT is_flagged FROM messages WHERE id = ?`, id) != 0 {
		t.Fatal("unflag")
	}
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE kind = 'action' AND state = 'completed'`); n != 2 {
		t.Fatalf("journal rows completed = %d", n)
	}
}

func TestArchiveMovesToTheArchiveFolder(t *testing.T) {
	for _, noMove := range []bool{false, true} {
		f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<a1@example.test>", "a@example.test", "Archive me", "x")), NoMove: noMove, UIDExpunge: noMove}, nil)
		id := identity.CanonicalMessageID(testAccount, "<a1@example.test>")
		result := f.act(ActionRequest{MessageID: id, Action: ActionArchive})
		if result.MailboxPath != "Archive" || result.AlreadyArchived {
			t.Fatalf("noMove %v: result %+v", noMove, result)
		}
		if serverHas(f, "INBOX", "<a1@example.test>") != 0 || serverHas(f, "Archive", "<a1@example.test>") != 1 {
			t.Fatalf("noMove %v: server INBOX %d Archive %d", noMove, serverHas(f, "INBOX", "<a1@example.test>"), serverHas(f, "Archive", "<a1@example.test>"))
		}
		// The server names the copy's UID there (COPYUID: a MOVE's untagged, the COPY fallback's on its tagged OK)
		// and the store keeps it.
		rows := f.rows(`SELECT mailbox_path, uid_validity, uid FROM mailbox_messages WHERE message_id = ?`, id)
		if len(rows) != 1 || rows[0]["mailbox_path"] != "Archive" {
			t.Fatalf("noMove %v: memberships %v", noMove, rows)
		}
		archived := f.server.Messages("Archive")
		if len(archived) != 1 || rows[0]["uid"] != int64(archived[0].UID) || rows[0]["uid_validity"] != int64(f.server.UIDValidity("Archive")) {
			t.Fatalf("noMove %v: membership %v, server Archive %v", noMove, rows[0], archived)
		}
		if f.rows(`SELECT mailbox_path FROM messages WHERE id = ?`, id)[0]["mailbox_path"] != "Archive" {
			t.Fatal("messages.mailbox_path")
		}
		// Archiving again from the Archive copy has nothing to do.
		again := f.act(ActionRequest{MessageID: id, Action: ActionArchive, ShownIn: "Archive"})
		if !again.AlreadyArchived {
			t.Fatalf("second archive %+v", again)
		}
	}
}

// Done then Not done (or Unmute) with no sync between: the archived copy carries the server's UID (COPYUID), so
// the move back acts on it instead of refusing with "Sync is required".
func TestMoveBackFromArchiveNeedsNoSync(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<b1@example.test>", "a@example.test", "Back", "x"))}, nil)
	id := identity.CanonicalMessageID(testAccount, "<b1@example.test>")
	if result := f.act(ActionRequest{MessageID: id, Action: ActionArchive}); result.MailboxPath != "Archive" {
		t.Fatalf("archive %+v", result)
	}
	back := f.act(ActionRequest{MessageID: id, Action: ActionMove, Destination: "INBOX"})
	if back.MailboxPath != "INBOX" {
		t.Fatalf("move back %+v", back)
	}
	if serverHas(f, "INBOX", "<b1@example.test>") != 1 || serverHas(f, "Archive", "<b1@example.test>") != 0 {
		t.Fatalf("server INBOX %d Archive %d", serverHas(f, "INBOX", "<b1@example.test>"), serverHas(f, "Archive", "<b1@example.test>"))
	}
	rows := f.rows(`SELECT mailbox_path, uid FROM mailbox_messages WHERE message_id = ?`, id)
	inbox := f.server.Messages("INBOX")
	if len(rows) != 1 || rows[0]["mailbox_path"] != "INBOX" || len(inbox) != 1 || rows[0]["uid"] != int64(inbox[0].UID) {
		t.Fatalf("memberships %v, server INBOX %v", rows, inbox)
	}
}

func TestArchiveCreatesArchiveOnceWhenMissing(t *testing.T) {
	boxes := []providertest.Mailbox{{Name: "INBOX", Messages: []providertest.Message{{Raw: rawMessage("<c1@example.test>", "a@example.test", "x", "x")}}},
		{Name: "Trash", SpecialUse: `\Trash`}}
	f := actionFixture(t, providertest.Options{Mailboxes: boxes}, nil)
	id := identity.CanonicalMessageID(testAccount, "<c1@example.test>")
	if result := f.act(ActionRequest{MessageID: id, Action: ActionArchive}); result.MailboxPath != "Archive" {
		t.Fatalf("result %+v", result)
	}
	if serverHas(f, "Archive", "<c1@example.test>") != 1 {
		t.Fatalf("mailboxes %v", f.server.Mailboxes())
	}
}

func TestDuplicateUIDsMoveAndDeleteEveryCopy(t *testing.T) {
	dup := rawMessage("<dup@example.test>", "d@example.test", "Twice", "Same")
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(dup, dup, rawMessage("<o@example.test>", "o@example.test", "Other", "x"))}, nil)
	id := identity.CanonicalMessageID(testAccount, "<dup@example.test>")
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX'`, id); n != 2 {
		t.Fatalf("copies = %d", n)
	}
	result := f.act(ActionRequest{MessageID: id, Action: ActionDelete})
	if result.DeleteOutcome != DeleteMovedToTrash || result.MailboxPath != "Trash" {
		t.Fatalf("result %+v", result)
	}
	if serverHas(f, "INBOX", "<dup@example.test>") != 0 || serverHas(f, "Trash", "<dup@example.test>") != 2 {
		t.Fatalf("server INBOX %d Trash %d", serverHas(f, "INBOX", "<dup@example.test>"), serverHas(f, "Trash", "<dup@example.test>"))
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX'`, id); n != 0 {
		t.Fatal("an INBOX copy stayed locally")
	}
	// A plain delete in Trash does nothing; Delete Permanently erases every copy there.
	if again := f.act(ActionRequest{MessageID: id, Action: ActionDelete, ShownIn: "Trash"}); again.DeleteOutcome != DeleteAlreadyInTrash {
		t.Fatalf("delete in trash %+v", again)
	}
	f.sync(Request{Mailboxes: []string{"Trash"}})
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'Trash' AND uid_validity > 0`, id); n != 2 {
		t.Fatalf("synced Trash copies = %d", n)
	}
	erased := f.act(ActionRequest{MessageID: id, Action: ActionDeletePermanently, ShownIn: "Trash"})
	if erased.DeleteOutcome != DeleteDeletedPermanently || !erased.Deleted {
		t.Fatalf("erase %+v", erased)
	}
	if serverHas(f, "Trash", "<dup@example.test>") != 0 {
		t.Fatal("erase left a copy on the server")
	}
	if n := f.count(`SELECT is_deleted FROM messages WHERE id = ?`, id); n != 1 {
		t.Fatal("not soft-deleted")
	}
	if n := f.count(`SELECT count(*) FROM core_changes WHERE kind = 'softDeleted'`); n != 1 {
		t.Fatalf("softDeleted changes = %d", n)
	}
}

// The copy the user acted on (ShownIn + ShownUID, Swift's actionMembership(shownIn:uid:)): with two copies under one
// Message-ID in INBOX (Purelymail's duplicate UIDs), a flag lands on the shown copy only, and a shown copy the store
// no longer has is refused instead of acting on the other one. A move still takes every copy.
func TestShownUIDNamesTheCopyActedOn(t *testing.T) {
	dup := rawMessage("<shown@example.test>", "d@example.test", "Twice", "Same")
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(dup, dup)}, nil)
	id := identity.CanonicalMessageID(testAccount, "<shown@example.test>")
	uids := f.rows(`SELECT uid FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX' ORDER BY uid`, id)
	if len(uids) != 2 {
		t.Fatalf("copies = %d", len(uids))
	}
	second := uids[1]["uid"].(int64)
	flags := func() map[uint32]bool {
		out := map[uint32]bool{}
		for _, m := range f.server.Messages("INBOX") {
			out[m.UID] = slices.Contains(m.Flags, `\Flagged`)
		}
		return out
	}
	f.act(ActionRequest{MessageID: id, Action: ActionFlag, ShownIn: "INBOX", ShownUID: &second})
	if got := flags(); !got[uint32(second)] || got[uint32(uids[0]["uid"].(int64))] {
		t.Fatalf("flags by UID %v: the shown copy (UID %d) only", got, second)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND lower(flags) LIKE '%flagged%'`, id); n != 1 {
		t.Fatalf("flagged copies in the store = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND uid = ? AND lower(flags) LIKE '%flagged%'`, id, second); n != 1 {
		t.Fatal("the shown copy isn't the flagged one in the store")
	}
	gone := int64(99)
	if _, err := f.engine.PerformAction(context.Background(), ActionRequest{AccountID: testAccount, MessageID: id, Action: ActionArchive,
		ShownIn: "INBOX", ShownUID: &gone}); err == nil || !strings.Contains(err.Error(), "no longer in INBOX") {
		t.Fatalf("a copy that's gone: %v", err)
	}
	if serverHas(f, "INBOX", "<shown@example.test>") != 2 {
		t.Fatal("the refused action moved a copy")
	}
	moved := f.act(ActionRequest{MessageID: id, Action: ActionArchive, ShownIn: "INBOX", ShownUID: &second})
	if moved.MailboxPath != "Archive" || serverHas(f, "INBOX", "<shown@example.test>") != 0 || serverHas(f, "Archive", "<shown@example.test>") != 2 {
		t.Fatalf("archive %+v: INBOX %d Archive %d", moved, serverHas(f, "INBOX", "<shown@example.test>"), serverHas(f, "Archive", "<shown@example.test>"))
	}
}

func TestDeletePermanentlyOutsideTrashIsRefused(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<p@example.test>", "a@example.test", "x", "x"))}, nil)
	_, err := f.engine.PerformAction(context.Background(), ActionRequest{AccountID: testAccount, MessageID: identity.CanonicalMessageID(testAccount, "<p@example.test>"), Action: ActionDeletePermanently})
	var refusal *sqlite.ActionRefusal
	if !errors.As(err, &refusal) || refusal.Message != permanentOutsideTrashText {
		t.Fatalf("err %v", err)
	}
	if serverHas(f, "INBOX", "<p@example.test>") != 1 {
		t.Fatal("the message went")
	}
}

func TestJunkAndNotJunkAreMoves(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<j@example.test>", "spam@example.test", "Buy", "x"))}, nil)
	id := identity.CanonicalMessageID(testAccount, "<j@example.test>")
	if result := f.act(ActionRequest{MessageID: id, Action: ActionMarkAsJunk}); result.MailboxPath != "Junk" {
		t.Fatalf("junk %+v", result)
	}
	if serverHas(f, "Junk", "<j@example.test>") != 1 {
		t.Fatal("not in Junk")
	}
	f.sync(Request{Mailboxes: []string{"Junk"}}) // the user opens Junk: its copy gets the server's key
	if result := f.act(ActionRequest{MessageID: id, Action: ActionMarkNotJunk, ShownIn: "Junk"}); result.MailboxPath != "INBOX" {
		t.Fatalf("not junk %+v", result)
	}
	if serverHas(f, "INBOX", "<j@example.test>") != 1 {
		t.Fatal("not back in INBOX")
	}
	_, err := f.engine.PerformAction(context.Background(), ActionRequest{AccountID: testAccount, MessageID: id, Action: ActionMove, Destination: "Nowhere"})
	if err == nil || err.Error() != folderNotInAccountMessage {
		t.Fatalf("move to an unknown folder: %v", err)
	}
	_, err = f.engine.PerformAction(context.Background(), ActionRequest{AccountID: "acc_other", MessageID: id, Action: ActionFlag})
	if !errors.Is(err, ErrWrongAccount) {
		t.Fatalf("wrong account: %v", err)
	}
}

// gmailArchiveFixture is a synced Gmail account whose one INBOX message also carries the label Work.
func gmailArchiveFixture(t *testing.T, options providertest.Options) (*fixture, string) {
	gmail := providertest.DefaultMailboxes(true)
	raw := rawMessage("<g@example.test>", "a@example.test", "Gmail", "x")
	gmail[0].Messages = []providertest.Message{{Raw: raw, Labels: []string{"Work"}}}
	gmail = append(gmail, providertest.Mailbox{Name: "Work", Messages: []providertest.Message{{Raw: raw}}})
	options.Gmail, options.GmailAllMail, options.Mailboxes = true, true, gmail
	f := newFixtureWith(t, options, func(a *accounts.Account) { a.IMAP.Host = "imap.gmail.com" })
	imapEndpoint, smtpEndpoint := f.server.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imapEndpoint, smtpEndpoint))
	f.sync(Request{})
	return f, identity.CanonicalMessageID(testAccount, "<g@example.test>")
}

// A Gmail archive from INBOX is a move to All Mail: Gmail drops \Inbox and keeps the other labels. (Dropping \Inbox
// with a STORE while INBOX is selected is answered OK and changes nothing, so the next sync brought the message back.)
func TestGmailArchiveFromInboxMovesToAllMail(t *testing.T) {
	f, id := gmailArchiveFixture(t, providertest.Options{})
	result := f.act(ActionRequest{MessageID: id, Action: ActionArchive})
	if result.MailboxPath != "[Gmail]/All Mail" {
		t.Fatalf("result %+v", result)
	}
	if !slices.ContainsFunc(f.server.Commands(), func(c string) bool { return strings.Contains(c, `UID MOVE 1 "[Gmail]/All Mail"`) }) {
		t.Fatalf("commands %v", f.server.Commands())
	}
	if serverHas(f, "INBOX", "<g@example.test>") != 0 || serverHas(f, "Work", "<g@example.test>") != 1 || serverHas(f, "[Gmail]/All Mail", "<g@example.test>") != 1 {
		t.Fatal("server state after the Gmail archive")
	}
	// The All Mail copy is stored under the server's UID (COPYUID), not a local placeholder.
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = '[Gmail]/All Mail' AND uid_validity > 0 AND uid > 0`, id); n != 1 {
		t.Fatalf("All Mail copies under a server key = %d, want 1", n)
	}
	f.sync(Request{})
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX'`, id); n != 0 {
		t.Fatal("the next sync brought the INBOX copy back")
	}
}

// A Gmail archive the server acknowledged but didn't carry out is refused and the message stays in the Inbox.
func TestGmailArchiveTheServerIgnoredIsRefused(t *testing.T) {
	f, id := gmailArchiveFixture(t, providertest.Options{MoveIgnored: true})
	if _, err := f.engine.PerformAction(context.Background(), ActionRequest{AccountID: testAccount, MessageID: id, Action: ActionArchive}); err == nil {
		t.Fatal("archive the server ignored reported done")
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX'`, id); n != 1 {
		t.Fatal("INBOX copy dropped locally")
	}
}

func TestLabelsAreLocalOnly(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<l@example.test>", "a@example.test", "x", "x"))}, nil)
	id := identity.CanonicalMessageID(testAccount, "<l@example.test>")
	ctx := context.Background()
	if err := f.store.ExecForTest(ctx, `INSERT INTO mail_labels (id, title, normalized_title, description, smart_inbox_enabled, scope_account_id, created_at, updated_at)
        VALUES ('lbl1', 'Travel', 'travel', 'Trips', 1, NULL, 0, 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetUserLabel(ctx, id, "lbl1", true); err != nil {
		t.Fatal(err)
	}
	if got := f.rows(`SELECT labels_json FROM messages WHERE id = ?`, id)[0]["labels_json"]; got != `["Travel"]` {
		t.Fatalf("labels_json %v", got)
	}
	// AI labels: a user-removed Smart Inbox label is excluded from then on.
	if kept, _, err := f.store.SetAILabels(ctx, id, []string{"lbl1"}); err != nil || len(kept) != 1 {
		t.Fatalf("SetAILabels %v %v", kept, err)
	}
	if _, err := f.store.SetUserLabel(ctx, id, "lbl1", false); err != nil {
		t.Fatal(err)
	}
	if kept, _, err := f.store.SetAILabels(ctx, id, []string{"lbl1"}); err != nil || len(kept) != 0 {
		t.Fatalf("excluded label came back: %v %v", kept, err)
	}
	if got := f.rows(`SELECT labels_json FROM messages WHERE id = ?`, id)[0]["labels_json"]; got != `[]` {
		t.Fatalf("labels_json %v", got)
	}
	confidence := 0.75
	if applied, _, err := f.store.SetClassification(ctx, sqlite.Classification{MessageID: id, Category: "updates", Enriched: true, Priority: "high", RequiresAction: true, Confidence: &confidence}); err != nil || !applied {
		t.Fatal(err)
	}
	row := f.rows(`SELECT smart_category, smart_priority, smart_requires_action, smart_confidence FROM messages WHERE id = ?`, id)[0]
	if row["smart_category"] != "updates" || row["smart_priority"] != "high" || row["smart_requires_action"] != int64(1) || row["smart_confidence"] != 0.75 {
		t.Fatalf("classification %v", row)
	}
	// Many at once: one transaction, one change row naming the applied ones; a missing message is left alone.
	changesBefore := len(f.rows(`SELECT seq FROM core_changes`))
	again := 0.5
	applied, seq, err := f.store.SetClassifications(ctx, []sqlite.Classification{
		{MessageID: "msg_none", Category: "finance"},
		{MessageID: id, Category: "finance", Enriched: true, Priority: "low", Confidence: &again},
	})
	if err != nil || !slices.Equal(applied, []string{id}) || seq <= 0 {
		t.Fatalf("SetClassifications = %v, %d, %v", applied, seq, err)
	}
	if got := len(f.rows(`SELECT seq FROM core_changes`)) - changesBefore; got != 1 {
		t.Fatalf("SetClassifications logged %d changes, want 1", got)
	}
	row = f.rows(`SELECT smart_category, smart_priority, smart_requires_action, smart_confidence FROM messages WHERE id = ?`, id)[0]
	if row["smart_category"] != "finance" || row["smart_priority"] != "low" || row["smart_requires_action"] != int64(0) || row["smart_confidence"] != 0.5 {
		t.Fatalf("batch classification %v", row)
	}
	if fresh, err := f.store.MarkAutoDone(ctx, id, "lbl1", testAccount); err != nil || !fresh {
		t.Fatal(err)
	}
	if fresh, _ := f.store.MarkAutoDone(ctx, id, "lbl1", testAccount); fresh {
		t.Fatal("auto done logged twice")
	}
	if slices.ContainsFunc(f.server.Commands(), func(c string) bool { return strings.Contains(c, "STORE") }) {
		t.Fatal("a label change reached the server")
	}
}

// The rule actions the sync recorded (P4-c) run on the server here: Skip Inbox archives, Move to Junk moves to
// Junk, Mark as Read stores \Seen.
func TestRuleActionsRunOnTheServer(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<base@example.test>", "x@example.test", "Base", "b"))}, nil)
	rule := func(id, from string, action rules.Action) rules.Rule {
		return rules.Rule{Kind: rules.RecordKind, ID: id, Name: id, IsEnabled: true, Scope: rules.Scope{Type: "allAccounts"},
			Conditions: []rules.Condition{{ID: "c-" + id, Field: "from", Operator: "emailIs", Value: from}}, Actions: []rules.Action{action}}
	}
	setRules(t, f.store, []rules.Rule{rule("skip", "news@example.test", rules.ActionSkipInbox), rule("junk", "spam@example.test", rules.ActionMoveToJunk),
		rule("read", "fyi@example.test", rules.ActionMarkAsRead)})
	f.server.Deliver("INBOX", rawMessage("<skip@example.test>", "news@example.test", "News", "x"))
	f.server.Deliver("INBOX", rawMessage("<junk@example.test>", "spam@example.test", "Spam", "x"))
	f.server.Deliver("INBOX", rawMessage("<read@example.test>", "fyi@example.test", "FYI", "x"))
	f.sync(Request{Trigger: TriggerChange})
	f.engine.RunJournal()
	if serverHas(f, "Archive", "<skip@example.test>") != 1 || serverHas(f, "INBOX", "<skip@example.test>") != 0 {
		t.Fatal("Skip Inbox didn't archive")
	}
	if serverHas(f, "Junk", "<junk@example.test>") != 1 {
		t.Fatal("Move to Junk didn't move")
	}
	if !slices.Contains(serverFlags(f, "INBOX", "<read@example.test>"), `\Seen`) {
		t.Fatal("Mark as Read didn't reach the server")
	}
	skip := identity.CanonicalMessageID(testAccount, "<skip@example.test>")
	row := f.rows(`SELECT moved_uid, released_at FROM mail_rule_message_actions WHERE message_id = ? AND action = 'skipInbox'`, skip)[0]
	if row["moved_uid"] == nil || row["released_at"] != nil {
		t.Fatalf("rule row %v", row)
	}
	if f.rows(`SELECT mailbox_path FROM messages WHERE id = ?`, skip)[0]["mailbox_path"] != "Archive" {
		t.Fatal("messages.mailbox_path after the rule move")
	}
	// Another sync queues nothing new.
	f.sync(Request{Trigger: TriggerChange})
	f.engine.RunJournal()
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE kind = 'ruleMove'`); n != 2 {
		t.Fatalf("rule moves = %d", n)
	}
}

// A crash while an action ran leaves its journal row running; the next open queues it again and the runner
// carries it out.
func TestJournalResumesAfterACrash(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<crash@example.test>", "a@example.test", "x", "x"))}, nil)
	id := identity.CanonicalMessageID(testAccount, "<crash@example.test>")
	payload := `{"accountID":"` + testAccount + `","messageID":"` + id + `","action":"archive"}`
	if _, _, err := f.store.EnqueueMutation(context.Background(), sqlite.Mutation{Kind: sqlite.MutationAction, AccountID: testAccount, MessageID: id,
		IdempotencyKey: "action:crashed", PayloadJSON: payload, State: sqlite.MutationRunning, MaxAttempts: 2}, false); err != nil {
		t.Fatal(err)
	}
	restarted := New(Config{Store: f.store, Accounts: f.accounts})
	t.Cleanup(restarted.Close)
	if err := restarted.StartJournal(context.Background()); err != nil {
		t.Fatal(err)
	}
	restarted.RunJournal()
	waitFor(t, func() bool { return serverHas(f, "Archive", "<crash@example.test>") == 1 })
	waitFor(t, func() bool {
		return f.count(`SELECT count(*) FROM core_mutations WHERE idempotency_key = 'action:crashed' AND state = 'completed'`) == 1
	})
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// DS-P1: actions on one account share a signed-in session instead of signing in once each. Twenty flags were
// twenty sign-ins; they are one. A session is not kept across a suspend, nor after the engine closes.
func TestActionsOnOneAccountShareASession(t *testing.T) {
	var raws [][]byte
	for i := range 6 {
		raws = append(raws, rawMessage(fmt.Sprintf("<share-%d@example.test>", i), "a@example.test", "Subject", "Body"))
	}
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(raws...), Condstore: true}, nil)
	before := f.server.Logins()
	for i := range 6 {
		id := identity.CanonicalMessageID(testAccount, fmt.Sprintf("<share-%d@example.test>", i))
		f.act(ActionRequest{MessageID: id, Action: ActionFlag})
	}
	if logins := f.server.Logins() - before; logins != 1 {
		t.Fatalf("6 actions signed in %d times, want once", logins)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE lower(flags) LIKE '%flagged%'`); n != 6 {
		t.Fatalf("%d of 6 messages flagged", n)
	}
	// A suspend closes the kept session: the next action signs in again.
	f.engine.Suspend()
	f.engine.Resume()
	id := identity.CanonicalMessageID(testAccount, "<share-0@example.test>")
	f.act(ActionRequest{MessageID: id, Action: ActionUnflag})
	if logins := f.server.Logins() - before; logins != 2 {
		t.Fatalf("after a suspend: %d sign-ins, want 2", logins)
	}
}

// A session whose action failed on the connection is closed, not kept for the next action.
func TestAnActionSessionThatFailedIsNotReused(t *testing.T) {
	if !reusable(nil) || !reusable(refused("gone")) || !reusable(provider.NewError(provider.TagNotFound, provider.RetryNever, 0, nil)) {
		t.Fatal("a finished or refused action must leave its session reusable")
	}
	for _, tag := range []provider.ErrorTag{provider.TagUnavailable, provider.TagClosed, provider.TagProtocol, provider.TagTLS, provider.TagAuthentication} {
		if reusable(provider.NewError(tag, provider.RetryNever, 0, nil)) {
			t.Fatalf("a session that failed with %s was kept", tag)
		}
	}
	if reusable(context.Canceled) || reusable(errors.New("anything else")) {
		t.Fatal("a session that failed for an unknown reason was kept")
	}
}

// A read of a message archived with no COPYUID (the server named no copy, or a rule moved it) reaches the server: its
// only stored copy is the archive's local placeholder, and the folder it went to isn't synced (an iPhone syncs INBOX,
// Drafts and Sent), so the seen job finds the copy by its Message-ID there. It used to fail ("membership is unavailable
// or ambiguous") at every pass, the message read on this device and unread everywhere else (#151).
func TestAReadOfAMessageArchivedWithoutACopyUIDReachesTheServer(t *testing.T) {
	f, id := gmailArchiveFixture(t, providertest.Options{NoCopyUID: true})
	f.act(ActionRequest{MessageID: id, Action: ActionArchive})
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND (uid_validity > 0 AND uid > 0)`, id); n != 0 {
		t.Fatalf("server-keyed copies after the archive = %d, want only the placeholder", n)
	}
	f.act(ActionRequest{MessageID: id, Action: ActionMarkRead})
	f.engine.RunJournal()
	if !slices.Contains(serverFlags(f, "[Gmail]/All Mail", "<g@example.test>"), `\Seen`) {
		t.Fatalf("All Mail flags %v", serverFlags(f, "[Gmail]/All Mail", "<g@example.test>"))
	}
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE kind = 'seen' AND state = 'completed'`); n != 1 {
		t.Fatalf("seen jobs completed = %d", n)
	}
	// The copy it found replaces the placeholder, so the next change to the message finds it at once.
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = '[Gmail]/All Mail' AND uid_validity > 0 AND uid > 0`, id); n != 1 {
		t.Fatalf("All Mail copies under a server key = %d, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND uid_validity = 0`, id); n != 0 {
		t.Fatal("the placeholder is left")
	}
}
