package provider

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
)

const googleBodyMarker = "synthetic-google-body-marker"

func googleStatusClient(status int, body string, transport error) *http.Client {
	return &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		if transport != nil {
			return nil, transport
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(body)}}, nil
	})}
}

type googleFailureCase struct {
	name      string
	status    int
	body      string
	transport error
	want      error
}

// Only a definitive credential rejection blocks an account as authentication:
// transport failures, 5xx, 429 and 408 are transient and must be retried.
func TestGoogleTokenEndpointFailureClassification(t *testing.T) {
	for _, tc := range []googleFailureCase{
		{name: "transport", transport: errors.New(googleBodyMarker), want: ErrUnavailable},
		{name: "500", status: http.StatusInternalServerError, body: googleBodyMarker, want: ErrUnavailable},
		{name: "503", status: http.StatusServiceUnavailable, body: `{"error":"` + googleBodyMarker + `"}`, want: ErrUnavailable},
		{name: "429", status: http.StatusTooManyRequests, body: `{"error":"rate_limit_exceeded"}`, want: ErrUnavailable},
		{name: "408", status: http.StatusRequestTimeout, want: ErrUnavailable},
		{name: "invalid_grant", status: http.StatusBadRequest, body: `{"error":"invalid_grant","error_description":"` + googleBodyMarker + `"}`, want: ErrAuthentication},
		{name: "unauthorized_client", status: http.StatusUnauthorized, body: `{"error":"unauthorized_client"}`, want: ErrAuthentication},
		// The Node's own client secret or redirect is wrong: an operator fix,
		// never the user's credential.
		{name: "invalid_client", status: http.StatusUnauthorized, body: `{"error":"invalid_client","error_description":"Unauthorized"}`, want: ErrUnavailable},
		{name: "redirect_uri_mismatch", status: http.StatusBadRequest, body: `{"error":"redirect_uri_mismatch"}`, want: ErrUnavailable},
		{name: "invalid_request", status: http.StatusBadRequest, body: `{"error":"invalid_request"}`, want: ErrAuthentication},
		{name: "403", status: http.StatusForbidden, body: googleBodyMarker, want: ErrAuthentication},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter, err := newGoogleRefreshHTTPAdapter(googleStatusClient(tc.status, tc.body, tc.transport), GoogleOAuthRuntimeConfig{ClientID: "synthetic-client-id.apps.example.invalid"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = adapter.Refresh(context.Background(), "synthetic-refresh-marker")
			assertGoogleFailure(t, err, tc.want)
		})
	}
}

// A Google OAuth client misconfigured on the Node is reported as unavailable,
// not as the user's authentication, through import and logged by its error code.
func TestGoogleNodeConfigurationIsNotTheUsersAuthentication(t *testing.T) {
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	adapter, err := newGoogleRefreshHTTPAdapter(googleStatusClient(http.StatusUnauthorized, `{"error":"invalid_client"}`, nil), GoogleOAuthRuntimeConfig{ClientID: "synthetic-client-id.apps.example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Refresh(context.Background(), "synthetic-refresh-marker")
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || providerErr.Tag != TagUnavailable || errors.Is(googleCallFailure(context.Background(), err), ErrAuthentication) {
		t.Fatalf("Refresh() with a rejected Node client = %v; want unavailable", err)
	}
	if !strings.Contains(logs.String(), "error=invalid_client") {
		t.Fatalf("log = %q; want the OAuth error code", logs.String())
	}
}

func TestGoogleProfileEndpointFailureClassification(t *testing.T) {
	for _, tc := range []googleFailureCase{
		{name: "transport", transport: errors.New(googleBodyMarker), want: ErrUnavailable},
		{name: "502", status: http.StatusBadGateway, body: googleBodyMarker, want: ErrUnavailable},
		{name: "429", status: http.StatusTooManyRequests, want: ErrUnavailable},
		{name: "403 rate limit", status: http.StatusForbidden, body: `{"error":{"code":403,"message":"` + googleBodyMarker + `","errors":[{"reason":"userRateLimitExceeded"}],"status":"PERMISSION_DENIED"}}`, want: ErrUnavailable},
		{name: "401", status: http.StatusUnauthorized, body: `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`, want: ErrAuthentication},
		{name: "403 insufficient permissions", status: http.StatusForbidden, body: `{"error":{"code":403,"errors":[{"reason":"insufficientPermissions"}],"status":"PERMISSION_DENIED"}}`, want: ErrAuthentication},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter, err := newGoogleRefreshHTTPAdapter(googleStatusClient(tc.status, tc.body, tc.transport), GoogleOAuthRuntimeConfig{ClientID: "synthetic-client-id.apps.example.invalid"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = adapter.Profile(context.Background(), "synthetic-access-marker")
			assertGoogleFailure(t, err, tc.want)
		})
	}
}

// A transient refresh failure keeps its class through the importer, the
// runtime refresh (including a failed credential write) and the session,
// which may refresh the same access generation again afterwards.
func TestGoogleTransientFailuresStayUnavailableEndToEnd(t *testing.T) {
	unavailable := googleStatusClient(http.StatusServiceUnavailable, googleBodyMarker, nil)
	config := GoogleOAuthRuntimeConfig{ClientID: "synthetic-client-id.apps.example.invalid"}
	current := oauthCredential{AccessToken: "synthetic-access-marker", RefreshToken: "synthetic-refresh-marker", ExpiresAt: time.Now().UTC().Truncate(time.Second)}
	_, err := refreshGmailCredential(context.Background(), host.SecretRef{}, &recordingSecretStore{}, current, config, unavailable, time.Now)
	assertGoogleFailure(t, err, ErrUnavailable)

	importer := newTestProviderImport(t, newRecordingSecretStore(), newRecordingImportRepository(), &fakeGoogle{profileEmail: "ada@example.test", refreshErr: NewError(TagUnavailable, RetrySafe, 0, nil)})
	_, err = importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//refresh")})
	assertGoogleFailure(t, err, ErrUnavailable)
	importer = newTestProviderImport(t, newRecordingSecretStore(), newRecordingImportRepository(), &fakeGoogle{profileEmail: "ada@example.test", profileErr: NewError(TagUnavailable, RetrySafe, 0, nil)})
	_, err = importer.ImportGoogleToken(context.Background(), testAccount(t), GoogleTokenImport{Logical: testLogical(t), ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//refresh")})
	assertGoogleFailure(t, err, ErrUnavailable)

	requests := 0
	flaky := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		requests++
		if requests == 1 {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(googleBodyMarker)}}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{"access_token":"synthetic-new-access-marker","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`)}}, nil
	})}
	stored, err := marshalGmailCredential(current)
	if err != nil {
		t.Fatal(err)
	}
	session := &session{store: &recordingSecretStore{value: stored}, ref: host.SecretRef{}, oauth: &current, googleOAuth: config}
	_, err = session.refreshOAuth(context.Background(), flaky, time.Now)
	assertGoogleFailure(t, err, ErrUnavailable)
	if updated, err := session.refreshOAuth(context.Background(), flaky, time.Now); err != nil || updated.AccessToken != "synthetic-new-access-marker" || requests != 2 {
		t.Fatalf("refresh after a transient failure = %v, %v (requests %d); want a second attempt", updated.AccessToken, err, requests)
	}

	failingStore := &recordingSecretStore{value: stored, putErr: errors.New(googleBodyMarker)}
	_, err = refreshGmailCredential(context.Background(), host.SecretRef{}, failingStore, current, config, googleStatusClient(http.StatusOK, `{"access_token":"synthetic-new-access-marker","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`, nil), time.Now)
	assertGoogleFailure(t, err, ErrUnavailable)
}

func assertGoogleFailure(t *testing.T, err error, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
	if strings.Contains(err.Error(), googleBodyMarker) || strings.Contains(err.Error(), "synthetic-refresh-marker") || strings.Contains(err.Error(), "synthetic-access-marker") {
		t.Fatalf("error %q reveals a response body or token", err)
	}
}

// An old session's refresh never overwrites a credential the importer
// replaced: its persist waits for the replace to commit and then finds a
// different stored refresh token, while a current session still persists.
func TestReplacedGmailCredentialIsNotOverwrittenByOldSessionRefresh(t *testing.T) {
	ctx := context.Background()
	store := newRecordingSecretStore()
	repository := newRecordingImportRepository()
	importer := newTestProviderImport(t, store, repository, &fakeGoogle{profileEmail: "ada@example.test"})
	account, logical := testAccount(t), testLogical(t)
	if outcome, err := importer.ImportGoogleToken(ctx, account, GoogleTokenImport{Logical: logical, ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//old")}); err != nil || outcome.State != ImportStateCreated {
		t.Fatalf("first import = %+v, %v", outcome, err)
	}
	ref, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	old, err := parseGmailCredential(store.value(t, account, logical, host.SecretKindProviderOAuthCredential), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	config := GoogleOAuthRuntimeConfig{ClientID: "synthetic-client-id.apps.example.invalid"}
	client := googleStatusClient(http.StatusOK, `{"access_token":"old-session-access","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`, nil)
	refreshed := make(chan error, 1)
	repository.beforeCommit = func() {
		repository.beforeCommit = nil
		// The old session refreshes after the replacement was sealed and before
		// its commit (and the runtime reconfiguration) completes.
		go func() {
			_, err := refreshGmailCredential(ctx, ref, store, old, config, client, time.Now)
			refreshed <- err
		}()
	}
	if outcome, err := importer.ImportGoogleToken(ctx, account, GoogleTokenImport{Logical: logical, ExpectedIdentity: "ada@example.test", RefreshToken: []byte("1//new")}); err != nil || outcome.State != ImportStateReplaced {
		t.Fatalf("replace = %+v, %v", outcome, err)
	}
	if err := <-refreshed; !errors.Is(err, ErrUnavailable) {
		t.Fatalf("old session refresh err = %v, want unavailable", err)
	} else {
		assertRetry(t, err, TagUnavailable, RetrySafe)
	}
	current, err := parseGmailCredential(store.value(t, account, logical, host.SecretKindProviderOAuthCredential), time.Now())
	if err != nil || current.RefreshToken != "1//new" || current.AccessToken == "old-session-access" {
		t.Fatalf("stored credential after the old session refresh = %q/%q, %v; want the replacement", current.RefreshToken, current.AccessToken, err)
	}
	if updated, err := refreshGmailCredential(ctx, ref, store, current, config, client, time.Now); err != nil || updated.RefreshToken != "1//new" {
		t.Fatalf("current session refresh = %+v, %v", updated.RefreshToken, err)
	}
	if persisted, err := parseGmailCredential(store.value(t, account, logical, host.SecretKindProviderOAuthCredential), time.Now()); err != nil || persisted.AccessToken != "old-session-access" {
		t.Fatalf("current session refresh did not persist: %v", err)
	}
}
