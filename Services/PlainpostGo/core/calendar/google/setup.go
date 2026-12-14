// Package google implements Calendar consent and provider operations independently
// of the Gmail authorization and credential stores.
package google

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

const calendarListScope = "https://www.googleapis.com/auth/calendar.calendarlist.readonly"
const calendarEventsScope = "https://www.googleapis.com/auth/calendar.events"
const tokenURL = "https://oauth2.googleapis.com/token"
const apiURL = "https://www.googleapis.com/calendar/v3"

// LoopbackRedirectPath is the only redirect path the native loopback listener
// serves for calendar consent.
const LoopbackRedirectPath = "/oauth/calendar/google"

// OAuthConfig is the operator-registered Google "Desktop app" calendar client.
// ClientSecret loads the Node-held client secret at its point of use; nil sends
// none. The redirect URI is not configuration: native clients use an RFC 8252
// loopback redirect on an ephemeral port, validated per authorization.
type OAuthConfig struct {
	ClientID     string
	ClientSecret func() ([]byte, error)
	// RefuseGmailScopes is a hosted Node without Gmail OAuth: a grant with any
	// scope outside hostedCalendarScopes (a Gmail scope, or any other
	// restricted or unknown scope) is rejected and never used or stored.
	RefuseGmailScopes bool
}

// ErrGmailScopeGranted is a Calendar grant a hosted Node refuses
// (RefuseGmailScopes): it carries a Gmail scope or another scope outside the
// hosted Calendar set.
var ErrGmailScopeGranted = errors.New("calendar grant includes a Gmail or other unaccepted scope")

// hostedCalendarScopes is the closed set a hosted Node accepts in a Calendar
// grant. Anything else, Gmail, Drive or a scope Google adds later, is refused,
// so a hosted grant never holds a restricted scope.
var hostedCalendarScopes = map[string]bool{
	calendarEventsScope: true,
	calendarListScope:   true,
	"openid":            true,
	"email":             true,
	"profile":           true,
	"https://www.googleapis.com/auth/userinfo.email":   true,
	"https://www.googleapis.com/auth/userinfo.profile": true,
}

// OnlyHostedCalendarScopes reports whether every granted scope is in the
// hosted Calendar set.
func OnlyHostedCalendarScopes(scopes []string) bool {
	for _, scope := range scopes {
		if !hostedCalendarScopes[scope] {
			return false
		}
	}
	return true
}

// HasGmailScope reports whether a grant carries any Gmail scope: full mail
// access or any gmail.* scope.
func HasGmailScope(scopes []string) bool {
	for _, scope := range scopes {
		if scope == "https://mail.google.com/" || strings.HasPrefix(scope, "https://www.googleapis.com/auth/gmail.") {
			return true
		}
	}
	return false
}

type Authorization struct{ Code, Verifier, ClientID, RedirectURI string }
type Credential struct {
	AccessToken, RefreshToken string
	ExpiresAt                 time.Time
	Scopes                    []string
	Email                     string
	// Pinned by Exchange from operator configuration and the validated
	// loopback redirect, never from token responses.
	ClientID, RedirectURI string
}

func HasCalendarScopes(scopes []string) bool {
	set := make(map[string]bool, len(scopes))
	for _, scope := range scopes {
		set[scope] = true
	}
	return set[calendarListScope] && set[calendarEventsScope]
}

// ValidClientID reports whether a configured OAuth client identifier is safe to
// send and advertise.
func ValidClientID(id string) bool {
	return id != "" && len(id) <= 512 && utf8.ValidString(id) && !strings.ContainsAny(id, " \t\r\n\x00")
}

// Configured reports whether Google calendar consent can complete: a valid
// client ID and a readable, non-empty client secret. The secret bytes are wiped.
func (cfg OAuthConfig) Configured() bool {
	if !ValidClientID(cfg.ClientID) || cfg.ClientSecret == nil {
		return false
	}
	secret, err := cfg.ClientSecret()
	ok := err == nil && len(secret) > 0
	for i := range secret {
		secret[i] = 0
	}
	return ok
}

// ValidLoopbackRedirectURI accepts exactly http://127.0.0.1:<port>/oauth/calendar/google
// with a canonical decimal port in 1024-65535: no other host, scheme, userinfo,
// query, fragment or path.
func ValidLoopbackRedirectURI(uri string) bool {
	const prefix = "http://127.0.0.1:"
	if !strings.HasPrefix(uri, prefix) || !strings.HasSuffix(uri, LoopbackRedirectPath) || len(uri) < len(prefix)+len(LoopbackRedirectPath) {
		return false
	}
	port := uri[len(prefix) : len(uri)-len(LoopbackRedirectPath)]
	if len(port) == 0 || len(port) > 5 || port[0] == '0' {
		return false
	}
	n := 0
	for _, r := range port {
		if r < '0' || r > '9' {
			return false
		}
		n = n*10 + int(r-'0')
	}
	return n >= 1024 && n <= 65535
}
func validVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-._~", r)) {
			return false
		}
	}
	return true
}

// Exchange requires a configured Desktop-app client and a loopback redirect.
// The client ID sent to Google is always the configured one; a differing caller
// client ID is rejected. The native caller validates OAuth state before
// submitting this code. No caller account email is accepted.
func Exchange(ctx context.Context, cfg OAuthConfig, auth Authorization, h *http.Client) (Credential, error) {
	if !cfg.Configured() || auth.ClientID != cfg.ClientID || !ValidLoopbackRedirectURI(auth.RedirectURI) || auth.Code == "" || !validVerifier(auth.Verifier) {
		return Credential{}, errors.New("google_calendar_invalid_authorization")
	}
	src := newCredentialSource(Credential{ClientID: cfg.ClientID, RedirectURI: auth.RedirectURI}, safeHTTP(h), nil)
	src.setClientSecret(cfg.ClientSecret)
	form := url.Values{"grant_type": {"authorization_code"}, "code": {auth.Code}, "code_verifier": {auth.Verifier}, "client_id": {cfg.ClientID}, "redirect_uri": {auth.RedirectURI}}
	if err := src.addClientSecret(form); err != nil {
		return Credential{}, err
	}
	credential, err := src.exchangeToken(ctx, form, src.credential)
	if err != nil {
		var api *APIError
		if errors.As(err, &api) && api.Status >= 400 && api.Status < 500 && api.Status != 429 {
			// Google answered: the code was rejected, not consumed by this request.
			// An unknown or misconfigured client is the operator's to fix; any
			// other rejection (expired, reused or mismatched code) is retried by
			// consenting again.
			if api.oauth == "invalid_client" || api.oauth == "unauthorized_client" {
				return Credential{}, &APIError{Status: api.Status, Code: CodeClientRejected}
			}
			return Credential{}, &APIError{Status: api.Status, Code: CodeAuthorizationRejected}
		}
		return Credential{}, &ExchangeUncertainError{Err: err}
	}
	if cfg.RefuseGmailScopes && (HasGmailScope(credential.Scopes) || !OnlyHostedCalendarScopes(credential.Scopes)) {
		// Definitive: the credential is dropped before any use.
		return Credential{}, ErrGmailScopeGranted
	}
	if !HasCalendarScopes(credential.Scopes) {
		// Google's consent screen lets the person leave a permission unticked.
		return Credential{}, ErrMissingConsent
	}
	c := NewClient(credential, h, nil).WithClientSecret(cfg.ClientSecret)
	if _, err := c.Collections(ctx); err != nil {
		return Credential{}, err
	}
	credential.Email = c.primary
	return credential, nil
}

// Setup failure codes Exchange reports as APIError.Code.
const (
	// CodeAuthorizationRejected: Google refused the authorization code
	// (expired, already used, or issued for another redirect).
	CodeAuthorizationRejected = "google_calendar_authorization_rejected"
	// CodeClientRejected: Google refused the Node's OAuth client (wrong client
	// ID or secret, or a client not allowed this flow).
	CodeClientRejected = "google_calendar_client_rejected"
	// CodeAPIDisabled: the Google Calendar API is not enabled for the client's
	// Google Cloud project.
	CodeAPIDisabled = "google_calendar_api_disabled"
)

// ErrMissingConsent is a grant without both Calendar permissions.
var ErrMissingConsent = errors.New("google_calendar_missing_consent")

// ExchangeUncertainError reports a code exchange whose outcome is unknown: the
// single-use authorization code may have been consumed.
type ExchangeUncertainError struct{ Err error }

func (e *ExchangeUncertainError) Error() string { return "google_calendar_exchange_uncertain" }
func (e *ExchangeUncertainError) Unwrap() error { return e.Err }

// WithClientSecret attaches the Node-held client secret source used for token
// exchange and refresh. A Client on a host TokenSource has no secret to attach:
// the call changes nothing.
func (c *Client) WithClientSecret(load func() ([]byte, error)) *Client {
	if c.creds != nil {
		c.creds.setClientSecret(load)
	}
	return c
}

// PrimaryAddress is the account address of the grant's primary calendar, read
// by Collections ("" before it).
func (c *Client) PrimaryAddress() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.primary
}
