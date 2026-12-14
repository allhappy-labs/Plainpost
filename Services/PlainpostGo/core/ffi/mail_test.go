package ffi

import (
	"fmt"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
)

// P4-d2 through the ABI: sync the core's IMAP fixture, act on a message, save and send a draft through the
// fixture's SMTP, and the role and submit rules of the new requests.

func TestMailActionsAndSendThroughTheABI(t *testing.T) {
	w := newAccountWorld(t, nil)
	fixture := w.ok(w.call(`{"kind":"DebugStartIMAPFixture","username":"me@example.com","password":"pw","messageCount":5}`)).DebugIMAPFixtureStarted
	if fixture.SMTPPort == nil || fixture.CertificateDER == nil {
		t.Fatalf("fixture %+v", fixture)
	}
	w.vault.set("acc_me/imapPassword", "pw")
	w.vault.set("acc_me/smtpPassword", "pw")
	w.ok(w.call(fmt.Sprintf(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",`+
		`"servers":{"imap":{"host":%q,"port":%d,"security":"ssl"},"smtp":{"host":%q,"port":%d,"security":"startTLS"}},`+
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":"acc_me","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_me","kind":"smtpPassword"}}}`,
		fixture.Host, fixture.Port, fixture.Host, *fixture.SMTPPort)))
	w.ok(w.submit(`{"kind":"SyncNow","accountID":"acc_me"}`))

	message := spikeMessageID(t, w)
	if response := w.call(fmt.Sprintf(`{"kind":"MailboxAction","accountID":"acc_me","messageID":%q,"action":"flag"}`, message)); response.Ok ||
		response.Error.Code != api.CoreErrorCodeUnsupportedRequest {
		t.Fatalf("MailboxAction through call = %+v", response)
	}
	read := w.ok(w.submit(fmt.Sprintf(`{"kind":"MailboxAction","accountID":"acc_me","messageID":%q,"action":"markRead"}`, message))).MailboxActionResult
	if read == nil || read.Seen == nil || !*read.Seen {
		t.Fatalf("markRead = %+v", read)
	}
	archived := w.ok(w.submit(fmt.Sprintf(`{"kind":"MailboxAction","accountID":"acc_me","messageID":%q,"action":"archive"}`, message))).MailboxActionResult
	if archived.MailboxPath == nil || *archived.MailboxPath != "Archive" {
		t.Fatalf("archive = %+v", archived)
	}
	if response := w.submit(fmt.Sprintf(`{"kind":"MailboxAction","accountID":"acc_other","messageID":%q,"action":"flag"}`, message)); response.Ok ||
		response.Error.Code != api.CoreErrorCodeWrongAccount {
		t.Fatalf("wrong account = %+v", response.Error)
	}
	if response := w.submit(fmt.Sprintf(`{"kind":"MailboxAction","accountID":"acc_me","messageID":%q,"action":"deletePermanently"}`, spikeMessageID(t, w))); response.Ok ||
		response.Error.Code != api.CoreErrorCodeMailRefused || response.Error.Message != "Only a message in Trash can be deleted permanently." {
		t.Fatalf("erase outside Trash = %+v", response.Error)
	}

	draft := `{"id":"drf_abi","accountID":"acc_me","from":"me@example.com","to":["you@example.com"],"subject":"Hi","bodyPlain":"Hello","createdBy":"user","aiGenerated":false}`
	rendered := w.ok(w.call(`{"kind":"RenderDraft","draft":` + draft + `,"dateHeader":"Thu, 08 Jul 2026 20:00:00 +0000"}`)).RenderedDraft
	if rendered == nil || !strings.Contains(rendered.Headers, "Message-ID: <drf_abi@plainpost.local>") || len(rendered.EnvelopeRecipients) != 1 {
		t.Fatalf("RenderDraft = %+v", rendered)
	}
	saved := w.ok(w.call(`{"kind":"SaveDraft","draft":` + draft + `}`)).DraftSaved
	if saved == nil || len(saved.ContentHash) != 64 {
		t.Fatalf("SaveDraft = %+v", saved)
	}
	if response := w.call(`{"kind":"SaveDraft","draft":` + draft + `,"expectedHash":"` + strings.Repeat("0", 64) + `"}`); response.Ok || response.Error.Code != api.CoreErrorCodeDraftConflict {
		t.Fatalf("stale save = %+v", response.Error)
	}
	// Draft revisions (#37): the save names its revision; a save from a stale one is a local conflict naming the
	// stored revision; serverBase sets the base for keep my version.
	if saved.Revision == nil || *saved.Revision != 1 {
		t.Fatalf("SaveDraft revision = %v", saved.Revision)
	}
	edited := strings.Replace(draft, `"bodyPlain":"Hello"`, `"bodyPlain":"Hello again"`, 1)
	if again := w.ok(w.call(`{"kind":"SaveDraft","draft":` + edited + `,"baseRevision":1,"serverBase":5}`)).DraftSaved; again.Revision == nil || *again.Revision != 2 {
		t.Fatalf("edit from revision 1 = %+v", again)
	}
	stale := w.call(`{"kind":"SaveDraft","draft":` + draft + `,"baseRevision":1}`)
	if stale.Ok || stale.Error.Code != api.CoreErrorCodeDraftConflict || stale.Error.DraftConflict == nil ||
		stale.Error.DraftConflict.Location != api.DraftRevisionConflictLocationLocal || stale.Error.DraftConflict.Current != 2 {
		t.Fatalf("save from a stale revision = %+v", stale.Error)
	}
	saved = w.ok(w.call(`{"kind":"SaveDraft","draft":` + draft + `}`)).DraftSaved
	sent := w.ok(w.submit(fmt.Sprintf(`{"kind":"SendDraft","draftID":"drf_abi","expectedHash":%q,"trustAnchorsDER":[%q]}`, saved.ContentHash, *fixture.CertificateDER))).DraftSent
	if sent == nil || sent.MessageID != identity.DirectSentMessageID("acc_me", "drf_abi") || !sent.RemoteSentCopyAppended {
		t.Fatalf("SendDraft = %+v", sent)
	}
	if response := w.submit(fmt.Sprintf(`{"kind":"SendDraft","draftID":"drf_abi","expectedHash":%q}`, saved.ContentHash)); response.Ok || response.Error.Code != api.CoreErrorCodeNotFound {
		t.Fatalf("resend = %+v", response.Error)
	}
	ai := w.ok(w.call(fmt.Sprintf(`{"kind":"SetClassification","messageID":%q,"category":"updates","priority":"high","requiresAction":true,"confidence":0.5}`, message))).AiWriteResult
	if ai == nil || !ai.Applied {
		t.Fatalf("SetClassification = %+v", ai)
	}
	if done := w.ok(w.call(fmt.Sprintf(`{"kind":"MarkAutoDone","messageID":%q,"labelID":"lbl","accountID":"acc_me"}`, message))).AiWriteResult; !done.Applied {
		t.Fatal("MarkAutoDone")
	}
	if response := w.call(`{"kind":"DenySend","requestID":"srq_none","actorID":"user"}`); response.Ok || response.Error.Code != api.CoreErrorCodeMailRefused {
		t.Fatalf("DenySend unknown = %+v", response.Error)
	}
	if response := w.call(`{"kind":"CancelSendRequest","requestID":"srq_none","actorID":"user"}`); response.Ok || response.Error.Code != api.CoreErrorCodeMailRefused {
		t.Fatalf("CancelSendRequest unknown = %+v", response.Error)
	}
}

func TestReaderRendersButDoesNotWriteMail(t *testing.T) {
	handle, dir := openCore(t, nil, Host{})
	_ = handle
	events := newRecorder()
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, events.host())
	draft := `{"id":"d","accountID":"a","from":"me@example.com","to":["you@example.com"],"subject":"s","bodyPlain":"b","createdBy":"user","aiGenerated":false}`
	if response := decodeResponse(t, Call(reader, []byte(`{"request":{"kind":"RenderDraft","draft":`+draft+`}}`))); !response.Ok {
		t.Fatalf("reader RenderDraft = %+v", response.Error)
	}
	if response := decodeResponse(t, Call(reader, []byte(`{"request":{"kind":"SaveDraft","draft":`+draft+`}}`))); response.Ok || response.Error.Code != api.CoreErrorCodeForbidden {
		t.Fatalf("reader SaveDraft = %+v", response)
	}
}

// spikeMessageID is one synced INBOX message's id (the spike corpus's first message).
func spikeMessageID(t *testing.T, w *accountWorld) string {
	t.Helper()
	c := lookup(w.handle)
	if c == nil {
		t.Fatal("no core")
	}
	rows, err := c.sync.store.DumpRows(c.ctx, `SELECT message_id FROM mailbox_messages WHERE mailbox_path = 'INBOX' ORDER BY uid LIMIT 1`)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %v %v", rows, err)
	}
	return rows[0]["message_id"].(string)
}
