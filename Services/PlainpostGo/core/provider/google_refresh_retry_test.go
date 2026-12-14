package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
)

// hangingGoogleClient never answers: every request (or, with body=true, every
// response body) blocks until the request context ends.
func hangingGoogleClient(body bool) *http.Client {
	return &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if !body {
			<-request.Context().Done()
			return nil, request.Context().Err()
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: hangingBody{ctx: request.Context()}}, nil
	})}
}

type hangingBody struct{ ctx context.Context }

func (body hangingBody) Read([]byte) (int, error) {
	<-body.ctx.Done()
	return 0, body.ctx.Err()
}
func (hangingBody) Close() error { return nil }

func shortenGmailRefreshTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	previous := gmailRefreshTimeout
	gmailRefreshTimeout = timeout
	t.Cleanup(func() { gmailRefreshTimeout = previous })
}

func assertRetry(t *testing.T, err error, tag ErrorTag, retry RetryDisposition) *ProviderError {
	t.Helper()
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || providerErr.Tag != tag || providerErr.Retry != retry {
		t.Fatalf("err = %#v, want %s/%v", err, tag, retry)
	}
	return providerErr
}

// A token call that exhausts refresh's own deadline while the caller is still
// live says nothing about the credential: it is retryable, and it must not
// look like the caller's cancellation. Only the caller's own cancellation or
// deadline stays a non-retryable context failure.
func TestGmailRefreshInnerDeadlineIsRetrySafe(t *testing.T) {
	shortenGmailRefreshTimeout(t, 50*time.Millisecond)
	config := GoogleOAuthRuntimeConfig{ClientID: "synthetic-client-id.apps.example.invalid"}
	current := oauthCredential{AccessToken: "synthetic-access-marker", RefreshToken: "synthetic-refresh-marker", ExpiresAt: time.Now().UTC().Truncate(time.Second)}
	stored, err := marshalGmailCredential(current)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		body bool
	}{{name: "hanging token endpoint"}, {name: "hanging token response body", body: true}} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := refreshGmailCredential(context.Background(), host.SecretRef{}, &recordingSecretStore{value: stored}, current, config, hangingGoogleClient(tc.body), time.Now)
			providerErr := assertRetry(t, err, TagUnavailable, RetrySafe)
			if errors.Is(providerErr, context.DeadlineExceeded) || errors.Is(providerErr, context.Canceled) {
				t.Fatalf("inner refresh deadline surfaced as a caller context failure: %v", providerErr)
			}
			assertGoogleFailure(t, err, ErrUnavailable)
		})
	}

	t.Run("session keeps the access generation refreshable", func(t *testing.T) {
		session := &session{store: &recordingSecretStore{value: stored}, ref: host.SecretRef{}, oauth: &current, googleOAuth: config}
		_, err := session.refreshOAuth(context.Background(), hangingGoogleClient(false), time.Now)
		assertRetry(t, err, TagUnavailable, RetrySafe)
		if session.refreshed == current.AccessToken {
			t.Fatal("a retryable refresh timeout marked the access generation as already refreshed")
		}
	})

	t.Run("caller cancellation stays a cancellation", func(t *testing.T) {
		shortenGmailRefreshTimeout(t, time.Minute)
		ctx, cancel := context.WithCancel(context.Background())
		client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			cancel()
			<-request.Context().Done()
			return nil, request.Context().Err()
		})}
		_, err := refreshGmailCredential(ctx, host.SecretRef{}, &recordingSecretStore{value: stored}, current, config, client, time.Now)
		if providerErr := assertRetry(t, err, TagUnavailable, RetryNever); !errors.Is(providerErr, context.Canceled) {
			t.Fatalf("caller cancellation = %v, want context.Canceled", providerErr)
		}
	})

	t.Run("caller deadline stays a deadline", func(t *testing.T) {
		shortenGmailRefreshTimeout(t, time.Minute)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := refreshGmailCredential(ctx, host.SecretRef{}, &recordingSecretStore{value: stored}, current, config, hangingGoogleClient(false), time.Now)
		if providerErr := assertRetry(t, err, TagUnavailable, RetryNever); !errors.Is(providerErr, context.DeadlineExceeded) {
			t.Fatalf("caller deadline = %v, want context.DeadlineExceeded", providerErr)
		}
	})
}

// googleCallFailure classifies against the caller's context, not the bounded
// operation context an adapter call ran under.
func TestGoogleCallFailureUsesCallerContext(t *testing.T) {
	operation, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	<-operation.Done()
	adapter, err := newGoogleRefreshHTTPAdapter(hangingGoogleClient(false), GoogleOAuthRuntimeConfig{ClientID: "synthetic-client-id.apps.example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	_, callErr := adapter.Refresh(operation, "synthetic-refresh-marker")
	assertRetry(t, googleCallFailure(context.Background(), callErr), TagUnavailable, RetrySafe)
	cancelled, cancelCaller := context.WithCancel(context.Background())
	cancelCaller()
	if err := googleCallFailure(cancelled, callErr); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller = %v, want context.Canceled", err)
	}
	assertRetry(t, googleCallFailure(cancelled, callErr), TagUnavailable, RetryNever)
}

// The refresh compare-and-persist sends nothing to a provider: a replaced or
// deleted stored credential, or a failed write, is retried on the session the
// replacement reopens rather than becoming a terminal failure.
func TestGmailRefreshPersistFailuresAreRetrySafe(t *testing.T) {
	config := GoogleOAuthRuntimeConfig{ClientID: "synthetic-client-id.apps.example.invalid"}
	current := oauthCredential{AccessToken: "synthetic-access-marker", RefreshToken: "synthetic-refresh-marker", ExpiresAt: time.Now().UTC().Truncate(time.Second)}
	stored, err := marshalGmailCredential(current)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := marshalGmailCredential(oauthCredential{AccessToken: "synthetic-other-access", RefreshToken: "synthetic-other-refresh", ExpiresAt: current.ExpiresAt})
	if err != nil {
		t.Fatal(err)
	}
	okClient := func() *http.Client {
		return googleStatusClient(http.StatusOK, `{"access_token":"synthetic-new-access-marker","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`, nil)
	}
	for _, tc := range []struct {
		name  string
		store *recordingSecretStore
	}{
		{name: "replaced credential", store: &recordingSecretStore{value: replacement}},
		{name: "removed credential", store: &recordingSecretStore{}},
		{name: "failed put", store: &recordingSecretStore{value: stored, putErr: io.ErrUnexpectedEOF}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := refreshGmailCredential(context.Background(), host.SecretRef{}, tc.store, current, config, okClient(), time.Now)
			assertRetry(t, err, TagUnavailable, RetrySafe)
			assertGoogleFailure(t, err, ErrUnavailable)
			if tc.store.puts != 0 {
				t.Fatalf("persisted %d times, want none", tc.store.puts)
			}
		})
	}
}
