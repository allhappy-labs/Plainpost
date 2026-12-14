package classify

import "testing"

// CAL-7: which header blocks are machine mail that answers nobody.
func TestAutoSubmitted(t *testing.T) {
	for header, want := range map[string]bool{
		"From: ada@x.test\r\nSubject: Re: Plans\r\n\r\n":                   false,
		"Auto-Submitted: auto-replied\r\n\r\n":                             true,
		"Auto-Submitted: Auto-Generated; owner-email=\"a@x.test\"\r\n\r\n": true,
		"Auto-Submitted: no\r\n\r\n":                                       false,
		"auto-submitted:  NO ; x=y\r\n\r\n":                                false,
		"X-Autoreply: yes\r\n\r\n":                                         true,
		"X-Autorespond: vacation\r\n\r\n":                                  true,
		"Precedence: auto_reply\r\n\r\n":                                   true,
		"Precedence: Bulk\r\n\r\n":                                         true,
		"Precedence: junk\r\n\r\n":                                         true,
		"Precedence: list\r\n\r\n":                                         false,
		"Content-Type: multipart/report; report-type=delivery-status;\r\n boundary=\"b\"\r\n\r\n": true,
		"Content-Type: Multipart/Report; report-type=disposition-notification\r\n\r\n":            true,
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n":                                       false,
		// A folded continuation is not a field of its own.
		"Subject: hi\r\n Auto-Submitted: auto-replied\r\n\r\n": false,
		// The FETCH response form the device import passes.
		"* 1 FETCH (BODY[HEADER] {30}\r\nAuto-Submitted: auto-replied\r\n\r\n)": true,
		"": false,
	} {
		if got := AutoSubmitted(header); got != want {
			t.Errorf("AutoSubmitted(%q) = %v, want %v", header, got, want)
		}
	}
}
