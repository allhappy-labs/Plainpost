package google

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// revokeServer stands in for https://oauth2.googleapis.com/revoke: the test
// client's transport sends every request to it.
type revokeServer struct {
	mu       sync.Mutex
	status   int
	body     string
	tokens   []string
	requests []*http.Request
}

func (s *revokeServer) client(t *testing.T) *http.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))
		s.mu.Lock()
		s.tokens = append(s.tokens, form.Get("token"))
		s.requests = append(s.requests, r.Clone(context.Background()))
		status, body := s.status, s.body
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	target, _ := url.Parse(server.URL)
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "oauth2.googleapis.com" || r.URL.Path != "/revoke" {
			t.Errorf("revoke went to %s", r.URL.Redacted())
		}
		forwarded := r.Clone(r.Context())
		forwarded.URL.Scheme, forwarded.URL.Host = target.Scheme, target.Host
		forwarded.Host = target.Host
		return http.DefaultTransport.RoundTrip(forwarded)
	})}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRevokeTreatsInvalidTokenAsRevoked(t *testing.T) {
	ctx := context.Background()
	server := &revokeServer{status: http.StatusOK, body: `{}`}
	client := server.client(t)
	if err := Revoke(ctx, client, []byte("1//refresh-token")); err != nil {
		t.Fatalf("Revoke on 200 = %v", err)
	}
	server.mu.Lock()
	request := server.requests[0]
	token := server.tokens[0]
	server.mu.Unlock()
	if request.Method != http.MethodPost || !strings.HasPrefix(request.Header.Get("Content-Type"), "application/x-www-form-urlencoded") || token != "1//refresh-token" {
		t.Fatalf("revoke request = %s %q token %q", request.Method, request.Header.Get("Content-Type"), token)
	}

	server.mu.Lock()
	server.status, server.body = http.StatusBadRequest, `{"error":"invalid_token","error_description":"Token expired or revoked"}`
	server.mu.Unlock()
	if err := Revoke(ctx, client, []byte("1//already-gone")); err != nil {
		t.Fatalf("Revoke on 400 invalid_token = %v, want revoked", err)
	}

	server.mu.Lock()
	server.status, server.body = http.StatusServiceUnavailable, `{"error":"backend"}`
	server.mu.Unlock()
	err := Revoke(ctx, client, []byte("1//refresh-token"))
	if err == nil || errors.Is(err, ErrRevokeRefused) {
		t.Fatalf("Revoke on 503 = %v, want a retryable error", err)
	}
	if strings.Contains(err.Error(), "refresh-token") {
		t.Fatalf("the error carries the token: %v", err)
	}

	server.mu.Lock()
	server.status, server.body = http.StatusBadRequest, `{"error":"unsupported_token_type"}`
	server.mu.Unlock()
	if err := Revoke(ctx, client, []byte("1//refresh-token")); !errors.Is(err, ErrRevokeRefused) {
		t.Fatalf("Revoke on another 400 = %v, want ErrRevokeRefused", err)
	}
	if err := Revoke(ctx, client, nil); err == nil {
		t.Fatal("Revoke of an empty token succeeded")
	}
}
