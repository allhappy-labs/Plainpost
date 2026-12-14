package accounts

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// The Google Calendar grant (SPEC-H 8.1: no CASA at launch, so Gmail mail signs in with an app password and Google
// sign-in is for Calendar only). A Direct Google account's calendar runs on its own grant: a Google sign-in for the
// two calendar scopes only, its refresh token in the vault under SecretKindGoogleCalendarRefreshToken (the apps'
// `account:<id>:google-calendar-refresh-token`), refreshed here with the build's Google client, apart from the mail
// credential whatever the mail signs in with. So:
//
//   - a refused calendar grant (invalid_grant) never marks the account needsSignIn: mail keeps working, and the
//     calendar alone asks to be connected again (the grant is refused without I/O until a new one is installed or the
//     account is registered again);
//   - the mail's own refresh, its needsSignIn and its credential state never touch the calendar's;
//   - a new grant is kept only for the mail account's own Google account (the installer's verify);
//   - the calendar grant is never revoked at Google: Google's revocation ends every grant of the client for the
//     person, the mail's sign-in too where the mail signs in with Google. Disconnecting forgets it
//     (ForgetGoogleCalendarGrant); removing the account deletes it (DeleteGoogleCalendarGrant, DeleteAccountSecrets).
//
// The calendar key holds one of three things: nothing (the account's calendar never had a grant decided: the
// migration below may still run), noCalendarGrant (decided: no grant, and never adopt), or the grant's refresh token.
//
// Migration (before SPEC-H 8.1 the calendar ran on the mail grant: Allow calendar access added the calendar scopes to
// the mail's sign-in), once per account. When an existing connection's sync (adopt; never a new setup) finds the
// calendar key empty, the account's Google mail refresh token, if the vault still holds one (an account still on
// Google sign-in, or one whose mail moved to an app password: the switch leaves google-refresh-token in the vault on
// purpose), is refreshed as the calendar's. Only an answer naming both calendar scopes makes it the calendar grant
// (copied to the calendar key, or the rotation it answered); a refusal or a grant without the calendar scopes records
// noCalendarGrant, so the calendar asks for its own sign-in and nothing adopts again; a transient failure records
// nothing, and the next sync tries again. Nothing is copied before Google proved the calendar scopes, so a failed
// adoption never leaves the mail token under the calendar's key. From then on the two are independent; Google doesn't
// rotate its refresh tokens, and should a migration refresh ever rotate one, only the calendar's copy takes it.
//
// Every refresh, install and forget of one account's calendar grant runs under one engine-wide lock per account
// (calendarLock), so a disconnect never interleaves with a sync's adoption or refresh, whatever the registrations.

// noCalendarGrant is the calendar key's value once the account's calendar is decided to have no grant: forgotten on
// disconnect, or a migration that found nothing to adopt. It is never sent to Google, and only a new grant replaces it.
var noCalendarGrant = []byte("plainpost-calendar-grant:none")

// calendarGrant is one registration's calendar grant state.
type calendarGrant struct {
	// pendingRotation, guarded by the account's calendarLock, is a rotated refresh token the vault didn't take (as
	// entry's, ENG-6).
	pendingRotation *pendingRotation

	mu    sync.Mutex // guards the fields below
	token cachedToken
	// refused: Google refused the grant; no refresh is tried until a new grant is installed or a new registration.
	refused bool
}

// GoogleToken is a Google Calendar access token.
type GoogleToken struct {
	AccessToken string
	// Calendar: the token answer named both calendar scopes. Without them the calendar needs a new consent.
	Calendar bool
}

// GoogleAuthorizationCode is a calendar consent's answer: the code, its PKCE verifier and its redirect URI.
type GoogleAuthorizationCode struct {
	Code, Verifier, RedirectURI string
}

// ErrNoRefreshToken is a code exchange whose answer carried no refresh token: nothing can be kept.
var ErrNoRefreshToken = errors.New("the Google answer carried no refresh token")

// calendarLock is accountID's calendar grant lock (one per account, across registrations).
func (e *Engine) calendarLock(accountID string) *sync.Mutex {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.calendarLocks == nil {
		e.calendarLocks = map[string]*sync.Mutex{}
	}
	lock := e.calendarLocks[accountID]
	if lock == nil {
		lock = &sync.Mutex{}
		e.calendarLocks[accountID] = lock
	}
	return lock
}

// GoogleCalendar reports whether the account's calendar may connect Google Calendar on its own grant: a Google
// sign-in account, or a password (app password) account on Gmail's servers, either with the build's Google client.
// Gmail's servers are the apps' rule for a Gmail account (MailProviderProfile.gmail: its IMAP and SMTP hosts).
func (a Account) GoogleCalendar() bool {
	if a.ClientID == "" {
		return false
	}
	switch a.Auth {
	case AuthOAuthGoogle:
		return true
	case AuthPassword:
		return strings.EqualFold(a.IMAP.Host, "imap.gmail.com") && strings.EqualFold(a.SMTP.Host, "smtp.gmail.com")
	}
	return false
}

func calendarGrantRef(accountID string) (host.SecretRef, error) {
	return host.NewDeviceSecretRef(accountID, host.SecretKindGoogleCalendarRefreshToken)
}

// GoogleCalendarAccessToken is the account's calendar access token, from its calendar grant: a cached one is
// answered, otherwise the grant is refreshed (one refresh at a time; callers that find it expired together share
// it). rejected, when set, is a token the Calendar API refused (HTTP 401): it is dropped unless a newer one already
// replaced it. adopt allows the one-time migration from the mail grant (see above): an existing connection's sync
// passes true, a new setup false. A grant without both calendar scopes answers Calendar false. Errors:
// *ProviderError (a refusal: invalid_grant, or NeedsSignInMessage for a grant already refused), *CredentialError (no
// calendar grant: host.ErrSecretNotFound, or the vault's failure), ErrUnknownAccount, ErrWrongAuth.
func (e *Engine) GoogleCalendarAccessToken(ctx context.Context, accountID, rejected string, adopt bool) (GoogleToken, error) {
	entry := e.lookup(accountID)
	if entry == nil {
		return GoogleToken{}, ErrUnknownAccount
	}
	if !e.withCalendarClient(entry.account).GoogleCalendar() {
		return GoogleToken{}, ErrWrongAuth
	}
	g := &entry.calendar
	if rejected != "" {
		g.invalidate(rejected)
	}
	if got, ok := e.cachedCalendar(g); ok {
		return got, nil
	}
	if g.isRefused() {
		return GoogleToken{}, &ProviderError{Failure: needsSignInFailure()}
	}
	lock := e.calendarLock(accountID)
	lock.Lock()
	defer lock.Unlock()
	if got, ok := e.cachedCalendar(g); ok {
		return got, nil
	}
	if g.isRefused() {
		return GoogleToken{}, &ProviderError{Failure: needsSignInFailure()}
	}
	return e.refreshCalendar(ctx, entry, adopt)
}

// refreshCalendar refreshes the calendar grant under the account's calendarLock.
func (e *Engine) refreshCalendar(ctx context.Context, entry *entry, adopt bool) (GoogleToken, error) {
	account := e.withCalendarClient(entry.account)
	g := &entry.calendar
	ref, err := calendarGrantRef(account.ID)
	if err != nil {
		return GoogleToken{}, ErrInvalidAccount
	}
	stored, revision, revisions, err := e.calendarRefreshToken(ctx, entry, ref)
	if errors.Is(err, errCalendarGrantUndecided) {
		if !adopt {
			return GoogleToken{}, &CredentialError{Err: host.ErrSecretNotFound}
		}
		return e.adoptMailGrant(ctx, entry, ref)
	}
	if err != nil {
		return GoogleToken{}, err
	}
	request := provider.OAuthRefreshRequest{Provider: provider.OAuthGoogle, RefreshToken: string(stored), ClientID: account.ClientID, ClientSecret: account.ClientSecret}
	answer, f := provider.OAuthRefresh(ctx, e.deps.HTTP, request)
	if f != nil {
		if ClassifyRefreshFailure(provider.OAuthGoogle, f) == RefreshReauthorize {
			e.refuseCalendar(entry)
		}
		return GoogleToken{}, &ProviderError{Failure: f}
	}
	verdict := CheckGrantedScopes("google-calendar", answer.Scopes)
	if rotated := answer.RefreshToken; rotated != "" && rotated != request.RefreshToken && e.current(entry) {
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), rotationPersistTimeout)
		err := e.persistRotation(persist, ref, []byte(rotated), revision, revisions)
		cancel()
		if err != nil {
			g.pendingRotation = &pendingRotation{value: []byte(rotated), revision: revision, revisions: revisions}
		} else {
			g.pendingRotation = nil
		}
	}
	return e.cacheCalendar(entry, answer, verdict.Calendar), nil
}

// adoptMailGrant is the one-time migration (see above), under the account's calendarLock with the calendar key empty.
func (e *Engine) adoptMailGrant(ctx context.Context, entry *entry, ref host.SecretRef) (GoogleToken, error) {
	account := e.withCalendarClient(entry.account)
	legacy, err := host.NewDeviceSecretRef(account.ID, host.SecretKindGoogleRefreshToken)
	if err != nil {
		return GoogleToken{}, ErrInvalidAccount
	}
	mail, _, _, err := e.readCalendarSecret(ctx, legacy)
	if errors.Is(err, host.ErrSecretNotFound) {
		// Nothing to adopt: decided, the calendar asks for its own sign-in.
		e.decideNoCalendarGrant(ctx, entry, ref)
		return GoogleToken{}, &CredentialError{Err: host.ErrSecretNotFound}
	}
	if err != nil {
		return GoogleToken{}, err
	}
	request := provider.OAuthRefreshRequest{Provider: provider.OAuthGoogle, RefreshToken: string(mail), ClientID: account.ClientID, ClientSecret: account.ClientSecret}
	answer, f := provider.OAuthRefresh(ctx, e.deps.HTTP, request)
	if f != nil {
		if ClassifyRefreshFailure(provider.OAuthGoogle, f) == RefreshReauthorize {
			// Google refused the mail token as the calendar's: never adopted, and the calendar connects anew. The
			// mail's own state is the mail's refresh's to decide.
			e.decideNoCalendarGrant(ctx, entry, ref)
			e.refuseCalendar(entry)
		}
		return GoogleToken{}, &ProviderError{Failure: f}
	}
	verdict := CheckGrantedScopes("google-calendar", answer.Scopes)
	if !verdict.Calendar {
		// The mail grant never allowed the calendar: it isn't the calendar's to keep.
		e.decideNoCalendarGrant(ctx, entry, ref)
		return e.cacheCalendar(entry, answer, false), nil
	}
	keep := mail
	if answer.RefreshToken != "" {
		keep = []byte(answer.RefreshToken)
	}
	if e.current(entry) {
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), rotationPersistTimeout)
		err := e.deps.Secrets.Put(persist, ref, keep)
		cancel()
		if err != nil {
			// Not kept: this token serves now, and the next refresh adopts again.
			return GoogleToken{AccessToken: answer.AccessToken, Calendar: true}, nil
		}
	}
	return e.cacheCalendar(entry, answer, true), nil
}

// decideNoCalendarGrant records that the account's calendar has no grant (noCalendarGrant). A vault that doesn't take
// it leaves the key empty, and the next sync decides again.
func (e *Engine) decideNoCalendarGrant(ctx context.Context, entry *entry, ref host.SecretRef) {
	if !e.current(entry) {
		return
	}
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), rotationPersistTimeout)
	_ = e.deps.Secrets.Put(persist, ref, noCalendarGrant)
	cancel()
}

func (e *Engine) refuseCalendar(entry *entry) {
	if !e.current(entry) {
		return
	}
	entry.calendar.mu.Lock()
	entry.calendar.refused = true
	entry.calendar.mu.Unlock()
}

func (e *Engine) cacheCalendar(entry *entry, answer provider.OAuthTokens, calendar bool) GoogleToken {
	if e.current(entry) {
		entry.calendar.mu.Lock()
		entry.calendar.token = cachedToken{value: answer.AccessToken, expiresAt: answer.ExpiresAt, calendar: calendar}
		entry.calendar.mu.Unlock()
	}
	return GoogleToken{AccessToken: answer.AccessToken, Calendar: calendar}
}

// errCalendarGrantUndecided is an empty calendar key: the migration hasn't run.
var errCalendarGrantUndecided = errors.New("the calendar grant is undecided")

// calendarRefreshToken is the refresh token the calendar's next refresh sends, with the vault revision a rotation of
// it replaces. A kept rotation is written first (as refreshToken). An empty key is errCalendarGrantUndecided;
// noCalendarGrant is *CredentialError{host.ErrSecretNotFound}. The calendar's reads never change the account's state:
// that is the mail credential's.
func (e *Engine) calendarRefreshToken(ctx context.Context, entry *entry, ref host.SecretRef) ([]byte, uint64, bool, error) {
	g := &entry.calendar
	if pending := g.pendingRotation; pending != nil {
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), rotationPersistTimeout)
		err := e.persistRotation(persist, ref, pending.value, pending.revision, pending.revisions)
		cancel()
		if err != nil {
			return pending.value, pending.revision, pending.revisions, nil
		}
		g.pendingRotation = nil
	}
	value, revision, revisions, err := e.readCalendarSecret(ctx, ref)
	if errors.Is(err, host.ErrSecretNotFound) {
		return nil, 0, false, errCalendarGrantUndecided
	}
	if err == nil && bytes.Equal(value, noCalendarGrant) {
		return nil, 0, false, &CredentialError{Err: host.ErrSecretNotFound}
	}
	return value, revision, revisions, err
}

// readCalendarSecret reads one secret without touching the account's state.
func (e *Engine) readCalendarSecret(ctx context.Context, ref host.SecretRef) ([]byte, uint64, bool, error) {
	var (
		value     []byte
		revision  uint64
		revisions bool
		err       error
	)
	if store, ok := e.deps.Secrets.(host.RevisionedSecretStore); ok {
		value, revision, err = store.GetRevision(ctx, ref)
		revisions = true
	} else {
		value, err = e.deps.Secrets.Get(ctx, ref)
	}
	if err == nil && len(value) == 0 {
		err = host.ErrSecretNotFound
	}
	if err != nil {
		return nil, 0, false, &CredentialError{Err: err}
	}
	return value, revision, revisions, nil
}

// InstallGoogleCalendarGrant redeems a calendar consent's authorization code as the account's Google client and,
// when Google granted both calendar scopes and verify accepts the new access token (the calendar engine checks the
// grant is the mail account's own Google account), keeps the refresh token as the account's calendar grant
// (replacing any earlier one or noCalendarGrant) and its access token as the calendar's. A grant without the calendar
// scopes answers Calendar false and keeps nothing; a verify error is answered as it is and keeps nothing: either way
// an earlier grant stays. The mail credential is never read or written. Errors: *ProviderError (Google refused the
// code or the client), ErrNoRefreshToken, verify's, *CredentialError (the vault didn't take it), ErrUnknownAccount,
// ErrWrongAuth.
func (e *Engine) InstallGoogleCalendarGrant(ctx context.Context, accountID string, code GoogleAuthorizationCode,
	verify func(ctx context.Context, accessToken string) error) (GoogleToken, error) {
	entry := e.lookup(accountID)
	if entry == nil {
		return GoogleToken{}, ErrUnknownAccount
	}
	account := e.withCalendarClient(entry.account)
	if !account.GoogleCalendar() {
		return GoogleToken{}, ErrWrongAuth
	}
	ref, err := calendarGrantRef(account.ID)
	if err != nil {
		return GoogleToken{}, ErrInvalidAccount
	}
	lock := e.calendarLock(accountID)
	lock.Lock()
	defer lock.Unlock()
	answer, f := provider.OAuthExchange(ctx, e.deps.HTTP, provider.OAuthExchangeRequest{
		Provider: provider.OAuthGoogle, Code: code.Code, Verifier: code.Verifier, RedirectURI: code.RedirectURI,
		ClientID: account.ClientID, ClientSecret: account.ClientSecret,
	})
	if f != nil {
		return GoogleToken{}, &ProviderError{Failure: f}
	}
	verdict := CheckGrantedScopes("google-calendar", answer.Scopes)
	if !verdict.Calendar {
		return GoogleToken{AccessToken: answer.AccessToken}, nil
	}
	if answer.RefreshToken == "" {
		return GoogleToken{}, ErrNoRefreshToken
	}
	if verify != nil {
		if err := verify(ctx, answer.AccessToken); err != nil {
			return GoogleToken{}, err
		}
	}
	// The code is spent: the new grant must be kept even if the caller gives up now.
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), rotationPersistTimeout)
	err = e.deps.Secrets.Put(persist, ref, []byte(answer.RefreshToken))
	cancel()
	if err != nil {
		return GoogleToken{}, &CredentialError{Err: err}
	}
	g := &entry.calendar
	g.pendingRotation = nil
	if e.current(entry) {
		g.mu.Lock()
		g.refused = false
		g.token = cachedToken{value: answer.AccessToken, expiresAt: answer.ExpiresAt, calendar: true}
		g.mu.Unlock()
	}
	return GoogleToken{AccessToken: answer.AccessToken, Calendar: true}, nil
}

// ForgetGoogleCalendarGrant forgets the account's calendar grant (its last Google calendar disconnected): the key
// becomes noCalendarGrant, so connecting again asks Google and no sync adopts the mail grant after it, and the access
// token goes. It is never revoked at Google (see above). The ref is derived from the ID, so it needs no registration.
func (e *Engine) ForgetGoogleCalendarGrant(ctx context.Context, accountID string) error {
	return e.dropCalendarGrant(ctx, accountID, false)
}

// DeleteGoogleCalendarGrant deletes the account's calendar key (the account's removal). A key already gone is not an
// error.
func (e *Engine) DeleteGoogleCalendarGrant(ctx context.Context, accountID string) error {
	return e.dropCalendarGrant(ctx, accountID, true)
}

func (e *Engine) dropCalendarGrant(ctx context.Context, accountID string, remove bool) error {
	ref, err := calendarGrantRef(accountID)
	if err != nil {
		return ErrInvalidAccount
	}
	lock := e.calendarLock(accountID)
	lock.Lock()
	defer lock.Unlock()
	if entry := e.lookup(accountID); entry != nil {
		g := &entry.calendar
		g.pendingRotation = nil
		g.mu.Lock()
		g.token = cachedToken{}
		g.refused = false
		g.mu.Unlock()
	}
	if remove {
		if err := e.deps.Secrets.Delete(ctx, ref); err != nil && !errors.Is(err, host.ErrSecretNotFound) {
			return err
		}
		return nil
	}
	return e.deps.Secrets.Put(ctx, ref, noCalendarGrant)
}

func (e *Engine) cachedCalendar(g *calendarGrant) (GoogleToken, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.token.value == "" || g.token.expiresAt.Sub(e.deps.Now()) <= refreshMargin {
		return GoogleToken{}, false
	}
	return GoogleToken{AccessToken: g.token.value, Calendar: g.token.calendar}, true
}

func (g *calendarGrant) invalidate(rejected string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.token.value == rejected {
		g.token = cachedToken{}
	}
}

func (g *calendarGrant) isRefused() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.refused
}
