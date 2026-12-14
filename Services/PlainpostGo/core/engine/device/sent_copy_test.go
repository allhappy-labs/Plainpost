package device

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/mail/compose"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The local Sent copy is the message that went out (docs/plans/2026-12-03-sent-copy-design.md): the rendered bytes,
// read by the sync's own reader and written through the sync's own row mapping, so it equals what a Sent sync stores
// for those bytes, and the server's copy then lands on it without a second row.

// sentCopyColumns are the message columns a sync and the local copy both write (the thread columns are the rule's
// over each store's set, compared once both hold the whole set, and bcc_emails is checked on its own: no header
// carries it).
const sentCopyColumns = `from_email, from_display_name, subject, preview, smart_category, labels_json, is_seen, mailbox_path,
	is_deleted, sent_at, rfc_message_id, in_reply_to, references_json, reply_to_email, to_emails, cc_emails,
	list_unsubscribe_json, auto_submitted, conversation_key`

// sentSnapshot is one message as a store holds it: its row, its body and its attachments.
func sentSnapshot(t *testing.T, db *sqlite.DB, id string) map[string]any {
	t.Helper()
	ctx := context.Background()
	rows, err := db.DumpRows(ctx, `SELECT `+sentCopyColumns+` FROM messages WHERE id = ?`, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("message %s: %d rows", id, len(rows))
	}
	body, err := db.DumpRows(ctx, `SELECT body_text, body_html FROM message_bodies WHERE message_id = ?`, id)
	if err != nil {
		t.Fatal(err)
	}
	attachments, err := db.DumpRows(ctx, `SELECT part_path, ordinal, filename, mime_type, byte_count, sha256,
		hex(payload) AS payload, content_id FROM incoming_message_attachments WHERE message_id = ? ORDER BY ordinal`, id)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"row": rows[0], "body": body, "attachments": attachments}
}

// renderCases are the drafts of Protocol/draft-render-v1's render-v1.json that render, each under an ID of its own
// (most cases share one), plus a Markdown draft with a PDF.
func renderCases(t *testing.T) []sqlite.DraftRecord {
	t.Helper()
	file, err := contracttest.Load("draft-render-v1", "render-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var drafts []sqlite.DraftRecord
	for index, c := range file.Cases {
		var in struct {
			Draft struct {
				ID             string            `json:"id"`
				From           string            `json:"from"`
				To             []string          `json:"to"`
				Cc             []string          `json:"cc"`
				Bcc            []string          `json:"bcc"`
				Subject        string            `json:"subject"`
				BodyPlain      string            `json:"bodyPlain"`
				BodyMarkdown   *string           `json:"bodyMarkdown"`
				InReplyTo      *string           `json:"inReplyTo"`
				References     []string          `json:"references"`
				RecipientNames map[string]string `json:"recipientNames"`
				Attachments    []struct {
					ID       string `json:"id"`
					Filename string `json:"filename"`
					MIMEType string `json:"mimeType"`
					Data     []byte `json:"data"`
				} `json:"attachments"`
			} `json:"draft"`
		}
		if err := json.Unmarshal(c.Input, &in); err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		d := in.Draft
		draft := sqlite.DraftRecord{ID: d.ID + "-" + strconv.Itoa(index), AccountID: testAccount, From: d.From, To: d.To, Cc: d.Cc,
			Bcc: d.Bcc, Subject: d.Subject, BodyPlain: d.BodyPlain, BodyMarkdown: d.BodyMarkdown, InReplyTo: d.InReplyTo,
			References: d.References, RecipientNames: d.RecipientNames, CreatedBy: "user"}
		for _, a := range d.Attachments {
			draft.Attachments = append(draft.Attachments, sqlite.DraftAttachment{ID: a.ID, Filename: a.Filename, MIMEType: a.MIMEType, Data: a.Data})
		}
		if _, err := compose.Render(ComposeDraft(draft), compose.DateHeader(sentCopyTime)); err != nil {
			continue // a case that pins a refusal
		}
		if c.ID == "attachment-control-char-filename" {
			// The fixture server's BODYSTRUCTURE writes the RFC 2231 name decoded, a raw tab inside a quoted string,
			// which the IMAP reader refuses; a real server sends the parameter as the message has it.
			continue
		}
		if !isASCII(draft.ID) {
			// The reader refuses a Message-ID with non-ASCII letters, so a sync files such a message by its coordinate;
			// the local copy keeps the draft's (SentCopy).
			continue
		}
		drafts = append(drafts, draft)
	}
	if len(drafts) < 50 {
		t.Fatalf("only %d render cases render", len(drafts))
	}
	return append(drafts, markdownWithPDF("drf_markdown_pdf", []byte("%PDF-1.7\n1 0 obj << >> endobj\ntrailer\n%%EOF\n")))
}

var sentCopyTime = time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)

func isASCII(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] >= 0x80 {
			return false
		}
	}
	return true
}

func markdownWithPDF(id string, pdf []byte) sqlite.DraftRecord {
	markdown := "**Hello** there,\n\nThe [report](https://example.test/r) is attached:\n\n- one\n- two"
	return sqlite.DraftRecord{ID: id, AccountID: testAccount, From: testEmail,
		To: []string{"friend@example.test"}, Cc: []string{"boss@example.test"}, Bcc: []string{"hidden@example.test"},
		Subject: "Report", BodyPlain: compose.MarkdownPlainText(markdown), BodyMarkdown: &markdown, CreatedBy: "user",
		RecipientNames: map[string]string{"friend@example.test": "Friend Person"},
		Attachments:    []sqlite.DraftAttachment{{ID: "a1", Filename: "report.pdf", MIMEType: "application/pdf", Data: pdf}}}
}

func renderedAt(t *testing.T, draft sqlite.DraftRecord, at time.Time) []byte {
	t.Helper()
	message, err := compose.Render(ComposeDraft(draft), compose.DateHeader(at))
	if err != nil {
		t.Fatalf("%s: %v", draft.ID, err)
	}
	return message.Bytes()
}

// bccAddresses are the draft's Bcc as the copy records them: the addresses.
func bccAddresses(draft sqlite.DraftRecord) string {
	var out []string
	for _, b := range draft.Bcc {
		out = append(out, compose.Parts(strings.TrimSpace(b)).Address)
	}
	return strings.Join(out, "\n")
}

// (a) For every draft the renderer renders, the copy RecordSent writes from the sent bytes is what a Sent sync of the
// same bytes stores (row, body and attachments), and it also carries the draft's Bcc.
func TestSentCopyIsWhatASyncOfTheSameBytesStores(t *testing.T) {
	drafts := renderCases(t)
	var sent []providertest.Message
	for _, draft := range drafts {
		sent = append(sent, providertest.Message{Raw: renderedAt(t, draft, sentCopyTime), Flags: []string{`\Seen`}, InternalDate: sentCopyTime})
	}
	synced := newFixture(t, defaultMailboxes(nil, sent))
	synced.sync(Request{Mailboxes: []string{"Sent"}})

	ctx := context.Background()
	local, err := sqlite.Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = local.Close() })
	for _, draft := range drafts {
		copy, err := SentCopy(draft, renderedAt(t, draft, sentCopyTime), sentCopyTime)
		if err != nil {
			t.Fatalf("%s: %v", draft.ID, err)
		}
		id := identity.DirectSentMessageID(testAccount, draft.ID)
		if _, err := local.RecordSent(ctx, sqlite.SentRecord{Draft: draft, Copy: copy, MessageID: id, SentMailbox: "Sent"}, sentCopyTime); err != nil {
			t.Fatalf("%s: %v", draft.ID, err)
		}
		want, got := sentSnapshot(t, synced.store, id), sentSnapshot(t, local, id)
		if !reflect.DeepEqual(got, want) {
			g, _ := json.MarshalIndent(got, "", "  ")
			w, _ := json.MarshalIndent(want, "", "  ")
			t.Errorf("%s: the local copy\n%s\nthe synced copy\n%s", draft.ID, g, w)
			continue
		}
		bcc, err := local.DumpRows(ctx, `SELECT COALESCE(bcc_emails, '') AS bcc FROM messages WHERE id = ?`, id)
		if err != nil {
			t.Fatal(err)
		}
		if bcc[0]["bcc"] != bccAddresses(draft) {
			t.Fatalf("%s: Bcc %q, want %q", draft.ID, bcc[0]["bcc"], bccAddresses(draft))
		}
	}
	// With the whole set in both stores, each message is in the same conversation either way.
	const threadColumns = `SELECT id, thread_id, header_thread_id, provider_thread_id FROM messages ORDER BY id`
	want, err := synced.store.DumpRows(ctx, threadColumns)
	if err != nil {
		t.Fatal(err)
	}
	got, err := local.DumpRows(ctx, threadColumns)
	if err != nil {
		t.Fatal(err)
	}
	wanted := map[any]map[string]any{}
	for _, row := range want {
		wanted[row["id"]] = row
	}
	for _, row := range got {
		if !reflect.DeepEqual(row, wanted[row["id"]]) {
			t.Errorf("threads: local %v, synced %v", row, wanted[row["id"]])
		}
	}
}

// sendAndCheck sends draft through engine and answers its local copy's ID.
func sendAndCheck(t *testing.T, f *fixture, engine *Engine, draft sqlite.DraftRecord) (SendResult, string) {
	t.Helper()
	ctx := context.Background()
	hash, _, err := f.store.SaveDraft(ctx, draft, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := engine.SendDraft(ctx, SendRequest{DraftID: draft.ID, ExpectedHash: hash, TrustAnchorsDER: f.anchors()})
	if err != nil {
		t.Fatal(err)
	}
	return result, identity.DirectSentMessageID(testAccount, draft.ID)
}

// The copy right after the send has the HTML body, the recipients with the Bcc, the From the message went out with
// (a draft's From is the bare address) and the attachment with its bytes.
func checkFullCopy(t *testing.T, f *fixture, id string, draft sqlite.DraftRecord, pdf []byte) {
	t.Helper()
	row := f.rows(`SELECT m.from_display_name, m.to_emails, m.cc_emails, m.bcc_emails, m.labels_json, m.is_seen, m.mailbox_path,
		b.body_html FROM messages m JOIN message_bodies b ON b.message_id = m.id WHERE m.id = ?`, id)
	if len(row) != 1 {
		t.Fatalf("no local copy %s", id)
	}
	r := row[0]
	html, _ := r["body_html"].(string)
	if r["from_display_name"] != nil || r["to_emails"] != "friend@example.test" || r["cc_emails"] != "boss@example.test" ||
		r["bcc_emails"] != "hidden@example.test" || r["labels_json"] != "[]" || r["is_seen"] != int64(1) || r["mailbox_path"] != "Sent" ||
		!strings.Contains(html, "<strong>Hello</strong>") {
		t.Fatalf("copy %v", r)
	}
	attachments := f.rows(`SELECT filename, mime_type, hex(payload) AS payload FROM incoming_message_attachments WHERE message_id = ?`, id)
	if len(attachments) != 1 || attachments[0]["filename"] != "report.pdf" || attachments[0]["mime_type"] != "application/pdf" ||
		attachments[0]["payload"] != strings.ToUpper(hex.EncodeToString(pdf)) {
		t.Fatalf("attachments %v", attachments)
	}
}

// (b, c) The APPEND's APPENDUID binds the local copy to the server's copy, and the Sent sync after the send (and any
// later one) leaves one message row with one Sent membership; an attachment above the lazy-download size keeps its
// bytes through the sync.
func TestSentCopyIsBoundToTheServersCopyAndASyncKeepsOneMessage(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	pdf := bytes.Repeat([]byte("%PDF big "), (LazyAttachmentBytes+4096)/9)
	draft := markdownWithPDF("drf_bound", pdf)
	result, id := sendAndCheck(t, f, f.engine, draft)
	if !result.RemoteSentCopyAppended || result.MessageID != id {
		t.Fatalf("result %+v", result)
	}
	checkFullCopy(t, f, id, draft, pdf)
	validity := f.server.UIDValidity("Sent")
	server := f.server.Messages("Sent")
	if len(server) != 1 {
		t.Fatalf("server Sent has %d", len(server))
	}
	memberships := f.rows(`SELECT uid_validity, uid FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'Sent'`, id)
	if len(memberships) != 1 || memberships[0]["uid_validity"] != int64(validity) || memberships[0]["uid"] != int64(server[0].UID) {
		t.Fatalf("membership %v, want %d/%d", memberships, validity, server[0].UID)
	}
	f.engine.WaitContinuations()
	f.sync(Request{Mailboxes: []string{"Sent"}})
	if n := f.count(`SELECT count(*) FROM messages WHERE rfc_message_id = '<drf_bound@plainpost.local>'`); n != 1 {
		t.Fatalf("%d message rows", n)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ?`, id); n != 1 {
		t.Fatalf("%d memberships", n)
	}
	checkFullCopy(t, f, id, draft, pdf)
}

// (b) A server without APPENDUID: the copy keeps a local key until the Sent sync the send starts, which replaces it
// with the server's coordinate on the same row.
func TestWithoutAppendUIDTheSentSyncAfterTheSendBindsTheCopy(t *testing.T) {
	f := actionFixture(t, providertest.Options{NoAppendUID: true, Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	pdf := []byte("%PDF-1.7 small")
	draft := markdownWithPDF("drf_unbound", pdf)
	result, id := sendAndCheck(t, f, f.engine, draft)
	if !result.RemoteSentCopyAppended {
		t.Fatalf("result %+v", result)
	}
	checkFullCopy(t, f, id, draft, pdf)
	f.engine.WaitContinuations()
	memberships := f.rows(`SELECT uid_validity, uid FROM mailbox_messages WHERE message_id = ?`, id)
	if len(memberships) != 1 || memberships[0]["uid_validity"] != int64(f.server.UIDValidity("Sent")) {
		t.Fatalf("after the Sent sync: %v", memberships)
	}
	if n := f.count(`SELECT count(*) FROM messages WHERE rfc_message_id = '<drf_unbound@plainpost.local>'`); n != 1 {
		t.Fatalf("%d message rows", n)
	}
	checkFullCopy(t, f, id, draft, pdf)
}

// imapOffline is a second engine on f's store and accounts whose IMAP sessions don't open (SMTP still works): the
// Sent APPEND right after a send fails.
func imapOffline(t *testing.T, f *fixture) *Engine {
	t.Helper()
	engine := New(Config{Store: f.store, Accounts: f.accounts,
		OpenSession: func(context.Context, accounts.Account, string, bool) (provider.ProviderSession, error) {
			return nil, provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil)
		}})
	t.Cleanup(engine.Close)
	return engine
}

// (d) The Sent APPEND fails (IMAP unreachable right after SMTP took the message): the full copy shows at once, and a
// durable job APPENDs the sent bytes later, once and only once, and binds the copy. It never submits again.
func TestAFailedSentAppendIsRetriedOnceByAJob(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	offline := imapOffline(t, f)
	pdf := []byte("%PDF-1.7 offline")
	draft := markdownWithPDF("drf_offline", pdf)
	result, id := sendAndCheck(t, f, offline, draft)
	if result.RemoteSentCopyAppended {
		t.Fatalf("result %+v", result)
	}
	offline.WaitContinuations()
	checkFullCopy(t, f, id, draft, pdf)
	if n := serverHas(f, "Sent", "<drf_offline@plainpost.local>"); n != 0 {
		t.Fatalf("server Sent has %d", n)
	}
	jobs := f.rows(`SELECT state FROM core_mutations WHERE kind = ?`, sqlite.MutationSentCopy)
	if len(jobs) != 1 || jobs[0]["state"] != sqlite.MutationQueued {
		t.Fatalf("jobs %v", jobs)
	}
	ctx := context.Background()
	due := func() {
		if err := f.store.ExecForTest(ctx, `UPDATE core_mutations SET available_at = 0 WHERE kind = ? AND state = 'queued'`, sqlite.MutationSentCopy); err != nil {
			t.Fatal(err)
		}
	}
	// Still offline: the attempt fails and the row waits to be tried again.
	due()
	offline.RunJournal()
	if jobs := f.rows(`SELECT state, attempt FROM core_mutations WHERE kind = ?`, sqlite.MutationSentCopy); jobs[0]["state"] != sqlite.MutationQueued || jobs[0]["attempt"] != int64(1) {
		t.Fatalf("after an offline attempt: %v", jobs)
	}
	// Back online.
	due()
	f.engine.RunJournal()
	if n := serverHas(f, "Sent", "<drf_offline@plainpost.local>"); n != 1 {
		t.Fatalf("server Sent has %d", n)
	}
	if jobs := f.rows(`SELECT state FROM core_mutations WHERE kind = ?`, sqlite.MutationSentCopy); jobs[0]["state"] != sqlite.MutationCompleted {
		t.Fatalf("jobs %v", jobs)
	}
	server := f.server.Messages("Sent")
	// Bound to the server's copy, keeping the copy's flags and INTERNALDATE until a sync reads them.
	memberships := f.rows(`SELECT uid_validity, uid, flags, internal_date FROM mailbox_messages WHERE message_id = ?`, id)
	if len(memberships) != 1 || memberships[0]["uid_validity"] != int64(f.server.UIDValidity("Sent")) || memberships[0]["uid"] != int64(server[0].UID) ||
		memberships[0]["internal_date"] == nil || !strings.Contains(fmt.Sprint(memberships[0]["flags"]), `\seen`) {
		t.Fatalf("membership %v", memberships)
	}
	// The bytes appended are the ones that went out (SMTP's DATA ends them with a line break the APPEND doesn't need).
	submissions := f.server.Submissions()
	if len(submissions) != 1 || !bytes.Equal(bytes.TrimSuffix(submissions[0].Message, []byte("\r\n")), server[0].Raw) {
		t.Fatalf("%d submissions; the appended copy isn't the submitted message", len(submissions))
	}
	// Nothing runs it again.
	due()
	f.engine.RunJournal()
	f.sync(Request{Mailboxes: []string{"Sent"}})
	if n := serverHas(f, "Sent", "<drf_offline@plainpost.local>"); n != 1 || len(f.server.Submissions()) != 1 {
		t.Fatalf("server Sent has %d, %d submissions", n, len(f.server.Submissions()))
	}
	checkFullCopy(t, f, id, draft, pdf)
}

// (d) An APPEND whose reply was lost may have reached Sent: the job finds the server's copy by its Message-ID and
// binds the local copy to it instead of appending a second one.
func TestTheSentAppendJobFindsACopyAlreadyThere(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	offline := imapOffline(t, f)
	draft := markdownWithPDF("drf_lost_reply", []byte("%PDF lost"))
	_, id := sendAndCheck(t, f, offline, draft)
	offline.WaitContinuations()
	uid := f.server.Deliver("Sent", f.server.Submissions()[0].Message)
	if err := f.store.ExecForTest(context.Background(), `UPDATE core_mutations SET available_at = 0 WHERE kind = ?`, sqlite.MutationSentCopy); err != nil {
		t.Fatal(err)
	}
	f.engine.RunJournal()
	if n := serverHas(f, "Sent", "<drf_lost_reply@plainpost.local>"); n != 1 {
		t.Fatalf("server Sent has %d", n)
	}
	memberships := f.rows(`SELECT uid_validity, uid FROM mailbox_messages WHERE message_id = ?`, id)
	if len(memberships) != 1 || memberships[0]["uid"] != int64(uid) {
		t.Fatalf("membership %v, want UID %d", memberships, uid)
	}
}

// The approved-delivery path builds its copy the same way.
func TestApprovedDeliveryRecordsTheSentBytes(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<x@example.test>", "a@example.test", "x", "x"))}, nil)
	ctx := context.Background()
	pdf := []byte("%PDF approved")
	draft := markdownWithPDF("drf_approved", pdf)
	hash, _, err := f.store.SaveDraft(ctx, draft, nil)
	if err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"id":"srq_a","draftID":"drf_approved","requestedBy":"agent","status":"pending","requestedDraftHash":"%s","riskScore":0,"riskFlags":[],"expiresAt":815000000.5}`, hash)
	if err := f.store.ExecForTest(ctx, `INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind) VALUES ('srq_a', ?, ?, 'account')`,
		payload, testAccount); err != nil {
		t.Fatal(err)
	}
	result, err := f.engine.DeliverApprovedSend(ctx, ApprovedSend{RequestID: "srq_a", ActorID: "user", TrustAnchorsDER: f.anchors()})
	if err != nil {
		t.Fatal(err)
	}
	checkFullCopy(t, f, result.MessageID, draft, pdf)
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND uid_validity > 0`, result.MessageID); n != 1 {
		t.Fatalf("bound memberships %d", n)
	}
}

// The server's Drafts copy of a draft saved before its last edit shares the sent message's Message-ID, and so its
// row. Synced between the send and its erase, it must never replace what went out: the row keeps the sent subject
// and stays in Sent, and once the Drafts copy is erased a sync of both folders leaves the sent message alone.
func TestAStaleDraftsCopyNeverReplacesTheSentCopy(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	draft := testDraft("drf_stale")
	draft.Subject, draft.BodyPlain = "First wording", "first"
	if _, _, err := f.store.SaveDraft(ctx, draft, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID}); err != nil {
		t.Fatal(err)
	}
	draft.Subject, draft.BodyPlain = "Final wording", "final"
	hash, _, err := f.store.SaveDraft(ctx, draft, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.engine.SendDraft(ctx, SendRequest{DraftID: draft.ID, ExpectedHash: hash, TrustAnchorsDER: f.anchors()})
	if err != nil {
		t.Fatal(err)
	}
	f.engine.WaitContinuations()
	if len(serverDraftCopies(f, draft.ID)) != 1 {
		t.Fatal("the stale Drafts copy should still be on the server")
	}
	check := func(when string) {
		t.Helper()
		row := f.rows(`SELECT subject, mailbox_path FROM messages WHERE id = ?`, result.MessageID)
		if len(row) != 1 || row[0]["subject"] != "Final wording" || row[0]["mailbox_path"] != "Sent" {
			t.Fatalf("%s: row %v", when, row)
		}
		body := f.rows(`SELECT body_text FROM message_bodies WHERE message_id = ?`, result.MessageID)
		if len(body) != 1 || !strings.Contains(body[0]["body_text"].(string), "final") {
			t.Fatalf("%s: body %v", when, body)
		}
	}
	f.sync(Request{Mailboxes: []string{"Drafts"}})
	check("after a Drafts sync")
	f.engine.RunJournal()
	if len(serverDraftCopies(f, draft.ID)) != 0 {
		t.Fatal("the Drafts copy wasn't erased")
	}
	f.sync(Request{Mailboxes: []string{"Drafts", "Sent"}})
	check("after the erase")
	memberships := f.rows(`SELECT mailbox_path FROM mailbox_messages WHERE message_id = ?`, result.MessageID)
	if len(memberships) != 1 || memberships[0]["mailbox_path"] != "Sent" {
		t.Fatalf("memberships %v", memberships)
	}
}

// eventually polls cond for up to 10 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// After a send whose Sent APPEND failed, the running journal picks up the send's own rows (the APPEND's retry and
// the server draft's erase) without another action or sync waking it: the send kicks it.
func TestTheJournalRunsASendsRowsWithoutAnotherKick(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	defer func(delay time.Duration) { sentCopyRetryDelay = delay }(sentCopyRetryDelay)
	sentCopyRetryDelay = 300 * time.Millisecond
	var offline atomic.Bool
	engine := New(Config{Store: f.store, Accounts: f.accounts,
		OpenSession: func(ctx context.Context, account accounts.Account, credential string, xoauth2 bool) (provider.ProviderSession, error) {
			if offline.Load() {
				return nil, provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil)
			}
			return openSession(ctx, account, credential, xoauth2)
		}})
	t.Cleanup(engine.Close)
	draft := testDraft("drf_kick")
	if _, _, err := f.store.SaveDraft(ctx, draft, nil); err != nil {
		t.Fatal(err)
	}
	// Through the fixture's engine, so this one holds no open session when the send's APPEND opens one.
	if _, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID}); err != nil {
		t.Fatal(err)
	}
	if err := engine.StartJournal(ctx); err != nil {
		t.Fatal(err)
	}
	stored, _, _ := f.store.LoadDraft(ctx, draft.ID)
	offline.Store(true)
	result, err := engine.SendDraft(ctx, SendRequest{DraftID: draft.ID, ExpectedHash: stored.ContentHash(), TrustAnchorsDER: f.anchors()})
	offline.Store(false)
	if err != nil || result.RemoteSentCopyAppended {
		t.Fatalf("send %+v %v", result, err)
	}
	eventually(t, "the Sent APPEND's retry ran", func() bool { return serverHas(f, "Sent", "<drf_kick@plainpost.local>") == 1 })
	eventually(t, "the server draft was erased", func() bool { return len(serverDraftCopies(f, draft.ID)) == 0 })
}

// The retry is bounded: its last attempt failing ends the row (failed, its bytes dropped), and an account that
// follows its Sync Node now ends it without an APPEND (the Node owns its Sent folder).
func TestTheSentAppendRetryEnds(t *testing.T) {
	ended := func(t *testing.T, f *fixture) map[string]any {
		t.Helper()
		jobs := f.rows(`SELECT state, attempt, payload_json FROM core_mutations WHERE kind = ?`, sqlite.MutationSentCopy)
		if len(jobs) != 1 || jobs[0]["state"] != sqlite.MutationFailed || strings.Contains(jobs[0]["payload_json"].(string), `"mime"`) {
			t.Fatalf("jobs %v", jobs)
		}
		return jobs[0]
	}
	due := func(t *testing.T, f *fixture, attempt int) {
		t.Helper()
		if err := f.store.ExecForTest(context.Background(), `UPDATE core_mutations SET available_at = 0, attempt = ? WHERE kind = ?`,
			attempt, sqlite.MutationSentCopy); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("bound", func(t *testing.T) {
		f := draftFixture(t)
		offline := imapOffline(t, f)
		sendAndCheck(t, f, offline, markdownWithPDF("drf_bound_retry", []byte("%PDF")))
		due(t, f, sentCopyAttempts-1)
		offline.RunJournal()
		if job := ended(t, f); job["attempt"] != int64(sentCopyAttempts) {
			t.Fatalf("ended at attempt %v", job["attempt"])
		}
	})
	t.Run("source changed", func(t *testing.T) {
		f := draftFixture(t)
		sendAndCheck(t, f, imapOffline(t, f), markdownWithPDF("drf_moved_retry", []byte("%PDF")))
		if err := f.store.ExecForTest(context.Background(), `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id,
            provider_identity, generation, mode_changed_at) VALUES (?, 'node_backed', 'node', 'node-1', ?, 'imap:me', 3, 0)`, testAccount, strings.Repeat("a", 43)); err != nil {
			t.Fatal(err)
		}
		due(t, f, 0)
		f.engine.RunJournal()
		ended(t, f)
		if n := serverHas(f, "Sent", "<drf_moved_retry@plainpost.local>"); n != 0 || len(f.server.Submissions()) != 1 {
			t.Fatalf("server Sent has %d, %d submissions", n, len(f.server.Submissions()))
		}
	})
}
