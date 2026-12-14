package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/netfailure"
)

const (
	googleTokenEndpoint   = "https://oauth2.googleapis.com/token"
	googleProfileEndpoint = "https://gmail.googleapis.com/gmail/v1/users/me/profile"
	googleHTTPMaximum     = 64 << 10
	// gmailTokenURL remains the package-private compatibility spelling for
	// existing fixed-endpoint runtime tests.
	gmailTokenURL = googleTokenEndpoint
)

type googleTokenRequest struct {
	endpoint          string
	authorizationCode string
	clientID          string
	redirectURI       string
	codeVerifier      string
	scope             string
}

type googleToken struct {
	accessToken  string
	refreshToken string
	tokenType    string
	expiresAt    time.Time
	// lifetime is the answer's expires_in.
	lifetime time.Duration
	scope    string
}

type googleProfile struct{ emailAddress string }

type googleHTTPAdapter struct {
	client           *http.Client
	clientID         string
	expectedRedirect string
	secretLoader     GoogleClientSecretLoader
	// tokenEndpoint and microsoft replace Google's endpoint and failure
	// classification for Microsoft, which shares this bounded token call.
	tokenEndpoint string
	microsoft     bool
}

func newGoogleHTTPAdapter(client *http.Client, config GoogleOAuthConfig, secretLoader GoogleClientSecretLoader) (*googleHTTPAdapter, error) {
	if client == nil || config.validate() != nil {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	return newGoogleTokenClient(client, config.ClientID, config.RedirectURI, secretLoader)
}

func newGoogleRefreshHTTPAdapter(client *http.Client, config GoogleOAuthRuntimeConfig) (*googleHTTPAdapter, error) {
	if client == nil || !validGmailClientID(config.ClientID) {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	return newGoogleTokenClient(client, config.ClientID, "", config.ClientSecretLoader)
}

func newGoogleTokenClient(client *http.Client, clientID, expectedRedirect string, secretLoader GoogleClientSecretLoader) (*googleHTTPAdapter, error) {
	bounded := *client
	bounded.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &googleHTTPAdapter{client: &bounded, clientID: clientID, expectedRedirect: expectedRedirect, secretLoader: secretLoader}, nil
}

func (adapter *googleHTTPAdapter) Exchange(ctx context.Context, request googleTokenRequest) (googleToken, error) {
	if request.endpoint == "" {
		request.endpoint = googleTokenEndpoint
	}
	if adapter == nil || request.endpoint != googleTokenEndpoint || request.clientID != adapter.clientID || request.redirectURI != adapter.expectedRedirect || request.scope != gmailMailScope || !validGoogleAuthorizationCode(request.authorizationCode) || !validPKCEVerifier(request.codeVerifier) {
		return googleToken{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {request.authorizationCode},
		"client_id":     {request.clientID},
		"redirect_uri":  {request.redirectURI},
		"code_verifier": {request.codeVerifier},
		"scope":         {request.scope},
	}
	return adapter.postToken(ctx, form)
}

// Refresh uses the same fixed endpoint and confidential-client loader as the
// authorization-code exchange. A refresh response may omit refresh_token;
// its caller retains the current token in that case.
func (adapter *googleHTTPAdapter) Refresh(ctx context.Context, refreshToken string) (googleToken, error) {
	return adapter.refreshWithScope(ctx, refreshToken, gmailMailScope)
}

// refreshWithScope is Refresh naming scope, or no scope when it is empty: a
// Gmail credential holding calendar scopes refreshes without narrowing the
// grant (gmailRefreshScope). Only the mail scope or none is ever named.
func (adapter *googleHTTPAdapter) refreshWithScope(ctx context.Context, refreshToken, scope string) (googleToken, error) {
	if adapter == nil || !validToken(refreshToken) || (scope != "" && scope != gmailMailScope) {
		return googleToken{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {adapter.clientID},
	}
	if scope != "" {
		form.Set("scope", scope)
	}
	return adapter.postToken(ctx, form)
}

func (adapter *googleHTTPAdapter) postToken(ctx context.Context, form url.Values) (googleToken, error) {
	secret, err := loadGoogleClientSecret(adapter.secretLoader)
	if err != nil {
		return googleToken{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	defer wipe(secret)
	endpoint := adapter.tokenEndpoint
	if endpoint == "" {
		endpoint = googleTokenEndpoint
	}
	token, failure := postTokenForm(ctx, adapter.client, endpoint, form, secret, noRedirects)
	if failure != nil {
		if adapter.microsoft {
			return googleToken{}, failure.microsoftTokenError()
		}
		return googleToken{}, failure.googleTokenError()
	}
	return token, nil
}

func (adapter *googleHTTPAdapter) Profile(ctx context.Context, accessToken string) (googleProfile, error) {
	if adapter == nil || !validToken(accessToken) {
		return googleProfile{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	address, failure := googleProfileAddress(ctx, adapter.client, accessToken, noRedirects)
	if failure != nil {
		return googleProfile{}, failure.googleProfileError()
	}
	return googleProfile{emailAddress: address}, nil
}

// googleProfileAddress reads the Gmail profile's address: the one profile
// call, the Node's and GoogleProfile's.
func googleProfileAddress(ctx context.Context, client *http.Client, accessToken string, follow redirects) (string, *httpCallFailure) {
	value, failure := getBearerJSON(ctx, client, googleProfileEndpoint, accessToken, follow)
	if failure != nil {
		return "", failure
	}
	defer wipe(value)
	var payload struct {
		EmailAddress string `json:"emailAddress"`
	}
	decoder := json.NewDecoder(bytes.NewReader(value))
	if decoder.Decode(&payload) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return "", &httpCallFailure{kind: httpInvalid, written: true, status: http.StatusOK}
	}
	if _, ok := normalizeGoogleIdentity(payload.EmailAddress); !ok {
		return "", &httpCallFailure{kind: httpInvalid, written: true, status: http.StatusOK}
	}
	return payload.EmailAddress, nil
}

// googleTransportFailure is a request or response body that never fully
// arrived from Google: it says nothing about the credential, so it is retried
// later. The adapter cannot tell whether its context ended because the caller
// cancelled or because a bounded operation deadline derived from it expired;
// googleCallFailure makes that distinction against the caller's context.
func googleTransportFailure() *ProviderError {
	return NewError(TagUnavailable, RetrySafe, 0, nil)
}

// googleTransportDetail says why a request to Google never got an answer.
func googleTransportDetail(err error) FailureDetail {
	if kind := netfailure.Of(err); kind != "" {
		return FailureDetail(kind)
	}
	return DetailUnavailable
}

// googleCallFailure keeps the class of a failed Google token or profile call:
// unavailable stays retryable, anything else is an authentication failure.
// caller is the context the caller passed in, never a bounded operation
// context derived from it: only the caller's own cancellation or deadline is a
// non-retryable context failure. An expired inner deadline while the caller is
// still live is a transient failure the caller retries.
func googleCallFailure(caller context.Context, err error) error {
	if err := caller.Err(); err != nil {
		return NewError(TagUnavailable, RetryNever, 0, err)
	}
	if errors.Is(err, ErrUnavailable) {
		var providerErr *ProviderError
		detail := FailureDetail("")
		if errors.As(err, &providerErr) {
			detail = providerErr.Detail
		}
		return NewError(TagUnavailable, RetrySafe, 0, nil).withDetail(detail)
	}
	return NewError(TagAuthentication, RetryNever, 0, nil)
}

func loadGoogleClientSecret(loader GoogleClientSecretLoader) ([]byte, error) {
	if loader == nil {
		return nil, nil
	}
	value, err := loader()
	if err != nil || !validGoogleClientSecret(value) {
		wipe(value)
		return nil, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	return value, nil
}

func validGoogleClientSecret(value []byte) bool {
	return len(value) > 0 && len(value) <= 16<<10 && !bytes.ContainsAny(value, "\r\n\x00")
}

func validGoogleHTTPResponse(response *http.Response) bool {
	if response == nil || response.StatusCode != http.StatusOK || responseHeaderBytes(response.Header) > googleHTTPMaximum {
		return false
	}
	contentType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	return err == nil && contentType == "application/json"
}
