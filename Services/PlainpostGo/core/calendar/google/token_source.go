package google

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// TokenSource gives a Client the access tokens of its Calendar API requests
// (decision 15). The Node's is its stored calendar credential, refreshed and
// persisted as before (NewClient); the device's asks the account's one
// refresher, which the mail sync shares, so a Client never refreshes or
// persists on its own (core/engine/calendar).
type TokenSource interface {
	// AccessToken answers an access token whose grant holds both calendar
	// scopes. rejected, when set, is the token the Calendar API just refused
	// (HTTP 401): the source answers a newer one, refreshing only if nobody
	// has yet, or fails. A grant without the calendar scopes is
	// ErrMissingConsent (NeedsCalendarAccess). Errors carry no token.
	AccessToken(ctx context.Context, rejected string) (string, error)
}

// NeedsCalendarAccess reports whether err means the account's grant lacks the
// calendar scopes: a stored or refreshed grant without them, or a Calendar API
// 403 for insufficient scopes (the person removed calendar access at Google).
// Only a new consent fixes it; mail is never affected.
func NeedsCalendarAccess(err error) bool { return errors.Is(err, ErrMissingConsent) }

// CodeInsufficientScope is a Calendar API 403 whose reason is the token's
// scopes (insufficientPermissions, ACCESS_TOKEN_SCOPE_INSUFFICIENT). Its
// APIError unwraps to ErrMissingConsent.
const CodeInsufficientScope = "google_calendar_insufficient_scope"

// credentialSource is the Node's TokenSource: the connection's own stored
// credential, refreshed as the Node-configured OAuth client and persisted
// through the host's callback. Refresh and persistence are serialized per
// connection. Failed persistence retains the rotated token in memory so a
// retry never spends the old token.
type credentialSource struct {
	http       *http.Client
	mu         sync.Mutex
	credential Credential
	pending    *Credential
	persist    func(context.Context, Credential) error
	// clientSecret loads the Node-held OAuth client secret; never persisted.
	clientSecret func() ([]byte, error)
}

func newCredentialSource(credential Credential, h *http.Client, persist func(context.Context, Credential) error) *credentialSource {
	credential.Scopes = append([]string(nil), credential.Scopes...)
	return &credentialSource{http: h, credential: credential, persist: persist}
}

func (s *credentialSource) exchangeToken(ctx context.Context, form url.Values, previous Credential) (Credential, error) {
	data, err := send(ctx, s.http, "POST", tokenURL, []byte(form.Encode()), http.Header{"Content-Type": {"application/x-www-form-urlencoded"}})
	if err != nil {
		return Credential{}, err
	}
	var token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Scope        string `json:"scope"`
	}
	if json.Unmarshal(data, &token) != nil || token.AccessToken == "" || strings.ContainsAny(token.AccessToken, "\r\n") || token.ExpiresIn <= 0 || token.ExpiresIn > 86400*365 {
		return Credential{}, errors.New("google_calendar_invalid_token_response")
	}
	previous.AccessToken = token.AccessToken
	previous.ExpiresAt = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second)
	if token.RefreshToken != "" {
		previous.RefreshToken = token.RefreshToken
	}
	if token.Scope != "" {
		previous.Scopes = strings.Fields(token.Scope)
	}
	return previous, nil
}

func (s *credentialSource) AccessToken(ctx context.Context, rejected string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil && s.credential.ExpiresAt.After(time.Now().Add(30*time.Second)) && (rejected == "" || rejected != s.credential.AccessToken) {
		if !HasCalendarScopes(s.credential.Scopes) {
			return "", ErrMissingConsent
		}
		return s.credential.AccessToken, nil
	}
	if s.persist == nil {
		return "", errors.New("google_calendar_credential_persistence_required")
	}
	if s.pending == nil {
		if s.credential.ClientID == "" || s.credential.RefreshToken == "" {
			return "", errors.New("google_calendar_reauthorization_required")
		}
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.credential.RefreshToken}, "client_id": {s.credential.ClientID}}
		if err := s.addClientSecret(form); err != nil {
			return "", err
		}
		fresh, err := s.exchangeToken(ctx, form, s.credential)
		if err != nil {
			return "", err
		}
		s.pending = &fresh
	}
	saved := *s.pending
	saved.Scopes = append([]string(nil), saved.Scopes...)
	if err := s.persist(ctx, saved); err != nil {
		return "", errors.New("google_calendar_credential_persistence_failed")
	}
	s.credential = *s.pending
	s.pending = nil
	if !HasCalendarScopes(s.credential.Scopes) {
		return "", ErrMissingConsent
	}
	return s.credential.AccessToken, nil
}

func (s *credentialSource) setClientSecret(load func() ([]byte, error)) {
	s.mu.Lock()
	s.clientSecret = load
	s.mu.Unlock()
}

func (s *credentialSource) addClientSecret(form url.Values) error {
	if s.clientSecret == nil {
		return nil
	}
	secret, err := s.clientSecret()
	if err != nil || len(secret) == 0 {
		return errors.New("google_calendar_client_secret_unavailable")
	}
	form.Set("client_secret", string(secret))
	for i := range secret {
		secret[i] = 0
	}
	return nil
}
