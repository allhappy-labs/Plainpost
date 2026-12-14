package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Node's readers of the shared OAuth vectors (Protocol/oauth-v1). The Swift
// twins are Tests/PlainpostAccountsTests/OAuthVectorTests.swift and
// Tests/PlainpostNodeTransportTests/OAuthNodeVectorTests.swift.

const (
	oauthVectorGoogleClientID    = "synthetic-client-id.apps.example.invalid"
	oauthVectorMicrosoftClientID = "00000000-1111-4222-8333-444444444444"
	oauthVectorRefreshToken      = "synthetic-refresh-token"
	oauthVectorVerifier          = "synthetic-verifier-0123456789-0123456789-0123456789"
)

// oauthVectorForms is a transport that records each token request's form and
// answers 500, so the call under test fails after its request is sent.
type oauthVectorForms struct {
	mu    sync.Mutex
	forms []url.Values
}

func (recorder *oauthVectorForms) client() *http.Client {
	return &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		form, err := url.ParseQuery(string(body))
		if err != nil {
			return nil, err
		}
		recorder.mu.Lock()
		recorder.forms = append(recorder.forms, form)
		recorder.mu.Unlock()
		return &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(`{}`)}}, nil
	})}
}

// requestedScopes is the sorted scope parameter of the one request recorded.
func (recorder *oauthVectorForms) requestedScopes(t *testing.T, id string) []string {
	t.Helper()
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if len(recorder.forms) != 1 {
		t.Fatalf("[%s] %d token requests, want 1", id, len(recorder.forms))
	}
	scopes := strings.Fields(recorder.forms[0].Get("scope"))
	slices.Sort(scopes)
	return scopes
}

type oauthScopesInput struct {
	Provider string `json:"provider"`
	Request  string `json:"request"`
	Consent  string `json:"consent"`
}

type oauthScopesExpect struct {
	Scopes []string `json:"scopes"`
	// AppScopes is the apps' answer; the Node's reader never reads it.
	AppScopes            []string `json:"appScopes"`
	IncludeGrantedScopes *bool    `json:"includeGrantedScopes"`
}

func TestVectorOAuthScopes(t *testing.T) {
	result := contracttest.Run(t, "oauth-v1", "scopes-v1.json", func(t *testing.T, c contracttest.Case) {
		var in oauthScopesInput
		c.DecodeInput(t, &in)
		var want oauthScopesExpect
		c.DecodeExpect(t, &want)
		if in.Provider == "google" && in.Request == "consent" {
			googleConsentCredential(t, c.ID, in, want)
			return
		}
		got := nodeRequestedScopes(t, c.ID, in)
		if got == nil {
			got = []string{}
		}
		if !slices.Equal(got, want.Scopes) {
			t.Fatalf("[%s] scopes = %q, want %q", c.ID, got, want.Scopes)
		}
		// The apps' token calls run in the core's stateless entry points (Spec A phase 3).
		if app, ok := appRequestedScopes(t, c.ID, in); ok {
			wantApp := want.Scopes
			if want.AppScopes != nil {
				wantApp = want.AppScopes
			}
			if app == nil {
				app = []string{}
			}
			if !slices.Equal(app, wantApp) {
				t.Fatalf("[%s] app scopes = %q, want %q", c.ID, app, wantApp)
			}
		}
	})
	if result.Ran != 9 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 9 run", result)
	}
}

// googleConsentCredential checks a Google consent case against the credential
// the core keeps for the grant it produces. The apps build Google's consent
// page; the core holds the grant, and its credential must take exactly the
// consented scopes: a new sign-in's own, and a sign-in again's mail scope with
// whatever the account still had (mail alone, or mail and calendar). The
// calendar-only consent's grant is the device core's calendar grant, never a
// Gmail credential (SPEC-H 8.1).
func googleConsentCredential(t *testing.T, id string, in oauthScopesInput, want oauthScopesExpect) {
	t.Helper()
	if want.IncludeGrantedScopes == nil {
		t.Fatalf("[%s] a Google consent case names includeGrantedScopes", id)
	}
	granted := slices.Clone(want.Scopes)
	if in.Consent == "sign-in-again" {
		if !*want.IncludeGrantedScopes || !slices.Equal(granted, []string{gmailMailScope}) {
			t.Fatalf("[%s] a sign-in again asks for the mail scope alone, with include_granted_scopes", id)
		}
		for _, kept := range [][]string{{gmailMailScope}, gmailCredentialScopes} {
			googleConsentRoundTrip(t, id, kept)
		}
		return
	}
	switch in.Consent {
	case "new-sign-in":
		if *want.IncludeGrantedScopes || !slices.Contains(granted, gmailMailScope) {
			t.Fatalf("[%s] a new sign-in asks for the mail scope itself, without include_granted_scopes", id)
		}
	case "calendar":
		// The calendar's own grant (SPEC-H 8.1): the device core keeps it apart from the Gmail credential, so no
		// credential document is made of it.
		if *want.IncludeGrantedScopes || slices.Contains(granted, gmailMailScope) || !hasGoogleCalendarScopes(strings.Join(granted, " ")) {
			t.Fatalf("[%s] the calendar-only consent asks for the two calendar scopes alone, without include_granted_scopes", id)
		}
		return
	default:
		t.Fatalf("[%s] unknown Google consent %q", id, in.Consent)
	}
	if !slices.Equal(granted, gmailCredentialScopes) || !hasGoogleCalendarScopes(strings.Join(granted, " ")) {
		t.Fatalf("[%s] the grant %q is not mail and calendar", id, granted)
	}
	googleConsentRoundTrip(t, id, granted)
}

// googleConsentRoundTrip checks that the core's credential keeps exactly the granted scopes.
func googleConsentRoundTrip(t *testing.T, id string, granted []string) {
	t.Helper()
	document, err := marshalGmailCredential(oauthCredential{AccessToken: "a", RefreshToken: "r", ExpiresAt: time.Unix(2_000_000_000, 0).UTC(), Scopes: granted})
	if err != nil {
		t.Fatalf("[%s] marshal %q = %v", id, granted, err)
	}
	credential, err := parseGmailCredential(document, time.Now())
	if err != nil || !slices.Equal(credential.Scopes, granted) {
		t.Fatalf("[%s] credential scopes = %q, %v; want %q", id, credential.Scopes, err, granted)
	}
}

func nodeRequestedScopes(t *testing.T, id string, in oauthScopesInput) []string {
	t.Helper()
	ctx := context.Background()
	recorder := &oauthVectorForms{}
	switch in.Provider + "/" + in.Request {
	case "google/consent":
		// The apps build Google's consent page; the Node holds the grant it
		// produced, and its stored Gmail credential names exactly that scope.
		document, err := marshalGmailCredential(oauthCredential{AccessToken: "a", RefreshToken: "r", ExpiresAt: time.Unix(2_000_000_000, 0).UTC()})
		if err != nil {
			t.Fatal(err)
		}
		var stored struct {
			Scopes []string `json:"scopes"`
		}
		if err := json.Unmarshal(document, &stored); err != nil {
			t.Fatal(err)
		}
		slices.Sort(stored.Scopes)
		return stored.Scopes
	case "google/code-exchange", "google/refresh":
		adapter, err := newGoogleRefreshHTTPAdapter(recorder.client(), GoogleOAuthRuntimeConfig{ClientID: oauthVectorGoogleClientID})
		if err != nil {
			t.Fatal(err)
		}
		if in.Request == "refresh" {
			_, err = adapter.Refresh(ctx, oauthVectorRefreshToken)
		} else {
			_, err = adapter.ExchangeLoopback(ctx, "synthetic-code", oauthVectorVerifier, "http://127.0.0.1:53682/oauth/mail/google")
		}
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("[%s] call = %v, want the recorder's 500", id, err)
		}
	case "microsoft/consent":
		scopes := MicrosoftConsentScopes()
		slices.Sort(scopes)
		return scopes
	case "microsoft/code-exchange", "microsoft/refresh", "microsoft/graph-refresh":
		tokens, err := newMicrosoftTokenClient(recorder.client(), MicrosoftOAuthRuntimeConfig{ClientID: oauthVectorMicrosoftClientID})
		if err != nil {
			t.Fatal(err)
		}
		switch in.Request {
		case "code-exchange":
			_, err = tokens.Exchange(ctx, "synthetic-code", oauthVectorVerifier, "http://127.0.0.1:53682/oauth/mail/microsoft")
		case "refresh":
			_, err = tokens.Refresh(ctx, oauthVectorRefreshToken)
		default:
			_, err = tokens.Graph(ctx, oauthVectorRefreshToken)
		}
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("[%s] call = %v, want the recorder's 500", id, err)
		}
	default:
		t.Fatalf("[%s] no %s request for %s", id, in.Request, in.Provider)
	}
	return recorder.requestedScopes(t, id)
}

// appRequestedScopes is the scope the apps' token call names, through the
// stateless OAuthExchange/OAuthRefresh the apps submit (no scope of their own,
// as GoogleOAuthTokenClient passes none; MicrosoftMailOAuthTokenClient names
// its resource's). ok is false for a request the apps don't make there.
func appRequestedScopes(t *testing.T, id string, in oauthScopesInput) ([]string, bool) {
	t.Helper()
	ctx := context.Background()
	recorder := &oauthVectorForms{}
	var callFailure *failure.ProviderFailure
	switch in.Provider + "/" + in.Request {
	case "google/code-exchange":
		_, callFailure = OAuthExchange(ctx, recorder.client(), OAuthExchangeRequest{Provider: OAuthGoogle, Code: "synthetic-code", Verifier: oauthVectorVerifier, RedirectURI: "http://127.0.0.1:53682/oauth/mail/google", ClientID: oauthVectorGoogleClientID})
	case "google/refresh":
		_, callFailure = OAuthRefresh(ctx, recorder.client(), OAuthRefreshRequest{Provider: OAuthGoogle, RefreshToken: oauthVectorRefreshToken, ClientID: oauthVectorGoogleClientID})
	default:
		return nil, false
	}
	if callFailure == nil || callFailure.HTTPStatus != http.StatusInternalServerError {
		t.Fatalf("[%s] app call = %+v, want the recorder's 500", id, callFailure)
	}
	return recorder.requestedScopes(t, id), true
}

type oauthRedirectInput struct {
	Check             string   `json:"check"`
	URI               string   `json:"uri"`
	ClientID          string   `json:"clientID"`
	RegisteredSchemes []string `json:"registeredSchemes"`
}

type oauthRedirectExpect struct {
	Accepted    bool   `json:"accepted"`
	RedirectURI string `json:"redirectURI"`
}

func TestVectorOAuthRedirectURIs(t *testing.T) {
	checked := map[string]int{}
	result := contracttest.Run(t, "oauth-v1", "redirect-uri-v1.json", func(t *testing.T, c contracttest.Case) {
		var in oauthRedirectInput
		c.DecodeInput(t, &in)
		var want oauthRedirectExpect
		c.DecodeExpect(t, &want)
		var got bool
		switch in.Check {
		case "microsoft":
			got = ValidMicrosoftRedirectURI(in.URI)
		case "google-loopback":
			got = ValidGoogleLoopbackRedirectURI(in.URI)
		case "microsoft-ios-client", "google-ios-client":
			// Only the apps have an iPhone client and its bundle's schemes.
			checked["apps only"]++
			return
		default:
			t.Fatalf("[%s] unknown check %q", c.ID, in.Check)
		}
		checked[in.Check]++
		if got != want.Accepted {
			t.Fatalf("[%s] %s accepted %q = %v, want %v", c.ID, in.Check, in.URI, got, want.Accepted)
		}
	})
	if result.Ran != 64 || result.Skipped != 0 || checked["microsoft"] != 37 || checked["google-loopback"] != 18 || checked["apps only"] != 9 {
		t.Fatalf("result = %+v, checked = %v; want 64 run: 37 microsoft, 18 google-loopback, 9 apps only", result, checked)
	}
}

type oauthTokenErrorInput struct {
	Provider    string  `json:"provider"`
	Status      *int    `json:"status"`
	ContentType *string `json:"contentType"`
	Body        string  `json:"body"`
}

type oauthTokenErrorExpect struct {
	Class string `json:"class"`
	// AppClass is the apps' answer; the Node's reader never reads it.
	AppClass string `json:"appClass"`
}

func TestVectorOAuthTokenErrors(t *testing.T) {
	result := contracttest.Run(t, "oauth-v1", "token-errors-v1.json", func(t *testing.T, c contracttest.Case) {
		var in oauthTokenErrorInput
		c.DecodeInput(t, &in)
		var want oauthTokenErrorExpect
		c.DecodeExpect(t, &want)
		if got := nodeTokenFailureClass(t, c.ID, in); got != want.Class {
			t.Fatalf("[%s] class = %s, want %s", c.ID, got, want.Class)
		}
	})
	if result.Ran != 34 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 34 run", result)
	}
}

// nodeTokenFailureClass refreshes over a transport that gives the case's
// answer, applies googleCallFailure as refreshGmailCredential and
// refreshMicrosoftCredential do, and names the class of what is left.
func nodeTokenFailureClass(t *testing.T, id string, in oauthTokenErrorInput) string {
	t.Helper()
	ctx := context.Background()
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		if in.Status == nil {
			return nil, errors.New("synthetic connection reset")
		}
		contentType := "application/json"
		if in.ContentType != nil {
			contentType = *in.ContentType
		}
		return &http.Response{StatusCode: *in.Status, Header: http.Header{"Content-Type": []string{contentType}}, Body: ioNopCloser{strings.NewReader(in.Body)}}, nil
	})}
	var err error
	switch in.Provider {
	case "google":
		adapter, setupErr := newGoogleRefreshHTTPAdapter(client, GoogleOAuthRuntimeConfig{ClientID: oauthVectorGoogleClientID})
		if setupErr != nil {
			t.Fatal(setupErr)
		}
		_, err = adapter.Refresh(ctx, oauthVectorRefreshToken)
	case "microsoft":
		tokens, setupErr := newMicrosoftTokenClient(client, MicrosoftOAuthRuntimeConfig{ClientID: oauthVectorMicrosoftClientID})
		if setupErr != nil {
			t.Fatal(setupErr)
		}
		_, err = tokens.Refresh(ctx, oauthVectorRefreshToken)
	default:
		t.Fatalf("[%s] unknown provider %q", id, in.Provider)
	}
	if err == nil {
		t.Fatalf("[%s] refresh succeeded", id)
	}
	var providerErr *ProviderError
	if !errors.As(googleCallFailure(ctx, err), &providerErr) {
		t.Fatalf("[%s] refresh = %v, not a provider error", id, err)
	}
	switch {
	case providerErr.Tag == TagAuthentication && providerErr.Retry == RetryNever:
		return "reauthorize"
	case providerErr.Tag == TagUnavailable && providerErr.Retry == RetrySafe && providerErr.Detail == DetailNodeConfiguration:
		return "client-rejected"
	case providerErr.Tag == TagUnavailable && providerErr.Retry == RetrySafe:
		return "transient"
	}
	t.Fatalf("[%s] refresh = %#v, no class", id, providerErr)
	return ""
}

type oauthGrantedScopesInput struct {
	Token string  `json:"token"`
	Scope *string `json:"scope"`
}

type oauthGrantedScopesExpect struct {
	Accepted bool `json:"accepted"`
	// AppAccepted is the apps' answer; the Node's reader never reads it.
	AppAccepted   *bool   `json:"appAccepted"`
	ReadsIdentity *bool   `json:"readsIdentity"`
	MailSend      *string `json:"mailSend"`
	Calendar      *string `json:"calendar"`
}

func TestVectorOAuthGrantedScopes(t *testing.T) {
	checkedCalendar := 0
	result := contracttest.Run(t, "oauth-v1", "granted-scopes-v1.json", func(t *testing.T, c contracttest.Case) {
		var in oauthGrantedScopesInput
		c.DecodeInput(t, &in)
		var want oauthGrantedScopesExpect
		c.DecodeExpect(t, &want)
		if in.Token == "google-calendar" {
			// A calendar grant (SPEC-H 8.1), as the Node's own Google Calendar reads its grant: always used, and the
			// calendar's only with both calendar scopes named.
			calendar := "missing"
			if in.Scope != nil && hasGoogleCalendarScopes(*in.Scope) {
				calendar = "granted"
			}
			if !want.Accepted || want.Calendar == nil || calendar != *want.Calendar {
				t.Fatalf("[%s] calendar grant = %s, want %+v", c.ID, calendar, want)
			}
			checkedCalendar++
			return
		}
		accepted, readsIdentity, mailSend := nodeGrantedScopes(t, c.ID, in)
		if accepted != want.Accepted {
			t.Fatalf("[%s] accepted = %v, want %v", c.ID, accepted, want.Accepted)
		}
		if want.Calendar != nil {
			if in.Token != "google" || in.Scope == nil {
				t.Fatalf("[%s] calendar is read for a named Google grant only", c.ID)
			}
			calendar := "missing"
			if hasGoogleCalendarScopes(*in.Scope) {
				calendar = "granted"
			}
			if calendar != *want.Calendar {
				t.Fatalf("[%s] calendar = %s, want %s", c.ID, calendar, *want.Calendar)
			}
			checkedCalendar++
		}
		if !reflect.DeepEqual(readsIdentity, want.ReadsIdentity) || !reflect.DeepEqual(mailSend, want.MailSend) {
			t.Fatalf("[%s] readsIdentity, mailSend = %v, %v; want %v, %v", c.ID, deref(readsIdentity), deref(mailSend), deref(want.ReadsIdentity), deref(want.MailSend))
		}
	})
	if result.Ran != 43 || result.Skipped != 0 || checkedCalendar != 10 {
		t.Fatalf("result = %+v, calendar checked %d; want 43 run, 10 calendar", result, checkedCalendar)
	}
}

// nodeGrantedScopes refreshes over a transport that answers 200 with the case's
// scope and checks the answer as the Node's refresh and import paths do. For an
// accepted Graph answer it also says whether the token reads /me and may send.
func nodeGrantedScopes(t *testing.T, id string, in oauthGrantedScopesInput) (accepted bool, readsIdentity *bool, mailSend *string) {
	t.Helper()
	fields := map[string]any{"access_token": "synthetic-access", "token_type": "Bearer", "expires_in": 3600}
	if in.Scope != nil {
		fields["scope"] = *in.Scope
	}
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(string(body))}}, nil
	})}
	ctx := context.Background()
	switch in.Token {
	case "google":
		adapter, err := newGoogleRefreshHTTPAdapter(client, GoogleOAuthRuntimeConfig{ClientID: oauthVectorGoogleClientID})
		if err != nil {
			t.Fatal(err)
		}
		token, err := adapter.Refresh(ctx, oauthVectorRefreshToken)
		if err != nil {
			t.Fatalf("[%s] refresh = %v", id, err)
		}
		// refreshGmailCredential, verifyGoogleToken and validGoogleToken all check this.
		return hasGmailMailScope(token.scope), nil, nil
	case "microsoft-exchange", "microsoft-graph":
		tokens, err := newMicrosoftTokenClient(client, MicrosoftOAuthRuntimeConfig{ClientID: oauthVectorMicrosoftClientID})
		if err != nil {
			t.Fatal(err)
		}
		if in.Token == "microsoft-exchange" {
			token, err := tokens.Refresh(ctx, oauthVectorRefreshToken)
			if err != nil {
				t.Fatalf("[%s] refresh = %v", id, err)
			}
			_, err = verifiedMicrosoftCredential(token, oauthVectorRefreshToken, time.Now)
			return err == nil, nil, nil
		}
		token, err := tokens.Graph(ctx, oauthVectorRefreshToken)
		if err != nil {
			t.Fatalf("[%s] graph = %v", id, err)
		}
		graph, err := verifiedMicrosoftGraphToken(token, time.Now)
		if err != nil {
			return false, nil, nil
		}
		send := "unknown"
		if graph.scopeNamed {
			send = "missing"
			if graph.mailSend {
				send = "granted"
			}
		}
		return true, &graph.userRead, &send
	}
	t.Fatalf("[%s] unknown token %q", id, in.Token)
	return false, nil, nil
}

// deref is a pointer's value, or nil.
func deref[T any](value *T) any {
	if value == nil {
		return nil
	}
	return *value
}

type gmailCredentialInput struct {
	Document string `json:"document"`
	Refresh  *struct {
		AnswerScope *string `json:"answerScope"`
	} `json:"refresh"`
}

type gmailCredentialExpect struct {
	Accepted             bool     `json:"accepted"`
	Scopes               []string `json:"scopes"`
	Rewritten            *bool    `json:"rewritten"`
	Refreshed            *bool    `json:"refreshed"`
	RefreshRequestScopes []string `json:"refreshRequestScopes"`
}

// TestVectorGmailCredentialDocument reads credential-v1: the Gmail credential
// document parseGmailCredential accepts, what marshalGmailCredential writes
// back, and what refreshGmailCredential asks for and stores.
func TestVectorGmailCredentialDocument(t *testing.T) {
	refreshes := 0
	result := contracttest.Run(t, "oauth-v1", "credential-v1.json", func(t *testing.T, c contracttest.Case) {
		var in gmailCredentialInput
		c.DecodeInput(t, &in)
		var want gmailCredentialExpect
		c.DecodeExpect(t, &want)
		credential, err := parseGmailCredential([]byte(in.Document), time.Now())
		if (err == nil) != want.Accepted {
			t.Fatalf("[%s] parse = %v, want accepted %v", c.ID, err, want.Accepted)
		}
		if err != nil {
			if !errors.Is(err, ErrAuthentication) {
				t.Fatalf("[%s] refusal = %v, want authentication", c.ID, err)
			}
			if in.Refresh != nil || want.Scopes != nil || want.Rewritten != nil || want.Refreshed != nil {
				t.Fatalf("[%s] a refused document expects nothing else", c.ID)
			}
			return
		}
		if want.Rewritten != nil {
			document, err := marshalGmailCredential(credential)
			if err != nil || (string(document) == in.Document) != *want.Rewritten {
				t.Fatalf("[%s] rewritten = %s, %v; want same bytes %v", c.ID, document, err, *want.Rewritten)
			}
		}
		if in.Refresh == nil {
			if !slices.Equal(credential.Scopes, want.Scopes) {
				t.Fatalf("[%s] scopes = %q, want %q", c.ID, credential.Scopes, want.Scopes)
			}
			return
		}
		refreshes++
		fields := map[string]any{"access_token": "synthetic-refreshed-access", "token_type": "Bearer", "expires_in": 3600}
		if in.Refresh.AnswerScope != nil {
			fields["scope"] = *in.Refresh.AnswerScope
		}
		body, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		var forms []url.Values
		client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(request.Body)
			if err != nil {
				return nil, err
			}
			form, err := url.ParseQuery(string(raw))
			if err != nil {
				return nil, err
			}
			forms = append(forms, form)
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(string(body))}}, nil
		})}
		store := &recordingSecretStore{value: []byte(in.Document)}
		updated, err := refreshGmailCredential(context.Background(), host.SecretRef{}, store, credential, GoogleOAuthRuntimeConfig{ClientID: oauthVectorGoogleClientID}, client, time.Now)
		if want.Refreshed == nil || (err == nil) != *want.Refreshed {
			t.Fatalf("[%s] refresh = %v, want refreshed %v", c.ID, err, deref(want.Refreshed))
		}
		if len(forms) != 1 {
			t.Fatalf("[%s] %d token requests, want 1", c.ID, len(forms))
		}
		if err != nil {
			if !errors.Is(err, ErrAuthentication) || store.puts != 0 {
				t.Fatalf("[%s] refused refresh = %v, %d puts; want authentication and nothing stored", c.ID, err, store.puts)
			}
			return
		}
		requested := strings.Fields(forms[0].Get("scope"))
		slices.Sort(requested)
		if requested == nil {
			requested = []string{}
		}
		if !slices.Equal(requested, want.RefreshRequestScopes) {
			t.Fatalf("[%s] refresh asked for %q, want %q", c.ID, requested, want.RefreshRequestScopes)
		}
		stored, err := parseGmailCredential(store.putValue, time.Now())
		if err != nil || store.puts != 1 || stored.AccessToken != "synthetic-refreshed-access" {
			t.Fatalf("[%s] stored = %+v, %v (%d puts)", c.ID, stored.AccessToken, err, store.puts)
		}
		if !slices.Equal(stored.Scopes, want.Scopes) || !slices.Equal(updated.Scopes, want.Scopes) {
			t.Fatalf("[%s] scopes after refresh = stored %q, session %q; want %q", c.ID, stored.Scopes, updated.Scopes, want.Scopes)
		}
	})
	if result.Ran != 16 || result.Skipped != 0 || refreshes != 4 {
		t.Fatalf("result = %+v, %d refreshes; want 16 run, 4 refreshes", result, refreshes)
	}
}

type microsoftCredentialExpect struct {
	Accepted      bool               `json:"accepted"`
	Subject       *CredentialSubject `json:"subject"`
	Mailbox       *string            `json:"mailbox"`
	Grant         *CredentialGrant   `json:"grant"`
	SharedMailbox *bool              `json:"sharedMailbox"`
	Rewritten     *bool              `json:"rewritten"`
	Refreshed     *bool              `json:"refreshed"`
}

// TestVectorMicrosoftCredentialDocument reads credential-v2: the Microsoft
// credential document v2 parseMicrosoftCredential accepts, what
// marshalMicrosoftCredential writes back, and what refreshMicrosoftCredential
// keeps.
func TestVectorMicrosoftCredentialDocument(t *testing.T) {
	refreshes := 0
	result := contracttest.Run(t, "oauth-v1", "credential-v2.json", func(t *testing.T, c contracttest.Case) {
		var in gmailCredentialInput
		c.DecodeInput(t, &in)
		var want microsoftCredentialExpect
		c.DecodeExpect(t, &want)
		credential, err := parseMicrosoftCredential([]byte(in.Document), time.Now())
		if (err == nil) != want.Accepted {
			t.Fatalf("[%s] parse = %v, want accepted %v", c.ID, err, want.Accepted)
		}
		if err != nil {
			if !errors.Is(err, ErrAuthentication) {
				t.Fatalf("[%s] refusal = %v, want authentication", c.ID, err)
			}
			if in.Refresh != nil || want.Subject != nil || want.Rewritten != nil || want.Refreshed != nil {
				t.Fatalf("[%s] a refused document expects nothing else", c.ID)
			}
			return
		}
		if want.Subject == nil || want.Mailbox == nil || want.Grant == nil || want.SharedMailbox == nil {
			t.Fatalf("[%s] an accepted document names its subject, mailbox, grant and sharedMailbox", c.ID)
		}
		check := func(label string, got oauthCredential) {
			t.Helper()
			if got.Subject != *want.Subject || got.Mailbox != *want.Mailbox || got.Grant != *want.Grant || got.opensSharedMailbox() != *want.SharedMailbox {
				t.Fatalf("[%s] %s = %+v %q %q shared %v; want %+v %q %q shared %v", c.ID, label, got.Subject, got.Mailbox, got.Grant, got.opensSharedMailbox(), *want.Subject, *want.Mailbox, *want.Grant, *want.SharedMailbox)
			}
		}
		check("read", credential)
		if want.Rewritten != nil {
			document, err := marshalMicrosoftCredential(credential)
			if err != nil || (string(document) == in.Document) != *want.Rewritten {
				t.Fatalf("[%s] rewritten = %s, %v; want same bytes %v", c.ID, document, err, *want.Rewritten)
			}
		}
		if in.Refresh == nil {
			return
		}
		refreshes++
		fields := map[string]any{"access_token": "synthetic-refreshed-access", "refresh_token": "synthetic-rotated-refresh", "token_type": "Bearer", "expires_in": 3600}
		if in.Refresh.AnswerScope != nil {
			fields["scope"] = *in.Refresh.AnswerScope
		}
		body, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: ioNopCloser{strings.NewReader(string(body))}}, nil
		})}
		store := &recordingSecretStore{value: []byte(in.Document)}
		updated, err := refreshMicrosoftCredential(context.Background(), host.SecretRef{}, store, credential, MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient}, client, time.Now)
		if want.Refreshed == nil || (err == nil) != *want.Refreshed {
			t.Fatalf("[%s] refresh = %v, want refreshed %v", c.ID, err, deref(want.Refreshed))
		}
		if err != nil {
			return
		}
		stored, err := parseMicrosoftCredential(store.putValue, time.Now())
		if err != nil || store.puts != 1 || stored.AccessToken != "synthetic-refreshed-access" || stored.RefreshToken != "synthetic-rotated-refresh" {
			t.Fatalf("[%s] stored = %v (%d puts)", c.ID, err, store.puts)
		}
		check("stored", stored)
		check("session", updated)
	})
	if result.Ran != 26 || result.Skipped != 0 || refreshes != 2 {
		t.Fatalf("result = %+v, %d refreshes; want 26 run, 2 refreshes", result, refreshes)
	}
}

type credentialSubjectInput struct {
	Provider            CredentialProvider `json:"provider"`
	Grant               CredentialGrant    `json:"grant"`
	SubjectAddress      string             `json:"subjectAddress"`
	Mailbox             string             `json:"mailbox"`
	SharedMailboxPolicy bool               `json:"sharedMailboxPolicy"`
}

type credentialSubjectExpect struct {
	Allowed       bool   `json:"allowed"`
	SharedMailbox *bool  `json:"sharedMailbox"`
	Refusal       string `json:"refusal"`
}

// TestVectorCredentialSubjectPolicy reads credential-subject-v1: the one
// subject == mailbox policy check (CheckCredentialSubject).
func TestVectorCredentialSubjectPolicy(t *testing.T) {
	result := contracttest.Run(t, "oauth-v1", "credential-subject-v1.json", func(t *testing.T, c contracttest.Case) {
		var in credentialSubjectInput
		c.DecodeInput(t, &in)
		var want credentialSubjectExpect
		c.DecodeExpect(t, &want)
		shared, err := CheckCredentialSubject(CredentialPolicy{SharedMailbox: in.SharedMailboxPolicy}, in.Provider, in.Grant, in.SubjectAddress, in.Mailbox)
		if (err == nil) != want.Allowed {
			t.Fatalf("[%s] check = %v, want allowed %v", c.ID, err, want.Allowed)
		}
		if err == nil {
			if shared != *want.SharedMailbox {
				t.Fatalf("[%s] shared = %v, want %v", c.ID, shared, *want.SharedMailbox)
			}
			return
		}
		var got string
		var providerErr *ProviderError
		switch {
		case errors.As(err, &providerErr) && providerErr.Tag == TagConflict && providerErr.Detail == DetailSignInMismatch:
			got = "sign_in_mismatch"
		case errors.As(err, &providerErr) && providerErr.Tag == TagInvalid:
			got = "grant_unavailable"
		}
		if got != want.Refusal {
			t.Fatalf("[%s] refusal = %v (%q), want %q", c.ID, err, got, want.Refusal)
		}
	})
	if result.Ran != 13 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 13 run", result)
	}
}
