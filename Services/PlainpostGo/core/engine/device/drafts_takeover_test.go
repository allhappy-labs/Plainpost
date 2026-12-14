package device

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// continuing is a draft whose payload names the server copy (serverDraftUID in serverDraftMailboxID) of the draft it
// continues.
func continuing(id, path string, uid uint32) sqlite.DraftRecord {
	draft := testDraft(id)
	number := int64(uid)
	draft.ServerDraftUID, draft.ServerDraftMailboxID = &number, &path
	return draft
}

// A reply continuing a draft another app (or device) left in Drafts names that copy: the save takes it over, so the
// draft's own copy replaces it and nothing of the other draft is left behind; sending a taken-over draft that never
// went up erases the copy too.
func TestSavedDraftTakesOverAnotherDraftsServerCopy(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	elsewhere := f.server.DeliverMessage("Drafts", providertest.Message{
		Raw: rawMessage("<web-draft@mail.example.test>", testEmail, "Re: x", "Half written"), Flags: []string{`\Draft`, `\Seen`}})
	sent := f.server.DeliverMessage("Drafts", providertest.Message{
		Raw: rawMessage("<web-draft-2@mail.example.test>", testEmail, "Re: x", "Also half written"), Flags: []string{`\Draft`}})
	f.sync(Request{Mailboxes: []string{"Drafts"}})

	draft := continuing("drf_continued", "Drafts", elsewhere)
	if _, _, err := f.store.SaveDraft(ctx, draft, nil); err != nil {
		t.Fatal(err)
	}
	if adopted, found, _ := f.store.ServerDraftOf(ctx, draft.ID); !found || adopted.UID != int64(elsewhere) || adopted.MailboxPath != "Drafts" {
		t.Fatalf("taken over: %+v %v", adopted, found)
	}
	if _, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID}); err != nil {
		t.Fatal(err)
	}
	f.engine.RunJournal()
	if serverHas(f, "Drafts", "<web-draft@mail.example.test>") != 0 {
		t.Fatal("the other app's draft is still in Drafts")
	}
	if n := len(serverDraftCopies(f, draft.ID)); n != 1 {
		t.Fatalf("the draft's own copies = %d", n)
	}

	second := continuing("drf_continued_sent", "drafts", sent)
	hash, _, err := f.store.SaveDraft(ctx, second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.SendDraft(ctx, SendRequest{DraftID: second.ID, ExpectedHash: hash, TrustAnchorsDER: f.anchors()}); err != nil {
		t.Fatal(err)
	}
	f.engine.RunJournal()
	if serverHas(f, "Drafts", "<web-draft-2@mail.example.test>") != 0 {
		t.Fatal("the sent reply left the draft it continued in Drafts")
	}
}

// Only a free draft copy is ever taken over: a payload naming an Inbox message's UID, or a copy another draft owns
// already, records nothing, and the save goes on.
func TestSavedDraftTakesOverOnlyAFreeDraftCopy(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	inbox := f.rows(`SELECT uid FROM mailbox_messages WHERE mailbox_path = 'INBOX' LIMIT 1`)
	if len(inbox) != 1 {
		t.Fatal("no Inbox message")
	}
	notADraft := continuing("drf_not_a_draft", "INBOX", uint32(inbox[0]["uid"].(int64)))
	if _, _, err := f.store.SaveDraft(ctx, notADraft, nil); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := f.store.ServerDraftOf(ctx, notADraft.ID); found {
		t.Fatal("an Inbox message was taken over as a draft's server copy")
	}

	elsewhere := f.server.DeliverMessage("Drafts", providertest.Message{
		Raw: rawMessage("<web-draft@mail.example.test>", testEmail, "Re: x", "Half written"), Flags: []string{`\Draft`}})
	f.sync(Request{Mailboxes: []string{"Drafts"}})
	first, second := continuing("drf_first", "Drafts", elsewhere), continuing("drf_second", "Drafts", elsewhere)
	for _, draft := range []sqlite.DraftRecord{first, second} {
		if _, _, err := f.store.SaveDraft(ctx, draft, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, found, _ := f.store.ServerDraftOf(ctx, first.ID); !found {
		t.Fatal("the first draft didn't take the copy over")
	}
	if _, found, _ := f.store.ServerDraftOf(ctx, second.ID); found {
		t.Fatal("two drafts own one copy")
	}
}
