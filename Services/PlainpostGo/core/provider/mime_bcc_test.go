package provider

import (
	"strings"
	"testing"
)

// A Sent copy usually carries its Bcc header; the Node keeps it separately so devices can
// show the user who they blind-copied.
func TestNormalizeMIMEMessageKeepsTheBccOfASentCopy(t *testing.T) {
	raw := "Message-ID: <sent-1@example.com>\r\nFrom: me@example.com\r\nTo: maria@example.org\r\n" +
		"Bcc: Boss <boss@example.com>\r\nSubject: Plan\r\nContent-Type: text/plain\r\n\r\nBody\r\n"
	message, err := NormalizeMIMEMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("NormalizeMIMEMessage() = %v", err)
	}
	if len(message.BCC) != 1 || message.BCC[0].Mailbox != "boss@example.com" {
		t.Fatalf("BCC = %#v, want boss@example.com", message.BCC)
	}
}
