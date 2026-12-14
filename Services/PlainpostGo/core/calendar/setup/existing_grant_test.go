package setup

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
)

type grantTokens struct {
	token string
	err   error
	calls int
}

func (g *grantTokens) AccessToken(context.Context, string) (string, error) {
	g.calls++
	return g.token, g.err
}

type grantTransport struct {
	requests []string
	status   int
	body     string
}

func (g *grantTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	g.requests = append(g.requests, r.Method+" "+r.URL.Host+r.URL.Path+" "+r.Header.Get("Authorization"))
	return &http.Response{StatusCode: g.status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(g.body)), Request: r}, nil
}

const grantPrimary = `{"items":[{"id":"me@example.com","summary":"Me","accessRole":"owner","primary":true},{"id":"team@group.calendar.google.com","summary":"Team","accessRole":"reader"}]}`

// An existing-grant setup lists the calendars with the account's token: no code
// exchange, no client secret, no token in what it stores.
func TestExistingGrantSetupListsCalendarsWithTheAccountsToken(t *testing.T) {
	tokens := &grantTokens{token: "account-token"}
	transport := &grantTransport{status: 200, body: grantPrimary}
	p := Providers{Google: &http.Client{Transport: transport}, GoogleTokens: tokens, OAuth: google.OAuthConfig{ClientSecret: func() ([]byte, error) {
		t.Fatal("an existing-grant setup loaded a client secret")
		return nil, nil
	}}}
	prepared, err := Prepare(context.Background(), p, Request{Kind: "google", Mode: ModeExistingGrant})
	if err != nil {
		t.Fatal(err)
	}
	if len(prepared.Collections) != 2 || prepared.AttendeeAddress != "me@example.com" || prepared.Delivery != "google" {
		t.Fatalf("%+v", prepared)
	}
	if strings.Join(transport.requests, "\n") != "GET www.googleapis.com/calendar/v3/users/me/calendarList Bearer account-token" {
		t.Fatalf("requests: %v", transport.requests)
	}
	if !IsExistingGrant(prepared.Credential) || strings.Contains(string(prepared.Credential), "account-token") {
		t.Fatalf("stored credential %s", prepared.Credential)
	}
}

// Disconnect never revokes: the stored credential holds no token for a revoker
// (a disconnect, a tenant erase reading Credential.RefreshToken) to find.
func TestExistingGrantCredentialHoldsNoTokenToRevoke(t *testing.T) {
	var credential google.Credential
	if err := json.Unmarshal(ExistingGrantCredential, &credential); err != nil {
		t.Fatal(err)
	}
	if credential.RefreshToken != "" || credential.AccessToken != "" || credential.ClientID != "" {
		t.Fatalf("%+v", credential)
	}
	if IsExistingGrant([]byte(`{"refresh_token":"r"}`)) || IsExistingGrant(nil) {
		t.Fatal("a token credential read as an existing grant")
	}
}

// A grant without the calendar scopes stops the setup before any request:
// access_not_granted, the code the apps show as needsCalendarAccess.
func TestExistingGrantSetupWithoutCalendarScopes(t *testing.T) {
	transport := &grantTransport{status: 200, body: grantPrimary}
	_, err := Prepare(context.Background(), Providers{Google: &http.Client{Transport: transport}, GoogleTokens: &grantTokens{err: google.ErrMissingConsent}}, Request{Kind: "google", Mode: ModeExistingGrant})
	if !google.NeedsCalendarAccess(err) || FailureCode(err) != "access_not_granted" || len(transport.requests) != 0 {
		t.Fatalf("%v %q %v", err, FailureCode(err), transport.requests)
	}
	insufficient := &grantTransport{status: 403, body: `{"error":{"code":403,"errors":[{"reason":"insufficientPermissions"}],"details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`}
	_, err = Prepare(context.Background(), Providers{Google: &http.Client{Transport: insufficient}, GoogleTokens: &grantTokens{token: "t"}}, Request{Kind: "google", Mode: ModeExistingGrant})
	if !google.NeedsCalendarAccess(err) || FailureCode(err) != "access_not_granted" {
		t.Fatalf("%v %q", err, FailureCode(err))
	}
}

// The mode needs the account's token source and a Google request carrying no
// authorization or CalDAV configuration; an unknown mode is refused. The Node
// gives no token source, so it never runs this mode.
func TestExistingGrantSetupRefusals(t *testing.T) {
	tokens := &grantTokens{token: "t"}
	for name, c := range map[string]struct {
		p Providers
		q Request
	}{
		"no token source": {Providers{}, Request{Kind: "google", Mode: ModeExistingGrant}},
		"caldav":          {Providers{GoogleTokens: tokens}, Request{Kind: "caldav", Mode: ModeExistingGrant, CalDAV: &CalDAVConfiguration{}}},
		"with code":       {Providers{GoogleTokens: tokens}, Request{Kind: "google", Mode: ModeExistingGrant, Google: &google.Authorization{Code: "c"}}},
	} {
		if _, err := Prepare(context.Background(), c.p, c.q); !errors.Is(err, ErrExistingGrantUnavailable) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := Prepare(context.Background(), Providers{GoogleTokens: tokens}, Request{Kind: "google", Mode: "other"}); !errors.Is(err, calendar.ErrInvalid) {
		t.Fatal(err)
	}
	if tokens.calls != 0 {
		t.Fatal("a refused setup asked for a token")
	}
}
