package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// Sync health and activity (docs/plans/2026-11-20-sync-priority-and-health.md): the device sync engine keeps, per
// account, how its passes have gone (the health state machine in core/engine/device/health.go) and what the running
// pass is doing now (the mailbox it works on). Both are in core_store_meta under syncStatusMetaPrefix+accountID, as
// one JSON record: the store's readers (the Mac app's reader core, beside the service's writer) answer them with
// SyncStatus, and a schema bump or a reset may drop them (core_store_meta is a cache: the next pass writes them
// again). They aren't user content and take no change-log entry.

const syncStatusMetaPrefix = "sync_status."

// SyncHealthRecord is one account's sync health (core-api-v1 syncHealth) and the running pass's activity.
type SyncHealthRecord struct {
	// State: ok, retrying (a transient failure the core is retrying quietly) or failing (a failure to show).
	State string `json:"state"`
	// Since is when the current run of failed passes began (seconds since 1970); 0 when ok.
	Since float64 `json:"since,omitempty"`
	// Failures counts the failed passes in a row.
	Failures int `json:"failures,omitempty"`
	// Problem, Reason and Action describe the last failure (absent when ok).
	Problem string `json:"problem,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Action  string `json:"action,omitempty"`
	// Actionable: the last failure needs the user (a refused password); a transient failure after it doesn't
	// replace it (core-only: not in syncHealth).
	Actionable  bool    `json:"actionable,omitempty"`
	NextRetryAt float64 `json:"nextRetryAt,omitempty"`
	// LastSuccessAt is the last pass that succeeded.
	LastSuccessAt float64 `json:"lastSuccessAt,omitempty"`
	UpdatedAt     float64 `json:"updatedAt"`
	// Activity is the running pass's mailbox; nil between passes.
	Activity *SyncActivityRecord `json:"activity,omitempty"`
}

// SyncActivityRecord is what a running pass works on (core-api-v1 syncActivity).
type SyncActivityRecord struct {
	MailboxPath string `json:"mailboxPath"`
	MailboxName string `json:"mailboxName,omitempty"`
	// Kind: checking (new mail and changes), downloading (a mailbox's first download), history (mail below the
	// recent window).
	Kind      string  `json:"kind"`
	StartedAt float64 `json:"startedAt"`
}

// SyncHealth reads one account's record; ok is false when there is none.
func (d *DB) SyncHealth(ctx context.Context, accountID string) (record SyncHealthRecord, ok bool, err error) {
	var value string
	err = d.queryRow(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, syncStatusMetaPrefix+accountID).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return SyncHealthRecord{}, false, nil
	}
	if err != nil {
		return SyncHealthRecord{}, false, fmt.Errorf("core store: sync health: %w", err)
	}
	if err := json.Unmarshal([]byte(value), &record); err != nil {
		// A record this build can't read is as good as none: the next pass writes it again.
		return SyncHealthRecord{}, false, nil
	}
	return record, true, nil
}

// SetSyncHealth writes one account's record (the writer's sync engine).
func (d *DB) SetSyncHealth(ctx context.Context, accountID string, record SyncHealthRecord) error {
	value, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES (?, ?)
            ON CONFLICT(key) DO UPDATE SET value = excluded.value`, syncStatusMetaPrefix+accountID, string(value))
		return err
	})
}

// DeleteSyncHealth drops one account's record (an account the engine no longer syncs).
func (d *DB) DeleteSyncHealth(ctx context.Context, accountID string) error {
	return d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM core_store_meta WHERE key = ?`, syncStatusMetaPrefix+accountID)
		return err
	})
}

// scanSyncHealth reads the accounts' records into their sync states (SyncStatus's snapshot).
func scanSyncHealth(ctx context.Context, q searchQuerier, args []any, accounts map[string]*AccountSyncState) error {
	keys := make([]any, len(args))
	for i, id := range args {
		keys[i] = syncStatusMetaPrefix + id.(string)
	}
	in := "(" + placeholders(len(keys)) + ")"
	rows, err := q.QueryContext(ctx, `SELECT key, value FROM core_store_meta WHERE key IN `+in, keys...)
	if err != nil {
		return fmt.Errorf("core store: sync status: health: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return fmt.Errorf("core store: sync status: health: %w", err)
		}
		var record SyncHealthRecord
		if json.Unmarshal([]byte(value), &record) != nil {
			continue
		}
		if account := accounts[key[len(syncStatusMetaPrefix):]]; account != nil {
			account.Health = &record
		}
	}
	return rows.Err()
}
