// Package calendar is the device's calendar engine (decision 15 as revised by SPEC-H 8.1 here: a Direct Google
// account's calendar on its own Google Calendar grant; the coordinator and worker over core-calendar.sqlite land
// with P7-e1).
package calendar

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// GoogleTokens is the account engine's Google Calendar grant (*accounts.Engine, calendar_grant.go; SPEC-H 8.1): the
// calendar's own Google sign-in, apart from the mail credential whatever the mail signs in with.
type GoogleTokens interface {
	GoogleCalendarAccessToken(ctx context.Context, accountID, rejected string, adopt bool) (accounts.GoogleToken, error)
	InstallGoogleCalendarGrant(ctx context.Context, accountID string, code accounts.GoogleAuthorizationCode, verify func(context.Context, string) error) (accounts.GoogleToken, error)
	ForgetGoogleCalendarGrant(ctx context.Context, accountID string) error
	DeleteGoogleCalendarGrant(ctx context.Context, accountID string) error
}

var _ GoogleTokens = (*accounts.Engine)(nil)

// GoogleTokenSource is the device's google.TokenSource for one Direct Google account's calendar. It never refreshes
// or persists: it asks the account engine, which holds the calendar grant's refresh token and its cached access
// token, so two calendar requests that find the token expired cause one refresh. The calendar runs on the token only
// when its answer named both calendar scopes; otherwise the connection needs calendar access. Mail is never involved.
type GoogleTokenSource struct {
	tokens  GoogleTokens
	account string
	adopt   bool
}

var _ google.TokenSource = (*GoogleTokenSource)(nil)

// NewGoogleTokenSource is the token source of accountID's calendar for a new setup: the account's calendar grant
// only.
func NewGoogleTokenSource(tokens GoogleTokens, accountID string) *GoogleTokenSource {
	return &GoogleTokenSource{tokens: tokens, account: accountID}
}

// NewConnectedGoogleTokenSource is the token source of a Google connection already set up: the calendar grant, or,
// once, the mail grant the calendar ran on before SPEC-H 8.1 (the account engine's migration, calendar_grant.go).
func NewConnectedGoogleTokenSource(tokens GoogleTokens, accountID string) *GoogleTokenSource {
	return &GoogleTokenSource{tokens: tokens, account: accountID, adopt: true}
}

// AccessToken answers the calendar's access token. A grant without the calendar scopes, or no calendar grant at
// all, is google.ErrMissingConsent, before any Calendar API call.
func (s *GoogleTokenSource) AccessToken(ctx context.Context, rejected string) (string, error) {
	if s == nil || s.tokens == nil {
		return "", ErrGoogleTokensUnavailable
	}
	got, err := s.tokens.GoogleCalendarAccessToken(ctx, s.account, rejected, s.adopt)
	var missing *accounts.CredentialError
	if errors.As(err, &missing) && errors.Is(missing.Err, host.ErrSecretNotFound) {
		return "", google.ErrMissingConsent
	}
	if err != nil {
		return "", err
	}
	if !got.Calendar {
		return "", google.ErrMissingConsent
	}
	if rejected != "" && got.AccessToken == rejected {
		// The refresher answered the token the API just refused: no newer one
		// exists, so the request is not retried with it.
		return "", errGoogleTokenStillRejected
	}
	return got.AccessToken, nil
}

// ErrGoogleTokensUnavailable is a token source with no account engine.
var ErrGoogleTokensUnavailable = errors.New("google_calendar_tokens_unavailable")

var errGoogleTokenStillRejected = errors.New("google_calendar_reauthorization_required")

// GoogleAccess is what a Direct Google calendar failure means for the
// account's calendar access (core-api-v1 CalendarAccessState values).
type GoogleAccess string

const (
	// GoogleAccessNeedsCalendarAccess: the calendar has no grant, or its
	// grant lacks the calendar scopes (left unticked at consent, or removed at
	// Google later). Only a new consent (Connect Google Calendar) fixes it.
	GoogleAccessNeedsCalendarAccess GoogleAccess = "needsCalendarAccess"
	// GoogleAccessSignInAgain: Google refused the calendar grant
	// (invalid_grant): the calendar connects Google Calendar again. Mail is
	// untouched (its own credential, SPEC-H 8.1).
	GoogleAccessSignInAgain GoogleAccess = "signInAgain"
)

// GoogleAccessProblem classifies a Direct Google calendar failure as an access
// problem, or answers false for any other failure (a transient or provider
// one the connection keeps its state through).
func GoogleAccessProblem(err error) (GoogleAccess, bool) {
	if err == nil {
		return "", false
	}
	if google.NeedsCalendarAccess(err) {
		return GoogleAccessNeedsCalendarAccess, true
	}
	var refused *accounts.ProviderError
	if errors.As(err, &refused) && refused.Failure != nil {
		f := refused.Failure
		if f.Message == accounts.NeedsSignInMessage || accounts.ClassifyRefreshFailure(provider.OAuthGoogle, f) == accounts.RefreshReauthorize || f.Message == "scope_missing" {
			return GoogleAccessSignInAgain, true
		}
	}
	return "", false
}
