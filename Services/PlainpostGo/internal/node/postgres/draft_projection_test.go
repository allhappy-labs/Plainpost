package postgres

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestDraftProjectionValuesRoundTripFullCompositionWithoutDelimiterEncoding(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	rfc5322 := []byte("Message-ID: <draft-roundtrip@example.test>\r\n\r\nbody, with commas; and delimiters")
	digest := mail.Digest(rfc5322)
	attachmentDigest := mail.Digest([]byte("attachment bytes"))
	deletedAt := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	want := mail.Draft{
		ID: "draft-roundtrip", Revision: 4, Subject: "Subject, with delimiter", Body: "Body; with delimiter", MarkdownBody: "**body**", UpdatedAt: deletedAt.Add(-time.Minute),
		LogicalMailbox: logical,
		From:           []mail.Address{{DisplayName: "Sender, Name", Mailbox: "sender@example.test"}},
		To:             []mail.Address{{DisplayName: "Recipient; Name", Mailbox: "recipient@example.test"}},
		CC:             []mail.Address{{Mailbox: "cc@example.test"}},
		BCC:            []mail.Address{{Mailbox: "bcc@example.test"}},
		RFCMessageID:   "<draft-roundtrip@example.test>", RFC5322: rfc5322, ContentDigest: digest[:], SourceThreadID: "thread-1",
		InReplyTo: []string{"<parent,1@example.test>"}, References: []string{"<root@example.test>", "<parent,1@example.test>"},
		ProviderRef: &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "Drafts", Epoch: 2}, RawID: "raw-draft-1"},
		SyncState:   mail.DraftDeleted, DeletedAt: &deletedAt,
		Attachments: []mail.Attachment{{PartID: "1", Filename: "file,one.txt", MIME: "text/plain", Size: 16, ContentDigest: attachmentDigest[:], Hydrated: true, Disposition: mail.DispositionAttachment, ContentID: "cid-1"}},
	}
	record, err := draftRecordFor(want)
	if err != nil {
		t.Fatalf("draftRecordFor() = %v", err)
	}
	got, err := record.Draft()
	if err != nil {
		t.Fatalf("draftRecord.Draft() = %v", err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("draft round trip = %#v, want %#v", got, want)
	}
}

func TestDraftProjectionNormalizesOmittedAttachmentDispositionForStrictJSON(t *testing.T) {
	updatedAt := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	draft := mail.Draft{
		ID: "draft-default-disposition", Revision: 1, UpdatedAt: updatedAt,
		To:          []mail.Address{{Mailbox: "recipient@example.test"}},
		Attachments: []mail.Attachment{{PartID: "1", Filename: "plain.txt", MIME: "text/plain", Size: 1}},
	}
	record, err := draftRecordFor(draft)
	if err != nil {
		t.Fatalf("draftRecordFor() = %v", err)
	}
	for name, value := range map[string]string{
		"from": record.From, "cc": record.CC, "bcc": record.BCC,
		"in_reply_to": record.InReplyTo, "references": record.References,
	} {
		if value != "[]" {
			t.Fatalf("empty %s JSON = %q, want canonical array", name, value)
		}
	}
	var encoded []map[string]any
	if err := json.Unmarshal([]byte(record.Attachments), &encoded); err != nil {
		t.Fatalf("decode strict attachment JSON = %v", err)
	}
	if got, ok := encoded[0]["content_digest"].(string); !ok || got != "" {
		t.Fatalf("empty attachment digest encoding = %#v, want canonical empty base64 string", encoded[0]["content_digest"])
	}
	decoded, err := record.Draft()
	if err != nil {
		t.Fatalf("draftRecord.Draft() = %v", err)
	}
	if got := decoded.Attachments[0].Disposition; got != mail.DispositionNone {
		t.Fatalf("normalized attachment disposition = %q, want %q", got, mail.DispositionNone)
	}
}
