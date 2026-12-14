package clientapi

import (
	"bytes"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// The To and Cc headers the apps write for named recipients (DraftRenderer): a quoted name
// with a comma or an escaped quote, RFC 2047 words for non-ASCII names, folded between
// mailboxes. The Node reads the bare mailboxes for the envelope and keeps the bytes as sent.
var namedDraftRFC5322 = []byte("From: me@example.test\r\n" +
	"To: \"Doe, Jane\" <jane@example.test>, =?UTF-8?B?0J7Qu9C10L3QsA==?=\r\n <olena@example.test>\r\n" +
	"Subject: Names\r\nDate: Thu, 08 Jul 2026 20:00:00 +0000\r\nMessage-ID: <drf_named@plainpost.local>\r\n" +
	"MIME-Version: 1.0\r\nCc: \"Ann \\\"A\\\" Lee\" <ann@example.test>, =?UTF-8?B?SsO8cmdlbiBNw7xsbGVy?= <j@example.test>\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n\r\nHi")

func TestVerifiedSaveReadsNamedRecipientsAndKeepsTheBytes(t *testing.T) {
	logical := mutationVerifierMailbox(t, 92)
	destination := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Drafts", Epoch: 3}, ExpectedUIDValidity: 5}
	variant := OperationVariant{Kind: "save_draft", DraftID: "drf_named", ExpectedRevision: "0",
		RFC5322: namedDraftRFC5322, RFC5322Bytes: uint32(len(namedDraftRFC5322)), BCC: []string{"boss@example.test"}}
	verified, err := parseVerifiedDraftV1(logical, variant, destination, time.Date(2026, 10, 24, 9, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("named recipients refused: %v", err)
	}
	want := []mail.Address{{DisplayName: "Doe, Jane", Mailbox: "jane@example.test"}, {DisplayName: "Олена", Mailbox: "olena@example.test"}}
	if len(verified.Draft.To) != len(want) || verified.Draft.To[0] != want[0] || verified.Draft.To[1] != want[1] {
		t.Fatalf("To = %#v", verified.Draft.To)
	}
	wantCC := []mail.Address{{DisplayName: `Ann "A" Lee`, Mailbox: "ann@example.test"}, {DisplayName: "Jürgen Müller", Mailbox: "j@example.test"}}
	if len(verified.Draft.CC) != len(wantCC) || verified.Draft.CC[0] != wantCC[0] || verified.Draft.CC[1] != wantCC[1] {
		t.Fatalf("CC = %#v", verified.Draft.CC)
	}
	if !bytes.Equal(verified.Draft.RFC5322, namedDraftRFC5322) {
		t.Fatal("the signed bytes were rewritten")
	}
}
