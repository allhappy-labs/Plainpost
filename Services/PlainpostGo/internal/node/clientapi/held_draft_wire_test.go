package clientapi

import (
	"bytes"
	"testing"
)

func TestHeldDraftWireRoundTripsAndChecksTheByteCount(t *testing.T) {
	logical, err := DecodeLogicalMailboxIDV1("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8")
	if err != nil {
		t.Fatal(err)
	}
	request := HeldDraftReadRequest{LogicalMailboxID: logical, DraftID: "drf_a"}
	raw, err := EncodeHeldDraftReadRequestV1(request)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, err := DecodeHeldDraftReadRequestV1(raw); err != nil || decoded != request {
		t.Fatalf("request round trip = %#v, %v", decoded, err)
	}
	held := HeldDraft{DraftID: "drf_a", Revision: "6", RFC5322: []byte("Message-ID: <drf_a@plainpost.local>\r\n\r\nHi"), BCC: []string{"hidden@example.test"}, BodyMarkdown: []byte("**Hi**")}
	raw, err = EncodeHeldDraftV1(held)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeHeldDraftV1(raw)
	if err != nil || decoded.Revision != "6" || !bytes.Equal(decoded.RFC5322, held.RFC5322) || len(decoded.BCC) != 1 || string(decoded.BodyMarkdown) != "**Hi**" {
		t.Fatalf("result round trip = %#v, %v", decoded, err)
	}
	older := held
	older.BodyMarkdown = nil
	raw, err = EncodeHeldDraftV1(older)
	if err != nil || bytes.Contains(raw, []byte("bodyMarkdown")) {
		t.Fatalf("a draft an older client saved = %s, %v", raw, err)
	}
	if decoded, err := DecodeHeldDraftV1(raw); err != nil || decoded.BodyMarkdown != nil {
		t.Fatalf("older round trip = %#v, %v", decoded, err)
	}
	tooBig := held
	tooBig.BodyMarkdown = bytes.Repeat([]byte("a"), maxRFC5322Bytes-len(held.RFC5322)+1)
	if _, err := EncodeHeldDraftV1(tooBig); err == nil {
		t.Fatal("a held draft over the cap was encoded")
	}
	if _, err := EncodeHeldDraftV1(HeldDraft{DraftID: "drf_a", Revision: "6"}); err == nil {
		t.Fatal("an empty composition was encoded")
	}
}
