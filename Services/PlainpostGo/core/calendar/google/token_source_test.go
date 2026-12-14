package google

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

// fakeTokenSource answers tokens in order; each rejected token it saw is kept.
type fakeTokenSource struct {
	mu       sync.Mutex
	tokens   []string
	err      error
	rejected []string
}

func (f *fakeTokenSource) AccessToken(_ context.Context, rejected string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rejected = append(f.rejected, rejected)
	if f.err != nil {
		return "", f.err
	}
	token := f.tokens[0]
	if len(f.tokens) > 1 {
		f.tokens = f.tokens[1:]
	}
	return token, nil
}

type tokenSourceTransport struct {
	mu       sync.Mutex
	requests []string
	answer   func(*http.Request) (int, string)
}

func (t *tokenSourceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.requests = append(t.requests, r.Method+" "+r.URL.Host+r.URL.Path+" "+r.Header.Get("Authorization"))
	t.mu.Unlock()
	status, body := t.answer(r)
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

const tokenSourcePrimary = `{"items":[{"id":"me@example.com","summary":"me","accessRole":"owner","primary":true}]}`

// A Client on a host TokenSource never calls the token endpoint: a 401 asks the
// source for a newer token, naming the refused one, and retries once.
func TestTokenSourceClientNeverRefreshesOrPersists(t *testing.T) {
	source := &fakeTokenSource{tokens: []string{"t1", "t2"}}
	transport := &tokenSourceTransport{answer: func(r *http.Request) (int, string) {
		if r.Header.Get("Authorization") != "Bearer t2" {
			return 401, `{"error":{"code":401}}`
		}
		return 200, tokenSourcePrimary
	}}
	client := NewClientWithTokenSource(source, &http.Client{Transport: transport}).WithClientSecret(func() ([]byte, error) {
		t.Fatal("a token-source client loaded a client secret")
		return nil, nil
	})
	cols, err := client.Collections(context.Background())
	if err != nil || len(cols) != 1 || client.PrimaryAddress() != "me@example.com" {
		t.Fatalf("%v %v %q", cols, err, client.PrimaryAddress())
	}
	if got := strings.Join(source.rejected, ","); got != ",t1" {
		t.Fatalf("rejected = %q", got)
	}
	for _, r := range transport.requests {
		if strings.Contains(r, "oauth2.googleapis.com") {
			t.Fatalf("token endpoint called: %v", transport.requests)
		}
	}
	if len(transport.requests) != 2 {
		t.Fatal(transport.requests)
	}
}

// A source refusing for missing consent stops the request before it is sent.
func TestTokenSourceMissingConsentSendsNothing(t *testing.T) {
	transport := &tokenSourceTransport{answer: func(*http.Request) (int, string) { return 200, tokenSourcePrimary }}
	client := NewClientWithTokenSource(&fakeTokenSource{err: ErrMissingConsent}, &http.Client{Transport: transport})
	if _, err := client.Collections(context.Background()); !NeedsCalendarAccess(err) || len(transport.requests) != 0 {
		t.Fatalf("%v %v", err, transport.requests)
	}
}

// A 403 for the token's scopes is needsCalendarAccess (ErrMissingConsent) and
// still a permanent sync failure; any other 403 is not needsCalendarAccess.
func TestGoogleInsufficientScope403NeedsCalendarAccess(t *testing.T) {
	for name, body := range map[string]string{
		"reason":  `{"error":{"code":403,"errors":[{"reason":"insufficientPermissions"}]}}`,
		"details": `{"error":{"code":403,"details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
	} {
		err := statusError(403, http.Header{}, []byte(body))
		var api *APIError
		if !errors.As(err, &api) || api.Code != CodeInsufficientScope || api.Status != 403 || !NeedsCalendarAccess(err) {
			t.Fatalf("%s: %#v", name, err)
		}
		if code, permanent := calendar.PermanentSyncFailure(err); !permanent || code != CodeInsufficientScope {
			t.Fatalf("%s: %q %v", name, code, permanent)
		}
	}
	for _, body := range []string{`{"error":{"code":403,"errors":[{"reason":"forbidden"}]}}`, `{"error":{"code":403,"errors":[{"reason":"accessNotConfigured"}]}}`, `not json`} {
		if err := statusError(403, http.Header{}, []byte(body)); NeedsCalendarAccess(err) {
			t.Fatalf("%s: %v", body, err)
		}
	}
	if NeedsCalendarAccess(nil) || NeedsCalendarAccess(errors.New("google_calendar_permission_denied")) {
		t.Fatal("needsCalendarAccess for an unrelated error")
	}
}

// The Node's client is its stored credential behind the port, as before: an
// unexpired calendar grant answers its own token without any request, and a
// grant without calendar scopes is missing consent.
func TestTokenSourceOfTheNodeIsItsStoredCredential(t *testing.T) {
	client := NewClient(Credential{AccessToken: "a", Scopes: []string{calendarListScope, calendarEventsScope}, ExpiresAt: farFuture()}, nil, nil)
	if _, ok := client.tokens.(*credentialSource); !ok || client.creds == nil {
		t.Fatalf("NewClient's token source is %T", client.tokens)
	}
	if token, err := client.tokens.AccessToken(context.Background(), ""); err != nil || token != "a" {
		t.Fatal(token, err)
	}
	narrow := NewClient(Credential{AccessToken: "a", Scopes: []string{"https://mail.google.com/"}, ExpiresAt: farFuture()}, nil, nil)
	if _, err := narrow.tokens.AccessToken(context.Background(), ""); !NeedsCalendarAccess(err) {
		t.Fatal(err)
	}
}

func farFuture() time.Time { return time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC) }
