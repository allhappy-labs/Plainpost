// Package accounts is a device's account credentials in the core (Spec A, phase 4 plan decision 12): the
// registry of the device's accounts, their credentials read and written through the SecretStore host port
// (core/host), the OAuth access tokens it refreshes from them, and the credential orchestration the apps
// used to do in Swift:
//
//   - a token the server refused is dropped, refreshed and retried once (MailCredentialResolver); a refreshed
//     token that is refused again, or a refresh the provider refuses, marks the account needsSignIn
//     (an AccountState event);
//   - a rotated refresh token is persisted (secretPut, compare-and-swap when the host offers it) before the
//     new access token is used (GoogleAccessTokenProvider, MicrosoftAccessTokenProvider);
//   - a Microsoft OAuth account sends through Graph first, with the Mail.Send gate, one retry on 401 and the
//     SMTP fallback, including Exchange's 5.7.139 (MicrosoftGraphMailSender).
//
// The decisions it shares with the Swift code it replaces are pinned by Protocol/oauth-v1 (token-errors-v1
// appClass, granted-scopes-v1 appAccepted) and Protocol/graph-send-v1 (app), read here by TestVector… tests.
//
// The registry is kept in the core's store (core-account-registry design §2.2, CR-3): Deps.Registry is core_accounts,
// which the engine loads at a writer's open (Load) and writes through to on every Register, Remove and needsSignIn,
// so the in-memory map is a cache of it. No secret and no secret ref is stored: an account's refs are derived from
// its ID and auth kind, as validateStored requires them to be. The core adds, updates and deletes accounts itself
// (AddAccount, UpdateAccount, DeleteAccount: core/ffi, CR-5); the host's RegisterAccount stays until CR-6. The build's
// OAuth clients come with the core's open config (Deps.OAuthClients), so an OAuth account loaded from the store
// refreshes with its provider's client before any registration names one.
package accounts

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
)

// AuthKind is how an account signs in.
type AuthKind string

const (
	AuthPassword       AuthKind = "password"
	AuthOAuthGoogle    AuthKind = "oauthGoogle"
	AuthOAuthMicrosoft AuthKind = "oauthMicrosoft"
)

// Endpoint is one server. Security is the core-api-v1 value: ssl, startTLS or onThisMac for IMAP;
// implicitTLS, startTLS or onThisMac for SMTP.
type Endpoint struct {
	Host     string
	Port     uint16
	Security string
}

// Account is one registered device account.
type Account struct {
	ID       string
	Email    string
	Username string
	IMAP     Endpoint
	SMTP     Endpoint
	Auth     AuthKind
	// The account's secrets; a zero ref is absent. Password accounts name IMAPPassword and SMTPPassword,
	// OAuth accounts RefreshToken.
	IMAPPassword host.SecretRef
	SMTPPassword host.SecretRef
	RefreshToken host.SecretRef
	// ClientID and ClientSecret are the build's OAuth client (OAuth accounts). A password account on Gmail's
	// servers (an app password) names the build's Google client too: its calendar grant is redeemed and refreshed
	// with it (GoogleCalendar, calendar_grant.go).
	ClientID     string
	ClientSecret []byte
}

// State is an account's credential state (core-api-v1 AccountState).
type State string

const (
	StateOK          State = "ok"
	StateNeedsSignIn State = "needsSignIn"
	StateUnavailable State = "unavailable"
)

var (
	// ErrUnknownAccount: no registered account has the ID.
	ErrUnknownAccount = errors.New("no registered account has this ID")
	// ErrInvalidAccount: a registration that doesn't hold together (missing secrets, wrong ref kinds).
	ErrInvalidAccount = errors.New("the account registration is invalid")
	// ErrWrongAuth: the request doesn't fit the account's sign-in (a Graph send for a password account).
	ErrWrongAuth = errors.New("the request doesn't fit the account's sign-in")
	// ErrNoOAuthClient: an OAuth account needs a refresh, and neither the build (Deps.OAuthClients, the open
	// config's oauthClients) nor a registration named its provider's OAuth client.
	ErrNoOAuthClient = errors.New("no OAuth client is known for the account's provider")
)

// CredentialError is a credential the host couldn't give: Err is the SecretStore's error (host.ErrSecretNotFound
// for a missing secret, else the host's own failure, which keeps its code).
type CredentialError struct{ Err error }

func (e *CredentialError) Error() string {
	return "the account's credential is unavailable: " + e.Err.Error()
}
func (e *CredentialError) Unwrap() error { return e.Err }

// NeedsSignInMessage is the ProviderFailure message of a request refused without any I/O because its account
// needs a new sign-in.
const NeedsSignInMessage = "needs_sign_in"

// Deps is what the engine talks to.
type Deps struct {
	// Secrets is the host's credential vault. When it is also a host.RevisionedSecretStore, a rotated refresh
	// token is written by compare-and-swap.
	Secrets host.SecretStore
	// HTTP reaches the OAuth token endpoints and Graph.
	HTTP *http.Client
	// DialContext dials SMTP and IMAP servers; nil is a net.Dialer.
	DialContext func(ctx context.Context, network, address string) (net.Conn, error)
	// OnState receives each change of an account's state. It must not block.
	OnState func(accountID string, state State, detail string)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// AllowAnyOAuthServer lets an OAuth account name servers other than its provider's (test builds, whose
	// fixtures run on 127.0.0.1). Otherwise a bearer token only ever goes to its provider's servers.
	AllowAnyOAuthServer bool
	// Registry is where the accounts are kept (the core store's core_accounts); nil keeps them in memory only (a
	// reader core, tests).
	Registry Registry
	// Log receives what the engine couldn't do in the background (a needsSignIn it couldn't persist). nil drops it.
	Log func(message string)
	// OAuthClients are the build's OAuth clients by provider (AuthOAuthGoogle, AuthOAuthMicrosoft): the open
	// config's oauthClients. A registration that carries its own client overrides its provider's.
	OAuthClients map[AuthKind]OAuthClient
}

// Registry is the store the engine keeps its accounts in. Every call is a local write or read, bounded.
type Registry interface {
	// LoadAccounts returns every stored account.
	LoadAccounts(ctx context.Context) ([]Record, error)
	// PutAccount stores an account. Fields the record leaves zero that a registration doesn't carry (Scope,
	// DisplayName, SentMailbox, Origin) keep their stored values.
	PutAccount(ctx context.Context, record Record) error
	// SetNeedsSignIn records the account's sign-in state; an account without a row is not an error.
	SetNeedsSignIn(ctx context.Context, accountID string, needsSignIn bool) error
	// RemoveAccount deletes the account's row; one already gone is not an error.
	RemoveAccount(ctx context.Context, accountID string) error
}

// Record is an account as the registry keeps it: no secret and no ref (both derived from ID and Auth).
type Record struct {
	ID string
	// Scope is personal or the team tenant ID the account's acc2_ ID was hashed under; empty is personal.
	Scope       string
	Email       string
	DisplayName string
	Username    string
	Auth        AuthKind
	NeedsSignIn bool
	IMAP        Endpoint
	SMTP        Endpoint
	SentMailbox *string
	// Origin is device or node; empty is device.
	Origin string
}

// OAuthClient is the build's OAuth client for one provider.
type OAuthClient struct {
	ID     string
	Secret []byte
}

// Engine holds the registry and the access tokens.
type Engine struct {
	deps Deps

	// changes serializes Load, Register, Remove and Persist, so the registry and the cache take the same order.
	changes sync.Mutex

	mu       sync.Mutex
	accounts map[string]*entry
	// clients are the OAuth clients by provider, from the latest registration that carried one (guarded by mu).
	clients map[AuthKind]OAuthClient
	// calendarLocks serialize each account's calendar grant (calendar_grant.go), across registrations.
	calendarLocks map[string]*sync.Mutex
}

// entry is one registration. A RegisterAccount replaces the entry, so a refresh that started under an older
// one never caches its token in, or marks, the new one; it may still persist a rotation, by compare-and-swap.
type entry struct {
	account Account

	// refresh serializes this registration's refreshes: a second caller waits and finds the first one's token.
	refresh sync.Mutex
	// pendingRotation, guarded by refresh, is a rotated refresh token the vault didn't take: the provider has
	// already retired the stored one, so it is the account's live token until a persist succeeds (ENG-6).
	pendingRotation *pendingRotation

	mu          sync.Mutex // guards the fields below
	tokens      map[resource]cachedToken
	needsSignIn bool
	state       State

	// calendar is the account's Google Calendar grant (calendar_grant.go): its own refresh token, refresher and
	// access token, apart from the mail's.
	calendar calendarGrant
}

// pendingRotation is a rotated refresh token still to be written, by compare-and-swap on the vault record
// it replaces (revision, when the vault keeps revisions).
type pendingRotation struct {
	value     []byte
	revision  uint64
	revisions bool
}

// resource is what an access token is for: the account's mailbox (Google's mail scope, Microsoft's
// Exchange) or Microsoft Graph.
type resource uint8

const (
	resourceMail resource = iota
	resourceGraph
)

type cachedToken struct {
	value     string
	expiresAt time.Time
	mailSend  MailSend
	// calendar: the calendar grant's answer named both calendar scopes (TokenCheck.Calendar, calendar_grant.go).
	calendar bool
}

// New returns an engine with no accounts.
func New(deps Deps) *Engine {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	clients := map[AuthKind]OAuthClient{}
	for kind, client := range deps.OAuthClients {
		if client.ID != "" {
			clients[kind] = OAuthClient{ID: client.ID, Secret: append([]byte(nil), client.Secret...)}
		}
	}
	return &Engine{deps: deps, accounts: map[string]*entry{}, clients: clients}
}

// Load replaces the cache with the registry's accounts (a writer's open): each comes back in its stored sign-in
// state, with refs derived from its ID and auth kind. A stored row that doesn't hold together (an unknown auth kind,
// an OAuth account off its provider's servers in a release build) is left out and named in the error; the others
// load. Without a Registry it does nothing.
func (e *Engine) Load(ctx context.Context) (int, error) {
	e.changes.Lock()
	defer e.changes.Unlock()
	if e.deps.Registry == nil {
		return 0, nil
	}
	records, err := e.deps.Registry.LoadAccounts(ctx)
	if err != nil {
		return 0, fmt.Errorf("account registry: load: %w", err)
	}
	loaded := map[string]*entry{}
	var problems []error
	for _, record := range records {
		if record.Origin == originNode && record.IMAP.Host == "" {
			// An account that came through the Sync Node and was never signed in here: no server to serve it on.
			continue
		}
		account, err := accountOf(record)
		if err == nil {
			err = validateStored(account)
		}
		if err == nil && !e.deps.AllowAnyOAuthServer && !oauthServersMatch(account) {
			err = ErrInvalidAccount
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("account %s: %w", record.ID, err))
			continue
		}
		fresh := &entry{account: account, tokens: map[resource]cachedToken{}, state: StateOK}
		if record.NeedsSignIn {
			fresh.needsSignIn, fresh.state = true, StateNeedsSignIn
		}
		loaded[account.ID] = fresh
	}
	e.mu.Lock()
	e.accounts = loaded
	e.mu.Unlock()
	return len(loaded), errors.Join(problems...)
}

// Persist writes every cached account to the registry (after the store's file was swapped under the engine:
// Reset Mail Storage, a held carry-over), so the store says what the engine serves.
func (e *Engine) Persist(ctx context.Context) error {
	e.changes.Lock()
	defer e.changes.Unlock()
	if e.deps.Registry == nil {
		return nil
	}
	e.mu.Lock()
	entries := make([]*entry, 0, len(e.accounts))
	for _, entry := range e.accounts {
		entries = append(entries, entry)
	}
	e.mu.Unlock()
	slices.SortFunc(entries, func(a, b *entry) int { return strings.Compare(a.account.ID, b.account.ID) })
	var problems []error
	for _, entry := range entries {
		record := recordOf(entry.account)
		record.NeedsSignIn = entry.signInNeeded()
		if err := e.deps.Registry.PutAccount(ctx, record); err != nil {
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

// originNode is Record.Origin of an account that came through the Sync Node.
const originNode = "node"

// AccountOf is a stored account as a registration: the refs derived from its ID and auth kind (the OAuth client
// is its provider's, Deps.OAuthClients).
func AccountOf(record Record) (Account, error) { return accountOf(record) }

// accountOf is a stored account with the refs derived from its ID and auth kind.
func accountOf(record Record) (Account, error) {
	account := Account{ID: record.ID, Email: record.Email, Username: record.Username, Auth: record.Auth, IMAP: record.IMAP, SMTP: record.SMTP}
	derive := func(kind host.SecretKind, into *host.SecretRef) error {
		ref, err := host.NewDeviceSecretRef(record.ID, kind)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidAccount, err)
		}
		*into = ref
		return nil
	}
	switch record.Auth {
	case AuthPassword:
		if err := derive(host.SecretKindIMAPPassword, &account.IMAPPassword); err != nil {
			return Account{}, err
		}
		if err := derive(host.SecretKindSMTPPassword, &account.SMTPPassword); err != nil {
			return Account{}, err
		}
	case AuthOAuthGoogle:
		if err := derive(host.SecretKindGoogleRefreshToken, &account.RefreshToken); err != nil {
			return Account{}, err
		}
	case AuthOAuthMicrosoft:
		if err := derive(host.SecretKindMicrosoftRefreshToken, &account.RefreshToken); err != nil {
			return Account{}, err
		}
	default:
		return Account{}, ErrInvalidAccount
	}
	return account, nil
}

// recordOf is what the registry keeps of a registration.
func recordOf(account Account) Record {
	return Record{ID: account.ID, Email: account.Email, Username: account.Username, Auth: account.Auth, IMAP: account.IMAP, SMTP: account.SMTP}
}

// oauthClient is the client an OAuth account refreshes with: its registration's, else its provider's latest.
func (e *Engine) oauthClient(account Account) (OAuthClient, error) {
	if account.ClientID != "" {
		return OAuthClient{ID: account.ClientID, Secret: account.ClientSecret}, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	client, ok := e.clients[account.Auth]
	if !ok || client.ID == "" {
		return OAuthClient{}, ErrNoOAuthClient
	}
	return client, nil
}

func (e *Engine) log(message string) {
	if e.deps.Log != nil {
		e.deps.Log(message)
	}
}

// Register adds or replaces an account, in the registry first. Replacing forgets its access tokens and clears
// needsSignIn (stored as ok); an account that wasn't ok before reports ok. An OAuth registration's client becomes its
// provider's client for accounts loaded from the store.
func (e *Engine) Register(account Account) error {
	if err := e.CheckRegistration(account); err != nil {
		return err
	}
	if account.ClientSecret != nil {
		account.ClientSecret = append([]byte(nil), account.ClientSecret...)
	}
	e.changes.Lock()
	defer e.changes.Unlock()
	// The store first: a registration it didn't take isn't served, so the host's retry finds the same state.
	if e.deps.Registry != nil {
		if err := e.deps.Registry.PutAccount(context.Background(), recordOf(account)); err != nil {
			return fmt.Errorf("account registry: %w", err)
		}
	}
	fresh := &entry{account: account, tokens: map[resource]cachedToken{}, state: StateOK}
	e.mu.Lock()
	previous := e.accounts[account.ID]
	e.accounts[account.ID] = fresh
	if account.ClientID != "" {
		// A Gmail app-password account names the build's Google client (its calendar grant's).
		kind := account.Auth
		if kind == AuthPassword {
			kind = AuthOAuthGoogle
		}
		e.clients[kind] = OAuthClient{ID: account.ClientID, Secret: account.ClientSecret}
	}
	e.mu.Unlock()
	if previous != nil {
		previous.mu.Lock()
		was := previous.state
		previous.tokens = map[resource]cachedToken{}
		previous.mu.Unlock()
		if was != StateOK {
			e.notify(account.ID, StateOK, "registered again")
		}
	}
	return nil
}

// Remove forgets an account and its tokens, in the registry first, returning it (false when unknown). A row the
// registry couldn't delete keeps the account registered, so it isn't loaded again at the next open as if the
// removal never happened; the host retries.
func (e *Engine) Remove(ctx context.Context, accountID string) (Account, bool, error) {
	e.changes.Lock()
	defer e.changes.Unlock()
	if e.deps.Registry != nil {
		if err := e.deps.Registry.RemoveAccount(ctx, accountID); err != nil {
			return Account{}, false, fmt.Errorf("account registry: %w", err)
		}
	}
	e.mu.Lock()
	previous := e.accounts[accountID]
	delete(e.accounts, accountID)
	e.mu.Unlock()
	if previous == nil {
		return Account{}, false, nil
	}
	previous.mu.Lock()
	previous.tokens = map[resource]cachedToken{}
	previous.mu.Unlock()
	return previous.account, true, nil
}

// Account returns a registered account.
func (e *Engine) Account(accountID string) (Account, bool) {
	entry := e.lookup(accountID)
	if entry == nil {
		return Account{}, false
	}
	return e.withCalendarClient(entry.account), true
}

// withCalendarClient is the account with the client its Google Calendar grant uses: its registration's, else
// Google's latest (the build's, Deps.OAuthClients). An account loaded from the registry carries no client, so
// without it a Google or Gmail app-password account would lose its calendar grant at every open.
func (e *Engine) withCalendarClient(account Account) Account {
	if account.ClientID != "" || (account.Auth != AuthOAuthGoogle && account.Auth != AuthPassword) {
		return account
	}
	e.mu.Lock()
	client, ok := e.clients[AuthOAuthGoogle]
	e.mu.Unlock()
	if !ok || client.ID == "" {
		return account
	}
	account.ClientID, account.ClientSecret = client.ID, client.Secret
	if !account.GoogleCalendar() {
		account.ClientID, account.ClientSecret = "", nil
	}
	return account
}

// State returns a registered account's state.
func (e *Engine) State(accountID string) (State, bool) {
	entry := e.lookup(accountID)
	if entry == nil {
		return "", false
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return entry.state, true
}

// DeleteAccountSecrets deletes every device secret accountID's mail can hold: the IMAP and SMTP passwords and
// both refresh tokens, and its Google Calendar grant (calendar_grant.go). The refs are derived from the ID (a
// registration's refs must be exactly these, see validateStored), so it needs no registry entry: a retry after a
// failed delete, or a removal after the entry is gone,
// still deletes (ENG-2). A secret already gone is not an error.
func (e *Engine) DeleteAccountSecrets(ctx context.Context, accountID string) error {
	var problems []error
	for _, kind := range []host.SecretKind{host.SecretKindIMAPPassword, host.SecretKindSMTPPassword,
		host.SecretKindGoogleRefreshToken, host.SecretKindMicrosoftRefreshToken, host.SecretKindGoogleCalendarRefreshToken} {
		ref, err := host.NewDeviceSecretRef(accountID, kind)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidAccount, err)
		}
		if err := e.deps.Secrets.Delete(ctx, ref); err != nil && !errors.Is(err, host.ErrSecretNotFound) {
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

func (e *Engine) lookup(accountID string) *entry {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.accounts[accountID]
}

// current reports whether entry is still the account's registration.
func (e *Engine) current(entry *entry) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.accounts[entry.account.ID] == entry
}

// setState records a state and reports it when it changed. needsSignIn sticks until Register.
func (e *Engine) setState(ctx context.Context, entry *entry, state State, detail string) {
	if !e.current(entry) {
		return
	}
	entry.mu.Lock()
	if entry.needsSignIn && state != StateNeedsSignIn {
		entry.mu.Unlock()
		return
	}
	if state == StateNeedsSignIn {
		entry.needsSignIn = true
		entry.tokens = map[resource]cachedToken{}
	}
	changed := entry.state != state
	entry.state = state
	entry.mu.Unlock()
	if changed && state == StateNeedsSignIn && e.deps.Registry != nil {
		// Persisted, so a later open serves it as needsSignIn too (unavailable is a moment's, never stored). A write
		// that fails leaves the account ok in the store until the provider refuses it again.
		if err := e.deps.Registry.SetNeedsSignIn(context.WithoutCancel(ctx), entry.account.ID, true); err != nil {
			e.log("account registry: needsSignIn of " + entry.account.ID + " not stored: " + err.Error())
		}
	}
	if changed {
		e.notify(entry.account.ID, state, detail)
	}
}

func (e *Engine) notify(accountID string, state State, detail string) {
	if e.deps.OnState != nil {
		e.deps.OnState(accountID, state, detail)
	}
}

func (entry *entry) signInNeeded() bool {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return entry.needsSignIn
}

// validateStored checks an account's fields and refs; its OAuth client is checked apart (Register: its own or the
// build's, oauthClient).
func validateStored(account Account) error {
	if account.ID == "" || account.Email == "" || account.Username == "" || account.IMAP.Host == "" || account.IMAP.Port == 0 ||
		account.SMTP.Host == "" || account.SMTP.Port == 0 {
		return ErrInvalidAccount
	}
	ref := func(r host.SecretRef, kind host.SecretKind) bool {
		return r.IsDevice() && r.Kind() == kind && r.DeviceAccount() == account.ID
	}
	switch account.Auth {
	case AuthPassword:
		if !ref(account.IMAPPassword, host.SecretKindIMAPPassword) || !ref(account.SMTPPassword, host.SecretKindSMTPPassword) || account.RefreshToken.IsDevice() {
			return ErrInvalidAccount
		}
	case AuthOAuthGoogle, AuthOAuthMicrosoft:
		kind := host.SecretKindGoogleRefreshToken
		if account.Auth == AuthOAuthMicrosoft {
			kind = host.SecretKindMicrosoftRefreshToken
		}
		if !ref(account.RefreshToken, kind) || account.IMAPPassword.IsDevice() || account.SMTPPassword.IsDevice() {
			return ErrInvalidAccount
		}
	default:
		return ErrInvalidAccount
	}
	return nil
}

// needsSignInFailure is the failure of a request refused without I/O because the account needs a new sign-in.
func needsSignInFailure() *failure.ProviderFailure {
	return &failure.ProviderFailure{Kind: failure.AuthFailed, Message: NeedsSignInMessage}
}

// readSecret reads one secret, reporting the account unavailable when it can't and ok when it can.
func (e *Engine) readSecret(ctx context.Context, entry *entry, ref host.SecretRef) ([]byte, uint64, bool, error) {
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
		if ctx.Err() == nil {
			e.setState(ctx, entry, StateUnavailable, "the credential vault couldn't give "+string(ref.Kind()))
		}
		return nil, 0, false, &CredentialError{Err: err}
	}
	e.setState(ctx, entry, StateOK, "")
	return value, revision, revisions, nil
}

// oauthServersMatch: an OAuth account's bearer tokens go to its provider's servers only, under its own
// address (MailCredentialResolver.validateOAuthEndpoint).
func oauthServersMatch(account Account) bool {
	is := func(a, b string) bool { return strings.EqualFold(a, b) }
	if account.Auth != AuthPassword && !is(account.Username, account.Email) {
		return false
	}
	switch account.Auth {
	case AuthOAuthGoogle:
		return is(account.IMAP.Host, "imap.gmail.com") && account.IMAP.Port == 993 &&
			is(account.SMTP.Host, "smtp.gmail.com") && (account.SMTP.Port == 465 || account.SMTP.Port == 587)
	case AuthOAuthMicrosoft:
		return is(account.IMAP.Host, "outlook.office365.com") && account.IMAP.Port == 993 &&
			is(account.SMTP.Host, "smtp.office365.com") && account.SMTP.Port == 587
	}
	return true
}

// IDs are the registered accounts' IDs, sorted.
func (e *Engine) IDs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	ids := make([]string, 0, len(e.accounts))
	for id := range e.accounts {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// CheckRegistration is Register's checks without registering (AddAccount checks the account before it verifies the
// servers and puts the secrets): its fields and refs, an OAuth client (its own or the build's), and an OAuth
// account's servers being its provider's unless Deps.AllowAnyOAuthServer.
func (e *Engine) CheckRegistration(account Account) error {
	if err := validateStored(account); err != nil {
		return err
	}
	if account.Auth != AuthPassword && account.ClientID == "" {
		if _, err := e.oauthClient(account); err != nil {
			return ErrInvalidAccount
		}
	}
	if !e.deps.AllowAnyOAuthServer && !oauthServersMatch(account) {
		return ErrInvalidAccount
	}
	return nil
}
