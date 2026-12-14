package sqlite

import (
	"database/sql"
	"errors"
	"strings"
)

// The Node mirror's bookkeeping ops (FamilyMirror): ports of the cursor, bootstrap, link and pass-state writes in
// SQLiteMailStore+NodeMailMirror.swift. The mail-writing ops are in node_mirror_commit.go, the unread counts in
// node_mirror_unread.go and the bulk hiding in node_mirror_bulk.go.
//
// Swift probes the mirror schema (requireNodeMirror) before every write; the core has every table, so the probe
// is dropped. Every other guard is kept. Bookkeeping (cursors, bootstrap rows, retry times, pass state) logs no
// change: Swift posts none, the mirror posts one per pass.

func init() {
	RegisterOp(FamilyMirror, "SaveNodeMirrorCursor", Op(saveNodeMirrorCursor))
	RegisterOp(FamilyMirror, "SaveNodeMirrorAccountBootstrap", Op(saveNodeMirrorAccountBootstrap))
	RegisterOp(FamilyMirror, "ResetNodeMirror", Op(resetNodeMirror))
	RegisterOp(FamilyMirror, "SeedNodeMirrorAccount", Op(seedNodeMirrorAccount))
	RegisterOp(FamilyMirror, "MarkNodeMirrorAccountsExcluded", Op(markNodeMirrorAccountsExcluded))
	RegisterOp(FamilyMirror, "MarkNodeMirrorLinksListed", Op(markNodeMirrorLinksListed))
	RegisterOp(FamilyMirror, "SweepUnlistedMirroredMessages", Op(sweepUnlistedMirroredMessages))
	RegisterOp(FamilyMirror, "ScheduleMirrorAuditRetry", Op(scheduleMirrorAuditRetry))
	RegisterOp(FamilyMirror, "RebindNodeMirrorAccount", Op(rebindNodeMirrorAccount))
	RegisterOp(FamilyMirror, "RecordNodeMirrorPassSucceeded", Op(recordNodeMirrorPassSucceeded))
}

// NodeMirrorCursor is Swift's NodeMirrorCursor: the Node-wide delta position of the mirror.
type NodeMirrorCursor struct {
	NodeID      string `json:"nodeID"`
	DeltaCursor string `json:"deltaCursor"`
	Revision    string `json:"revision"`
	Complete    bool   `json:"complete"`
}

// Swift's NodeMirrorReconcileState raw values.
const (
	reconcileNone             = "none"
	reconcileAudit            = "audit"
	reconcileAwaitingBaseline = "awaiting_baseline"
)

func validReconcileState(state string) bool {
	return state == reconcileNone || state == reconcileAudit || state == reconcileAwaitingBaseline
}

// NodeMirrorAccountBootstrap is Swift's NodeMirrorAccountBootstrap: per-account bootstrap state, written for one
// Node binding.
type NodeMirrorAccountBootstrap struct {
	AccountID          string   `json:"accountID"`
	NodeID             string   `json:"nodeID"`
	LogicalMailboxID   string   `json:"logicalMailboxID"`
	SnapshotCursor     string   `json:"snapshotCursor"`
	Complete           bool     `json:"complete"`
	ReconcileState     string   `json:"reconcileState"`
	SnapshotGeneration int64    `json:"snapshotGeneration"`
	SweepPending       bool     `json:"sweepPending"`
	SnapshotRetryAt    *float64 `json:"snapshotRetryAt,omitempty"`
	NeedsReseed        bool     `json:"needsReseed"`
	EverComplete       bool     `json:"everComplete"`
}

func (b NodeMirrorAccountBootstrap) scope() NodeMirrorScope {
	return NodeMirrorScope{AccountID: b.AccountID, NodeID: b.NodeID, LogicalMailboxID: b.LogicalMailboxID}
}

// freshMirrorBootstrap is Swift's NodeMirrorAccountBootstrap(scope…, snapshotCursor: "", complete: false).
func freshMirrorBootstrap(scope NodeMirrorScope) NodeMirrorAccountBootstrap {
	return NodeMirrorAccountBootstrap{
		AccountID: scope.AccountID, NodeID: scope.NodeID, LogicalMailboxID: scope.LogicalMailboxID,
		ReconcileState: reconcileNone,
	}
}

// mirrorCurrentGenerationSQL is Swift's currentGenerationSQL: the account's current snapshot generation (binds the
// account ID).
const mirrorCurrentGenerationSQL = "COALESCE((SELECT snapshot_generation FROM node_mirror_account_bootstrap WHERE account_id = ?), 0)"

// SaveNodeMirrorCursorOp is saveNodeMirrorCursor(_:expected:).
type SaveNodeMirrorCursorOp struct {
	Cursor   NodeMirrorCursor  `json:"cursor"`
	Expected *NodeMirrorCursor `json:"expected,omitempty"`
}

// KindResult is the result of an op whose Swift method returns nothing.
type KindResult struct {
	Kind string `json:"kind"`
}

// saveNodeMirrorCursor ports saveNodeMirrorCursor: a compare-and-swap on the whole stored cursor. expected nil
// inserts only when no cursor exists; otherwise the stored cursor must equal expected (generationConflict).
func saveNodeMirrorCursor(o *OpTx, in SaveNodeMirrorCursorOp) (any, error) {
	cursor := in.Cursor
	if cursor.NodeID != swiftLowercased(cursor.NodeID) || cursor.NodeID == "" ||
		(in.Expected != nil && in.Expected.NodeID != cursor.NodeID) {
		return nil, Refuse(RefusalInvalidMirrorPayload, "cursor node ID")
	}
	stored, err := fetchNodeMirrorCursor(o, cursor.NodeID)
	if err != nil {
		return nil, err
	}
	if (stored == nil) != (in.Expected == nil) || (stored != nil && *stored != *in.Expected) {
		return nil, Refuse(RefusalGenerationConflict, "node mirror cursor")
	}
	if _, err := o.Exec(`
		INSERT INTO node_mirror_cursors (node_id, delta_cursor, revision, complete, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(node_id) DO UPDATE SET
		    delta_cursor = excluded.delta_cursor, revision = excluded.revision,
		    complete = excluded.complete, updated_at = excluded.updated_at`,
		cursor.NodeID, cursor.DeltaCursor, cursor.Revision, cursor.Complete, o.Seconds()); err != nil {
		return nil, err
	}
	return KindResult{Kind: "SaveNodeMirrorCursorResult"}, nil
}

func fetchNodeMirrorCursor(o *OpTx, nodeID string) (*NodeMirrorCursor, error) {
	var c NodeMirrorCursor
	err := o.QueryRow("SELECT node_id, delta_cursor, revision, complete FROM node_mirror_cursors WHERE node_id = ?", nodeID).
		Scan(&c.NodeID, &c.DeltaCursor, &c.Revision, &c.Complete)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// SaveNodeMirrorAccountBootstrapOp is saveNodeMirrorAccountBootstrap(_:). accountExists is whether the app DB's
// `accounts` has the bootstrap's account: the Swift wrapper reads it (requireBootstrapScope's first check), since
// `accounts` stays in the app DB.
type SaveNodeMirrorAccountBootstrapOp struct {
	Bootstrap     NodeMirrorAccountBootstrap `json:"bootstrap"`
	AccountExists bool                       `json:"accountExists"`
}

// saveNodeMirrorAccountBootstrap ports saveNodeMirrorAccountBootstrap: an upsert. A bootstrap row writes no mail,
// so it may be written before the flip: the account must exist and must not be Node-backed under another binding.
func saveNodeMirrorAccountBootstrap(o *OpTx, in SaveNodeMirrorAccountBootstrapOp) (any, error) {
	if !validReconcileState(in.Bootstrap.ReconcileState) {
		return nil, &InvalidOpError{Message: "bootstrap reconcileState " + in.Bootstrap.ReconcileState}
	}
	bootstrap := in.Bootstrap
	bootstrap.EverComplete = bootstrap.EverComplete || bootstrap.Complete // Swift's init
	if err := requireMirrorBootstrapScope(o, bootstrap.scope(), in.AccountExists); err != nil {
		return nil, err
	}
	if err := upsertMirrorBootstrap(o, bootstrap); err != nil {
		return nil, err
	}
	return KindResult{Kind: "SaveNodeMirrorAccountBootstrapResult"}, nil
}

// ResetNodeMirrorOp is resetNodeMirror(nodeID:).
type ResetNodeMirrorOp struct {
	NodeID string `json:"nodeID"`
}

// resetNodeMirror ports resetNodeMirror (stale delta cursor or rebuilt Node): drops the Node's cursor and reopens
// every bootstrap row written for it under a new snapshot generation, with a sweep pending. Links stay; a pending
// audit or epoch reset is kept.
func resetNodeMirror(o *OpTx, in ResetNodeMirrorOp) (any, error) {
	if _, err := o.Exec("DELETE FROM node_mirror_cursors WHERE node_id = ?", in.NodeID); err != nil {
		return nil, err
	}
	if _, err := o.Exec(`
		UPDATE node_mirror_account_bootstrap
		SET snapshot_cursor = '', complete = 0, snapshot_generation = snapshot_generation + 1,
		    sweep_pending = 1, updated_at = ?
		WHERE node_id = ?`, o.Seconds(), in.NodeID); err != nil {
		return nil, err
	}
	return KindResult{Kind: "ResetNodeMirrorResult"}, nil
}

// SeedNodeMirrorAccountOp is seedNodeMirrorAccount(_:). accountExists: as SaveNodeMirrorAccountBootstrapOp's.
type SeedNodeMirrorAccountOp struct {
	Scope         NodeMirrorScope `json:"scope"`
	AccountExists bool            `json:"accountExists"`
}

// seedNodeMirrorAccount ports seedNodeMirrorAccount (handover, before or after the flip): opens the account's
// bootstrap for scope. A new row starts fresh; a row for the same binding is re-bootstrapped under a new
// generation with a sweep pending, keeping any pending audit; a row for another binding is rebound (its links
// go). Writes no mail.
func seedNodeMirrorAccount(o *OpTx, in SeedNodeMirrorAccountOp) (any, error) {
	scope := in.Scope
	if scope.NodeID != swiftLowercased(scope.NodeID) || len(scope.LogicalMailboxID) != 43 {
		return nil, Refuse(RefusalInvalidMirrorPayload, "seed scope")
	}
	if err := requireMirrorBootstrapScope(o, scope, in.AccountExists); err != nil {
		return nil, err
	}
	existing, err := fetchMirrorBootstrap(o, scope.AccountID)
	if err != nil {
		return nil, err
	}
	if existing != nil && existing.scope() == scope {
		if _, err := o.Exec(`
			UPDATE node_mirror_account_bootstrap
			SET snapshot_cursor = '', complete = 0, snapshot_generation = snapshot_generation + 1,
			    sweep_pending = 1, needs_reseed = 0, updated_at = ?
			WHERE account_id = ?`, o.Seconds(), scope.AccountID); err != nil {
			return nil, err
		}
		return KindResult{Kind: "SeedNodeMirrorAccountResult"}, nil
	}
	if existing != nil {
		if _, err := o.Exec("DELETE FROM node_mirror_message_links WHERE account_id = ?", scope.AccountID); err != nil {
			return nil, err
		}
		if err := deleteNodeMirrorBackfill(o, scope.AccountID); err != nil {
			return nil, err
		}
	}
	if err := upsertMirrorBootstrap(o, freshMirrorBootstrap(scope)); err != nil {
		return nil, err
	}
	return KindResult{Kind: "SeedNodeMirrorAccountResult"}, nil
}

// MarkNodeMirrorAccountsExcludedOp is markNodeMirrorAccountsExcluded(nodeID:mirrored:).
type MarkNodeMirrorAccountsExcludedOp struct {
	NodeID   string   `json:"nodeID"`
	Mirrored []string `json:"mirrored"`
}

// markNodeMirrorAccountsExcluded ports markNodeMirrorAccountsExcluded: every bootstrap row of nodeID whose account
// is not in mirrored (Direct or in fallback right now) is flagged for a re-seed, since the pass about to run moves
// the shared delta cursor past its changes.
func markNodeMirrorAccountsExcluded(o *OpTx, in MarkNodeMirrorAccountsExcludedOp) (any, error) {
	query := "UPDATE node_mirror_account_bootstrap SET needs_reseed = 1, updated_at = ? WHERE node_id = ? AND needs_reseed = 0"
	args := []any{o.Seconds(), in.NodeID}
	if len(in.Mirrored) > 0 {
		query += " AND account_id NOT IN (" + strings.TrimSuffix(strings.Repeat("?, ", len(in.Mirrored)), ", ") + ")"
		for _, id := range in.Mirrored {
			args = append(args, id)
		}
	}
	if _, err := o.Exec(query, args...); err != nil {
		return nil, err
	}
	return KindResult{Kind: "MarkNodeMirrorAccountsExcludedResult"}, nil
}

// MarkNodeMirrorLinksListedOp is markNodeMirrorLinksListed(accountID:nodeMessageIDs:).
type MarkNodeMirrorLinksListedOp struct {
	AccountID      string   `json:"accountID"`
	NodeMessageIDs []string `json:"nodeMessageIDs"`
}

// markNodeMirrorLinksListed ports markNodeMirrorLinksListed: links this generation's snapshot listed but the mirror
// could not commit still exist on the Node, so the sweep must keep them (they take the current generation).
func markNodeMirrorLinksListed(o *OpTx, in MarkNodeMirrorLinksListedOp) (any, error) {
	for _, id := range in.NodeMessageIDs {
		if _, err := o.Exec(`
			UPDATE node_mirror_message_links SET snapshot_generation = `+mirrorCurrentGenerationSQL+`
			WHERE account_id = ? AND node_message_id = ?`, in.AccountID, in.AccountID, id); err != nil {
			return nil, err
		}
	}
	return KindResult{Kind: "MarkNodeMirrorLinksListedResult"}, nil
}

// SweepUnlistedMirroredMessagesOp is sweepUnlistedMirroredMessages(scope:).
type SweepUnlistedMirroredMessagesOp struct {
	Scope NodeMirrorScope `json:"scope"`
}

// SweepUnlistedMirroredMessagesResult carries how many linked messages the sweep removed.
type SweepUnlistedMirroredMessagesResult struct {
	Kind    string `json:"kind"`
	Removed int    `json:"removed"`
}

// sweepUnlistedMirroredMessages ports sweepUnlistedMirroredMessages: after a completed re-bootstrap (complete,
// sweep pending, no epoch baseline pending, same binding), removes the linked messages the fresh snapshot did not
// list (they left the Node while this device wasn't following it), owned memberships only, and clears the sweep.
func sweepUnlistedMirroredMessages(o *OpTx, in SweepUnlistedMirroredMessagesOp) (any, error) {
	result := SweepUnlistedMirroredMessagesResult{Kind: "SweepUnlistedMirroredMessagesResult"}
	scope := in.Scope
	if err := requireMirrorScope(o, scope); err != nil {
		return nil, err
	}
	row, err := fetchMirrorBootstrap(o, scope.AccountID)
	if err != nil {
		return nil, err
	}
	if row == nil || row.scope() != scope || !row.Complete || !row.SweepPending || row.ReconcileState == reconcileAwaitingBaseline {
		return result, nil
	}
	stale, err := mirrorQueryStrings(o, `
		SELECT node_message_id FROM node_mirror_message_links
		WHERE account_id = ? AND snapshot_generation < ? ORDER BY node_message_id`, scope.AccountID, row.SnapshotGeneration)
	if err != nil {
		return nil, err
	}
	for _, id := range stale {
		messageID, removed, err := removeMirrorLinked(o, scope, id, true)
		if err != nil {
			return nil, err
		}
		if removed {
			result.Removed++
			o.Changed(ChangeMailbox, messageID)
		}
	}
	if _, err := o.Exec("UPDATE node_mirror_account_bootstrap SET sweep_pending = 0, updated_at = ? WHERE account_id = ?",
		o.Seconds(), scope.AccountID); err != nil {
		return nil, err
	}
	return result, nil
}

// ScheduleMirrorAuditRetryOp is scheduleMirrorAuditRetry(accountID:nodeMessageIDs:at:).
type ScheduleMirrorAuditRetryOp struct {
	AccountID      string   `json:"accountID"`
	NodeMessageIDs []string `json:"nodeMessageIDs"`
	At             float64  `json:"at"`
}

// scheduleMirrorAuditRetry ports scheduleMirrorAuditRetry: an audit could not resolve these IDs (a coordinate
// conflict can be permanent), so they are retried at `at`, not on every pass.
func scheduleMirrorAuditRetry(o *OpTx, in ScheduleMirrorAuditRetryOp) (any, error) {
	for _, id := range in.NodeMessageIDs {
		if _, err := o.Exec("UPDATE node_mirror_message_links SET audit_retry_at = ? WHERE account_id = ? AND node_message_id = ?",
			in.At, in.AccountID, id); err != nil {
			return nil, err
		}
	}
	return KindResult{Kind: "ScheduleMirrorAuditRetryResult"}, nil
}

// RebindNodeMirrorAccountOp is rebindNodeMirrorAccount(_:). accountExists: as SaveNodeMirrorAccountBootstrapOp's.
type RebindNodeMirrorAccountOp struct {
	Scope         NodeMirrorScope `json:"scope"`
	AccountExists bool            `json:"accountExists"`
}

// rebindNodeMirrorAccount ports rebindNodeMirrorAccount: the account is mirrored under a new binding, so the old
// Node message IDs mean nothing; its links go and its bootstrap starts again. Local mail stays.
func rebindNodeMirrorAccount(o *OpTx, in RebindNodeMirrorAccountOp) (any, error) {
	if err := requireMirrorBootstrapScope(o, in.Scope, in.AccountExists); err != nil {
		return nil, err
	}
	if _, err := o.Exec("DELETE FROM node_mirror_message_links WHERE account_id = ?", in.Scope.AccountID); err != nil {
		return nil, err
	}
	// The old binding's backfill position names its snapshot (node_mirror_backfill.go).
	if err := deleteNodeMirrorBackfill(o, in.Scope.AccountID); err != nil {
		return nil, err
	}
	if err := upsertMirrorBootstrap(o, freshMirrorBootstrap(in.Scope)); err != nil {
		return nil, err
	}
	return KindResult{Kind: "RebindNodeMirrorAccountResult"}, nil
}

// RecordNodeMirrorPassSucceededOp is recordNodeMirrorPassSucceeded(nodeID:at:).
type RecordNodeMirrorPassSucceededOp struct {
	NodeID string  `json:"nodeID"`
	At     float64 `json:"at"`
}

// recordNodeMirrorPassSucceeded ports recordNodeMirrorPassSucceeded: a mirror pass of nodeID finished without a
// failure (the status line's "last synced").
func recordNodeMirrorPassSucceeded(o *OpTx, in RecordNodeMirrorPassSucceededOp) (any, error) {
	if _, err := o.Exec(`
		INSERT INTO node_mirror_pass_state (node_id, last_succeeded_at) VALUES (?, ?)
		ON CONFLICT(node_id) DO UPDATE SET last_succeeded_at = excluded.last_succeeded_at`,
		swiftLowercased(in.NodeID), in.At); err != nil {
		return nil, err
	}
	// An account of the Node that got no new mail still regroups its existing rows once (ensureThreadPass).
	rows, err := o.Query(`SELECT account_id FROM account_mail_sources WHERE kind = ? AND lower(node_id) = ? ORDER BY account_id`,
		sourceNodeBacked, swiftLowercased(in.NodeID))
	if err != nil {
		return nil, err
	}
	var accounts []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		accounts = append(accounts, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, id := range accounts {
		if err := o.ensureThreadPass(id); err != nil {
			return nil, err
		}
	}
	return KindResult{Kind: "RecordNodeMirrorPassSucceededResult"}, nil
}

// fetchMirrorBootstrap is Swift's SELECT * … decodeBootstrap: nil when the account has no row.
func fetchMirrorBootstrap(o *OpTx, accountID string) (*NodeMirrorAccountBootstrap, error) {
	var b NodeMirrorAccountBootstrap
	var retry sql.NullFloat64
	err := o.QueryRow(`
		SELECT account_id, node_id, logical_mailbox_id, snapshot_cursor, complete, reconcile_state,
		    snapshot_generation, sweep_pending, snapshot_retry_at, needs_reseed, ever_complete
		FROM node_mirror_account_bootstrap WHERE account_id = ?`, accountID).
		Scan(&b.AccountID, &b.NodeID, &b.LogicalMailboxID, &b.SnapshotCursor, &b.Complete, &b.ReconcileState,
			&b.SnapshotGeneration, &b.SweepPending, &retry, &b.NeedsReseed, &b.EverComplete)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !validReconcileState(b.ReconcileState) {
		return nil, Refuse(RefusalInvalidMirrorPayload, "stored reconcile state")
	}
	if retry.Valid {
		b.SnapshotRetryAt = &retry.Float64
	}
	b.EverComplete = b.EverComplete || b.Complete
	return &b, nil
}

// upsertMirrorBootstrap is Swift's upsertBootstrap.
func upsertMirrorBootstrap(o *OpTx, b NodeMirrorAccountBootstrap) error {
	_, err := o.Exec(`
		INSERT INTO node_mirror_account_bootstrap (
		    account_id, node_id, logical_mailbox_id, snapshot_cursor, complete, reconcile_state,
		    snapshot_generation, sweep_pending, snapshot_retry_at, needs_reseed, ever_complete, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id) DO UPDATE SET
		    node_id = excluded.node_id, logical_mailbox_id = excluded.logical_mailbox_id,
		    snapshot_cursor = excluded.snapshot_cursor, complete = excluded.complete,
		    reconcile_state = excluded.reconcile_state, snapshot_generation = excluded.snapshot_generation,
		    sweep_pending = excluded.sweep_pending, snapshot_retry_at = excluded.snapshot_retry_at,
		    needs_reseed = excluded.needs_reseed, ever_complete = excluded.ever_complete,
		    updated_at = excluded.updated_at`,
		b.AccountID, b.NodeID, b.LogicalMailboxID, b.SnapshotCursor, b.Complete, b.ReconcileState,
		b.SnapshotGeneration, b.SweepPending, b.SnapshotRetryAt, b.NeedsReseed, b.EverComplete, o.Seconds())
	return err
}

// requireMirrorBootstrapScope is Swift's requireBootstrapScope, the bookkeeping guard: the account exists and is
// not Node-backed under another binding (Direct and fallback accounts pass). accountExists comes from the Swift
// wrapper, which reads the app DB's `accounts` (core part second: the wrapper's read is the first check).
func requireMirrorBootstrapScope(o *OpTx, scope NodeMirrorScope, accountExists bool) error {
	if !accountExists {
		return Refuse(RefusalMirrorScopeChanged, "no such account")
	}
	var kind string
	var nodeID, logical sql.NullString
	err := o.QueryRow("SELECT kind, node_id, logical_mailbox_id FROM account_mail_sources WHERE account_id = ?", scope.AccountID).
		Scan(&kind, &nodeID, &logical)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if kind == "node_backed" && (!nodeID.Valid || nodeID.String != scope.NodeID || !logical.Valid || logical.String != scope.LogicalMailboxID) {
		return Refuse(RefusalMirrorScopeChanged, "bound to another Node")
	}
	return nil
}

// requireMirrorScope is Swift's requireMirrorScope, the mail-writing guard read inside the writing transaction:
// the account is Node-backed in `node` mode for exactly this binding.
func requireMirrorScope(o *OpTx, scope NodeMirrorScope) error {
	var kind string
	var mode, nodeID, logical sql.NullString
	err := o.QueryRow("SELECT kind, mode, node_id, logical_mailbox_id FROM account_mail_sources WHERE account_id = ?", scope.AccountID).
		Scan(&kind, &mode, &nodeID, &logical)
	if errors.Is(err, sql.ErrNoRows) {
		return Refuse(RefusalMirrorScopeChanged, "no mail source")
	}
	if err != nil {
		return err
	}
	if kind != "node_backed" || mode.String != "node" || !mode.Valid || !nodeID.Valid || nodeID.String != scope.NodeID ||
		!logical.Valid || logical.String != scope.LogicalMailboxID {
		return Refuse(RefusalMirrorScopeChanged, "mail source")
	}
	return nil
}

// mirrorQueryStrings runs a one-column query and collects it before the caller writes (Swift's fetchAll).
func mirrorQueryStrings(o *OpTx, query string, args ...any) ([]string, error) {
	rows, err := o.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		list = append(list, value)
	}
	return list, rows.Err()
}

// swiftLowercased is Swift's String.lowercased() where it can differ from strings.ToLower: U+0130 (İ) lowers to
// "i̇" (i and a combining dot above), the one unconditional multi-scalar lowercase mapping.
func swiftLowercased(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, "İ", "i̇"))
}
