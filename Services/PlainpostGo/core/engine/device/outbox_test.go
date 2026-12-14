package device

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

func testDraft(id string) sqlite.DraftRecord {
	return sqlite.DraftRecord{ID: id, AccountID: testAccount, From: testEmail, To: []string{"friend@example.test"}, Bcc: []string{"hidden@example.test"},
		Subject: "Hello there", BodyPlain: "Hi!\n\nSee you.", CreatedBy: "user"}
}

// withDialer re-registers the account on an accounts engine that dials through dial, and returns a device engine
// on the same store using it.
func (f *fixture) withDialer(dial func(ctx context.Context, network, address string) (net.Conn, error)) *Engine {
	f.t.Helper()
	account, _ := f.accounts.Account(testAccount)
	engine := accounts.New(accounts.Deps{Secrets: f.secrets(), DialContext: dial})
	if err := engine.Register(account); err != nil {
		f.t.Fatal(err)
	}
	device := New(Config{Store: f.store, Accounts: engine})
	f.t.Cleanup(device.Close)
	return device
}

func TestSendDraftSubmitsAppendsSentAndDeletesTheDraft(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	ctx := context.Background()
	draft := testDraft("drf_send1")
	hash, _, err := f.store.SaveDraft(ctx, draft, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM core_changes WHERE kind = 'draftSaved'`); n != 1 {
		t.Fatal("no draftSaved change")
	}
	result, err := f.engine.SendDraft(ctx, SendRequest{DraftID: draft.ID, ExpectedHash: hash, TrustAnchorsDER: f.anchors()})
	if err != nil {
		t.Fatal(err)
	}
	if result.MessageID != identity.DirectSentMessageID(testAccount, draft.ID) || !result.RemoteSentCopyAppended {
		t.Fatalf("result %+v", result)
	}
	submissions := f.server.Submissions()
	if len(submissions) != 1 || len(submissions[0].To) != 2 || bytes.Contains(submissions[0].Message, []byte("hidden@example.test")) {
		t.Fatalf("submissions %+v", submissions)
	}
	if serverHas(f, "Sent", "<drf_send1@plainpost.local>") != 1 {
		t.Fatal("no Sent copy on the server")
	}
	if state, _ := f.store.SendIntentState(ctx, draft.ID, hash); state != sqlite.SendSent {
		t.Fatalf("intent %q", state)
	}
	if _, found, _ := f.store.LoadDraft(ctx, draft.ID); found {
		t.Fatal("the draft stayed")
	}
	row := f.rows(`SELECT mailbox_path, is_seen, rfc_message_id, bcc_emails, labels_json FROM messages WHERE id = ?`, result.MessageID)[0]
	if row["mailbox_path"] != "Sent" || row["rfc_message_id"] != "<drf_send1@plainpost.local>" || row["bcc_emails"] != "hidden@example.test" || row["labels_json"] != `[]` {
		t.Fatalf("sent row %v", row)
	}
	// The APPEND named the server's copy (APPENDUID): the local copy is filed there, not under a local key.
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'Sent' AND uid_validity = ?`,
		result.MessageID, int64(f.server.UIDValidity("Sent"))); n != 1 {
		t.Fatal("no Sent membership at the server's copy")
	}
	// Sending the same (draft, hash) again is refused: it was sent.
	if _, err := f.engine.SendDraft(ctx, SendRequest{DraftID: draft.ID, ExpectedHash: hash, TrustAnchorsDER: f.anchors()}); !errors.Is(err, sqlite.ErrDraftNotFound) {
		t.Fatalf("resend: %v", err)
	}
	// The next sync's server copy replaces the local one under the same message ID.
	f.sync(Request{Mailboxes: []string{"Sent"}})
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'Sent'`, result.MessageID); n != 1 {
		t.Fatalf("Sent copies after sync = %d", n)
	}
}

// The local Sent copy reads as the sent message: filed in Sent with no "Sent" label on top (the state line showed
// both, two "Sent" chips), and with the attachments that went out, openable before Sent syncs; the server's copy
// then takes their place at the same part paths.
func TestSentCopyKeepsItsAttachmentsAndHasNoSentLabel(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	ctx := context.Background()
	draft := testDraft("drf_attached")
	draft.Attachments = []sqlite.DraftAttachment{
		{ID: "a1", Filename: "dossier.pdf", MIMEType: "application/pdf", Data: []byte("%PDF-1.7 dossier")},
		{ID: "a2", Filename: "id.jpg", MIMEType: "image/jpeg", Data: []byte("jpeg bytes")},
	}
	hash, _, err := f.store.SaveDraft(ctx, draft, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.engine.SendDraft(ctx, SendRequest{DraftID: draft.ID, ExpectedHash: hash, TrustAnchorsDER: f.anchors()})
	if err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		if row := f.rows(`SELECT labels_json FROM messages WHERE id = ?`, result.MessageID)[0]; row["labels_json"] != "[]" {
			t.Fatalf("%s: labels %v", when, row["labels_json"])
		}
		if n := f.count(`SELECT count(*) FROM message_label_assignments WHERE message_id = ?`, result.MessageID); n != 0 {
			t.Fatalf("%s: %d label assignments", when, n)
		}
		rows := f.rows(`SELECT part_path, filename, mime_type, CAST(payload AS TEXT) AS payload FROM incoming_message_attachments
            WHERE message_id = ? ORDER BY ordinal`, result.MessageID)
		if len(rows) != 2 || rows[0]["part_path"] != "2" || rows[0]["filename"] != "dossier.pdf" || rows[0]["mime_type"] != "application/pdf" ||
			rows[0]["payload"] != "%PDF-1.7 dossier" || rows[1]["part_path"] != "3" || rows[1]["filename"] != "id.jpg" || rows[1]["payload"] != "jpeg bytes" {
			t.Fatalf("%s: attachments %v", when, rows)
		}
	}
	// What went out carried both files.
	if submissions := f.server.Submissions(); len(submissions) != 1 ||
		!bytes.Contains(submissions[0].Message, []byte(`filename="dossier.pdf"`)) || !bytes.Contains(submissions[0].Message, []byte(`filename="id.jpg"`)) {
		t.Fatalf("the submission lacks the attachments")
	}
	check("the local copy")
	f.sync(Request{Mailboxes: []string{"Sent"}})
	check("after Sent synced")
}

// Gmail and Microsoft file the Sent copy themselves: no APPEND.
func TestProviderManagedSentHasNoAppend(t *testing.T) {
	if !providerFilesSent(accounts.Account{SMTP: accounts.Endpoint{Host: "smtp.gmail.com"}}) ||
		!providerFilesSent(accounts.Account{SMTP: accounts.Endpoint{Host: "SMTP.office365.com"}}) ||
		!providerFilesSent(accounts.Account{Auth: accounts.AuthOAuthMicrosoft}) ||
		providerFilesSent(accounts.Account{SMTP: accounts.Endpoint{Host: "smtp.fastmail.com"}}) {
		t.Fatal("providerFilesSent")
	}
}

// dropAfterData closes the SMTP connection once the client writes the message body (the session is TLS, so the
// first large write is the DATA content), before the server's final reply.
type dropAfterData struct {
	net.Conn
	once sync.Once
}

func (c *dropAfterData) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if len(p) > 3000 {
		c.once.Do(func() { _ = c.Conn.Close() })
	}
	return n, err
}

func TestSendDroppedAfterDataIsUncertainAndNeverResent(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	_, smtpEndpoint := f.server.Endpoints()
	smtpAddress := net.JoinHostPort(smtpEndpoint.Host, strconv.Itoa(int(smtpEndpoint.Port)))
	engine := f.withDialer(func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil || address != smtpAddress {
			return conn, err
		}
		return &dropAfterData{Conn: conn}, nil
	})
	ctx := context.Background()
	draft := testDraft("drf_uncertain")
	draft.BodyPlain = strings.Repeat("A long body line for the DATA write.\n", 300)
	hash, _, _ := f.store.SaveDraft(ctx, draft, nil)
	if _, err := engine.SendDraft(ctx, SendRequest{DraftID: draft.ID, ExpectedHash: hash, TrustAnchorsDER: f.anchors()}); !errors.Is(err, ErrSendUncertain) {
		t.Fatalf("send: %v", err)
	}
	if state, _ := f.store.SendIntentState(ctx, draft.ID, hash); state != sqlite.SendUncertain {
		t.Fatalf("intent %q", state)
	}
	var intentErr *sqlite.SendIntentError
	if _, err := f.engine.SendDraft(ctx, SendRequest{DraftID: draft.ID, ExpectedHash: hash, TrustAnchorsDER: f.anchors()}); !errors.As(err, &intentErr) || intentErr.State != sqlite.SendUncertain {
		t.Fatalf("resend: %v", err)
	}
	if _, found, _ := f.store.LoadDraft(ctx, draft.ID); !found {
		t.Fatal("an uncertain send deleted the draft")
	}
}

func TestSendRefusedBeforeDataReleasesTheIntent(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	_, smtpEndpoint := f.server.Endpoints()
	smtpAddress := net.JoinHostPort(smtpEndpoint.Host, strconv.Itoa(int(smtpEndpoint.Port)))
	engine := f.withDialer(func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == smtpAddress {
			return nil, errors.New("connection refused")
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	})
	ctx := context.Background()
	draft := testDraft("drf_unreachable")
	hash, _, _ := f.store.SaveDraft(ctx, draft, nil)
	if _, err := engine.SendDraft(ctx, SendRequest{DraftID: draft.ID, ExpectedHash: hash, TrustAnchorsDER: f.anchors()}); err == nil || errors.Is(err, ErrSendUncertain) {
		t.Fatalf("send: %v", err)
	}
	if state, _ := f.store.SendIntentState(ctx, draft.ID, hash); state != "" {
		t.Fatalf("intent kept: %q", state)
	}
	if _, err := f.engine.SendDraft(ctx, SendRequest{DraftID: draft.ID, ExpectedHash: hash, TrustAnchorsDER: f.anchors()}); err != nil {
		t.Fatalf("send again: %v", err)
	}
}

func TestApprovedDeliveryAndDeny(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	ctx := context.Background()
	draft := testDraft("drf_agent")
	hash, _, _ := f.store.SaveDraft(ctx, draft, nil)
	insert := func(id string) {
		payload := `{"id":"` + id + `","draftID":"drf_agent","requestedBy":"agent","status":"pending","requestedDraftHash":"` + hash +
			`","riskScore":0,"riskFlags":[],"expiresAt":815000000.5}`
		if err := f.store.ExecForTest(ctx, `INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind) VALUES (?, ?, ?, 'account')`,
			id, payload, testAccount); err != nil {
			t.Fatal(err)
		}
	}
	insert("srq_drf_agent")
	result, err := f.engine.DeliverApprovedSend(ctx, ApprovedSend{RequestID: "srq_drf_agent", ActorID: "user", TrustAnchorsDER: f.anchors()})
	if err != nil {
		t.Fatal(err)
	}
	if result.MessageID != identity.DirectSentMessageID(testAccount, "drf_agent") {
		t.Fatalf("result %+v", result)
	}
	request, _, _ := f.store.LoadSendRequest(ctx, "srq_drf_agent")
	if request.Status != sqlite.RequestSent || request.ApprovedDraftHash != hash {
		t.Fatalf("request %+v", request)
	}
	payload := f.rows(`SELECT payload_json FROM send_requests WHERE id = 'srq_drf_agent'`)[0]["payload_json"].(string)
	if !strings.Contains(payload, `"expiresAt":815000000.5`) || !strings.Contains(payload, `"approvedBy":"user"`) {
		t.Fatalf("payload kept Swift's members? %s", payload)
	}
	if _, found, _ := f.store.LoadDraft(ctx, draft.ID); !found {
		t.Fatal("the approval path deleted the draft")
	}
	if len(f.server.Submissions()) != 1 {
		t.Fatal("not sent")
	}
	insert("srq_deny")
	if err := f.engine.DenySend(ctx, "srq_deny", "user"); err != nil {
		t.Fatal(err)
	}
	denied, _, _ := f.store.LoadSendRequest(ctx, "srq_deny")
	if denied.Status != sqlite.RequestDenied || len(f.server.Submissions()) != 1 {
		t.Fatalf("deny %+v", denied)
	}
	if err := f.engine.DenySend(ctx, "srq_deny", "user"); err == nil {
		t.Fatal("denied twice")
	}
}

func TestCancelSendRequest(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	ctx := context.Background()
	draft := testDraft("drf_cancel")
	hash, _, _ := f.store.SaveDraft(ctx, draft, nil)
	insert := func(id, status string) {
		payload := `{"id":"` + id + `","draftID":"drf_cancel","requestedBy":"agent","status":"` + status + `","requestedDraftHash":"` + hash +
			`","riskScore":0.25,"riskFlags":["external"],"reason":"why","expiresAt":815000000.5}`
		if err := f.store.ExecForTest(ctx, `INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind) VALUES (?, ?, ?, 'account')`,
			id, payload, testAccount); err != nil {
			t.Fatal(err)
		}
	}
	insert("srq_cancel", sqlite.RequestPending)
	before := f.count(`SELECT count(*) FROM core_changes WHERE kind = 'sendRequestsChanged'`)
	if err := f.engine.CancelSendRequest(ctx, "srq_cancel"); err != nil {
		t.Fatal(err)
	}
	cancelled, _, _ := f.store.LoadSendRequest(ctx, "srq_cancel")
	if cancelled.Status != sqlite.RequestCancelled || cancelled.ApprovedDraftHash != "" {
		t.Fatalf("cancel %+v", cancelled)
	}
	payload := f.rows(`SELECT payload_json FROM send_requests WHERE id = 'srq_cancel'`)[0]["payload_json"].(string)
	for _, kept := range []string{`"expiresAt":815000000.5`, `"riskScore":0.25`, `"reason":"why"`, `"requestedBy":"agent"`} {
		if !strings.Contains(payload, kept) {
			t.Fatalf("payload lost %s: %s", kept, payload)
		}
	}
	if strings.Contains(payload, "approvedBy") {
		t.Fatalf("cancel wrote approvedBy: %s", payload)
	}
	if f.count(`SELECT count(*) FROM core_changes WHERE kind = 'sendRequestsChanged'`) != before+1 {
		t.Fatal("no sendRequestsChanged")
	}
	if len(f.server.Submissions()) != 0 {
		t.Fatal("cancel sent")
	}
	// Only a pending request cancels (isCanonicalSendTransition).
	var transition *sqlite.ErrRequestTransition
	if err := f.engine.CancelSendRequest(ctx, "srq_cancel"); !errors.As(err, &transition) {
		t.Fatalf("cancelled twice: %v", err)
	}
	for _, status := range []string{sqlite.RequestApproved, sqlite.RequestSending, sqlite.RequestSent, sqlite.RequestDenied, sqlite.RequestDeliveryUncertain} {
		insert("srq_"+status, status)
		if err := f.engine.CancelSendRequest(ctx, "srq_"+status); !errors.As(err, &transition) {
			t.Fatalf("%s cancelled: %v", status, err)
		}
		if request, _, _ := f.store.LoadSendRequest(ctx, "srq_"+status); request.Status != status {
			t.Fatalf("%s changed to %s", status, request.Status)
		}
	}
	var refusal *sqlite.ActionRefusal
	if err := f.engine.CancelSendRequest(ctx, "srq_missing"); !errors.As(err, &refusal) {
		t.Fatalf("missing: %v", err)
	}
}

func TestCrashedApprovedDeliveryIsUncertain(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	ctx := context.Background()
	if err := f.store.ExecForTest(ctx, `INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind) VALUES ('srq_c',
        '{"id":"srq_c","draftID":"d","requestedBy":"agent","status":"sending","requestedDraftHash":"h","riskScore":0,"riskFlags":[]}', ?, 'account')`, testAccount); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.EnqueueMutation(ctx, sqlite.Mutation{Kind: sqlite.MutationApprovedDelivery, AccountID: testAccount, IdempotencyKey: "approved-delivery:srq_c",
		PayloadJSON: `{"requestID":"srq_c","actorID":"user"}`, State: sqlite.MutationRunning, MaxAttempts: 1}, false); err != nil {
		t.Fatal(err)
	}
	restarted := New(Config{Store: f.store, Accounts: f.accounts})
	t.Cleanup(restarted.Close)
	if err := restarted.StartJournal(ctx); err != nil {
		t.Fatal(err)
	}
	request, _, _ := f.store.LoadSendRequest(ctx, "srq_c")
	if request.Status != sqlite.RequestDeliveryUncertain {
		t.Fatalf("request %+v", request)
	}
	time.Sleep(20 * time.Millisecond)
	if len(f.server.Submissions()) != 0 {
		t.Fatal("resent after the crash")
	}
}

func (f *fixture) anchors() [][]byte { return [][]byte{f.server.CertificateDER()} }

// A Sync Node account's approved send, which the host's mail-intent router sends (P4-f3): the claim records the
// router's operation, and only that claim's request settles, once.
func TestRoutedApprovedSendClaimAndSettle(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	ctx := context.Background()
	draft := testDraft("drf_routed")
	hash, _, _ := f.store.SaveDraft(ctx, draft, nil)
	insert := func(id, status string) {
		payload := `{"id":"` + id + `","draftID":"drf_routed","requestedBy":"agent","status":"` + status + `","requestedDraftHash":"` + hash +
			`","riskScore":0.25,"riskFlags":[],"reason":"why","expiresAt":815000000.5}`
		if err := f.store.ExecForTest(ctx, `INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind) VALUES (?, ?, ?, 'account')`,
			id, payload, testAccount); err != nil {
			t.Fatal(err)
		}
	}
	insert("srq_routed", sqlite.RequestPending)
	var refusal *sqlite.ActionRefusal
	if err := f.engine.ClaimRoutedSend(ctx, "srq_routed", "user", "other-hash", "op-1"); !errors.As(err, &refusal) {
		t.Fatalf("claim with a changed draft: %v", err)
	}
	if err := f.engine.ClaimRoutedSend(ctx, "srq_routed", "user", hash, "op-1"); err != nil {
		t.Fatal(err)
	}
	claimed, _, _ := f.store.LoadSendRequest(ctx, "srq_routed")
	if claimed.Status != sqlite.RequestSending || claimed.DeliveryOperationID != "op-1" || claimed.ApprovedDraftHash != hash {
		t.Fatalf("claim %+v", claimed)
	}
	var transition *sqlite.ErrRequestTransition
	if err := f.engine.ClaimRoutedSend(ctx, "srq_routed", "user", hash, "op-2"); !errors.As(err, &transition) {
		t.Fatalf("claimed twice: %v", err)
	}
	// Another claim's operation never moves it.
	if changed, err := f.engine.SettleRoutedSend(ctx, "srq_routed", sqlite.RequestSent, "op-other"); err != nil || changed {
		t.Fatalf("another operation settled it: %v %v", changed, err)
	}
	if changed, err := f.engine.SettleRoutedSend(ctx, "srq_routed", sqlite.RequestDeliveryUncertain, "op-1"); err != nil || !changed {
		t.Fatalf("uncertain: %v %v", changed, err)
	}
	if changed, err := f.engine.SettleRoutedSend(ctx, "srq_routed", sqlite.RequestSent, "op-1"); err != nil || !changed {
		t.Fatalf("sent: %v %v", changed, err)
	}
	if changed, _ := f.engine.SettleRoutedSend(ctx, "srq_routed", sqlite.RequestFailed, "op-1"); changed {
		t.Fatal("a sent request settled again")
	}
	sent, _, _ := f.store.LoadSendRequest(ctx, "srq_routed")
	if sent.Status != sqlite.RequestSent || sent.DeliveryOperationID != "op-1" {
		t.Fatalf("settled %+v", sent)
	}
	payload := f.rows(`SELECT payload_json FROM send_requests WHERE id = 'srq_routed'`)[0]["payload_json"].(string)
	for _, kept := range []string{`"expiresAt":815000000.5`, `"reason":"why"`, `"approvedBy":"user"`} {
		if !strings.Contains(payload, kept) {
			t.Fatalf("payload lost %s: %s", kept, payload)
		}
	}
	// A claim that didn't route (no operation): the canonical transition.
	insert("srq_unrouted", sqlite.RequestSending)
	if changed, err := f.engine.SettleRoutedSend(ctx, "srq_unrouted", sqlite.RequestDeliveryUncertain, ""); err != nil || !changed {
		t.Fatalf("unrouted uncertain: %v %v", changed, err)
	}
	if changed, err := f.engine.SettleRoutedSend(ctx, "srq_missing", sqlite.RequestSent, "op-1"); !errors.As(err, &refusal) || changed {
		t.Fatalf("missing: %v", err)
	}
	if len(f.server.Submissions()) != 0 {
		t.Fatal("the core sent a routed request itself")
	}
}

// SendDraft's expectedSourceGeneration (P6-j, decision 13): the send is decided under the account's source at that
// generation; one the account left (it joined a Node) is refused before anything is submitted, the draft and no
// intent kept, and a send at the current generation goes out.
func TestSendDraftWithAStaleExpectedGenerationIsRefused(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	ctx := context.Background()
	journal := func(op map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(op)
		if _, err := f.store.ApplyOps(ctx, sqlite.FamilyJournal, []json.RawMessage{raw}, time.Now); err != nil {
			t.Fatal(err)
		}
	}
	journal(map[string]any{"kind": "CacheAccountSetup", "accountID": testAccount, "directSource": true,
		"inbox": map[string]any{"id": "mbx_" + testAccount + "_inbox", "name": "INBOX", "path": "INBOX", "specialUse": `\Inbox`}})
	source, err := f.store.AccountDirectSource(ctx, testAccount)
	if err != nil || !source.Present {
		t.Fatalf("source = %+v, %v", source, err)
	}
	draft := testDraft("drf_fenced")
	hash, _, err := f.store.SaveDraft(ctx, draft, nil)
	if err != nil {
		t.Fatal(err)
	}
	stale := source.Generation + 1
	_, err = f.engine.SendDraft(ctx, SendRequest{DraftID: draft.ID, ExpectedHash: hash, ExpectedSourceGeneration: &stale, TrustAnchorsDER: f.anchors()})
	if !errors.Is(err, sqlite.ErrSourceChanged) {
		t.Fatalf("stale generation: %v", err)
	}
	if state, _ := f.store.SendIntentState(ctx, draft.ID, hash); state != "" || len(f.server.Submissions()) != 0 {
		t.Fatalf("intent %q, submissions %d after a refused send", state, len(f.server.Submissions()))
	}
	if _, found, _ := f.store.LoadDraft(ctx, draft.ID); !found {
		t.Fatal("the refused send lost the draft")
	}
	current := source.Generation
	if _, err := f.engine.SendDraft(ctx, SendRequest{DraftID: draft.ID, ExpectedHash: hash, ExpectedSourceGeneration: &current, TrustAnchorsDER: f.anchors()}); err != nil {
		t.Fatalf("current generation: %v", err)
	}
	if len(f.server.Submissions()) != 1 {
		t.Fatal("the send at the current generation did not go out")
	}
}
