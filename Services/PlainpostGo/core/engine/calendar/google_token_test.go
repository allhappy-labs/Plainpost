package calendar

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
)

type fakeGoogleTokens struct {
	got      accounts.GoogleToken
	err      error
	rejected []string
	adopted  []bool
	account  string
}

func (f *fakeGoogleTokens) GoogleCalendarAccessToken(_ context.Context, accountID, rejected string, adopt bool) (accounts.GoogleToken, error) {
	f.account = accountID
	f.rejected = append(f.rejected, rejected)
	f.adopted = append(f.adopted, adopt)
	return f.got, f.err
}

func (f *fakeGoogleTokens) InstallGoogleCalendarGrant(context.Context, string, accounts.GoogleAuthorizationCode, func(context.Context, string) error) (accounts.GoogleToken, error) {
	return f.got, f.err
}

func (f *fakeGoogleTokens) ForgetGoogleCalendarGrant(context.Context, string) error { return nil }

func (f *fakeGoogleTokens) DeleteGoogleCalendarGrant(context.Context, string) error { return nil }

// The grant's account is the mail account's: case aside, and for Gmail as Google reads a name (dots, +tags).
func TestSameGoogleAccount(t *testing.T) {
	for _, c := range []struct {
		primary, mail string
		same          bool
	}{
		{"me@example.com", "me@example.com", true},
		{"Me@Example.com", "me@example.com", true},
		{"ada.lovelace@gmail.com", "adalovelace+mail@googlemail.com", true},
		{"ada.lovelace@example.com", "adalovelace@example.com", false},
		{"bob@gmail.com", "ada@gmail.com", false},
		{"", "ada@gmail.com", false},
	} {
		if got := SameGoogleAccount(c.primary, c.mail); got != c.same {
			t.Errorf("%q vs %q: %v, want %v", c.primary, c.mail, got, c.same)
		}
	}
}

func TestGoogleTokenSourceAsksTheAccountsRefresher(t *testing.T) {
	tokens := &fakeGoogleTokens{got: accounts.GoogleToken{AccessToken: "A1", Calendar: true}}
	source := NewGoogleTokenSource(tokens, "acc")
	if token, err := source.AccessToken(context.Background(), ""); err != nil || token != "A1" || tokens.account != "acc" {
		t.Fatal(token, err)
	}
	// The refresher answered the refused token again: no newer one exists.
	if _, err := source.AccessToken(context.Background(), "A1"); err == nil || google.NeedsCalendarAccess(err) {
		t.Fatal(err)
	}
	if fmt.Sprint(tokens.rejected) != "[ A1]" {
		t.Fatal(tokens.rejected)
	}
	tokens.got.Calendar = false
	if _, err := source.AccessToken(context.Background(), ""); !google.NeedsCalendarAccess(err) {
		t.Fatal(err)
	}
	refused := &accounts.ProviderError{Failure: &failure.ProviderFailure{Kind: failure.AuthFailed, HTTPStatus: 400, Message: "invalid_grant"}}
	tokens.err = refused
	if _, err := source.AccessToken(context.Background(), ""); !errors.Is(err, refused) {
		t.Fatal(err)
	}
	// No calendar grant at all: the calendar needs access (Connect Google Calendar).
	tokens.err = &accounts.CredentialError{Err: host.ErrSecretNotFound}
	if _, err := source.AccessToken(context.Background(), ""); !google.NeedsCalendarAccess(err) {
		t.Fatal(err)
	}
	// A new setup never adopts the mail grant; a connection already set up may, once.
	tokens.err = nil
	tokens.adopted = nil
	_, _ = NewConnectedGoogleTokenSource(tokens, "acc").AccessToken(context.Background(), "")
	_, _ = source.AccessToken(context.Background(), "")
	if fmt.Sprint(tokens.adopted) != "[true false]" {
		t.Fatal(tokens.adopted)
	}
	var none *GoogleTokenSource
	if _, err := none.AccessToken(context.Background(), ""); !errors.Is(err, ErrGoogleTokensUnavailable) {
		t.Fatal(err)
	}
}

func TestGoogleAccessProblem(t *testing.T) {
	signIn := func(f failure.ProviderFailure) error {
		return fmt.Errorf("sync: %w", &accounts.ProviderError{Failure: &f})
	}
	for _, c := range []struct {
		err  error
		want GoogleAccess
	}{
		{google.ErrMissingConsent, GoogleAccessNeedsCalendarAccess},
		{&google.APIError{Status: 403, Code: google.CodeInsufficientScope}, GoogleAccessNeedsCalendarAccess},
		{signIn(failure.ProviderFailure{Kind: failure.AuthFailed, Message: accounts.NeedsSignInMessage}), GoogleAccessSignInAgain},
		{signIn(failure.ProviderFailure{Kind: failure.AuthFailed, HTTPStatus: 400, Message: "invalid_grant"}), GoogleAccessSignInAgain},
		{signIn(failure.ProviderFailure{Kind: failure.AuthFailed, HTTPStatus: 200, Message: "scope_missing"}), GoogleAccessSignInAgain},
		{signIn(failure.ProviderFailure{Kind: failure.Unavailable, HTTPStatus: 503}), ""},
		{signIn(failure.ProviderFailure{Kind: failure.Rejected, HTTPStatus: 401, Message: "invalid_client"}), ""},
		{&google.APIError{Status: 403, Code: "google_calendar_permission_denied"}, ""},
		{&google.APIError{Status: 401, Code: "google_calendar_reauthorization_required"}, ""},
		{nil, ""},
	} {
		got, ok := GoogleAccessProblem(c.err)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("%v: %q %v, want %q", c.err, got, ok, c.want)
		}
	}
}

// The calendar's scopes are one set: the ones core/provider keeps in a Gmail credential, the ones the
// account engine reads in a token answer, and the ones core/calendar/google needs.
func TestGoogleCalendarScopesAreOneSet(t *testing.T) {
	scopes := provider.GoogleCalendarScopes()
	if !google.HasCalendarScopes(scopes) || google.HasCalendarScopes(scopes[:1]) || google.HasCalendarScopes(scopes[1:]) {
		t.Fatal("core/calendar/google needs other calendar scopes than core/provider keeps")
	}
	if !accounts.CheckGrantedScopes("google", append([]string{provider.GmailMailScope}, scopes...)).Calendar ||
		accounts.CheckGrantedScopes("google", []string{provider.GmailMailScope, scopes[0]}).Calendar ||
		!accounts.CheckGrantedScopes("google-calendar", scopes).Calendar ||
		accounts.CheckGrantedScopes("google-calendar", scopes[1:]).Calendar {
		t.Fatal("the account engine reads other calendar scopes than core/provider keeps")
	}
}
