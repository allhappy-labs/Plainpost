package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// bulkMailSweepSQL is Get Me To Zero's selection on the Node (bulk_mail jobs): every Inbox
// message, in one logical mailbox, of a conversation (thread) whose newest Inbox message
// arrived before the cutoff, leaving out conversations with an unseen Inbox message ($4,
// keep unread) or a flagged one ($5, keep starred). Deleted copies and tombstoned messages
// are not Inbox mail. Mail that arrives later is newer than the cutoff, so it never joins.
const bulkMailSweepSQL = `WITH inbox AS (
		SELECT msg.id, msg.thread_id, msg.received_at,
			NOT (membership.flags ? 'seen') AS unread, membership.flags ? 'flagged' AS flagged
		FROM node_memberships membership` + inboxMembershipJoin + `
		JOIN node_messages msg ON msg.account_id=membership.account_id AND msg.id=membership.message_id
		WHERE membership.account_id=$1 AND membership.logical_mailbox=$2
			AND NOT (membership.flags ? 'deleted')
			AND NOT EXISTS (SELECT 1 FROM node_tombstones tombstone WHERE tombstone.account_id=membership.account_id AND tombstone.message_id=membership.message_id)
	), threads AS (
		SELECT thread_id FROM inbox GROUP BY thread_id
		HAVING max(received_at) < $3 AND NOT ($4 AND bool_or(unread)) AND NOT ($5 AND bool_or(flagged))
	)
	SELECT DISTINCT inbox.id FROM inbox JOIN threads USING (thread_id) ORDER BY inbox.id`

// BulkMailSweepMessageIDs lists a sweep's messages (bulkMailSweepSQL), sorted, in tx.
func (r *Repository) BulkMailSweepMessageIDs(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, cutoff time.Time, keepUnread, keepStarred bool) ([]string, error) {
	if r == nil || tx == nil || account.IsZero() {
		return nil, mail.ErrConflict
	}
	return collectMessageIDs(tx.Query(ctx, bulkMailSweepSQL, account.String(), logical.Bytes(), cutoff.UTC(), keepUnread, keepStarred))
}

// BulkMailOwnedMessageIDs lists, sorted, those of ids that have a copy in an active provider
// mailbox of logical and are not tombstoned; unknown IDs (and other accounts') are left out
// without saying which.
func (r *Repository) BulkMailOwnedMessageIDs(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, ids []string) ([]string, error) {
	if r == nil || tx == nil || account.IsZero() {
		return nil, mail.ErrConflict
	}
	return collectMessageIDs(tx.Query(ctx, `SELECT DISTINCT membership.message_id
		FROM node_memberships membership
		JOIN node_provider_mailboxes provider ON provider.account_id=membership.account_id
			AND provider.logical_mailbox=membership.logical_mailbox AND provider.provider_mailbox_id=membership.provider_mailbox_id
			AND provider.epoch=membership.epoch AND provider.active
		WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND membership.message_id = ANY($3)
			AND NOT EXISTS (SELECT 1 FROM node_tombstones tombstone WHERE tombstone.account_id=membership.account_id AND tombstone.message_id=membership.message_id)
		ORDER BY membership.message_id`, account.String(), logical.Bytes(), ids))
}

func collectMessageIDs(rows pgx.Rows, err error) ([]string, error) {
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, normalizeNodeError(err)
		}
		ids = append(ids, id)
	}
	return ids, normalizeNodeError(rows.Err())
}

// BulkMailJobRow is one bulk_mail job as POST /v1/bulk-mail-jobs/read reads it: its scheduler state, its payload
// and the actions its first run queued (IngestActionStatus's rows, oldest first; none before that run).
type BulkMailJobRow struct {
	State   string
	Payload []byte
	Actions []IngestActionState
}

// BulkMailJob reads the account's bulk_mail job jobID in logical and its queued actions in one snapshot, so the
// state and the actions agree. A job of another kind, mailbox or account is mail.ErrNotFound, like a missing one.
func (r *Repository) BulkMailJob(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, jobID string) (BulkMailJobRow, error) {
	if r == nil || r.pool == nil || account.IsZero() || jobID == "" {
		return BulkMailJobRow{}, mail.ErrConflict
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return BulkMailJobRow{}, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	var row BulkMailJobRow
	err = tx.QueryRow(ctx, `SELECT state,payload FROM node_scheduled_jobs WHERE account_id=$1 AND id=$2 AND logical_mailbox=$3 AND kind=$4`,
		account.String(), jobID, logical.Bytes(), scheduler.KindBulkMail).Scan(&row.State, &row.Payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return BulkMailJobRow{}, mail.ErrNotFound
	}
	if err != nil {
		return BulkMailJobRow{}, normalizeNodeError(err)
	}
	rows, err := tx.Query(ctx, `SELECT id::text,message_id,state,COALESCE(last_error,''),completed_at FROM node_ingest_actions
		WHERE account_id=$1 AND source=$2 AND source_ref=$3 ORDER BY created_at`, account.String(), ingest.BulkMailSource, jobID)
	if err != nil {
		return BulkMailJobRow{}, normalizeNodeError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var state IngestActionState
		var completed *time.Time
		if err := rows.Scan(&state.ID, &state.MessageID, &state.State, &state.LastError, &completed); err != nil {
			return BulkMailJobRow{}, normalizeNodeError(err)
		}
		if completed != nil {
			state.CompletedAt = completed.UTC()
		}
		row.Actions = append(row.Actions, state)
	}
	if err := rows.Err(); err != nil {
		return BulkMailJobRow{}, normalizeNodeError(err)
	}
	return row, nil
}
