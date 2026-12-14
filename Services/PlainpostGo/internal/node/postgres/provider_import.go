package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var _ provider.ProviderImportRepository = (*Repository)(nil)

// requiredImportRoles are the roles every imported provider account carries.
var requiredImportRoles = []provider.SpecialUse{provider.SpecialUseInbox, provider.SpecialUseSent, provider.SpecialUseDrafts, provider.SpecialUseTrash}

// ReserveProviderImport materializes the logical mailbox (and its search
// revision) before the importer seals a mailbox-scoped credential, which has a
// foreign key to it. It never configures the mailbox, so a reservation left by
// a failed import never becomes primary. A logical mailbox configured by
// another path (for example /v1/providers/google) is never importable.
func (repository *Repository) ReserveProviderImport(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) error {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) {
		return provider.ErrInvalid
	}
	err := repository.transact(ctx, func(tx pgx.Tx) error {
		exists, err := googleSetupAccountExists(ctx, tx, account)
		if err != nil {
			return err
		}
		if !exists {
			return mail.ErrNotFound
		}
		if _, err := tx.Exec(ctx, insertLogicalMailboxSQL, account.String(), logical.Bytes()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO node_search_revisions(account_id,logical_mailbox) VALUES($1,$2) ON CONFLICT DO NOTHING", account.String(), logical.Bytes()); err != nil {
			return err
		}
		var foreign bool
		if err := tx.QueryRow(ctx, `SELECT (EXISTS(SELECT 1 FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$2)
				OR EXISTS(SELECT 1 FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2))
			AND NOT EXISTS(SELECT 1 FROM node_provider_imports WHERE account_id=$1 AND logical_mailbox=$2)`, account.String(), logical.Bytes()).Scan(&foreign); err != nil {
			return err
		}
		if foreign {
			return mail.ErrConflict
		}
		return repository.checkMailboxCap(ctx, tx, account, logical)
	})
	return providerImportError(err)
}

// LoadProviderImport returns the committed import of one logical mailbox with
// its active role catalog and client-facing mailboxes. An import whose
// configuration is disabled is being removed and conflicts.
func (repository *Repository) LoadProviderImport(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (provider.ProviderImportRecord, bool, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) {
		return provider.ProviderImportRecord{}, false, provider.ErrInvalid
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return provider.ProviderImportRecord{}, false, providerImportError(err)
	}
	defer tx.Rollback(ctx)
	record, found, err := loadProviderImport(ctx, tx, account, logical)
	if err != nil {
		return provider.ProviderImportRecord{}, false, providerImportError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return provider.ProviderImportRecord{}, false, providerImportError(err)
	}
	return record, found, nil
}

// LookupProviderImportByIdentity finds the import that holds an identity in
// the account, whichever logical mailbox it belongs to.
func (repository *Repository) LookupProviderImportByIdentity(ctx context.Context, account identity.AccountID, providerIdentity string) (provider.ProviderImportRecord, bool, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || !validGoogleIdentity(providerIdentity) {
		return provider.ProviderImportRecord{}, false, provider.ErrInvalid
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return provider.ProviderImportRecord{}, false, providerImportError(err)
	}
	defer tx.Rollback(ctx)
	var rawLogical []byte
	// Gmail addresses compare canonically (provider.CanonicalGmailIdentity), so
	// a dotted, +tagged or googlemail.com variant finds the same account; an
	// exact match wins if both somehow exist.
	err = tx.QueryRow(ctx, "SELECT logical_mailbox FROM node_provider_imports WHERE account_id=$1 AND "+canonicalIdentitySQL("provider_identity_normalized")+"="+canonicalIdentitySQL("$2::text")+" ORDER BY (provider_identity_normalized=$2::text) DESC,logical_mailbox LIMIT 1", account.String(), providerIdentity).Scan(&rawLogical)
	if errors.Is(err, pgx.ErrNoRows) {
		return provider.ProviderImportRecord{}, false, nil
	}
	if err != nil {
		return provider.ProviderImportRecord{}, false, providerImportError(err)
	}
	logical, err := identity.NewLogicalMailboxID(rawLogical)
	if err != nil {
		return provider.ProviderImportRecord{}, false, provider.ErrConflict
	}
	record, found, err := loadProviderImport(ctx, tx, account, logical)
	if err != nil || !found {
		return provider.ProviderImportRecord{}, false, providerImportError(errors.Join(err, mail.ErrConflict))
	}
	if err := tx.Commit(ctx); err != nil {
		return provider.ProviderImportRecord{}, false, providerImportError(err)
	}
	return record, true, nil
}

// CommitProviderImport commits one verified import atomically: logical
// mailbox, Gmail identity row, session configuration (Gmail tokens use the
// Desktop OAuth client), provider mailboxes and roles, and the import row with
// its keyed digest and generation. The first configured mailbox of the
// account becomes primary. A repeat with the same digest is unchanged; a new
// digest for the same identity and required role mailboxes is a replace,
// which updates optional roles, advances the credential generation and clears
// a blocked authentication state.
func (repository *Repository) CommitProviderImport(ctx context.Context, record provider.ProviderImportRecord) (string, []provider.GoogleDiscoveredMailbox, error) {
	if repository == nil || repository.pool == nil || ctx == nil {
		return "", nil, provider.ErrInvalid
	}
	profile, err := validProviderImportRecord(record)
	if err != nil {
		return "", nil, err
	}
	if _, ok := record.CredentialMetadata(); !ok {
		return "", nil, provider.ErrInvalid
	}
	account, logical := record.Account, record.Logical
	var state string
	var mailboxes []provider.GoogleDiscoveredMailbox
	err = repository.transact(ctx, func(tx pgx.Tx) error {
		state, mailboxes = "", nil
		if err := lockProviderImportAccount(ctx, tx, account); err != nil {
			return err
		}
		var storedIdentity, storedKind string
		var storedDigest []byte
		err := tx.QueryRow(ctx, "SELECT provider_identity_normalized,provider_kind,credential_digest FROM node_provider_imports WHERE account_id=$1 AND logical_mailbox=$2 FOR UPDATE", account.String(), logical.Bytes()).Scan(&storedIdentity, &storedKind, &storedDigest)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if err := repository.createProviderImport(ctx, tx, record, profile); err != nil {
				return err
			}
			state = provider.ImportStateCreated
		case err != nil:
			return err
		default:
			if storedIdentity != record.ProviderIdentity || storedKind != string(record.ProviderKind) {
				return mail.ErrConflict
			}
			replaced, err := replaceProviderImport(ctx, tx, record, profile, storedDigest)
			if err != nil {
				return err
			}
			state = provider.ImportStateUnchanged
			if replaced {
				state = provider.ImportStateReplaced
			}
		}
		if record.AuthorizationReplay != ([32]byte{}) {
			if err := recordAuthorizationReplay(ctx, tx, record, state); err != nil {
				return err
			}
		}
		rows, err := loadProviderImportMailboxRows(ctx, tx, account, logical)
		if err != nil {
			return err
		}
		mailboxes, err = providerImportMailboxes(account, logical, record.ProviderKind, record.Session.Generic, rows)
		return err
	})
	if err != nil {
		return "", nil, providerImportError(err)
	}
	return state, mailboxes, nil
}

// authorizationReplayKept is how long a stored redemption stays: well past the
// provider's code lifetime, which is the window the importer asks for.
const authorizationReplayKept = time.Hour

// recordAuthorizationReplay stores the redeemed authorization request with the
// import it committed (NL-2), and drops the account's old ones.
func recordAuthorizationReplay(ctx context.Context, tx pgx.Tx, record provider.ProviderImportRecord, state string) error {
	if _, err := tx.Exec(ctx, "DELETE FROM node_provider_authorization_replays WHERE account_id=$1 AND created_at < clock_timestamp()-$2::interval",
		record.Account.String(), authorizationReplayKept.String()); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO node_provider_authorization_replays(account_id,replay_digest,logical_mailbox,state,credential_digest)
		VALUES($1,$2,$3,$4,$5)
		ON CONFLICT (tenant_id,account_id,replay_digest) DO UPDATE SET logical_mailbox=EXCLUDED.logical_mailbox,state=EXCLUDED.state,
			credential_digest=EXCLUDED.credential_digest,created_at=clock_timestamp()`,
		record.Account.String(), record.AuthorizationReplay[:], record.Logical.Bytes(), state, record.Digest[:])
	return err
}

// LoadAuthorizationReplay answers the redemption stored for an authorization
// request's digest at or after since (provider.AuthorizationReplayRepository).
func (repository *Repository) LoadAuthorizationReplay(ctx context.Context, account identity.AccountID, replay [32]byte, since time.Time) (provider.AuthorizationReplay, bool, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() {
		return provider.AuthorizationReplay{}, false, provider.ErrInvalid
	}
	var rawLogical, digest []byte
	var stored provider.AuthorizationReplay
	err := repository.pool.QueryRow(ctx, "SELECT logical_mailbox,state,credential_digest FROM node_provider_authorization_replays WHERE account_id=$1 AND replay_digest=$2 AND created_at >= $3",
		account.String(), replay[:], since).Scan(&rawLogical, &stored.State, &digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return provider.AuthorizationReplay{}, false, nil
	}
	if err != nil {
		return provider.AuthorizationReplay{}, false, providerImportError(err)
	}
	if stored.Logical, err = identity.NewLogicalMailboxID(rawLogical); err != nil || len(digest) != 32 {
		return provider.AuthorizationReplay{}, false, provider.ErrConflict
	}
	copy(stored.CredentialDigest[:], digest)
	return stored, true, nil
}

var _ provider.AuthorizationReplayRepository = (*Repository)(nil)

// DisableProviderImport is the first removal step. It verifies the stored
// identity, disables the configuration so runtime reconfiguration stops its
// workers, and hands primary to the oldest remaining configured account so
// the account listing stays valid while removal completes.
func (repository *Repository) DisableProviderImport(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string) (bool, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || !validGoogleIdentity(providerIdentity) {
		return false, provider.ErrInvalid
	}
	found := false
	err := repository.transact(ctx, func(tx pgx.Tx) error {
		found = false
		configured, err := lockConfiguredProviderAccount(ctx, tx, account, logical, providerIdentity)
		if err != nil || !configured {
			return err
		}
		found = true
		if _, err := tx.Exec(ctx, "UPDATE node_provider_session_configs SET enabled=false WHERE account_id=$1 AND logical_mailbox=$2", account.String(), logical.Bytes()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE node_logical_mailboxes SET is_primary=false
			WHERE account_id=$1 AND id=$2 AND is_primary
			  AND EXISTS(SELECT 1 FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox<>$2 AND enabled)`, account.String(), logical.Bytes()); err != nil {
			return err
		}
		return ensurePrimaryLogicalMailbox(ctx, tx, account)
	})
	if err != nil {
		return false, providerImportError(err)
	}
	return found, nil
}

// RemoveProviderImport erases one provider account in one transaction: the
// Gmail identity row (keyed by account, so it does not cascade), messages
// whose only memberships were in this account, orphan threads, the sending
// mailbox of calendar connections, and the logical mailbox with everything
// that cascades from it (provider mailboxes, roles, session configuration,
// import row, secrets). Nothing here refuses: every refusable check (identity,
// absence) already ran in DisableProviderImport before any removal step.
// Promotion never changes any mailbox's raw_provider_ids; removing the
// primary promotes the oldest remaining configured account. A logical
// mailbox that is not configured is absent.
func (repository *Repository) RemoveProviderImport(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string) (bool, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || !validGoogleIdentity(providerIdentity) {
		return false, provider.ErrInvalid
	}
	removed := false
	err := repository.transact(ctx, func(tx pgx.Tx) error {
		removed = false
		// A large mailbox's mail goes in one transaction: no statement
		// timeout (PG-3).
		if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
			return err
		}
		configured, err := lockConfiguredProviderAccount(ctx, tx, account, logical, providerIdentity)
		if err != nil || !configured {
			return err
		}
		if err := settleRemovedMailboxOperations(ctx, tx, account, logical); err != nil {
			return err
		}
		for _, statement := range []string{
			// Removal never refuses: a calendar connection sending through this
			// account loses its sender (same generation), so its invitation mail
			// waits as remap-required until the user picks another mailbox.
			"UPDATE node_calendar_connections SET sending_mailbox=NULL WHERE account_id=$1 AND sending_mailbox=$2",
			`DELETE FROM node_messages AS message WHERE message.account_id=$1
				AND EXISTS(SELECT 1 FROM node_memberships AS own WHERE own.account_id=$1 AND own.logical_mailbox=$2 AND own.message_id=message.id)
				AND NOT EXISTS(SELECT 1 FROM node_memberships AS other WHERE other.account_id=$1 AND other.logical_mailbox<>$2 AND other.message_id=message.id)`,
			"DELETE FROM node_memberships WHERE account_id=$1 AND logical_mailbox=$2",
			"DELETE FROM node_projection_changes WHERE account_id=$1 AND logical_mailbox=$2",
			// The account's scheduled sends and reminders are deleted with it: node_scheduled_jobs
			// and node_follow_ups cascade from the logical mailbox below, and clients return the
			// held drafts to Drafts with a notice (spec §5). The Send Later journal is keyed by
			// job only, so it goes here, while its jobs still name the mailbox: a job id a device
			// reuses later must never meet an old journal row and be taken as already sent.
			`DELETE FROM node_scheduled_sends AS send WHERE send.account_id=$1
				AND EXISTS(SELECT 1 FROM node_scheduled_jobs AS job WHERE job.account_id=$1 AND job.logical_mailbox=$2 AND job.id=send.job_id)`,
			// Snoozes end with the account: their snooze_return jobs and queued moves cascade
			// from the logical mailbox below, and so would these rows; they go explicitly so no
			// snooze or Snoozed folder record can outlive the account it names. The mail
			// already in the provider's Plainpost/Snoozed folder stays there (snooze spec §5).
			"DELETE FROM node_snoozes WHERE account_id=$1 AND logical_mailbox=$2",
			"DELETE FROM node_snooze_folders WHERE account_id=$1 AND logical_mailbox=$2",
			"DELETE FROM node_drafts WHERE account_id=$1 AND logical_mailbox=$2",
		} {
			if _, err := tx.Exec(ctx, statement, account.String(), logical.Bytes()); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, "DELETE FROM node_threads AS thread WHERE thread.account_id=$1 AND NOT EXISTS(SELECT 1 FROM node_messages AS message WHERE message.account_id=$1 AND message.thread_id=thread.id)", account.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM node_google_provider_identities AS google WHERE google.account_id=$1 AND google.provider_identity_normalized=$3
			AND EXISTS(SELECT 1 FROM node_provider_session_configs AS config WHERE config.account_id=$1 AND config.logical_mailbox=$2 AND config.provider_kind='gmail')`, account.String(), logical.Bytes(), providerIdentity); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2", account.String(), logical.Bytes()); err != nil {
			return err
		}
		// The catalog lists the account as removed from now on (LoadMailAccountNames): absence alone tells a
		// device nothing, and it must not remove its copy on it (SW-3).
		if _, err := tx.Exec(ctx, `INSERT INTO node_removed_logical_mailboxes(account_id,logical_mailbox) VALUES($1,$2)
			ON CONFLICT (tenant_id,account_id,logical_mailbox) DO UPDATE SET removed_at=clock_timestamp()`, account.String(), logical.Bytes()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM node_removed_logical_mailboxes WHERE account_id=$1 AND removed_at < clock_timestamp()-$2::interval", account.String(), removedMailboxRetention.String()); err != nil {
			return err
		}
		removed = true
		return ensurePrimaryLogicalMailbox(ctx, tx, account)
	})
	if err != nil {
		return false, providerImportError(err)
	}
	return removed, nil
}

// settleRemovedMailboxOperations makes every open receipt of a removed logical
// mailbox terminal, including draft-linked children whose drafts the removal
// deletes. node_operations has no foreign key to the mailbox, and a receipt
// left pending, executing, reconciling or unreconciled delivery-uncertain
// would stay a recovery head that can never resolve and fail restart recovery
// for the whole account. Each becomes conflicted with the fixed no-effect
// outcome precondition_failed: the provider account is gone, so no later
// observation can settle it. The 0009 transition guard admits a terminal
// outcome only from executing (or a reconciliation of delivery-uncertain), so
// pending rows pass through executing inside this transaction.
func settleRemovedMailboxOperations(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) error {
	result, err := provider.EncodeOperationOutcomeV1(unstartedConflictOutcome(unstartedConflictSemantic))
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE node_operations SET state='executing',lease_owner='provider-account-removal',lease_expires_at=clock_timestamp() WHERE account_id=$1 AND logical_mailbox=$2 AND state='pending'", account.String(), logical.Bytes()); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE node_operations SET state='conflicted',result=$3,reconciled=false,lease_owner=NULL,lease_expires_at=NULL,provider_reference=NULL,sent_copy_state='not_applicable' WHERE account_id=$1 AND logical_mailbox=$2 AND state IN ('executing','reconciling')", account.String(), logical.Bytes(), result); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE node_operations SET state='conflicted',result=$3,reconciled=true,provider_reference=NULL,sent_copy_state='not_applicable' WHERE account_id=$1 AND logical_mailbox=$2 AND state='delivery_uncertain' AND NOT reconciled", account.String(), logical.Bytes(), result)
	return err
}

// lockConfiguredProviderAccount serializes on the account row and reports
// whether the logical mailbox has a session configuration. The configured
// identity must equal the caller's identity.
func lockConfiguredProviderAccount(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string) (bool, error) {
	if err := lockProviderImportAccount(ctx, tx, account); err != nil {
		if errors.Is(err, mail.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	var kind, imapUsername string
	var rawProfile []byte
	err := tx.QueryRow(ctx, "SELECT provider_kind,imap_username,generic_profile FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$2 FOR UPDATE", account.String(), logical.Bytes()).Scan(&kind, &imapUsername, &rawProfile)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	configured, err := configuredProviderIdentity(kind, imapUsername, rawProfile)
	if err != nil {
		return false, err
	}
	if configured != providerIdentity {
		return false, provider.ErrAuthentication
	}
	return true, nil
}

func configuredProviderIdentity(kind, imapUsername string, rawProfile []byte) (string, error) {
	switch kind {
	case string(provider.ProviderGmail):
		return imapUsername, nil
	case string(provider.ProviderGeneric):
		var profile provider.GenericProfile
		if len(rawProfile) == 0 || json.Unmarshal(rawProfile, &profile) != nil {
			return "", mail.ErrConflict
		}
		value, _ := profile.ComposingIdentity()
		return value, nil
	default:
		return "", mail.ErrConflict
	}
}

func lockProviderImportAccount(ctx context.Context, tx pgx.Tx, account identity.AccountID) error {
	var locked bool
	if err := tx.QueryRow(ctx, "SELECT true FROM node_accounts WHERE id=$1 FOR UPDATE", account.String()).Scan(&locked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return mail.ErrNotFound
		}
		return err
	}
	return nil
}

// ensurePrimaryLogicalMailbox gives an account without a primary the oldest
// remaining logical mailbox, preferring one with an enabled configuration.
// It never touches raw_provider_ids.
func ensurePrimaryLogicalMailbox(ctx context.Context, tx pgx.Tx, account identity.AccountID) error {
	_, err := tx.Exec(ctx, `UPDATE node_logical_mailboxes SET is_primary=true
		WHERE account_id=$1 AND NOT EXISTS(SELECT 1 FROM node_logical_mailboxes WHERE account_id=$1 AND is_primary)
		  AND id=(SELECT logical.id FROM node_logical_mailboxes AS logical WHERE logical.account_id=$1
			ORDER BY EXISTS(SELECT 1 FROM node_provider_session_configs AS config WHERE config.account_id=logical.account_id AND config.logical_mailbox=logical.id AND config.enabled) DESC,
				logical.created_at,logical.id
			LIMIT 1)`, account.String())
	return err
}

func (repository *Repository) createProviderImport(ctx context.Context, tx pgx.Tx, record provider.ProviderImportRecord, profile []byte) error {
	account, logical := record.Account, record.Logical
	if err := repository.checkMailboxCap(ctx, tx, account, logical); err != nil {
		return err
	}
	var identityInUse bool
	// Gmail addresses compare canonically: ada.l@gmail.com is adal@gmail.com.
	canonical := canonicalIdentitySQL("$3::text")
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox<>$2
			AND ((provider_kind='gmail' AND `+canonicalIdentitySQL("imap_username")+`=`+canonical+`) OR (provider_kind='generic' AND `+canonicalIdentitySQL("(generic_profile->>'ProviderIdentity')")+`=`+canonical+`)))
		OR EXISTS(SELECT 1 FROM node_google_provider_identities WHERE `+canonicalIdentitySQL("provider_identity_normalized")+`=`+canonical+`)`, account.String(), logical.Bytes(), record.ProviderIdentity).Scan(&identityInUse); err != nil {
		return err
	}
	if identityInUse {
		return mail.ErrConflict
	}
	if _, err := tx.Exec(ctx, insertLogicalMailboxSQL, account.String(), logical.Bytes()); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO node_search_revisions(account_id,logical_mailbox) VALUES($1,$2) ON CONFLICT DO NOTHING", account.String(), logical.Bytes()); err != nil {
		return err
	}
	var occupied bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$2)
		OR EXISTS(SELECT 1 FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2)`, account.String(), logical.Bytes()).Scan(&occupied); err != nil {
		return err
	}
	if occupied {
		return mail.ErrConflict
	}
	switch record.ProviderKind {
	case provider.ProviderGmail:
		if _, err := tx.Exec(ctx, "INSERT INTO node_google_provider_identities(account_id,provider_identity_normalized) VALUES($1,$2)", account.String(), record.ProviderIdentity); err != nil {
			return err
		}
		// An imported OAuth token belongs to the Desktop client; an app
		// password uses no OAuth client (oauth_client keeps 'web').
		oauthClient := string(provider.GoogleOAuthClientDesktop)
		if record.Session.GmailAuthentication == provider.GmailAppPassword {
			oauthClient = string(provider.GoogleOAuthClientWeb)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username,enabled,oauth_client,gmail_authentication) VALUES($1,$2,'gmail',$3,$4,true,$5,$6)", account.String(), logical.Bytes(), record.Session.IMAPUsername, record.Session.SMTPUsername, oauthClient, gmailAuthenticationColumn(record.Session.GmailAuthentication)); err != nil {
			return err
		}
	case provider.ProviderGeneric:
		if _, err := tx.Exec(ctx, "INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username,generic_profile,enabled) VALUES($1,$2,'generic',$3,$4,$5,true)", account.String(), logical.Bytes(), record.Session.IMAPUsername, record.Session.SMTPUsername, profile); err != nil {
			return err
		}
	}
	if err := claimConfiguredLogicalMailbox(ctx, tx, account, logical, true); err != nil {
		return err
	}
	for _, mailbox := range record.Catalog.Mailboxes {
		if _, err := tx.Exec(ctx, "INSERT INTO node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch,active) VALUES($1,$2,$3,1,true)", account.String(), logical.Bytes(), mailbox.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO node_provider_mailbox_roles(account_id,logical_mailbox,provider_mailbox_id,provider_epoch,special_use) VALUES($1,$2,$3,1,$4)", account.String(), logical.Bytes(), mailbox.ID, string(mailbox.SpecialUse)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, "INSERT INTO node_provider_imports(account_id,logical_mailbox,provider_identity_normalized,provider_kind,credential_digest,generation) VALUES($1,$2,$3,$4,$5,1)", account.String(), logical.Bytes(), record.ProviderIdentity, string(record.ProviderKind), record.Digest[:]); err != nil {
		return err
	}
	return upsertCredentialMeta(ctx, tx, record)
}

// upsertCredentialMeta records a committed credential's metadata (0120): the
// provider, who signed in, the grant and who imported it. A new credential
// replaces the row, so a mailbox whose subject left is signed in again.
func upsertCredentialMeta(ctx context.Context, tx pgx.Tx, record provider.ProviderImportRecord) error {
	meta, ok := record.CredentialMetadata()
	if !ok {
		return provider.ErrInvalid
	}
	digest := meta.Subject.SubjectDigest()
	var person, device *string
	if meta.ImportedBy.PersonID != ([16]byte{}) {
		value := uuid.UUID(meta.ImportedBy.PersonID).String()
		person = &value
	}
	if !meta.ImportedBy.DeviceID.IsZero() {
		value := meta.ImportedBy.DeviceID.String()
		device = &value
	}
	_, err := tx.Exec(ctx, `INSERT INTO node_mailbox_credential_meta(account_id,logical_mailbox,provider,subject_address,subject_digest,grant_kind,imported_by_person,imported_by_device)
		VALUES($1,$2,$3,$4,$5,$6,$7::uuid,$8::uuid)
		ON CONFLICT (tenant_id,account_id,logical_mailbox) DO UPDATE SET provider=EXCLUDED.provider,subject_address=EXCLUDED.subject_address,
			subject_digest=EXCLUDED.subject_digest,grant_kind=EXCLUDED.grant_kind,imported_by_person=EXCLUDED.imported_by_person,
			imported_by_device=EXCLUDED.imported_by_device,imported_at=clock_timestamp(),subject_left_at=NULL`,
		record.Account.String(), record.Logical.Bytes(), string(meta.Provider), meta.Subject.Address, digest[:], string(meta.Grant), person, device)
	return err
}

// MarkCredentialSubjectLeft is the offboarding step for credentials (design
// §2.6): when person leaves a team tenant, every mailbox credential they
// imported in account is parked. Each such mailbox's provider views are
// blocked with authentication, so its sync stops (an operator unblock skips
// it), and the account
// reads authentication_required with reason credential_subject_left until
// someone still in the team signs it in again (a new credential replaces the
// row and clears both). It reports how many mailboxes it marked; a repeat
// marks none.
func (repository *Repository) MarkCredentialSubjectLeft(ctx context.Context, account identity.AccountID, person [16]byte) (int, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || person == ([16]byte{}) {
		return 0, provider.ErrInvalid
	}
	marked := 0
	err := repository.transact(ctx, func(tx pgx.Tx) error {
		marked = 0
		if err := lockProviderImportAccount(ctx, tx, account); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `UPDATE node_mailbox_credential_meta SET subject_left_at=clock_timestamp()
			WHERE account_id=$1 AND imported_by_person=$2::uuid AND subject_left_at IS NULL RETURNING logical_mailbox`, account.String(), uuid.UUID(person).String())
		if err != nil {
			return err
		}
		var logicals [][]byte
		for rows.Next() {
			var logical []byte
			if err := rows.Scan(&logical); err != nil {
				rows.Close()
				return err
			}
			logicals = append(logicals, logical)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, logical := range logicals {
			if _, err := tx.Exec(ctx, "UPDATE node_provider_mailboxes SET blocked_error_tag='authentication',next_attempt_at=NULL WHERE account_id=$1 AND logical_mailbox=$2", account.String(), logical); err != nil {
				return err
			}
		}
		marked = len(logicals)
		return nil
	})
	if err != nil {
		return 0, providerImportError(err)
	}
	return marked, nil
}

// replaceProviderImport accepts a new credential for the same identity and
// the same required role mailboxes (inbox, sent, drafts, trash). A different
// required mapping is a different account shape: the client removes and
// imports again instead. Optional roles follow the new catalog, also when the
// credential digest is unchanged (reported true only for a new digest).
func replaceProviderImport(ctx context.Context, tx pgx.Tx, record provider.ProviderImportRecord, profile []byte, storedDigest []byte) (bool, error) {
	account, logical := record.Account, record.Logical
	var kind, gmailAuthentication string
	var enabled bool
	err := tx.QueryRow(ctx, "SELECT provider_kind,enabled,gmail_authentication FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$2 FOR UPDATE", account.String(), logical.Bytes()).Scan(&kind, &enabled, &gmailAuthentication)
	// A Gmail account keeps how it signs in, with one exception: an account
	// signed in with Google switches to an app password in place (issue #50).
	// An app password never becomes Google sign-in in place.
	requestedAuthentication := gmailAuthenticationColumn(record.Session.GmailAuthentication)
	switching := kind == string(provider.ProviderGmail) && gmailAuthentication == gmailAuthenticationColumn(provider.GmailOAuth) && record.Session.GmailAuthentication == provider.GmailAppPassword
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (!enabled || kind != string(record.ProviderKind) || gmailAuthentication != requestedAuthentication && !switching) {
		return false, mail.ErrConflict
	}
	if err != nil {
		return false, err
	}
	rows, err := loadProviderImportMailboxRows(ctx, tx, account, logical)
	if err != nil {
		return false, err
	}
	storedRoles := make(map[provider.SpecialUse]string, len(rows))
	for _, row := range rows {
		if row.role != provider.SpecialUseNone {
			storedRoles[row.role] = row.id
		}
	}
	for _, mailbox := range record.Catalog.Mailboxes {
		if requiredImportRole(mailbox.SpecialUse) && storedRoles[mailbox.SpecialUse] != mailbox.ID {
			return false, mail.ErrConflict
		}
	}
	if err := claimConfiguredLogicalMailbox(ctx, tx, account, logical, false); err != nil {
		return false, err
	}
	// The record's catalog was discovered for this commit, so its optional
	// roles apply even when the credential itself is unchanged. The import
	// contract's state describes the credential and has no roles-only value.
	if err := replaceOptionalImportRoles(ctx, tx, record, rows); err != nil {
		return false, err
	}
	if string(storedDigest) == string(record.Digest[:]) {
		return false, nil
	}
	if err := upsertCredentialMeta(ctx, tx, record); err != nil {
		return false, err
	}
	if record.ProviderKind == provider.ProviderGeneric {
		if _, err := tx.Exec(ctx, "UPDATE node_provider_session_configs SET imap_username=$3,smtp_username=$4,generic_profile=$5 WHERE account_id=$1 AND logical_mailbox=$2", account.String(), logical.Bytes(), record.Session.IMAPUsername, record.Session.SMTPUsername, profile); err != nil {
			return false, err
		}
	}
	if switching {
		// As createProviderImport stores an app password: no OAuth client
		// (oauth_client keeps 'web').
		if _, err := tx.Exec(ctx, "UPDATE node_provider_session_configs SET gmail_authentication=$3,oauth_client=$4 WHERE account_id=$1 AND logical_mailbox=$2", account.String(), logical.Bytes(), requestedAuthentication, string(provider.GoogleOAuthClientWeb)); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE node_provider_imports SET credential_digest=$3,generation=generation+1,updated_at=clock_timestamp() WHERE account_id=$1 AND logical_mailbox=$2", account.String(), logical.Bytes(), record.Digest[:]); err != nil {
		return false, err
	}
	// The replaced credential is retried at once; the account reads ready
	// again after its next successful sync. Every durable block clears, not
	// only an authentication one: a TLS, protocol or availability block may
	// belong to the replaced credential's session, and a still-present fault
	// simply blocks again. Rows only in backoff keep their retry deadline.
	if _, err := tx.Exec(ctx, "UPDATE node_provider_mailboxes SET blocked_error_tag=NULL,failure_count=0,next_attempt_at=NULL WHERE account_id=$1 AND logical_mailbox=$2 AND blocked_error_tag IS NOT NULL", account.String(), logical.Bytes()); err != nil {
		return false, err
	}
	return true, nil
}

// replaceOptionalImportRoles makes the optional roles match a replacing
// catalog whose required roles already match. A mailbox losing its optional
// role keeps syncing without one ('none'), since deactivating it would hide
// its synced messages; a newly named mailbox is activated at its next epoch.
func replaceOptionalImportRoles(ctx context.Context, tx pgx.Tx, record provider.ProviderImportRecord, rows []providerImportMailboxRow) error {
	account, logical := record.Account, record.Logical
	wanted := make(map[string]provider.SpecialUse, len(record.Catalog.Mailboxes))
	for _, mailbox := range record.Catalog.Mailboxes {
		wanted[mailbox.ID] = mailbox.SpecialUse
	}
	active := make(map[string]providerImportMailboxRow, len(rows))
	// Clear stale optional roles first: a role is unique per logical mailbox.
	for _, row := range rows {
		active[row.id] = row
		if row.role == provider.SpecialUseNone || requiredImportRole(row.role) || wanted[row.id] == row.role {
			continue
		}
		if _, err := tx.Exec(ctx, "UPDATE node_provider_mailbox_roles SET special_use='none',assigned_at=clock_timestamp() WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND provider_epoch=$4", account.String(), logical.Bytes(), row.id, row.epoch); err != nil {
			return err
		}
	}
	for _, mailbox := range record.Catalog.Mailboxes {
		row, ok := active[mailbox.ID]
		switch {
		case ok && row.role == mailbox.SpecialUse:
			continue
		case ok:
			if _, err := tx.Exec(ctx, `INSERT INTO node_provider_mailbox_roles(account_id,logical_mailbox,provider_mailbox_id,provider_epoch,special_use) VALUES($1,$2,$3,$4,$5)
				ON CONFLICT(tenant_id,account_id,logical_mailbox,provider_mailbox_id,provider_epoch) DO UPDATE SET special_use=EXCLUDED.special_use,assigned_at=clock_timestamp()`, account.String(), logical.Bytes(), mailbox.ID, row.epoch, string(mailbox.SpecialUse)); err != nil {
				return err
			}
		default:
			var epoch uint64
			if err := tx.QueryRow(ctx, "INSERT INTO node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch,active) SELECT $1,$2,$3,COALESCE(max(epoch),0)+1,true FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 RETURNING epoch", account.String(), logical.Bytes(), mailbox.ID).Scan(&epoch); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO node_provider_mailbox_roles(account_id,logical_mailbox,provider_mailbox_id,provider_epoch,special_use) VALUES($1,$2,$3,$4,$5)", account.String(), logical.Bytes(), mailbox.ID, epoch, string(mailbox.SpecialUse)); err != nil {
				return err
			}
		}
	}
	return nil
}

func requiredImportRole(role provider.SpecialUse) bool {
	for _, required := range requiredImportRoles {
		if role == required {
			return true
		}
	}
	return false
}

func loadProviderImport(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) (provider.ProviderImportRecord, bool, error) {
	var providerIdentity, providerKind string
	var digest []byte
	var configKind, imapUsername, smtpUsername, oauthClient, gmailAuthentication *string
	var rawProfile []byte
	var enabled *bool
	err := tx.QueryRow(ctx, `SELECT imports.provider_identity_normalized,imports.provider_kind,imports.credential_digest,
			config.provider_kind,config.imap_username,config.smtp_username,config.generic_profile,config.oauth_client,config.enabled,config.gmail_authentication
		FROM node_provider_imports AS imports
		LEFT JOIN node_provider_session_configs AS config ON config.account_id=imports.account_id AND config.logical_mailbox=imports.logical_mailbox
		WHERE imports.account_id=$1 AND imports.logical_mailbox=$2`, account.String(), logical.Bytes()).Scan(&providerIdentity, &providerKind, &digest, &configKind, &imapUsername, &smtpUsername, &rawProfile, &oauthClient, &enabled, &gmailAuthentication)
	if errors.Is(err, pgx.ErrNoRows) {
		return provider.ProviderImportRecord{}, false, nil
	}
	if err != nil {
		return provider.ProviderImportRecord{}, false, err
	}
	if configKind == nil || enabled == nil || !*enabled || *configKind != providerKind || len(digest) != 32 {
		return provider.ProviderImportRecord{}, false, mail.ErrConflict
	}
	record := provider.ProviderImportRecord{Account: account, Logical: logical, ProviderIdentity: providerIdentity, ProviderKind: provider.ProviderKind(providerKind)}
	copy(record.Digest[:], digest)
	record.Session = provider.SessionConfig{Account: account, Logical: logical, Provider: record.ProviderKind, IMAPUsername: *imapUsername, SMTPUsername: *smtpUsername}
	if record.Session.GoogleOAuthClient, err = sessionOAuthClient(*oauthClient); err != nil {
		return provider.ProviderImportRecord{}, false, err
	}
	if record.Session.GmailAuthentication, err = sessionGmailAuthentication(*gmailAuthentication); err != nil {
		return provider.ProviderImportRecord{}, false, err
	}
	if record.ProviderKind == provider.ProviderGeneric {
		if len(rawProfile) == 0 || json.Unmarshal(rawProfile, &record.Session.Generic) != nil {
			return provider.ProviderImportRecord{}, false, mail.ErrConflict
		}
	}
	rows, err := loadProviderImportMailboxRows(ctx, tx, account, logical)
	if err != nil {
		return provider.ProviderImportRecord{}, false, err
	}
	for _, row := range rows {
		// A mailbox whose optional role a replace dropped stays listed but is
		// no longer part of the role catalog.
		if row.role == provider.SpecialUseNone {
			continue
		}
		record.Catalog.Mailboxes = append(record.Catalog.Mailboxes, provider.ProviderMailboxDescriptor{ID: row.id, DisplayName: row.id, Selectable: true, SpecialUse: row.role})
	}
	if _, err := validProviderImportRecord(record); err != nil {
		return provider.ProviderImportRecord{}, false, mail.ErrConflict
	}
	if record.Mailboxes, err = providerImportMailboxes(account, logical, record.ProviderKind, record.Session.Generic, rows); err != nil {
		return provider.ProviderImportRecord{}, false, err
	}
	return record, true, nil
}

type providerImportMailboxRow struct {
	id    string
	epoch uint64
	role  provider.SpecialUse
}

func loadProviderImportMailboxRows(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) ([]providerImportMailboxRow, error) {
	rows, err := tx.Query(ctx, `SELECT provider.provider_mailbox_id,provider.epoch,COALESCE(role.special_use,'none')
		FROM node_provider_mailboxes AS provider
		LEFT JOIN node_provider_mailbox_roles AS role ON role.account_id=provider.account_id AND role.logical_mailbox=provider.logical_mailbox AND role.provider_mailbox_id=provider.provider_mailbox_id AND role.provider_epoch=provider.epoch
		WHERE provider.account_id=$1 AND provider.logical_mailbox=$2 AND provider.active
		ORDER BY provider.provider_mailbox_id
		LIMIT $3`, account.String(), logical.Bytes(), provider.GoogleSetupMailboxLimit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]providerImportMailboxRow, 0, 8)
	for rows.Next() {
		var row providerImportMailboxRow
		var role string
		if err := rows.Scan(&row.id, &row.epoch, &role); err != nil {
			return nil, err
		}
		row.role = provider.SpecialUse(role)
		if len(result) == provider.GoogleSetupMailboxLimit || !validGoogleRole(row.role) {
			return nil, mail.ErrConflict
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// providerImportMailboxes derives the client-facing mailboxes with exactly the
// handles, display names and roles the account listing reports.
func providerImportMailboxes(account identity.AccountID, logical identity.LogicalMailboxID, kind provider.ProviderKind, profile *provider.GenericProfile, rows []providerImportMailboxRow) ([]provider.GoogleDiscoveredMailbox, error) {
	result := make([]provider.GoogleDiscoveredMailbox, 0, len(rows))
	for _, row := range rows {
		var assignment MailboxAssignment
		var err error
		switch kind {
		case provider.ProviderGmail:
			assignment, err = projectImportedGoogleMailboxAssignment(account, logical, row.id, row.role)
		case provider.ProviderGeneric:
			if profile == nil {
				return nil, mail.ErrConflict
			}
			assignment, err = projectGenericMailboxAssignment(account, logical, row.id, row.epoch, *profile, row.role)
		default:
			err = mail.ErrConflict
		}
		if err != nil {
			return nil, mail.ErrConflict
		}
		role := string(assignment.Role)
		if assignment.Role == provider.SpecialUseNone {
			role = "other"
		}
		result = append(result, provider.GoogleDiscoveredMailbox{DisplayName: assignment.DisplayName, Handle: assignment.MailboxHandle, Role: role})
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Handle < result[right].Handle })
	return result, nil
}

// projectImportedGoogleMailboxAssignment is the opaque, deterministic view of
// one imported Gmail mailbox. Imported accounts have no discovery generation;
// the handle is stable across provider UIDVALIDITY epochs and the display
// name follows the role.
func projectImportedGoogleMailboxAssignment(account identity.AccountID, logical identity.LogicalMailboxID, providerMailbox string, role provider.SpecialUse) (MailboxAssignment, error) {
	if account.IsZero() || logical == (identity.LogicalMailboxID{}) || !validGoogleText(providerMailbox, true) || !validGoogleRole(role) {
		return MailboxAssignment{}, provider.ErrConflict
	}
	hash := sha256.New()
	hash.Write([]byte("plainpost.gmail.import.mailbox.v1\x00"))
	hash.Write([]byte(account.String()))
	hash.Write([]byte{0})
	hash.Write(logical.Bytes())
	hash.Write([]byte{0})
	hash.Write([]byte(providerMailbox))
	displayName := providerMailbox
	switch role {
	case provider.SpecialUseInbox:
		displayName = "Inbox"
	case provider.SpecialUseSent:
		displayName = "Sent"
	case provider.SpecialUseDrafts:
		displayName = "Drafts"
	case provider.SpecialUseTrash:
		displayName = "Trash"
	case provider.SpecialUseJunk:
		displayName = "Spam"
	case provider.SpecialUseArchive:
		displayName = "Archive"
	case provider.SpecialUseAll:
		displayName = "All Mail"
	}
	return MailboxAssignment{LogicalMailboxID: logical, MailboxHandle: base64.RawURLEncoding.EncodeToString(hash.Sum(nil)), DisplayName: displayName, Role: role, ProviderKind: provider.ProviderGmail}, nil
}

// loadImportedGoogleMailboxAssignments lists the active assignments of
// imported Gmail accounts, which have no discovery generation.
func (repository *Repository) loadImportedGoogleMailboxAssignments(ctx context.Context, account identity.AccountID, logicalFilter *identity.LogicalMailboxID, limit int) ([]MailboxAssignment, error) {
	if limit < 0 {
		return nil, provider.ErrResourceLimit
	}
	if limit == 0 {
		return nil, nil
	}
	rows, err := repository.pool.Query(ctx, `SELECT config.logical_mailbox,logical.authority_epoch,provider.provider_mailbox_id,COALESCE(role.special_use,'none'),config.imap_username
		FROM node_provider_session_configs AS config
		JOIN node_provider_imports AS imports ON imports.account_id=config.account_id AND imports.logical_mailbox=config.logical_mailbox
		JOIN node_logical_mailboxes AS logical ON logical.account_id=config.account_id AND logical.id=config.logical_mailbox
		JOIN node_provider_mailboxes AS provider ON provider.account_id=config.account_id AND provider.logical_mailbox=config.logical_mailbox AND provider.active
		LEFT JOIN node_provider_mailbox_roles AS role ON role.account_id=provider.account_id AND role.logical_mailbox=provider.logical_mailbox AND role.provider_mailbox_id=provider.provider_mailbox_id AND role.provider_epoch=provider.epoch
		WHERE config.account_id=$1 AND config.provider_kind='gmail' AND config.enabled
		  AND ($3::bytea IS NULL OR config.logical_mailbox=$3::bytea)
		ORDER BY config.logical_mailbox,provider.provider_mailbox_id
		LIMIT $2`, account.String(), limit+1, optionalLogicalMailboxBytes(logicalFilter))
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	result := make([]MailboxAssignment, 0, 8)
	for rows.Next() {
		if len(result) == limit {
			return nil, provider.ErrResourceLimit
		}
		var rawLogical []byte
		var authorityEpoch uint64
		var providerMailbox, role, providerIdentity string
		if err := rows.Scan(&rawLogical, &authorityEpoch, &providerMailbox, &role, &providerIdentity); err != nil {
			return nil, normalizeNodeError(err)
		}
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil || !validGoogleIdentity(providerIdentity) {
			return nil, provider.ErrConflict
		}
		assignment, err := projectImportedGoogleMailboxAssignment(account, logical, providerMailbox, provider.SpecialUse(role))
		if err != nil {
			return nil, err
		}
		assignment.AuthorityEpoch, assignment.ProviderIdentity = authorityEpoch, providerIdentity
		result = append(result, assignment)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	return result, nil
}

// validProviderImportRecord checks the whole record before any statement runs
// and returns the canonical generic profile document.
func validProviderImportRecord(record provider.ProviderImportRecord) ([]byte, error) {
	session := record.Session
	if record.Account.IsZero() || record.Logical == (identity.LogicalMailboxID{}) || !validGoogleIdentity(record.ProviderIdentity) || record.Digest == ([32]byte{}) ||
		session.Account != record.Account || session.Logical != record.Logical || session.Provider != record.ProviderKind || session.CredentialGeneration != 0 {
		return nil, provider.ErrInvalid
	}
	if err := provider.ValidateSessionConfig(session); err != nil {
		return nil, provider.ErrInvalid
	}
	var profile []byte
	switch record.ProviderKind {
	case provider.ProviderGmail:
		// An imported Gmail session is either an OAuth token of the Desktop
		// client or an app password without any OAuth client.
		oauth := session.GmailAuthentication == provider.GmailOAuth && session.GoogleOAuthClient == provider.GoogleOAuthClientDesktop
		appPassword := session.GmailAuthentication == provider.GmailAppPassword && (session.GoogleOAuthClient == "" || session.GoogleOAuthClient == provider.GoogleOAuthClientWeb)
		if session.IMAPUsername != record.ProviderIdentity || session.SMTPUsername != record.ProviderIdentity || !oauth && !appPassword {
			return nil, provider.ErrInvalid
		}
	case provider.ProviderGeneric:
		if session.Generic == nil || session.Generic.ProviderIdentity != record.ProviderIdentity {
			return nil, provider.ErrInvalid
		}
		encoded, err := json.Marshal(session.Generic)
		if err != nil {
			return nil, provider.ErrInvalid
		}
		profile = encoded
	default:
		return nil, provider.ErrInvalid
	}
	mailboxes := record.Catalog.Mailboxes
	if len(mailboxes) == 0 || len(mailboxes) > provider.GoogleSetupMailboxLimit {
		return nil, provider.ErrInvalid
	}
	ids, roles := make(map[string]struct{}, len(mailboxes)), make(map[provider.SpecialUse]struct{}, len(mailboxes))
	for _, mailbox := range mailboxes {
		if !mailbox.Selectable || !validGoogleText(mailbox.ID, true) || mailbox.SpecialUse == provider.SpecialUseNone || !validGoogleRole(mailbox.SpecialUse) {
			return nil, provider.ErrInvalid
		}
		if _, duplicate := ids[mailbox.ID]; duplicate {
			return nil, provider.ErrInvalid
		}
		if _, duplicate := roles[mailbox.SpecialUse]; duplicate {
			return nil, provider.ErrInvalid
		}
		ids[mailbox.ID], roles[mailbox.SpecialUse] = struct{}{}, struct{}{}
	}
	for _, role := range requiredImportRoles {
		if _, ok := roles[role]; !ok {
			return nil, provider.ErrInvalid
		}
	}
	return profile, nil
}

// providerImportError is the import port's external error vocabulary.
func providerImportError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, provider.ErrAuthentication) {
		return provider.ErrAuthentication
	}
	return googleSetupError(err)
}

// canonicalIdentitySQL is provider.CanonicalGmailIdentity in SQL for an
// already lower-case identity expression: a gmail.com or googlemail.com
// address loses the dots and any +tag of its local part and reads as
// gmail.com; every other address is itself. It is used only to detect that two
// imports name the same mailbox; the stored and signed-in address stays the
// one the user typed.
func canonicalIdentitySQL(expression string) string {
	return "(CASE WHEN split_part(" + expression + ",'@',2) IN ('gmail.com','googlemail.com') THEN replace(split_part(split_part(" + expression + ",'@',1),'+',1),'.','')||'@gmail.com' ELSE " + expression + " END)"
}
