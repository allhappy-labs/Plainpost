package postgres

import (
	"bytes"
	"context"
	"errors"
	"math"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// IssueClientAttachmentCapability atomically creates or reuses the one opaque
// capability for an exact active projection tuple. Candidate metadata must
// match the transactionally reread current projection, then an existing tuple
// refreshes its frozen safe metadata without changing the opaque handle. This
// admits normal hydration/digest transitions while rejecting stale callers.
func (r *Repository) IssueClientAttachmentCapability(ctx context.Context, candidate attachment.CapabilityRecord) (attachment.CapabilityRecord, error) {
	if r == nil || r.pool == nil || ctx == nil || candidate.Validate() != nil {
		return attachment.CapabilityRecord{}, attachment.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return attachment.CapabilityRecord{}, err
	}
	var result attachment.CapabilityRecord
	err := r.transact(ctx, func(tx pgx.Tx) error {
		current, err := readClientCapabilityProjection(ctx, tx, candidate.AccountID, candidate.LogicalMailboxID, candidate.MessageID, candidate.PartID, candidate.Handle)
		if err != nil {
			return err
		}
		if !current.SameDescriptor(candidate) {
			return attachment.ErrConflict
		}
		digest, hasDigest := candidate.DeclaredDigest()
		metadataDigest := candidate.MetadataDigest()
		var storedHandle string
		var storedSize int64
		var storedDigest, storedMetadata []byte
		err = tx.QueryRow(ctx, `INSERT INTO node_client_attachment_capabilities(
			account_id,logical_mailbox,message_id,part_id,handle,declared_size,declared_digest,metadata_digest
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT DO NOTHING
		RETURNING handle,declared_size,declared_digest,metadata_digest`, candidate.AccountID.String(), candidate.LogicalMailboxID.Bytes(), string(candidate.MessageID), candidate.PartID, candidate.Handle, int64(candidate.Attachment.Size), nullableCapabilityDigest(digest, hasDigest), metadataDigest[:]).Scan(&storedHandle, &storedSize, &storedDigest, &storedMetadata)
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `SELECT handle,declared_size,declared_digest,metadata_digest
				FROM node_client_attachment_capabilities
				WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4 FOR UPDATE`, candidate.AccountID.String(), candidate.LogicalMailboxID.Bytes(), string(candidate.MessageID), candidate.PartID).Scan(&storedHandle, &storedSize, &storedDigest, &storedMetadata)
			if err == nil {
				err = tx.QueryRow(ctx, `UPDATE node_client_attachment_capabilities
					SET declared_size=$5,declared_digest=$6,metadata_digest=$7
					WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4
					RETURNING handle,declared_size,declared_digest,metadata_digest`, candidate.AccountID.String(), candidate.LogicalMailboxID.Bytes(), string(candidate.MessageID), candidate.PartID, int64(candidate.Attachment.Size), nullableCapabilityDigest(digest, hasDigest), metadataDigest[:]).Scan(&storedHandle, &storedSize, &storedDigest, &storedMetadata)
			}
		}
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return attachment.ErrConflict // a handle collision, not tuple reuse
			}
			return err
		}
		if storedSize < 0 || uint64(storedSize) != candidate.Attachment.Size || !sameCapabilityDigest(storedDigest, digest, hasDigest) || !bytes.Equal(storedMetadata, metadataDigest[:]) {
			return attachment.ErrConflict
		}
		result, err = attachment.NewCapabilityRecord(candidate.AccountID, candidate.LogicalMailboxID, candidate.MessageID, candidate.Attachment, storedHandle)
		return err
	})
	if err != nil {
		return attachment.CapabilityRecord{}, mapClientCapabilityError(err)
	}
	return result, nil
}

// IssueCapability satisfies attachment.CapabilityStore while retaining the
// explicit repository method name used by durable-owner tests.
func (r *Repository) IssueCapability(ctx context.Context, candidate attachment.CapabilityRecord) (attachment.CapabilityRecord, error) {
	return r.IssueClientAttachmentCapability(ctx, candidate)
}

// ResolveClientAttachmentCapability looks up only account plus handle and
// reconstructs the private tuple after checking its active projection state.
// Missing, foreign, malformed, and deleted capabilities all return ErrNotFound.
func (r *Repository) ResolveClientAttachmentCapability(ctx context.Context, account identity.AccountID, handle string) (attachment.CapabilityRecord, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() {
		return attachment.CapabilityRecord{}, attachment.ErrNotFound
	}
	if !attachment.ValidClientAttachmentCapability(handle) {
		return attachment.CapabilityRecord{}, attachment.ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return attachment.CapabilityRecord{}, err
	}
	var logicalRaw []byte
	var messageID, partID, storedHandle string
	var storedSize int64
	var storedDigest, storedMetadata []byte
	var filename, mime, disposition, contentID string
	var attachmentSize int64
	var hydrated bool
	var contentDigest []byte
	err := r.pool.QueryRow(ctx, `SELECT capability.logical_mailbox,capability.message_id,capability.part_id,capability.handle,
		capability.declared_size,capability.declared_digest,capability.metadata_digest,
		attachment.filename,attachment.mime,attachment.size,attachment.hydrated,attachment.content_digest,
		attachment.disposition,attachment.content_id
		FROM node_client_attachment_capabilities AS capability
		JOIN node_attachments AS attachment
			ON attachment.account_id=capability.account_id AND attachment.message_id=capability.message_id AND attachment.part_id=capability.part_id
		WHERE capability.account_id=$1 AND capability.handle=$2
			AND EXISTS (
				SELECT 1 FROM node_memberships AS membership
				JOIN node_provider_mailboxes AS provider
					ON provider.account_id=membership.account_id AND provider.logical_mailbox=membership.logical_mailbox
					AND provider.provider_mailbox_id=membership.provider_mailbox_id AND provider.epoch=membership.epoch AND provider.active
				WHERE membership.account_id=capability.account_id AND membership.logical_mailbox=capability.logical_mailbox
					AND membership.message_id=capability.message_id
			)
		LIMIT 1`, account.String(), handle).Scan(&logicalRaw, &messageID, &partID, &storedHandle, &storedSize, &storedDigest, &storedMetadata, &filename, &mime, &attachmentSize, &hydrated, &contentDigest, &disposition, &contentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return attachment.CapabilityRecord{}, attachment.ErrNotFound
	}
	if err != nil {
		return attachment.CapabilityRecord{}, mapClientCapabilityError(err)
	}
	logical, err := identity.NewLogicalMailboxID(logicalRaw)
	if err != nil || attachmentSize < 0 || storedSize < 0 || attachmentSize > math.MaxInt64 {
		return attachment.CapabilityRecord{}, attachment.ErrConflict
	}
	descriptor := mail.Attachment{PartID: partID, Filename: filename, MIME: mime, Size: uint64(attachmentSize), Hydrated: hydrated, ContentDigest: append([]byte(nil), contentDigest...), Disposition: mail.AttachmentDisposition(disposition), ContentID: contentID}
	record, err := attachment.NewCapabilityRecord(account, logical, mail.MessageID(messageID), descriptor, storedHandle)
	if err != nil {
		return attachment.CapabilityRecord{}, attachment.ErrConflict
	}
	digest, hasDigest := record.DeclaredDigest()
	metadataDigest := record.MetadataDigest()
	if uint64(storedSize) != record.Attachment.Size || !storedCapabilityDigestMatchesCurrent(storedDigest, digest, hasDigest) || !bytes.Equal(storedMetadata, metadataDigest[:]) || storedHandle != handle {
		return attachment.CapabilityRecord{}, attachment.ErrConflict
	}
	return record, nil
}

// ResolveCapability satisfies attachment.CapabilityStore; callers still see
// only account plus opaque handle through the attachment module.
func (r *Repository) ResolveCapability(ctx context.Context, account identity.AccountID, handle string) (attachment.CapabilityRecord, error) {
	return r.ResolveClientAttachmentCapability(ctx, account, handle)
}

func readClientCapabilityProjection(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, messageID mail.MessageID, partID, handle string) (attachment.CapabilityRecord, error) {
	var filename, mime, disposition, contentID string
	var size int64
	var hydrated bool
	var digest []byte
	err := tx.QueryRow(ctx, `SELECT attachment.filename,attachment.mime,attachment.size,attachment.hydrated,attachment.content_digest,attachment.disposition,attachment.content_id
		FROM node_attachments AS attachment
		WHERE attachment.account_id=$1 AND attachment.message_id=$2 AND attachment.part_id=$3
			AND EXISTS (
				SELECT 1 FROM node_memberships AS membership
				JOIN node_provider_mailboxes AS provider
					ON provider.account_id=membership.account_id AND provider.logical_mailbox=membership.logical_mailbox
					AND provider.provider_mailbox_id=membership.provider_mailbox_id AND provider.epoch=membership.epoch AND provider.active
				WHERE membership.account_id=attachment.account_id AND membership.logical_mailbox=$4 AND membership.message_id=attachment.message_id
			)
		FOR SHARE`, account.String(), string(messageID), partID, logical.Bytes()).Scan(&filename, &mime, &size, &hydrated, &digest, &disposition, &contentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return attachment.CapabilityRecord{}, attachment.ErrNotFound
	}
	if err != nil {
		return attachment.CapabilityRecord{}, err
	}
	if size < 0 {
		return attachment.CapabilityRecord{}, attachment.ErrConflict
	}
	return attachment.NewCapabilityRecord(account, logical, messageID, mail.Attachment{PartID: partID, Filename: filename, MIME: mime, Size: uint64(size), Hydrated: hydrated, ContentDigest: append([]byte(nil), digest...), Disposition: mail.AttachmentDisposition(disposition), ContentID: contentID}, handle)
}

func nullableCapabilityDigest(value [32]byte, present bool) any {
	if !present {
		return nil
	}
	return value[:]
}

func sameCapabilityDigest(stored []byte, expected [32]byte, present bool) bool {
	if !present {
		return stored == nil
	}
	return bytes.Equal(stored, expected[:])
}

// A nil stored digest is the durable remote-descriptor state. Once repository
// hydration has authenticated bytes, resolution may expose the current digest
// without rejecting the same handle; a non-nil persisted digest is immutable
// and must still match exactly. Reissue upgrades nil to the current digest.
func storedCapabilityDigestMatchesCurrent(stored []byte, expected [32]byte, present bool) bool {
	if stored == nil {
		return true
	}
	return present && bytes.Equal(stored, expected[:])
}

func mapClientCapabilityError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, attachment.ErrInvalid), errors.Is(err, attachment.ErrNotFound), errors.Is(err, attachment.ErrConflict), errors.Is(err, attachment.ErrUnavailable):
		return err
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		return attachment.ErrUnavailable
	}
}

var _ attachment.CapabilityStore = (*Repository)(nil)
