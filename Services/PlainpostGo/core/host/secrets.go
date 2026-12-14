package host

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The secret port's errors. The Node's secrets package uses these same values as its ErrNotFound,
// ErrConflict and ErrInvalid, so an error keeps its meaning (and text) on both sides of the port.
var (
	ErrSecretInvalid  = errors.New("node secret input is invalid")
	ErrSecretNotFound = errors.New("node secret was not found")
	ErrSecretConflict = errors.New("node secret state conflicts")
)

// SecretKind names one secret the core reads or writes. The values are the Node's stored kinds.
type SecretKind string

const (
	// SecretKindProviderOAuthCredential is a mailbox's OAuth credential document (Gmail, Microsoft).
	SecretKindProviderOAuthCredential SecretKind = "provider_oauth_credential"
	// SecretKindPendingProviderOAuthCredential is the account-scoped, pre-assignment Gmail credential.
	// Promotion creates the distinct mailbox-scoped active credential only after durable assignment commits.
	SecretKindPendingProviderOAuthCredential SecretKind = "provider_oauth_pending_credential"
	// SecretKindProviderPassword is a mailbox's app password document.
	SecretKindProviderPassword SecretKind = "provider_password"
	// SecretKindProviderImportDigestKey is the account's key for provider import digests.
	SecretKindProviderImportDigestKey SecretKind = "provider_import_digest_key"
	// SecretKindDraftContentKey is a mailbox's draft content key; the core only deletes it with the mailbox.
	SecretKindDraftContentKey SecretKind = "draft_content_key"
)

// The device's kinds (Spec A, A4: the apps' credential vault). A device secret is named by the device's
// own account ID (the apps' `acc_…` IDs, not a Node UUID), so the Node's CorePort refuses every one of
// them: a Node never sees a device ref, and a device never a Node one.
const (
	// SecretKindIMAPPassword is a password account's IMAP password.
	SecretKindIMAPPassword SecretKind = "imap_password"
	// SecretKindSMTPPassword is a password account's SMTP password.
	SecretKindSMTPPassword SecretKind = "smtp_password"
	// SecretKindGoogleRefreshToken is a Google OAuth account's refresh token.
	SecretKindGoogleRefreshToken SecretKind = "google_refresh_token"
	// SecretKindMicrosoftRefreshToken is a Microsoft OAuth account's refresh token (Exchange and Graph).
	SecretKindMicrosoftRefreshToken SecretKind = "microsoft_refresh_token"
	// SecretKindGoogleCalendarRefreshToken is a Direct Google account's calendar grant (SPEC-H 8.1): the refresh
	// token of a Google sign-in for the calendar scopes only, apart from the mail credential whatever the mail signs
	// in with (an app password or Google). Written, read and deleted by the core only (core/engine/accounts).
	SecretKindGoogleCalendarRefreshToken SecretKind = "google_calendar_refresh_token"
	// SecretKindCalendarPassword is a Direct account's CalDAV password for one calendar connection, in the
	// account's calendar scope (NewDeviceCalendarSecretRef, phase 7 decision 8).
	SecretKindCalendarPassword SecretKind = "calendar_password"
)

// MaxDeviceAccountBytes bounds a device account ID in a SecretRef (core-api-v1 secretRef.accountID).
const MaxDeviceAccountBytes = 256

// SecretRef addresses one secret: an account-scoped one, or one bound to a logical mailbox of the
// account. It is comparable, so it can key a map.
type SecretRef struct {
	device   string        // a device account ID; empty for a Node ref
	calendar CalendarScope // a device calendar secret's connection; empty otherwise
	account  identity.AccountID
	mailbox  identity.LogicalMailboxID
	scoped   bool
	kind     SecretKind
}

// NewAccountSecretRef addresses an account-scoped secret. It accepts only the account-scoped kinds.
func NewAccountSecretRef(account identity.AccountID, kind SecretKind) (SecretRef, error) {
	r := SecretRef{account: account, kind: kind}
	return r, r.validate()
}

// NewMailboxSecretRef addresses a secret bound to one logical mailbox. It accepts only the
// mailbox-scoped kinds.
func NewMailboxSecretRef(account identity.AccountID, mailbox identity.LogicalMailboxID, kind SecretKind) (SecretRef, error) {
	r := SecretRef{account: account, mailbox: mailbox, scoped: true, kind: kind}
	return r, r.validate()
}

// NewDeviceSecretRef addresses one of a device account's secrets. It accepts only the device kinds and a
// non-empty account ID of at most MaxDeviceAccountBytes bytes.
func NewDeviceSecretRef(account string, kind SecretKind) (SecretRef, error) {
	r := SecretRef{device: account, kind: kind}
	return r, r.validate()
}

// NewDeviceCalendarSecretRef addresses a device account's calendar secret for one connection (the calendar scope):
// only SecretKindCalendarPassword.
func NewDeviceCalendarSecretRef(account string, scope CalendarScope, kind SecretKind) (SecretRef, error) {
	r := SecretRef{device: account, calendar: scope, kind: kind}
	return r, r.validate()
}

func (r SecretRef) validate() error {
	if r.device != "" || deviceKind(r.kind) || r.calendar != "" || r.kind == SecretKindCalendarPassword {
		if r.device == "" || len(r.device) > MaxDeviceAccountBytes || !r.account.IsZero() || r.scoped {
			return ErrSecretInvalid
		}
		if r.kind == SecretKindCalendarPassword {
			if !r.calendar.Valid() {
				return ErrSecretInvalid
			}
			return nil
		}
		if r.calendar != "" || !deviceKind(r.kind) {
			return ErrSecretInvalid
		}
		return nil
	}
	if r.account.IsZero() {
		return ErrSecretInvalid
	}
	switch r.kind {
	case SecretKindProviderOAuthCredential, SecretKindProviderPassword, SecretKindDraftContentKey:
		if !r.scoped {
			return ErrSecretInvalid
		}
	case SecretKindPendingProviderOAuthCredential, SecretKindProviderImportDigestKey:
		if r.scoped {
			return ErrSecretInvalid
		}
	default:
		return ErrSecretInvalid
	}
	return nil
}

func deviceKind(kind SecretKind) bool {
	switch kind {
	case SecretKindIMAPPassword, SecretKindSMTPPassword, SecretKindGoogleRefreshToken, SecretKindMicrosoftRefreshToken,
		SecretKindGoogleCalendarRefreshToken:
		return true
	}
	return false
}

// DeviceAccount is a device ref's account ID; empty for a Node ref.
func (r SecretRef) DeviceAccount() string { return r.device }

// Calendar is a device calendar secret's connection (its calendar scope); empty for any other ref.
func (r SecretRef) Calendar() CalendarScope { return r.calendar }

// IsDevice reports whether the ref names a device account's secret.
func (r SecretRef) IsDevice() bool { return r.device != "" }

// Account is the account the secret belongs to (zero for a device ref).
func (r SecretRef) Account() identity.AccountID { return r.account }

// Mailbox is the logical mailbox a mailbox-scoped secret is bound to; MailboxScoped says whether it is one.
func (r SecretRef) Mailbox() identity.LogicalMailboxID { return r.mailbox }

// MailboxScoped reports whether the secret is bound to a logical mailbox rather than the account.
func (r SecretRef) MailboxScoped() bool { return r.scoped }

// Kind is the secret's kind.
func (r SecretRef) Kind() SecretKind { return r.kind }

// SecretStore is the secrets-at-rest port. Get and Delete answer an error matching ErrSecretNotFound
// for a missing secret; any other error means the store couldn't answer right now.
type SecretStore interface {
	Put(context.Context, SecretRef, []byte) error
	Get(context.Context, SecretRef) ([]byte, error)
	Delete(context.Context, SecretRef) error
}

// RevisionedSecretStore is an optional SecretStore capability: compare-and-swap across processes,
// which an in-process lock can't give. PutIfRevision writes only over the revision GetRevision read,
// and answers ErrSecretConflict otherwise (a missing secret included).
type RevisionedSecretStore interface {
	GetRevision(context.Context, SecretRef) ([]byte, uint64, error)
	PutIfRevision(context.Context, SecretRef, []byte, uint64) error
}
