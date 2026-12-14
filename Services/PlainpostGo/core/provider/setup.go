package provider

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// googleCredential names the temporary setup credential at the provisioning
// seam while retaining the already-frozen Gmail credential document format.
type googleCredential = oauthCredential

// GoogleOAuthConfig contains the validated, non-secret OAuth coordinates.
// It is deliberately separate from SessionConfig, which remains durable
// provider semantics and never gains secret-loader behavior.
type GoogleOAuthConfig struct {
	ClientID    string
	RedirectURI string
}

// GoogleSetupMailboxLimit is the frozen maximum number of selectable Gmail
// mailboxes that provisioning may disclose, persist, or explicitly assign.
const GoogleSetupMailboxLimit = 200

const googleSetupOperationTimeout = 15 * time.Second

func (config GoogleOAuthConfig) validate() error {
	if !validGmailClientID(config.ClientID) {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	if len(config.RedirectURI) == 0 || len(config.RedirectURI) > 2048 || !utf8.ValidString(config.RedirectURI) {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	parsed, err := url.Parse(config.RedirectURI)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || strings.ContainsAny(config.RedirectURI, "\r\n\x00") {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	return nil
}

// GoogleClientSecretLoader reads an optional mounted confidential-client
// secret immediately before a token request. It returns caller-owned bytes,
// which every OAuth path wipes before returning.
type GoogleClientSecretLoader func() ([]byte, error)

// GoogleAuthorizationCode is request-local OAuth input. It is never written
// into a credential document, repository row, or public discovery value.
type GoogleAuthorizationCode struct {
	AuthorizationCode string
	ClientID          string
	CodeVerifier      string
	RedirectURI       string
}

// GoogleProvisionResult is the safe client-facing discovery result. Provider
// mailbox IDs intentionally do not occur in this type.
type GoogleProvisionResult struct {
	ProviderIdentity string
	Mailboxes        []GoogleDiscoveredMailbox
}

type GoogleDiscoveredMailbox struct {
	DisplayName string
	Handle      string
	Role        string
}

// PendingGoogleMailbox belongs only to the private repository seam. The raw
// provider mailbox identifier never crosses the public discovery boundary.
type PendingGoogleMailbox struct {
	ProviderMailboxID string
	DisplayName       string
	Handle            string
	Selectable        bool
	Role              SpecialUse
}

type PendingGoogleProvision struct {
	Account          identity.AccountID
	ProviderIdentity string
	Mailboxes        []PendingGoogleMailbox
}

type GoogleMailboxAssignment struct {
	LogicalMailboxID identity.LogicalMailboxID
	Handle           string
}

type PendingGoogleAssignment struct {
	LogicalMailboxID identity.LogicalMailboxID
	Handles          []string
}

// GoogleDiscovery is a safe durable-read result. It deliberately mirrors the
// public shape and contains neither raw mailbox IDs nor OAuth material.
type GoogleDiscovery struct {
	ProviderIdentity string
	Mailboxes        []GoogleDiscoveredMailbox
}

type GoogleSetupRepository interface {
	SavePendingGoogle(context.Context, PendingGoogleProvision) (GoogleDiscovery, error)
	ResolvePendingGoogleProvision(context.Context, identity.AccountID) (GoogleDiscovery, bool, error)
	PreparePendingGoogleAssignment(context.Context, identity.AccountID, PendingGoogleAssignment) error
	AssignPendingGoogle(context.Context, identity.AccountID, PendingGoogleAssignment) (GoogleDiscovery, error)
	ResolveCommittedGoogleAssignment(context.Context, identity.AccountID, PendingGoogleAssignment) (GoogleDiscovery, bool, error)
}

type GoogleRuntimeReconfigurer interface {
	Reconfigure(context.Context, identity.AccountID) error
}

// GoogleSetupSessionOpener is the narrow existing-session seam used only for
// the temporary discovery session. *Opener implements it with immutable,
// validated runtime OAuth configuration.
type GoogleSetupSessionOpener interface {
	Open(context.Context, SessionConfig, host.SecretStore) (ProviderSession, error)
}

type GoogleHTTP interface {
	Exchange(context.Context, googleTokenRequest) (googleToken, error)
	Profile(context.Context, string) (googleProfile, error)
}

type SetupDependencies struct {
	Google       GoogleOAuthConfig
	HTTP         GoogleHTTP
	Secrets      host.SecretStore
	Repository   GoogleSetupRepository
	Reconfigurer GoogleRuntimeReconfigurer
	Discover     func(context.Context, identity.AccountID, string, googleCredential) (MailboxCatalog, error)
}

// Setup's dependencies and OAuth configuration are immutable after
// construction. Its only internal mutation is lifecycle serialization; all
// durable setup state lives behind SecretStore and GoogleSetupRepository.
type Setup struct {
	lifecycle    chan struct{}
	google       GoogleOAuthConfig
	http         GoogleHTTP
	secrets      host.SecretStore
	repository   GoogleSetupRepository
	reconfigurer GoogleRuntimeReconfigurer
	discover     func(context.Context, identity.AccountID, string, googleCredential) (MailboxCatalog, error)
}

func NewSetup(dependencies SetupDependencies) (*Setup, error) {
	if err := dependencies.Google.validate(); err != nil || dependencies.HTTP == nil || dependencies.Secrets == nil || dependencies.Repository == nil || dependencies.Reconfigurer == nil || dependencies.Discover == nil {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	lifecycle := make(chan struct{}, 1)
	lifecycle <- struct{}{}
	return &Setup{lifecycle: lifecycle, google: dependencies.Google, http: dependencies.HTTP, secrets: dependencies.Secrets, repository: dependencies.Repository, reconfigurer: dependencies.Reconfigurer, discover: dependencies.Discover}, nil
}

// NewGoogleSetup is the production construction seam. It accepts only safe
// OAuth coordinates and an optional just-in-time secret loader; fixed HTTP and
// temporary provider-session discovery stay inside the provider package. The
// bootstrap must pass the same validated *Opener instance as sync.Runtime's
// SessionFactory, rather than constructing independently configurable paths.
// For public clients, bootstrap passes a nil loader when the configured secret
// path is empty; a non-nil loader is a confidential-client assertion and must
// return nonempty mounted secret bytes.
func NewGoogleSetup(config GoogleOAuthConfig, client *http.Client, loader GoogleClientSecretLoader, store host.SecretStore, repository GoogleSetupRepository, reconfigurer GoogleRuntimeReconfigurer, opener GoogleSetupSessionOpener) (*Setup, error) {
	adapter, err := newGoogleHTTPAdapter(client, config, loader)
	if err != nil {
		return nil, err
	}
	if opener == nil {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	return NewSetup(SetupDependencies{
		Google: config, HTTP: adapter, Secrets: store, Repository: repository, Reconfigurer: reconfigurer,
		Discover: func(ctx context.Context, account identity.AccountID, providerIdentity string, credential googleCredential) (MailboxCatalog, error) {
			return discoverGoogleMailboxCatalog(ctx, account, providerIdentity, credential, opener)
		},
	})
}

func (setup *Setup) ProvisionGoogle(ctx context.Context, account identity.AccountID, authorization GoogleAuthorizationCode) (GoogleProvisionResult, error) {
	if setup == nil || account.IsZero() || !setup.authorizationMatches(authorization) {
		return GoogleProvisionResult{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	operation, cancel := setupOperationContext(ctx)
	defer cancel()
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		return GoogleProvisionResult{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	if err := setup.acquireLifecycle(operation); err != nil {
		return GoogleProvisionResult{}, err
	}
	resumed, found, recoveryErr := setup.reconcilePendingGoogleProvision(operation, account, pendingRef)
	setup.releaseLifecycle()
	if recoveryErr != nil {
		return GoogleProvisionResult{}, recoveryErr
	}
	if found {
		return resumed, nil
	}
	// OAuth, profile lookup, and temporary IMAP discovery are intentionally
	// outside the lifecycle lane. The lane protects only the final durable
	// no-overwrite check plus pending secret/catalog persistence.
	token, err := setup.http.Exchange(operation, googleTokenRequest{endpoint: googleTokenEndpoint, authorizationCode: authorization.AuthorizationCode, clientID: authorization.ClientID, redirectURI: authorization.RedirectURI, codeVerifier: authorization.CodeVerifier, scope: gmailMailScope})
	if err != nil {
		return GoogleProvisionResult{}, googleCallFailure(ctx, err)
	}
	if !validGoogleToken(token, time.Now()) {
		return GoogleProvisionResult{}, oauthFailure(operation)
	}
	profile, err := setup.http.Profile(operation, token.accessToken)
	if err != nil {
		return GoogleProvisionResult{}, googleCallFailure(ctx, err)
	}
	providerIdentity, ok := normalizeGoogleIdentity(profile.emailAddress)
	if !ok {
		return GoogleProvisionResult{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	credential := oauthCredential{AccessToken: token.accessToken, RefreshToken: token.refreshToken, ExpiresAt: token.expiresAt.UTC().Truncate(time.Second)}
	catalog, err := setup.discover(operation, account, providerIdentity, credential)
	if err != nil {
		return GoogleProvisionResult{}, setupFailure(operation, err)
	}
	if err := catalog.Validate(); err != nil {
		return GoogleProvisionResult{}, err
	}
	mailboxes, err := privateGoogleCatalog(catalog)
	if err != nil {
		return GoogleProvisionResult{}, err
	}
	document, err := marshalGmailCredential(credential)
	if err != nil {
		return GoogleProvisionResult{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	defer wipe(document)

	if err := setup.acquireLifecycle(operation); err != nil {
		return GoogleProvisionResult{}, err
	}
	defer setup.releaseLifecycle()
	resumed, found, recoveryErr = setup.reconcilePendingGoogleProvision(operation, account, pendingRef)
	if recoveryErr != nil {
		return GoogleProvisionResult{}, recoveryErr
	}
	if found {
		return resumed, nil
	}
	if err := setup.secrets.Put(operation, pendingRef, document); err != nil {
		return GoogleProvisionResult{}, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	discovery, err := setup.repository.SavePendingGoogle(operation, PendingGoogleProvision{Account: account, ProviderIdentity: providerIdentity, Mailboxes: mailboxes})
	if err != nil {
		if knownGoogleSetupPrecommitFailure(err) {
			if cleanupErr := setup.secrets.Delete(operation, pendingRef); cleanupErr != nil {
				return GoogleProvisionResult{}, NewError(TagUnavailable, RetryNever, 0, nil)
			}
		}
		return GoogleProvisionResult{}, setupFailure(operation, err)
	}
	return publicGoogleProvision(discovery), nil
}

// reconcilePendingGoogleProvision runs only while Setup's lifecycle lane is
// held. A retained account-scoped pending credential is not itself proof of a
// durable discovery: the repository either returns the sole safe pending
// generation, proves it absent so the orphan can be erased, or leaves every
// private byte in place when the durable outcome is uncertain.
func (setup *Setup) reconcilePendingGoogleProvision(ctx context.Context, account identity.AccountID, pendingRef host.SecretRef) (GoogleProvisionResult, bool, error) {
	previous, err := setup.secrets.Get(ctx, pendingRef)
	if errors.Is(err, host.ErrSecretNotFound) {
		wipe(previous)
		return GoogleProvisionResult{}, false, nil
	}
	if err != nil {
		wipe(previous)
		return GoogleProvisionResult{}, false, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	credential, parseErr := parseGmailCredential(previous, time.Now())
	canonical, marshalErr := marshalGmailCredential(credential)
	canonicalMatch := parseErr == nil && marshalErr == nil && subtle.ConstantTimeCompare(previous, canonical) == 1
	wipe(canonical)
	wipe(previous)
	if !canonicalMatch {
		return GoogleProvisionResult{}, false, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	discovery, found, err := setup.repository.ResolvePendingGoogleProvision(ctx, account)
	if err != nil {
		return GoogleProvisionResult{}, false, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	if found {
		return publicGoogleProvision(discovery), true, nil
	}
	if err := setup.secrets.Delete(ctx, pendingRef); err != nil {
		return GoogleProvisionResult{}, false, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	return GoogleProvisionResult{}, false, nil
}

func setupOperationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, googleSetupOperationTimeout)
}

func (setup *Setup) acquireLifecycle(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return oauthFailure(ctx)
	case <-setup.lifecycle:
		return nil
	}
}

func (setup *Setup) releaseLifecycle() {
	setup.lifecycle <- struct{}{}
}

// discoverGoogleMailboxCatalog uses the existing bounded Gmail runtime only
// for this provisioning call. The temporary credential round-trips through
// the strict credential-document parser and its bytes are wiped on return; it
// performs no SecretStore or repository write before catalog discovery.
func discoverGoogleMailboxCatalog(ctx context.Context, account identity.AccountID, providerIdentity string, credential googleCredential, opener GoogleSetupSessionOpener) (MailboxCatalog, error) {
	return discoverGoogleMailboxCatalogWithClient(ctx, account, providerIdentity, credential, opener, "")
}

// discoverGoogleMailboxCatalogWithClient opens the temporary session with the
// OAuth client that issued the credential; imported tokens use the Desktop
// client, which never substitutes for the web client.
func discoverGoogleMailboxCatalogWithClient(ctx context.Context, account identity.AccountID, providerIdentity string, credential googleCredential, opener GoogleSetupSessionOpener, client GoogleOAuthClientKind) (MailboxCatalog, error) {
	if account.IsZero() || opener == nil {
		return MailboxCatalog{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	document, err := marshalGmailCredential(credential)
	if err != nil {
		return MailboxCatalog{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	defer wipe(document)
	if _, err := parseGmailCredential(document, time.Now()); err != nil {
		return MailboxCatalog{}, err
	}
	logical, err := temporaryGoogleLogicalMailboxID()
	if err != nil {
		return MailboxCatalog{}, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	ref, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		return MailboxCatalog{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	temporary := newTemporaryGoogleSecretStore(ref, document)
	defer temporary.Close()
	session, err := opener.Open(ctx, SessionConfig{Account: account, Logical: logical, Provider: ProviderGmail, IMAPUsername: providerIdentity, SMTPUsername: providerIdentity, GoogleOAuthClient: client}, temporary)
	if err != nil {
		return MailboxCatalog{}, err
	}
	catalog, discoverErr := session.DiscoverMailboxes(ctx)
	closeErr := session.Close()
	if discoverErr != nil {
		return MailboxCatalog{}, discoverErr
	}
	if closeErr != nil {
		return MailboxCatalog{}, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	return catalog, nil
}

func temporaryGoogleLogicalMailboxID() (identity.LogicalMailboxID, error) {
	for attempts := 0; attempts < 4; attempts++ {
		value := make([]byte, 32)
		if _, err := cryptorand.Read(value); err != nil {
			return identity.LogicalMailboxID{}, err
		}
		logical, err := identity.NewLogicalMailboxID(value)
		if err == nil && logical != (identity.LogicalMailboxID{}) {
			return logical, nil
		}
	}
	return identity.LogicalMailboxID{}, errors.New("temporary logical mailbox entropy exhausted")
}

type temporaryGoogleSecretStore struct {
	mu     sync.Mutex
	ref    host.SecretRef
	value  []byte
	closed bool
}

func newTemporaryGoogleSecretStore(ref host.SecretRef, value []byte) *temporaryGoogleSecretStore {
	return &temporaryGoogleSecretStore{ref: ref, value: append([]byte(nil), value...)}
}
func (store *temporaryGoogleSecretStore) Get(_ context.Context, ref host.SecretRef) ([]byte, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.closed || ref != store.ref {
		return nil, host.ErrSecretNotFound
	}
	return append([]byte(nil), store.value...), nil
}
func (store *temporaryGoogleSecretStore) Put(_ context.Context, ref host.SecretRef, value []byte) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.closed || ref != store.ref {
		return host.ErrSecretNotFound
	}
	wipe(store.value)
	store.value = append([]byte(nil), value...)
	return nil
}
func (store *temporaryGoogleSecretStore) Delete(_ context.Context, ref host.SecretRef) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.closed || ref != store.ref {
		return host.ErrSecretNotFound
	}
	wipe(store.value)
	store.value = nil
	return nil
}
func (store *temporaryGoogleSecretStore) Close() {
	store.mu.Lock()
	defer store.mu.Unlock()
	wipe(store.value)
	store.value = nil
	store.closed = true
}

func (setup *Setup) AssignGoogleMailboxes(ctx context.Context, account identity.AccountID, assignments []GoogleMailboxAssignment) ([]GoogleDiscoveredMailbox, error) {
	if setup == nil || account.IsZero() {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	if len(assignments) > GoogleSetupMailboxLimit {
		return nil, NewError(TagResourceLimit, RetryNever, 0, nil)
	}
	if !validGoogleAssignments(assignments) {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	operation, cancel := setupOperationContext(ctx)
	defer cancel()
	// Promotion and the assignment transaction share one mailbox-scoped secret
	// reference. The context-aware lifecycle lane prevents a loser from deleting
	// a credential that a concurrent winner has committed, without allowing a
	// caller to wait beyond its operation deadline.
	if err := setup.acquireLifecycle(operation); err != nil {
		return nil, err
	}
	defer setup.releaseLifecycle()
	handles := make([]string, len(assignments))
	for index, value := range assignments {
		handles[index] = value.Handle
	}
	assignment := PendingGoogleAssignment{LogicalMailboxID: assignments[0].LogicalMailboxID, Handles: handles}
	logical := assignments[0].LogicalMailboxID
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	document, err := setup.secrets.Get(operation, pendingRef)
	if err != nil {
		wipe(document)
		if errors.Is(err, host.ErrSecretNotFound) {
			discovery, exact, resolveErr := setup.repository.ResolveCommittedGoogleAssignment(operation, account, assignment)
			if resolveErr != nil {
				return nil, setupFailure(operation, resolveErr)
			}
			if exact {
				return setup.resumeCommittedGoogleAssignment(operation, account, assignment.LogicalMailboxID, discovery)
			}
			// Without a pending credential, only an exact committed result is
			// admissible. A different request conflicts rather than beginning a
			// credential-less reservation.
			return nil, NewError(TagConflict, RetryNever, 0, nil)
		}
		return nil, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	defer wipe(document)
	pendingCredential, err := parseGmailCredential(document, time.Now())
	if err != nil {
		return nil, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	pendingCanonical, err := marshalGmailCredential(pendingCredential)
	if err != nil {
		return nil, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	defer wipe(pendingCanonical)
	// Mailbox-scoped secrets have a logical-mailbox foreign key. Reserve only
	// this explicit target before promotion; runtime configuration remains the
	// responsibility of the later atomic AssignPendingGoogle transaction.
	if err := setup.repository.PreparePendingGoogleAssignment(operation, account, assignment); err != nil {
		if errors.Is(err, ErrConflict) {
			discovery, exact, resolveErr := setup.repository.ResolveCommittedGoogleAssignment(operation, account, assignment)
			if resolveErr != nil {
				return nil, setupFailure(operation, resolveErr)
			}
			if exact {
				return setup.resumeCommittedGoogleAssignment(operation, account, assignment.LogicalMailboxID, discovery)
			}
			return nil, NewError(TagConflict, RetryNever, 0, nil)
		}
		return nil, setupFailure(operation, err)
	}
	mailboxRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	existing, err := setup.secrets.Get(operation, mailboxRef)
	promotedNow := false
	if err != nil {
		wipe(existing)
		if !errors.Is(err, host.ErrSecretNotFound) {
			return nil, NewError(TagUnavailable, RetryNever, 0, nil)
		}
	} else {
		existingCredential, parseErr := parseGmailCredential(existing, time.Now())
		canonicalExisting, marshalErr := marshalGmailCredential(existingCredential)
		wipe(existing)
		if parseErr != nil || marshalErr != nil {
			wipe(canonicalExisting)
			return nil, NewError(TagConflict, RetryNever, 0, nil)
		}
		equal := subtle.ConstantTimeCompare(canonicalExisting, pendingCanonical) == 1
		wipe(canonicalExisting)
		if !equal {
			return nil, NewError(TagConflict, RetryNever, 0, nil)
		}
	}
	if errors.Is(err, host.ErrSecretNotFound) {
		if err := setup.secrets.Put(operation, mailboxRef, pendingCanonical); err != nil {
			return nil, NewError(TagUnavailable, RetryNever, 0, nil)
		}
		promotedNow = true
	}
	discovery, err := setup.repository.AssignPendingGoogle(operation, account, assignment)
	if err != nil {
		if promotedNow && knownGoogleSetupPrecommitFailure(err) {
			if cleanupErr := setup.secrets.Delete(operation, mailboxRef); cleanupErr != nil {
				return nil, NewError(TagUnavailable, RetryNever, 0, nil)
			}
		}
		return nil, setupFailure(operation, err)
	}
	cleanupErr := setup.secrets.Delete(operation, pendingRef)
	reconfigureErr := setup.reconfigurer.Reconfigure(operation, account)
	if cleanupErr != nil || reconfigureErr != nil {
		return nil, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	return append([]GoogleDiscoveredMailbox(nil), discovery.Mailboxes...), nil
}

func (setup *Setup) resumeCommittedGoogleAssignment(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, discovery GoogleDiscovery) ([]GoogleDiscoveredMailbox, error) {
	mailboxRef, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	document, err := setup.secrets.Get(ctx, mailboxRef)
	if errors.Is(err, host.ErrSecretNotFound) {
		wipe(document)
		return nil, NewError(TagConflict, RetryNever, 0, nil)
	}
	if err != nil {
		wipe(document)
		return nil, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	defer wipe(document)
	if _, err := parseGmailCredential(document, time.Now()); err != nil {
		return nil, NewError(TagConflict, RetryNever, 0, nil)
	}
	pendingRef, err := host.NewAccountSecretRef(account, host.SecretKindPendingProviderOAuthCredential)
	if err != nil {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	cleanupErr := error(nil)
	pending, err := setup.secrets.Get(ctx, pendingRef)
	if err == nil {
		wipe(pending)
		cleanupErr = setup.secrets.Delete(ctx, pendingRef)
	} else {
		wipe(pending)
		if !errors.Is(err, host.ErrSecretNotFound) {
			cleanupErr = err
		}
	}
	reconfigureErr := setup.reconfigurer.Reconfigure(ctx, account)
	if cleanupErr != nil || reconfigureErr != nil {
		return nil, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	return append([]GoogleDiscoveredMailbox(nil), discovery.Mailboxes...), nil
}

func (setup *Setup) authorizationMatches(value GoogleAuthorizationCode) bool {
	return value.ClientID == setup.google.ClientID && value.RedirectURI == setup.google.RedirectURI && validGoogleAuthorizationCode(value.AuthorizationCode) && validPKCEVerifier(value.CodeVerifier)
}

func validGoogleAuthorizationCode(value string) bool {
	return bounded(value, 4096, true) && !strings.ContainsAny(value, "\r\n\x00")
}

func validPKCEVerifier(value string) bool {
	if len(value) < 43 || len(value) > 128 {
		return false
	}
	for _, character := range value {
		if !(character >= 'a' && character <= 'z') && !(character >= 'A' && character <= 'Z') && !(character >= '0' && character <= '9') && character != '-' && character != '.' && character != '_' && character != '~' {
			return false
		}
	}
	return true
}

func validGoogleToken(token googleToken, now time.Time) bool {
	return token.tokenType == "Bearer" && hasGmailMailScope(token.scope) && validToken(token.accessToken) && validToken(token.refreshToken) && token.expiresAt.Nanosecond() == 0 && token.expiresAt.After(now.UTC().Truncate(time.Second))
}

func normalizeGoogleIdentity(value string) (string, bool) {
	if !bounded(value, 320, true) || strings.TrimSpace(value) != value || strings.ContainsAny(value, "\r\n\x00") {
		return "", false
	}
	parsed, err := mail.ParseAddress(value)
	if err != nil || parsed.Address != value {
		return "", false
	}
	normalized := strings.ToLower(value)
	if len(strings.Split(normalized, "@")) != 2 {
		return "", false
	}
	return normalized, true
}

func privateGoogleCatalog(catalog MailboxCatalog) ([]PendingGoogleMailbox, error) {
	rows := make([]PendingGoogleMailbox, 0, len(catalog.Mailboxes))
	for _, descriptor := range catalog.Mailboxes {
		if !descriptor.Selectable {
			continue
		}
		handle, err := newGoogleMailboxHandle()
		if err != nil {
			return nil, NewError(TagUnavailable, RetryNever, 0, nil)
		}
		rows = append(rows, PendingGoogleMailbox{ProviderMailboxID: descriptor.ID, DisplayName: descriptor.DisplayName, Handle: handle, Selectable: true, Role: descriptor.SpecialUse})
		if len(rows) > GoogleSetupMailboxLimit {
			return nil, NewError(TagResourceLimit, RetryNever, 0, nil)
		}
	}
	if len(rows) == 0 {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	return rows, nil
}

func newGoogleMailboxHandle() (string, error) {
	value := make([]byte, 32)
	if _, err := cryptorand.Read(value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

func publicGoogleProvision(discovery GoogleDiscovery) GoogleProvisionResult {
	return GoogleProvisionResult{ProviderIdentity: discovery.ProviderIdentity, Mailboxes: append([]GoogleDiscoveredMailbox(nil), discovery.Mailboxes...)}
}

func validGoogleAssignments(assignments []GoogleMailboxAssignment) bool {
	if len(assignments) == 0 || len(assignments) > GoogleSetupMailboxLimit || assignments[0].LogicalMailboxID == (identity.LogicalMailboxID{}) {
		return false
	}
	seen := make(map[string]struct{}, len(assignments))
	for _, assignment := range assignments {
		if assignment.LogicalMailboxID != assignments[0].LogicalMailboxID || len(assignment.Handle) != 43 || base64.RawURLEncoding.EncodeToString(mustDecodeGoogleHandle(assignment.Handle)) != assignment.Handle {
			return false
		}
		if _, exists := seen[assignment.Handle]; exists {
			return false
		}
		seen[assignment.Handle] = struct{}{}
	}
	return true
}

func mustDecodeGoogleHandle(value string) []byte {
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(decoded) != 32 {
		return nil
	}
	return decoded
}

func setupFailure(ctx context.Context, err error) error {
	if errors.Is(err, ErrResourceLimit) {
		return NewError(TagResourceLimit, RetryNever, 0, nil)
	}
	if errors.Is(err, ErrConflict) {
		return NewError(TagConflict, RetryNever, 0, nil)
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrPermission) || errors.Is(err, ErrInvalid) {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return oauthFailure(ctx)
	}
	return NewError(TagUnavailable, RetryNever, 0, nil)
}

func knownGoogleSetupPrecommitFailure(err error) bool {
	return errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrPermission)
}
