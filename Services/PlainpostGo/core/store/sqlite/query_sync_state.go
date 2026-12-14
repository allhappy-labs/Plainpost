package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Sync state (P5-r5): the rows Swift's SQLiteMailStore+SyncStateReads and +SyncProgress read, as stored. What the
// apps make of them (Swift's defaults for an account without preferences, the recent-message limit's clamp, a mode
// or phase it doesn't know, the first-sync and progress rules) stays in Swift. testdata/query-fixture-sync-state-
// expected.json pins the rows against the statements Swift ran.

// SyncPreferenceRow is a sync_preferences row.
type SyncPreferenceRow struct {
	DownloadCompleteHistory   bool
	RecentMessageLimit        int64
	RealTimeMonitoringEnabled bool
	KeepDays                  *int64
}

// MailboxSyncMode is a mailbox_sync_preferences row's path and mode.
type MailboxSyncMode struct {
	MailboxPath string
	Mode        string
}

// MailboxSyncState is a mailbox_sync_state row.
type MailboxSyncState struct {
	MailboxPath      string
	Phase            string
	Downloaded       int64
	EstimatedTotal   *int64
	Complete         bool
	BaselineComplete bool
	LastError        *string
	UpdatedAt        float64
}

// AccountSyncState is one account's mailbox states, when its source last changed mode and when its Node mirror
// bootstrap last moved (nil without the row).
type AccountSyncState struct {
	AccountID                string
	SourceChangedAt          *float64
	MirrorBootstrapUpdatedAt *float64
	// The bootstrap row's complete and ever_complete (nil without the row), and the account's links in its current
	// snapshot generation (P6-f: Swift's sync progress read these through the attach).
	MirrorBootstrapComplete     *bool
	MirrorBootstrapEverComplete *bool
	MirrorListedCount           int64
	// MirrorWindowFilled reports whether a time-windowed Node mirror account has already reached its window
	// cutoff (or exhausted history); nil when count-based fallback applies.
	MirrorWindowFilled *bool
	Mailboxes          []MailboxSyncState
	// Health is the device sync engine's record of the account's passes and the running pass (sync_health.go); nil
	// without one.
	Health *SyncHealthRecord
}

// StoredSyncPreferences is the account's sync_preferences row as stored (nil without one; sync_write.go's
// SyncPreferences applies Swift's defaults for the sync) and its mailbox modes, by path in byte order.
func (d *DB) StoredSyncPreferences(ctx context.Context, accountID string) (*SyncPreferenceRow, []MailboxSyncMode, error) {
	var row SyncPreferenceRow
	var history, realTime int64
	err := d.queryRow(ctx, `SELECT download_complete_history, recent_message_limit, real_time_monitoring_enabled
        FROM sync_preferences WHERE account_id = ?`, accountID).Scan(&history, &row.RecentMessageLimit, &realTime)
	var preferences *SyncPreferenceRow
	switch {
	case err == nil:
		row.DownloadCompleteHistory, row.RealTimeMonitoringEnabled = history != 0, realTime != 0
		keepDays, metaErr := readSyncKeepDays(ctx, d.db, accountID)
		if metaErr != nil {
			return nil, nil, metaErr
		}
		if keepDays != nil {
			days := int64(*keepDays)
			row.KeepDays = &days
		}
		preferences = &row
	case err != sql.ErrNoRows:
		return nil, nil, fmt.Errorf("core store: sync preferences: %w", err)
	}
	rows, err := d.query(ctx, `SELECT mailbox_path, mode FROM mailbox_sync_preferences
        WHERE account_id = ? ORDER BY mailbox_path`, accountID)
	if err != nil {
		return nil, nil, fmt.Errorf("core store: mailbox sync preferences: %w", err)
	}
	defer rows.Close()
	modes := []MailboxSyncMode{}
	for rows.Next() {
		var m MailboxSyncMode
		if err := rows.Scan(&m.MailboxPath, &m.Mode); err != nil {
			return nil, nil, fmt.Errorf("core store: mailbox sync preferences: %w", err)
		}
		modes = append(modes, m)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("core store: mailbox sync preferences: %w", err)
	}
	return preferences, modes, nil
}

// SyncStatus is each account's sync state, in the order given (a repeated account is answered again).
func (d *DB) SyncStatus(ctx context.Context, accountIDs []string) ([]AccountSyncState, error) {
	out := make([]AccountSyncState, len(accountIDs))
	if len(accountIDs) == 0 {
		return out, nil
	}
	unique := map[string]*AccountSyncState{}
	args := []any{}
	for _, id := range accountIDs {
		if _, ok := unique[id]; !ok {
			unique[id] = &AccountSyncState{AccountID: id, Mailboxes: []MailboxSyncState{}}
			args = append(args, id)
		}
	}
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ")"

	// One snapshot: the mailboxes and the source and bootstrap times agree.
	err := d.readSnapshot(ctx, func(q searchQuerier) error {
		rows, err := q.QueryContext(ctx, `SELECT account_id, mailbox_path, phase, downloaded_count, estimated_total, complete,
            baseline_complete, last_error, updated_at
        FROM mailbox_sync_state WHERE account_id IN `+in+` ORDER BY account_id, mailbox_path`, args...)
		if err != nil {
			return fmt.Errorf("core store: sync status: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var account string
			var s MailboxSyncState
			var total sql.NullInt64
			var lastError sql.NullString
			var complete, baseline sql.NullInt64
			if err := rows.Scan(&account, &s.MailboxPath, &s.Phase, &s.Downloaded, &total, &complete, &baseline,
				&lastError, &s.UpdatedAt); err != nil {
				return fmt.Errorf("core store: sync status: %w", err)
			}
			if total.Valid {
				s.EstimatedTotal = &total.Int64
			}
			s.LastError = nullString(lastError)
			// Swift reads complete as a Bool (nonzero) and the baseline as `== 1`.
			s.Complete = complete.Valid && complete.Int64 != 0
			s.BaselineComplete = baseline.Valid && baseline.Int64 == 1
			unique[account].Mailboxes = append(unique[account].Mailboxes, s)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("core store: sync status: %w", err)
		}

		for _, read := range []struct {
			sql string
			set func(*AccountSyncState, float64)
		}{
			{`SELECT account_id, mode_changed_at FROM account_mail_sources WHERE account_id IN ` + in,
				func(a *AccountSyncState, v float64) { a.SourceChangedAt = &v }},
			{`SELECT account_id, updated_at FROM node_mirror_account_bootstrap WHERE account_id IN ` + in,
				func(a *AccountSyncState, v float64) { a.MirrorBootstrapUpdatedAt = &v }},
		} {
			if err := scanAccountTimes(ctx, q, read.sql, args, unique, read.set); err != nil {
				return err
			}
		}
		if err := scanSyncHealth(ctx, q, args, unique); err != nil {
			return err
		}
		return scanMirrorProgress(ctx, q, in, args, unique)
	})
	if err != nil {
		return nil, err
	}

	for i, id := range accountIDs {
		state := *unique[id]
		state.Mailboxes = append([]MailboxSyncState{}, state.Mailboxes...)
		out[i] = state
	}
	return out, nil
}

func scanAccountTimes(ctx context.Context, q searchQuerier, query string, args []any, accounts map[string]*AccountSyncState,
	set func(*AccountSyncState, float64)) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("core store: sync status: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var account string
		var at sql.NullFloat64
		if err := rows.Scan(&account, &at); err != nil {
			return fmt.Errorf("core store: sync status: %w", err)
		}
		if at.Valid {
			set(accounts[account], at.Float64)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("core store: sync status: %w", err)
	}
	return nil
}

// scanMirrorProgress reads each account's Node mirror bootstrap flags and how many messages its current snapshot
// listed (Swift's nodeMirrorAccountBootstrap and nodeMirrorListedCount, which the sync progress read through the
// attach before P6-f).
func scanMirrorProgress(ctx context.Context, q searchQuerier, in string, args []any, accounts map[string]*AccountSyncState) error {
	rows, err := q.QueryContext(ctx, `SELECT account_id, node_id, logical_mailbox_id, snapshot_generation, complete, ever_complete
        FROM node_mirror_account_bootstrap WHERE account_id IN `+in, args...)
	if err != nil {
		return fmt.Errorf("core store: sync status: mirror bootstrap: %w", err)
	}
	bootstraps := map[string]NodeMirrorAccountBootstrap{}
	for rows.Next() {
		var row NodeMirrorAccountBootstrap
		var complete, ever int64
		if err := rows.Scan(&row.AccountID, &row.NodeID, &row.LogicalMailboxID, &row.SnapshotGeneration, &complete, &ever); err != nil {
			rows.Close()
			return fmt.Errorf("core store: sync status: mirror bootstrap: %w", err)
		}
		if a := accounts[row.AccountID]; a != nil {
			c, e := complete != 0, ever != 0
			a.MirrorBootstrapComplete, a.MirrorBootstrapEverComplete = &c, &e
			bootstraps[row.AccountID] = row
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("core store: sync status: mirror bootstrap: %w", err)
	}
	rows.Close()
	listed, err := q.QueryContext(ctx, `SELECT l.account_id, COUNT(*) FROM node_mirror_message_links l
        WHERE l.account_id IN `+in+` AND l.snapshot_generation = COALESCE((SELECT b.snapshot_generation
            FROM node_mirror_account_bootstrap b WHERE b.account_id = l.account_id), 0)
        GROUP BY l.account_id`, args...)
	if err != nil {
		return fmt.Errorf("core store: sync status: mirror listed: %w", err)
	}
	defer listed.Close()
	for listed.Next() {
		var account string
		var count int64
		if err := listed.Scan(&account, &count); err != nil {
			return fmt.Errorf("core store: sync status: mirror listed: %w", err)
		}
		if a := accounts[account]; a != nil {
			a.MirrorListedCount = count
		}
	}
	if err := listed.Err(); err != nil {
		return fmt.Errorf("core store: sync status: mirror listed: %w", err)
	}
	for accountID, row := range bootstraps {
		a := accounts[accountID]
		if a == nil {
			continue
		}
		filled, ok, err := mirrorWindowFilledForTimeWindow(ctx, q, row)
		if err != nil {
			return err
		}
		if ok {
			a.MirrorWindowFilled = &filled
		}
	}
	return nil
}

// mirrorWindowFilledForTimeWindow reports whether row's Node mirror account has already filled its time-based
// "Keep on this device" window (or exhausted history). Returns ok=false when the account has no time window or
// paging/backfill state yet, letting count-based callers fall back to MirrorListedCount.
func mirrorWindowFilledForTimeWindow(ctx context.Context, q searchQuerier, row NodeMirrorAccountBootstrap) (filled, ok bool, err error) {
	var downloadComplete bool
	prefErr := q.QueryRowContext(ctx, `SELECT download_complete_history FROM sync_preferences WHERE account_id = ?`,
		row.AccountID).Scan(&downloadComplete)
	if errors.Is(prefErr, sql.ErrNoRows) {
		downloadComplete = false
	} else if prefErr != nil {
		return false, false, fmt.Errorf("core store: sync status: preferences: %w", prefErr)
	}
	if downloadComplete {
		return false, false, nil
	}
	keepDays, err := readSyncKeepDays(ctx, q, row.AccountID)
	if err != nil {
		return false, false, err
	}
	// Read backfill and paging state for this snapshot generation.
	var backfill *NodeMirrorBackfill
	var rawBackfill string
	if bErr := q.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`,
		nodeMirrorBackfillKeyPrefix+row.AccountID).Scan(&rawBackfill); bErr == nil {
		var parsed NodeMirrorBackfill
		if json.Unmarshal([]byte(rawBackfill), &parsed) == nil && parsed.Belongs(row) {
			backfill = &parsed
		}
	} else if !errors.Is(bErr, sql.ErrNoRows) {
		return false, false, fmt.Errorf("core store: sync status: mirror backfill: %w", bErr)
	}
	var paging *NodeMirrorPaging
	var rawPaging string
	if pErr := q.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`,
		nodeMirrorPagingKeyPrefix+row.AccountID).Scan(&rawPaging); pErr == nil {
		var parsed NodeMirrorPaging
		if json.Unmarshal([]byte(rawPaging), &parsed) == nil &&
			parsed.NodeID == row.NodeID && parsed.LogicalMailboxID == row.LogicalMailboxID &&
			parsed.SnapshotGeneration == row.SnapshotGeneration {
			paging = &parsed
		}
	} else if !errors.Is(pErr, sql.ErrNoRows) {
		return false, false, fmt.Errorf("core store: sync status: mirror paging: %w", pErr)
	}
	if keepDays == nil || *keepDays <= 0 {
		return false, false, nil
	}
	days := *keepDays
	cutoff := float64(time.Now().UTC().AddDate(0, 0, -days).UnixNano()) / 1e9
	if backfill != nil && (backfill.Exhausted || (backfill.CutoffReached != nil && *backfill.CutoffReached <= cutoff)) {
		return true, true, nil
	}
	if paging != nil {
		if paging.Floor != nil {
			if at, parseErr := time.Parse(time.RFC3339, paging.Floor.ReceivedAt); parseErr == nil {
				if float64(at.UnixNano())/1e9 <= cutoff {
					return true, true, nil
				}
			}
		}
		if paging.FloorSentAt != nil && *paging.FloorSentAt <= cutoff {
			return true, true, nil
		}
	}
	return false, true, nil
}
