package provider

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
)

// contextCheckingSecretStore fails every call whose context is done, as a real vault would.
type contextCheckingSecretStore struct{ recordingSecretStore }

func (s *contextCheckingSecretStore) Get(ctx context.Context, ref host.SecretRef) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.recordingSecretStore.Get(ctx, ref)
}

func (s *contextCheckingSecretStore) Put(ctx context.Context, ref host.SecretRef, value []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.recordingSecretStore.Put(ctx, ref, value)
}

// PRV-7: the caller is cancelled after Microsoft rotated the refresh token. The rotation is still persisted:
// the provider no longer honours the old token.
func TestMicrosoftGraphRefreshPersistsTheRotationAfterACancel(t *testing.T) {
	current, stored := microsoftTestCredential(t)
	store := &contextCheckingSecretStore{recordingSecretStore{value: stored}}
	caller, cancel := context.WithCancel(context.Background())
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		cancel() // the token endpoint answered, then the caller went away
		return microsoftTokenResponse(http.StatusOK, microsoftGraphRotatedBody), nil
	})}
	_, _, _ = refreshMicrosoftGraph(caller, host.SecretRef{}, store, current, MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient}, client, time.Now)
	persisted, err := parseMicrosoftCredential(store.putValue, time.Now())
	if err != nil || persisted.RefreshToken != "synthetic-graph-refresh" {
		t.Fatalf("persisted = %+v, %v; the rotated refresh token was lost", persisted, err)
	}
}

// PRV-7: the same for a Gmail refresh, whose new access token is persisted with the refresh token it rotated.
func TestGmailRefreshPersistsAfterACancel(t *testing.T) {
	current := oauthCredential{AccessToken: "synthetic-access-marker", RefreshToken: "synthetic-refresh-marker", ExpiresAt: time.Now().Add(-time.Minute).UTC().Truncate(time.Second), Scopes: []string{gmailMailScope}}
	stored, err := marshalGmailCredential(current)
	if err != nil {
		t.Fatal(err)
	}
	store := &contextCheckingSecretStore{recordingSecretStore{value: stored}}
	caller, cancel := context.WithCancel(context.Background())
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		cancel()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: ioNopCloser{strings.NewReader(`{"access_token":"synthetic-new-access-marker","refresh_token":"1//rotated","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`)}}, nil
	})}
	_, _ = refreshGmailCredential(caller, host.SecretRef{}, store, current, GoogleOAuthRuntimeConfig{ClientID: "synthetic-client-id.apps.example.invalid"}, client, time.Now)
	persisted, err := parseGmailCredential(store.putValue, time.Now())
	if err != nil || persisted.RefreshToken != "1//rotated" {
		t.Fatalf("persisted = %+v, %v; the rotated refresh token was lost", persisted, err)
	}
}
