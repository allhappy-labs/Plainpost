package clientapi

import (
	"bytes"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

var markdownDraftRFC5322 = []byte("Message-ID: <drf_md@plainpost.local>\r\nFrom: me@example.test\r\nTo: ada@example.test\r\nSubject: Plans\r\n\r\nHi Ada")

func markdownSaveVariant(markdown []byte) OperationVariant {
	return OperationVariant{Kind: "save_draft", DraftID: "drf_md", ExpectedRevision: "0",
		RFC5322: markdownDraftRFC5322, RFC5322Bytes: uint32(len(markdownDraftRFC5322)), BodyMarkdown: markdown}
}

func TestSaveDraftCarriesTheMarkdownSourceAndStaysWithinTheCap(t *testing.T) {
	raw, err := encodeOperationVariantV1(markdownSaveVariant([]byte("**Hi** Ada")))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"bodyMarkdown":"KipIaSoqIEFkYQ","bodyMarkdownBytes":10,"draftID"`)) {
		t.Fatalf("wire = %s", raw)
	}
	if decoded, err := decodeOperationVariantV1(raw); err != nil || string(decoded.BodyMarkdown) != "**Hi** Ada" {
		t.Fatalf("decoded = %#v, %v", decoded, err)
	}

	// An older client's save carries no Markdown, and its bytes are exactly today's.
	older, err := encodeOperationVariantV1(markdownSaveVariant(nil))
	if err != nil || bytes.Contains(older, []byte("bodyMarkdown")) {
		t.Fatalf("older save = %s, %v", older, err)
	}
	if decoded, err := decodeOperationVariantV1(older); err != nil || decoded.BodyMarkdown != nil {
		t.Fatalf("older decoded = %#v, %v", decoded, err)
	}

	room := maxRFC5322Bytes - len(markdownDraftRFC5322)
	if _, err := encodeOperationVariantV1(markdownSaveVariant(bytes.Repeat([]byte("a"), room))); err != nil {
		t.Fatalf("a draft exactly at the cap was refused: %v", err)
	}
	if _, err := encodeOperationVariantV1(markdownSaveVariant(bytes.Repeat([]byte("a"), room+1))); err == nil {
		t.Fatal("Markdown pushed the draft over the cap and was accepted")
	}
	if _, err := encodeOperationVariantV1(markdownSaveVariant([]byte{0xff})); err == nil {
		t.Fatal("Markdown that isn't UTF-8 was accepted")
	}
	for name, wire := range map[string]string{
		"count without text": `{"bodyMarkdownBytes":2,"draftID":"drf_md","expectedRevision":"0","kind":"save_draft","rfc5322":"SGk","rfc5322Bytes":2}`,
		"text without count": `{"bodyMarkdown":"SGk","draftID":"drf_md","expectedRevision":"0","kind":"save_draft","rfc5322":"SGk","rfc5322Bytes":2}`,
		"wrong count":        `{"bodyMarkdown":"SGk","bodyMarkdownBytes":3,"draftID":"drf_md","expectedRevision":"0","kind":"save_draft","rfc5322":"SGk","rfc5322Bytes":2}`,
	} {
		if _, err := decodeOperationVariantV1([]byte(wire)); err == nil {
			t.Fatalf("%s: decoded", name)
		}
	}
}

func TestVerifiedSaveStoresTheMarkdownSourceOnlyWhenSent(t *testing.T) {
	logical := mutationVerifierMailbox(t, 91)
	destination := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 97}, ExpectedUIDValidity: 17}
	now := time.Date(2026, 10, 16, 9, 0, 0, 0, time.UTC)
	withMarkdown, err := parseVerifiedDraftV1(logical, markdownSaveVariant([]byte("**Hi** Ada")), destination, now)
	if err != nil || withMarkdown.Draft.MarkdownBody != "**Hi** Ada" || withMarkdown.Draft.Body != "Hi Ada" {
		t.Fatalf("verified = %#v, %v", withMarkdown.Draft, err)
	}
	older, err := parseVerifiedDraftV1(logical, markdownSaveVariant(nil), destination, now)
	if err != nil || older.Draft.MarkdownBody != "" {
		t.Fatalf("an older client's save = %#v, %v", older.Draft, err)
	}
}
