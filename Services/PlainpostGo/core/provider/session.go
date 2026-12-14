package provider

import (
	"context"
	"errors"
	"net/http"
	mailaddress "net/mail"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type Endpoint struct {
	Host     string
	Port     uint16
	Security TransportSecurity
}
type MailboxOverrides struct {
	SentID  string
	TrashID string
}
type GenericProfile struct {
	IMAP           Endpoint
	SMTP           Endpoint
	Authentication AuthenticationKind
	SentPolicy     SentPolicy
	Overrides      MailboxOverrides
	// ProviderIdentity is the explicit, non-secret composing address. It is
	// deliberately independent of IMAP/SMTP authentication usernames, which
	// may be opaque login identifiers. Empty preserves legacy read-only rows.
	ProviderIdentity string `json:"ProviderIdentity,omitempty"`
	// SyncMailboxIDs is an optional explicit provider-view scope. Empty keeps
	// the historical behavior of synchronizing every active mailbox; a
	// non-empty list lets an owner keep mutation-only destinations active
	// without creating workers that are not part of its sync surface.
	SyncMailboxIDs []string
	// OAuth names who issued the account's bearer token: empty for a password
	// account, GenericOAuthMicrosoft for Outlook.com and Microsoft 365. It is
	// omitted from JSON when empty, so a password profile encodes as before.
	OAuth string `json:"oauth,omitempty"`
}

// GenericOAuthMicrosoft marks a generic IMAP account that signs in with a
// Microsoft token. Such an account stays provider kind generic: keyword labels,
// UID MOVE, role discovery and Plainpost/Snoozed all work as for any generic
// account, and no wire says Microsoft.
const GenericOAuthMicrosoft = "microsoft"

type SessionConfig struct {
	Account      identity.AccountID
	Logical      identity.LogicalMailboxID
	Provider     ProviderKind
	IMAPUsername string
	SMTPUsername string
	Generic      *GenericProfile
	// GoogleOAuthClient selects the OAuth client that owns a Gmail refresh
	// token. Empty is read as web so every pre-existing configuration keeps
	// its exact value; only imported Gmail tokens name the Desktop client.
	GoogleOAuthClient GoogleOAuthClientKind
	// CredentialGeneration is the non-secret generation of an imported
	// credential (zero for every other configuration). Replacing an imported
	// credential advances it, so runtime reconfiguration reopens the session
	// owner with the new credential instead of retaining the old one.
	CredentialGeneration uint64
	// GmailAuthentication is how a Gmail session signs in. Empty is OAuth,
	// which every configuration stored before app passwords is; it is
	// omitted from JSON so their encoding is unchanged.
	GmailAuthentication GmailAuthentication `json:"GmailAuthentication,omitempty"`
	// AllowLoopbackPlaintext lets a generic profile's endpoints use TransportOnThisMac (plaintext to a loopback
	// host and peer). Only the apps' device engine sets it; it is never stored, so no Node configuration can.
	AllowLoopbackPlaintext bool `json:"-"`
	// PartsOnSyncConnection makes FetchPart read a part on the session's IMAP connection, the one Synchronize
	// uses, and hand it back whole, instead of signing in on a new connection whose reader streams the part.
	// The device engine reads every attachment of a page right after the page (as Swift's sync downloads each
	// message whole), so one connection serves them all. Never stored.
	PartsOnSyncConnection bool `json:"-"`
}

// GmailAuthentication names how a Gmail account signs in. Either way the
// account stays provider kind gmail, so every X-GM-EXT-1 behaviour applies.
type GmailAuthentication string

const (
	// GmailOAuth signs in with XOAUTH2 and a Google refresh token
	// (provider_oauth_credential).
	GmailOAuth GmailAuthentication = ""
	// GmailAppPassword signs in with IMAP LOGIN and SMTP AUTH PLAIN and a
	// 16-letter Google app password (provider_password). It needs no Google
	// OAuth client, so a Node with Gmail OAuth off can still take Gmail.
	GmailAppPassword GmailAuthentication = "app_password"
)

// usesGoogleOAuth reports whether the session signs in with a Google OAuth
// token: a Gmail session without an app password.
func (c SessionConfig) usesGoogleOAuth() bool {
	return c.Provider == ProviderGmail && c.GmailAuthentication != GmailAppPassword
}

// usesMicrosoftOAuth reports whether the session signs in with a Microsoft
// OAuth token: a generic session with a Microsoft profile.
func (c SessionConfig) usesMicrosoftOAuth() bool {
	return c.Provider == ProviderGeneric && c.Generic != nil && c.Generic.OAuth == GenericOAuthMicrosoft
}

// UsesMicrosoftOAuth says that a stored credential of this account is a Microsoft
// token, which no call can revoke.
func (c SessionConfig) UsesMicrosoftOAuth() bool { return c.usesMicrosoftOAuth() }

// usesOAuthBearer reports whether the session signs in with XOAUTH2.
func (c SessionConfig) usesOAuthBearer() bool {
	return c.usesGoogleOAuth() || c.usesMicrosoftOAuth()
}

// GoogleOAuthClientKind names which process-local Google OAuth client refreshes
// a Gmail credential. A refresh token is bound to the client that issued it.
type GoogleOAuthClientKind string

const (
	GoogleOAuthClientWeb     GoogleOAuthClientKind = "web"     // PLAINPOST_NODE_GOOGLE_OAUTH_* (existing /v1/providers/google)
	GoogleOAuthClientDesktop GoogleOAuthClientKind = "desktop" // PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_* (imported tokens)
)

// GoogleOAuthRuntimeConfig is process-local OAuth wiring. SessionConfig stays
// durable and non-secret; this config is supplied by the validated runtime
// constructor and never sourced from an environment variable in provider.
type GoogleOAuthRuntimeConfig struct {
	ClientID           string
	ClientSecretLoader GoogleClientSecretLoader
}

func (config GoogleOAuthRuntimeConfig) validate() error {
	if config.ClientID == "" && config.ClientSecretLoader == nil {
		return nil
	}
	if !validGmailClientID(config.ClientID) {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	return nil
}

// Opener is the immutable runtime provider-session factory. Gmail sessions
// require the validated OAuth configuration of their selected client;
// generic/iCloud sessions do not.
type Opener struct {
	google    GoogleOAuthRuntimeConfig
	desktop   GoogleOAuthRuntimeConfig
	microsoft MicrosoftOAuthRuntimeConfig
	// httpClient is the host's client for the sessions' OAuth refreshes and Microsoft Graph
	// calls; nil uses the core's own (runtimeOAuthHTTPClient), which ignores environment proxies.
	httpClient *http.Client
}

// SetHTTPClient gives the sessions this opener opens the host's HTTP client for OAuth token
// refreshes and Microsoft Graph. The core never reads proxy settings from the environment; a
// host that wants them (the Sync Node passes http.DefaultClient) supplies them here.
func (opener *Opener) SetHTTPClient(client *http.Client) {
	if opener != nil {
		opener.httpClient = client
	}
}

func NewOpener(google GoogleOAuthRuntimeConfig) (*Opener, error) {
	return NewOpenerWithClients(google, GoogleOAuthRuntimeConfig{})
}

// NewOpenerWithClients keeps the web client used by /v1/providers/google and
// the Desktop client that issued imported Gmail refresh tokens. Neither
// configuration ever substitutes for the other.
func NewOpenerWithClients(web, desktop GoogleOAuthRuntimeConfig) (*Opener, error) {
	if err := web.validate(); err != nil {
		return nil, err
	}
	if err := desktop.validate(); err != nil {
		return nil, err
	}
	return &Opener{google: web, desktop: desktop}, nil
}

// clientFor returns the OAuth client that owns the session's refresh token.
// Only an explicit Desktop selection uses the Desktop client.
func (opener *Opener) clientFor(config SessionConfig) GoogleOAuthRuntimeConfig {
	if opener == nil {
		return GoogleOAuthRuntimeConfig{}
	}
	if config.GoogleOAuthClient == GoogleOAuthClientDesktop {
		return opener.desktop
	}
	return opener.google
}

var sessionOwners = struct {
	sync.Mutex
	refs map[sessionOwnerKey]struct{}
}{refs: make(map[sessionOwnerKey]struct{})}

// sessionOwnerKey includes the account scope (the Node's tenant): two tenants
// may hold the same account ID. The scope comes from the opener's context
// (host.AccountScopeFrom); none keys as the zero scope.
type sessionOwnerKey struct {
	scope   host.AccountScope
	account identity.AccountID
	logical identity.LogicalMailboxID
	kind    host.SecretKind
}

// Open validates every non-secret boundary before it derives or reads a secret.
func Open(ctx context.Context, config SessionConfig, store host.SecretStore) (ProviderSession, error) {
	opener, err := NewOpener(GoogleOAuthRuntimeConfig{})
	if err != nil {
		return nil, err
	}
	return opener.Open(ctx, config, store)
}

func (opener *Opener) Open(ctx context.Context, config SessionConfig, store host.SecretStore) (ProviderSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, NewError(TagUnavailable, RetryNever, 0, err)
	}
	if store == nil || config.Account.IsZero() || !config.Provider.valid() || !bounded(config.IMAPUsername, maxIdentifierBytes, true) || !bounded(config.SMTPUsername, maxIdentifierBytes, true) {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	if err := config.validateProfile(); err != nil {
		return nil, err
	}
	if config.usesGoogleOAuth() && (opener == nil || !validGmailClientID(opener.clientFor(config).ClientID)) {
		return nil, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	if config.usesMicrosoftOAuth() && (opener == nil || !ValidMicrosoftClientID(opener.microsoft.ClientID)) {
		return nil, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	kind := secretKind(config)
	ref, err := host.NewMailboxSecretRef(config.Account, config.Logical, kind)
	if err != nil {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	scope, _ := host.AccountScopeFrom(ctx)
	key := sessionOwnerKey{scope: scope, account: config.Account, logical: config.Logical, kind: kind}
	sessionOwners.Lock()
	if _, exists := sessionOwners.refs[key]; exists {
		sessionOwners.Unlock()
		return nil, NewError(TagConflict, RetryNever, 0, nil)
	}
	sessionOwners.refs[key] = struct{}{}
	sessionOwners.Unlock()
	secret, err := store.Get(ctx, ref)
	if err != nil {
		releaseOwner(key)
		if errors.Is(err, host.ErrSecretNotFound) {
			// Only a new credential can fix a missing one.
			return nil, NewError(TagAuthentication, RetryNever, 0, nil)
		}
		// The secret store (PostgreSQL) could not be read right now; the
		// credential itself may be fine, so the open is retried.
		return nil, NewError(TagUnavailable, RetrySafe, 0, nil)
	}
	if len(secret) == 0 {
		releaseOwner(key)
		return nil, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	var oauth *oauthCredential
	if config.usesOAuthBearer() {
		parse := parseGmailCredential
		if config.usesMicrosoftOAuth() {
			parse = parseMicrosoftCredential
		}
		credential, err := parse(secret, time.Now())
		if err == nil && config.usesMicrosoftOAuth() && credential.Mailbox != config.IMAPUsername {
			// A credential opens only the mailbox it names (credential-v2).
			err = NewError(TagAuthentication, RetryNever, 0, nil)
		}
		if err != nil {
			wipe(secret)
			releaseOwner(key)
			return nil, err
		}
		oauth = &credential
	}
	session := &session{config: config, capabilities: profileCapabilities(config), owner: key, ownerRegistered: true, secret: secret, store: store, ref: ref, oauth: oauth, googleOAuth: opener.clientFor(config), httpClient: opener.hostHTTPClient()}
	if opener != nil && config.usesMicrosoftOAuth() {
		session.microsoftOAuth = opener.microsoft
	}
	runtime, err := newLiveRuntime(session)
	if err != nil {
		wipe(secret)
		releaseOwner(key)
		return nil, err
	}
	session.runtime = runtime
	return session, nil
}

// OpenWithCredential opens a session that signs in with credential, which the caller supplies: a password, or
// an OAuth access token when config signs in with XOAUTH2 (Gmail OAuth, Microsoft OAuth). It is the device's
// session (core/engine/device): core/engine/accounts owns the device's secrets, token refresh and rotation, so
// this session never reads a SecretStore, never refreshes a token and registers no SecretRef owner. A token the
// server refuses fails with TagAuthentication; the caller refreshes it and opens a new session.
func OpenWithCredential(ctx context.Context, config SessionConfig, credential string) (ProviderSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, NewError(TagUnavailable, RetryNever, 0, err)
	}
	if config.Account.IsZero() || !config.Provider.valid() || !bounded(config.IMAPUsername, maxIdentifierBytes, true) || !bounded(config.SMTPUsername, maxIdentifierBytes, true) {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	if err := config.validateProfile(); err != nil {
		return nil, err
	}
	if credential == "" {
		return nil, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	session := &session{config: config, capabilities: profileCapabilities(config), secret: []byte(credential)}
	runtime, err := newLiveRuntime(session)
	if err != nil {
		wipe(session.secret)
		return nil, err
	}
	session.runtime = runtime
	return session, nil
}

func (c SessionConfig) validateProfile() error {
	switch c.GoogleOAuthClient {
	case "", GoogleOAuthClientWeb:
	case GoogleOAuthClientDesktop:
		if c.Provider != ProviderGmail || c.GmailAuthentication != GmailOAuth {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
	default:
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	switch c.GmailAuthentication {
	case GmailOAuth:
	case GmailAppPassword:
		if c.Provider != ProviderGmail {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
	default:
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	switch c.Provider {
	case ProviderGmail:
		if c.Generic != nil {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
	case ProviderICloud:
		if c.Generic != nil {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
	case ProviderGeneric:
		if c.Generic == nil || !validGenericProfile(*c.Generic, c.AllowLoopbackPlaintext) {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
	}
	return nil
}

// ValidateSessionConfig validates durable, non-secret session configuration
// before a repository persists it. Secret availability and process ownership
// remain checks performed by Open.
func ValidateSessionConfig(config SessionConfig) error {
	if config.Account.IsZero() || config.Logical == (identity.LogicalMailboxID{}) || !config.Provider.valid() ||
		!bounded(config.IMAPUsername, maxIdentifierBytes, true) ||
		!bounded(config.SMTPUsername, maxIdentifierBytes, true) {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	return config.validateProfile()
}
func validGmailClientID(value string) bool {
	return bounded(value, maxIdentifierBytes, true) && !strings.ContainsAny(value, " \t\r\n")
}
func validGenericProfile(p GenericProfile, loopbackPlaintext bool) bool {
	if !validGenericProfileAuthentication(p) {
		return false
	}
	return validEndpointAllowing(p.IMAP, loopbackPlaintext) && validEndpointAllowing(p.SMTP, loopbackPlaintext) && p.SentPolicy.valid() && bounded(p.Overrides.SentID, maxIdentifierBytes, false) && bounded(p.Overrides.TrashID, maxIdentifierBytes, false) && validProviderIdentityOrAbsent(p.ProviderIdentity) && validSyncMailboxIDs(p.SyncMailboxIDs)
}

// validGenericProfileAuthentication pairs a bearer token with the Microsoft
// profile and its fixed endpoints, and a password with everything else.
func validGenericProfileAuthentication(p GenericProfile) bool {
	switch p.OAuth {
	case "":
		return p.Authentication == AuthenticationPassword || p.Authentication == AuthenticationAppPassword
	case GenericOAuthMicrosoft:
		imap, smtp := microsoftEndpoints()
		return p.Authentication == AuthenticationOAuthBearer && p.IMAP == imap && p.SMTP == smtp
	default:
		return false
	}
}

func validProviderIdentityOrAbsent(value string) bool {
	if value == "" {
		return true
	}
	if !bounded(value, 320, true) || value != strings.ToLower(value) || strings.TrimSpace(value) != value || strings.ContainsAny(value, "\r\n\x00") || strings.Count(value, "@") != 1 {
		return false
	}
	parsed, err := mailaddress.ParseAddress(value)
	return err == nil && parsed.Address == value
}

// ComposingIdentity returns only an explicitly configured canonical email.
// Authentication usernames are intentionally not consulted.
func (profile GenericProfile) ComposingIdentity() (string, bool) {
	if profile.ProviderIdentity == "" || !validProviderIdentityOrAbsent(profile.ProviderIdentity) {
		return "", false
	}
	return profile.ProviderIdentity, true
}

func validSyncMailboxIDs(values []string) bool {
	if len(values) > maxCatalogRows {
		return false
	}
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if !bounded(value, maxIdentifierBytes, true) {
			return false
		}
		if _, duplicate := seen[value]; duplicate {
			return false
		}
		seen[value] = struct{}{}
	}
	return true
}

// SyncsMailbox reports whether the durable profile includes one provider view
// in its explicit synchronization scope. Empty scope means all views.
func (profile GenericProfile) SyncsMailbox(id string) bool {
	if len(profile.SyncMailboxIDs) == 0 {
		return true
	}
	for _, allowed := range profile.SyncMailboxIDs {
		if allowed == id {
			return true
		}
	}
	return false
}
func validEndpoint(e Endpoint) bool {
	return e.Port != 0 && e.Security.productionValid() && validHost(e.Host)
}

// validEndpointAllowing is validEndpoint, plus TransportOnThisMac to a loopback host when loopbackPlaintext.
func validEndpointAllowing(e Endpoint, loopbackPlaintext bool) bool {
	if e.Security == TransportOnThisMac {
		return loopbackPlaintext && e.Port != 0 && LoopbackHost(e.Host)
	}
	return validEndpoint(e)
}

// LoopbackHost reports whether host names this machine, as Swift's MailTransportSecurityPolicy.isLoopback after
// normalizedHost: "localhost", "::1" or an IPv4 literal in 127.0.0.0/8. A name that merely starts with "127." is
// a remote server.
func LoopbackHost(host string) bool {
	if host == "localhost" || host == "::1" {
		return true
	}
	octets := strings.Split(host, ".")
	if len(octets) != 4 {
		return false
	}
	for index, octet := range octets {
		if len(octet) < 1 || len(octet) > 3 || strings.Trim(octet, "0123456789") != "" {
			return false
		}
		value, _ := strconv.Atoi(octet)
		if value > 255 || index == 0 && value != 127 {
			return false
		}
	}
	return true
}
func validHost(host string) bool {
	return bounded(host, 253, true) && host == strings.ToLower(host) && !strings.ContainsAny(host, ":/@?#[]\\") && !strings.HasSuffix(host, ".")
}
func secretKind(config SessionConfig) host.SecretKind {
	return profileFor(config).SecretKind
}
func releaseOwner(key sessionOwnerKey) {
	sessionOwners.Lock()
	delete(sessionOwners.refs, key)
	sessionOwners.Unlock()
}
func wipe(value []byte) {
	for i := range value {
		value[i] = 0
	}
}

type session struct {
	httpClient     *http.Client // the opener's host client, or nil for the core's own
	config         SessionConfig
	capabilities   ProviderCapabilities
	owner          sessionOwnerKey
	secret         []byte
	store          host.SecretStore
	ref            host.SecretRef
	oauth          *oauthCredential
	googleOAuth    GoogleOAuthRuntimeConfig
	microsoftOAuth MicrosoftOAuthRuntimeConfig
	// graph is a Microsoft session's Graph token, in memory only; refreshMu
	// guards its renewal beside the Exchange refresh.
	graph           microsoftGraphToken
	refreshed       string
	closed          bool
	closeDone       chan struct{}
	closeErr        error
	mu              sync.RWMutex
	refreshMu       sync.Mutex
	commands        sync.Mutex
	inflight        sync.WaitGroup
	ownerRelease    sync.Once
	closeFinish     sync.Once
	ownerRegistered bool
	runtime         sessionRuntime
	// watchers are the session's open change watchers; Close closes them.
	watchers map[*sessionWatcher]struct{}
	// downloaded counts every byte read from the IMAP server on any of this
	// session's connections, for the account's daily download budget.
	downloaded atomic.Uint64
}

// DownloadedBytes is how many bytes this session has read from its IMAP
// server since it was opened, TLS framing included: Gmail limits what an
// account may download over IMAP per day, and a big first sync can reach it.
func (s *session) DownloadedBytes() uint64 { return s.downloaded.Load() }

// sessionRuntime is deliberately package-private: protocol implementations
// cannot leak their command, socket, or third-party types through the node
// provider seam.
type sessionRuntime interface {
	DiscoverMailboxes(context.Context) (MailboxCatalog, error)
	Synchronize(context.Context, SyncRequest) (SyncPage, error)
	FetchPart(context.Context, PartRequest) (FetchedPart, error)
	Apply(context.Context, Operation) (OperationOutcome, error)
	WaitForChange(context.Context, ChangeRequest) (ChangeSignal, error)
	Close() error
}

// sessionFetchedPart retains the session's in-flight ownership for the real
// lifetime of a lazy provider literal. It delegates release-once behavior to
// the same wrapper used by the transport literal.
type sessionFetchedPart struct {
	*releaseOnceReader
	part FetchedPart
}

func (p *sessionFetchedPart) Descriptor() PartDescriptor { return p.part.Descriptor() }
func (p *sessionFetchedPart) BytesRead() uint64          { return p.part.BytesRead() }
func (p *sessionFetchedPart) SHA256() ([32]byte, bool)   { return p.part.SHA256() }

func (s *session) Capabilities() ProviderCapabilities {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.capabilities
}
func (s *session) Close() error {
	s.mu.Lock()
	if s.closed {
		done, closeErr := s.closeDone, s.closeErr
		s.mu.Unlock()
		if done == nil {
			return closeErr
		}
		select {
		case <-done:
			return closeErr
		default:
			return NewError(TagUnavailable, RetrySafe, 0, nil)
		}
	}
	s.closed = true
	wipe(s.secret)
	s.secret = nil
	s.oauth = nil
	s.closeDone = make(chan struct{})
	runtime := s.runtime
	watchers := make([]*sessionWatcher, 0, len(s.watchers))
	for watcher := range s.watchers {
		watchers = append(watchers, watcher)
	}
	s.mu.Unlock()
	// A watcher's wait is in flight: closing its connection ends it, so the
	// drain below does not wait out its IDLE.
	for _, watcher := range watchers {
		watcher.Close()
	}

	// Close transports first, then wait for every command and refresh that was
	// admitted before closed became true. A later Open must not acquire this
	// SecretRef owner while such work can still touch its credential generation.
	runtimeDone := make(chan error, 1)
	if runtime == nil {
		runtimeDone <- nil
	} else {
		go func() { runtimeDone <- runtime.Close() }()
	}
	drained := make(chan struct{})
	go func() {
		s.inflight.Wait()
		close(drained)
	}()

	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	var runtimeErr error
	runtimeStopped, callsDrained := false, false
	for !runtimeStopped || !callsDrained {
		select {
		case err := <-runtimeDone:
			runtimeErr = err
			runtimeStopped = true
		case <-drained:
			callsDrained = true
		case <-timer.C:
			closeErr := NewError(TagUnavailable, RetrySafe, 0, nil)
			go func() {
				if !runtimeStopped {
					<-runtimeDone
				}
				if !callsDrained {
					<-drained
				}
				s.finishClose(nil)
			}()
			return closeErr
		}
	}
	if runtimeErr != nil {
		return s.finishClose(NewError(TagUnavailable, RetrySafe, 0, nil))
	}
	return s.finishClose(nil)
}

func (s *session) finishClose(err error) error {
	s.closeFinish.Do(func() {
		s.mu.Lock()
		s.closeErr = err
		done := s.closeDone
		s.mu.Unlock()
		if s.ownerRegistered {
			s.ownerRelease.Do(func() { releaseOwner(s.owner) })
		}
		if done != nil {
			close(done)
		}
	})
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.closeErr
}

// refreshOAuth serializes an OAuth token generation in the single session that
// owns its SecretRef. A rejection gets no second refresh attempt for that same
// access token, preventing refresh loops and rotation races.
func (s *session) refreshOAuth(ctx context.Context, client *http.Client, now func() time.Time) (oauthCredential, error) {
	return s.refreshOAuthFrom(ctx, "", client, now)
}

// refreshOAuthFrom is refreshOAuth for a caller holding the access token seen:
// when another connection of this session already replaced it, the caller gets
// that result, so they share one token request. A provider that rotates refresh
// tokens would otherwise be asked twice in a row.
func (s *session) refreshOAuthFrom(ctx context.Context, seen string, client *http.Client, now func() time.Time) (oauthCredential, error) {
	if !s.beginInFlight() {
		return oauthCredential{}, NewError(TagClosed, RetryNever, 0, nil)
	}
	defer s.inflight.Done()
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return oauthCredential{}, NewError(TagClosed, RetryNever, 0, nil)
	}
	if s.oauth == nil {
		s.mu.RUnlock()
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	current := *s.oauth
	if seen != "" && seen != current.AccessToken {
		s.mu.RUnlock()
		return current, nil
	}
	if s.refreshed == current.AccessToken {
		s.mu.RUnlock()
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	store, ref := s.store, s.ref
	s.mu.RUnlock()
	s.mu.Lock()
	previous := s.refreshed
	s.refreshed = current.AccessToken
	s.mu.Unlock()
	marshal := marshalGmailCredential
	var updated oauthCredential
	var err error
	if s.config.usesMicrosoftOAuth() {
		marshal = marshalMicrosoftCredential
		updated, err = refreshMicrosoftCredential(ctx, ref, store, current, s.microsoftOAuth, client, now)
	} else {
		updated, err = refreshGmailCredential(ctx, ref, store, current, s.googleOAuth, client, now)
	}
	if err != nil {
		if errors.Is(err, ErrUnavailable) {
			// A transient failure is no rejection of this access generation;
			// a later authentication failure may refresh it again.
			s.mu.Lock()
			s.refreshed = previous
			s.mu.Unlock()
		}
		return oauthCredential{}, err
	}
	document, err := marshal(updated)
	if err != nil {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		wipe(document)
		return oauthCredential{}, NewError(TagClosed, RetryNever, 0, nil)
	}
	wipe(s.secret)
	s.secret = document
	s.oauth = &updated
	s.mu.Unlock()
	return updated, nil
}

// microsoftGraphAccess is a Microsoft session's Graph token: the one it holds
// while it is good and is not stale (the token a caller saw refused), else a
// new one from the stored refresh token. It runs under refreshMu, as the
// Exchange refresh does, so the two never rotate the refresh token side by
// side, and a rotation is persisted before the session adopts it.
func (s *session) microsoftGraphAccess(ctx context.Context, stale string, client *http.Client, now func() time.Time) (microsoftGraphToken, error) {
	if !s.beginInFlight() {
		return microsoftGraphToken{}, NewError(TagClosed, RetryNever, 0, nil)
	}
	defer s.inflight.Done()
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return microsoftGraphToken{}, NewError(TagClosed, RetryNever, 0, nil)
	}
	if s.oauth == nil || !s.config.usesMicrosoftOAuth() {
		s.mu.RUnlock()
		return microsoftGraphToken{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	if cached := s.graph; cached.usable(now()) && cached.accessToken != stale {
		s.mu.RUnlock()
		return cached, nil
	}
	current, store, ref, config := *s.oauth, s.store, s.ref, s.microsoftOAuth
	s.mu.RUnlock()
	graph, rotated, err := refreshMicrosoftGraph(ctx, ref, store, current, config, client, now)
	if rotated.RefreshToken != current.RefreshToken {
		// Stored already: adopt it whatever became of the Graph token.
		document, marshalErr := marshalMicrosoftCredential(rotated)
		if marshalErr != nil {
			return microsoftGraphToken{}, NewError(TagAuthentication, RetryNever, 0, nil)
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			wipe(document)
			return microsoftGraphToken{}, NewError(TagClosed, RetryNever, 0, nil)
		}
		wipe(s.secret)
		s.secret = document
		s.oauth = &rotated
		s.mu.Unlock()
	}
	s.mu.Lock()
	s.graph = graph // the zero token on an error: the next call asks again
	s.mu.Unlock()
	if err != nil {
		return microsoftGraphToken{}, err
	}
	return graph, nil
}
func (s *session) DiscoverMailboxes(ctx context.Context) (MailboxCatalog, error) {
	return withSessionRuntime(s, ctx, func(runtime sessionRuntime) (MailboxCatalog, error) {
		return runtime.DiscoverMailboxes(ctx)
	})
}

// CreateMailbox finds or creates a mailbox on the provider (see MailboxCreator). A runtime
// without IMAP folder creation answers TagUnsupported.
func (s *session) CreateMailbox(ctx context.Context, segments []string) (string, error) {
	return withSessionRuntime(s, ctx, func(runtime sessionRuntime) (string, error) {
		creator, ok := runtime.(interface {
			CreateMailbox(context.Context, []string) (string, error)
		})
		if !ok {
			return "", NewError(TagUnsupported, RetryNever, 0, nil)
		}
		return creator.CreateMailbox(ctx, segments)
	})
}

var _ MailboxCreator = (*session)(nil)

func (s *session) Synchronize(ctx context.Context, request SyncRequest) (SyncPage, error) {
	if err := s.validateSyncRequest(request); err != nil {
		return SyncPage{}, err
	}
	return withSessionRuntime(s, ctx, func(runtime sessionRuntime) (SyncPage, error) {
		return runtime.Synchronize(ctx, request)
	})
}
func (s *session) FetchPart(ctx context.Context, request PartRequest) (FetchedPart, error) {
	if err := s.validatePartRequest(request); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, NewError(TagUnavailable, RetryNever, 0, err)
	}
	// A returned part continues to own provider I/O after FetchPart returns.
	// Keep the session's drain counter live until that reader reaches EOF, an
	// error, or Close.  The generic call helper cannot express that transfer of
	// ownership because it deliberately releases ordinary calls on return.
	s.commands.Lock()
	defer s.commands.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, NewError(TagClosed, RetryNever, 0, nil)
	}
	runtime := s.runtime
	if runtime == nil {
		s.mu.Unlock()
		return nil, NewError(TagUnsupported, RetryNever, 0, nil)
	}
	s.inflight.Add(1)
	s.mu.Unlock()
	part, err := runtime.FetchPart(ctx, request)
	if err != nil {
		s.inflight.Done()
		return nil, err
	}
	return &sessionFetchedPart{releaseOnceReader: newReleaseOnceReader(part, s.inflight.Done), part: part}, nil
}
func (s *session) Apply(ctx context.Context, operation Operation) (OperationOutcome, error) {
	if err := s.validateOperation(operation); err != nil {
		return OperationOutcome{}, err
	}
	return withSessionRuntime(s, ctx, func(runtime sessionRuntime) (OperationOutcome, error) {
		outcome, err := runtime.Apply(ctx, operation)
		if err != nil {
			return OperationOutcome{}, err
		}
		if err := outcome.ValidateForOperation(operation.Kind); err != nil {
			return OperationOutcome{}, err
		}
		return outcome, nil
	})
}
func (s *session) WaitForChange(ctx context.Context, request ChangeRequest) (ChangeSignal, error) {
	if err := s.validateChangeRequest(request); err != nil {
		return ChangeSignal{}, err
	}
	return withSessionRuntime(s, ctx, func(runtime sessionRuntime) (ChangeSignal, error) {
		return runtime.WaitForChange(ctx, request)
	})
}

func withSessionRuntime[T any](s *session, ctx context.Context, call func(sessionRuntime) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, NewError(TagUnavailable, RetryNever, 0, err)
	}
	s.commands.Lock()
	defer s.commands.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return zero, NewError(TagClosed, RetryNever, 0, nil)
	}
	runtime := s.runtime
	if runtime == nil {
		s.mu.Unlock()
		return zero, NewError(TagUnsupported, RetryNever, 0, nil)
	}
	s.inflight.Add(1)
	s.mu.Unlock()
	defer s.inflight.Done()
	return call(runtime)
}

// beginInFlight serializes admission with Close. WaitGroup.Add must happen
// while Close still holds no right to begin its drain, otherwise a caller could
// be admitted after Wait had observed zero.
// opensSharedMailbox reports a Microsoft credential that opens a mailbox
// other than its subject's (shared_mailbox.v1).
func (s *session) opensSharedMailbox() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.oauth != nil && s.oauth.opensSharedMailbox()
}

func (s *session) beginInFlight() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.inflight.Add(1)
	return true
}

func newSessionForRuntime(config SessionConfig, runtime sessionRuntime) *session {
	return &session{config: config, capabilities: profileCapabilities(config), runtime: runtime}
}

func (s *session) validateMailbox(mailbox MailboxRef) error {
	if mailbox.Logical != s.config.Logical || mailbox.Validate() != nil {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	return nil
}

func (s *session) validateSyncRequest(request SyncRequest) error {
	if err := s.validateMailbox(request.Mailbox); err != nil || request.PageSize == 0 || request.PageSize > maxPageChanges {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	if request.OlderSearch != nil && (request.Mode != SyncOlder || !request.OlderSearch.valid()) {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	if request.Since != nil && ((request.Mode != SyncBaseline && request.Mode != SyncOlder) ||
		(request.Mode == SyncBaseline && (request.Cursor != "" || request.Newest != 0)) ||
		(request.Mode == SyncOlder && request.OlderSearch != nil)) {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	switch request.Mode {
	case SyncBaseline:
		// A first sync's later pages carry the cursor its last page returned.
		if request.Membership != nil || request.CompareMembership {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
		if request.Cursor != "" {
			if _, _, err := ParseCursor(request.Cursor, s.config.Provider, request.Mailbox); err != nil {
				return err
			}
		}
	case SyncIncremental:
		if request.Membership != nil || request.CompareMembership {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
		if _, _, err := ParseCursor(request.Cursor, s.config.Provider, request.Mailbox); err != nil {
			return err
		}
	case SyncReconcile:
		if _, _, err := ParseCursor(request.Cursor, s.config.Provider, request.Mailbox); err != nil {
			return err
		}
		if request.Membership == nil {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
	case SyncOlder:
		if request.Membership == nil || request.CompareMembership || request.Floor == 0 || request.Newest != 0 {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
		if _, _, err := ParseCursor(request.Cursor, s.config.Provider, request.Mailbox); err != nil {
			return err
		}
	default:
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	return nil
}

func validKnownRawIDs(values []string) bool {
	if len(values) > MaxKnownRawIDs {
		return false
	}
	previous := uint64(0)
	for _, value := range values {
		if !validRawID(value) {
			return false
		}
		parsed, err := strconv.ParseUint(value, 10, 32)
		if err != nil || parsed <= previous {
			return false
		}
		previous = parsed
	}
	return true
}

func (s *session) validatePartRequest(request PartRequest) error {
	if err := s.validateMailbox(request.Ref.Mailbox); err != nil || !validRawID(request.Ref.RawID) || !validPartPath(request.Path) {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	return nil
}

func (s *session) validateChangeRequest(request ChangeRequest) error {
	if err := s.validateMailbox(request.Mailbox); err != nil || request.MaximumWait <= 0 || request.MaximumWait > maxWait {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	if _, _, err := ParseCursor(request.Cursor, s.config.Provider, request.Mailbox); err != nil {
		return err
	}
	return nil
}

func (s *session) validateOperation(operation Operation) error {
	if err := operation.Validate(); err != nil {
		return err
	}
	var refs []MailboxRef
	switch operation.Kind {
	case OperationSetFlags:
		refs = append(refs, operation.SetFlags.Ref.Mailbox)
	case OperationSetLabels:
		refs = append(refs, operation.SetLabels.Ref.Mailbox)
	case OperationMove:
		refs = append(refs, operation.Move.Ref.Mailbox, operation.Move.Destination)
	case OperationDelete:
		refs = append(refs, operation.Delete.Ref.Mailbox)
	case OperationAppend:
		refs = append(refs, operation.Append.Destination)
	}
	for _, ref := range refs {
		if err := s.validateMailbox(ref); err != nil {
			return err
		}
	}
	return nil
}

func validRawID(value string) bool {
	if !bounded(value, maxIdentifierBytes, true) {
		return false
	}
	for i, char := range value {
		if char < '0' || char > '9' || (i == 0 && char == '0') {
			return false
		}
	}
	parsed, err := strconv.ParseUint(value, 10, 32)
	return err == nil && parsed > 0
}

func validPartPath(value string) bool {
	if !bounded(value, maxIdentifierBytes, true) {
		return false
	}
	for _, part := range strings.Split(value, ".") {
		if part == "" || (len(part) > 1 && part[0] == '0') {
			return false
		}
		for _, char := range part {
			if char < '0' || char > '9' {
				return false
			}
		}
	}
	return true
}
func (s *session) unimplemented() error {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return NewError(TagClosed, RetryNever, 0, nil)
	}
	return NewError(TagUnsupported, RetryNever, 0, nil)
}

// ProfileCapabilities are a configuration's capabilities before any
// authenticated CAPABILITY: the conservative profile facts a session starts
// with.
func ProfileCapabilities(config SessionConfig) ProviderCapabilities {
	return profileCapabilities(config)
}

func profileCapabilities(config SessionConfig) ProviderCapabilities {
	profile := profileFor(config)
	switch config.Provider {
	case ProviderGmail:
		// Authentication and fixed transports are profile facts; every mutable
		// IMAP behavior is published only after authenticated CAPABILITY.
		return ProviderCapabilities{Provider: ProviderGmail, Authentication: profile.Authentication, IMAPTransport: profile.IMAP.Security, SMTPTransport: profile.SMTP.Security, ChangeMode: ChangePoll, MoveMode: MoveUnsupported, DeleteMode: DeleteUnsupported, LabelMode: LabelFolderMembership, AppendMode: AppendUnsupported, SentPolicy: profile.SentPolicy}
	case ProviderICloud:
		return ProviderCapabilities{Provider: ProviderICloud, Authentication: profile.Authentication, IMAPTransport: profile.IMAP.Security, SMTPTransport: profile.SMTP.Security, ChangeMode: ChangePoll, MoveMode: MoveUnsupported, DeleteMode: DeleteMoveToTrash, LabelMode: LabelFolderMembership, AppendMode: AppendUnsupported, SentPolicy: profile.SentPolicy}
	default:
		return ProviderCapabilities{Provider: ProviderGeneric, Authentication: profile.Authentication, IMAPTransport: profile.IMAP.Security, SMTPTransport: profile.SMTP.Security, ChangeMode: ChangePoll, MoveMode: MoveUnsupported, DeleteMode: DeleteUnsupported, LabelMode: LabelFolderMembership, AppendMode: AppendUnsupported, SentPolicy: profile.SentPolicy}
	}
}

func (opener *Opener) hostHTTPClient() *http.Client {
	if opener == nil {
		return nil
	}
	return opener.httpClient
}

// oauthHTTPClient is the client for this session's token refreshes and Graph calls.
func (s *session) oauthHTTPClient() *http.Client {
	if s != nil && s.httpClient != nil {
		return s.httpClient
	}
	return runtimeOAuthHTTPClient
}
