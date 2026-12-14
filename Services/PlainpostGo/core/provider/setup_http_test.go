package provider

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
)

func TestGoogleSetupHTTPUsesFixedEndpointsExactFormAndOptionalSecret(t *testing.T) {
	for _, tc := range []struct {
		name       string
		withSecret bool
		wantSecret bool
	}{
		{name: "without optional client secret"},
		{name: "with mounted client secret", withSecret: true, wantSecret: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tokenRequest, profileRequest *http.Request
			var tokenForm url.Values
			client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
				if request.URL.String() == googleTokenEndpoint {
					if err := request.ParseForm(); err != nil {
						return nil, err
					}
					tokenRequest = request.Clone(request.Context())
					tokenForm = request.Form
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"access_token":"synthetic-access-token-marker","refresh_token":"synthetic-refresh-token-marker","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`)}}, nil
				}
				if request.URL.String() == googleProfileEndpoint {
					profileRequest = request.Clone(request.Context())
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"emailAddress":"USER@Example.Test"}`)}}, nil
				}
				return nil, errors.New("unexpected endpoint")
			})}
			config := GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"}
			var loadedSecret []byte
			var loader GoogleClientSecretLoader
			if tc.withSecret {
				loadedSecret = []byte("synthetic-client-secret-marker")
				loader = func() ([]byte, error) { return loadedSecret, nil }
			}
			adapter, err := newGoogleHTTPAdapter(client, config, loader)
			if err != nil {
				t.Fatal(err)
			}
			token, err := adapter.Exchange(context.Background(), googleTokenRequest{authorizationCode: "synthetic-authorization-code-marker", clientID: config.ClientID, redirectURI: config.RedirectURI, codeVerifier: strings.Repeat("a", 64), scope: gmailMailScope})
			if err != nil {
				t.Fatalf("Exchange() = %v", err)
			}
			profile, err := adapter.Profile(context.Background(), token.accessToken)
			if err != nil || profile.emailAddress != "USER@Example.Test" {
				t.Fatalf("Profile() = %#v, %v", profile, err)
			}
			if tokenRequest == nil || profileRequest == nil {
				t.Fatal("fixed Google endpoints were not called")
			}
			if tokenRequest.Method != http.MethodPost || tokenRequest.URL.Scheme != "https" || tokenRequest.URL.Host != "oauth2.googleapis.com" || tokenRequest.URL.Path != "/token" || tokenRequest.URL.RawQuery != "" || tokenRequest.URL.User != nil {
				t.Fatalf("token request = %#v", tokenRequest.URL)
			}
			for name, want := range map[string]string{"grant_type": "authorization_code", "code": "synthetic-authorization-code-marker", "client_id": config.ClientID, "redirect_uri": config.RedirectURI, "code_verifier": strings.Repeat("a", 64), "scope": gmailMailScope} {
				if got := tokenForm.Get(name); got != want {
					t.Fatalf("token form %s = %q, want %q", name, got, want)
				}
			}
			if got, present := tokenForm["client_secret"]; present != tc.wantSecret || (present && (len(got) != 1 || got[0] != "synthetic-client-secret-marker")) {
				t.Fatalf("client_secret = %#v, present=%t", got, present)
			}
			if tc.withSecret && string(loadedSecret) != strings.Repeat("\x00", len(loadedSecret)) {
				t.Fatal("exchange retained loaded client secret")
			}
			if profileRequest.Method != http.MethodGet || profileRequest.URL.Scheme != "https" || profileRequest.URL.Host != "gmail.googleapis.com" || profileRequest.URL.Path != "/gmail/v1/users/me/profile" || profileRequest.URL.RawQuery != "" || profileRequest.Header.Get("Authorization") != "Bearer synthetic-access-token-marker" {
				t.Fatalf("profile request = %#v", profileRequest)
			}
		})
	}
}

func TestGoogleSetupHTTPRejectsRedirectsBadResponsesAndSecretLeaks(t *testing.T) {
	marker := "synthetic-provider-body-marker"
	for _, tc := range []struct {
		name     string
		response func() *http.Response
		profile  bool
	}{
		{name: "redirect", response: func() *http.Response {
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": []string{"https://wrong.example.test"}, "Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(marker)}}
		}},
		{name: "oversized headers", response: func() *http.Response {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}, "X-Large": []string{strings.Repeat("h", 64<<10)}}, Body: ioNopCloser{strings.NewReader(`{}`)}}
		}},
		{name: "unexpected success status", response: func() *http.Response {
			return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{}`)}}
		}},
		{name: "content type prefix", response: func() *http.Response {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/jsonp"}}, Body: ioNopCloser{strings.NewReader(`{}`)}}
		}},
		{name: "oversized token body", response: func() *http.Response {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"access_token":"` + strings.Repeat("a", 64<<10) + `"}`)}}
		}},
		{name: "non JSON profile", profile: true, response: func() *http.Response {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: ioNopCloser{strings.NewReader(marker)}}
		}},
		{name: "oversized profile", profile: true, response: func() *http.Response {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"emailAddress":"` + strings.Repeat("a", 64<<10) + `"}`)}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) { return tc.response(), nil })}
			adapter, err := newGoogleHTTPAdapter(client, GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var callErr error
			if tc.profile {
				_, callErr = adapter.Profile(context.Background(), "synthetic-access-token-marker")
			} else {
				_, callErr = adapter.Exchange(context.Background(), googleTokenRequest{authorizationCode: "synthetic-auth-code-marker", clientID: "client.apps.googleusercontent.com", redirectURI: "https://node.example.test/oauth/google", codeVerifier: strings.Repeat("a", 64), scope: gmailMailScope})
			}
			if !errors.Is(callErr, ErrAuthentication) || strings.Contains(callErr.Error(), marker) || strings.Contains(callErr.Error(), "synthetic-auth-code-marker") || strings.Contains(callErr.Error(), "synthetic-access-token-marker") || strings.Contains(callErr.Error(), "synthetic-client-secret-marker") {
				t.Fatalf("fixed Google HTTP error = %v", callErr)
			}
		})
	}
}

func TestGoogleSetupHTTPRedactsClientSecretLoaderFailure(t *testing.T) {
	adapter, err := newGoogleHTTPAdapter(&http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("token request reached network after client-secret loader failure")
		return nil, nil
	})}, GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"}, func() ([]byte, error) { return nil, errors.New("synthetic-exchange-secret-loader-marker") })
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Exchange(context.Background(), googleTokenRequest{authorizationCode: "synthetic-auth-code-marker", clientID: "client.apps.googleusercontent.com", redirectURI: "https://node.example.test/oauth/google", codeVerifier: strings.Repeat("a", 64), scope: gmailMailScope})
	if !errors.Is(err, ErrAuthentication) || strings.Contains(err.Error(), "synthetic-exchange-secret-loader-marker") || strings.Contains(err.Error(), "synthetic-auth-code-marker") {
		t.Fatalf("client secret loader error = %v", err)
	}
}

func TestGoogleSetupHTTPRejectsNonNilEmptyClientSecretLoader(t *testing.T) {
	adapter, err := newGoogleHTTPAdapter(&http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("token request reached network after empty confidential-secret loader")
		return nil, nil
	})}, GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"}, func() ([]byte, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Exchange(context.Background(), googleTokenRequest{authorizationCode: "synthetic-auth-code-marker", clientID: "client.apps.googleusercontent.com", redirectURI: "https://node.example.test/oauth/google", codeVerifier: strings.Repeat("a", 64), scope: gmailMailScope})
	if !errors.Is(err, ErrAuthentication) {
		t.Fatalf("empty confidential-secret loader = %v", err)
	}
}

func TestGoogleSetupHTTPRejectsUntrustedExchangeCoordinatesBeforeNetworkIO(t *testing.T) {
	config := GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"}
	adapter, err := newGoogleHTTPAdapter(&http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("untrusted Exchange coordinates reached network")
		return nil, nil
	})}, config, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []googleTokenRequest{
		{endpoint: "http://oauth2.googleapis.com/token", authorizationCode: "synthetic-authorization-code-marker", clientID: config.ClientID, redirectURI: config.RedirectURI, codeVerifier: strings.Repeat("a", 64), scope: gmailMailScope},
		{endpoint: googleTokenEndpoint, authorizationCode: "synthetic-authorization-code-marker", clientID: "other.apps.googleusercontent.com", redirectURI: config.RedirectURI, codeVerifier: strings.Repeat("a", 64), scope: gmailMailScope},
		{endpoint: googleTokenEndpoint, authorizationCode: "synthetic-authorization-code-marker", clientID: config.ClientID, redirectURI: "https://other.example.test/oauth/google", codeVerifier: strings.Repeat("a", 64), scope: gmailMailScope},
		{endpoint: googleTokenEndpoint, authorizationCode: "synthetic-authorization-code-marker", clientID: config.ClientID, redirectURI: config.RedirectURI, codeVerifier: strings.Repeat("a", 64), scope: "wrong"},
	} {
		if _, err := adapter.Exchange(context.Background(), request); !errors.Is(err, ErrAuthentication) {
			t.Fatalf("Exchange(%#v) = %v", request, err)
		}
	}
}

// Keep the test's expiry expectation explicit: setup credentials must be
// refreshable by the already-tested single-writer rotation path.
func TestProvisionedGoogleCredentialUsesExistingRefreshDocument(t *testing.T) {
	credential, err := marshalGmailCredential(oauthCredential{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", ExpiresAt: time.Now().UTC().Add(time.Hour).Truncate(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseGmailCredential(credential, time.Now())
	if err != nil || parsed.RefreshToken != "synthetic-refresh-token-marker" {
		t.Fatalf("parseGmailCredential() = %#v, %v", parsed, err)
	}
}

func TestGoogleOpenerUsesValidatedOAuthRuntimeConfigurationAndWipesConfidentialSecret(t *testing.T) {
	t.Setenv("PLAINPOST_GOOGLE_OAUTH_CLIENT_ID", "attacker.apps.googleusercontent.com")
	account := setupAccount(t, "88888888-8888-4888-8888-888888888896")
	logical := setupLogical(t, 6)
	ref, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	store := newSetupSecretStore()
	initial, err := marshalGmailCredential(oauthCredential{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", ExpiresAt: time.Now().UTC().Add(time.Hour).Truncate(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), ref, initial); err != nil {
		t.Fatal(err)
	}
	confidentialSecret := []byte("synthetic-confidential-secret-marker")
	loaderCalls := 0
	opener, err := NewOpener(GoogleOAuthRuntimeConfig{ClientID: "validated.apps.googleusercontent.com", ClientSecretLoader: func() ([]byte, error) { loaderCalls++; return confidentialSecret, nil }})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := opener.Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGmail, IMAPUsername: "user@example.test", SMTPUsername: "user@example.test"}, store)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	requestedClientID, requestedSecret := "", ""
	client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != googleTokenEndpoint {
			return nil, errors.New("unexpected OAuth endpoint")
		}
		if err := request.ParseForm(); err != nil {
			return nil, err
		}
		requestedClientID, requestedSecret = request.Form.Get("client_id"), request.Form.Get("client_secret")
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"access_token":"synthetic-rotated-access-marker","refresh_token":"synthetic-rotated-refresh-marker","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`)}}, nil
	})}
	if _, err := opened.(*session).refreshOAuth(context.Background(), client, time.Now); err != nil {
		t.Fatalf("refreshOAuth() = %v", err)
	}
	if requestedClientID != "validated.apps.googleusercontent.com" || requestedSecret != "synthetic-confidential-secret-marker" || loaderCalls != 1 {
		t.Fatalf("refresh OAuth config = %q/%q/%d", requestedClientID, requestedSecret, loaderCalls)
	}
	if string(confidentialSecret) != strings.Repeat("\x00", len(confidentialSecret)) {
		t.Fatal("refresh retained loaded confidential client secret")
	}
	persisted, err := store.Get(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseGmailCredential(persisted, time.Now())
	if err != nil || parsed.RefreshToken != "synthetic-rotated-refresh-marker" {
		t.Fatalf("rotated persisted credential = %#v, %v", parsed, err)
	}
}

func TestGoogleOpenerRefreshRedactsSecretLoaderFailureAndOmitsOptionalSecret(t *testing.T) {
	account := setupAccount(t, "88888888-8888-4888-8888-888888888897")
	logical := setupLogical(t, 7)
	ref, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	credential, err := marshalGmailCredential(oauthCredential{AccessToken: "synthetic-access-token-marker", RefreshToken: "synthetic-refresh-token-marker", ExpiresAt: time.Now().UTC().Add(time.Hour).Truncate(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		loader     GoogleClientSecretLoader
		wantSecret bool
		wantErr    bool
	}{
		{name: "public client omits secret"},
		{name: "loader failure is redacted", loader: func() ([]byte, error) { return nil, errors.New("synthetic-secret-loader-marker") }, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newSetupSecretStore()
			if err := store.Put(context.Background(), ref, credential); err != nil {
				t.Fatal(err)
			}
			opener, err := NewOpener(GoogleOAuthRuntimeConfig{ClientID: "validated.apps.googleusercontent.com", ClientSecretLoader: tc.loader})
			if err != nil {
				t.Fatal(err)
			}
			opened, err := opener.Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGmail, IMAPUsername: "user@example.test", SMTPUsername: "user@example.test"}, store)
			if err != nil {
				t.Fatal(err)
			}
			defer opened.Close()
			secretPresent := false
			client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
				if err := request.ParseForm(); err != nil {
					return nil, err
				}
				_, secretPresent = request.Form["client_secret"]
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"access_token":"synthetic-rotated-access-marker","refresh_token":"synthetic-rotated-refresh-marker","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`)}}, nil
			})}
			_, err = opened.(*session).refreshOAuth(context.Background(), client, time.Now)
			if tc.wantErr {
				if !errors.Is(err, ErrAuthentication) || strings.Contains(err.Error(), "synthetic-secret-loader-marker") {
					t.Fatalf("loader failure = %v", err)
				}
				return
			}
			if err != nil || secretPresent != tc.wantSecret {
				t.Fatalf("public refresh = %v, secret present=%t", err, secretPresent)
			}
		})
	}
}
