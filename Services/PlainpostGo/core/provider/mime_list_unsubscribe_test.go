package provider

import (
	"bytes"
	"strings"
	"testing"
)

// The Node keeps a message's List-Unsubscribe headers, unfolded, so a device
// can offer Unsubscribe for Node mail.
func TestNormalizeMIMEHeadersKeepsListUnsubscribe(t *testing.T) {
	raw := "Message-ID: <news-1@lists.example.com>\r\nFrom: news@lists.example.com\r\nSubject: Weekly\r\n" +
		"List-Unsubscribe: <mailto:leave@lists.example.com>,\r\n <https://lists.example.com/u?id=42>\r\n" +
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n\r\n"
	message, err := normalizeMIMEHeaders(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("normalizeMIMEHeaders() = %v", err)
	}
	if message.ListUnsubscribe != "<mailto:leave@lists.example.com>, <https://lists.example.com/u?id=42>" {
		t.Fatalf("ListUnsubscribe = %q", message.ListUnsubscribe)
	}
	if message.ListUnsubscribePost != "List-Unsubscribe=One-Click" {
		t.Fatalf("ListUnsubscribePost = %q", message.ListUnsubscribePost)
	}

	plain, err := normalizeMIMEHeaders(strings.NewReader("From: a@example.com\r\nSubject: Hi\r\n\r\n"))
	if err != nil || plain.ListUnsubscribe != "" || plain.ListUnsubscribePost != "" {
		t.Fatalf("a message without the headers = %#v (%v)", plain, err)
	}
}

// A value past the stored bound is dropped, never cut.
func TestListUnsubscribeHeaderDropsWhatItCannotStore(t *testing.T) {
	if got := listUnsubscribeHeader("  <https://x.example/u>\t "); got != "<https://x.example/u>" {
		t.Fatalf("trimmed = %q", got)
	}
	long := "<https://x.example/" + string(bytes.Repeat([]byte("a"), maxListUnsubscribeHeaderBytes)) + ">"
	for _, value := range []string{long, "<https://x.example/\x01>", "\xff"} {
		if got := listUnsubscribeHeader(value); got != "" {
			t.Fatalf("listUnsubscribeHeader(%q) = %q, want dropped", value, got)
		}
	}
}
