package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
)

const microsoftInternalTestClient = "5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21"

func microsoftTokenResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

// withMicrosoftTestIdentity gives a test credential the v2 identity: Ada
// signed in to her own mailbox, delegated.
func withMicrosoftTestIdentity(credential oauthCredential) oauthCredential {
	credential.Subject = CredentialSubject{Issuer: microsoftCredentialIssuer, ID: "00000000-0000-0000-0000-0000000000aa", Address: "ada@contoso.example"}
	credential.Mailbox, credential.Grant = "ada@contoso.example", GrantDelegated
	return credential
}

func microsoftTestCredential(t *testing.T) (oauthCredential, []byte) {
	t.Helper()
	current := withMicrosoftTestIdentity(oauthCredential{AccessToken: "synthetic-old-access", RefreshToken: "synthetic-old-refresh", ExpiresAt: time.Now().UTC().Truncate(time.Second)})
	stored, err := marshalMicrosoftCredential(current)
	if err != nil {
		t.Fatal(err)
	}
	return current, stored
}

const microsoftRotatedBody = `{"access_token":"synthetic-new-access","refresh_token":"synthetic-new-refresh","token_type":"Bearer","expires_in":3600,"scope":"https://outlook.office.com/IMAP.AccessAsUser.All https://outlook.office.com/SMTP.Send"}`

func TestMicrosoftRefreshPersistsTheRotatedToken(t *testing.T) {
	current, stored := microsoftTestCredential(t)
	store := &recordingSecretStore{value: stored}
	client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != "https://login.microsoftonline.com/common/oauth2/v2.0/token" {
			t.Errorf("token endpoint = %s", request.URL)
		}
		return microsoftTokenResponse(http.StatusOK, microsoftRotatedBody), nil
	})}
	updated, err := refreshMicrosoftCredential(context.Background(), host.SecretRef{}, store, current, MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient}, client, time.Now)
	if err != nil {
		t.Fatalf("refresh = %v", err)
	}
	if updated.AccessToken != "synthetic-new-access" || updated.RefreshToken != "synthetic-new-refresh" {
		t.Fatalf("updated = %+v", updated)
	}
	persisted, err := parseMicrosoftCredential(store.putValue, time.Now())
	if err != nil || persisted.RefreshToken != "synthetic-new-refresh" {
		t.Fatalf("persisted = %+v, %v", persisted, err)
	}
}

// A response without a new refresh token keeps the current one.
func TestMicrosoftRefreshKeepsTheTokenWhenNoneIsReturned(t *testing.T) {
	current, stored := microsoftTestCredential(t)
	store := &recordingSecretStore{value: stored}
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return microsoftTokenResponse(http.StatusOK, `{"access_token":"synthetic-new-access","token_type":"Bearer","expires_in":3600}`), nil
	})}
	updated, err := refreshMicrosoftCredential(context.Background(), host.SecretRef{}, store, current, MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient}, client, time.Now)
	if err != nil || updated.RefreshToken != current.RefreshToken {
		t.Fatalf("refresh = %+v, %v", updated, err)
	}
}

func TestMicrosoftRefreshSendsSecretOnlyWhenConfigured(t *testing.T) {
	for _, tc := range []struct {
		name   string
		loader GoogleClientSecretLoader
		want   string
	}{
		{name: "public client"},
		{name: "confidential client", loader: func() ([]byte, error) { return []byte("synthetic-client-secret"), nil }, want: "synthetic-client-secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current, stored := microsoftTestCredential(t)
			var form url.Values
			client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(request.Body)
				form, _ = url.ParseQuery(string(body))
				return microsoftTokenResponse(http.StatusOK, microsoftRotatedBody), nil
			})}
			config := MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient, ClientSecretLoader: tc.loader}
			if _, err := refreshMicrosoftCredential(context.Background(), host.SecretRef{}, &recordingSecretStore{value: stored}, current, config, client, time.Now); err != nil {
				t.Fatalf("refresh = %v", err)
			}
			if form.Get("client_secret") != tc.want || form.Get("client_id") != microsoftInternalTestClient || form.Get("grant_type") != "refresh_token" {
				t.Fatalf("token form = %v", form)
			}
			if !strings.Contains(form.Get("scope"), microsoftIMAPScope) || !strings.Contains(form.Get("scope"), microsoftSMTPScope) {
				t.Fatalf("token scope = %q", form.Get("scope"))
			}
		})
	}
}

func TestMicrosoftInvalidGrantRequiresAuthentication(t *testing.T) {
	current, stored := microsoftTestCredential(t)
	store := &recordingSecretStore{value: stored}
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return microsoftTokenResponse(http.StatusBadRequest, `{"error":"invalid_grant","error_description":"AADSTS700082"}`), nil
	})}
	_, err := refreshMicrosoftCredential(context.Background(), host.SecretRef{}, store, current, MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient}, client, time.Now)
	if !errors.Is(err, ErrAuthentication) {
		t.Fatalf("invalid_grant = %v, want authentication", err)
	}
}

func TestMicrosoftRefreshRetriesRateLimitsAndServerErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{{http.StatusTooManyRequests, `{}`}, {http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`}, {http.StatusBadRequest, `{"error":"temporarily_unavailable"}`}} {
		current, stored := microsoftTestCredential(t)
		client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return microsoftTokenResponse(tc.status, tc.body), nil
		})}
		_, err := refreshMicrosoftCredential(context.Background(), host.SecretRef{}, &recordingSecretStore{value: stored}, current, MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient}, client, time.Now)
		assertRetry(t, err, TagUnavailable, RetrySafe)
	}
}

// A rejected client or secret is the operator's to fix, never "sign in again".
func TestMicrosoftRefreshBlamesTheNodeForARejectedClient(t *testing.T) {
	for _, code := range []string{"invalid_client", "unauthorized_client"} {
		current, stored := microsoftTestCredential(t)
		client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return microsoftTokenResponse(http.StatusUnauthorized, `{"error":"`+code+`"}`), nil
		})}
		_, err := refreshMicrosoftCredential(context.Background(), host.SecretRef{}, &recordingSecretStore{value: stored}, current, MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient}, client, time.Now)
		if providerErr := assertRetry(t, err, TagUnavailable, RetrySafe); providerErr.Detail != DetailNodeConfiguration {
			t.Fatalf("%s detail = %q", code, providerErr.Detail)
		}
	}
}

// A grant that lost a mailbox scope, or a token the store replaced meanwhile,
// stores nothing.
func TestMicrosoftRefreshRefusesAGrantWithoutBothScopes(t *testing.T) {
	current, stored := microsoftTestCredential(t)
	store := &recordingSecretStore{value: stored}
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return microsoftTokenResponse(http.StatusOK, `{"access_token":"a-new-access-token","token_type":"Bearer","expires_in":3600,"scope":"https://outlook.office.com/IMAP.AccessAsUser.All"}`), nil
	})}
	if _, err := refreshMicrosoftCredential(context.Background(), host.SecretRef{}, store, current, MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient}, client, time.Now); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("refresh = %v, want authentication", err)
	}
	if store.puts != 0 {
		t.Fatal("a refused grant replaced the credential")
	}
}

func TestMicrosoftRefreshOnlyPersistsOverTheCredentialItRead(t *testing.T) {
	current, _ := microsoftTestCredential(t)
	replacement, err := marshalMicrosoftCredential(withMicrosoftTestIdentity(oauthCredential{AccessToken: "another-access", RefreshToken: "another-refresh", ExpiresAt: current.ExpiresAt}))
	if err != nil {
		t.Fatal(err)
	}
	store := &recordingSecretStore{value: replacement}
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return microsoftTokenResponse(http.StatusOK, microsoftRotatedBody), nil
	})}
	_, err = refreshMicrosoftCredential(context.Background(), host.SecretRef{}, store, current, MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient}, client, time.Now)
	assertRetry(t, err, TagUnavailable, RetrySafe)
	if store.puts != 0 {
		t.Fatal("a stale refresh overwrote the replaced credential")
	}
}

func TestConcurrentRefreshesShareOneRequest(t *testing.T) {
	current, stored := microsoftTestCredential(t)
	var requests atomic.Int32
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		time.Sleep(20 * time.Millisecond)
		return microsoftTokenResponse(http.StatusOK, microsoftRotatedBody), nil
	})}
	generic := MicrosoftGenericProfile("ada@contoso.example", "Sent", "Trash")
	session := &session{config: SessionConfig{Provider: ProviderGeneric, Generic: &generic}, store: &recordingSecretStore{value: stored}, oauth: &current, microsoftOAuth: MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient}}
	var group sync.WaitGroup
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			updated, err := session.refreshOAuthFrom(context.Background(), current.AccessToken, client, time.Now)
			if err != nil || updated.AccessToken != "synthetic-new-access" {
				t.Errorf("refresh = %+v, %v", updated, err)
			}
		}()
	}
	group.Wait()
	if got := requests.Load(); got != 1 {
		t.Fatalf("token requests = %d, want 1", got)
	}
}

func TestCredentialRefusesTheOtherProvidersScope(t *testing.T) {
	credential := oauthCredential{AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", ExpiresAt: time.Now().UTC().Truncate(time.Second)}
	google, err := marshalGmailCredential(credential)
	if err != nil {
		t.Fatal(err)
	}
	microsoft, err := marshalMicrosoftCredential(withMicrosoftTestIdentity(credential))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseMicrosoftCredential(google, time.Now()); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("a Google document as Microsoft = %v", err)
	}
	if _, err := parseGmailCredential(microsoft, time.Now()); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("a Microsoft document as Google = %v", err)
	}
	// The right issuer with the other issuer's scope is corrupt too.
	mixed := strings.ReplaceAll(strings.ReplaceAll(string(microsoft), microsoftIMAPScope, gmailMailScope), `,"`+microsoftSMTPScope+`"`, "")
	if _, err := parseMicrosoftCredential([]byte(mixed), time.Now()); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("a Google scope in a Microsoft document = %v", err)
	}
	// The stored token is always an Exchange one: Graph scopes in it are corrupt
	// too, alone or beside the mailbox scopes (Graph tokens are never stored).
	for _, scopes := range []string{
		strings.ReplaceAll(string(microsoft), microsoftSMTPScope, microsoftGraphMailSendScope),
		strings.ReplaceAll(string(microsoft), `"`+microsoftSMTPScope+`"`, `"`+microsoftSMTPScope+`","`+microsoftGraphUserReadScope+`"`),
	} {
		if _, err := parseMicrosoftCredential([]byte(scopes), time.Now()); !errors.Is(err, ErrAuthentication) {
			t.Fatalf("a Graph scope in a Microsoft document = %v", err)
		}
	}
	if _, err := parseMicrosoftCredential(microsoft, time.Now()); err != nil {
		t.Fatalf("own document = %v", err)
	}
}

// casSecretStore is the Postgres store's revision compare, with another process's
// sign-in landing between this process's read and its write.
type casSecretStore struct {
	value     []byte
	revision  uint64
	afterRead func(*casSecretStore)
}

func (s *casSecretStore) Put(_ context.Context, _ host.SecretRef, value []byte) error {
	s.value, s.revision = append([]byte(nil), value...), s.revision+1
	return nil
}
func (s *casSecretStore) read() []byte {
	out := append([]byte(nil), s.value...)
	if hook := s.afterRead; hook != nil {
		s.afterRead = nil
		hook(s)
	}
	return out
}
func (s *casSecretStore) Get(context.Context, host.SecretRef) ([]byte, error) {
	return s.read(), nil
}
func (s *casSecretStore) GetRevision(context.Context, host.SecretRef) ([]byte, uint64, error) {
	revision := s.revision
	return s.read(), revision, nil
}
func (s *casSecretStore) PutIfRevision(_ context.Context, _ host.SecretRef, value []byte, expected uint64) error {
	if s.revision != expected {
		return host.ErrSecretConflict
	}
	s.value, s.revision = append([]byte(nil), value...), s.revision+1
	return nil
}
func (s *casSecretStore) Delete(context.Context, host.SecretRef) error { return nil }

// The in-process lane can't see a sign-in on another process of the cell.
func TestARefreshNeverOverwritesASignInFromAnotherProcess(t *testing.T) {
	current, stored := microsoftTestCredential(t)
	fresh, err := marshalMicrosoftCredential(withMicrosoftTestIdentity(oauthCredential{AccessToken: "fresh-access", RefreshToken: "fresh-refresh", ExpiresAt: current.ExpiresAt}))
	if err != nil {
		t.Fatal(err)
	}
	store := &casSecretStore{value: stored, revision: 1, afterRead: func(s *casSecretStore) {
		s.value, s.revision = fresh, s.revision+1
	}}
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return microsoftTokenResponse(http.StatusOK, microsoftRotatedBody), nil
	})}
	_, err = refreshMicrosoftCredential(context.Background(), host.SecretRef{}, store, current, MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient}, client, time.Now)
	assertRetry(t, err, TagUnavailable, RetrySafe)
	if string(store.value) != string(fresh) {
		t.Fatal("a refresh overwrote a sign-in from another process")
	}
}
