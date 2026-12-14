package provider

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
)

const microsoftTokenEndpointURL = "https://login.microsoftonline.com/common/oauth2/v2.0/token"

// microsoftTokenRequestScope is what a token call asks for. offline_access is
// asked for at consent, as the apps' own Microsoft sign-in does.
const microsoftTokenRequestScope = microsoftIMAPScope + " " + microsoftSMTPScope

// microsoftGraphTokenRequestScope is what a Graph token call asks for.
const microsoftGraphTokenRequestScope = microsoftGraphUserReadScope + " " + microsoftGraphMailSendScope

func microsoftTokenEndpoint() string {
	if override := microsoftTokenEndpointOverride.Load(); override != nil {
		return *override
	}
	return microsoftTokenEndpointURL
}

// microsoftTokenClient redeems and refreshes with the Node's own client, through
// the bounded token call Google uses, and never follows a redirect.
type microsoftTokenClient struct{ adapter *googleHTTPAdapter }

func newMicrosoftTokenClient(client *http.Client, config MicrosoftOAuthRuntimeConfig) (*microsoftTokenClient, error) {
	if client == nil || !ValidMicrosoftClientID(config.ClientID) {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	adapter, err := newGoogleTokenClient(client, config.ClientID, "", config.ClientSecretLoader)
	if err != nil {
		return nil, err
	}
	adapter.tokenEndpoint, adapter.microsoft = microsoftTokenEndpoint(), true
	return &microsoftTokenClient{adapter: adapter}, nil
}

func (tokens *microsoftTokenClient) Refresh(ctx context.Context, refreshToken string) (googleToken, error) {
	if tokens == nil || !validToken(refreshToken) {
		return googleToken{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	return tokens.adapter.postToken(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {tokens.adapter.clientID},
		"scope":         {microsoftTokenRequestScope},
	})
}

// Graph asks for a Graph token with the stored refresh token. One token call
// names one resource, so this is a call of its own beside the Exchange refresh.
// Microsoft may rotate the refresh token here too: the caller persists it
// before anything else (refreshMicrosoftGraph).
func (tokens *microsoftTokenClient) Graph(ctx context.Context, refreshToken string) (googleToken, error) {
	if tokens == nil || !validToken(refreshToken) {
		return googleToken{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	return tokens.adapter.postToken(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {tokens.adapter.clientID},
		"scope":         {microsoftGraphTokenRequestScope},
	})
}

func (tokens *microsoftTokenClient) Exchange(ctx context.Context, code, verifier, redirectURI string) (googleToken, error) {
	if tokens == nil {
		return googleToken{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	return tokens.adapter.postToken(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {tokens.adapter.clientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"scope":         {microsoftTokenRequestScope},
	})
}

// hasMicrosoftScopes accepts an Exchange token answer that names both mailbox
// scopes, or names none (OAuth 2.0: then the grant is what was asked for).
// Microsoft may name scopes in any case, so each is compared whole but without
// case, never by prefix. One naming a Graph or Google scope is no Exchange
// token: its audience is another resource, as verifiedMicrosoftGraphToken
// refuses the reverse (Protocol/oauth-v1, granted-scopes-v1).
func hasMicrosoftScopes(scope string) bool {
	granted := strings.Fields(scope)
	if len(granted) == 0 {
		return true
	}
	imap, smtp := false, false
	for _, value := range granted {
		if strings.HasPrefix(strings.ToLower(value), "https://graph.microsoft.com/") || strings.EqualFold(value, gmailMailScope) {
			return false
		}
		imap = imap || strings.EqualFold(value, microsoftIMAPScope)
		smtp = smtp || strings.EqualFold(value, microsoftSMTPScope)
	}
	return imap && smtp
}

// verifiedMicrosoftCredential is the credential of a token answer, or an
// authentication failure when the answer is not usable.
func verifiedMicrosoftCredential(token googleToken, refreshToken string, now func() time.Time) (oauthCredential, error) {
	expiresAt := token.expiresAt.UTC().Truncate(time.Second)
	if !strings.EqualFold(token.tokenType, "Bearer") || !validToken(token.accessToken) || !validToken(refreshToken) || token.expiresAt.IsZero() ||
		!expiresAt.After(now().UTC().Truncate(time.Second)) || !hasMicrosoftScopes(token.scope) {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	return oauthCredential{AccessToken: token.accessToken, RefreshToken: refreshToken, ExpiresAt: expiresAt}, nil
}

// refreshMicrosoftCredential is the only Microsoft refresh path. Microsoft
// rotates refresh tokens, so each new one is stored before it is used. A crash
// between the answer and the store loses the new token at worst: the old one
// then fails or works, and a failure shows authentication_required.
func refreshMicrosoftCredential(caller context.Context, ref host.SecretRef, store host.SecretStore, current oauthCredential, config MicrosoftOAuthRuntimeConfig, client *http.Client, now func() time.Time) (oauthCredential, error) {
	if store == nil || !ValidMicrosoftClientID(config.ClientID) || !validToken(current.RefreshToken) || client == nil || now == nil {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	ctx, cancel := context.WithTimeout(caller, gmailRefreshTimeout)
	defer cancel()
	tokens, err := newMicrosoftTokenClient(client, config)
	if err != nil {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	token, err := tokens.Refresh(ctx, current.RefreshToken)
	if err != nil {
		return oauthCredential{}, googleCallFailure(caller, err)
	}
	refreshToken := token.refreshToken
	if refreshToken == "" {
		refreshToken = current.RefreshToken
	}
	updated, err := verifiedMicrosoftCredential(token, refreshToken, now)
	if err != nil {
		return oauthCredential{}, err
	}
	// A refresh changes the tokens only (credential-v2): who signed in, the
	// mailbox and the grant stay.
	updated.Subject, updated.Mailbox, updated.Grant = current.Subject, current.Mailbox, current.Grant
	if err := persistRefreshedCredential(caller, ref, store, current, updated, parseMicrosoftCredential, marshalMicrosoftCredential, now); err != nil {
		return oauthCredential{}, err
	}
	return updated, nil
}
