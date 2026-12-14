package clientapi

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
)

const testCalendarLoopbackRedirect = "http://127.0.0.1:53682/oauth/calendar/google"

// The capability names the Node-configured Desktop-app client only when both
// the client ID and a readable client secret are configured; the secret never
// reaches the wire.
func TestCalendarCapabilitiesAdvertiseGoogleClientOnlyWhenConfigured(t *testing.T) {
	readable := func() ([]byte, error) { return []byte("desktop-client-secret"), nil }
	for name, tc := range map[string]struct {
		oauth      CalendarOAuthConfig
		configured bool
	}{
		"client and secret": {CalendarOAuthConfig{ClientID: "calendar-client.apps.googleusercontent.com", ClientSecret: readable}, true},
		"no client":         {CalendarOAuthConfig{ClientSecret: readable}, false},
		"no secret file":    {CalendarOAuthConfig{ClientID: "calendar-client.apps.googleusercontent.com", ClientSecret: func() ([]byte, error) { return nil, nil }}, false},
		"unreadable secret": {CalendarOAuthConfig{ClientID: "calendar-client.apps.googleusercontent.com", ClientSecret: func() ([]byte, error) { return nil, errors.New("unavailable") }}, false},
		"nothing":           {CalendarOAuthConfig{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			p := clientAPIHTTPPrincipalForPolicy()
			store := &invitationAPIStore{}
			runtime := NewCalendarRuntime(store, &store.calendarAPIStoreStub, &calendarSecretStub{}, tc.oauth)
			assembleCalendarOwners(t, runtime, p.AccountID)
			s := calendarTestService()
			s.calendar = runtime
			got, err := s.CalendarCapabilities(context.Background(), p)
			if err != nil || !got.Enabled {
				t.Fatalf("capabilities = %+v, %v", got, err)
			}
			if got.Google.Configured != tc.configured {
				t.Fatalf("google configured = %v, want %v", got.Google.Configured, tc.configured)
			}
			if tc.configured {
				if got.Google.ClientID == nil || *got.Google.ClientID != tc.oauth.ClientID {
					t.Fatalf("google client ID = %v", got.Google.ClientID)
				}
			} else if got.Google.ClientID != nil {
				t.Fatalf("unconfigured Google advertised client %q", *got.Google.ClientID)
			}
			raw, err := encodeCalendarFamily("capabilities", got)
			if err != nil {
				t.Fatalf("capabilities do not fit the closed schema: %v", err)
			}
			if strings.Contains(string(raw), "desktop-client-secret") {
				t.Fatal("client secret reached the capability wire")
			}
		})
	}
}

// Google setup commands carry only an RFC 8252 loopback redirect.
func TestCalendarSetupCommandRequiresLoopbackRedirect(t *testing.T) {
	for _, uri := range []string{
		"https://mail.plainpost.app/oauth/calendar/google",
		"http://localhost:53682/oauth/calendar/google",
		"http://0.0.0.0:53682/oauth/calendar/google",
		"http://[::1]:53682/oauth/calendar/google",
		"http://127.0.0.1:1023/oauth/calendar/google",
		"http://127.0.0.1:65536/oauth/calendar/google",
		"http://user@127.0.0.1:53682/oauth/calendar/google",
		"http://127.0.0.1:53682/oauth/calendar/google?x=1",
		"http://127.0.0.1:53682/oauth/calendar/google#f",
		"http://127.0.0.1:53682/oauth/other",
	} {
		q := CalendarConnectionCommand{OperationID: "setup", Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "code", CodeVerifier: strings.Repeat("x", 43), ClientID: "client", RedirectURI: uri}}}
		if ProblemCategory(validateCalendarConnectionCommand(q)) != ProblemInvalidRequest {
			t.Errorf("redirect %q accepted", uri)
		}
	}
	q := CalendarConnectionCommand{OperationID: "setup", Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "code", CodeVerifier: strings.Repeat("x", 43), ClientID: "client", RedirectURI: testCalendarLoopbackRedirect}}}
	if err := validateCalendarConnectionCommand(q); err != nil {
		t.Fatalf("loopback redirect rejected: %v", err)
	}
}

// A new Google setup is admitted only for the Node-configured client: an
// unconfigured Node or a caller-supplied client ID never reaches durable
// admission or a code exchange.
func TestCalendarGoogleSetupAdmissionRequiresConfiguredClient(t *testing.T) {
	p := clientAPIHTTPPrincipalForPolicy()
	configured := CalendarOAuthConfig{ClientID: "calendar-client", ClientSecret: func() ([]byte, error) { return []byte("desktop-client-secret"), nil }}
	for name, tc := range map[string]struct {
		oauth    CalendarOAuthConfig
		clientID string
		problem  NodeSyncProblem
		begins   int
	}{
		"unconfigured":      {CalendarOAuthConfig{}, "calendar-client", ProblemUnavailable, 0},
		"secret missing":    {CalendarOAuthConfig{ClientID: "calendar-client"}, "calendar-client", ProblemUnavailable, 0},
		"mismatched client": {configured, "other-client", ProblemInvalidRequest, 0},
		"configured client": {configured, "calendar-client", ProblemConflict, 1},
	} {
		t.Run(name, func(t *testing.T) {
			store := &calendarAdmissionStore{invitationAPIStore: invitationAPIStore{calendarAPIStoreStub: calendarAPIStoreStub{connection: calendar.Connection{ID: "10000000-0000-4000-8000-000000000001", Account: p.AccountID, Generation: 1, Enabled: true}}}}
			secret := &calendarSecretStub{values: map[secrets.SecretRef][]byte{}}
			runtime := NewCalendarRuntime(store, store, secret, tc.oauth)
			assembleCalendarOwners(t, runtime, p.AccountID)
			s := calendarTestService()
			s.calendar = runtime
			q := CalendarConnectionCommand{OperationID: "google-admission", Kind: "google", Configuration: CalendarConfiguration{Google: &CalendarGoogleConfiguration{AuthorizationCode: "code", CodeVerifier: strings.Repeat("x", 43), ClientID: tc.clientID, RedirectURI: testCalendarLoopbackRedirect}}}
			if _, err := s.ConfigureCalendar(context.Background(), p, q); ProblemCategory(err) != tc.problem || store.begins != tc.begins {
				t.Fatalf("setup = %v begins=%d, want %s begins=%d", err, store.begins, tc.problem, tc.begins)
			}
			if tc.begins == 0 && len(secret.values) != 0 {
				t.Fatal("rejected setup created account secrets")
			}
		})
	}
}
