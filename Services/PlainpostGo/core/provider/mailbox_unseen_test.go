package provider

import "testing"

func TestParseStatusUnseenReadsTheAttributeList(t *testing.T) {
	for _, test := range []struct {
		lines []string
		want  MailboxUnseen
		ok    bool
	}{
		{[]string{`* STATUS "INBOX" (UIDVALIDITY 7 UNSEEN 374)`}, MailboxUnseen{UIDValidity: 7, Unseen: 374}, true},
		{[]string{`* status "Work (old)" (unseen 0 uidvalidity 12)`}, MailboxUnseen{UIDValidity: 12}, true},
		{[]string{`* OK still here`, `* STATUS INBOX (UIDVALIDITY 3 UNSEEN 2)`}, MailboxUnseen{UIDValidity: 3, Unseen: 2}, true},
		{[]string{`* STATUS "INBOX" (UNSEEN 4)`}, MailboxUnseen{}, false},
		{[]string{`* STATUS "INBOX" (UIDVALIDITY 0 UNSEEN 4)`}, MailboxUnseen{}, false},
		{[]string{`* STATUS "INBOX" (UIDVALIDITY 9)`}, MailboxUnseen{}, false},
		{nil, MailboxUnseen{}, false},
	} {
		got, ok := parseStatusUnseen(test.lines)
		if got != test.want || ok != test.ok {
			t.Errorf("%q = %+v %v, want %+v %v", test.lines, got, ok, test.want, test.ok)
		}
	}
}
