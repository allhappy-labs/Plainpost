package postgres

import (
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
)

// The notification fallback hands a rule the stored message's thread headers, so a
// muted thread's reply never notifies even when the rules hook recorded nothing.
func TestRuleMessageCarriesThreadHeaders(t *testing.T) {
	got := ruleMessage(mail.Message{
		From:         []mail.Address{{Mailbox: "new@y.com"}},
		Subject:      "Re: Plans",
		RFCMessageID: "<r2@y.com>",
		InReplyTo:    []string{"<r1@z.com>"},
		References:   []string{"<root@x.com>", "<r1@z.com>"},
	})
	if got.From != "new@y.com" || got.RFCMessageID != "<r2@y.com>" || !slices.Equal(got.InReplyTo, []string{"<r1@z.com>"}) ||
		!slices.Equal(got.References, []string{"<root@x.com>", "<r1@z.com>"}) {
		t.Fatalf("ruleMessage = %+v", got)
	}
}
