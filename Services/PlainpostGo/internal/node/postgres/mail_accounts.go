package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// maxMailAccounts bounds one account listing; it equals the node-sync-v1
// mail-accounts family bound.
const maxMailAccounts = 200

// insertLogicalMailboxSQL is the only logical mailbox writer. A logical
// mailbox never becomes primary or claims raw provider identifiers when it is
// inserted: a reservation that is never configured must not own the account.
const insertLogicalMailboxSQL = `INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2) ON CONFLICT (tenant_id,account_id,id) DO NOTHING`

// claimConfiguredLogicalMailbox runs in the transaction that commits a
// logical mailbox's enabled session configuration (Google assignment, generic
// session save, provider import). It serializes on the account row, then:
//   - a primary without an enabled configuration (a leftover reservation)
//     yields, and the configured mailbox becomes primary when the account has
//     no primary;
//   - a newly configured mailbox keeps raw provider identifiers only when no
//     other configured mailbox of the account already does. That decision is
//     sticky: promotion never changes it, so stored message IDs never switch.
func claimConfiguredLogicalMailbox(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, newlyConfigured bool) error {
	var locked bool
	if err := tx.QueryRow(ctx, "SELECT true FROM node_accounts WHERE id=$1 FOR UPDATE", account.String()).Scan(&locked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return mail.ErrNotFound
		}
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE node_logical_mailboxes AS logical SET is_primary=false
		WHERE logical.account_id=$1 AND logical.is_primary AND logical.id<>$2
		  AND NOT EXISTS(SELECT 1 FROM node_provider_session_configs AS config WHERE config.account_id=logical.account_id AND config.logical_mailbox=logical.id AND config.enabled)`, account.String(), logical.Bytes()); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE node_logical_mailboxes SET is_primary=true
		WHERE account_id=$1 AND id=$2 AND NOT EXISTS(SELECT 1 FROM node_logical_mailboxes WHERE account_id=$1 AND is_primary)`, account.String(), logical.Bytes()); err != nil {
		return err
	}
	if !newlyConfigured {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE node_logical_mailboxes AS target SET raw_provider_ids=NOT EXISTS(
			SELECT 1 FROM node_logical_mailboxes AS other
			JOIN node_provider_session_configs AS config ON config.account_id=other.account_id AND config.logical_mailbox=other.id
			WHERE other.account_id=$1 AND other.id<>$2 AND other.raw_provider_ids)
		WHERE target.account_id=$1 AND target.id=$2`, account.String(), logical.Bytes())
	return err
}

// MailAccountRow is one provider account (exactly one logical mailbox with an
// enabled session configuration) of a Plainpost account. It carries no
// credential, endpoint or provider mailbox identifier.
type MailAccountRow struct {
	LogicalMailboxID identity.LogicalMailboxID
	Primary          bool
	ProviderIdentity string // empty when a generic profile has no composing identity
	ProviderKind     provider.ProviderKind
	BlockedErrorTag  vocabulary.ErrorTag // authentication wins over any other blocked view
	// FailureCount and FailingErrorTag describe the unblocked mailbox with the
	// most consecutive failed sync attempts (zero and empty when none is
	// failing); a successful sync resets them.
	FailureCount    uint32
	FailingErrorTag vocabulary.ErrorTag
	// CredentialSubjectLeft: the person who imported the credential left the
	// team tenant (MarkCredentialSubjectLeft); it wins over every other state.
	CredentialSubjectLeft bool
	Assignments           []MailboxAssignment
}

// PrimaryLogicalMailbox returns the account legacy routes project. found is
// false only when the account has no primary and no enabled configuration
// (nothing is configured yet); enabled configurations without a primary
// violate the commit invariant and fail closed with mail.ErrConflict.
func (repository *Repository) PrimaryLogicalMailbox(ctx context.Context, account identity.AccountID) (identity.LogicalMailboxID, bool, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() {
		return identity.LogicalMailboxID{}, false, mail.ErrConflict
	}
	var raw []byte
	var configured bool
	if err := repository.pool.QueryRow(ctx, `SELECT
		(SELECT id FROM node_logical_mailboxes WHERE account_id=$1 AND is_primary),
		EXISTS(SELECT 1 FROM node_provider_session_configs WHERE account_id=$1 AND enabled)`, account.String()).Scan(&raw, &configured); err != nil {
		return identity.LogicalMailboxID{}, false, normalizeNodeError(err)
	}
	if raw == nil {
		if configured {
			return identity.LogicalMailboxID{}, false, mail.ErrConflict
		}
		return identity.LogicalMailboxID{}, false, nil
	}
	logical, err := identity.NewLogicalMailboxID(raw)
	if err != nil {
		return identity.LogicalMailboxID{}, false, mail.ErrConflict
	}
	return logical, true, nil
}

// providerIdentityFromConfig is the address a provider account composes as: the IMAP
// username for Gmail, the generic profile's composing identity otherwise (empty
// when the profile has none).
func providerIdentityFromConfig(kind, imapUsername string, rawProfile []byte) (provider.ProviderKind, string, error) {
	switch kind {
	case string(provider.ProviderGmail):
		return provider.ProviderGmail, imapUsername, nil
	case string(provider.ProviderGeneric):
		var profile provider.GenericProfile
		if len(rawProfile) == 0 || json.Unmarshal(rawProfile, &profile) != nil {
			return "", "", provider.ErrConflict
		}
		identityValue, _ := profile.ComposingIdentity()
		return provider.ProviderGeneric, identityValue, nil
	default:
		return "", "", provider.ErrConflict
	}
}

// removedMailboxRetention is how long the catalog lists a removed account as removed.
const removedMailboxRetention = 180 * 24 * time.Hour

// MailAccountNames are the logical mailboxes the account catalog names without describing.
type MailAccountNames struct {
	// Unconfigured: logical mailboxes the Node holds that LoadMailAccounts does not list (no enabled provider
	// configuration: a removal that disabled it and has not finished, an import that has not).
	Unconfigured []identity.LogicalMailboxID
	// Removed: provider accounts removed from the Node within removedMailboxRetention, newest first, that have
	// not been added again under the same logical mailbox.
	Removed []identity.LogicalMailboxID
}

// LoadMailAccountNames reads what the account catalog says beside its described accounts. Each list is bounded by
// the catalog's own bound.
func (repository *Repository) LoadMailAccountNames(ctx context.Context, account identity.AccountID) (MailAccountNames, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() {
		return MailAccountNames{}, provider.ErrInvalid
	}
	var names MailAccountNames
	for _, read := range []struct {
		into  *[]identity.LogicalMailboxID
		query string
		args  []any
	}{
		{&names.Unconfigured, `SELECT logical.id FROM node_logical_mailboxes AS logical
			WHERE logical.account_id=$1 AND NOT EXISTS(SELECT 1 FROM node_provider_session_configs AS config
				WHERE config.account_id=logical.account_id AND config.logical_mailbox=logical.id AND config.enabled)
			ORDER BY logical.created_at,logical.id LIMIT $2`, []any{account.String(), maxMailAccounts}},
		{&names.Removed, `SELECT removed.logical_mailbox FROM node_removed_logical_mailboxes AS removed
			WHERE removed.account_id=$1 AND removed.removed_at > clock_timestamp()-$3::interval
			  AND NOT EXISTS(SELECT 1 FROM node_logical_mailboxes AS logical WHERE logical.account_id=removed.account_id AND logical.id=removed.logical_mailbox)
			ORDER BY removed.removed_at DESC,removed.logical_mailbox LIMIT $2`, []any{account.String(), maxMailAccounts, removedMailboxRetention.String()}},
	} {
		rows, err := repository.pool.Query(ctx, read.query, read.args...)
		if err != nil {
			return MailAccountNames{}, googleSetupError(err)
		}
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return MailAccountNames{}, googleSetupError(err)
			}
			logical, err := identity.NewLogicalMailboxID(raw)
			if err != nil {
				rows.Close()
				return MailAccountNames{}, provider.ErrConflict
			}
			*read.into = append(*read.into, logical)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return MailAccountNames{}, googleSetupError(err)
		}
	}
	return names, nil
}

// LoadMailAccounts lists every provider account of the Plainpost account,
// primary first and then in creation order, with its active assignments and
// aggregated blocked provider state.
func (repository *Repository) LoadMailAccounts(ctx context.Context, account identity.AccountID) ([]MailAccountRow, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() {
		return nil, provider.ErrInvalid
	}
	rows, err := repository.pool.Query(ctx, `SELECT logical.id,logical.is_primary,config.provider_kind,config.imap_username,config.generic_profile,
			COALESCE((SELECT CASE WHEN bool_or(view.blocked_error_tag='authentication') THEN 'authentication' ELSE min(view.blocked_error_tag) END
				FROM node_provider_mailboxes AS view
				WHERE view.account_id=logical.account_id AND view.logical_mailbox=logical.id AND view.active AND view.blocked_error_tag IS NOT NULL),''),
			COALESCE(failing.failure_count,0),COALESCE(failing.last_error_tag,''),
			EXISTS(SELECT 1 FROM node_mailbox_credential_meta AS meta WHERE meta.account_id=logical.account_id AND meta.logical_mailbox=logical.id AND meta.subject_left_at IS NOT NULL)
		FROM node_logical_mailboxes AS logical
		JOIN node_provider_session_configs AS config
		  ON config.account_id=logical.account_id AND config.logical_mailbox=logical.id AND config.enabled
		LEFT JOIN LATERAL (SELECT view.failure_count,view.last_error_tag
				FROM node_provider_mailboxes AS view
				WHERE view.account_id=logical.account_id AND view.logical_mailbox=logical.id AND view.active
				  AND view.blocked_error_tag IS NULL AND view.failure_count>0
				ORDER BY view.failure_count DESC,view.provider_mailbox_id
				LIMIT 1) AS failing ON true
		WHERE logical.account_id=$1
		ORDER BY logical.is_primary DESC,logical.created_at,logical.id
		LIMIT $2`, account.String(), maxMailAccounts+1)
	if err != nil {
		return nil, googleSetupError(err)
	}
	result := make([]MailAccountRow, 0, 4)
	for rows.Next() {
		var rawLogical, rawProfile []byte
		var kind, imapUsername, blocked, failing string
		var failures int64
		var row MailAccountRow
		if err := rows.Scan(&rawLogical, &row.Primary, &kind, &imapUsername, &rawProfile, &blocked, &failures, &failing, &row.CredentialSubjectLeft); err != nil {
			rows.Close()
			return nil, googleSetupError(err)
		}
		if len(result) == maxMailAccounts {
			rows.Close()
			return nil, provider.ErrResourceLimit
		}
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil {
			rows.Close()
			return nil, provider.ErrConflict
		}
		row.LogicalMailboxID, row.BlockedErrorTag = logical, vocabulary.ErrorTag(blocked)
		if blocked != "" && !row.BlockedErrorTag.Valid() {
			rows.Close()
			return nil, provider.ErrConflict
		}
		if failures > 0 && failures <= int64(^uint32(0)) {
			// A tag this Node doesn't know still counts as failing, without a tag.
			row.FailureCount = uint32(failures)
			if tag := vocabulary.ErrorTag(failing); tag.Valid() {
				row.FailingErrorTag = tag
			}
		}
		row.ProviderKind, row.ProviderIdentity, err = providerIdentityFromConfig(kind, imapUsername, rawProfile)
		if err != nil {
			rows.Close()
			return nil, provider.ErrConflict
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, googleSetupError(err)
	}
	rows.Close()
	for index := range result {
		logical := result[index].LogicalMailboxID
		assignments, err := repository.loadMailboxAssignments(ctx, account, &logical)
		if err != nil && !errors.Is(err, provider.ErrNotFound) {
			return nil, err
		}
		result[index].Assignments = assignments
	}
	return result, nil
}

// sessionGmailAuthentication maps the durable gmail_authentication column
// (0078) onto the provider session vocabulary: 'oauth' is the empty value
// every earlier configuration has.
func sessionGmailAuthentication(value string) (provider.GmailAuthentication, error) {
	switch value {
	case "oauth":
		return provider.GmailOAuth, nil
	case string(provider.GmailAppPassword):
		return provider.GmailAppPassword, nil
	default:
		return "", mail.ErrConflict
	}
}

// gmailAuthenticationColumn is the gmail_authentication value of a session.
func gmailAuthenticationColumn(value provider.GmailAuthentication) string {
	if value == provider.GmailAppPassword {
		return string(provider.GmailAppPassword)
	}
	return "oauth"
}

// sessionOAuthClient maps the durable oauth_client column onto the provider
// session vocabulary. 'web' stays the empty historical value, so every
// pre-mail-mode session configuration compares equal to its former value.
func sessionOAuthClient(value string) (provider.GoogleOAuthClientKind, error) {
	switch value {
	case "", string(provider.GoogleOAuthClientWeb):
		return "", nil
	case string(provider.GoogleOAuthClientDesktop):
		return provider.GoogleOAuthClientDesktop, nil
	default:
		return "", mail.ErrConflict
	}
}
