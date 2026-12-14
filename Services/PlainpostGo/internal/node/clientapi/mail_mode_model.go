package clientapi

import (
	"context"
	"fmt"
	"io"
	"log/slog"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The node-sync-v1 mail-mode vocabulary is an additive sibling of the legacy
// single-account families. Legacy routes keep projecting the primary account;
// these families list, import, remove and mirror every provider account of the
// authenticated Plainpost account. The account always comes from the verified
// session principal, never from JSON.

// MailCapabilities is node-sync.mail-capabilities.v1. Its wire form carries
// version "1"; decoders reject every other version, so a decoded value always
// describes version 1 even though the Go value has no version field.
//
// MailboxLimit is the most provider accounts the tenant may hold
// (PLAINPOST_NODE_MAILBOXES_PER_TENANT), so an app refused with
// mailbox_limit_reached can say the number; zero, omitted on the wire, is no
// cap.
type MailCapabilities struct {
	GoogleImport, IMAPImport, MirrorCoordinates, MultiAccount bool
	MailboxLimit                                              int
}

type MailAccountState string

const (
	MailAccountReady                  MailAccountState = "ready"
	MailAccountDegraded               MailAccountState = "degraded"
	MailAccountAuthenticationRequired MailAccountState = "authentication_required"
)

// MailAccount is one provider account, which is exactly one logical mailbox.
// Non-null assignment logical mailbox IDs always name the account itself.
type MailAccount struct {
	Assignments      []DiscoveredMailbox
	LogicalMailboxID identity.LogicalMailboxID
	ProviderIdentity string
	Primary          bool   // the account legacy routes project
	ProviderKind     string // "gmail" | "generic"
	State            MailAccountState
	// Reason, optional, says why a degraded or authentication_required
	// account is not ready, in the problem reason vocabulary.
	Reason ProblemReason
}

// MailPrimaryState says whether the primary account (the one legacy routes
// project) is in the list.
type MailPrimaryState string

const (
	// MailPrimaryAvailable: exactly one listed account is primary.
	MailPrimaryAvailable MailPrimaryState = "available"
	// MailPrimaryUnavailable: a primary account exists but the family cannot
	// represent it, so it is omitted and no listed account is primary.
	MailPrimaryUnavailable MailPrimaryState = "unavailable"
	// MailPrimaryNone: the Plainpost account has no provider accounts.
	MailPrimaryNone MailPrimaryState = "none"
)

// MailAccountsResult is node-sync.mail-accounts-result.v1: unique logical
// mailboxes and identities. PrimaryState is available exactly when one listed
// account is primary; none requires an empty list.
//
// Removed and Unavailable name accounts without describing them, each sorted by
// logical mailbox bytes, and no logical mailbox is named twice in the catalog.
// Removed: accounts that were removed from the Node; a device may let go of
// its copy. Unavailable: accounts the Node holds but cannot describe in this
// family (or does not serve now); a device keeps its copy. An account in none
// of the three is unknown to this answer, which is no reason to remove it: a
// Node before these members left such accounts out.
type MailAccountsResult struct {
	Accounts     []MailAccount
	PrimaryState MailPrimaryState
	Removed      []identity.LogicalMailboxID
	Unavailable  []identity.LogicalMailboxID
}

// MailDeltaPage is node-sync.mail-delta-page.v1, the all-account delta page.
// WaitingAccounts, sorted by logical mailbox bytes, are configured accounts
// whose first import is incomplete: they are outside the page scope and
// contribute no change. When one completes, the scope changes: a client that
// reads ResetAccounts is told to snapshot that account alone, and for any other
// the cursor becomes stale for every account, so ready accounts' changes since
// the cursor are not delivered through it. Its lossless recovery: bootstrap a
// fresh delta cursor, then snapshot every listed account that is not waiting,
// then continue from the fresh cursor (replayed upserts are idempotent).
type MailDeltaPage struct {
	Changes         []Change
	NextCursor      string
	Revision        string
	WaitingAccounts []identity.LogicalMailboxID
	// ResetAccounts, sorted by logical mailbox bytes, are the accounts whose own scope changed since the cursor
	// (issue #84, NA-1): one that joined the cursor's scope, one whose folders changed, one removed and added again.
	// The page leaves out their changes and the device snapshots each again on its own, while the cursor goes on for
	// every other account. Only a client that names delta_account_reset.v1 is sent it (any other is told
	// stale_cursor, as before); empty is left out on the wire. None is waiting.
	ResetAccounts []identity.LogicalMailboxID
	// TrustHeadChanged says a held request answered early because the
	// Node's trust head moved (§4.3): the client syncs the chain. Only a
	// Node that orders its account's trust sets it; it is omitted when false.
	TrustHeadChanged bool
}

// GoogleTokenImportRequest carries a Google refresh token. It never formats or
// logs its fields; see the redaction methods below.
type GoogleTokenImportRequest struct {
	ExpectedProviderIdentity string
	LogicalMailboxID         identity.LogicalMailboxID
	RefreshToken             string
}

// GoogleProviderCapabilities is node-sync.google-provider-capabilities.v1,
// served by GET /v1/mail/providers/google/capabilities. It is a family of its
// own because node-sync.mail-capabilities.v1 is closed: deployed decoders
// reject unknown members. GoogleAuthorize is true only when the Node's
// Desktop-app OAuth client and its secret are configured: the same client the
// calendar Google availability advertises (PLAINPOST_NODE_GOOGLE_CALENDAR_
// OAUTH_*), whose client ID is the one a client signs in with. This family
// deliberately does not publish the client ID a second time.
type GoogleProviderCapabilities struct {
	GoogleAuthorize bool
}

// GoogleAuthorizeRequest carries a single-use Google authorization code that
// a client obtained with a PKCE sign-in against the Node's Desktop-app client
// and an RFC 8252 loopback redirect. The Node redeems it with its own client
// secret. It never formats or logs its fields; see the redaction methods below.
type GoogleAuthorizeRequest struct {
	AuthorizationCode        string
	CodeVerifier             string
	ExpectedProviderIdentity string
	LogicalMailboxID         identity.LogicalMailboxID
	RedirectURI              string
}

// MicrosoftProviderCapabilities is node-sync.microsoft-provider-capabilities.v1,
// served by GET /v1/mail/providers/microsoft/capabilities. Authorize is true
// only when this Node's own Microsoft client is configured; ClientID is then the
// client an app signs in against. Scopes is what it asks consent for.
type MicrosoftProviderCapabilities struct {
	Authorize bool
	ClientID  string
	Scopes    []string
}

// MicrosoftAuthorizeRequest carries a single-use Microsoft authorization code
// that a client obtained with a PKCE sign-in against the Node's client. The Node
// redeems it. It never formats or logs its fields; see the redaction methods
// below.
type MicrosoftAuthorizeRequest struct {
	AuthorizationCode        string
	CodeVerifier             string
	ExpectedProviderIdentity string
	LogicalMailboxID         identity.LogicalMailboxID
	RedirectURI              string
}

type MailEndpoint struct {
	Host     string
	Port     uint16
	Security string // "implicit_tls" | "starttls"
}

// MailboxRolePaths names distinct provider mailbox paths; Archive is optional
// and omitted from the wire when nil.
type MailboxRolePaths struct {
	Archive                    *string
	Drafts, Inbox, Sent, Trash string
}

// IMAPProviderImportRequest carries a generic IMAP/SMTP password. It never
// formats or logs its fields; see the redaction methods below.
type IMAPProviderImportRequest struct {
	ExpectedProviderIdentity string
	IMAP, SMTP               MailEndpoint
	LogicalMailboxID         identity.LogicalMailboxID
	Password, Username       string
	Roles                    MailboxRolePaths
}

// GmailPasswordImportRequest moves a Gmail (or Google Workspace) account to
// the Node with a Google app password: 16 lower-case letters, which the app
// sends without spaces and the Node also accepts in Google's groups of four.
// It never formats or logs its fields; see the redaction methods below.
type GmailPasswordImportRequest struct {
	ExpectedProviderIdentity string
	LogicalMailboxID         identity.LogicalMailboxID
	Password                 string
	Roles                    MailboxRolePaths
}

type ProviderImportState string

const (
	ProviderImportCreated   ProviderImportState = "created"
	ProviderImportUnchanged ProviderImportState = "unchanged"
	ProviderImportReplaced  ProviderImportState = "replaced"
)

type ProviderImportResult struct {
	Assignments      []DiscoveredMailbox
	LogicalMailboxID identity.LogicalMailboxID
	ProviderIdentity string
	State            ProviderImportState
}

type ProviderRemoveRequest struct {
	ExpectedProviderIdentity string
	LogicalMailboxID         identity.LogicalMailboxID
}

type ProviderRemoveResult struct {
	LogicalMailboxID identity.LogicalMailboxID
	State            string // "removed" | "absent"
}

type AccountSnapshotRequest struct {
	After            string
	Limit            uint16
	LogicalMailboxID identity.LogicalMailboxID
}

// MirrorCoordinatesRequest names 1...200 message IDs sorted by UTF-8 bytes.
type MirrorCoordinatesRequest struct{ MessageIDs []string }

// MirrorMembership is a provider coordinate sent only to authenticated,
// trusted devices of the same account (spec Amendment 3). Memberships of one
// record sort by logical mailbox bytes, then mailbox path bytes.
type MirrorMembership struct {
	Flags            []string
	LogicalMailboxID identity.LogicalMailboxID
	MailboxPath      string
	UID, UIDValidity uint32
}

// MirrorCoordinate is one known message; records sort by message ID bytes.
type MirrorCoordinate struct {
	Memberships  []MirrorMembership
	MessageID    string
	RFCMessageID *string
}

type MirrorCoordinatesResult struct{ Records []MirrorCoordinate }

// MailModeService is an optional HTTPService capability (type-asserted like ProviderSyncService).
type MailModeService interface {
	MailCapabilities(context.Context, sessionauth.Principal) (MailCapabilities, error)
	MailAccounts(context.Context, sessionauth.Principal) (MailAccountsResult, error)
	ImportGoogleToken(context.Context, sessionauth.Principal, GoogleTokenImportRequest) (ProviderImportResult, error)
	GoogleProviderCapabilities(context.Context, sessionauth.Principal) (GoogleProviderCapabilities, error)
	AuthorizeGoogleProvider(context.Context, sessionauth.Principal, GoogleAuthorizeRequest) (ProviderImportResult, error)
	ImportIMAPProvider(context.Context, sessionauth.Principal, IMAPProviderImportRequest) (ProviderImportResult, error)
	ImportGmailAppPassword(context.Context, sessionauth.Principal, GmailPasswordImportRequest) (ProviderImportResult, error)
	MicrosoftProviderCapabilities(context.Context, sessionauth.Principal) (MicrosoftProviderCapabilities, error)
	AuthorizeMicrosoftProvider(context.Context, sessionauth.Principal, MicrosoftAuthorizeRequest) (ProviderImportResult, error)
	RemoveProvider(context.Context, sessionauth.Principal, ProviderRemoveRequest) (ProviderRemoveResult, error)
	MirrorCoordinates(context.Context, sessionauth.Principal, MirrorCoordinatesRequest) (MirrorCoordinatesResult, error)
	AccountSnapshot(context.Context, sessionauth.Principal, AccountSnapshotRequest) (SnapshotPage, error) // existing snapshot-page family
	AllAccountDeltas(context.Context, sessionauth.Principal, DeltaRequest) (MailDeltaPage, error)         // existing delta request, every account
}

const (
	redactedGoogleTokenImportRequest  = "clientapi.GoogleTokenImportRequest{redacted}"
	redactedIMAPProviderImportRequest = "clientapi.IMAPProviderImportRequest{redacted}"
	redactedGoogleAuthorizeRequest    = "clientapi.GoogleAuthorizeRequest{redacted}"
	redactedMicrosoftAuthorizeRequest = "clientapi.MicrosoftAuthorizeRequest{redacted}"
	redactedGmailPasswordImport       = "clientapi.GmailPasswordImportRequest{redacted}"
)

func (GmailPasswordImportRequest) String() string   { return redactedGmailPasswordImport }
func (GmailPasswordImportRequest) GoString() string { return redactedGmailPasswordImport }
func (GmailPasswordImportRequest) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, redactedGmailPasswordImport)
}
func (GmailPasswordImportRequest) LogValue() slog.Value {
	return slog.StringValue(redactedGmailPasswordImport)
}

// String, GoString, Format and LogValue all return the same fixed form, so no
// fmt verb, %#v, or slog handler can reveal the identity, token or mailbox.
func (GoogleTokenImportRequest) String() string   { return redactedGoogleTokenImportRequest }
func (GoogleTokenImportRequest) GoString() string { return redactedGoogleTokenImportRequest }
func (GoogleTokenImportRequest) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, redactedGoogleTokenImportRequest)
}
func (GoogleTokenImportRequest) LogValue() slog.Value {
	return slog.StringValue(redactedGoogleTokenImportRequest)
}

func (IMAPProviderImportRequest) String() string   { return redactedIMAPProviderImportRequest }
func (IMAPProviderImportRequest) GoString() string { return redactedIMAPProviderImportRequest }
func (IMAPProviderImportRequest) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, redactedIMAPProviderImportRequest)
}
func (IMAPProviderImportRequest) LogValue() slog.Value {
	return slog.StringValue(redactedIMAPProviderImportRequest)
}

func (MicrosoftAuthorizeRequest) String() string   { return redactedMicrosoftAuthorizeRequest }
func (MicrosoftAuthorizeRequest) GoString() string { return redactedMicrosoftAuthorizeRequest }
func (MicrosoftAuthorizeRequest) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, redactedMicrosoftAuthorizeRequest)
}
func (MicrosoftAuthorizeRequest) LogValue() slog.Value {
	return slog.StringValue(redactedMicrosoftAuthorizeRequest)
}

func (GoogleAuthorizeRequest) String() string   { return redactedGoogleAuthorizeRequest }
func (GoogleAuthorizeRequest) GoString() string { return redactedGoogleAuthorizeRequest }
func (GoogleAuthorizeRequest) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, redactedGoogleAuthorizeRequest)
}
func (GoogleAuthorizeRequest) LogValue() slog.Value {
	return slog.StringValue(redactedGoogleAuthorizeRequest)
}

var (
	_ fmt.Stringer   = MicrosoftAuthorizeRequest{}
	_ fmt.GoStringer = MicrosoftAuthorizeRequest{}
	_ fmt.Formatter  = MicrosoftAuthorizeRequest{}
	_ slog.LogValuer = MicrosoftAuthorizeRequest{}
	_ fmt.Stringer   = GoogleAuthorizeRequest{}
	_ fmt.GoStringer = GoogleAuthorizeRequest{}
	_ fmt.Formatter  = GoogleAuthorizeRequest{}
	_ slog.LogValuer = GoogleAuthorizeRequest{}
	_ fmt.Stringer   = GoogleTokenImportRequest{}
	_ fmt.GoStringer = GoogleTokenImportRequest{}
	_ fmt.Formatter  = GoogleTokenImportRequest{}
	_ slog.LogValuer = GoogleTokenImportRequest{}
	_ fmt.Stringer   = IMAPProviderImportRequest{}
	_ fmt.GoStringer = IMAPProviderImportRequest{}
	_ fmt.Formatter  = IMAPProviderImportRequest{}
	_ slog.LogValuer = IMAPProviderImportRequest{}
	_ fmt.Stringer   = GmailPasswordImportRequest{}
	_ fmt.GoStringer = GmailPasswordImportRequest{}
	_ fmt.Formatter  = GmailPasswordImportRequest{}
	_ slog.LogValuer = GmailPasswordImportRequest{}
)
