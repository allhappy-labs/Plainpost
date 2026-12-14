package provider

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestOAuthRefreshIsSingleWriterPersistBeforeUseAndOneRetryOnly catches using
// a rotated token before its replacement credential has been persisted.
func TestOAuthRefreshIsSingleWriterPersistBeforeUseAndOneRetryOnly(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" || r.Method != http.MethodPost {
			t.Fatalf("refresh request = %s %s", r.Method, r.URL.Path)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if got := r.Form.Get("grant_type"); got != "refresh_token" {
			t.Fatalf("grant_type = %q", got)
		}
		if got := r.Form.Get("client_id"); got != "synthetic-client-id.apps.example.invalid" {
			t.Fatalf("client_id = %q", got)
		}
		if _, exists := r.Form["client_secret"]; exists {
			t.Fatal("refresh request included a client secret parameter")
		}
		if got := r.Form.Get("refresh_token"); got != "synthetic-refresh-marker" {
			t.Fatalf("refresh_token = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"synthetic-new-access-marker","refresh_token":"synthetic-new-refresh-marker","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`))
	}))
	certificate, roots := localCertificate(t, "oauth2.googleapis.com")
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()

	listenerAddress := server.Listener.Addr().String()
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, listenerAddress)
		},
	}}
	account, err := identity.ParseAccountID("44444444-4444-4444-8444-444444444444")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	current := oauthCredential{AccessToken: "synthetic-access-marker", RefreshToken: "synthetic-refresh-marker", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	stored, err := marshalGmailCredential(current)
	if err != nil {
		t.Fatal(err)
	}
	// A refresh persists only over the credential it refreshed from.
	store := &recordingSecretStore{value: stored}
	updated, err := refreshGmailCredential(context.Background(), ref, store, current, GoogleOAuthRuntimeConfig{ClientID: "synthetic-client-id.apps.example.invalid"}, client, time.Now)
	if err != nil {
		t.Fatalf("refreshGmailCredential() = %v", err)
	}
	if updated.AccessToken != "synthetic-new-access-marker" || updated.RefreshToken != "synthetic-new-refresh-marker" || store.puts != 1 {
		t.Fatalf("updated = %#v, puts = %d", updated, store.puts)
	}
	var persisted struct {
		Provider string   `json:"provider"`
		Scopes   []string `json:"scopes"`
	}
	if err := json.Unmarshal(store.putValue, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.Provider != "gmail" || len(persisted.Scopes) != 1 || persisted.Scopes[0] != gmailMailScope {
		t.Fatalf("persisted policy = %#v", persisted)
	}
}

// TestGmailRefreshRejectsRedirectAndContentFreeErrors catches a token endpoint
// redirect or provider body escaping the closed authentication error boundary.
func TestGmailRefreshRejectsRedirectAndContentFreeErrors(t *testing.T) {
	marker := "synthetic-oauth-response-marker"
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": []string{"https://wrong.example.invalid/"}, "Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(marker)}}, nil
	})}
	_, err := refreshGmailCredential(context.Background(), host.SecretRef{}, &recordingSecretStore{}, oauthCredential{AccessToken: "synthetic-access-marker", RefreshToken: "synthetic-refresh-marker", ExpiresAt: time.Now().UTC()}, GoogleOAuthRuntimeConfig{ClientID: "synthetic-client-id.apps.example.invalid"}, client, time.Now)
	if !errors.Is(err, ErrAuthentication) || strings.Contains(err.Error(), marker) {
		t.Fatalf("refresh error = %v", err)
	}
}

// TestGmailRefreshAllowsOnlyOneAttemptPerAccessGeneration catches repeated
// refresh attempts after the same rejected access token.
func TestGmailRefreshAllowsOnlyOneAttemptPerAccessGeneration(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"access_token":"synthetic-new-access-marker","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`)}}, nil
	})}
	stored, err := marshalGmailCredential(oauthCredential{AccessToken: "synthetic-access-marker", RefreshToken: "synthetic-refresh-marker", ExpiresAt: time.Now().UTC().Truncate(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	session := &session{store: &recordingSecretStore{value: stored}, ref: host.SecretRef{}, oauth: &oauthCredential{AccessToken: "synthetic-access-marker", RefreshToken: "synthetic-refresh-marker", ExpiresAt: time.Now().UTC()}, googleOAuth: GoogleOAuthRuntimeConfig{ClientID: "synthetic-client-id.apps.example.invalid"}}
	if _, err := session.refreshOAuth(context.Background(), client, time.Now); err != nil {
		t.Fatalf("first refresh = %v", err)
	}
	// Simulate the same rejected access generation being presented again by an
	// authentication path after its first refresh attempt.
	session.oauth = &oauthCredential{AccessToken: "synthetic-access-marker", RefreshToken: "synthetic-refresh-marker", ExpiresAt: time.Now().UTC()}
	if _, err := session.refreshOAuth(context.Background(), client, time.Now); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("second refresh error = %v, want ErrAuthentication", err)
	}
	if requests != 1 {
		t.Fatalf("refresh requests = %d, want 1", requests)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

type ioNopCloser struct{ *strings.Reader }

func (ioNopCloser) Close() error { return nil }
