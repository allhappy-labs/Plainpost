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

// The Node mirror's paging state (scroll past the window, docs/plans/2026-12-02-scroll-past-window-design.md, phase 2).
// A windowed account's snapshot stops at the device's window; the mirror records where (the window's floor) and,
// per folder, how far the user's scrolling has paged that folder's older mail since (its horizon). Like the backfill
// position it sits beside (node_mirror_backfill.go) it is kept in core_store_meta, one record per account, bound to
// the account's binding and snapshot generation: a re-seed, reset or rebind (a new generation or binding) makes it
// mean nothing, and an account's purge or rebind removes it. The mirror alone writes it (UpdateNodeMirrorPaging);
// the lists read it through OlderMailEdges (older_mail.go).

// nodeMirrorPagingKeyPrefix is the core_store_meta key of an account's paging record, before its account ID.
const nodeMirrorPagingKeyPrefix = "node_mirror.paging."

// NodeMirrorEdge is a position in a Node mailbox's page order (received time newest first, then message ID): a
// mailbox-page request's before (Protocol/node-sync-v1/mail-mode.md, "Mailbox pages").
type NodeMirrorEdge struct {
	// ReceivedAt is RFC 3339 at whole seconds, as the wire carries it.
	ReceivedAt string `json:"receivedAt"`
	MessageID  string `json:"messageID"`
}

// Seconds is ReceivedAt in seconds since 1970; false when it doesn't parse.
func (e NodeMirrorEdge) Seconds() (float64, bool) {
	at, err := time.Parse(time.RFC3339, e.ReceivedAt)
	if err != nil {
		return 0, false
	}
	return float64(at.Unix()), true
}

// Below reports whether e is strictly below other in the page order: an earlier second, or the same second and a
// greater message ID (the Node compares at the wire's whole second). An edge that doesn't parse is below nothing.
func (e NodeMirrorEdge) Below(other NodeMirrorEdge) bool {
	mine, ok := e.Seconds()
	theirs, okOther := other.Seconds()
	if !ok || !okOther {
		return false
	}
	return mine < theirs || mine == theirs && e.MessageID > other.MessageID
}

// NodeMirrorFolderPaging is one folder's paging since the window: Horizon is the oldest message a page brought (nil:
// none yet, the folder starts at the account's floor), Cursor the Node's continuation after it ("" reads below the
// horizon again), Exhausted that the Node has nothing older in the folder, and FailedAt when the last step failed
// (seconds; nil after a step that read a page).
type NodeMirrorFolderPaging struct {
	Horizon   *NodeMirrorEdge `json:"horizon,omitempty"`
	Cursor    string          `json:"cursor,omitempty"`
	Exhausted bool            `json:"exhausted,omitempty"`
	FailedAt  *float64        `json:"failedAt,omitempty"`
}

// NodeMirrorFolderKey is path's key in a paging record's Folders: INBOX in any case is "INBOX" (RFC 3501 §5.1; the
// lists match it so, and a provider may spell it Inbox), any other path itself.
func NodeMirrorFolderKey(path string) string {
	if strings.EqualFold(path, "INBOX") {
		return "INBOX"
	}
	return path
}

// NodeMirrorProviderPath is how accountID's Node names the folder path names: for INBOX in any case the spelling the
// account's mirrored memberships use most (a provider may spell it Inbox), path itself when there is none or for any
// other folder.
func (d *DB) NodeMirrorProviderPath(ctx context.Context, accountID, path string) (string, error) {
	if !strings.EqualFold(path, "INBOX") {
		return path, nil
	}
	var spelled string
	err := d.queryRow(ctx, `SELECT mailbox_path FROM mailbox_messages WHERE account_id = ? AND mailbox_path = 'INBOX' COLLATE NOCASE
        AND uid > 0 GROUP BY mailbox_path ORDER BY COUNT(*) DESC, mailbox_path LIMIT 1`, accountID).Scan(&spelled)
	if errors.Is(err, sql.ErrNoRows) {
		return path, nil
	}
	if err != nil {
		return "", fmt.Errorf("core store: node mirror inbox path: %w", err)
	}
	return spelled, nil
}

// NodeMirrorPaging is an account's paging record. Floor is the window's oldest message in the snapshot's order, where
// every folder's paging starts (nil until the snapshot commits its first window page); FloorSentAt is the oldest
// send date among the window's messages (seconds), which the window's own bookkeeping reads (NodeMirrorListedCount,
// NodeMirrorWindow), so mail paged or searched in below it doesn't count toward the window. Folders are keyed by
// NodeMirrorFolderKey of their mailbox path, Views (the views' paging, "Device views page too") by NodeMirrorViewKey.
type NodeMirrorPaging struct {
	NodeID             string                            `json:"nodeID"`
	LogicalMailboxID   string                            `json:"logicalMailboxID"`
	SnapshotGeneration int64                             `json:"snapshotGeneration"`
	Floor              *NodeMirrorEdge                   `json:"floor,omitempty"`
	FloorSentAt        *float64                          `json:"floorSentAt,omitempty"`
	Folders            map[string]NodeMirrorFolderPaging `json:"folders,omitempty"`
	Views              map[string]NodeMirrorFolderPaging `json:"views,omitempty"`
}

// NodeMirrorViewKey is a view's key in a paging record's Views: "flagged", "unseen:" and the folder's
// NodeMirrorFolderKey, or the muted view itself ("muted:<hash>").
func NodeMirrorViewKey(view AccountFolder) string {
	if view.View == ViewUnseen {
		return ViewUnseen + ":" + NodeMirrorFolderKey(view.Path)
	}
	return view.View
}

// Belongs reports whether the record was written for row's binding and snapshot generation.
func (p NodeMirrorPaging) Belongs(row NodeMirrorAccountBootstrap) bool {
	return p.NodeID == row.NodeID && p.LogicalMailboxID == row.LogicalMailboxID && p.SnapshotGeneration == row.SnapshotGeneration
}

// Edge is where path's older mail starts now: its own horizon while that is below the floor (with its cursor), else
// the floor (the window grew past the horizon, or nothing was paged: no cursor). open is false when there is nothing
// to page: no floor yet, or the folder is exhausted.
func (p NodeMirrorPaging) Edge(path string) (edge NodeMirrorEdge, folder NodeMirrorFolderPaging, open bool) {
	folder = p.Folders[NodeMirrorFolderKey(path)]
	if p.Floor == nil || folder.Exhausted {
		return NodeMirrorEdge{}, folder, false
	}
	if folder.Horizon != nil && folder.Horizon.Below(*p.Floor) {
		return *folder.Horizon, folder, true
	}
	folder.Horizon, folder.Cursor = nil, ""
	return *p.Floor, folder, true
}

// ViewEdge is where view's older mail starts now: the view's own horizon while that is below its base (with its
// cursor), else the base with no cursor. The base is where the device holds the view whole down to: the window's
// floor for an account view (flagged, muted), the folder's own edge for an unseen view. open is false when there is
// nothing to page: no floor yet, the view exhausted, or an unseen view's folder whole.
func (p NodeMirrorPaging) ViewEdge(view AccountFolder) (edge NodeMirrorEdge, state NodeMirrorFolderPaging, open bool) {
	state = p.Views[NodeMirrorViewKey(view)]
	var base NodeMirrorEdge
	if view.View == ViewUnseen {
		if base, _, open = p.Edge(view.Path); !open {
			return NodeMirrorEdge{}, state, false
		}
	} else if p.Floor != nil {
		base = *p.Floor
	} else {
		return NodeMirrorEdge{}, state, false
	}
	if state.Exhausted {
		return NodeMirrorEdge{}, state, false
	}
	if state.Horizon != nil && state.Horizon.Below(base) {
		return *state.Horizon, state, true
	}
	state.Horizon, state.Cursor = nil, ""
	return base, state, true
}

// NodeMirrorPaging is accountID's paging record when it belongs to the account's bootstrap row, else nil (none saved,
// another binding or generation, or a value this build can't read).
func (d *DB) NodeMirrorPaging(ctx context.Context, accountID string) (*NodeMirrorPaging, error) {
	row, err := d.NodeMirrorBootstrap(ctx, accountID)
	if err != nil || row == nil {
		return nil, err
	}
	var raw string
	err = d.queryRow(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, nodeMirrorPagingKeyPrefix+accountID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("core store: node mirror paging: %w", err)
	}
	return decodeNodeMirrorPaging(raw, *row), nil
}

func decodeNodeMirrorPaging(raw string, row NodeMirrorAccountBootstrap) *NodeMirrorPaging {
	var value NodeMirrorPaging
	if json.Unmarshal([]byte(raw), &value) != nil || !value.Belongs(row) {
		return nil
	}
	return &value
}

// UpdateNodeMirrorPaging changes accountID's paging record in one transaction: update gets the record that belongs to
// the account's bootstrap row (nil when none does) and that row, and answers the record to keep (nil drops it). Its
// binding is the row's. Nothing is written when the account has no bootstrap row; an account Node-backed under
// another binding is refused (mirrorScopeChanged). It writes no mail and logs no change.
func (d *DB) UpdateNodeMirrorPaging(ctx context.Context, accountID string,
	update func(current *NodeMirrorPaging, row NodeMirrorAccountBootstrap) *NodeMirrorPaging) error {
	return d.Update(ctx, func(tx *sql.Tx) error {
		o := &OpTx{Ctx: ctx, Tx: tx}
		row, err := fetchMirrorBootstrap(o, accountID)
		if err != nil || row == nil {
			return err
		}
		scope := NodeMirrorScope{AccountID: accountID, NodeID: row.NodeID, LogicalMailboxID: row.LogicalMailboxID}
		if err := requireMirrorBootstrapScope(o, scope, true); err != nil {
			return err
		}
		var current *NodeMirrorPaging
		var raw string
		switch err := o.QueryRow(`SELECT value FROM core_store_meta WHERE key = ?`, nodeMirrorPagingKeyPrefix+accountID).Scan(&raw); {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			current = decodeNodeMirrorPaging(raw, *row)
		}
		next := update(current, *row)
		if next == nil {
			return deleteNodeMirrorPaging(o, accountID)
		}
		next.NodeID, next.LogicalMailboxID, next.SnapshotGeneration = row.NodeID, row.LogicalMailboxID, row.SnapshotGeneration
		encoded, err := json.Marshal(next)
		if err != nil {
			return err
		}
		_, err = o.Exec(`INSERT INTO core_store_meta (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, nodeMirrorPagingKeyPrefix+accountID, string(encoded))
		return err
	})
}

// deleteNodeMirrorPaging drops accountID's paging record.
func deleteNodeMirrorPaging(o *OpTx, accountID string) error {
	_, err := o.Exec(`DELETE FROM core_store_meta WHERE key = ?`, nodeMirrorPagingKeyPrefix+accountID)
	return err
}

// nodeMirrorWindowFloor is the oldest send date among accountID's window messages (the paging record's FloorSentAt),
// nil when no record of the current binding and generation names one (a snapshot an earlier build took: the window
// then counts every link, as before).
func (d *DB) nodeMirrorWindowFloor(ctx context.Context, accountID string) (*float64, error) {
	paging, err := d.NodeMirrorPaging(ctx, accountID)
	if err != nil || paging == nil {
		return nil, err
	}
	return paging.FloorSentAt, nil
}

// NodeWindowFloors are the window floors (FloorSentAt) of the Sync Node accounts this device keeps a window of and
// doesn't hold whole (their backfill position isn't exhausted), by account: below its floor an account's mail is
// mail the user paged in or searched for, which the device's AI classification leaves alone (SmartInboxInputs; the
// design's last risk).
func (d *DB) NodeWindowFloors(ctx context.Context) (map[string]float64, error) {
	scopes, err := d.NodeModeMirrorScopes(ctx)
	if err != nil {
		return nil, err
	}
	floors := map[string]float64{}
	for _, scope := range scopes {
		paging, err := d.NodeMirrorPaging(ctx, scope.AccountID)
		if err != nil {
			return nil, err
		}
		if paging == nil || paging.FloorSentAt == nil {
			continue
		}
		backfill, err := d.NodeMirrorBackfill(ctx, scope.AccountID)
		if err != nil {
			return nil, err
		}
		if backfill != nil && backfill.Exhausted {
			continue
		}
		floors[scope.AccountID] = *paging.FloorSentAt
	}
	return floors, nil
}

// NodeMirrorNewestSentAt is the send date of accountID's n-th newest linked message of its current snapshot, by send
// date (undated ones left out), nil when it links fewer: the window's floor estimated for a snapshot an earlier build
// took without recording one.
func (d *DB) NodeMirrorNewestSentAt(ctx context.Context, accountID string, n int) (*float64, error) {
	if n < 1 {
		return nil, nil
	}
	var sent float64
	err := d.queryRow(ctx, `SELECT message.sent_at FROM node_mirror_message_links AS link
        JOIN messages AS message ON message.id = link.message_id
        WHERE link.account_id = ? AND link.snapshot_generation = `+mirrorCurrentGenerationSQL+` AND message.sent_at IS NOT NULL
        ORDER BY message.sent_at DESC LIMIT 1 OFFSET ?`, accountID, accountID, n-1).Scan(&sent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("core store: node mirror newest sent: %w", err)
	}
	return &sent, nil
}
