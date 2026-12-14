package provider

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
)

// OAuthProvider names the issuer of a stateless OAuth call.
type OAuthProvider string

const (
	OAuthGoogle    OAuthProvider = "google"
	OAuthMicrosoft OAuthProvider = "microsoft"
)

// MicrosoftResource is the resource one Microsoft token call names: a token
// is for Exchange (IMAP and SMTP) or for Graph, never both.
type MicrosoftResource string

const (
	MicrosoftExchange MicrosoftResource = "exchange"
	MicrosoftGraph    MicrosoftResource = "graph"
)

// statelessOAuthTimeout bounds each stateless token, profile or /me call.
const statelessOAuthTimeout = 30 * time.Second

// OAuthExchangeRequest redeems an authorization code (PKCE).
type OAuthExchangeRequest struct {
	Provider    OAuthProvider
	Code        string
	Verifier    string
	RedirectURI string
	ClientID    string
	// ClientSecret is sent when set (Google's Desktop client has one).
	ClientSecret []byte
	// Scope is the token call's scope. Empty: Google's code exchange names no
	// scope (the code carries the consented one), Microsoft's names the Exchange
	// IMAP and SMTP scopes (Protocol/oauth-v1, scopes-v1).
	Scope string
}

// OAuthRefreshRequest refreshes an access token.
type OAuthRefreshRequest struct {
	Provider     OAuthProvider
	RefreshToken string
	ClientID     string
	ClientSecret []byte
	// Scope, when set, is sent as is. Otherwise Google's refresh names no scope
	// (the apps' grant only ever holds the mail scope; scopes-v1 appScopes) and
	// Microsoft's names Resource's scopes (Exchange when empty).
	Scope    string
	Resource MicrosoftResource
}

// OAuthTokens is one token answer.
type OAuthTokens struct {
	AccessToken string
	TokenType   string
	ExpiresAt   time.Time
	// RefreshToken is a new refresh token when the answer rotated it ("" when
	// it didn't: keep the current one).
	RefreshToken string
	// Scopes is what the answer says was granted (empty: it named none).
	Scopes []string
}

// OAuthExchange redeems a code. The caller checks the granted scopes.
func OAuthExchange(ctx context.Context, client *http.Client, request OAuthExchangeRequest) (OAuthTokens, *failure.ProviderFailure) {
	endpoint, scope, ok := oauthEndpointAndScope(request.Provider, request.ClientID, request.Scope, "")
	if !ok || !validToken(request.Code) || !validPKCEVerifier(request.Verifier) || !validRedirect(request.RedirectURI) || !validOptionalSecret(request.ClientSecret) || client == nil {
		return OAuthTokens{}, invalidRequestFailure()
	}
	if request.Provider == OAuthGoogle && !validGoogleAuthorizationCode(request.Code) {
		return OAuthTokens{}, invalidRequestFailure()
	}
	return statelessToken(ctx, client, request.Provider, endpoint, withScope(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {request.Code},
		"client_id":     {request.ClientID},
		"redirect_uri":  {request.RedirectURI},
		"code_verifier": {request.Verifier},
	}, scope), request.ClientSecret)
}

// OAuthRefresh refreshes. Microsoft rotates refresh tokens: the caller stores
// a returned RefreshToken before anything else.
func OAuthRefresh(ctx context.Context, client *http.Client, request OAuthRefreshRequest) (OAuthTokens, *failure.ProviderFailure) {
	endpoint, scope, ok := oauthEndpointAndScope(request.Provider, request.ClientID, request.Scope, request.Resource)
	if !ok || !validToken(request.RefreshToken) || !validOptionalSecret(request.ClientSecret) || client == nil {
		return OAuthTokens{}, invalidRequestFailure()
	}
	return statelessToken(ctx, client, request.Provider, endpoint, withScope(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {request.RefreshToken},
		"client_id":     {request.ClientID},
	}, scope), request.ClientSecret)
}

// withScope adds the scope parameter unless the call names none.
func withScope(form url.Values, scope string) url.Values {
	if scope != "" {
		form.Set("scope", scope)
	}
	return form
}

// GoogleProfile is the Gmail profile's address for accessToken.
func GoogleProfile(ctx context.Context, client *http.Client, accessToken string) (string, *failure.ProviderFailure) {
	if client == nil || !validToken(accessToken) {
		return "", invalidRequestFailure()
	}
	callCtx, cancel := context.WithTimeout(ctx, statelessOAuthTimeout)
	defer cancel()
	address, callFailure := googleProfileAddress(callCtx, client, accessToken, followRedirects)
	if callFailure != nil {
		return "", callFailure.providerFailure(ctx)
	}
	return address, nil
}

// MicrosoftVerify is the signed-in Microsoft account's address (Graph /me:
// mail, else userPrincipalName) for a Graph accessToken.
func MicrosoftVerify(ctx context.Context, client *http.Client, accessToken string) (string, *failure.ProviderFailure) {
	if client == nil || !validToken(accessToken) {
		return "", invalidRequestFailure()
	}
	callCtx, cancel := context.WithTimeout(ctx, statelessOAuthTimeout)
	defer cancel()
	user, callFailure := microsoftGraphAddress(callCtx, client, accessToken)
	if callFailure != nil {
		return "", callFailure.providerFailure(ctx)
	}
	return user.address, nil
}

// statelessMaximumLifetime is the longest access-token lifetime the apps
// accept: an answer with expires_in over a day was refused as invalid before
// Spec A phase 3 (GoogleOAuthTokenClient, MicrosoftMailOAuthTokenClient). The
// Node keeps its own bound (tokenAnswer, a year).
const statelessMaximumLifetime = 24 * time.Hour

func statelessToken(ctx context.Context, client *http.Client, provider OAuthProvider, endpoint string, form url.Values, secret []byte) (OAuthTokens, *failure.ProviderFailure) {
	callCtx, cancel := context.WithTimeout(ctx, statelessOAuthTimeout)
	defer cancel()
	// Google's calls follow a redirect, as the apps' URLSession did; Microsoft's
	// never did.
	follow := noRedirects
	if provider == OAuthGoogle {
		follow = followRedirects
	}
	token, callFailure := postTokenForm(callCtx, client, endpoint, form, secret, follow)
	if callFailure != nil {
		return OAuthTokens{}, callFailure.providerFailure(ctx)
	}
	if provider == OAuthGoogle && token.tokenType == "" {
		// The apps' Google client took an answer without token_type as Bearer.
		token.tokenType = "Bearer"
	}
	if !strings.EqualFold(token.tokenType, "Bearer") || token.lifetime > statelessMaximumLifetime || !validToken(token.accessToken) || (token.refreshToken != "" && !validToken(token.refreshToken)) {
		return OAuthTokens{}, &failure.ProviderFailure{Kind: failure.Rejected, Phase: failure.PhaseHTTP, HTTPStatus: http.StatusOK, RequestWritten: true, Message: "invalid_response"}
	}
	return OAuthTokens{AccessToken: token.accessToken, TokenType: token.tokenType, ExpiresAt: token.expiresAt, RefreshToken: token.refreshToken, Scopes: strings.Fields(token.scope)}, nil
}

// oauthEndpointAndScope is the provider's fixed token endpoint and the scope
// a call asks for.
func oauthEndpointAndScope(provider OAuthProvider, clientID, scope string, resource MicrosoftResource) (endpoint, chosen string, ok bool) {
	if scope != "" && (len(scope) > 4<<10 || strings.ContainsAny(scope, "\r\n\x00")) {
		return "", "", false
	}
	switch provider {
	case OAuthGoogle:
		if !validGmailClientID(clientID) || resource != "" {
			return "", "", false
		}
		// No scope of its own: Google keeps the consented one (scopes-v1).
		return googleTokenEndpoint, scope, true
	case OAuthMicrosoft:
		if !ValidMicrosoftClientID(clientID) {
			return "", "", false
		}
		if scope == "" {
			switch resource {
			case "", MicrosoftExchange:
				scope = microsoftTokenRequestScope
			case MicrosoftGraph:
				scope = microsoftGraphTokenRequestScope
			default:
				return "", "", false
			}
		}
		return microsoftTokenEndpoint(), scope, true
	}
	return "", "", false
}

func validRedirect(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && parsed.Scheme != "" && len(value) <= 2048 && !strings.ContainsAny(value, "\r\n\x00 ")
}

func validOptionalSecret(secret []byte) bool {
	return len(secret) == 0 || validGoogleClientSecret(secret)
}

// invalidRequestFailure is a request the core refuses before any I/O.
func invalidRequestFailure() *failure.ProviderFailure {
	return &failure.ProviderFailure{Kind: failure.Rejected, Phase: failure.PhaseHTTP, Message: "invalid_request"}
}

// GraphSendRequest is one Graph sendMail of a MIME message.
type GraphSendRequest struct {
	AccessToken string
	// Message is the RFC 5322 message, Bcc header included (Graph takes the
	// recipients from the headers).
	Message []byte
	// SaveToSentItems must be true: a MIME sendMail always files the message
	// in Sent Items, and Graph offers no way to turn that off for MIME.
	SaveToSentItems bool
}

// GraphSendResult is Graph's answer: its status (2xx sent; the caller decides
// on the rest), whether the request was fully written, and its Retry-After.
type GraphSendResult struct {
	Status            int
	RequestWritten    bool
	RetryAfterSeconds int64
}

// SendGraph posts one message to /me/sendMail. Any HTTP answer is a result;
// a failure is a request that got none (Uncertain once it was written), or one
// refused before any I/O (TooLarge over MicrosoftGraphMaxBodyBytes).
func SendGraph(ctx context.Context, client *http.Client, request GraphSendRequest) (GraphSendResult, *failure.ProviderFailure) {
	if client == nil || !validToken(request.AccessToken) || len(request.Message) == 0 || !request.SaveToSentItems {
		return GraphSendResult{}, invalidRequestFailure()
	}
	if base64.StdEncoding.EncodedLen(len(request.Message)) > MicrosoftGraphMaxBodyBytes {
		return GraphSendResult{}, &failure.ProviderFailure{Kind: failure.TooLarge, Phase: failure.PhaseHTTP}
	}
	body := microsoftGraphBody(request.Message)
	defer wipe(body)
	// No window of the Node's: the request's own timeout bounds it (the apps
	// pass a generous total, as URLSession's idle timeout never cut off a slow
	// but moving upload before Spec A phase 3).
	outcome := postGraphSendMail(ctx, client, request.AccessToken, body, 0)
	if outcome.status == 0 {
		return GraphSendResult{}, &failure.ProviderFailure{Kind: failure.TransportKind(ctx, outcome.written, outcome.err), Phase: failure.PhaseHTTP, RequestWritten: outcome.written}
	}
	return GraphSendResult{Status: outcome.status, RequestWritten: outcome.written, RetryAfterSeconds: outcome.retryAfter}, nil
}
