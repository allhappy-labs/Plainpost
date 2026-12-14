package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The core's activity log (schema 30, core_activity; team-foundations design 2.7, TF-14, #24). The core (core/ffi)
// appends one record per target of every mutation it accepted, Direct and Node, as it answered the request; the log
// never holds content. Records are append-only: AppendActivity inserts, ActivityPage reads, and rows go only past
// ActivityRetention (pruned at each append) and with their account (PurgeAccountMail). The wire shape is activity.v1
// (protocol/activity), with the device as principal: ActivityDeviceID is this file's device ID, minted at the first
// append and carried over a schema bump with the log (a "client.carried." key).

// ActivityRetention is how long an entry is kept: a rolling 400 days, as the Sync Node's log (owner decision Q3 a).
const ActivityRetention = 400 * 24 * time.Hour

// activityDeviceKey holds the device ID the log's entries name as their principal.
const activityDeviceKey = carriedMetaPrefix + "activity.device-id"

// ActivityPageMax is the most entries one ActivityPage returns.
const ActivityPageMax = 200

// ActivityRecord is one entry before the log numbers it. At is whole seconds (UTC); AccountID is "" for a draft
// owned by no account; ThreadID, RunID, Surface, LogicalMailboxID, OperationID and UndoOf are "" when absent.
type ActivityRecord struct {
	AccountID        string
	ThreadID         string
	At               time.Time
	Origin           string
	RunID            string
	Surface          string
	Action           string
	TargetKind       string
	TargetID         string
	LogicalMailboxID string
	Result           string
	OperationID      string
	UndoOf           string
	// CollapseWithin (0: never) skips the record when the target's newest entry is the same action by the same actor
	// (origin, run, surface) with the same result, at most this long before At: a draft's autosaves are one entry,
	// not one per keystroke pause.
	CollapseWithin time.Duration
}

// ActivityRow is a record as the log stored it.
type ActivityRow struct {
	Seq int64
	ActivityRecord
}

// ActivityQuery filters a page: AccountID and ThreadID ("" for any), Before (0: from the newest) and Limit
// (1…ActivityPageMax).
type ActivityQuery struct {
	AccountID string
	ThreadID  string
	Before    int64
	Limit     int
}

// AppendActivity appends records in one transaction, after pruning what is past ActivityRetention as of now. A record
// whose operation already logged the same action on the same target is skipped (a retried request), so appending
// again after any failure is safe. It returns the device ID the entries name.
func (d *DB) AppendActivity(ctx context.Context, records []ActivityRecord, now time.Time) (string, error) {
	var device string
	err := d.Update(ctx, func(tx *sql.Tx) error {
		var err error
		device, err = appendActivity(ctx, tx, records, now)
		return err
	})
	return device, err
}

func appendActivity(ctx context.Context, tx sqlTx, records []ActivityRecord, now time.Time) (string, error) {
	device, err := activityDevice(ctx, tx)
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM core_activity WHERE at < ?`, now.Add(-ActivityRetention).Unix()); err != nil {
		return "", fmt.Errorf("core store: prune activity: %w", err)
	}
	for _, r := range records {
		if r.CollapseWithin > 0 {
			var repeat int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT action, origin, run_id, surface, result, at FROM core_activity
				WHERE target_kind = ? AND target_id = ? ORDER BY seq DESC LIMIT 1)
				WHERE action = ? AND origin = ? AND run_id IS ? AND surface IS ? AND result = ? AND at >= ?`,
				r.TargetKind, r.TargetID, r.Action, r.Origin, nullText(r.RunID), nullText(r.Surface), r.Result,
				r.At.Add(-r.CollapseWithin).Unix()).Scan(&repeat); err != nil {
				return "", fmt.Errorf("core store: append activity: %w", err)
			}
			if repeat > 0 {
				continue
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO core_activity
			(account_id, thread_id, at, origin, run_id, surface, action, target_kind, target_id, logical_mailbox_id, result,
			 operation_id, undo_of)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.AccountID, nullText(r.ThreadID), r.At.UTC().Unix(), r.Origin, nullText(r.RunID), nullText(r.Surface), r.Action,
			r.TargetKind, r.TargetID, nullText(r.LogicalMailboxID), r.Result, nullText(r.OperationID), nullText(r.UndoOf)); err != nil {
			return "", fmt.Errorf("core store: append activity: %w", err)
		}
	}
	return device, nil
}

// activityDevice is the log's device ID, minted (a random UUID) the first time.
func activityDevice(ctx context.Context, tx sqlTx) (string, error) {
	var device string
	switch err := tx.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, activityDeviceKey).Scan(&device); {
	case err == nil:
		return device, nil
	case !errors.Is(err, sql.ErrNoRows):
		return "", fmt.Errorf("core store: activity device: %w", err)
	}
	device = uuid.NewString()
	if _, err := tx.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES (?, ?)`, activityDeviceKey, device); err != nil {
		return "", fmt.Errorf("core store: activity device: %w", err)
	}
	return device, nil
}

// ActivityDeviceID is the device ID the log's entries name, or "" before the first entry.
func (d *DB) ActivityDeviceID(ctx context.Context) (string, error) {
	var device string
	err := d.queryRow(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, activityDeviceKey).Scan(&device)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("core store: activity device: %w", err)
	}
	return device, nil
}

// ActivityPage reads the log newest first, and whether older entries match.
func (d *DB) ActivityPage(ctx context.Context, q ActivityQuery) ([]ActivityRow, bool, error) {
	limit := q.Limit
	if limit < 1 || limit > ActivityPageMax {
		return nil, false, fmt.Errorf("core store: an activity page holds 1…%d entries", ActivityPageMax)
	}
	var where []string
	var args []any
	if q.AccountID != "" {
		where, args = append(where, "account_id = ?"), append(args, q.AccountID)
	}
	if q.ThreadID != "" {
		where, args = append(where, "thread_id = ?"), append(args, q.ThreadID)
	}
	if q.Before > 0 {
		where, args = append(where, "seq < ?"), append(args, q.Before)
	}
	query := `SELECT seq, account_id, COALESCE(thread_id, ''), at, origin, COALESCE(run_id, ''), COALESCE(surface, ''), action,
		target_kind, target_id, COALESCE(logical_mailbox_id, ''), result, COALESCE(operation_id, ''), COALESCE(undo_of, '')
		FROM core_activity`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY seq DESC LIMIT ?"
	args = append(args, limit+1)
	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, fmt.Errorf("core store: activity: %w", err)
	}
	defer rows.Close()
	var out []ActivityRow
	for rows.Next() {
		var row ActivityRow
		var at int64
		if err := rows.Scan(&row.Seq, &row.AccountID, &row.ThreadID, &at, &row.Origin, &row.RunID, &row.Surface, &row.Action,
			&row.TargetKind, &row.TargetID, &row.LogicalMailboxID, &row.Result, &row.OperationID, &row.UndoOf); err != nil {
			return nil, false, fmt.Errorf("core store: activity: %w", err)
		}
		row.At = time.Unix(at, 0).UTC()
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("core store: activity: %w", err)
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	return out, more, nil
}

// ActivityOwner is where an activity target lives: its account ("" when none) and conversation ("" when none).
type ActivityOwner struct {
	AccountID string
	ThreadID  string
}

// ActivityMessageOwners reads each stored message's account and thread (a message not stored is absent).
func (d *DB) ActivityMessageOwners(ctx context.Context, ids []string) (map[string]ActivityOwner, error) {
	return d.activityOwners(ctx, `SELECT id, COALESCE(account_id, ''), COALESCE(thread_id, '') FROM messages WHERE `+visible("")+` AND id IN `, ids)
}

// ActivityDraftOwners reads each stored draft's owning account ("" for a draft owned by none) and the thread it
// replies in (payload_json's sourceThreadID); a draft not stored is absent.
func (d *DB) ActivityDraftOwners(ctx context.Context, ids []string) (map[string]ActivityOwner, error) {
	return d.activityOwners(ctx, `SELECT id, COALESCE(owner_account_id, ''),
		COALESCE(CASE WHEN json_valid(payload_json) THEN json_extract(payload_json, '$.sourceThreadID') END, '') FROM drafts WHERE id IN `, ids)
}

// ActivitySendRequestOwners reads each stored send request's owning account ("" for none) and the thread of the draft
// it sends; a request not stored is absent.
func (d *DB) ActivitySendRequestOwners(ctx context.Context, ids []string) (map[string]ActivityOwner, error) {
	return d.activityOwners(ctx, `SELECT r.id, COALESCE(r.owner_account_id, ''),
		COALESCE((SELECT CASE WHEN json_valid(dr.payload_json) THEN json_extract(dr.payload_json, '$.sourceThreadID') END
			FROM drafts dr WHERE dr.id = json_extract(r.payload_json, '$.draftID')), '')
		FROM send_requests r WHERE json_valid(r.payload_json) AND r.id IN `, ids)
}

// ActivityJob is a stored job as the log names it: its kind and account.
type ActivityJob struct {
	Kind      string
	AccountID string
}

// ActivityJobs reads each stored job's kind and account; a job not stored is absent.
func (d *DB) ActivityJobs(ctx context.Context, ids []string) (map[string]ActivityJob, error) {
	owners, err := d.activityOwners(ctx, `SELECT id, account_id, kind FROM core_jobs WHERE id IN `, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string]ActivityJob, len(owners))
	for id, owner := range owners {
		out[id] = ActivityJob{Kind: owner.ThreadID, AccountID: owner.AccountID}
	}
	return out, nil
}

func (d *DB) activityOwners(ctx context.Context, query string, ids []string) (map[string]ActivityOwner, error) {
	out := map[string]ActivityOwner{}
	for start := 0; start < len(ids); start += 500 {
		chunk := ids[start:min(start+500, len(ids))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := d.db.QueryContext(ctx, query+"("+strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")+")", args...)
		if err != nil {
			return nil, fmt.Errorf("core store: activity owners: %w", err)
		}
		for rows.Next() {
			var id string
			var owner ActivityOwner
			var thread sql.NullString
			if err := rows.Scan(&id, &owner.AccountID, &thread); err != nil {
				rows.Close()
				return nil, fmt.Errorf("core store: activity owners: %w", err)
			}
			if thread.Valid {
				owner.ThreadID = thread.String
			}
			out[id] = owner
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("core store: activity owners: %w", err)
		}
	}
	return out, nil
}

// nullText is "" as NULL.
func nullText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// AccountOfLogicalMailbox is the Node-backed account whose source names the logical mailbox (encoded), or "".
func (d *DB) AccountOfLogicalMailbox(ctx context.Context, logical string) (string, error) {
	var account string
	err := d.queryRow(ctx, `SELECT account_id FROM account_mail_sources WHERE kind = 'node_backed' AND logical_mailbox_id = ?
		ORDER BY account_id LIMIT 1`, logical).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("core store: account of logical mailbox: %w", err)
	}
	return account, nil
}
