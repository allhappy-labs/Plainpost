package accounts

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
)

// refreshMargin: a cached token is refreshed once fewer than this remain (the apps' 120 s).
const refreshMargin = 120 * time.Second

// The scopes the apps' tokens are read against (MicrosoftMailOAuthProvider, GoogleOAuthTokenClient).
const (
	googleMailScope          = provider.GmailMailScope
	googleCalendarList       = "https://www.googleapis.com/auth/calendar.calendarlist.readonly"
	googleCalendarEvents     = "https://www.googleapis.com/auth/calendar.events"
	microsoftExchangeScope   = "https://outlook.office.com/IMAP.AccessAsUser.All https://outlook.office.com/SMTP.Send"
	microsoftGraphUserRead   = "https://graph.microsoft.com/User.Read"
	microsoftGraphMailSend   = "https://graph.microsoft.com/Mail.Send"
	microsoftGraphScope      = microsoftGraphUserRead + " " + microsoftGraphMailSend
	microsoftGraphPrefix     = "https://graph.microsoft.com/"
	microsoftOutlookPrefix   = "https://outlook.office.com/"
	microsoftOutlook365Prefx = "https://outlook.office365.com/"
)

// MailSend is whether a Graph token may send mail (Mail.Send in the token answer's scopes).
type MailSend string

const (
	MailSendGranted MailSend = "granted"
	MailSendMissing MailSend = "missing"
	// MailSendUnknown: the answer named no scopes; Graph is tried and a 403 falls back to SMTP.
	MailSendUnknown MailSend = "unknown"
)

// RefreshClass is what a failed refresh means for a device account (Protocol/oauth-v1 token-errors-v1, appClass
// where it differs from class): Reauthorize marks the account needsSignIn, ClientRejected is the build's OAuth
// client refused (no mark), Unavailable and Invalid are transient (Invalid: an answer the device can't
// attribute to the provider, behind a captive portal say), Cancelled the caller's.
type RefreshClass string

const (
	RefreshReauthorize    RefreshClass = "reauthorize"
	RefreshClientRejected RefreshClass = "client-rejected"
	RefreshUnavailable    RefreshClass = "unavailable"
	RefreshInvalid        RefreshClass = "invalid"
	RefreshCancelled      RefreshClass = "cancelled"
)

// Transient reports whether the class is the vectors' "transient".
func (c RefreshClass) Transient() bool { return c == RefreshUnavailable || c == RefreshInvalid }

// ClassifyRefreshFailure classes a token refresh's failure as the apps' adapter and token providers do
// (ProviderFailureAdapter.googleOAuthError / microsoftOAuthError for a refresh, then
// GoogleAccessTokenProvider / MicrosoftAccessTokenProvider: invalidGrant and scopeMissing reauthorize).
func ClassifyRefreshFailure(issuer provider.OAuthProvider, f *failure.ProviderFailure) RefreshClass {
	if f == nil {
		return RefreshInvalid
	}
	if f.Kind == failure.Cancelled {
		return RefreshCancelled
	}
	if f.HTTPStatus == 0 {
		// Refused before any I/O: a refresh token that can't be framed is a dead grant.
		if f.Kind == failure.Rejected && f.Message == "invalid_request" && !f.RequestWritten {
			return RefreshReauthorize
		}
		return RefreshUnavailable
	}
	switch status := f.HTTPStatus; {
	case status == 400 || status == 401:
		switch issuer {
		case provider.OAuthGoogle:
			switch f.Message {
			case "invalid_grant", "unauthorized_client", "invalid_scope":
				return RefreshReauthorize
			case "invalid_client", "deleted_client", "redirect_uri_mismatch":
				return RefreshClientRejected
			}
		case provider.OAuthMicrosoft:
			switch f.Message {
			case "invalid_grant", "interaction_required", "invalid_scope", "consent_required":
				return RefreshReauthorize
			case "invalid_client", "unauthorized_client":
				return RefreshClientRejected
			}
		}
		return RefreshInvalid
	case status == 408 || status == 429 || status >= 500 && status <= 599:
		return RefreshUnavailable
	}
	return RefreshInvalid
}

// TokenCheck is a successful token answer's scopes read as the apps read them (Protocol/oauth-v1
// granted-scopes-v1, appAccepted where it differs from accepted).
type TokenCheck struct {
	Accepted bool
	// Reauthorize: refused because a scope the grant needs is missing (scopeMissing), which marks the
	// account; otherwise a refusal is a token for another audience, transient.
	Reauthorize   bool
	ReadsIdentity bool
	MailSend      MailSend
	// Calendar (google): the answer names both narrow calendar scopes, so the account's calendar may
	// run on the grant. Mail never depends on it; an answer naming no scope proves no calendar.
	Calendar bool
}

// CheckGrantedScopes reads a token answer's scopes. token is google, google-calendar, microsoft-exchange or
// microsoft-graph. An answer that names no scope is what was asked for, except for google-calendar: the calendar
// grant (SPEC-H 8.1, calendar_grant.go) holds the calendar only when its answer names both calendar scopes, and
// never needs the mail scope.
func CheckGrantedScopes(token string, scopes []string) TokenCheck {
	var named []string
	for _, scope := range scopes {
		for _, field := range strings.Fields(scope) {
			named = append(named, field)
		}
	}
	switch token {
	case "google":
		if len(named) == 0 {
			return TokenCheck{Accepted: true}
		}
		if provider.GrantHoldsMailScope("google", named) {
			return TokenCheck{Accepted: true, Calendar: slices.Contains(named, googleCalendarList) && slices.Contains(named, googleCalendarEvents)}
		}
		return TokenCheck{Reauthorize: true}
	case "google-calendar":
		return TokenCheck{Accepted: true, Calendar: slices.Contains(named, googleCalendarList) && slices.Contains(named, googleCalendarEvents)}
	case "microsoft-exchange":
		if len(named) == 0 {
			return TokenCheck{Accepted: true}
		}
		got := map[string]bool{}
		for _, scope := range named {
			lowered := strings.ToLower(scope)
			if strings.HasPrefix(lowered, microsoftGraphPrefix) || lowered == googleMailScope {
				return TokenCheck{}
			}
			got[lowered] = true
		}
		for _, want := range strings.Fields(microsoftExchangeScope) {
			if !got[strings.ToLower(want)] {
				return TokenCheck{Reauthorize: true}
			}
		}
		return TokenCheck{Accepted: true}
	case "microsoft-graph":
		if len(named) == 0 {
			return TokenCheck{Accepted: true, ReadsIdentity: true, MailSend: MailSendUnknown}
		}
		got := map[string]bool{}
		for _, scope := range named {
			lowered := strings.ToLower(scope)
			if strings.HasPrefix(lowered, microsoftOutlookPrefix) || strings.HasPrefix(lowered, microsoftOutlook365Prefx) || lowered == googleMailScope {
				return TokenCheck{}
			}
			got[strings.TrimPrefix(lowered, microsoftGraphPrefix)] = true
		}
		check := TokenCheck{Accepted: true, MailSend: MailSendMissing}
		check.ReadsIdentity = got[strings.ToLower(strings.TrimPrefix(microsoftGraphUserRead, microsoftGraphPrefix))]
		if got[strings.ToLower(strings.TrimPrefix(microsoftGraphMailSend, microsoftGraphPrefix))] {
			check.MailSend = MailSendGranted
		}
		return check
	}
	return TokenCheck{}
}

// token is one access token for an account, and how a caller came by it.
type token struct {
	value     string
	mailSend  MailSend
	expiresAt time.Time
}

// accessToken returns the account's cached access token for r, or refreshes one. A failure is a
// *failure.ProviderFailure wrapped in *ProviderError or a *CredentialError. A rotation the vault can't take
// doesn't fail it: the rotated token is kept on the entry and written before the next refresh (ENG-6).
func (e *Engine) accessToken(ctx context.Context, entry *entry, r resource) (token, error) {
	if entry.signInNeeded() {
		return token{}, &ProviderError{Failure: needsSignInFailure()}
	}
	if cached, ok := e.cached(entry, r); ok {
		return cached, nil
	}
	entry.refresh.Lock()
	defer entry.refresh.Unlock()
	if entry.signInNeeded() {
		return token{}, &ProviderError{Failure: needsSignInFailure()}
	}
	if cached, ok := e.cached(entry, r); ok {
		return cached, nil
	}
	return e.refresh(ctx, entry, r)
}

func (e *Engine) cached(entry *entry, r resource) (token, bool) {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	cached, ok := entry.tokens[r]
	if !ok || cached.expiresAt.Sub(e.deps.Now()) <= refreshMargin {
		return token{}, false
	}
	return token{value: cached.value, mailSend: cached.mailSend, expiresAt: cached.expiresAt}, true
}

// invalidate drops the cached token for r only if it is still rejected (a newer one is kept).
func (e *Engine) invalidate(entry *entry, r resource, rejected string) {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.tokens[r].value == rejected {
		delete(entry.tokens, r)
	}
}

// ProviderError is a provider's refusal: the failure's facts.
type ProviderError struct{ Failure *failure.ProviderFailure }

func (e *ProviderError) Error() string { return e.Failure.Error() }

// refresh runs one token refresh under the entry's refresh lock: read the refresh token, call the provider,
// classify a failure (a Reauthorize marks the account; a Graph refresh never does, as Graph is optional and
// Exchange decides), check the answer's scopes, persist a rotated refresh token, and only then cache and
// return the access token.
func (e *Engine) refresh(ctx context.Context, entry *entry, r resource) (token, error) {
	account := entry.account
	issuer := provider.OAuthGoogle
	check := "google"
	var request provider.OAuthRefreshRequest
	switch account.Auth {
	case AuthOAuthGoogle:
		if r != resourceMail {
			return token{}, ErrWrongAuth
		}
	case AuthOAuthMicrosoft:
		issuer = provider.OAuthMicrosoft
		check = "microsoft-exchange"
		request.Scope, request.Resource = microsoftExchangeScope, provider.MicrosoftExchange
		if r == resourceGraph {
			check = "microsoft-graph"
			request.Scope, request.Resource = microsoftGraphScope, provider.MicrosoftGraph
		}
	default:
		return token{}, ErrWrongAuth
	}
	request.Provider = issuer
	client, err := e.oauthClient(account)
	if err != nil {
		if ctx.Err() == nil {
			e.setState(ctx, entry, StateUnavailable, "no OAuth client is known for "+string(account.Auth)+" yet")
		}
		return token{}, &CredentialError{Err: err}
	}
	request.ClientID, request.ClientSecret = client.ID, client.Secret
	stored, revision, revisions, err := e.refreshToken(ctx, entry)
	if err != nil {
		return token{}, err
	}
	request.RefreshToken = string(stored)
	answer, f := provider.OAuthRefresh(ctx, e.deps.HTTP, request)
	if f != nil {
		if r == resourceMail && ClassifyRefreshFailure(issuer, f) == RefreshReauthorize {
			e.setState(ctx, entry, StateNeedsSignIn, "the provider refused the account's grant ("+f.Message+")")
		}
		return token{}, &ProviderError{Failure: f}
	}
	verdict := CheckGrantedScopes(check, answer.Scopes)
	if !verdict.Accepted {
		refusal := &failure.ProviderFailure{Kind: failure.Rejected, Phase: failure.PhaseHTTP, HTTPStatus: 200, RequestWritten: true, Message: "wrong_audience"}
		if verdict.Reauthorize {
			refusal.Kind, refusal.Message = failure.AuthFailed, "scope_missing"
			if r == resourceMail {
				e.setState(ctx, entry, StateNeedsSignIn, "the grant lacks the mail scope")
			}
		}
		return token{}, &ProviderError{Failure: refusal}
	}
	// The provider has committed a rotation before the core sees it, so the stored token is already dead:
	// persist the new one before the access token is used, by compare-and-swap so an account deleted or
	// signed in again meanwhile isn't overwritten. A newer registration owns the record outright.
	if rotated := answer.RefreshToken; rotated != "" && rotated != request.RefreshToken && e.current(entry) {
		// The caller's cancellation (a CancelSubmit, a Checkpoint) must not lose it now: the old token is dead.
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), rotationPersistTimeout)
		err := e.persistRotation(persist, account.RefreshToken, []byte(rotated), revision, revisions)
		cancel()
		if err != nil {
			// The vault didn't take it (locked, busy, a host timeout). Dropping it would leave only a retired
			// token: keep it as the live one, write it before the next refresh, and use this access token now.
			entry.pendingRotation = &pendingRotation{value: []byte(rotated), revision: revision, revisions: revisions}
		} else {
			entry.pendingRotation = nil
		}
	}
	got := token{value: answer.AccessToken, mailSend: verdict.MailSend, expiresAt: answer.ExpiresAt}
	if e.current(entry) {
		entry.mu.Lock()
		if !entry.needsSignIn {
			entry.tokens[r] = cachedToken{value: answer.AccessToken, expiresAt: answer.ExpiresAt, mailSend: verdict.MailSend}
		}
		entry.mu.Unlock()
	}
	return got, nil
}

// refreshToken is the refresh token the next refresh sends, with the vault revision a rotation of it replaces.
// A rotation kept from an earlier refresh is written first: once the vault takes it (or another writer, a new
// sign-in or a deletion, replaced the record meanwhile), the vault is read as usual; while it still can't, the
// kept token is the live one and is sent as is. Called under entry.refresh.
func (e *Engine) refreshToken(ctx context.Context, entry *entry) ([]byte, uint64, bool, error) {
	if pending := entry.pendingRotation; pending != nil {
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), rotationPersistTimeout)
		err := e.persistRotation(persist, entry.account.RefreshToken, pending.value, pending.revision, pending.revisions)
		cancel()
		if err != nil {
			return pending.value, pending.revision, pending.revisions, nil
		}
		entry.pendingRotation = nil
	}
	return e.readSecret(ctx, entry, entry.account.RefreshToken)
}

// rotationPersistTimeout bounds the vault write of a rotated refresh token, which outlives the caller's context.
const rotationPersistTimeout = 30 * time.Second

// persistRotation writes a rotated refresh token. A compare-and-swap that finds another value stored (a new
// sign-in, a deletion) is not an error: that writer wins.
func (e *Engine) persistRotation(ctx context.Context, ref host.SecretRef, rotated []byte, revision uint64, revisions bool) error {
	if revisions {
		store := e.deps.Secrets.(host.RevisionedSecretStore)
		err := store.PutIfRevision(ctx, ref, rotated, revision)
		if errors.Is(err, host.ErrSecretConflict) {
			return nil
		}
		return err
	}
	return e.deps.Secrets.Put(ctx, ref, rotated)
}

// Refresh refreshes an OAuth account's access token for its mailbox (Exchange for Microsoft) or, with graph,
// Graph, ignoring the cache: core-api-v1 OAuthRefresh with accountID. The rotated refresh token stays in the
// vault; the answer carries the access token alone.
func (e *Engine) Refresh(ctx context.Context, accountID string, issuer provider.OAuthProvider, graph bool) (provider.OAuthTokens, error) {
	entry := e.lookup(accountID)
	if entry == nil {
		return provider.OAuthTokens{}, ErrUnknownAccount
	}
	want := AuthOAuthGoogle
	if issuer == provider.OAuthMicrosoft {
		want = AuthOAuthMicrosoft
	}
	r := resourceMail
	if graph {
		r = resourceGraph
	}
	if entry.account.Auth != want || (graph && want != AuthOAuthMicrosoft) {
		return provider.OAuthTokens{}, ErrWrongAuth
	}
	if entry.signInNeeded() {
		return provider.OAuthTokens{}, &ProviderError{Failure: needsSignInFailure()}
	}
	entry.refresh.Lock()
	defer entry.refresh.Unlock()
	got, err := e.refresh(ctx, entry, r)
	if err != nil {
		return provider.OAuthTokens{}, err
	}
	return provider.OAuthTokens{AccessToken: got.value, TokenType: "Bearer", ExpiresAt: got.expiresAt}, nil
}

// SetupAccessToken is account setup's one refresh (AddAccount and UpdateAccount with Microsoft credentials and no
// access token, CR-5): an Exchange access token from refreshToken with the build's client, before anything is stored.
// rotated is the refresh token the provider answered instead, which the caller stores in place of refreshToken ("":
// unchanged). A refusal is a *ProviderError; a build without a Microsoft client is ErrNoOAuthClient. Nothing is cached
// and no state changes: there is no account yet.
func (e *Engine) SetupAccessToken(ctx context.Context, auth AuthKind, refreshToken string) (access, rotated string, err error) {
	if auth != AuthOAuthMicrosoft {
		return "", "", ErrWrongAuth
	}
	client, err := e.oauthClient(Account{Auth: auth})
	if err != nil {
		return "", "", err
	}
	request := provider.OAuthRefreshRequest{Provider: provider.OAuthMicrosoft, RefreshToken: refreshToken, ClientID: client.ID,
		ClientSecret: client.Secret, Scope: microsoftExchangeScope, Resource: provider.MicrosoftExchange}
	answer, f := provider.OAuthRefresh(ctx, e.deps.HTTP, request)
	if f != nil {
		return "", "", &ProviderError{Failure: f}
	}
	if verdict := CheckGrantedScopes("microsoft-exchange", answer.Scopes); !verdict.Accepted {
		return "", "", &ProviderError{Failure: &failure.ProviderFailure{Kind: failure.AuthFailed, Phase: failure.PhaseHTTP,
			HTTPStatus: 200, RequestWritten: true, Message: "scope_missing"}}
	}
	if answer.RefreshToken != "" && answer.RefreshToken != refreshToken {
		rotated = answer.RefreshToken
	}
	return answer.AccessToken, rotated, nil
}
