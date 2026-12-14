package device

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/sendrequest"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

func draftFixture(t *testing.T) *fixture {
	return actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
}

func serverDraftCopies(f *fixture, draftID string) []providertest.Message {
	var out []providertest.Message
	for _, m := range f.server.Messages("Drafts") {
		if bytes.Contains(m.Raw, []byte("Message-ID: <"+draftID+"@plainpost.local>")) {
			out = append(out, m)
		}
	}
	return out
}

// syncDraftToServer, as Swift: APPEND with \Draft to the \Drafts folder, the UID and folder recorded in the draft's
// payload (its content hash unchanged). A resave appends the new copy and erases the one it replaces.
func TestSyncDraftToServerAppendsAndReplaces(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	draft := testDraft("drf_server")
	hash, _, err := f.store.SaveDraft(ctx, draft, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	if err != nil {
		t.Fatal(err)
	}
	if first.Mailbox != "Drafts" || first.UID <= 0 || first.ContentHash != hash {
		t.Fatalf("result %+v", first)
	}
	copies := serverDraftCopies(f, draft.ID)
	if len(copies) != 1 || !strings.Contains(strings.Join(copies[0].Flags, " "), `\Draft`) || int64(copies[0].UID) != first.UID {
		t.Fatalf("server copies %+v", copies)
	}
	if bytes.Contains(copies[0].Raw, []byte("hidden@example.test")) {
		t.Fatal("the Bcc went into the server copy's headers")
	}
	stored, _, _ := f.store.LoadDraft(ctx, draft.ID)
	if stored.ServerDraftUID == nil || *stored.ServerDraftUID != first.UID || stored.ServerDraftMailboxID == nil || *stored.ServerDraftMailboxID != "Drafts" {
		t.Fatalf("payload %+v", stored)
	}
	if stored.ContentHash() != hash {
		t.Fatal("recording the server copy changed the content hash")
	}

	// A resave: the edited draft goes up again, and the earlier copy is erased by the journal.
	draft.BodyPlain = "Edited."
	if _, _, err := f.store.SaveDraft(ctx, draft, &hash); err != nil {
		t.Fatal(err)
	}
	second, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	if err != nil {
		t.Fatal(err)
	}
	if second.UID == first.UID {
		t.Fatal("same UID")
	}
	f.engine.RunJournal()
	copies = serverDraftCopies(f, draft.ID)
	if len(copies) != 1 || int64(copies[0].UID) != second.UID || !bytes.Contains(copies[0].Raw, []byte("Edited.")) {
		t.Fatalf("after the resave %+v", copies)
	}
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE kind = 'serverDraftErase' AND state = 'completed'`); n != 1 {
		t.Fatalf("erase jobs completed = %d", n)
	}
	// A sync reads the server copy into the Drafts mailbox (as Swift's sync does).
	f.sync(Request{Mailboxes: []string{"Drafts"}})
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'Drafts'`); n != 1 {
		t.Fatalf("Drafts memberships = %d", n)
	}
}

// Discarding a draft (DeleteDraft) and sending it (SendDraft) erase its server copy.
func TestServerDraftErasedOnDiscardAndSend(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	discard := testDraft("drf_discard")
	if _, _, err := f.store.SaveDraft(ctx, discard, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: discard.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DeleteDraft(ctx, discard.ID, nil); err != nil {
		t.Fatal(err)
	}
	f.engine.RunJournal()
	if n := len(serverDraftCopies(f, discard.ID)); n != 0 {
		t.Fatalf("discarded draft copies = %d", n)
	}

	send := testDraft("drf_sent")
	hash, _, _ := f.store.SaveDraft(ctx, send, nil)
	if _, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: send.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.SendDraft(ctx, SendRequest{DraftID: send.ID, ExpectedHash: hash, TrustAnchorsDER: f.anchors()}); err != nil {
		t.Fatal(err)
	}
	f.engine.RunJournal()
	if n := len(serverDraftCopies(f, send.ID)); n != 0 {
		t.Fatalf("sent draft copies = %d", n)
	}
	if serverHas(f, "Sent", "<drf_sent@plainpost.local>") != 1 {
		t.Fatal("the Sent copy went too")
	}
	if _, found, _ := f.store.ServerDraftOf(ctx, send.ID); found {
		t.Fatal("the server copy row stayed")
	}
}

// A copy recorded under another UIDVALIDITY (the folder was rebuilt since) is never erased: its UID may now be
// another message.
func TestServerDraftEraseNeverCrossesUIDValidity(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	draft := testDraft("drf_stale")
	if _, _, err := f.store.SaveDraft(ctx, draft, nil); err != nil {
		t.Fatal(err)
	}
	synced, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.ExecForTest(ctx, `UPDATE core_server_drafts SET uid_validity = uid_validity + 7 WHERE draft_id = ?`, draft.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DeleteDraft(ctx, draft.ID, nil); err != nil {
		t.Fatal(err)
	}
	f.engine.RunJournal()
	copies := serverDraftCopies(f, draft.ID)
	if len(copies) != 1 || int64(copies[0].UID) != synced.UID {
		t.Fatalf("copies %+v", copies)
	}
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE kind = 'serverDraftErase' AND state = 'completed'`); n != 1 {
		t.Fatal("the stale erase didn't finish")
	}
}

// A draft deleted while its copy went up: the new copy is erased, and the sync answers not found.
func TestServerDraftOfADeletedDraftIsErased(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	if _, _, err := f.store.RecordServerDraft(ctx, sqlite.ServerDraftAppend{DraftID: "drf_gone", AccountID: testAccount, MailboxPath: "Drafts", UIDValidity: 1, UID: 5}); !errors.Is(err, sqlite.ErrDraftNotFound) {
		t.Fatalf("record: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE kind = 'serverDraftErase' AND state = 'queued'`); n != 1 {
		t.Fatal("no erase queued")
	}
	if _, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: "drf_missing"}); !errors.Is(err, sqlite.ErrDraftNotFound) {
		t.Fatalf("sync: %v", err)
	}
}

var browser = sendrequest.Actor{ID: "browser-extension-user", Kind: sendrequest.ActorUser, RequestSend: true}

func browserReason() *string {
	r := "Direct reply authorized in Plainpost browser extension"
	return &r
}

func prefix(p string) *string { return &p }

// The browser reply (BrowserReplyDeliveryService.send → authorizeAndEnqueueApprovedDelivery, then the approved
// delivery job): RequestSend writes the pending request, DeliverApprovedSend under the key sends it, and a retry
// with the same key answers the receipt without sending again.
func TestBrowserReplyRequestThenDeliverIsIdempotent(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	draft := testDraft("drf_browser_1")
	draft.CreatedBy = browser.ID
	hash, _, _ := f.store.SaveDraft(ctx, draft, nil)
	command := SendRequestCommand{DraftID: draft.ID, ExpectedHash: &hash, Actor: browser, Reason: browserReason(),
		IdempotencyKey: "browser-send:k1", RequiredDraftIDPrefix: prefix("drf_browser_")}
	first, err := f.engine.RequestSend(ctx, command)
	if err != nil {
		t.Fatal(err)
	}
	if first.Receipt != nil || first.Request.ID != "srq_drf_browser_1" || first.Request.Status != sqlite.RequestPending ||
		first.Request.RiskScore != 15 || first.Request.RiskFlags[0] != sendrequest.FlagBCCPresent {
		t.Fatalf("request %+v", first)
	}
	payload := f.rows(`SELECT payload_json, owner_account_id, ownership_kind FROM send_requests WHERE id = 'srq_drf_browser_1'`)[0]
	if !strings.Contains(payload["payload_json"].(string), `"reason":"Direct reply authorized in Plainpost browser extension"`) ||
		payload["owner_account_id"] != testAccount || payload["ownership_kind"] != "account" {
		t.Fatalf("row %v", payload)
	}
	if _, err := f.engine.DeliverApprovedSend(ctx, ApprovedSend{RequestID: first.Request.ID, ActorID: browser.ID, IdempotencyKey: "browser-send:k1",
		TrustAnchorsDER: f.anchors()}); err != nil {
		t.Fatal(err)
	}
	// The retry finds the completed delivery while the request says sent: a receipt, nothing written or sent.
	again, err := f.engine.RequestSend(ctx, command)
	if err != nil {
		t.Fatal(err)
	}
	if again.Receipt == nil || again.Receipt.State != sqlite.MutationCompleted || again.Request.Status != sqlite.RequestSent {
		t.Fatalf("retry %+v", again)
	}
	if len(f.server.Submissions()) != 1 {
		t.Fatal("sent twice")
	}
	// Delivering under the key again is refused; a new key over the sent request is refused too (Swift's texts).
	if _, err := f.engine.DeliverApprovedSend(ctx, ApprovedSend{RequestID: first.Request.ID, ActorID: browser.ID, IdempotencyKey: "browser-send:k1"}); err == nil {
		t.Fatal("delivered twice under one key")
	}
	command.IdempotencyKey = "browser-send:k2"
	again, err = f.engine.RequestSend(ctx, command)
	if err != nil || again.Receipt == nil {
		t.Fatalf("a new key over the sent request: %+v %v", again, err)
	}
	var refusal *sqlite.ActionRefusal
	if _, err := f.engine.RequestSend(ctx, SendRequestCommand{DraftID: draft.ID, Actor: browser}); !errors.As(err, &refusal) || refusal.Message != sqlite.SendRequestInProgressMessage {
		t.Fatalf("re-request: %v", err)
	}
	if len(f.server.Submissions()) != 1 {
		t.Fatal("sent twice")
	}
}

// The key belongs to one delivery; another client's draft, a changed draft and a missing permission are refused.
func TestRequestSendRefusals(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	draft := testDraft("drf_browser_2")
	draft.CreatedBy = browser.ID
	hash, _, _ := f.store.SaveDraft(ctx, draft, nil)
	other := testDraft("drf_browser_3")
	other.CreatedBy = browser.ID
	otherHash, _, _ := f.store.SaveDraft(ctx, other, nil)
	mine := testDraft("drf_mine")
	mineHash, _, _ := f.store.SaveDraft(ctx, mine, nil)

	if _, err := f.engine.RequestSend(ctx, SendRequestCommand{DraftID: mine.ID, ExpectedHash: &mineHash, Actor: browser, IdempotencyKey: "browser-send:x",
		RequiredDraftIDPrefix: prefix("drf_browser_")}); !errors.Is(err, sqlite.ErrDraftAccessDenied) {
		t.Fatalf("another client's draft: %v", err)
	}
	stale := strings.Repeat("0", 64)
	if _, err := f.engine.RequestSend(ctx, SendRequestCommand{DraftID: draft.ID, ExpectedHash: &stale, Actor: browser}); !errors.Is(err, sqlite.ErrDraftConflict) {
		t.Fatalf("stale hash: %v", err)
	}
	if _, err := f.engine.RequestSend(ctx, SendRequestCommand{DraftID: draft.ID, Actor: sendrequest.Actor{ID: "agent", Kind: sendrequest.ActorMCPAgent}}); !errors.Is(err, sendrequest.ErrPermissionDenied) {
		t.Fatalf("no permission: %v", err)
	}
	// A key used for one request can't answer another.
	if _, err := f.engine.RequestSend(ctx, SendRequestCommand{DraftID: draft.ID, ExpectedHash: &hash, Actor: browser, IdempotencyKey: "browser-send:shared"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.DeliverApprovedSend(ctx, ApprovedSend{RequestID: "srq_drf_browser_2", ActorID: browser.ID, IdempotencyKey: "browser-send:shared",
		TrustAnchorsDER: f.anchors()}); err != nil {
		t.Fatal(err)
	}
	var refusal *sqlite.ActionRefusal
	if _, err := f.engine.RequestSend(ctx, SendRequestCommand{DraftID: other.ID, ExpectedHash: &otherHash, Actor: browser, IdempotencyKey: "browser-send:shared"}); !errors.As(err, &refusal) ||
		!strings.Contains(refusal.Message, "different delivery") {
		t.Fatalf("shared key: %v", err)
	}
}

// An agent's request is pending until approved; asking again replaces it (a new expiry, the same ID); an uncertain
// delivery blocks any new request, whatever key it ran under.
func TestRequestSendReplacesPendingAndRefusesAfterUncertain(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	draft := testDraft("drf_agent2")
	draft.AIGenerated = true
	f.store.SaveDraft(ctx, draft, nil)
	agent := sendrequest.Actor{ID: "claude", Kind: sendrequest.ActorMCPAgent, RequestSend: true}
	first, err := f.engine.RequestSend(ctx, SendRequestCommand{DraftID: draft.ID, Actor: agent})
	if err != nil {
		t.Fatal(err)
	}
	if first.Request.RiskScore != 45 || len(first.Request.RiskFlags) != 3 {
		t.Fatalf("request %+v", first.Request)
	}
	if _, err := f.engine.RequestSend(ctx, SendRequestCommand{DraftID: draft.ID, Actor: agent}); err != nil {
		t.Fatalf("replacing a pending request: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM send_requests`); n != 1 {
		t.Fatalf("requests = %d", n)
	}
	if _, _, err := f.store.EnqueueMutation(ctx, sqlite.Mutation{Kind: sqlite.MutationApprovedDelivery, AccountID: testAccount, IdempotencyKey: "browser-send:old",
		PayloadJSON: `{"requestID":"srq_drf_agent2","actorID":"someone"}`, State: sqlite.MutationUncertain, MaxAttempts: 1}, false); err != nil {
		t.Fatal(err)
	}
	var refusal *sqlite.ActionRefusal
	if _, err := f.engine.RequestSend(ctx, SendRequestCommand{DraftID: draft.ID, Actor: agent}); !errors.As(err, &refusal) || refusal.Message != sqlite.SendRequestPossiblySentMessage {
		t.Fatalf("after uncertain: %v", err)
	}
}

// P6-e on the router's Direct route (decision 7): a draft save decided under one source generation is refused,
// before the append, when the account's source moved on (fallback → node → fallback), and the copy is recorded only
// while the source is still at that generation.
func TestSyncDraftToServerIsFencedByTheExpectedSourceGeneration(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	if err := f.store.ExecForTest(ctx, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id,
        provider_identity, generation, mode_changed_at) VALUES (?, 'node_backed', 'fallback', 'node-1', ?, 'imap:me', 3, 0)`, testAccount, strings.Repeat("a", 43)); err != nil {
		t.Fatal(err)
	}
	draft := testDraft("drf_fenced")
	if _, _, err := f.store.SaveDraft(ctx, draft, nil); err != nil {
		t.Fatal(err)
	}
	stale := int64(1)
	if _, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID, ExpectedSourceGeneration: &stale}); !errors.Is(err, sqlite.ErrSourceChanged) {
		t.Fatalf("stale generation: %v, want ErrSourceChanged", err)
	}
	if copies := serverDraftCopies(f, draft.ID); len(copies) != 0 {
		t.Fatalf("a stale save reached the server: %d copies", len(copies))
	}
	// The recording transaction checks the fence too: nothing recorded under another generation.
	if _, _, err := f.store.RecordServerDraft(ctx, sqlite.ServerDraftAppend{DraftID: draft.ID, AccountID: testAccount, MailboxPath: "Drafts",
		UIDValidity: 1, UID: 9, Fence: &sqlite.SourceFence{AccountID: testAccount, Generation: stale}}); !errors.Is(err, sqlite.ErrSourceChanged) {
		t.Fatalf("fenced record: %v, want ErrSourceChanged", err)
	}
	if stored, _, _ := f.store.LoadDraft(ctx, draft.ID); stored.ServerDraftUID != nil {
		t.Fatalf("a fenced-out copy was recorded: %+v", stored)
	}
	current := int64(3)
	result, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID, ExpectedSourceGeneration: &current})
	if err != nil {
		t.Fatal(err)
	}
	if copies := serverDraftCopies(f, draft.ID); len(copies) != 1 || int64(copies[0].UID) != result.UID {
		t.Fatalf("the current generation's save: %+v", copies)
	}
}
