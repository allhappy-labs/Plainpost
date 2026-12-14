package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// The Node mirror's reads (phase 6, P6-m): what core/nodeclient/mirror reads between its writes, as store-internal
// SQL. They are ports of the SQLiteMailStore reads NodeMailMirror made through the attach
// (SQLiteMailStore+NodeMailMirror.swift, +NodeClientReads.swift, +NodeMailMode.swift), with the same SQL. Each
// reads the writer's own connection outside any transaction: the mirror runs one pass at a time, and every write
// it decides on is checked again inside the write's transaction (requireMirrorScope, requireMirrorOwnedKeys, the
// cursor's compare-and-swap).

// NodeModeMirrorScopes are the scopes of every Node-backed account in node mode, by account (Swift's
// NodeMirrorScope(source:) over mailSources()): the accounts the mirror writes. A fallback or Direct account has
// none.
func (d *DB) NodeModeMirrorScopes(ctx context.Context) ([]NodeMirrorScope, error) {
	rows, err := d.query(ctx, `SELECT account_id, node_id, logical_mailbox_id FROM account_mail_sources
        WHERE kind = 'node_backed' AND mode = 'node' AND node_id IS NOT NULL AND logical_mailbox_id IS NOT NULL
        ORDER BY account_id`)
	if err != nil {
		return nil, fmt.Errorf("core store: node mirror scopes: %w", err)
	}
	defer rows.Close()
	list := []NodeMirrorScope{}
	for rows.Next() {
		var scope NodeMirrorScope
		if err := rows.Scan(&scope.AccountID, &scope.NodeID, &scope.LogicalMailboxID); err != nil {
			return nil, fmt.Errorf("core store: node mirror scopes: %w", err)
		}
		list = append(list, scope)
	}
	return list, rows.Err()
}

// nodeMirrorTables are the mirror's own tables (Swift's node-mode-v3-mirror migration).
var nodeMirrorTables = []string{"node_mirror_cursors", "node_mirror_account_bootstrap", "node_mirror_message_links",
	"node_mirror_membership_links", "node_mirror_attachment_links"}

// RequireNodeMirrorSchema is Swift's requireNodeMirrorSchema(): a schemaUnavailable refusal while any mirror table
// is absent, the read error when the probe can't read the database, nil otherwise. The mirror checks it before it
// asks the Node anything, so a database without the mirror never costs a Node request.
func (d *DB) RequireNodeMirrorSchema(ctx context.Context) error {
	var present int
	err := d.queryRow(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN (?, ?, ?, ?, ?)`,
		nodeMirrorTables[0], nodeMirrorTables[1], nodeMirrorTables[2], nodeMirrorTables[3], nodeMirrorTables[4]).Scan(&present)
	if err != nil {
		return fmt.Errorf("core store: node mirror schema: %w", err)
	}
	if present != len(nodeMirrorTables) {
		return Refuse(RefusalSchemaUnavailable, "node mirror tables")
	}
	return nil
}

// NodeMirrorCursor is the stored delta cursor of nodeID (Swift's nodeMirrorCursor(nodeID:)), nil before the first.
func (d *DB) NodeMirrorCursor(ctx context.Context, nodeID string) (*NodeMirrorCursor, error) {
	var c NodeMirrorCursor
	err := d.queryRow(ctx, `SELECT node_id, delta_cursor, revision, complete FROM node_mirror_cursors WHERE node_id = ?`,
		nodeID).Scan(&c.NodeID, &c.DeltaCursor, &c.Revision, &c.Complete)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("core store: node mirror cursor: %w", err)
	}
	return &c, nil
}

// NodeMirrorBootstrap is accountID's bootstrap row (Swift's nodeMirrorAccountBootstrap(accountID:)), nil when none.
// EverComplete includes Complete, as Swift's decodeBootstrap reads it.
func (d *DB) NodeMirrorBootstrap(ctx context.Context, accountID string) (*NodeMirrorAccountBootstrap, error) {
	var b NodeMirrorAccountBootstrap
	var retry sql.NullFloat64
	err := d.queryRow(ctx, `
		SELECT account_id, node_id, logical_mailbox_id, snapshot_cursor, complete, reconcile_state,
		    snapshot_generation, sweep_pending, snapshot_retry_at, needs_reseed, ever_complete
		FROM node_mirror_account_bootstrap WHERE account_id = ?`, accountID).
		Scan(&b.AccountID, &b.NodeID, &b.LogicalMailboxID, &b.SnapshotCursor, &b.Complete, &b.ReconcileState,
			&b.SnapshotGeneration, &b.SweepPending, &retry, &b.NeedsReseed, &b.EverComplete)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("core store: node mirror bootstrap: %w", err)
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

// NodeMirrorLinkedMessage is the local message nodeMessageID is linked to in accountID (Swift's
// messageID(forNodeMessageID:accountID:)); "" when it isn't linked.
func (d *DB) NodeMirrorLinkedMessage(ctx context.Context, accountID, nodeMessageID string) (string, error) {
	var id string
	err := d.queryRow(ctx, `SELECT message_id FROM node_mirror_message_links WHERE account_id = ? AND node_message_id = ?`,
		accountID, nodeMessageID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("core store: node mirror link: %w", err)
	}
	return id, nil
}

// NodeMirrorListedCount is how many messages the account's current snapshot listed so far (Swift's
// nodeMirrorListedCount(accountID:)): a window stops the snapshot at its size. Once the snapshot recorded the
// window's floor (NodeMirrorPaging.FloorSentAt), a link whose message was sent before it doesn't count: mail paged in
// below the window or mirrored as a search hit is not part of the window (scroll past the window, "Window
// bookkeeping"). A message without a date counts.
func (d *DB) NodeMirrorListedCount(ctx context.Context, accountID string) (int, error) {
	floor, err := d.nodeMirrorWindowFloor(ctx, accountID)
	if err != nil {
		return 0, err
	}
	var count int
	if floor == nil {
		err = d.queryRow(ctx, `SELECT COUNT(*) FROM node_mirror_message_links
        WHERE account_id = ? AND snapshot_generation = `+mirrorCurrentGenerationSQL, accountID, accountID).Scan(&count)
	} else {
		err = d.queryRow(ctx, `SELECT COUNT(*) FROM node_mirror_message_links AS link
        JOIN messages AS message ON message.id = link.message_id
        WHERE link.account_id = ? AND link.snapshot_generation = `+mirrorCurrentGenerationSQL+`
          AND (message.sent_at IS NULL OR message.sent_at >= ?)`, accountID, accountID, *floor).Scan(&count)
	}
	if err != nil {
		return 0, fmt.Errorf("core store: node mirror listed count: %w", err)
	}
	return count, nil
}

// NodeMirrorWindow is how many messages of the account are mirrored and the oldest send date among them, in
// seconds (nil when none has one): the floor of a recent-mail window (Swift's nodeMirrorWindow(accountID:)). Once the
// snapshot recorded the window's floor (NodeMirrorPaging.FloorSentAt) it is that floor, and only messages at or
// above it (or without a date) count: a search hit or paged mail below the window neither fills the window nor lowers
// its floor, so a later change to an old message stays out (scroll past the window, "Window bookkeeping").
func (d *DB) NodeMirrorWindow(ctx context.Context, accountID string) (int, *float64, error) {
	floor, err := d.nodeMirrorWindowFloor(ctx, accountID)
	if err != nil {
		return 0, nil, err
	}
	var count int
	var oldest sql.NullFloat64
	if floor == nil {
		err = d.queryRow(ctx, `SELECT COUNT(*), MIN(message.sent_at)
        FROM node_mirror_message_links AS link JOIN messages AS message ON message.id = link.message_id
        WHERE link.account_id = ?`, accountID).Scan(&count, &oldest)
	} else {
		err = d.queryRow(ctx, `SELECT COUNT(*), ?
        FROM node_mirror_message_links AS link JOIN messages AS message ON message.id = link.message_id
        WHERE link.account_id = ? AND (message.sent_at IS NULL OR message.sent_at >= ?)`, *floor, accountID, *floor).Scan(&count, &oldest)
	}
	if err != nil {
		return 0, nil, fmt.Errorf("core store: node mirror window: %w", err)
	}
	if !oldest.Valid {
		return count, nil, nil
	}
	return count, &oldest.Float64, nil
}

// NodeMirrorHasUnlinkedMessage reports whether the account holds a live message with a membership that no Node
// message is linked to, arrived (else sent) at or before atOrBefore seconds, or undated (Swift's
// hasUnlinkedMessage(accountID:datedAtOrBefore:)).
func (d *DB) NodeMirrorHasUnlinkedMessage(ctx context.Context, accountID string, atOrBefore float64) (bool, error) {
	var exists bool
	err := d.queryRow(ctx, `SELECT EXISTS(
            SELECT 1 FROM messages AS message
            WHERE message.account_id = ? AND message.is_deleted = 0
              AND NOT EXISTS(
                  SELECT 1 FROM node_mirror_message_links AS link
                  WHERE link.account_id = ? AND link.message_id = message.id
              )
              AND EXISTS(
                  SELECT 1 FROM mailbox_messages AS membership
                  WHERE membership.account_id = ? AND membership.message_id = message.id
              )
              AND COALESCE(
                  (SELECT MAX(membership.internal_date) FROM mailbox_messages AS membership
                   WHERE membership.account_id = ? AND membership.message_id = message.id),
                  message.sent_at, -1
              ) <= ?
        )`, accountID, accountID, accountID, accountID, atOrBefore).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("core store: node mirror unlinked messages: %w", err)
	}
	return exists, nil
}

// VerifyStableMessageKey is the local message holding key ("" when none), refused messageIdentityMismatch when that
// message's RFC Message-ID differs from rfcMessageID (both normalized; Swift's verifyStableMessageKey).
func (d *DB) VerifyStableMessageKey(ctx context.Context, key StableMessageKey, rfcMessageID *string) (string, error) {
	var messageID string
	var stored sql.NullString
	err := d.queryRow(ctx, `SELECT mm.message_id, m.rfc_message_id
        FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id
        WHERE mm.account_id = ? AND mm.mailbox_path = ? AND mm.uid_validity = ? AND mm.uid = ?`,
		key.AccountID, key.MailboxPath, key.UIDValidity, key.UID).Scan(&messageID, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("core store: stable message key: %w", err)
	}
	if rfcMessageID != nil && stored.Valid {
		expected, okExpected := NormalizedRFCMessageID(*rfcMessageID)
		have, okHave := NormalizedRFCMessageID(stored.String)
		if okExpected && okHave && expected != have {
			return "", Refuse(RefusalMessageIdentityMismatch, "key held by another RFC Message-ID")
		}
	}
	return messageID, nil
}

// NormalizedRFCMessageID is Swift's normalizedRFCMessageID: whitespace and one pair of angle brackets trimmed, the
// domain (after the last @) lowercased, the local part kept; false when nothing is left.
func NormalizedRFCMessageID(value string) (string, bool) {
	trimmed := strings.TrimFunc(value, isSwiftWhitespaceOrNewline)
	if strings.HasPrefix(trimmed, "<") && strings.HasSuffix(trimmed, ">") && len(trimmed) >= 2 {
		trimmed = trimmed[1 : len(trimmed)-1]
	}
	if trimmed == "" {
		return "", false
	}
	at := strings.LastIndexByte(trimmed, '@')
	if at < 0 {
		return trimmed, true
	}
	return trimmed[:at] + "@" + strings.ToLower(trimmed[at+1:]), true
}

// isSwiftWhitespaceOrNewline is CharacterSet.whitespacesAndNewlines (Unicode White_Space).
func isSwiftWhitespaceOrNewline(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0x85, 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// MessageAccount is the account messageID belongs to ("" when there is no such message).
func (d *DB) MessageAccount(ctx context.Context, messageID string) (string, error) {
	var account string
	err := d.queryRow(ctx, `SELECT account_id FROM messages WHERE id = ? AND `+visible(""), messageID).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("core store: message account: %w", err)
	}
	return account, nil
}

// MirroredNodeMessageIDs are the account's linked Node message IDs after after, in byte order, at most limit
// (Swift's mirroredNodeMessageIDs(accountID:after:limit:)).
func (d *DB) MirroredNodeMessageIDs(ctx context.Context, accountID, after string, limit int) ([]string, error) {
	if limit <= 0 {
		return []string{}, nil
	}
	return d.mirrorStrings(ctx, `SELECT node_message_id FROM node_mirror_message_links
        WHERE account_id = ? AND node_message_id > ? ORDER BY node_message_id LIMIT ?`, accountID, after, limit)
}

// DueMirrorAuditRetries are the account's audit retries due at now seconds, in ID order (Swift's
// dueMirrorAuditRetries(accountID:now:limit:)).
func (d *DB) DueMirrorAuditRetries(ctx context.Context, accountID string, now float64, limit int) ([]string, error) {
	if limit <= 0 {
		return []string{}, nil
	}
	return d.mirrorStrings(ctx, `SELECT node_message_id FROM node_mirror_message_links
        WHERE account_id = ? AND audit_retry_at IS NOT NULL AND audit_retry_at <= ?
        ORDER BY node_message_id LIMIT ?`, accountID, now, limit)
}

// NodeMirrorHydrationItem is one link waiting for bodies or attachments (Swift's NodeMirrorHydrationItem).
type NodeMirrorHydrationItem struct {
	MessageID     string
	NodeMessageID string
	State         string
}

// PendingMirrorHydration are the account's links waiting for bodies or attachments: pending ones, then failed ones
// whose back-off passed at now seconds (Swift's pendingMirrorHydration(accountID:limit:now:)).
func (d *DB) PendingMirrorHydration(ctx context.Context, accountID string, limit int, now float64) ([]NodeMirrorHydrationItem, error) {
	list := []NodeMirrorHydrationItem{}
	if limit <= 0 {
		return list, nil
	}
	rows, err := d.query(ctx, `SELECT message_id, node_message_id, hydration_state FROM node_mirror_message_links
        WHERE account_id = ? AND (hydration_state = 'pending'
            OR (hydration_state = 'failed' AND (hydration_next_at IS NULL OR hydration_next_at <= ?)))
        ORDER BY hydration_state = 'failed', node_message_id LIMIT ?`, accountID, now, limit)
	if err != nil {
		return nil, fmt.Errorf("core store: pending mirror hydration: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item NodeMirrorHydrationItem
		if err := rows.Scan(&item.MessageID, &item.NodeMessageID, &item.State); err != nil {
			return nil, fmt.Errorf("core store: pending mirror hydration: %w", err)
		}
		switch item.State {
		case hydrationPending, hydrationComplete, hydrationFailed:
		default:
			return nil, Refuse(RefusalInvalidMirrorPayload, "stored hydration state")
		}
		list = append(list, item)
	}
	return list, rows.Err()
}

func (d *DB) mirrorStrings(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := d.query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: node mirror read: %w", err)
	}
	defer rows.Close()
	list := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, fmt.Errorf("core store: node mirror read: %w", err)
		}
		list = append(list, value)
	}
	return list, rows.Err()
}

// NodeMirrorHasUnmarkedExcluded is whether MarkNodeMirrorAccountsExcluded has a row to mark: a bootstrap row of
// nodeID, not flagged for a re-seed, whose account is not in mirrored.
func (d *DB) NodeMirrorHasUnmarkedExcluded(ctx context.Context, nodeID string, mirrored []string) (bool, error) {
	query := "SELECT EXISTS(SELECT 1 FROM node_mirror_account_bootstrap WHERE node_id = ? AND needs_reseed = 0"
	args := []any{nodeID}
	if len(mirrored) > 0 {
		query += " AND account_id NOT IN (" + strings.TrimSuffix(strings.Repeat("?, ", len(mirrored)), ", ") + ")"
		for _, id := range mirrored {
			args = append(args, id)
		}
	}
	var found bool
	if err := d.queryRow(ctx, query+")", args...).Scan(&found); err != nil {
		return false, fmt.Errorf("core store: node mirror excluded accounts: %w", err)
	}
	return found, nil
}
