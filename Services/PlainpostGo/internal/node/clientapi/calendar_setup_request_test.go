package clientapi

import (
	"bytes"
	"encoding/json"
	"testing"
)

// The stored CalDAV credential is the configuration's JSON. The core's setup
// request carries the wire configuration into the same bytes, so credentials
// written before and after P7-x2 read the same.
func TestCalendarSetupRequestKeepsTheStoredCalDAVCredentialBytes(t *testing.T) {
	address := "me@example.test"
	for _, origins := range [][]string{nil, {}, {"https://dav.example.test"}} {
		wire := &CalendarCalDAVConfiguration{Endpoint: "https://dav.example.test/dav/", Username: "ü", Password: "p\"<>&", ApprovedRedirectOrigins: origins}
		q := CalendarConnectionCommand{Kind: "caldav", Configuration: CalendarConfiguration{CalDAV: wire}, AttendeeAddress: &address}
		before, _ := json.Marshal(wire)
		r := calendarSetupRequest(q)
		after, _ := json.Marshal(r.CalDAV)
		if !bytes.Equal(before, after) || r.AttendeeAddress != &address || r.Google != nil {
			t.Fatalf("%s != %s", before, after)
		}
	}
	g := &CalendarGoogleConfiguration{AuthorizationCode: "code", CodeVerifier: "verifier", ClientID: "client", RedirectURI: "http://127.0.0.1:1/cb"}
	r := calendarSetupRequest(CalendarConnectionCommand{Kind: "google", Configuration: CalendarConfiguration{Google: g}})
	if r.Google == nil || r.Google.Code != g.AuthorizationCode || r.Google.Verifier != g.CodeVerifier || r.Google.ClientID != g.ClientID || r.Google.RedirectURI != g.RedirectURI || r.CalDAV != nil {
		t.Fatalf("%+v", r.Google)
	}
}
