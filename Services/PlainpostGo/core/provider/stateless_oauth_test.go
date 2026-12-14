package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

// A stateless refresh names its resource's scopes, sends the request's client
// secret, and returns the answer whole: the rotated refresh token and the
// granted scopes are the caller's to store and check.
func TestStatelessOAuthRefreshCarriesItsRequest(t *testing.T) {
	var form url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ = url.ParseQuery(string(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"synthetic-graph-access","refresh_token":"synthetic-rotated","token_type":"Bearer","expires_in":3600,"scope":"https://graph.microsoft.com/User.Read https://graph.microsoft.com/Mail.Send"}`)
	}))
	defer server.Close()
	target, _ := url.Parse(server.URL)
	client := &http.Client{Transport: redirectingTransport{target: target}}
	before := time.Now()
	tokens, failure := OAuthRefresh(context.Background(), client, OAuthRefreshRequest{
		Provider: OAuthMicrosoft, RefreshToken: "synthetic-refresh", ClientID: "00000000-0000-4000-8000-000000000000",
		ClientSecret: []byte("synthetic-secret"), Resource: MicrosoftGraph,
	})
	if failure != nil {
		t.Fatalf("OAuthRefresh failure = %+v", failure)
	}
	if form.Get("scope") != microsoftGraphTokenRequestScope || form.Get("client_secret") != "synthetic-secret" || form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "synthetic-refresh" {
		t.Fatalf("form = %v", form)
	}
	if tokens.AccessToken != "synthetic-graph-access" || tokens.RefreshToken != "synthetic-rotated" || tokens.ExpiresAt.Before(before.Add(59*time.Minute)) ||
		!reflect.DeepEqual(tokens.Scopes, []string{microsoftGraphUserReadScope, microsoftGraphMailSendScope}) {
		t.Fatalf("tokens = %+v", tokens)
	}
	// A Google refresh with no secret sends none, and no scope of its own (scopes-v1 appScopes).
	if _, failure := OAuthRefresh(context.Background(), client, OAuthRefreshRequest{Provider: OAuthGoogle, RefreshToken: "synthetic-refresh", ClientID: "synthetic.apps.googleusercontent.com"}); failure != nil {
		t.Fatalf("Google refresh failure = %+v", failure)
	}
	if form.Has("client_secret") || form.Has("scope") {
		t.Fatalf("Google form = %v", form)
	}
	// A resource on a Google request, or an unknown resource, is refused before any I/O.
	for _, request := range []OAuthRefreshRequest{
		{Provider: OAuthGoogle, RefreshToken: "r", ClientID: "c.apps.googleusercontent.com", Resource: MicrosoftGraph},
		{Provider: OAuthMicrosoft, RefreshToken: "r", ClientID: "00000000-0000-4000-8000-000000000000", Resource: "calendar"},
	} {
		if _, failure := OAuthRefresh(context.Background(), client, request); failure == nil || failure.Message != "invalid_request" {
			t.Fatalf("OAuthRefresh(%+v) = %+v, want invalid_request", request, failure)
		}
	}
}

// statelessOAuthServer answers every request from handle, through
// redirectingTransport (so a redirect's Location comes back to it too).
func statelessOAuthServer(t *testing.T, handle http.HandlerFunc) *http.Client {
	t.Helper()
	server := httptest.NewServer(handle)
	t.Cleanup(server.Close)
	target, _ := url.Parse(server.URL)
	return &http.Client{Transport: redirectingTransport{target: target}}
}

func tokenAnswerHandler(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

// The apps' token answers keep their pre-P3 Swift rules: Google's may omit
// token_type (it is Bearer), Microsoft's may not; and neither may live over a
// day (expires_in > 86400 was an invalid answer). The Node's own reading
// (tokenAnswer, up to a year) is unchanged.
func TestStatelessTokenAnswerRules(t *testing.T) {
	refresh := func(provider OAuthProvider, body string) (OAuthTokens, *failureView) {
		clientID := "synthetic.apps.googleusercontent.com"
		if provider == OAuthMicrosoft {
			clientID = "00000000-0000-4000-8000-000000000000"
		}
		tokens, failure := OAuthRefresh(context.Background(), statelessOAuthServer(t, tokenAnswerHandler(body)), OAuthRefreshRequest{Provider: provider, RefreshToken: "synthetic-refresh", ClientID: clientID})
		if failure == nil {
			return tokens, nil
		}
		return tokens, &failureView{kind: string(failure.Kind), status: failure.HTTPStatus, message: failure.Message}
	}
	invalid := &failureView{kind: "rejected", status: 200, message: "invalid_response"}
	tokens, failure := refresh(OAuthGoogle, `{"access_token":"synthetic-access","expires_in":3599}`)
	if failure != nil || tokens.TokenType != "Bearer" {
		t.Fatalf("Google without token_type = %+v, %+v; want Bearer", tokens, failure)
	}
	if _, failure := refresh(OAuthMicrosoft, `{"access_token":"synthetic-access","expires_in":3599}`); !reflect.DeepEqual(failure, invalid) {
		t.Fatalf("Microsoft without token_type = %+v, want invalid_response", failure)
	}
	for _, provider := range []OAuthProvider{OAuthGoogle, OAuthMicrosoft} {
		if _, failure := refresh(provider, `{"access_token":"synthetic-access","token_type":"Bearer","expires_in":86400}`); failure != nil {
			t.Fatalf("%s a day = %+v, want accepted", provider, failure)
		}
		if _, failure := refresh(provider, `{"access_token":"synthetic-access","token_type":"Bearer","expires_in":86401}`); !reflect.DeepEqual(failure, invalid) {
			t.Fatalf("%s over a day = %+v, want invalid_response", provider, failure)
		}
	}
	if _, ok := tokenAnswer([]byte(`{"access_token":"a","token_type":"Bearer","expires_in":86401}`), time.Now()); !ok {
		t.Fatal("the Node's token answer over a day was refused; it accepts up to a year")
	}
}

type failureView struct {
	kind    string
	status  int
	message string
}

// The apps' Google token and Gmail profile calls follow a redirect, as their
// URLSession did; Microsoft's never did, and the Node's never do.
func TestStatelessGoogleCallsFollowRedirects(t *testing.T) {
	var seen []string
	client := statelessOAuthServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		seen = append(seen, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/moved-token":
			tokenAnswerHandler(`{"access_token":"synthetic-access","token_type":"Bearer","expires_in":3599}`)(w, r)
		case "/moved-profile":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"emailAddress":"person@example.invalid"}`)
		case "/gmail/v1/users/me/profile":
			http.Redirect(w, r, "/moved-profile", http.StatusFound)
		default:
			// A token endpoint moved for good: 308 keeps the POST and its form.
			http.Redirect(w, r, "/moved-token", http.StatusPermanentRedirect)
		}
	})
	if _, failure := OAuthRefresh(context.Background(), client, OAuthRefreshRequest{Provider: OAuthGoogle, RefreshToken: "synthetic-refresh", ClientID: "synthetic.apps.googleusercontent.com"}); failure != nil {
		t.Fatalf("Google refresh through a redirect = %+v", failure)
	}
	if address, failure := GoogleProfile(context.Background(), client, "synthetic-access"); failure != nil || address != "person@example.invalid" {
		t.Fatalf("Google profile through a redirect = %q, %+v", address, failure)
	}
	_, failure := OAuthRefresh(context.Background(), client, OAuthRefreshRequest{Provider: OAuthMicrosoft, RefreshToken: "synthetic-refresh", ClientID: "00000000-0000-4000-8000-000000000000"})
	if failure == nil || failure.HTTPStatus != http.StatusPermanentRedirect {
		t.Fatalf("Microsoft refresh followed a redirect: %+v", failure)
	}
	// The Node's adapter answers the redirect as it is.
	adapter, err := newGoogleTokenClient(client, "synthetic.apps.googleusercontent.com", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	seen = nil
	if _, err := adapter.Profile(context.Background(), "synthetic-access"); err == nil {
		t.Fatal("the Node's profile call followed a redirect")
	}
	if _, err := adapter.Refresh(context.Background(), "synthetic-refresh"); err == nil {
		t.Fatal("the Node's refresh followed a redirect")
	}
	if !reflect.DeepEqual(seen, []string{"GET /gmail/v1/users/me/profile", "POST /token"}) {
		t.Fatalf("the Node's requests = %v", seen)
	}
}

// The apps' SendGraph is bounded by the request's own timeout, not the Node's
// MicrosoftGraphSendWindow (60 s plus a second per 128 KiB), which cut off a
// slow uplink that URLSession's 120 s idle timeout let finish.
func TestSendGraphUsesTheCallersDeadline(t *testing.T) {
	var deadline time.Time
	client := &http.Client{Transport: roundTripRecorder(func(r *http.Request) (*http.Response, error) {
		deadline, _ = r.Context().Deadline()
		return &http.Response{StatusCode: http.StatusAccepted, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if _, failure := SendGraph(ctx, client, GraphSendRequest{AccessToken: "synthetic-graph", Message: []byte("Subject: x\r\n\r\nbody"), SaveToSentItems: true}); failure != nil {
		t.Fatalf("SendGraph = %+v", failure)
	}
	if remaining := time.Until(deadline); remaining < 9*time.Minute {
		t.Fatalf("SendGraph's deadline is %v away, want the caller's 10 minutes", remaining)
	}
	// The Node's send keeps its window.
	_, _, _ = sendMicrosoftGraph(ctx, client, "synthetic-graph", []byte("body"))
	if remaining := time.Until(deadline); remaining > 2*time.Minute {
		t.Fatalf("the Node's Graph send deadline is %v away, want MicrosoftGraphSendWindow", remaining)
	}
}

type roundTripRecorder func(*http.Request) (*http.Response, error)

func (f roundTripRecorder) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
