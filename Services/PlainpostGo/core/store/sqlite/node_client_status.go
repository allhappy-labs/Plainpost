package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The Sync Node reachability supervisor's store (core/nodeclient/reach, P6-fb): its persisted status
// (node_client_status, phase 6 plan decision 6), its mode flips (replaceMailSource's compare-and-swap with the host's
// app-DB facts) and the two journal questions its drain asks. The supervisor reaches the store only through these.

// Node client states (node_client_status.state): the supervisor's status for one Node.
const (
	NodeClientConnected         = "connected"
	NodeClientConnectedDirectly = "connectedDirectly"
	NodeClientUpdateRequired    = "updateRequired"
	NodeClientReconnectRequired = "reconnectRequired"
	// NodeClientClockWrong: the Node refuses the device's signatures because the device clock is off (ENG-4).
	NodeClientClockWrong = "clockWrong"
	// NodeClientAppUpdateRequired: the Node serves no client at this app's protocol level (the version handshake,
	// schema 25): the person has to update Plainpost.
	NodeClientAppUpdateRequired = "appUpdateRequired"
)

// Probe outcomes (node_client_status.last_probe).
const (
	NodeProbeHealthy        = "healthy"
	NodeProbeUnhealthy      = "unhealthy"
	NodeProbeTimedOut       = "timedOut"
	NodeProbeUnauthorized   = "unauthorized"
	NodeProbeUpdateRequired = "updateRequired"
	NodeProbeInconclusive   = "inconclusive"
	NodeProbeClockWrong     = "clockWrong"
	// NodeProbeAppUpdateRequired: the Node answered client_update_required.
	NodeProbeAppUpdateRequired = "appUpdateRequired"
)

// NodeClientStatusRow is one node_client_status row.
type NodeClientStatusRow struct {
	NodeID                 string
	State                  string
	Since                  time.Time
	NodeBackedAccountCount int
	LastProbe              string
	LastProbeAt            time.Time
}

// NodeClientStatus is every node_client_status row, by Node ID: the supervisor's last persisted status per Node. A
// missing row says nothing about the Node (the supervisor hasn't run since the account was bound, or a write
// failed) and an old one only what the supervisor saw last: NodeClientDeviceStatus reads them against the accounts.
func (d *DB) NodeClientStatus(ctx context.Context) ([]NodeClientStatusRow, error) {
	rows, err := d.query(ctx, `SELECT node_id, state, since, node_backed_account_count, last_probe, last_probe_at
		FROM node_client_status ORDER BY node_id`)
	if err != nil {
		return nil, fmt.Errorf("core store: node client status: %w", err)
	}
	defer rows.Close()
	list := []NodeClientStatusRow{}
	for rows.Next() {
		var (
			row          NodeClientStatusRow
			since, probe float64
		)
		if err := rows.Scan(&row.NodeID, &row.State, &since, &row.NodeBackedAccountCount, &row.LastProbe, &probe); err != nil {
			return nil, fmt.Errorf("core store: node client status: %w", err)
		}
		row.Since, row.LastProbeAt = secondsTime(since), secondsTime(probe)
		list = append(list, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: node client status: %w", err)
	}
	return list, nil
}

// The persisted status's freshness: the supervisor rewrites each row at least every NodeClientStatusRefresh while it
// runs (a heartbeat beside the transitions; Policy.ProbeInterval is 10 s on both devices, so the heartbeat waits for
// the next probe), and a row whose last_probe_at is more than NodeClientStatusStaleAfter from now (either way: a
// clock change) is unknown: the supervisor stopped (an iPhone in the background, a service not running).
const (
	NodeClientStatusRefresh    = 60 * time.Second
	NodeClientStatusStaleAfter = 3 * NodeClientStatusRefresh
)

// The device's status beyond a row's states (NodeClientDeviceStatus).
const (
	NodeClientNoNode  = "noNode"
	NodeClientUnknown = "unknown"
)

// NodeClientNodeStatus is one Node an account names, with its persisted row if there is one (Row nil: none; State
// unknown with a Row: a stale one).
type NodeClientNodeStatus struct {
	NodeID                 string
	State                  string
	NodeBackedAccountCount int
	Row                    *NodeClientStatusRow
}

// NodeClientDeviceStatus reads the persisted rows against the Node-backed accounts at now: one entry per Node the
// accounts name (by Node ID), in its fresh row's state or unknown (no row, or a stale one); rows of Nodes no account
// names are left out. The device's state: noNode only when no account is Node-backed; else clockWrong,
// appUpdateRequired, reconnectRequired, updateRequired or connectedDirectly if any Node is so (in that order), else
// unknown if any Node is, else connected. A wrong clock goes first: it is the device's, and it is what blocks the
// others' fixes. An app that is too old comes next, for the same reason: nothing else can be done from it.
func NodeClientDeviceStatus(rows []NodeClientStatusRow, accounts []NodeAccountStatus, now time.Time) (string, []NodeClientNodeStatus) {
	byNode := map[string]NodeClientStatusRow{}
	for _, row := range rows {
		byNode[row.NodeID] = row
	}
	counts := map[string]int{}
	var ids []string
	for _, a := range accounts {
		if counts[a.NodeID] == 0 {
			ids = append(ids, a.NodeID)
		}
		counts[a.NodeID]++
	}
	sort.Strings(ids)
	nodes := make([]NodeClientNodeStatus, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		node := NodeClientNodeStatus{NodeID: id, State: NodeClientUnknown, NodeBackedAccountCount: counts[id]}
		if row, ok := byNode[id]; ok {
			node.Row = &row
			if age := now.Sub(row.LastProbeAt); age <= NodeClientStatusStaleAfter && age >= -NodeClientStatusStaleAfter {
				node.State = row.State
			}
		}
		seen[node.State] = true
		nodes = append(nodes, node)
	}
	if len(nodes) == 0 {
		return NodeClientNoNode, nodes
	}
	for _, state := range []string{NodeClientClockWrong, NodeClientAppUpdateRequired, NodeClientReconnectRequired, NodeClientUpdateRequired, NodeClientConnectedDirectly, NodeClientUnknown} {
		if seen[state] {
			return state, nodes
		}
	}
	return NodeClientConnected, nodes
}

// secondsTime is TimeSeconds' inverse (UTC), to the microsecond a REAL keeps.
func secondsTime(seconds float64) time.Time {
	return time.UnixMicro(int64(math.Round(seconds * 1e6))).UTC()
}

// ErrInvalidNodeClientStatus is a row WriteNodeClientStatus refuses (the table's CHECKs, said before the write).
var ErrInvalidNodeClientStatus = errors.New("core store: invalid node client status row")

// WriteNodeClientStatus makes node_client_status exactly rows, in one transaction: rows for other Nodes go, and a
// row equal to the stored one is left as it is. It reports whether anything changed. The supervisor calls it only on
// a published transition (decision 6); an empty rows is noNode.
func (d *DB) WriteNodeClientStatus(ctx context.Context, rows []NodeClientStatusRow) (bool, error) {
	return d.writeNodeClientStatus(ctx, nil, rows)
}

// WriteNodeStatusOf is WriteNodeClientStatus for one Node's supervisor (#76: one Node client per membership): rows
// are nodeID's (at most one), an empty rows deletes nodeID's row, and the other Nodes' rows are left as they are.
func (d *DB) WriteNodeStatusOf(ctx context.Context, nodeID string, rows []NodeClientStatusRow) (bool, error) {
	if nodeID == "" || len(rows) > 1 || (len(rows) == 1 && rows[0].NodeID != nodeID) {
		return false, fmt.Errorf("%w: rows %+v for Node %q", ErrInvalidNodeClientStatus, rows, nodeID)
	}
	return d.writeNodeClientStatus(ctx, &nodeID, rows)
}

// writeNodeClientStatus writes rows; scope nil replaces the whole table, else only scope's row.
func (d *DB) writeNodeClientStatus(ctx context.Context, scope *string, rows []NodeClientStatusRow) (bool, error) {
	seen := map[string]bool{}
	for _, row := range rows {
		if !validNodeClientStatus(row) || seen[row.NodeID] {
			return false, fmt.Errorf("%w: %+v", ErrInvalidNodeClientStatus, row)
		}
		seen[row.NodeID] = true
	}
	changed := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		query, args := `SELECT node_id FROM node_client_status`, []any{}
		if scope != nil {
			query, args = `SELECT node_id FROM node_client_status WHERE node_id = ?`, []any{*scope}
		}
		stored, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		var gone []string
		for stored.Next() {
			var nodeID string
			if err := stored.Scan(&nodeID); err != nil {
				_ = stored.Close()
				return err
			}
			if !seen[nodeID] {
				gone = append(gone, nodeID)
			}
		}
		if err := stored.Close(); err != nil {
			return err
		}
		for _, nodeID := range gone {
			if _, err := tx.ExecContext(ctx, `DELETE FROM node_client_status WHERE node_id = ?`, nodeID); err != nil {
				return err
			}
			changed = true
		}
		for _, row := range rows {
			result, err := tx.ExecContext(ctx, `INSERT INTO node_client_status
					(node_id, state, since, node_backed_account_count, last_probe, last_probe_at)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT(node_id) DO UPDATE SET
					state = excluded.state, since = excluded.since,
					node_backed_account_count = excluded.node_backed_account_count,
					last_probe = excluded.last_probe, last_probe_at = excluded.last_probe_at
				WHERE (state, since, node_backed_account_count, last_probe, last_probe_at)
					IS NOT (excluded.state, excluded.since, excluded.node_backed_account_count,
						excluded.last_probe, excluded.last_probe_at)`,
				row.NodeID, row.State, TimeSeconds(row.Since), row.NodeBackedAccountCount, row.LastProbe, TimeSeconds(row.LastProbeAt))
			if err != nil {
				return err
			}
			if count, err := result.RowsAffected(); err != nil {
				return err
			} else if count > 0 {
				changed = true
			}
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("core store: write node client status: %w", err)
	}
	return changed, nil
}

func validNodeClientStatus(row NodeClientStatusRow) bool {
	if row.NodeID == "" || row.NodeBackedAccountCount <= 0 {
		return false
	}
	for _, r := range row.NodeID {
		if r >= 'A' && r <= 'Z' {
			return false
		}
	}
	switch row.State {
	case NodeClientConnected, NodeClientConnectedDirectly, NodeClientUpdateRequired, NodeClientReconnectRequired, NodeClientClockWrong,
		NodeClientAppUpdateRequired:
	default:
		return false
	}
	switch row.LastProbe {
	case NodeProbeHealthy, NodeProbeUnhealthy, NodeProbeTimedOut, NodeProbeUnauthorized, NodeProbeUpdateRequired, NodeProbeInconclusive,
		NodeProbeClockWrong, NodeProbeAppUpdateRequired:
	default:
		return false
	}
	return true
}

// MailModeFacts are the app-DB facts a mode flip reads right before it (the host's nodeHostFacts; Swift's
// mailSourceAppFacts): replaceMailSource's inputs.
type MailModeFacts struct {
	DeliveryJobsUnresolved bool
	JobsUnresolved         bool
	DeletionPending        bool
}

// ReplaceMailMode flips a Node-backed source between node and fallback by generation compare-and-swap: source is
// the stored source as read, mode the new one (Swift's replaceMailSource(source.withMode(mode), expectedGeneration:)).
// A refusal is a *RefusalError (generationConflict for a stale generation or a pending deletion,
// operationUnresolved for a delivery job, directSendUnresolved, nodeSendUnresolved). endDirectWork is the op's
// EndDirectWork (the account left direct sync; the host ends its direct work). now is the op's clock.
func (d *DB) ReplaceMailMode(ctx context.Context, source store.MailSource, mode string, facts MailModeFacts, now func() time.Time) (endDirectWork bool, err error) {
	if source.Kind != sourceNodeBacked || (mode != modeNode && mode != modeFallback) {
		return false, Refuse(RefusalInvalidMailSource)
	}
	if source.Generation < 0 || source.Generation == math.MaxInt64 {
		return false, Refuse(RefusalGenerationConflict)
	}
	next := AccountMailSource{AccountID: source.AccountID, Kind: source.Kind, Mode: &mode, NodeID: source.NodeID,
		LogicalMailboxID: source.LogicalMailboxID, ProviderIdentity: source.ProviderIdentity, Generation: source.Generation + 1}
	raw, err := json.Marshal(struct {
		Kind string `json:"kind"`
		ReplaceMailSourceOp
	}{"ReplaceMailSource", ReplaceMailSourceOp{Source: next, ExpectedGeneration: source.Generation,
		DeliveryJobsUnresolved: facts.DeliveryJobsUnresolved, JobsUnresolved: facts.JobsUnresolved, DeletionPending: facts.DeletionPending}})
	if err != nil {
		return false, err
	}
	results, err := d.ApplyOps(ctx, FamilyJournal, []json.RawMessage{raw}, now)
	if err != nil {
		return false, err
	}
	var result ReplaceMailSourceResult
	if err := json.Unmarshal(results[0], &result); err != nil {
		return false, err
	}
	return result.EndDirectWork, nil
}

// NodeIntentsWaiting answers the supervisor's drain for one account: settle, a Node-routed change is admitted or
// uncertain (settling it needs only the Node); dispatch, a change waits unrouted (MailIntentGuard.mayDispatchDirect).
func (d *DB) NodeIntentsWaiting(ctx context.Context, accountID string) (settle, dispatch bool, err error) {
	rows, err := d.query(ctx, `SELECT
			EXISTS(SELECT 1 FROM mail_intent_journal WHERE account_id = ? AND state IN ('admitted', 'uncertain') AND route = 'node'),
			EXISTS(SELECT 1 FROM mail_intent_journal WHERE account_id = ? AND state = 'pending' AND route IS NULL AND kind != 'credential_push')`,
		accountID, accountID)
	if err != nil {
		return false, false, fmt.Errorf("core store: node intents waiting: %w", err)
	}
	defer rows.Close()
	if rows.Next() {
		if err := rows.Scan(&settle, &dispatch); err != nil {
			return false, false, fmt.Errorf("core store: node intents waiting: %w", err)
		}
	}
	return settle, dispatch, rows.Err()
}
