package notification

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"unicode/utf8"

	protocol "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

const (
	hintAccount = "me-canary@example.test"
	hintFrom    = "news-canary@list.example.test"
)

func hintedProducerContent() Content {
	tokens := DeriveIdentityTokens([32]byte{1}, "message-1", "thread-1")
	return Content{MailboxToken: tokens.Mailbox, ThreadToken: tokens.Thread, MessageToken: tokens.Message, Sender: "A Sender", Subject: "A subject", Preview: "A preview", Badge: 1, Hints: ContentHints{AccountAddress: hintAccount, FromAddress: hintFrom, ListUnsubscribe: true}}
}

// preparedHintContent seals through the producer for mode and opens the result
// as the recipient would.
func preparedHintContent(t *testing.T, content Content, mode PolicyMode) (Content, []byte) {
	t.Helper()
	harness := newProducerTestHarness(t)
	harness.producer.content = producerContent{fixed: &content}
	harness.producer.policy = staticPolicy{value: MailboxPolicy{Mode: mode, Version: 1}}
	batch, err := harness.producer.prepare(context.Background(), PublicationKey{Account: harness.account, Revision: 1}, producerProjection(t, harness.account))
	if err != nil || len(batch.Envelopes) != 1 {
		t.Fatalf("prepared %d envelopes: %v", len(batch.Envelopes), err)
	}
	wire := batch.Envelopes[0].Envelope
	opened, err := OpenEnvelope(wire, harness.recipientKey, harness.nodeKey.PublicKey, harness.now)
	if err != nil {
		t.Fatal(err)
	}
	return opened.Content, wire
}

func TestContentCarriesClassifierHints(t *testing.T) {
	want := hintedProducerContent().Hints
	for _, mode := range []PolicyMode{PolicyRich, PolicySenderSubject} {
		got, _ := preparedHintContent(t, hintedProducerContent(), mode)
		if got.Hints != want {
			t.Fatalf("%s: hints=%#v want %#v", mode, got.Hints, want)
		}
	}
}

func TestGenericPolicyCarriesNoHints(t *testing.T) {
	got, wire := preparedHintContent(t, hintedProducerContent(), PolicyGeneric)
	if got.Hints != (ContentHints{}) {
		t.Fatalf("generic hints=%#v", got.Hints)
	}
	if got.Sender != "Plainpost" || got.Subject != "New mail is available." || got.Preview != "" {
		t.Fatalf("generic content moved: %#v", got)
	}
	plain := hintedProducerContent()
	plain.Hints = ContentHints{}
	bare, bareWire := preparedHintContent(t, plain, PolicyGeneric)
	if bare != got || len(bareWire) != len(wire) {
		t.Fatalf("generic is not what it was without hints: %#v / %d vs %d bytes", bare, len(bareWire), len(wire))
	}
}

func TestRefusedTextGoesGenericWithoutHints(t *testing.T) {
	content := hintedProducerContent()
	content.Subject = "bad\x00subject"
	got, _ := preparedHintContent(t, content, PolicyRich)
	if got.Hints != (ContentHints{}) || got.Subject != "New mail is available." {
		t.Fatalf("refused text: %#v", got)
	}
}

func TestHintsStayInsideTheCiphertext(t *testing.T) {
	_, wire := preparedHintContent(t, hintedProducerContent(), PolicyRich)
	header, err := ParseOpaqueHeader(wire)
	if err != nil {
		t.Fatal(err)
	}
	for _, canary := range []string{hintAccount, hintFrom, "canary"} {
		if bytes.Contains(wire, []byte(canary)) {
			t.Fatalf("%q in the clear on the wire", canary)
		}
	}
	if header.PolicyVersion != 1 {
		t.Fatalf("header moved: %#v", header)
	}
}

func TestHintsFitMaximalMessageShorteningPreviewFirst(t *testing.T) {
	address := strings.Repeat("a", 250) + "@b.c"
	for _, testCase := range []struct {
		name         string
		sender       string
		subject      string
		preview      string
		account      string
		from         string
		keepsPreview bool
		keepsSubject bool
	}{
		{"short addresses keep all the text", strings.Repeat("s", 160), strings.Repeat("j", 200), strings.Repeat("p", 240), hintAccount, hintFrom, true, true},
		{"long addresses eat the preview, then the subject", strings.Repeat("s", 160), strings.Repeat("j", 200), strings.Repeat("p", 240), address, address, false, false},
		{"multibyte text is cut on a whole character", strings.Repeat("🙂", 40), strings.Repeat("🙂", 50), strings.Repeat("👩‍👩‍👧‍👦", 9), address, address, false, false},
		{"one long address leaves the subject alone", strings.Repeat("s", 160), strings.Repeat("j", 200), strings.Repeat("p", 240), address, hintFrom, false, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			content := hintedProducerContent()
			content.Sender, content.Subject, content.Preview = testCase.sender, testCase.subject, testCase.preview
			content.Hints.AccountAddress, content.Hints.FromAddress = testCase.account, testCase.from
			got, wire := preparedHintContent(t, content, PolicyRich)
			if got.Hints != content.Hints {
				t.Fatalf("hints=%#v", got.Hints)
			}
			if got.Sender != content.Sender {
				t.Fatalf("sender shortened to %d bytes", len(got.Sender))
			}
			if (got.Preview == content.Preview) != testCase.keepsPreview || (got.Subject == content.Subject) != testCase.keepsSubject {
				t.Fatalf("preview %d bytes, subject %d bytes", len(got.Preview), len(got.Subject))
			}
			if !testCase.keepsSubject && got.Preview != "" {
				t.Fatalf("the subject was cut with %d bytes of preview left", len(got.Preview))
			}
			if got.Subject == "" || !utf8.ValidString(got.Subject) || !utf8.ValidString(got.Preview) {
				t.Fatalf("text damaged: %q %q", got.Subject, got.Preview)
			}
			if !strings.HasPrefix(content.Preview, got.Preview) || !strings.HasPrefix(content.Subject, got.Subject) {
				t.Fatal("shortening changed the text")
			}
			if limit := protocol.FixedHeaderBytes + 2 + protocol.MaxPlaintextBytes + 16 + protocol.SignatureBytes; len(wire) > limit {
				t.Fatalf("wire=%d past %d", len(wire), limit)
			}
			// Central's APNs body carries the envelope in Base64URL; its other
			// members are well under 400 bytes.
			if encoded := base64.RawURLEncoding.EncodedLen(len(wire)); encoded+400 > 4096 {
				t.Fatalf("base64 envelope=%d leaves no room in a 4096-byte APNs body", encoded)
			}
		})
	}
}

func TestHintsGiveWayWhenNoTextCanMakeRoom(t *testing.T) {
	content := hintedProducerContent()
	content.Hints.AccountAddress, content.Hints.FromAddress = strings.Repeat("a", 254), strings.Repeat("b", 254)
	content.MailboxToken, content.ThreadToken, content.MessageToken = strings.Repeat("m", 150), strings.Repeat("t", 150), strings.Repeat("x", 150)
	content.Sender = "s"
	// One character of 199 bytes, which can't be shortened.
	content.Subject = "e" + strings.Repeat("\u0301", 99)
	content.Preview = "A preview that makes too little room"
	got, _ := preparedHintContent(t, content, PolicyRich)
	if got.Hints != (ContentHints{}) {
		t.Fatalf("hints=%#v", got.Hints)
	}
	if got.Subject != content.Subject || got.Preview != content.Preview {
		t.Fatalf("hints that didn't fit still cost the text: subject %d bytes, preview %q", len(got.Subject), got.Preview)
	}
}

func TestEveryHintedEnvelopeIsOneSize(t *testing.T) {
	want := protocol.FixedHeaderBytes + 2 + protocol.MaxPlaintextBytes + 16 + protocol.SignatureBytes
	short := hintedProducerContent()
	flagOnly := hintedProducerContent()
	flagOnly.Hints = ContentHints{ListUnsubscribe: true}
	long := hintedProducerContent()
	long.Hints.AccountAddress, long.Hints.FromAddress = strings.Repeat("a", 254), strings.Repeat("b", 254)
	long.Sender, long.Subject, long.Preview = strings.Repeat("s", 160), strings.Repeat("j", 200), strings.Repeat("p", 240)
	for name, content := range map[string]Content{"short": short, "flag only": flagOnly, "long": long} {
		for _, mode := range []PolicyMode{PolicyRich, PolicySenderSubject} {
			if _, wire := preparedHintContent(t, content, mode); len(wire) != want {
				t.Fatalf("%s %s: %d bytes, want %d", name, mode, len(wire), want)
			}
		}
	}
}
