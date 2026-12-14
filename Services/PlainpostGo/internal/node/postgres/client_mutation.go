package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ResolveClientMutationMessage proves a signed logical message ID against the
// active local projection. The writer authority epoch fences the logical
// mailbox only; a provider mailbox epoch is resolved independently from the
// durable provider row and never appears in the signed operation.
func (r *Repository) ResolveClientMutationMessage(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, writerAuthorityEpoch uint64, messageID string) (provider.ProviderMessageRef, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || writerAuthorityEpoch == 0 || mail.MessageID(messageID).Validate() != nil {
		return provider.ProviderMessageRef{}, mail.ErrNotFound
	}
	tx, err := r.beginClientMutationSnapshot(ctx)
	if err != nil {
		return provider.ProviderMessageRef{}, err
	}
	defer tx.Rollback(ctx)
	if err := resolveClientMutationAuthority(ctx, tx, account, logical, writerAuthorityEpoch); err != nil {
		return provider.ProviderMessageRef{}, err
	}
	var providerID, rawID string
	var providerEpoch uint64
	var observedUIDValidity *uint32
	err = tx.QueryRow(ctx, `
		SELECT membership.provider_mailbox_id,membership.epoch,membership.raw_id,provider.observed_uid_validity
		FROM node_memberships AS membership
		JOIN node_provider_mailboxes AS provider
			ON provider.account_id=membership.account_id
			AND provider.logical_mailbox=membership.logical_mailbox
			AND provider.provider_mailbox_id=membership.provider_mailbox_id
			AND provider.epoch=membership.epoch
			AND provider.active
		WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND membership.message_id=$3
		ORDER BY membership.provider_mailbox_id,membership.epoch,membership.raw_id
		LIMIT 1`, account.String(), logical.Bytes(), messageID).Scan(&providerID, &providerEpoch, &rawID, &observedUIDValidity)
	if errors.Is(err, pgx.ErrNoRows) {
		return provider.ProviderMessageRef{}, mail.ErrNotFound
	}
	if err != nil {
		return provider.ProviderMessageRef{}, normalizeNodeError(err)
	}
	result := provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: providerID, Epoch: providerEpoch}}, RawID: rawID}
	if result.Mailbox.Validate() != nil || rawID == "" || observedUIDValidity == nil || *observedUIDValidity == 0 {
		return provider.ProviderMessageRef{}, mail.ErrNotFound
	}
	result.Mailbox.ExpectedUIDValidity = *observedUIDValidity
	if err := tx.Commit(ctx); err != nil {
		return provider.ProviderMessageRef{}, normalizeNodeError(err)
	}
	return result, nil
}

// ResolveClientMutationSpecialUseMailbox resolves only an accepted semantic
// special-use role through the active durable provider catalog.
func (r *Repository) ResolveClientMutationSpecialUseMailbox(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, writerAuthorityEpoch uint64, specialUse provider.SpecialUse) (provider.MailboxRef, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || writerAuthorityEpoch == 0 || !clientMutationSpecialUse(specialUse) {
		return provider.MailboxRef{}, mail.ErrNotFound
	}
	tx, err := r.beginClientMutationSnapshot(ctx)
	if err != nil {
		return provider.MailboxRef{}, err
	}
	defer tx.Rollback(ctx)
	if err := resolveClientMutationAuthority(ctx, tx, account, logical, writerAuthorityEpoch); err != nil {
		return provider.MailboxRef{}, err
	}
	var providerID string
	var providerEpoch uint64
	var observedUIDValidity *uint32
	var observable bool
	err = tx.QueryRow(ctx, `
		SELECT provider.provider_mailbox_id,provider.epoch,provider.observed_uid_validity,`+mailboxObservableSQL+`
		FROM node_provider_mailbox_roles AS role
		JOIN node_provider_mailboxes AS provider
			ON provider.account_id=role.account_id
			AND provider.logical_mailbox=role.logical_mailbox
			AND provider.provider_mailbox_id=role.provider_mailbox_id
			AND provider.epoch=role.provider_epoch
			AND provider.active
		WHERE role.account_id=$1 AND role.logical_mailbox=$2 AND role.special_use=$3
		ORDER BY provider.provider_mailbox_id,provider.epoch
		LIMIT 1`, account.String(), logical.Bytes(), string(specialUse)).Scan(&providerID, &providerEpoch, &observedUIDValidity, &observable)
	if errors.Is(err, pgx.ErrNoRows) {
		return provider.MailboxRef{}, mail.ErrNotFound
	}
	if err != nil {
		return provider.MailboxRef{}, normalizeNodeError(err)
	}
	result := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: providerID, Epoch: providerEpoch}}
	if result.Validate() != nil {
		return provider.MailboxRef{}, mail.ErrNotFound
	}
	if observedUIDValidity == nil || *observedUIDValidity == 0 {
		return provider.MailboxRef{}, unobservedMailbox(observable)
	}
	result.ExpectedUIDValidity = *observedUIDValidity
	if err := tx.Commit(ctx); err != nil {
		return provider.MailboxRef{}, normalizeNodeError(err)
	}
	return result, nil
}

// ResolveClientMutationMailboxPath resolves a move destination named by the
// mailbox path the Node publishes in mirror coordinates (the provider's LIST
// name) to an active provider mailbox of the same logical mailbox. A path the
// Node does not hold active for that logical mailbox is not found; the signed
// path itself never reaches the provider.
func (r *Repository) ResolveClientMutationMailboxPath(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, writerAuthorityEpoch uint64, path string) (provider.MailboxRef, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || writerAuthorityEpoch == 0 || path == "" {
		return provider.MailboxRef{}, mail.ErrNotFound
	}
	tx, err := r.beginClientMutationSnapshot(ctx)
	if err != nil {
		return provider.MailboxRef{}, err
	}
	defer tx.Rollback(ctx)
	if err := resolveClientMutationAuthority(ctx, tx, account, logical, writerAuthorityEpoch); err != nil {
		return provider.MailboxRef{}, err
	}
	var providerID string
	var providerEpoch uint64
	var observedUIDValidity *uint32
	var observable bool
	err = tx.QueryRow(ctx, `
		SELECT provider.provider_mailbox_id,provider.epoch,provider.observed_uid_validity,`+mailboxObservableSQL+`
		FROM node_provider_mailboxes AS provider
		WHERE provider.account_id=$1 AND provider.logical_mailbox=$2 AND provider.provider_mailbox_id=$3 AND provider.active
		ORDER BY provider.epoch DESC
		LIMIT 1`, account.String(), logical.Bytes(), path).Scan(&providerID, &providerEpoch, &observedUIDValidity, &observable)
	if errors.Is(err, pgx.ErrNoRows) {
		return provider.MailboxRef{}, mail.ErrNotFound
	}
	if err != nil {
		return provider.MailboxRef{}, normalizeNodeError(err)
	}
	result := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: providerID, Epoch: providerEpoch}}
	if result.Validate() != nil {
		return provider.MailboxRef{}, mail.ErrNotFound
	}
	if observedUIDValidity == nil || *observedUIDValidity == 0 {
		return provider.MailboxRef{}, unobservedMailbox(observable)
	}
	result.ExpectedUIDValidity = *observedUIDValidity
	if err := tx.Commit(ctx); err != nil {
		return provider.MailboxRef{}, normalizeNodeError(err)
	}
	return result, nil
}

// mailboxObservableSQL is whether a provider mailbox (aliased provider)
// without a UIDVALIDITY can still get one: its sync is not parked on a
// blocked error and its first baseline has not finished.
const mailboxObservableSQL = `(provider.blocked_error_tag IS NULL AND provider.baseline_state<>'complete')`

// unobservedMailbox is the answer for an active mailbox without a
// UIDVALIDITY. While its first sync can still observe it (observable), it is
// ErrNotFound wrapping ErrMailboxNotObserved, which a caller that can wait
// treats as "not yet"; otherwise (blocked, or baselined without one) it is a
// plain, permanent ErrNotFound.
func unobservedMailbox(observable bool) error {
	if observable {
		return fmt.Errorf("%w: %w", mail.ErrNotFound, mail.ErrMailboxNotObserved)
	}
	return mail.ErrNotFound
}

// ResolveClientMutationDraft proves that a signed draft belongs to the exact
// current logical writer authority and returns its active durable provider
// mailbox plus private remote UIDVALIDITY. Delete may safely read before
// Record to derive immutable evidence, then prepare re-reads/CASes after the
// child owns the mutable draft transition.
func (r *Repository) ResolveClientMutationDraft(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, writerAuthorityEpoch uint64, draftID mail.DraftID) (provider.MailboxRef, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || writerAuthorityEpoch == 0 || draftID.Validate() != nil {
		return provider.MailboxRef{}, mail.ErrNotFound
	}
	tx, err := r.beginClientMutationSnapshot(ctx)
	if err != nil {
		return provider.MailboxRef{}, err
	}
	defer tx.Rollback(ctx)
	if err := resolveClientMutationAuthority(ctx, tx, account, logical, writerAuthorityEpoch); err != nil {
		return provider.MailboxRef{}, err
	}
	var providerID string
	var providerEpoch uint64
	var observedUIDValidity *uint32
	err = tx.QueryRow(ctx, `
		SELECT draft.provider_mailbox_id,draft.provider_epoch,provider.observed_uid_validity
		FROM node_drafts AS draft
		JOIN node_provider_mailboxes AS provider
			ON provider.account_id=draft.account_id
			AND provider.logical_mailbox=draft.logical_mailbox
			AND provider.provider_mailbox_id=draft.provider_mailbox_id
			AND provider.epoch=draft.provider_epoch
			AND provider.active
		WHERE draft.account_id=$1 AND draft.id=$2 AND draft.logical_mailbox=$3
		  AND draft.provider_mailbox_id IS NOT NULL
		  AND draft.provider_epoch IS NOT NULL
		  AND draft.provider_raw_id IS NOT NULL`, account.String(), string(draftID), logical.Bytes()).Scan(&providerID, &providerEpoch, &observedUIDValidity)
	if errors.Is(err, pgx.ErrNoRows) {
		return provider.MailboxRef{}, mail.ErrNotFound
	}
	if err != nil {
		return provider.MailboxRef{}, normalizeNodeError(err)
	}
	result := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: providerID, Epoch: providerEpoch}}
	if result.Validate() != nil || observedUIDValidity == nil || *observedUIDValidity == 0 {
		return provider.MailboxRef{}, mail.ErrNotFound
	}
	result.ExpectedUIDValidity = *observedUIDValidity
	if err := tx.Commit(ctx); err != nil {
		return provider.MailboxRef{}, normalizeNodeError(err)
	}
	return result, nil
}

// ResolveClientMutationDraftForSubmit proves only the signed submit's account,
// logical mailbox, writer authority, and durable draft existence. SMTP has no
// mailbox UID namespace, so this deliberately does not join an active provider
// row or require observed UIDVALIDITY. Send later re-reads/CASes the exact
// persisted draft revision after its child receipt is recorded.
func (r *Repository) ResolveClientMutationDraftForSubmit(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, writerAuthorityEpoch uint64, draftID mail.DraftID) error {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || writerAuthorityEpoch == 0 || draftID.Validate() != nil {
		return mail.ErrNotFound
	}
	tx, err := r.beginClientMutationSnapshot(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := resolveClientMutationAuthority(ctx, tx, account, logical, writerAuthorityEpoch); err != nil {
		return err
	}
	var found bool
	err = tx.QueryRow(ctx, `
		SELECT true
		FROM node_drafts
		WHERE account_id=$1 AND id=$2 AND logical_mailbox=$3`, account.String(), string(draftID), logical.Bytes()).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return mail.ErrNotFound
	}
	if err != nil || !found {
		if err != nil {
			return normalizeNodeError(err)
		}
		return mail.ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return normalizeNodeError(err)
	}
	return nil
}

// ResolveClientMutationLabel proves a frozen projected label ID through at
// least one active membership. Multiple matching rows must carry exactly the
// same durable display data; inconsistent projection data is corruption, not
// an excuse to guess a provider label.
func (r *Repository) ResolveClientMutationLabel(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, writerAuthorityEpoch uint64, labelID string) (mail.ProviderLabel, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || writerAuthorityEpoch == 0 || (mail.ProviderLabel{ID: labelID}).Validate() != nil {
		return mail.ProviderLabel{}, mail.ErrNotFound
	}
	tx, err := r.beginClientMutationSnapshot(ctx)
	if err != nil {
		return mail.ProviderLabel{}, err
	}
	defer tx.Rollback(ctx)
	if err := resolveClientMutationAuthority(ctx, tx, account, logical, writerAuthorityEpoch); err != nil {
		return mail.ProviderLabel{}, err
	}
	if labelID == "FLAGGED" {
		var generic bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM node_provider_session_configs
				WHERE account_id=$1 AND logical_mailbox=$2 AND provider_kind='generic' AND enabled
			)`, account.String(), logical.Bytes()).Scan(&generic); err != nil {
			return mail.ProviderLabel{}, normalizeNodeError(err)
		}
		if generic {
			if err := tx.Commit(ctx); err != nil {
				return mail.ProviderLabel{}, normalizeNodeError(err)
			}
			return mail.ProviderLabel{ID: "FLAGGED", DisplayName: "Flagged"}, nil
		}
	}
	rows, err := tx.Query(ctx, `
		SELECT label.value->>'id',label.value->>'display_name'
		FROM node_memberships AS membership
		JOIN node_provider_mailboxes AS provider
			ON provider.account_id=membership.account_id
			AND provider.logical_mailbox=membership.logical_mailbox
			AND provider.provider_mailbox_id=membership.provider_mailbox_id
			AND provider.epoch=membership.epoch
			AND provider.active
		CROSS JOIN LATERAL jsonb_array_elements(membership.labels) AS label(value)
		WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND label.value->>'id'=$3
		ORDER BY label.value->>'display_name',membership.provider_mailbox_id,membership.epoch,membership.raw_id`, account.String(), logical.Bytes(), labelID)
	if err != nil {
		return mail.ProviderLabel{}, normalizeNodeError(err)
	}
	defer rows.Close()
	var result mail.ProviderLabel
	found := false
	for rows.Next() {
		var value mail.ProviderLabel
		if err := rows.Scan(&value.ID, &value.DisplayName); err != nil {
			return mail.ProviderLabel{}, normalizeNodeError(err)
		}
		if value.ID != labelID || value.Validate() != nil {
			return mail.ProviderLabel{}, mail.ErrConflict
		}
		if !found {
			result, found = value, true
			continue
		}
		if value != result {
			return mail.ProviderLabel{}, mail.ErrConflict
		}
	}
	if err := rows.Err(); err != nil {
		return mail.ProviderLabel{}, normalizeNodeError(err)
	}
	if !found {
		return mail.ProviderLabel{}, mail.ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return mail.ProviderLabel{}, normalizeNodeError(err)
	}
	return result, nil
}

func (r *Repository) beginClientMutationSnapshot(ctx context.Context) (pgx.Tx, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	return tx, nil
}

func resolveClientMutationAuthority(ctx context.Context, source pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, writerAuthorityEpoch uint64) error {
	var current uint64
	err := source.QueryRow(ctx, "SELECT authority_epoch FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2", account.String(), logical.Bytes()).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return mail.ErrNotFound
	}
	if err != nil {
		return normalizeNodeError(err)
	}
	if current != writerAuthorityEpoch {
		return mail.ErrStaleEpoch
	}
	return nil
}

func clientMutationSpecialUse(value provider.SpecialUse) bool {
	switch value {
	case provider.SpecialUseInbox, provider.SpecialUseSent, provider.SpecialUseDrafts, provider.SpecialUseTrash, provider.SpecialUseJunk, provider.SpecialUseArchive, provider.SpecialUseAll:
		return true
	default:
		return false
	}
}
