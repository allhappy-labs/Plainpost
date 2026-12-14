package postgres

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// providerDownloadRetention is how long hourly download counts are kept; the
// budget reads only the last 24 hours.
const providerDownloadRetention = 48 * time.Hour

// RecordProviderDownload adds bytes to one mail account's IMAP download count
// for the hour of at, and prunes its hours past retention. A mail account
// removed meanwhile is not an error: there is nothing left to count.
func (repository *Repository) RecordProviderDownload(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, at time.Time, bytes uint64) error {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) {
		return mail.ErrConflict
	}
	if bytes == 0 {
		return nil
	}
	if bytes > math.MaxInt64 {
		bytes = math.MaxInt64
	}
	hour := at.UTC().Truncate(time.Hour)
	_, err := repository.pool.Exec(ctx, `WITH pruned AS (
			DELETE FROM node_provider_download_usage WHERE account_id=$1 AND logical_mailbox=$2 AND hour_start<$5
		)
		INSERT INTO node_provider_download_usage(account_id,logical_mailbox,hour_start,bytes) VALUES($1,$2,$3,$4)
		ON CONFLICT(tenant_id,account_id,logical_mailbox,hour_start) DO UPDATE
		SET bytes=LEAST(node_provider_download_usage.bytes::numeric+excluded.bytes,9223372036854775807)::bigint`,
		account.String(), logical.Bytes(), hour, int64(bytes), hour.Add(-providerDownloadRetention))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		return nil
	}
	return normalizeNodeError(err)
}

// ProviderDownloadSince is how many bytes one mail account has downloaded
// over IMAP in the hours since since (the hour since falls in counts whole).
func (repository *Repository) ProviderDownloadSince(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, since time.Time) (uint64, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) {
		return 0, mail.ErrConflict
	}
	var total int64
	err := repository.pool.QueryRow(ctx, `SELECT LEAST(COALESCE(sum(bytes),0),9223372036854775807)::bigint FROM node_provider_download_usage
		WHERE account_id=$1 AND logical_mailbox=$2 AND hour_start>=$3`, account.String(), logical.Bytes(), since.UTC().Truncate(time.Hour)).Scan(&total)
	if err != nil {
		return 0, normalizeNodeError(err)
	}
	return uint64(total), nil
}

// TenantDownloadSince is how many bytes every mail account of the tenant in
// ctx has downloaded over IMAP in the hours since since.
func (repository *Repository) TenantDownloadSince(ctx context.Context, since time.Time) (uint64, error) {
	if repository == nil || repository.pool == nil || ctx == nil {
		return 0, mail.ErrConflict
	}
	var total int64
	err := repository.pool.QueryRow(ctx, `SELECT LEAST(COALESCE(sum(bytes::numeric),0),9223372036854775807)::bigint FROM node_provider_download_usage
		WHERE hour_start>=$1`, since.UTC().Truncate(time.Hour)).Scan(&total)
	if err != nil {
		return 0, normalizeNodeError(err)
	}
	return uint64(total), nil
}

// ProviderDownloadRow is one mail account's IMAP download in the last 24
// hours, with its provider kind ("" when it has no provider session).
type ProviderDownloadRow struct {
	MailAccount identity.LogicalMailboxID
	Provider    string
	Bytes       uint64
}

// ProviderDownloadUsage lists every mail account's IMAP download in the
// hours since since, for operations status and the readiness detail.
func (repository *Repository) ProviderDownloadUsage(ctx context.Context, since time.Time) ([]ProviderDownloadRow, error) {
	if repository == nil || repository.pool == nil || ctx == nil {
		return nil, mail.ErrConflict
	}
	rows, err := repository.pool.Query(ctx, `SELECT logical.id,COALESCE(config.provider_kind,''),
			LEAST(COALESCE((SELECT sum(usage.bytes) FROM node_provider_download_usage AS usage
				WHERE usage.account_id=logical.account_id AND usage.logical_mailbox=logical.id AND usage.hour_start>=$1),0),9223372036854775807)::bigint
		FROM node_logical_mailboxes AS logical
		LEFT JOIN node_provider_session_configs AS config ON config.account_id=logical.account_id AND config.logical_mailbox=logical.id
		ORDER BY logical.created_at,logical.id
		LIMIT $2`, since.UTC().Truncate(time.Hour), maxMailboxSyncStatusRows)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var result []ProviderDownloadRow
	for rows.Next() {
		var raw []byte
		var row ProviderDownloadRow
		var total int64
		if err := rows.Scan(&raw, &row.Provider, &total); err != nil {
			return nil, normalizeNodeError(err)
		}
		logical, err := identity.NewLogicalMailboxID(raw)
		if err != nil {
			continue
		}
		row.MailAccount, row.Bytes = logical, uint64(total)
		result = append(result, row)
	}
	return result, normalizeNodeError(rows.Err())
}
