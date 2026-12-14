package provider_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// A Gmail account's credential may hold the calendar scopes beside mail's
// (Spec A phase 7, decision 15; Protocol/oauth-v1, credential-v1). Mail must
// keep working on such a credential and on a mail-only one, and a refresh must
// never drop the calendar scopes: mail and calendar share one grant, one token
// and one refresher.
func TestGmailSessionSyncsAndRefreshesWithMailAndCalendarScopes(t *testing.T) {
	const (
		address    = "ada@gmail.com"
		clientID   = "synthetic-client-id.apps.example.invalid"
		refresh    = "synthetic-gmail-refresh"
		newAccess  = "synthetic-gmail-refreshed-access"
		mailScope  = "https://mail.google.com/"
		listScope  = "https://www.googleapis.com/auth/calendar.calendarlist.readonly"
		eventScope = "https://www.googleapis.com/auth/calendar.events"
	)
	for _, tc := range []struct {
		name         string
		scopes       []string
		answer       string
		requestScope []string
	}{
		{name: "mail and calendar", scopes: []string{mailScope, listScope, eventScope}, answer: mailScope + " " + listScope + " " + eventScope, requestScope: nil},
		// Google may answer with fewer scopes than the credential holds; the
		// credential keeps its own until a new consent changes them.
		{name: "mail and calendar, answer names mail only", scopes: []string{mailScope, listScope, eventScope}, answer: mailScope, requestScope: nil},
		{name: "mail only", scopes: []string{mailScope}, answer: mailScope, requestScope: []string{mailScope}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := providertest.Start(t, providertest.Options{Gmail: true, XOAuth2: true, User: address, Password: newAccess})
			imap, smtp := server.Endpoints()
			t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imap, smtp))

			var mu sync.Mutex
			var forms []url.Values
			tokens := &http.Client{Transport: gmailScopesRoundTripper(func(request *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(request.Body)
				if err != nil {
					return nil, err
				}
				form, err := url.ParseQuery(string(raw))
				if err != nil {
					return nil, err
				}
				mu.Lock()
				forms = append(forms, form)
				mu.Unlock()
				body, _ := json.Marshal(map[string]any{"access_token": newAccess, "token_type": "Bearer", "expires_in": 3600, "scope": tc.answer})
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			})}

			opener, err := provider.NewOpener(provider.GoogleOAuthRuntimeConfig{ClientID: clientID})
			if err != nil {
				t.Fatal(err)
			}
			opener.SetHTTPClient(tokens)
			account, logical := gmailTestAccount(t)
			config := provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGmail, IMAPUsername: address, SMTPUsername: address}
			ref, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
			if err != nil {
				t.Fatal(err)
			}
			document, err := json.Marshal(map[string]any{
				"schemaVersion": 1, "provider": "gmail", "tokenType": "Bearer", "accessToken": "synthetic-gmail-expired-access", "refreshToken": refresh,
				"expiresAt": time.Now().Add(-time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339), "scopes": tc.scopes,
			})
			if err != nil {
				t.Fatal(err)
			}
			store := newGmailTestSecretStore()
			if err := store.Put(context.Background(), ref, document); err != nil {
				t.Fatal(err)
			}

			session, err := opener.Open(context.Background(), config, store)
			if err != nil {
				t.Fatalf("Open = %v", err)
			}
			defer session.Close()
			if _, err := session.DiscoverMailboxes(context.Background()); err != nil {
				t.Fatalf("DiscoverMailboxes = %v", err)
			}
			if server.Logins() == 0 {
				t.Fatal("the fake accepted no XOAUTH2 login with the refreshed token")
			}

			mu.Lock()
			defer mu.Unlock()
			if len(forms) != 1 {
				t.Fatalf("token calls = %d, want 1", len(forms))
			}
			if got := forms[0].Get("refresh_token"); got != refresh {
				t.Fatalf("refresh_token = %q", got)
			}
			requested := strings.Fields(forms[0].Get("scope"))
			if !slices.Equal(requested, tc.requestScope) {
				t.Fatalf("refresh asked for %q, want %q", requested, tc.requestScope)
			}
			var stored struct {
				AccessToken string   `json:"accessToken"`
				Scopes      []string `json:"scopes"`
			}
			if err := json.Unmarshal(store.value(t, account, logical, host.SecretKindProviderOAuthCredential), &stored); err != nil {
				t.Fatal(err)
			}
			if stored.AccessToken != newAccess || !slices.Equal(stored.Scopes, tc.scopes) {
				t.Fatalf("stored access %q scopes %q; want the refreshed token and %q", stored.AccessToken, stored.Scopes, tc.scopes)
			}
		})
	}
}

type gmailScopesRoundTripper func(*http.Request) (*http.Response, error)

func (f gmailScopesRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}
