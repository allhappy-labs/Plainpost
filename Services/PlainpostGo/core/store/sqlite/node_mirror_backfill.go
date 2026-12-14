package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// The Node mirror's backfill position (#105). A windowed account's snapshot stops at the device's window (the
// iPhone's Keep on this device); when the window grows later, the mirror reads the older mail from where the
// snapshot stopped instead of snapshotting the account again. The position is a snapshot continuation cursor of the
// account's current snapshot generation, so it lives beside the bootstrap row it belongs to and means nothing once
// that row is re-seeded, reset or rebound (a new generation or binding): the mirror reads it only when its scope and
// generation match the row's.
//
// It is kept in core_store_meta, not in node_mirror_account_bootstrap, so the store's schema doesn't change: the
// value is a cache like the rest of the mirror (a reset drops it, a carry-over never copies it), and an account's
// purge removes it. It is bookkeeping the mirror alone writes, so it is a typed write (SaveNodeMirrorBackfill), not a
// mirror op of the core API.

// nodeMirrorBackfillKeyPrefix is the core_store_meta key of an account's backfill position, before its account ID.
const nodeMirrorBackfillKeyPrefix = "node_mirror.backfill."

// NodeMirrorBackfill is where an account's window snapshot stopped: Cursor is the snapshot continuation to read the
// older mail from ("" reads from the newest again); Exhausted says the snapshot reached the account's oldest message,
// so a larger window has nothing older to fetch.
type NodeMirrorBackfill struct {
	NodeID             string   `json:"nodeID"`
	LogicalMailboxID   string   `json:"logicalMailboxID"`
	SnapshotGeneration int64    `json:"snapshotGeneration"`
	Cursor             string   `json:"cursor"`
	Exhausted          bool     `json:"exhausted"`
	// CutoffReached is the time-window cutoff (Unix seconds) at which a time-windowed snapshot or backfill
	// stopped because it encountered older mail; prevents re-reading the same boundary page on subsequent passes
	// until the user widens the time window past it.
	CutoffReached *float64 `json:"cutoffReached,omitempty"`
}

// Belongs reports whether the position was written for row's binding and snapshot generation.
func (b NodeMirrorBackfill) Belongs(row NodeMirrorAccountBootstrap) bool {
	return b.NodeID == row.NodeID && b.LogicalMailboxID == row.LogicalMailboxID && b.SnapshotGeneration == row.SnapshotGeneration
}

// SaveNodeMirrorBackfill saves the backfill position of accountID, or drops it when value is nil. A value is saved only
// while the account's bootstrap row is for the value's binding and generation and the account isn't Node-backed under
// another binding (mirrorScopeChanged); otherwise nothing is written. It writes no mail and logs no change.
func (d *DB) SaveNodeMirrorBackfill(ctx context.Context, accountID string, value *NodeMirrorBackfill) error {
	return d.Update(ctx, func(tx *sql.Tx) error {
		o := &OpTx{Ctx: ctx, Tx: tx}
		if value == nil {
			_, err := o.Exec(`DELETE FROM core_store_meta WHERE key = ?`, nodeMirrorBackfillKeyPrefix+accountID)
			return err
		}
		scope := NodeMirrorScope{AccountID: accountID, NodeID: value.NodeID, LogicalMailboxID: value.LogicalMailboxID}
		if err := requireMirrorBootstrapScope(o, scope, true); err != nil {
			return err
		}
		row, err := fetchMirrorBootstrap(o, accountID)
		if err != nil {
			return err
		}
		if row == nil || !value.Belongs(*row) {
			return nil
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		_, err = o.Exec(`INSERT INTO core_store_meta (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, nodeMirrorBackfillKeyPrefix+accountID, string(raw))
		return err
	})
}

// deleteNodeMirrorBackfill drops accountID's backfill position and its paging record beside it (a rebind, a re-seed,
// a purge: node_mirror_paging.go).
func deleteNodeMirrorBackfill(o *OpTx, accountID string) error {
	if _, err := o.Exec(`DELETE FROM core_store_meta WHERE key = ?`, nodeMirrorBackfillKeyPrefix+accountID); err != nil {
		return err
	}
	return deleteNodeMirrorPaging(o, accountID)
}

// NodeMirrorBackfill is accountID's saved backfill position, nil when none is saved. The caller checks it Belongs to
// the account's bootstrap row; a value that can't be read is none.
func (d *DB) NodeMirrorBackfill(ctx context.Context, accountID string) (*NodeMirrorBackfill, error) {
	var raw string
	err := d.queryRow(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, nodeMirrorBackfillKeyPrefix+accountID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("core store: node mirror backfill: %w", err)
	}
	var value NodeMirrorBackfill
	if json.Unmarshal([]byte(raw), &value) != nil {
		return nil, nil
	}
	return &value, nil
}
