package google

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}
func TestCalendarScopesDoNotAssumeMailConsent(t *testing.T) {
	if HasCalendarScopes([]string{"https://mail.google.com/"}) {
		t.Fatal("mail consent accepted")
	}
	if !HasCalendarScopes([]string{"https://www.googleapis.com/auth/calendar.calendarlist.readonly", "https://www.googleapis.com/auth/calendar.events"}) {
		t.Fatal("required calendar consent rejected")
	}
}
func TestLoopbackRedirectURIValidation(t *testing.T) {
	for _, tc := range []struct {
		uri   string
		valid bool
	}{
		{"http://127.0.0.1:1024/oauth/calendar/google", true},
		{"http://127.0.0.1:53682/oauth/calendar/google", true},
		{"http://127.0.0.1:65535/oauth/calendar/google", true},
		{"http://localhost:53682/oauth/calendar/google", false},
		{"https://127.0.0.1:53682/oauth/calendar/google", false},
		{"http://0.0.0.0:53682/oauth/calendar/google", false},
		{"http://[::1]:53682/oauth/calendar/google", false},
		{"http://127.0.0.2:53682/oauth/calendar/google", false},
		{"http://127.0.0.1/oauth/calendar/google", false},
		{"http://127.0.0.1:/oauth/calendar/google", false},
		{"http://127.0.0.1:80/oauth/calendar/google", false},
		{"http://127.0.0.1:1023/oauth/calendar/google", false},
		{"http://127.0.0.1:65536/oauth/calendar/google", false},
		{"http://127.0.0.1:099999/oauth/calendar/google", false},
		{"http://127.0.0.1:08080/oauth/calendar/google", false},
		{"http://127.0.0.1:+8080/oauth/calendar/google", false},
		{"http://user@127.0.0.1:53682/oauth/calendar/google", false},
		{"http://user:pass@127.0.0.1:53682/oauth/calendar/google", false},
		{"http://127.0.0.1:53682/oauth/calendar/google?x=1", false},
		{"http://127.0.0.1:53682/oauth/calendar/google?", false},
		{"http://127.0.0.1:53682/oauth/calendar/google#frag", false},
		{"http://127.0.0.1:53682/oauth/calendar/google/", false},
		{"http://127.0.0.1:53682/oauth/calendar", false},
		{"http://127.0.0.1:53682/oauth/google", false},
		{"http://127.0.0.1:53682/OAUTH/calendar/google", false},
		{"HTTP://127.0.0.1:53682/oauth/calendar/google", false},
		{"https://mail.plainpost.app/oauth/calendar/google", false},
		{"", false},
	} {
		if got := ValidLoopbackRedirectURI(tc.uri); got != tc.valid {
			t.Errorf("ValidLoopbackRedirectURI(%q) = %v, want %v", tc.uri, got, tc.valid)
		}
	}
}

func TestOAuthConfigConfiguredRequiresClientAndReadableSecret(t *testing.T) {
	readable := func() ([]byte, error) { return []byte("desktop-secret"), nil }
	for name, tc := range map[string]struct {
		cfg  OAuthConfig
		want bool
	}{
		"client and secret": {OAuthConfig{ClientID: "calendar-client", ClientSecret: readable}, true},
		"no client":         {OAuthConfig{ClientSecret: readable}, false},
		"no secret source":  {OAuthConfig{ClientID: "calendar-client"}, false},
		"empty secret":      {OAuthConfig{ClientID: "calendar-client", ClientSecret: func() ([]byte, error) { return nil, nil }}, false},
		"unreadable secret": {OAuthConfig{ClientID: "calendar-client", ClientSecret: func() ([]byte, error) { return nil, io.ErrUnexpectedEOF }}, false},
		"unsafe client":     {OAuthConfig{ClientID: "bad client", ClientSecret: readable}, false},
	} {
		if got := tc.cfg.Configured(); got != tc.want {
			t.Errorf("%s: Configured() = %v, want %v", name, got, tc.want)
		}
	}
}

func TestExchangeUsesConfiguredClientLoopbackRedirectPKCEAndAuthenticatedPrimary(t *testing.T) {
	const redirect = "http://127.0.0.1:53682/oauth/calendar/google"
	calls := 0
	h := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			if r.URL.String() != "https://oauth2.googleapis.com/token" {
				t.Fatalf("token URL: %s", r.URL)
			}
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.Form.Get("client_id") != "calendar-client" || r.Form.Get("client_secret") != "desktop-secret" || r.Form.Get("redirect_uri") != redirect || r.Form.Get("code_verifier") != strings.Repeat("v", 43) || r.Form.Get("grant_type") != "authorization_code" {
				t.Fatal("incorrect exchange form")
			}
			return response(200, `{"access_token":"access","refresh_token":"refresh","expires_in":3600,"scope":"https://www.googleapis.com/auth/calendar.calendarlist.readonly https://www.googleapis.com/auth/calendar.events"}`), nil
		}
		if r.Header.Get("Authorization") != "Bearer access" {
			t.Fatal("unauthenticated identity lookup")
		}
		if r.URL.Query().Get("pageToken") == "" {
			return response(200, `{"items":[{"id":"shared@example.com","accessRole":"writer"}],"nextPageToken":"two"}`), nil
		}
		return response(200, `{"items":[{"id":"actual@example.com","primary":true,"accessRole":"owner"}]}`), nil
	})}
	cfg := OAuthConfig{ClientID: "calendar-client", ClientSecret: func() ([]byte, error) { return []byte("desktop-secret"), nil }}
	auth := Authorization{Code: "code", Verifier: strings.Repeat("v", 43), ClientID: cfg.ClientID, RedirectURI: redirect}
	bad := auth
	bad.ClientID = "mail-client"
	if _, err := Exchange(context.Background(), cfg, bad, h); err == nil || calls != 0 {
		t.Fatal("caller-supplied client accepted")
	}
	for _, uri := range []string{"https://mail.plainpost.app/oauth/calendar/google", "http://localhost:53682/oauth/calendar/google", "http://127.0.0.1:80/oauth/calendar/google", "http://127.0.0.1:53682/oauth/calendar/google?x=1"} {
		bad = auth
		bad.RedirectURI = uri
		if _, err := Exchange(context.Background(), cfg, bad, h); err == nil || calls != 0 {
			t.Fatalf("non-loopback redirect %q accepted", uri)
		}
	}
	bad = auth
	bad.Verifier = "short"
	if _, err := Exchange(context.Background(), cfg, bad, h); err == nil || calls != 0 {
		t.Fatal("invalid PKCE accepted")
	}
	for name, unconfigured := range map[string]OAuthConfig{
		"no secret":    {ClientID: cfg.ClientID},
		"empty secret": {ClientID: cfg.ClientID, ClientSecret: func() ([]byte, error) { return nil, nil }},
		"no client":    {ClientSecret: cfg.ClientSecret},
	} {
		if _, err := Exchange(context.Background(), unconfigured, auth, h); err == nil || calls != 0 {
			t.Fatalf("%s: unconfigured Google client exchanged a code", name)
		}
	}
	credential, err := Exchange(context.Background(), cfg, auth, h)
	if err != nil {
		t.Fatal(err)
	}
	if credential.Email != "actual@example.com" || credential.RefreshToken != "refresh" || credential.ClientID != cfg.ClientID || credential.RedirectURI != redirect || calls != 3 {
		t.Fatalf("wrong binding: %#v calls=%d", credential, calls)
	}
}

func TestHasGmailScope(t *testing.T) {
	for _, tc := range []struct {
		scopes []string
		want   bool
	}{
		{[]string{"https://mail.google.com/"}, true},
		{[]string{calendarEventsScope, "https://www.googleapis.com/auth/gmail.readonly"}, true},
		{[]string{"https://www.googleapis.com/auth/gmail.send"}, true},
		{[]string{"https://www.googleapis.com/auth/gmail.modify"}, true},
		{[]string{calendarEventsScope, calendarListScope}, false},
		{[]string{"openid", "email", "https://www.googleapis.com/auth/userinfo.email"}, false},
		{nil, false},
	} {
		if got := HasGmailScope(tc.scopes); got != tc.want {
			t.Errorf("HasGmailScope(%q) = %v, want %v", tc.scopes, got, tc.want)
		}
	}
}

// A hosted Node (RefuseGmailScopes) rejects a Calendar grant that also carries
// a Gmail scope before it uses or returns the credential; a self-hosted Node
// keeps accepting it.
func TestHostedCalendarGrantWithGmailScopeIsRefused(t *testing.T) {
	const redirect = "http://127.0.0.1:53682/oauth/calendar/google"
	for _, extra := range []string{"https://mail.google.com/", "https://www.googleapis.com/auth/gmail.readonly"} {
		apiCalls := 0
		h := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "oauth2.googleapis.com" {
				return response(200, `{"access_token":"access","refresh_token":"refresh","expires_in":3600,"scope":"https://www.googleapis.com/auth/calendar.events https://www.googleapis.com/auth/calendar.calendarlist.readonly `+extra+`"}`), nil
			}
			apiCalls++
			return response(200, `{"items":[{"id":"ada@example.com","primary":true,"accessRole":"owner"}]}`), nil
		})}
		cfg := OAuthConfig{ClientID: "calendar-client", ClientSecret: func() ([]byte, error) { return []byte("desktop-secret"), nil }, RefuseGmailScopes: true}
		auth := Authorization{Code: "code", Verifier: strings.Repeat("v", 43), ClientID: cfg.ClientID, RedirectURI: redirect}
		credential, err := Exchange(context.Background(), cfg, auth, h)
		if !errors.Is(err, ErrGmailScopeGranted) || credential.AccessToken != "" || credential.RefreshToken != "" || apiCalls != 0 {
			t.Fatalf("%s: hosted exchange = %#v, %v, api calls %d", extra, credential, err, apiCalls)
		}
		var uncertain *ExchangeUncertainError
		if errors.As(err, &uncertain) {
			t.Fatalf("%s: a definitive refusal reported as uncertain", extra)
		}
		cfg.RefuseGmailScopes = false
		credential, err = Exchange(context.Background(), cfg, auth, h)
		if err != nil || credential.RefreshToken != "refresh" || credential.Email != "ada@example.com" {
			t.Fatalf("%s: self-hosted exchange = %#v, %v", extra, credential, err)
		}
	}
}

// A hosted grant is an allow-list: any scope outside the Calendar and identity
// set is refused, so no restricted scope (Gmail without its trailing slash,
// Drive, or one Google adds later) slips through. Self-host is unchanged.
func TestHostedCalendarGrantAcceptsOnlyTheHostedScopeSet(t *testing.T) {
	const redirect = "http://127.0.0.1:53682/oauth/calendar/google"
	const calendarScopes = "https://www.googleapis.com/auth/calendar.events https://www.googleapis.com/auth/calendar.calendarlist.readonly"
	for extra, hostedAccepts := range map[string]bool{
		"":                     true,
		"openid email profile": true,
		"https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/userinfo.profile": true,
		"https://mail.google.com":                        false,
		"https://www.googleapis.com/auth/drive":          false,
		"https://www.googleapis.com/auth/drive.readonly": false,
		"https://www.googleapis.com/auth/unknown.future": false,
		"https://www.googleapis.com/auth/calendar":       false,
	} {
		h := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "oauth2.googleapis.com" {
				return response(200, `{"access_token":"access","refresh_token":"refresh","expires_in":3600,"scope":"`+strings.TrimSpace(calendarScopes+" "+extra)+`"}`), nil
			}
			return response(200, `{"items":[{"id":"ada@example.com","primary":true,"accessRole":"owner"}]}`), nil
		})}
		cfg := OAuthConfig{ClientID: "calendar-client", ClientSecret: func() ([]byte, error) { return []byte("desktop-secret"), nil }, RefuseGmailScopes: true}
		auth := Authorization{Code: "code", Verifier: strings.Repeat("v", 43), ClientID: cfg.ClientID, RedirectURI: redirect}
		credential, err := Exchange(context.Background(), cfg, auth, h)
		if hostedAccepts && (err != nil || credential.RefreshToken != "refresh") {
			t.Errorf("%q: hosted exchange refused an accepted grant: %v", extra, err)
		}
		if !hostedAccepts && (!errors.Is(err, ErrGmailScopeGranted) || credential.RefreshToken != "") {
			t.Errorf("%q: hosted exchange accepted a scope outside the set: %#v, %v", extra, credential, err)
		}
		cfg.RefuseGmailScopes = false
		if credential, err := Exchange(context.Background(), cfg, auth, h); err != nil || credential.RefreshToken != "refresh" {
			t.Errorf("%q: self-hosted exchange = %v", extra, err)
		}
	}
}
