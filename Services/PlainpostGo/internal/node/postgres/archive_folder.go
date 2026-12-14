package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ArchiveFolderCreatable reports whether the logical mailbox may get a created Archive
// folder (archivefolder.Ensurer): a generic IMAP account whose sync scope takes in new
// folders. Gmail never does: it archives to All Mail.
func (r *Repository) ArchiveFolderCreatable(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (bool, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return false, mail.ErrConflict
	}
	kind, _, err := r.sessionProviderKind(ctx, account, logical)
	if err != nil {
		return false, err
	}
	if kind != string(provider.ProviderGeneric) {
		return false, nil
	}
	return r.SyncsNewProviderMailboxes(ctx, account, logical)
}

// RegisterArchiveMailbox makes path (found or created on the provider) an active provider
// mailbox, at epoch 1 when it is new, and gives its active generation the archive role.
// mail.ErrConflict when another mailbox holds the role or path holds another one.
func (r *Repository) RegisterArchiveMailbox(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, path string) error {
	if r == nil || r.pool == nil || account.IsZero() || path == "" {
		return mail.ErrConflict
	}
	// A later epoch already active (the folder existed and was synced) is just as registered.
	if err := r.EnsureProviderMailbox(ctx, account, logical, path, 1); err != nil && !errors.Is(err, mail.ErrStaleEpoch) {
		return err
	}
	var epoch uint64
	err := r.pool.QueryRow(ctx, `SELECT epoch FROM node_provider_mailboxes
		WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND active`,
		account.String(), logical.Bytes(), path).Scan(&epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return mail.ErrNotFound
	}
	if err != nil {
		return normalizeNodeError(err)
	}
	return r.EnsureProviderMailboxRole(ctx, account, logical, path, epoch, provider.SpecialUseArchive)
}

// ArchiveMailboxRegistered reports whether an active provider mailbox has the archive
// role, synced or not, so a folder set up earlier is not created again.
func (r *Repository) ArchiveMailboxRegistered(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (bool, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return false, mail.ErrConflict
	}
	var registered bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM node_provider_mailbox_roles AS role
		JOIN node_provider_mailboxes AS box ON box.account_id=role.account_id AND box.logical_mailbox=role.logical_mailbox
			AND box.provider_mailbox_id=role.provider_mailbox_id AND box.epoch=role.provider_epoch AND box.active
		WHERE role.account_id=$1 AND role.logical_mailbox=$2 AND role.special_use=$3)`,
		account.String(), logical.Bytes(), string(provider.SpecialUseArchive)).Scan(&registered)
	if err != nil {
		return false, normalizeNodeError(err)
	}
	return registered, nil
}
