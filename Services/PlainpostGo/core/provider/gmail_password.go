package provider

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// gmailAppPasswordLetters is the length of a Google app password: Google
// shows 16 lower-case letters in four groups of four.
const gmailAppPasswordLetters = 16

// GmailPasswordImport is request-local. The importer wipes Password before it
// returns; the value never formats or logs.
type GmailPasswordImport struct {
	Logical          identity.LogicalMailboxID
	ExpectedIdentity string
	Password         []byte                // wiped before return; spaces are stripped
	Roles            map[SpecialUse]string // inbox, sent, drafts, trash required; archive optional
}

// gmailPasswordRoles are the role paths the app may name; the first four are
// required. Gmail has no \Archive mailbox: an archive path names All Mail.
var gmailPasswordRoles = []struct {
	role     SpecialUse
	required bool
}{
	{SpecialUseInbox, true}, {SpecialUseSent, true}, {SpecialUseDrafts, true}, {SpecialUseTrash, true}, {SpecialUseArchive, false},
}

// ImportGmailAppPassword moves a Gmail (or Google Workspace) account to the
// Node with a Google app password. The account keeps provider kind gmail with
// GmailAuthentication app_password: it signs in with IMAP LOGIN on
// imap.gmail.com:993 and SMTP AUTH PLAIN on smtp.gmail.com:587 (STARTTLS),
// and needs no Google OAuth client, so a Node with Gmail OAuth off takes it.
//
// A Gmail account the Node holds with Google sign-in switches to the app
// password in place: the same logical mailbox, identity and required role
// mailboxes, a replaced import, and its Google token forgotten. The reverse,
// and an app password for an account on another logical mailbox, still
// conflict with DetailSignInMismatch.
//
// The identity is proven only by the login: any address whose IMAP login on
// imap.gmail.com succeeds is accepted (a Workspace domain included). Mailboxes
// are discovered through a temporary session; the app's role paths must name
// the mailboxes Gmail flags for those roles. Only then is the password sealed
// in the tenant secret store (provider_password) and the import committed.
func (importer *ProviderImport) ImportGmailAppPassword(ctx context.Context, account identity.AccountID, request GmailPasswordImport) (ImportOutcome, error) {
	defer wipe(request.Password)
	if importer == nil || ctx == nil || account.IsZero() || request.Logical == (identity.LogicalMailboxID{}) || !validImportIdentity(request.ExpectedIdentity) {
		return ImportOutcome{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	password, ok := normalizeGmailAppPassword(request.Password)
	if !ok {
		return ImportOutcome{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	defer wipe(password)
	roles, err := validGmailPasswordRoles(request.Roles)
	if err != nil {
		return ImportOutcome{}, err
	}
	config := SessionConfig{Account: account, Logical: request.Logical, Provider: ProviderGmail, IMAPUsername: request.ExpectedIdentity, SMTPUsername: request.ExpectedIdentity, GmailAuthentication: GmailAppPassword}
	if err := ValidateSessionConfig(config); err != nil {
		return ImportOutcome{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	operation, cancel := context.WithTimeout(ctx, providerImportOperationTimeout)
	defer cancel()
	release, err := importer.acquire(operation, account)
	if err != nil {
		return ImportOutcome{}, err
	}
	defer release()

	message := gmailPasswordDigestMessage(request.ExpectedIdentity, roles, password)
	digest, err := importer.digest(operation, account, message)
	wipe(message)
	if err != nil {
		return ImportOutcome{}, importFailure(operation, err)
	}
	existing, outcome, done, err := importer.admit(operation, account, request.Logical, request.ExpectedIdentity, ProviderGmail, GmailAppPassword, digest)
	if err != nil || done {
		return outcome, err
	}
	catalog, err := importer.discoverGeneric(operation, copySessionConfig(config), password)
	if err != nil {
		return ImportOutcome{}, importDiscoveryFailure(operation, err)
	}
	selected, err := selectGmailPasswordCatalog(catalog, roles)
	if err != nil {
		return ImportOutcome{}, err
	}
	if importer.probeSMTP != nil {
		if err := importer.probeSMTP(operation, copySessionConfig(config), password); err != nil {
			return ImportOutcome{}, importSMTPProbeFailure(operation, err)
		}
	}
	document := append([]byte(nil), password...)
	defer wipe(document)
	record := ProviderImportRecord{Account: account, Logical: request.Logical, ProviderIdentity: request.ExpectedIdentity, ProviderKind: ProviderGmail, Digest: digest, Session: config, Catalog: selected}
	outcome, err = importer.commit(operation, record, existing, host.SecretKindProviderPassword, document)
	if err != nil || !existing {
		return outcome, err
	}
	importer.forgetGmailOAuthCredential(operation, account, request.Logical)
	return outcome, nil
}

// forgetGmailOAuthCredential deletes the Google token a Gmail account held
// before it switched to an app password in place (admitIdentity). The commit
// already moved the account to the password, so nothing reads the token; it
// is forgotten without being revoked at Google. A replace of one app password
// by another holds no token, and a failed delete leaves only an unused secret
// that Remove deletes, so neither fails the import. The credential's write
// lane orders the delete after a running refresh, which then finds no token
// to persist over.
func (importer *ProviderImport) forgetGmailOAuthCredential(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) {
	ref, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		return
	}
	release, err := acquireCredentialWrite(ctx, ref)
	if err != nil {
		return
	}
	defer release()
	if err := importer.secrets.Delete(ctx, ref); err != nil && !errors.Is(err, host.ErrSecretNotFound) {
		slog.Warn("gmail app password import committed; the replaced Google token was not deleted", "error_class", fmt.Sprintf("%T", err))
	}
}

// CanonicalGmailIdentity is the address Gmail delivers to: for gmail.com and
// googlemail.com the local part loses its dots and any +tag and the domain
// reads gmail.com (ada.l+news@googlemail.com is adal@gmail.com). Other
// addresses are returned lower-cased and otherwise unchanged. The Node uses it
// only to detect that two imports name the same mailbox; it signs in with the
// address as typed.
func CanonicalGmailIdentity(address string) string {
	address = strings.ToLower(address)
	local, domain, found := strings.Cut(address, "@")
	if !found || (domain != "gmail.com" && domain != "googlemail.com") {
		return address
	}
	local, _, _ = strings.Cut(local, "+")
	return strings.ReplaceAll(local, ".", "") + "@gmail.com"
}

// normalizeGmailAppPassword strips the spaces Google shows between the groups
// and accepts exactly 16 lower-case ASCII letters. The result is a fresh copy
// the caller wipes.
func normalizeGmailAppPassword(raw []byte) ([]byte, bool) {
	if len(raw) > 4*gmailAppPasswordLetters {
		return nil, false
	}
	letters := make([]byte, 0, gmailAppPasswordLetters)
	for _, character := range raw {
		switch {
		case character == ' ':
		case character >= 'a' && character <= 'z' && len(letters) < gmailAppPasswordLetters:
			letters = append(letters, character)
		default:
			wipe(letters)
			return nil, false
		}
	}
	if len(letters) != gmailAppPasswordLetters {
		wipe(letters)
		return nil, false
	}
	return letters, true
}

// validGmailPasswordRoles returns the app's role paths in fixed role order:
// the four required ones and an optional archive, each a distinct bounded path.
func validGmailPasswordRoles(requested map[SpecialUse]string) ([]ProviderMailboxDescriptor, error) {
	invalid := NewError(TagInvalid, RetryNever, 0, nil)
	if len(requested) > len(gmailPasswordRoles) {
		return nil, invalid
	}
	roles := make([]ProviderMailboxDescriptor, 0, len(gmailPasswordRoles))
	paths := make(map[string]struct{}, len(requested))
	for _, candidate := range gmailPasswordRoles {
		path, ok := requested[candidate.role]
		if !ok {
			if candidate.required {
				return nil, invalid
			}
			continue
		}
		if !bounded(path, maxIdentifierBytes, true) || strings.ContainsAny(path, "\r\n\x00") {
			return nil, invalid
		}
		if _, duplicate := paths[path]; duplicate {
			return nil, invalid
		}
		paths[path] = struct{}{}
		roles = append(roles, ProviderMailboxDescriptor{ID: path, Selectable: true, SpecialUse: candidate.role})
	}
	if len(roles) != len(requested) {
		return nil, invalid
	}
	return roles, nil
}

// selectGmailPasswordCatalog selects the mailboxes exactly as an OAuth Gmail
// import does (by Gmail's special-use flags: Inbox, Sent, Drafts, Trash, and
// All Mail, Archive and Spam when present), then requires every path the app
// named to be the one Gmail flags for that role. An archive path names All
// Mail (or an \Archive mailbox). A mismatch is a conflict, like a generic
// import whose role path the provider doesn't list.
func selectGmailPasswordCatalog(catalog MailboxCatalog, roles []ProviderMailboxDescriptor) (MailboxCatalog, error) {
	selected, err := selectGoogleImportCatalog(catalog)
	if err != nil {
		return MailboxCatalog{}, err
	}
	byRole := make(map[SpecialUse]string, len(selected.Mailboxes))
	for _, descriptor := range selected.Mailboxes {
		byRole[descriptor.SpecialUse] = descriptor.ID
	}
	for _, role := range roles {
		matches := false
		switch role.SpecialUse {
		case SpecialUseInbox:
			matches = strings.EqualFold(role.ID, byRole[SpecialUseInbox])
		case SpecialUseArchive:
			matches = role.ID == byRole[SpecialUseArchive] || role.ID == byRole[SpecialUseAll]
		default:
			matches = role.ID == byRole[role.SpecialUse]
		}
		if !matches || role.ID == "" {
			// Name the role, never the path.
			slog.Warn("sync node provider import role path not discovered", "role", string(role.SpecialUse))
			return MailboxCatalog{}, NewError(TagConflict, RetryNever, 0, nil)
		}
	}
	return selected, nil
}

// gmailPasswordDigestMessage length-prefixes every field, so a new password,
// identity or role path is a replace; the prefix keeps it distinct from every
// other import kind's digest.
func gmailPasswordDigestMessage(providerIdentity string, roles []ProviderMailboxDescriptor, password []byte) []byte {
	message := []byte("gmail-app-password\x00")
	field := func(value []byte) {
		message = binary.BigEndian.AppendUint32(message, uint32(len(value)))
		message = append(message, value...)
	}
	field([]byte(providerIdentity))
	for _, role := range roles {
		field([]byte(role.SpecialUse))
		field([]byte(role.ID))
	}
	field(password)
	return message
}

const redactedGmailPasswordImport = "provider.GmailPasswordImport{redacted}"

// String, GoString, Format and LogValue return one fixed form, so no fmt
// verb or slog handler can reveal the identity, password or a mailbox path.
func (GmailPasswordImport) String() string   { return redactedGmailPasswordImport }
func (GmailPasswordImport) GoString() string { return redactedGmailPasswordImport }
func (GmailPasswordImport) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, redactedGmailPasswordImport)
}
func (GmailPasswordImport) LogValue() slog.Value {
	return slog.StringValue(redactedGmailPasswordImport)
}

var (
	_ fmt.Formatter  = GmailPasswordImport{}
	_ slog.LogValuer = GmailPasswordImport{}
)
