package clientapi

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
)

// The message family carries a message's List-Unsubscribe headers (0082) to
// devices, as explicit nulls when the message has none.
func TestMessageCarriesListUnsubscribe(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000071")
	logical := clientMailbox(t, 71)
	withHeaders := clientProjectionMessage("news", time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC), logical)
	withHeaders.Message.ListUnsubscribe = "<mailto:leave@lists.example.test>, <https://lists.example.test/u?id=42>"
	withHeaders.Message.ListUnsubscribePost = "List-Unsubscribe=One-Click"
	store := &clientProjectionStoreFake{messages: map[string]projectionMessage{
		principal.AccountID.String() + "/news":  withHeaders,
		principal.AccountID.String() + "/plain": clientProjectionMessage("plain", time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC), logical),
	}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(71)}, &clientAttachmentIssuer{})

	result, err := service.Message(context.Background(), principal, MessageRequest{MessageID: "news"})
	if err != nil || result == nil {
		t.Fatalf("Message() = %#v, %v", result, err)
	}
	if result.Message.ListUnsubscribe == nil || *result.Message.ListUnsubscribe != withHeaders.Message.ListUnsubscribe ||
		result.Message.ListUnsubscribePost == nil || *result.Message.ListUnsubscribePost != "List-Unsubscribe=One-Click" {
		t.Fatalf("message = %#v", result.Message)
	}
	encoded, err := EncodeMessageResultV1(*result)
	if err != nil || !bytes.Contains(encoded, []byte(`"listUnsubscribe":"<mailto:leave@lists.example.test>, <https://lists.example.test/u?id=42>","listUnsubscribePost":"List-Unsubscribe=One-Click","receivedAt"`)) {
		t.Fatalf("encoded = %s, %v", encoded, err)
	}
	decoded, err := DecodeMessageResultV1(encoded)
	if err != nil || *decoded.Message.ListUnsubscribe != withHeaders.Message.ListUnsubscribe {
		t.Fatalf("decoded = %#v, %v", decoded, err)
	}

	plain, err := service.Message(context.Background(), principal, MessageRequest{MessageID: "plain"})
	if err != nil || plain == nil || plain.Message.ListUnsubscribe != nil || plain.Message.ListUnsubscribePost != nil {
		t.Fatalf("plain = %#v, %v", plain, err)
	}
	encoded, err = EncodeMessageResultV1(*plain)
	if err != nil || !bytes.Contains(encoded, []byte(`"listUnsubscribe":null,"listUnsubscribePost":null`)) {
		t.Fatalf("plain encoded = %s, %v", encoded, err)
	}
	// Strict: a message without the members is not canonical.
	stripped := bytes.Replace(encoded, []byte(`"listUnsubscribe":null,"listUnsubscribePost":null,`), nil, 1)
	if _, err := DecodeMessageResultV1(stripped); err == nil {
		t.Fatal("a message without listUnsubscribe decoded")
	}
}

func TestMessageRefusesAnEmptyOrOversizedListUnsubscribe(t *testing.T) {
	empty, long := "", strings.Repeat("a", mail.MaxListUnsubscribeBytes+1)
	for _, value := range []*string{&empty, &long} {
		message := Message{Attachments: []Attachment{}, BCC: []Address{}, CC: []Address{}, Flags: []string{}, From: []Address{}, HTMLBody: Body{State: BodyAbsent}, ID: "m", InReplyTo: []string{}, Labels: []string{}, ListUnsubscribe: value, ReceivedAt: "2026-10-28T12:00:00Z", References: []string{}, ReplyTo: []Address{}, TextBody: Body{State: BodyAbsent}, ThreadID: "t", To: []Address{}}
		if message.validate() == nil {
			t.Fatalf("validated a %d-byte List-Unsubscribe", len(*value))
		}
	}
}
