package provider

import (
	"context"
	"crypto/hmac"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/policy/folders"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Provider credential import lets a trusted client hand an already-verified
// provider credential to the Node over the signed session: a Google refresh
// token issued to the shared Desktop-app client, or an IMAP/SMTP password. The
// Node proves the credential itself (refresh + profile, or login + discovery)
// before anything durable is written, recognizes repeats by a keyed digest
// only, and keeps the credential in the encrypted mailbox-scoped SecretStore.

const (
	ImportStateCreated   = "created"
	ImportStateUnchanged = "unchanged"
	ImportStateReplaced  = "replaced"

	providerImportOperationTimeout = 30 * time.Second
	providerImportCleanupTimeout   = 5 * time.Second
)

// GoogleTokenImport is request-local. The importer wipes RefreshToken before
// it returns; the value never formats or logs.
type GoogleTokenImport struct {
	Logical          identity.LogicalMailboxID
	ExpectedIdentity string
	RefreshToken     []byte // wiped by the importer before return
}

// IMAPImport is request-local. The importer wipes Password before it returns;
// the value never formats or logs.
type IMAPImport struct {
	Logical          identity.LogicalMailboxID
	ExpectedIdentity string
	Profile          GenericProfile // ProviderIdentity == ExpectedIdentity; Overrides.SentID/TrashID from roles
	Username         string
	Password         []byte                // wiped before return
	Roles            map[SpecialUse]string // inbox, sent, drafts, trash required; archive optional
}

type ImportOutcome struct {
	State            string // created | unchanged | replaced
	ProviderIdentity string
	Mailboxes        []GoogleDiscoveredMailbox // handles + roles, never raw provider IDs
}

// ProviderImportRecord is the durable, secret-free import commit. Catalog
// holds exactly the provider mailboxes to activate, each with its role.
// Mailboxes is the client-facing view a repository returns from a load; a
// commit ignores it.
type ProviderImportRecord struct {
	Account          identity.AccountID
	Logical          identity.LogicalMailboxID
	ProviderIdentity string
	ProviderKind     ProviderKind
	Digest           [32]byte
	Session          SessionConfig
	Catalog          MailboxCatalog
	Mailboxes        []GoogleDiscoveredMailbox
	// Credential is the credential's non-secret metadata (CredentialMetadata);
	// commit fills who imported it from the context. Zero on a loaded record.
	Credential CredentialMetadata
	// AuthorizationReplay is the keyed digest of the authorization-code request this commit redeemed (zero:
	// none, a token or password import). A repository that is an AuthorizationReplayRepository stores it in the
	// commit's transaction, so an exact repeat of the request is answered after a restart too (NL-2).
	AuthorizationReplay [32]byte
}

// AuthorizationReplay is a stored redemption: the import state its commit answered and the credential it sealed.
type AuthorizationReplay struct {
	Logical          identity.LogicalMailboxID
	State            string
	CredentialDigest [32]byte
}

// AuthorizationReplayRepository is the durable half of the authorization-code replay (NL-2). The importer's own
// memory of a redemption ends with the process: a device whose answer was lost and whose retry reached a restarted
// Node redeemed a spent code and was told to sign in again, though the Node held the account. CommitProviderImport
// stores a record's AuthorizationReplay; LoadAuthorizationReplay answers one stored at or after since.
type AuthorizationReplayRepository interface {
	LoadAuthorizationReplay(ctx context.Context, account identity.AccountID, replay [32]byte, since time.Time) (AuthorizationReplay, bool, error)
}

type authorizationReplayContextKey struct{}

// withAuthorizationReplay carries the request's replay digest to commit, which every authorize flow reaches
// through its provider's own credential commit.
func withAuthorizationReplay(ctx context.Context, replay [32]byte) context.Context {
	return context.WithValue(ctx, authorizationReplayContextKey{}, replay)
}

// ProviderImportRepository is the durable import seam.
//   - ReserveProviderImport materializes an unconfigured logical mailbox so a
//     mailbox-scoped secret can be sealed before the commit; it conflicts when
//     the logical mailbox is already configured by another path.
//   - LoadProviderImport conflicts while a removal is in progress (the
//     configuration is disabled).
//   - DisableProviderImport is the first removal step: it verifies the stored
//     identity (ErrAuthentication otherwise), disables the configuration and
//     hands primary to the oldest remaining configured account.
type ProviderImportRepository interface {
	ReserveProviderImport(context.Context, identity.AccountID, identity.LogicalMailboxID) error
	LoadProviderImport(context.Context, identity.AccountID, identity.LogicalMailboxID) (ProviderImportRecord, bool, error)
	LookupProviderImportByIdentity(context.Context, identity.AccountID, string) (ProviderImportRecord, bool, error)
	CommitProviderImport(context.Context, ProviderImportRecord) (state string, mailboxes []GoogleDiscoveredMailbox, err error)
	DisableProviderImport(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (found bool, err error)
	RemoveProviderImport(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (removed bool, err error)
}

type ProviderImportDependencies struct {
	Desktop GoogleOAuthRuntimeConfig
	// Microsoft is this Node's own Microsoft app registration. An empty client
	// leaves Outlook accounts off.
	Microsoft MicrosoftOAuthRuntimeConfig
	HTTP      *http.Client
	// Opener opens the temporary discovery sessions (a *Opener, or a
	// multi-mode tenant guard around one).
	Opener       GoogleSetupSessionOpener
	Secrets      host.SecretStore
	Repository   ProviderImportRepository
	Reconfigurer GoogleRuntimeReconfigurer
	Digest       func(context.Context, identity.AccountID, []byte) ([32]byte, error) // HMAC-SHA256 with account-scoped provider_import_digest_key
}

type providerImportGoogle interface {
	Refresh(context.Context, string) (googleToken, error)
	Profile(context.Context, string) (googleProfile, error)
	// ExchangeLoopback redeems a Desktop-app authorization code issued for an
	// RFC 8252 loopback redirect, with the Node's own client secret.
	ExchangeLoopback(ctx context.Context, code, verifier, redirectURI string) (googleToken, error)
}

type providerImportSeams struct {
	googleConfigured bool
	google           providerImportGoogle
	// desktop is the Desktop-app client. Authorization-code redemption needs
	// its confidential secret; refresh-token import does not.
	desktop         GoogleOAuthRuntimeConfig
	secrets         host.SecretStore
	repository      ProviderImportRepository
	reconfigurer    GoogleRuntimeReconfigurer
	digest          func(context.Context, identity.AccountID, []byte) ([32]byte, error)
	discoverGoogle  func(context.Context, identity.AccountID, string, oauthCredential) (MailboxCatalog, error)
	discoverGeneric func(context.Context, SessionConfig, []byte) (MailboxCatalog, error)
	// probeSMTP signs in to the generic account's SMTP server with the
	// imported password before anything is stored. Nil skips the probe.
	probeSMTP func(context.Context, SessionConfig, []byte) error
	// microsoft and microsoftConfig are set only with a Microsoft client.
	microsoft       *microsoftTokenClient
	microsoftConfig MicrosoftOAuthRuntimeConfig
}

// ProviderImport is immutable after construction apart from its per-account
// lifecycle lanes, which serialize every import and removal of one account.
type ProviderImport struct {
	lanesMu sync.Mutex
	lanes   map[identity.AccountID]chan struct{}
	// replays remembers recently redeemed Google authorizations; see
	// ImportGoogleAuthorization.
	replayMu sync.Mutex
	replays  map[googleAuthorizationReplayKey]googleAuthorizationReplay
	clock    func() time.Time
	providerImportSeams
}

func NewProviderImport(dependencies ProviderImportDependencies) (*ProviderImport, error) {
	if dependencies.Opener == nil || dependencies.Secrets == nil || dependencies.Repository == nil || dependencies.Reconfigurer == nil || dependencies.Digest == nil || dependencies.Desktop.validate() != nil {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	opener := dependencies.Opener
	seams := providerImportSeams{
		secrets: dependencies.Secrets, repository: dependencies.Repository, reconfigurer: dependencies.Reconfigurer, digest: dependencies.Digest,
		discoverGeneric: func(ctx context.Context, config SessionConfig, password []byte) (MailboxCatalog, error) {
			return discoverGenericMailboxCatalog(ctx, config, password, opener)
		},
		probeSMTP: probeGenericSMTP,
	}
	if dependencies.Desktop.ClientID != "" {
		if dependencies.HTTP == nil {
			return nil, NewError(TagInvalid, RetryNever, 0, nil)
		}
		adapter, err := newGoogleRefreshHTTPAdapter(dependencies.HTTP, dependencies.Desktop)
		if err != nil {
			return nil, err
		}
		seams.googleConfigured, seams.google, seams.desktop = true, adapter, dependencies.Desktop
		seams.discoverGoogle = func(ctx context.Context, account identity.AccountID, providerIdentity string, credential oauthCredential) (MailboxCatalog, error) {
			return discoverGoogleMailboxCatalogWithClient(ctx, account, providerIdentity, credential, opener, GoogleOAuthClientDesktop)
		}
	}
	if dependencies.Microsoft.ClientID != "" {
		if dependencies.HTTP == nil {
			return nil, NewError(TagInvalid, RetryNever, 0, nil)
		}
		tokens, err := newMicrosoftTokenClient(dependencies.HTTP, dependencies.Microsoft)
		if err != nil {
			return nil, err
		}
		seams.microsoft, seams.microsoftConfig = tokens, dependencies.Microsoft
	}
	return newProviderImport(seams), nil
}

func newProviderImport(seams providerImportSeams) *ProviderImport {
	return &ProviderImport{lanes: make(map[identity.AccountID]chan struct{}), replays: make(map[googleAuthorizationReplayKey]googleAuthorizationReplay), clock: time.Now, providerImportSeams: seams}
}

// GoogleImportConfigured reports whether the Desktop-app OAuth client that
// issued imported refresh tokens is configured on this Node.
func (importer *ProviderImport) GoogleImportConfigured() bool {
	return importer != nil && importer.googleConfigured && importer.google != nil && importer.discoverGoogle != nil
}

// NewProviderImportDigest keys import digests with one random account-scoped
// provider_import_digest_key, created on first use, so a stored digest never
// confirms a guessed credential.
func NewProviderImportDigest(store host.SecretStore) func(context.Context, identity.AccountID, []byte) ([32]byte, error) {
	return func(ctx context.Context, account identity.AccountID, message []byte) ([32]byte, error) {
		ref, err := host.NewAccountSecretRef(account, host.SecretKindProviderImportDigestKey)
		if err != nil || store == nil {
			return [32]byte{}, NewError(TagInvalid, RetryNever, 0, nil)
		}
		key, err := store.Get(ctx, ref)
		if errors.Is(err, host.ErrSecretNotFound) {
			wipe(key)
			fresh := make([]byte, 32)
			if _, err := cryptorand.Read(fresh); err != nil {
				return [32]byte{}, NewError(TagUnavailable, RetryNever, 0, nil)
			}
			putErr := store.Put(ctx, ref, fresh)
			wipe(fresh)
			if putErr != nil {
				return [32]byte{}, importFailure(ctx, putErr)
			}
			// Use whatever key is durable, even if a concurrent writer won.
			key, err = store.Get(ctx, ref)
		}
		defer wipe(key)
		if err != nil || len(key) != 32 {
			return [32]byte{}, importFailure(ctx, err)
		}
		mac := hmac.New(sha256.New, key)
		mac.Write(message)
		var digest [32]byte
		copy(digest[:], mac.Sum(nil))
		return digest, nil
	}
}

// ImportGoogleToken verifies an imported refresh token with the Desktop
// client, checks the Google identity, discovers the required mailboxes through
// a temporary session and only then seals the credential and commits.
func (importer *ProviderImport) ImportGoogleToken(ctx context.Context, account identity.AccountID, request GoogleTokenImport) (ImportOutcome, error) {
	defer wipe(request.RefreshToken)
	if importer == nil || ctx == nil || account.IsZero() || request.Logical == (identity.LogicalMailboxID{}) || !validImportIdentity(request.ExpectedIdentity) || !validToken(string(request.RefreshToken)) {
		return ImportOutcome{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	if !importer.GoogleImportConfigured() {
		return ImportOutcome{}, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	operation, cancel := context.WithTimeout(ctx, providerImportOperationTimeout)
	defer cancel()
	release, err := importer.acquire(operation, account)
	if err != nil {
		return ImportOutcome{}, err
	}
	defer release()

	message := googleImportDigestMessage(request.ExpectedIdentity, request.RefreshToken)
	digest, err := importer.digest(operation, account, message)
	wipe(message)
	if err != nil {
		return ImportOutcome{}, importFailure(operation, err)
	}
	existing, outcome, done, err := importer.admit(operation, account, request.Logical, request.ExpectedIdentity, ProviderGmail, GmailOAuth, digest)
	if err != nil || done {
		return outcome, err
	}

	// Go strings are immutable, so this copy and the ones derived from it (the
	// token request form, the credential document) cannot be wiped; only the
	// request bytes are.
	refreshToken := string(request.RefreshToken)
	token, err := importer.google.Refresh(operation, refreshToken)
	if err != nil {
		return ImportOutcome{}, googleCallFailure(ctx, err)
	}
	if token.refreshToken != "" {
		// Google may rotate the token; the refreshed one is what works.
		refreshToken = token.refreshToken
	}
	credential, err := importer.verifyGoogleToken(operation, ctx, token, refreshToken, request.ExpectedIdentity)
	if err != nil {
		return ImportOutcome{}, err
	}
	return importer.commitGoogleCredential(operation, account, request.Logical, request.ExpectedIdentity, credential, digest, existing)
}

// googleImportDigestMessage is the keyed-digest input that recognizes a
// repeated Google credential: the identity and the refresh token.
func googleImportDigestMessage(providerIdentity string, refreshToken []byte) []byte {
	message := make([]byte, 0, len("google")+len(providerIdentity)+len(refreshToken)+2)
	return append(append(append(append(append(message, "google"...), 0), providerIdentity...), 0), refreshToken...)
}

// verifyGoogleToken accepts a token response only for an unexpired Bearer
// access token that carries the Gmail mail scope and whose Gmail profile is
// the expected identity. caller is the request context (see googleCallFailure).
func (importer *ProviderImport) verifyGoogleToken(operation, caller context.Context, token googleToken, refreshToken, expectedIdentity string) (oauthCredential, error) {
	now := time.Now().UTC().Truncate(time.Second)
	expiresAt := token.expiresAt.UTC().Truncate(time.Second)
	if token.tokenType != "Bearer" || !validToken(token.accessToken) || !validToken(refreshToken) || !expiresAt.After(now) || !hasGmailMailScope(token.scope) {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	profile, err := importer.google.Profile(operation, token.accessToken)
	if err != nil {
		return oauthCredential{}, googleCallFailure(caller, err)
	}
	if normalized, ok := normalizeGoogleIdentity(profile.emailAddress); !ok || normalized != expectedIdentity {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	return oauthCredential{AccessToken: token.accessToken, RefreshToken: refreshToken, ExpiresAt: expiresAt}, nil
}

// commitGoogleCredential discovers the required mailboxes through a temporary
// session with the verified credential, then seals it as the mailbox-scoped
// provider_oauth_credential and commits a Desktop-client Gmail session.
func (importer *ProviderImport) commitGoogleCredential(operation context.Context, account identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string, credential oauthCredential, digest [32]byte, existing bool) (ImportOutcome, error) {
	catalog, err := importer.discoverGoogle(operation, account, providerIdentity, credential)
	if err != nil {
		return ImportOutcome{}, importDiscoveryFailure(operation, err)
	}
	selected, err := selectGoogleImportCatalog(catalog)
	if err != nil {
		return ImportOutcome{}, err
	}
	document, err := marshalGmailCredential(credential)
	if err != nil {
		return ImportOutcome{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	defer wipe(document)
	record := ProviderImportRecord{
		Account: account, Logical: logical, ProviderIdentity: providerIdentity, ProviderKind: ProviderGmail, Digest: digest,
		Session: SessionConfig{Account: account, Logical: logical, Provider: ProviderGmail, IMAPUsername: providerIdentity, SMTPUsername: providerIdentity, GoogleOAuthClient: GoogleOAuthClientDesktop},
		Catalog: selected,
	}
	return importer.commit(operation, record, existing, host.SecretKindProviderOAuthCredential, document)
}

// ImportIMAP verifies a generic IMAP/SMTP password with a temporary session
// login and mailbox discovery. The Node cannot prove mailbox ownership beyond
// successful authentication: the composing identity is the profile's explicit
// ProviderIdentity, exactly as for every generic profile.
func (importer *ProviderImport) ImportIMAP(ctx context.Context, account identity.AccountID, request IMAPImport) (ImportOutcome, error) {
	defer wipe(request.Password)
	if importer == nil || ctx == nil || account.IsZero() || request.Logical == (identity.LogicalMailboxID{}) || !validImportIdentity(request.ExpectedIdentity) {
		return ImportOutcome{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	if request.Profile.ProviderIdentity != request.ExpectedIdentity {
		return ImportOutcome{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	config, roles, err := validIMAPImport(account, request)
	if err != nil {
		return ImportOutcome{}, err
	}
	operation, cancel := context.WithTimeout(ctx, providerImportOperationTimeout)
	defer cancel()
	release, err := importer.acquire(operation, account)
	if err != nil {
		return ImportOutcome{}, err
	}
	defer release()
	// A password never replaces a Microsoft token in place, nor the reverse.
	if stored, found, err := importer.admitIdentity(operation, account, request.Logical, request.ExpectedIdentity, ProviderGeneric, GmailOAuth); err != nil {
		return ImportOutcome{}, err
	} else if found && stored.Session.usesMicrosoftOAuth() {
		return ImportOutcome{}, NewError(TagConflict, RetryNever, 0, nil).withDetail(DetailSignInMismatch)
	}

	message := imapImportDigestMessage(request, roles)
	digest, err := importer.digest(operation, account, message)
	wipe(message)
	if err != nil {
		return ImportOutcome{}, importFailure(operation, err)
	}
	existing, outcome, done, err := importer.admit(operation, account, request.Logical, request.ExpectedIdentity, ProviderGeneric, GmailOAuth, digest)
	if err != nil {
		return outcome, err
	}
	if done {
		if !existing || outcome.State != ImportStateUnchanged || importOutcomeHasRole(outcome, SpecialUseJunk) {
			return outcome, nil
		}
		// An account imported before the Node took a Junk role from the catalog
		// gains it on its next import: rediscover and commit the same credential.
		// Best effort: any failure keeps the unchanged outcome it had before.
		if upgraded, err := importer.commitIMAPCatalog(operation, account, request.Logical, request.ExpectedIdentity, request.Password, config, roles, digest, true, true); err == nil {
			return upgraded, nil
		}
		return outcome, nil
	}
	return importer.commitIMAPCatalog(operation, account, request.Logical, request.ExpectedIdentity, request.Password, config, roles, digest, existing, false)
}

// EnsureIMAPJunkRole gives a generic IMAP account that was imported without a Junk
// role the Junk mailbox its provider has, from the stored credential, so Node-run
// rules can move its mail to Junk. It runs once per Node start for accounts no device
// imports again. Gmail accounts, accounts that already have a Junk role and providers
// without a Junk mailbox are left unchanged (added == false, nil).
func (importer *ProviderImport) EnsureIMAPJunkRole(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (added bool, err error) {
	if importer == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) {
		return false, NewError(TagInvalid, RetryNever, 0, nil)
	}
	operation, cancel := context.WithTimeout(ctx, providerImportOperationTimeout)
	defer cancel()
	release, err := importer.acquire(operation, account)
	if err != nil {
		return false, err
	}
	defer release()
	stored, found, err := importer.repository.LoadProviderImport(operation, account, logical)
	if err != nil {
		return false, importFailure(operation, err)
	}
	// A Microsoft account took its Junk role at import, and holds no password.
	if !found || stored.ProviderKind != ProviderGeneric || stored.Session.Generic == nil || stored.Session.usesMicrosoftOAuth() || recordHasRole(stored, SpecialUseJunk) {
		return false, nil
	}
	ref, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderPassword)
	if err != nil {
		return false, NewError(TagInvalid, RetryNever, 0, nil)
	}
	password, err := importer.secrets.Get(operation, ref)
	defer wipe(password)
	if err != nil {
		return false, importFailure(operation, err)
	}
	roles := append([]ProviderMailboxDescriptor(nil), stored.Catalog.Mailboxes...)
	_, err = importer.commitIMAPCatalog(operation, account, logical, stored.ProviderIdentity, password, copySessionConfig(stored.Session), roles, stored.Digest, true, true)
	if errors.Is(err, errNoJunkMailbox) {
		return false, nil
	}
	return err == nil, err
}

// errNoJunkMailbox: a Junk-only commit found no Junk mailbox at the provider.
var errNoJunkMailbox = errors.New("provider has no junk mailbox")

func recordHasRole(record ProviderImportRecord, role SpecialUse) bool {
	for _, mailbox := range record.Catalog.Mailboxes {
		if mailbox.SpecialUse == role {
			return true
		}
	}
	return false
}

// commitIMAPCatalog discovers the account's mailboxes and commits the import with
// the requested role paths plus the Junk mailbox the catalog names. junkOnly
// commits only when that adds a Junk mailbox.
func (importer *ProviderImport) commitIMAPCatalog(operation context.Context, account identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string, password []byte, config SessionConfig, roles []ProviderMailboxDescriptor, digest [32]byte, existing, junkOnly bool) (ImportOutcome, error) {
	catalog, err := importer.discoverGeneric(operation, copySessionConfig(config), password)
	if err != nil {
		return ImportOutcome{}, importDiscoveryFailure(operation, err)
	}
	selected, found, err := IMAPImportCatalog(catalog, roles)
	if err != nil {
		return ImportOutcome{}, err
	}
	if !found && junkOnly {
		return ImportOutcome{}, errNoJunkMailbox
	}
	// A Junk-only upgrade reuses a credential that was already proven.
	if importer.probeSMTP != nil && !junkOnly {
		if err := importer.probeSMTP(operation, copySessionConfig(config), password); err != nil {
			return ImportOutcome{}, importSMTPProbeFailure(operation, err)
		}
	}
	document := append([]byte(nil), password...)
	defer wipe(document)
	record := ProviderImportRecord{Account: account, Logical: logical, ProviderIdentity: providerIdentity, ProviderKind: ProviderGeneric, Digest: digest, Session: config, Catalog: selected}
	return importer.commit(operation, record, existing, host.SecretKindProviderPassword, document)
}

// IMAPImportCatalog is the role catalog a generic import commits from a discovered
// catalog: the requested role paths, plus the provider's Junk mailbox when it has
// one (hasJunk).
func IMAPImportCatalog(discovered MailboxCatalog, roles []ProviderMailboxDescriptor) (selected MailboxCatalog, hasJunk bool, err error) {
	selected, err = selectIMAPImportCatalog(discovered, roles)
	if err != nil {
		return MailboxCatalog{}, false, err
	}
	if junk, found := imapJunkMailbox(discovered, roles); found {
		selected.Mailboxes = append(selected.Mailboxes, junk)
		return selected, true, nil
	}
	return selected, false, nil
}

func importOutcomeHasRole(outcome ImportOutcome, role SpecialUse) bool {
	for _, mailbox := range outcome.Mailboxes {
		if mailbox.Role == string(role) {
			return true
		}
	}
	return false
}

// imapJunkMailbox picks the account's Junk mailbox from the discovered catalog
// (folders.JunkMailbox), so Node-run rules (Move to Junk, Block) have a destination.
func imapJunkMailbox(catalog MailboxCatalog, roles []ProviderMailboxDescriptor) (ProviderMailboxDescriptor, bool) {
	return folders.JunkMailbox(catalog.Mailboxes, roles)
}

// Remove leaves Node mode for one provider account: it verifies the stored
// identity, disables the configuration, stops its runtime workers, deletes the
// mailbox-scoped secrets and finally erases the account's durable rows. Every
// refusal (absence, a different identity) happens in DisableProviderImport
// before its first write; later steps never refuse, and a failed step is
// completed by calling Remove again.
func (importer *ProviderImport) Remove(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string) (bool, error) {
	if importer == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || !validImportIdentity(providerIdentity) {
		return false, NewError(TagInvalid, RetryNever, 0, nil)
	}
	operation, cancel := context.WithTimeout(ctx, providerImportOperationTimeout)
	defer cancel()
	release, err := importer.acquire(operation, account)
	if err != nil {
		return false, err
	}
	defer release()
	found, err := importer.repository.DisableProviderImport(operation, account, logical, providerIdentity)
	if err != nil {
		return false, importFailure(operation, err)
	}
	if !found {
		return false, nil
	}
	if err := importer.reconfigurer.Reconfigure(operation, account); err != nil {
		return false, importFailure(operation, err)
	}
	for _, kind := range []host.SecretKind{host.SecretKindProviderOAuthCredential, host.SecretKindProviderPassword, host.SecretKindDraftContentKey} {
		ref, err := host.NewMailboxSecretRef(account, logical, kind)
		if err != nil {
			return false, NewError(TagInvalid, RetryNever, 0, nil)
		}
		if err := importer.secrets.Delete(operation, ref); err != nil && !errors.Is(err, host.ErrSecretNotFound) {
			return false, importFailure(operation, err)
		}
	}
	removed, err := importer.repository.RemoveProviderImport(operation, account, logical, providerIdentity)
	if err != nil {
		return false, importFailure(operation, err)
	}
	return removed, nil
}

// admit settles everything decidable without the network: an exact repeat is
// unchanged, a logical mailbox bound to another identity or an identity bound
// to another logical mailbox conflicts.
func (importer *ProviderImport) admit(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string, kind ProviderKind, auth GmailAuthentication, digest [32]byte) (existing bool, outcome ImportOutcome, done bool, err error) {
	stored, found, err := importer.admitIdentity(ctx, account, logical, providerIdentity, kind, auth)
	if err != nil {
		return found, ImportOutcome{}, true, err
	}
	if found {
		if subtle.ConstantTimeCompare(stored.Digest[:], digest[:]) != 1 {
			return true, ImportOutcome{}, false, nil
		}
		// An identical credential is unchanged without a commit. Its mailboxes
		// are not rediscovered here: optional role changes made at the provider
		// since the import apply on the next credential replace. The one
		// exception is a generic account without a Junk role: ImportIMAP (and
		// EnsureIMAPJunkRole at Node start) rediscovers it to add one. The
		// repository applies a discovered catalog's optional roles whenever a
		// commit does run. A repeat may follow a commit whose runtime
		// reconfiguration failed.
		// As after a commit: the import stands, and the runtime retries a reload that failed.
		if err := importer.reconfigurer.Reconfigure(ctx, account); err != nil {
			slog.Warn("provider import unchanged; the runtime reload failed and is retried", "error_class", fmt.Sprintf("%T", err))
		}
		return true, ImportOutcome{State: ImportStateUnchanged, ProviderIdentity: providerIdentity, Mailboxes: append([]GoogleDiscoveredMailbox(nil), stored.Mailboxes...)}, true, nil
	}
	return false, ImportOutcome{}, false, nil
}

// admitIdentity is the credential-independent part of admit: a logical
// mailbox bound to another identity, kind or Gmail sign-in, or an identity
// bound to another logical mailbox, conflicts. The one change of sign-in
// taken in place is a Gmail account signed in with Google moving to an app
// password (issue #50: Gmail mail signs in with an app password, so an
// account the Node holds with Google sign-in switches without being removed);
// an app password never becomes Google sign-in in place. found reports the
// logical mailbox's import.
func (importer *ProviderImport) admitIdentity(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string, kind ProviderKind, auth GmailAuthentication) (stored ProviderImportRecord, found bool, err error) {
	stored, found, err = importer.repository.LoadProviderImport(ctx, account, logical)
	if err != nil {
		return ProviderImportRecord{}, false, importFailure(ctx, err)
	}
	if found {
		if stored.ProviderIdentity != providerIdentity || stored.ProviderKind != kind {
			return ProviderImportRecord{}, true, NewError(TagConflict, RetryNever, 0, nil)
		}
		if stored.Session.GmailAuthentication != auth && !switchesToGmailAppPassword(stored.Session.GmailAuthentication, kind, auth) {
			return ProviderImportRecord{}, true, NewError(TagConflict, RetryNever, 0, nil).withDetail(DetailSignInMismatch)
		}
		return stored, true, nil
	}
	// The repository compares Gmail addresses canonically (see
	// CanonicalGmailIdentity), so a dotted or +tagged variant of an imported
	// Gmail address is the same account.
	other, otherFound, err := importer.repository.LookupProviderImportByIdentity(ctx, account, providerIdentity)
	if err != nil {
		return ProviderImportRecord{}, false, importFailure(ctx, err)
	}
	if otherFound && other.Logical != logical {
		conflict := NewError(TagConflict, RetryNever, 0, nil)
		if other.ProviderKind == ProviderGmail && kind == ProviderGmail && other.Session.GmailAuthentication != auth {
			conflict = conflict.withDetail(DetailSignInMismatch)
		}
		return ProviderImportRecord{}, false, conflict
	}
	return ProviderImportRecord{}, false, nil
}

// switchesToGmailAppPassword is the sign-in change admitIdentity takes in
// place: a Gmail account held with Google sign-in, imported again with an app
// password.
func switchesToGmailAppPassword(stored GmailAuthentication, kind ProviderKind, requested GmailAuthentication) bool {
	return kind == ProviderGmail && stored == GmailOAuth && requested == GmailAppPassword
}

// commit seals the credential and commits the import. When the commit fails,
// the durable import decides: a credential whose digest did not commit is
// deleted (or the replaced credential restored) only when this call wrote it.
func (importer *ProviderImport) commit(ctx context.Context, record ProviderImportRecord, existing bool, kind host.SecretKind, document []byte) (ImportOutcome, error) {
	if err := ctx.Err(); err != nil {
		return ImportOutcome{}, importFailure(ctx, err)
	}
	meta, ok := record.CredentialMetadata()
	if !ok {
		return ImportOutcome{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	meta.ImportedBy = CredentialImporterFrom(ctx)
	record.Credential = meta
	if !existing {
		if err := importer.repository.ReserveProviderImport(ctx, record.Account, record.Logical); err != nil {
			return ImportOutcome{}, importFailure(ctx, err)
		}
	}
	ref, err := host.NewMailboxSecretRef(record.Account, record.Logical, kind)
	if err != nil {
		return ImportOutcome{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	if replay, ok := ctx.Value(authorizationReplayContextKey{}).([32]byte); ok {
		record.AuthorizationReplay = replay
	}
	// A running session's refresh persists only over the credential it read;
	// holding its write lane from seal to commit keeps it from overwriting
	// this replacement before reconfiguration reopens the session.
	release, err := acquireCredentialWrite(ctx, ref)
	if err != nil {
		return ImportOutcome{}, importFailure(ctx, err)
	}
	state, mailboxes, err := importer.sealAndCommit(ctx, record, ref, document)
	release()
	if err != nil {
		return ImportOutcome{}, err
	}
	// The commit landed: the account is on the Node, with its credential, and is listed. A reload that fails now
	// is not the import's failure. Answering it as one told the device the hand-over had failed while the Node
	// held the account, and the device's retry of an authorization-code import then redeemed a spent code and
	// was told to sign in again (NL-2). The runtime retries its own reload until it succeeds.
	if err := importer.reconfigurer.Reconfigure(ctx, record.Account); err != nil {
		slog.Warn("provider import committed; the runtime reload failed and is retried", "error_class", fmt.Sprintf("%T", err))
	}
	return ImportOutcome{State: state, ProviderIdentity: record.ProviderIdentity, Mailboxes: append([]GoogleDiscoveredMailbox(nil), mailboxes...)}, nil
}

func (importer *ProviderImport) sealAndCommit(ctx context.Context, record ProviderImportRecord, ref host.SecretRef, document []byte) (string, []GoogleDiscoveredMailbox, error) {
	previous, err := importer.secrets.Get(ctx, ref)
	hadPrevious := err == nil
	defer wipe(previous)
	if err != nil && !errors.Is(err, host.ErrSecretNotFound) {
		return "", nil, importFailure(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return "", nil, importFailure(ctx, err)
	}
	if err := importer.secrets.Put(ctx, ref, document); err != nil {
		return "", nil, importFailure(ctx, err)
	}
	state, mailboxes, err := importer.repository.CommitProviderImport(ctx, record)
	if err != nil {
		importer.settleUncommittedCredential(ctx, record, ref, previous, hadPrevious)
		return "", nil, importFailure(ctx, err)
	}
	return state, mailboxes, nil
}

func (importer *ProviderImport) settleUncommittedCredential(ctx context.Context, record ProviderImportRecord, ref host.SecretRef, previous []byte, hadPrevious bool) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), providerImportCleanupTimeout)
	defer cancel()
	stored, found, err := importer.repository.LoadProviderImport(cleanup, record.Account, record.Logical)
	if err != nil {
		return // uncertain: keep the sealed credential
	}
	if found && subtle.ConstantTimeCompare(stored.Digest[:], record.Digest[:]) == 1 {
		return // the commit landed
	}
	if hadPrevious {
		_ = importer.secrets.Put(cleanup, ref, previous)
		return
	}
	_ = importer.secrets.Delete(cleanup, ref)
}

func (importer *ProviderImport) acquire(ctx context.Context, account identity.AccountID) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, NewError(TagUnavailable, RetryNever, 0, err)
	}
	importer.lanesMu.Lock()
	lane := importer.lanes[account]
	if lane == nil {
		lane = make(chan struct{}, 1)
		lane <- struct{}{}
		importer.lanes[account] = lane
	}
	importer.lanesMu.Unlock()
	select {
	case <-ctx.Done():
		return nil, NewError(TagUnavailable, RetryNever, 0, ctx.Err())
	case <-lane:
		return func() { lane <- struct{}{} }, nil
	}
}

// selectGoogleImportCatalog is a Gmail account's role catalog: folders.GoogleRoles over a valid
// discovered catalog, a conflict when a required role is missing or shared.
func selectGoogleImportCatalog(catalog MailboxCatalog) (MailboxCatalog, error) {
	if err := catalog.Validate(); err != nil {
		return MailboxCatalog{}, err
	}
	selected, ok := folders.GoogleRoles(catalog.Mailboxes)
	if !ok {
		return MailboxCatalog{}, NewError(TagConflict, RetryNever, 0, nil)
	}
	return MailboxCatalog{Mailboxes: selected}, nil
}

var imapImportRoles = []struct {
	role     SpecialUse
	required bool
}{
	{SpecialUseInbox, true}, {SpecialUseSent, true}, {SpecialUseDrafts, true}, {SpecialUseTrash, true}, {SpecialUseArchive, false},
}

func validIMAPImport(account identity.AccountID, request IMAPImport) (SessionConfig, []ProviderMailboxDescriptor, error) {
	invalid := NewError(TagInvalid, RetryNever, 0, nil)
	if !validImportCredentialText(request.Username, maxIdentifierBytes) || len(request.Password) == 0 || !validToken(string(request.Password)) {
		return SessionConfig{}, nil, invalid
	}
	profile := request.Profile
	if profile.Authentication != AuthenticationPassword || !validImportHost(profile.IMAP.Host) || !validImportHost(profile.SMTP.Host) || len(profile.SyncMailboxIDs) != 0 ||
		(profile.IMAP.Security != TransportImplicitTLS && profile.IMAP.Security != TransportSTARTTLS) || (profile.SMTP.Security != TransportImplicitTLS && profile.SMTP.Security != TransportSTARTTLS) {
		return SessionConfig{}, nil, invalid
	}
	if len(request.Roles) > len(imapImportRoles) {
		return SessionConfig{}, nil, invalid
	}
	roles := make([]ProviderMailboxDescriptor, 0, len(imapImportRoles))
	paths := make(map[string]struct{})
	known := 0
	for _, candidate := range imapImportRoles {
		path, ok := request.Roles[candidate.role]
		if !ok {
			if candidate.required {
				return SessionConfig{}, nil, invalid
			}
			continue
		}
		known++
		if !bounded(path, maxIdentifierBytes, true) || strings.ContainsAny(path, "\r\n\x00") {
			return SessionConfig{}, nil, invalid
		}
		if _, duplicate := paths[path]; duplicate {
			return SessionConfig{}, nil, invalid
		}
		paths[path] = struct{}{}
		roles = append(roles, ProviderMailboxDescriptor{ID: path, Selectable: true, SpecialUse: candidate.role})
	}
	if known != len(request.Roles) || profile.Overrides.SentID != request.Roles[SpecialUseSent] || profile.Overrides.TrashID != request.Roles[SpecialUseTrash] {
		return SessionConfig{}, nil, invalid
	}
	config := SessionConfig{Account: account, Logical: request.Logical, Provider: ProviderGeneric, IMAPUsername: request.Username, SMTPUsername: request.Username, Generic: &profile}
	if err := ValidateSessionConfig(config); err != nil {
		return SessionConfig{}, nil, invalid
	}
	return copySessionConfig(config), roles, nil
}

func selectIMAPImportCatalog(catalog MailboxCatalog, roles []ProviderMailboxDescriptor) (MailboxCatalog, error) {
	if err := catalog.Validate(); err != nil {
		return MailboxCatalog{}, err
	}
	selectable := make(map[string]ProviderMailboxDescriptor, len(catalog.Mailboxes))
	for _, descriptor := range catalog.Mailboxes {
		if descriptor.Selectable {
			selectable[descriptor.ID] = descriptor
		}
	}
	selected := MailboxCatalog{Mailboxes: make([]ProviderMailboxDescriptor, 0, len(roles))}
	for _, role := range roles {
		descriptor, ok := selectable[role.ID]
		if !ok && strings.EqualFold(role.ID, "INBOX") {
			// RFC 3501 5.1: INBOX is case-insensitive; keep the server's spelling.
			for id, candidate := range selectable {
				if strings.EqualFold(id, "INBOX") {
					descriptor, ok = candidate, true
				}
			}
		}
		if !ok {
			// Name the role, never the path, so an operator can tell which of
			// the app's role paths the provider did not list.
			slog.Warn("sync node provider import role path not discovered", "role", string(role.SpecialUse))
			return MailboxCatalog{}, NewError(TagConflict, RetryNever, 0, nil)
		}
		selected.Mailboxes = append(selected.Mailboxes, ProviderMailboxDescriptor{ID: descriptor.ID, DisplayName: descriptor.DisplayName, Selectable: true, SpecialUse: role.SpecialUse})
	}
	return selected, nil
}

// imapImportDigestMessage length-prefixes every credential-bearing field, so
// changing the password, login, endpoints, policy or role paths is a replace.
func imapImportDigestMessage(request IMAPImport, roles []ProviderMailboxDescriptor) []byte {
	message := []byte("imap\x00")
	field := func(value string) {
		message = binary.BigEndian.AppendUint32(message, uint32(len(value)))
		message = append(message, value...)
	}
	profile := request.Profile
	field(request.ExpectedIdentity)
	field(request.Username)
	for _, endpoint := range []Endpoint{profile.IMAP, profile.SMTP} {
		field(endpoint.Host)
		message = binary.BigEndian.AppendUint16(message, endpoint.Port)
		field(string(endpoint.Security))
	}
	field(string(profile.Authentication))
	field(string(profile.SentPolicy))
	for _, role := range roles {
		field(string(role.SpecialUse))
		field(role.ID)
	}
	message = binary.BigEndian.AppendUint32(message, uint32(len(request.Password)))
	return append(message, request.Password...)
}

// discoverGenericMailboxCatalog logs in through a temporary generic session
// under a random logical mailbox and an in-memory secret store, so no durable
// state is written and the running owner is never displaced. password is the
// session's secret: a Microsoft session's is its credential document.
func discoverGenericMailboxCatalog(ctx context.Context, config SessionConfig, password []byte, opener GoogleSetupSessionOpener) (MailboxCatalog, error) {
	if opener == nil || config.Account.IsZero() || len(password) == 0 {
		return MailboxCatalog{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	logical, err := temporaryGoogleLogicalMailboxID()
	if err != nil {
		return MailboxCatalog{}, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	ref, err := host.NewMailboxSecretRef(config.Account, logical, secretKind(config))
	if err != nil {
		return MailboxCatalog{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	temporary := newTemporaryGoogleSecretStore(ref, password)
	defer temporary.Close()
	config.Logical = logical
	session, err := opener.Open(ctx, config, temporary)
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

// probeGenericSMTP connects to the account's SMTP endpoint (a generic
// profile's, or Gmail's for an app password) with its configured security,
// reads EHLO and authenticates with the imported password, then QUITs. No
// message is sent.
func probeGenericSMTP(ctx context.Context, config SessionConfig, password []byte) error {
	if (config.Generic == nil && config.Provider != ProviderGmail) || config.usesOAuthBearer() || len(password) == 0 {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	endpoint := profileFor(config).SMTP
	if endpoint.Security != TransportSTARTTLS && endpoint.Security != TransportImplicitTLS {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	_, err := smtpwire.Probe(ctx, smtpwire.Endpoint{Host: endpoint.Host, Port: endpoint.Port}, config.SMTPUsername, string(password), false, smtpwire.Options{
		DialContext: runtimeDialContext, TLSConfig: providerTLSConfig, Security: nodeSMTPSecurity(endpoint.Security),
	})
	return err
}

// importSMTPProbeFailure tags a failed SMTP probe. A refused password is
// authentication; a server that doesn't speak the configured security (a TLS
// or protocol failure, such as implicit TLS against a STARTTLS port) is an
// invalid setup; anything else is unavailable. Only the tag is logged.
func importSMTPProbeFailure(ctx context.Context, err error) error {
	tag := "other"
	switch {
	case errors.Is(err, smtpwire.ErrAuthentication), errors.Is(err, smtpwire.ErrClientAuthDisabled):
		tag = string(TagAuthentication)
	case errors.Is(err, smtpwire.ErrTLS):
		tag = string(TagTLS)
	case errors.Is(err, smtpwire.ErrProtocol), errors.Is(err, smtpwire.ErrResourceLimit):
		tag = string(TagProtocol)
	case errors.Is(err, smtpwire.ErrUnavailable):
		tag = string(TagUnavailable)
	}
	slog.Warn("sync node provider import smtp probe failed", "tag", tag, "timed_out", ctx.Err() != nil)
	if ctx.Err() != nil {
		return NewError(TagUnavailable, RetryNever, 0, ctx.Err()).withDetail(DetailTimeout)
	}
	switch tag {
	case string(TagAuthentication):
		return NewError(TagAuthentication, RetryNever, 0, nil)
	case string(TagTLS), string(TagProtocol):
		return NewError(TagInvalid, RetryNever, 0, nil)
	default:
		return NewError(TagUnavailable, RetryNever, 0, nil).withDetail(networkDetail(err))
	}
}

func copySessionConfig(config SessionConfig) SessionConfig {
	copied := config
	if config.Generic != nil {
		generic := *config.Generic
		if config.Generic.SyncMailboxIDs != nil {
			generic.SyncMailboxIDs = append([]string(nil), config.Generic.SyncMailboxIDs...)
		}
		copied.Generic = &generic
	}
	return copied
}

// validImportIdentity is the node-sync-v1 provider identity: a lower-case
// ASCII dot-atom addr-spec (clients punycode IDN domains before sending).
func validImportIdentity(value string) bool {
	if len(value) < 3 || len(value) > 320 {
		return false
	}
	local, domain, found := strings.Cut(value, "@")
	if !found || local == "" || !validImportHost(domain) {
		return false
	}
	for index := range len(local) {
		character := local[index]
		if !(character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || strings.IndexByte("!#$%&'*+/=?^_`{|}~.-", character) >= 0) {
			return false
		}
	}
	return true
}

// validImportHost accepts only a lower-case ASCII DNS name or IPv4 address:
// no upper case, underscore or IDN (clients punycode before sending).
func validImportHost(value string) bool {
	if value == "" || len(value) > 253 {
		return false
	}
	for index := range len(value) {
		character := value[index]
		alphanumeric := character >= 'a' && character <= 'z' || character >= '0' && character <= '9'
		if !alphanumeric && (index == 0 || index == len(value)-1 || character != '.' && character != '-') {
			return false
		}
	}
	return true
}

func validImportCredentialText(value string, maximum int) bool {
	return bounded(value, maximum, true) && !strings.ContainsAny(value, "\r\n\x00")
}

func importDiscoveryFailure(ctx context.Context, err error) error {
	// The reply collapses most failures into "unavailable"; the provider's closed tag
	// (tls, protocol, not_found, …) is logged so an operator can tell them apart.
	tag := "other"
	var providerErr *ProviderError
	if errors.As(err, &providerErr) {
		tag = string(providerErr.Tag)
	}
	slog.Warn("sync node provider import discovery failed", "tag", tag, "timed_out", ctx.Err() != nil)
	if ctx.Err() != nil {
		return NewError(TagUnavailable, RetryNever, 0, ctx.Err()).withDetail(DetailTimeout)
	}
	switch {
	case errors.Is(err, ErrAuthentication), errors.Is(err, ErrPermission):
		return NewError(TagAuthentication, RetryNever, 0, nil)
	case errors.Is(err, ErrResourceLimit):
		return NewError(TagResourceLimit, RetryNever, 0, nil)
	case errors.Is(err, ErrMailboxLimit):
		// The tenant's account cap, not the provider's: the client says so.
		return ErrMailboxLimit
	case errors.Is(err, ErrInvalid):
		return NewError(TagInvalid, RetryNever, 0, nil)
	default:
		return providerFailureKept(err)
	}
}

// providerFailureKept is the unavailable answer for a provider failure. It
// keeps, as its detail, what the app may be told: a TLS, protocol or
// rate-limit failure, or why the connection failed. Nothing names a host or a
// credential.
func providerFailureKept(err error) error {
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) {
		return NewError(TagUnavailable, RetryNever, 0, nil)
	}
	detail := providerErr.Detail
	switch providerErr.Tag {
	case TagTLS:
		detail = DetailTLS
	case TagProtocol:
		detail = DetailProtocol
	case TagRateLimited:
		detail = DetailRateLimited
	}
	return NewError(TagUnavailable, RetryNever, 0, nil).withDetail(detail)
}

// importFailure is the complete error vocabulary of import and removal:
// callers never infer database or secret-store details.
func importFailure(ctx context.Context, err error) error {
	if ctx != nil && ctx.Err() != nil {
		return NewError(TagUnavailable, RetryNever, 0, ctx.Err()).withDetail(DetailTimeout)
	}
	switch {
	case errors.Is(err, context.Canceled):
		return NewError(TagUnavailable, RetryNever, 0, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return NewError(TagUnavailable, RetryNever, 0, context.DeadlineExceeded)
	case errors.Is(err, ErrAuthentication), errors.Is(err, ErrPermission):
		return NewError(TagAuthentication, RetryNever, 0, nil)
	case errors.Is(err, ErrConflict), errors.Is(err, ErrNotFound):
		return NewError(TagConflict, RetryNever, 0, nil)
	case errors.Is(err, ErrResourceLimit):
		return NewError(TagResourceLimit, RetryNever, 0, nil)
	case errors.Is(err, ErrMailboxLimit):
		// The tenant's account cap, not the provider's: the client says so.
		return ErrMailboxLimit
	case errors.Is(err, ErrInvalid):
		return NewError(TagInvalid, RetryNever, 0, nil)
	default:
		return providerFailureKept(err)
	}
}

const (
	redactedGoogleTokenImport = "provider.GoogleTokenImport{redacted}"
	redactedIMAPImport        = "provider.IMAPImport{redacted}"
)

// String, GoString, Format and LogValue return one fixed form, so no fmt
// verb or slog handler can reveal an identity, credential or mailbox path.
func (GoogleTokenImport) String() string   { return redactedGoogleTokenImport }
func (GoogleTokenImport) GoString() string { return redactedGoogleTokenImport }
func (GoogleTokenImport) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, redactedGoogleTokenImport)
}
func (GoogleTokenImport) LogValue() slog.Value { return slog.StringValue(redactedGoogleTokenImport) }

func (IMAPImport) String() string   { return redactedIMAPImport }
func (IMAPImport) GoString() string { return redactedIMAPImport }
func (IMAPImport) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, redactedIMAPImport)
}
func (IMAPImport) LogValue() slog.Value { return slog.StringValue(redactedIMAPImport) }

var (
	_ fmt.Formatter  = GoogleTokenImport{}
	_ slog.LogValuer = GoogleTokenImport{}
	_ fmt.Formatter  = IMAPImport{}
	_ slog.LogValuer = IMAPImport{}
)
