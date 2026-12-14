package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// maxMailboxSyncStatusRows bounds one operator status listing.
const maxMailboxSyncStatusRows = 2000

// MailboxSyncSummary counts the active provider mailboxes by sync state for
// the admin readiness detail. It carries counts and closed error tags only:
// no account, mailbox or provider name.
type MailboxSyncSummary struct {
	Total              int
	BaselineIncomplete int
	// Blocked counts mailboxes parked on blocked_error_tag, by tag.
	Blocked map[string]int
	// Retrying counts unblocked mailboxes with failures, by last_error_tag
	// ("unknown" when none was recorded).
	Retrying map[string]int
	// Downloads is each mail account's IMAP download in the last 24 hours.
	Downloads []ProviderDownloadRow
}

// MailboxSyncSummary reads the mailbox checkpoint table without locking it.
func (repository *Repository) MailboxSyncSummary(ctx context.Context) (MailboxSyncSummary, error) {
	if repository == nil || repository.pool == nil || ctx == nil {
		return MailboxSyncSummary{}, mail.ErrConflict
	}
	rows, err := repository.pool.Query(ctx, `SELECT
			CASE WHEN blocked_error_tag IS NOT NULL THEN 'blocked' WHEN failure_count>0 THEN 'retrying' ELSE 'current' END,
			COALESCE(blocked_error_tag,last_error_tag,'unknown'),
			baseline_state<>'complete',
			count(*)
		FROM node_provider_mailboxes
		WHERE active
		GROUP BY 1,2,3`)
	if err != nil {
		return MailboxSyncSummary{}, normalizeNodeError(err)
	}
	defer rows.Close()
	summary := MailboxSyncSummary{Blocked: map[string]int{}, Retrying: map[string]int{}}
	for rows.Next() {
		var state, tag string
		var incomplete bool
		var count int
		if err := rows.Scan(&state, &tag, &incomplete, &count); err != nil {
			return MailboxSyncSummary{}, normalizeNodeError(err)
		}
		summary.Total += count
		if incomplete {
			summary.BaselineIncomplete += count
		}
		switch state {
		case "blocked":
			summary.Blocked[tag] += count
		case "retrying":
			summary.Retrying[tag] += count
		}
	}
	if err := rows.Err(); err != nil {
		return MailboxSyncSummary{}, normalizeNodeError(err)
	}
	if summary.Downloads, err = repository.ProviderDownloadUsage(ctx, time.Now().Add(-24*time.Hour)); err != nil {
		return MailboxSyncSummary{}, err
	}
	return summary, nil
}

// MailboxSyncStatusRow is one active provider mailbox for the operations
// status command. Handle is an opaque, stable reference to the provider
// mailbox; the provider mailbox name never leaves this package.
type MailboxSyncStatusRow struct {
	MailAccount      identity.LogicalMailboxID
	Handle           string
	Role             string
	BaselineComplete bool
	FailureCount     uint32
	LastErrorTag     string
	BlockedErrorTag  string
	NextAttemptAt    *time.Time
	LastSuccessAt    *time.Time
}

// mailboxSyncRow carries the provider mailbox name only inside this package
// so that unblocking can address the exact row behind a handle.
type mailboxSyncRow struct {
	account         string
	providerMailbox string
	epoch           uint64
	MailboxSyncStatusRow
}

// MailboxSyncStatus lists the active provider mailboxes, mail account by mail
// account, with their sync state and an opaque handle each.
func (repository *Repository) MailboxSyncStatus(ctx context.Context) ([]MailboxSyncStatusRow, error) {
	rows, err := repository.loadMailboxSyncRows(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]MailboxSyncStatusRow, 0, len(rows))
	for _, row := range rows {
		result = append(result, row.MailboxSyncStatusRow)
	}
	return result, nil
}

func (repository *Repository) loadMailboxSyncRows(ctx context.Context) ([]mailboxSyncRow, error) {
	if repository == nil || repository.pool == nil || ctx == nil {
		return nil, mail.ErrConflict
	}
	rows, err := repository.pool.Query(ctx, `SELECT provider.account_id::text,provider.logical_mailbox,provider.provider_mailbox_id,provider.epoch,
			COALESCE(role.special_use,'none'),provider.baseline_state='complete',provider.failure_count,
			COALESCE(provider.last_error_tag,''),COALESCE(provider.blocked_error_tag,''),provider.next_attempt_at,provider.last_success_at
		FROM node_provider_mailboxes AS provider
		LEFT JOIN node_logical_mailboxes AS logical
		  ON logical.account_id=provider.account_id AND logical.id=provider.logical_mailbox
		LEFT JOIN node_provider_mailbox_roles AS role
		  ON role.account_id=provider.account_id
		 AND role.logical_mailbox=provider.logical_mailbox
		 AND role.provider_mailbox_id=provider.provider_mailbox_id
		 AND role.provider_epoch=provider.epoch
		WHERE provider.active
		ORDER BY logical.created_at,provider.logical_mailbox,provider.provider_mailbox_id,provider.epoch
		LIMIT $1`, maxMailboxSyncStatusRows+1)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var result []mailboxSyncRow
	for rows.Next() {
		if len(result) == maxMailboxSyncStatusRows {
			return nil, mail.ErrConflict
		}
		var row mailboxSyncRow
		var rawLogical []byte
		if err := rows.Scan(&row.account, &rawLogical, &row.providerMailbox, &row.epoch, &row.Role, &row.BaselineComplete, &row.FailureCount, &row.LastErrorTag, &row.BlockedErrorTag, &row.NextAttemptAt, &row.LastSuccessAt); err != nil {
			return nil, normalizeNodeError(err)
		}
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil {
			return nil, mail.ErrConflict
		}
		row.MailAccount = logical
		row.Handle = operationsMailboxHandle(row.account, logical, row.providerMailbox, row.epoch)
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	return result, nil
}

// OperationsMailboxHandle is the handle `operations status` prints for one
// provider mailbox epoch, so a log line can name a mailbox the same way
// without its folder name.
func OperationsMailboxHandle(account identity.AccountID, logical identity.LogicalMailboxID, providerMailbox string, epoch uint64) string {
	return operationsMailboxHandle(account.String(), logical, providerMailbox, epoch)
}

// operationsMailboxHandle is a domain-separated digest of one provider
// mailbox epoch, short enough to type and opaque to anyone reading it.
func operationsMailboxHandle(account string, logical identity.LogicalMailboxID, providerMailbox string, epoch uint64) string {
	hash := sha256.New()
	hash.Write([]byte("plainpost.operations.mailbox.v1\x00"))
	hash.Write([]byte(account))
	hash.Write([]byte{0})
	hash.Write(logical.Bytes())
	hash.Write([]byte{0})
	hash.Write([]byte(providerMailbox))
	hash.Write([]byte{0})
	hash.Write([]byte(strconv.FormatUint(epoch, 10)))
	return base64.RawURLEncoding.EncodeToString(hash.Sum(nil)[:16])
}

// unblockMailboxSQL clears what parks a mailbox or delays its next attempt.
// last_error_tag stays as the record of why it was behind. A worker holding
// the old checkpoint fails its compare-and-swap and reloads it.
// A mailbox whose credential's subject left the team (0120) stays parked:
// only a new credential clears it.
const unblockMailboxSQL = `UPDATE node_provider_mailboxes AS provider SET blocked_error_tag=NULL,failure_count=0,next_attempt_at=NULL
	WHERE active AND (blocked_error_tag IS NOT NULL OR failure_count>0 OR next_attempt_at IS NOT NULL)
	  AND NOT EXISTS(SELECT 1 FROM node_mailbox_credential_meta AS meta WHERE meta.account_id=provider.account_id AND meta.logical_mailbox=provider.logical_mailbox AND meta.subject_left_at IS NOT NULL)`

// UnblockMailbox clears the block and failure state of the provider mailbox
// behind handle and reports how many rows changed (0 when it was current).
// An unknown handle is mail.ErrNotFound.
func (repository *Repository) UnblockMailbox(ctx context.Context, handle string) (int64, error) {
	rows, err := repository.loadMailboxSyncRows(ctx)
	if err != nil {
		return 0, err
	}
	for _, row := range rows {
		if row.Handle != handle {
			continue
		}
		tag, err := repository.pool.Exec(ctx, unblockMailboxSQL+` AND account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND epoch=$4`, row.account, row.MailAccount.Bytes(), row.providerMailbox, row.epoch)
		if err != nil {
			return 0, normalizeNodeError(err)
		}
		return tag.RowsAffected(), nil
	}
	return 0, mail.ErrNotFound
}

// UnblockMailAccount clears the block and failure state of every active
// provider mailbox of one mail account (logical mailbox) and reports how
// many rows changed. A mail account with no active mailbox is
// mail.ErrNotFound.
func (repository *Repository) UnblockMailAccount(ctx context.Context, logical identity.LogicalMailboxID) (int64, error) {
	if repository == nil || repository.pool == nil || ctx == nil || logical == (identity.LogicalMailboxID{}) {
		return 0, mail.ErrConflict
	}
	var exists bool
	if err := repository.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM node_provider_mailboxes WHERE logical_mailbox=$1 AND active)", logical.Bytes()).Scan(&exists); err != nil {
		return 0, normalizeNodeError(err)
	}
	if !exists {
		return 0, mail.ErrNotFound
	}
	tag, err := repository.pool.Exec(ctx, unblockMailboxSQL+` AND logical_mailbox=$1`, logical.Bytes())
	if err != nil {
		return 0, normalizeNodeError(err)
	}
	return tag.RowsAffected(), nil
}
