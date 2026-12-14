package clientapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/caldav"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
)

// A setup that fails at the provider says why. Before, every Google or CalDAV
// failure settled `failed` with an empty code, and the apps could only say
// "Calendar setup failed. Try connecting again." (the iPhone report).
func TestCalendarSetupFailureCarriesItsCause(t *testing.T) {
	googleCommand := func(op string) CalendarConnectionCommand {
		return CalendarConnectionCommand{OperationID: op, Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "code", CodeVerifier: strings.Repeat("x", 43), ClientID: "client", RedirectURI: testCalendarLoopbackRedirect}}}
	}
	mailbox := strings.Repeat("A", 43)
	address := "me@example.test"
	caldavCommand := func(op string) CalendarConnectionCommand {
		return CalendarConnectionCommand{OperationID: op, Kind: "caldav", Configuration: CalendarConfiguration{CalDAV: &CalendarCalDAVConfiguration{Endpoint: "https://dav.example.test/", Username: "me", Password: "pw"}}, SendingMailboxID: &mailbox, AttendeeAddress: &address}
	}
	for _, tc := range []struct {
		name    string
		command func(string) CalendarConnectionCommand
		err     error
		code    string
		origin  string
	}{
		{"google permission unticked", googleCommand, google.ErrMissingConsent, "access_not_granted", ""},
		{"google code rejected", googleCommand, &google.APIError{Status: 400, Code: google.CodeAuthorizationRejected}, "authorization_rejected", ""},
		{"google client rejected", googleCommand, &google.APIError{Status: 401, Code: google.CodeClientRejected}, "client_rejected", ""},
		{"google calendar API off", googleCommand, &google.APIError{Status: 403, Code: google.CodeAPIDisabled}, "api_disabled", ""},
		{"google permission denied", googleCommand, &google.APIError{Status: 403, Code: "google_calendar_permission_denied"}, "access_denied", ""},
		{"google unreachable", googleCommand, errors.New("google_calendar_transport_failed"), "unreachable", ""},
		{"google other", googleCommand, errors.New("google_calendar_identity_unresolved"), "provider_error", ""},
		{"caldav wrong password", caldavCommand, errors.New("caldav_http_401"), "access_denied", ""},
		{"caldav private address", caldavCommand, caldav.ErrAddressDenied, "address_not_allowed", ""},
		{"caldav not a calendar server", caldavCommand, errors.New("caldav_calendar_home_missing"), "no_calendars", ""},
		{"caldav not found", caldavCommand, calendar.ErrNotFound, "no_calendars", ""},
		{"caldav timeout", caldavCommand, fmt.Errorf("discover: %w", context.DeadlineExceeded), "unreachable", ""},
		// CAL-5: the home on another origin names it, for the person to approve.
		{"caldav home on another origin", caldavCommand, fmt.Errorf("discover: %w", &caldav.OriginDeniedError{Origin: "https://p07-caldav.icloud.com"}), "origin_approval_required", "https://p07-caldav.icloud.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := calendarTestService()
			p := clientAPIHTTPPrincipalForPolicy()
			store := &calendarLimitSetupStub{}
			secret := &calendarSecretStub{values: map[secrets.SecretRef][]byte{}}
			s.calendar.Store, s.calendar.Setup, s.calendar.Secrets = store, store, secret
			s.calendar.Prepare = func(context.Context, CalendarConnectionCommand) (CalendarPreparedSetup, error) {
				return CalendarPreparedSetup{}, tc.err
			}
			q := tc.command("failing-" + strings.ReplaceAll(tc.name, " ", "-"))
			result, err := s.ConfigureCalendar(context.Background(), p, q)
			if err != nil || result.State != "failed" || result.Code != tc.code || result.ApprovalOrigin != tc.origin {
				t.Fatalf("result = %s/%q/%q %v, want failed/%q/%q", result.State, result.Code, result.ApprovalOrigin, err, tc.code, tc.origin)
			}
			if store.completed != 0 || result.Connection.Enabled {
				t.Fatalf("failed setup promoted a connection: completed=%d enabled=%v", store.completed, result.Connection.Enabled)
			}
			if _, err := encodeCalendarFamily("connection-result", result); err != nil {
				t.Fatalf("result does not encode: %v", err)
			}
			again, err := s.ConfigureCalendar(context.Background(), p, q)
			if err != nil || again.State != "failed" || again.Code != tc.code || again.ApprovalOrigin != tc.origin {
				t.Fatalf("exact retry = %s/%q %v", again.State, again.Code, err)
			}
		})
	}
}
