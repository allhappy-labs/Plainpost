package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
)

// The router's reads of the journal, the account's source and the mirror (P6-r1, decision 6): store-internal SQL
// the core's MailIntentRouter (core/nodeclient/router) runs, each the port of the Swift store read
// MailIntentRouter makes (SQLiteMailStore+NodeMailMode.swift's journal reads, mailSource(accountID:),
// accountID(forMessageID:), nodeMessageID(for:), nodeMirrorAccountBootstrap(accountID:)). They read the writer
// connection, so a read that follows one of the router's writes sees it. None is exposed to the hosts: the
// UI-facing reads are P6-q's.

// MailIntent is mailIntent(operationID:): nil when the operation was never journaled.
func (d *DB) MailIntent(ctx context.Context, operationID string) (*MailIntentRecord, error) {
	r, err := scanMailIntent(d.db.QueryRowContext(ctx, `SELECT `+mailIntentColumns+` FROM mail_intent_journal WHERE operation_id = ?`, operationID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// MailIntents is mailIntents(accountID:states:): the account's intents in states, oldest first (created_at, then
// operation ID: the drain order).
func (d *DB) MailIntents(ctx context.Context, accountID string, states ...MailIntentState) ([]MailIntentRecord, error) {
	if len(states) == 0 {
		return []MailIntentRecord{}, nil
	}
	args := []any{accountID}
	marks := make([]string, len(states))
	for index, state := range states {
		marks[index] = "?"
		args = append(args, string(state))
	}
	return d.queryMailIntents(ctx, `WHERE account_id = ? AND state IN (`+strings.Join(marks, ", ")+`) ORDER BY created_at, operation_id`, args...)
}

// MailIntentsByIdempotencyKey is mailIntents(idempotencyKey:): the rows that carry key (an archive batch's rows
// share theirs), by operation ID.
func (d *DB) MailIntentsByIdempotencyKey(ctx context.Context, key string) ([]MailIntentRecord, error) {
	return d.queryMailIntents(ctx, `WHERE idempotency_key = ? OR (idempotency_key IS NULL AND operation_id = ?) ORDER BY operation_id`, key, key)
}

// UnstartedMailIntents is rerouteUnstartedDirectIntents(accountID:now:)'s read: the account's route-nil `pending`
// rows (not credential_push), in drain order. Nothing is written: their route is fixed when a dispatch begins.
func (d *DB) UnstartedMailIntents(ctx context.Context, accountID string) ([]MailIntentRecord, error) {
	return d.queryMailIntents(ctx, `WHERE account_id = ? AND state = 'pending' AND route IS NULL AND kind != 'credential_push'
		ORDER BY created_at, operation_id`, accountID)
}

// OlderPendingMailIntent is olderPendingIntent(sharingTargetWith:): the oldest still-unrouted pending change older
// than the operation's (in drain order) to the same message or draft; nil when none (or no such operation).
func (d *DB) OlderPendingMailIntent(ctx context.Context, operationID string) (*MailIntentRecord, error) {
	record, err := d.MailIntent(ctx, operationID)
	if err != nil || record == nil || (record.MessageID == nil && record.DraftID == nil) {
		return nil, err
	}
	found, err := d.queryMailIntents(ctx, `
		WHERE account_id = ? AND state = 'pending' AND route IS NULL AND kind != 'credential_push'
		  AND operation_id != ?
		  AND ((? IS NOT NULL AND message_id = ?) OR (? IS NOT NULL AND draft_id = ?))
		  AND (created_at < ? OR (created_at = ? AND operation_id < ?))
		ORDER BY created_at, operation_id
		LIMIT 1`,
		record.AccountID, record.OperationID,
		record.MessageID, record.MessageID, record.DraftID, record.DraftID,
		record.CreatedAt, record.CreatedAt, record.OperationID)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	return &found[0], nil
}

// MailIntentCanonicalOperation is mailIntentCanonicalOperation(operationID:): the exact signed bytes stored with
// the row, or an archive batch's bytes under the row's key; nil when none are stored. found is false when the
// operation was never journaled.
func (d *DB) MailIntentCanonicalOperation(ctx context.Context, operationID string) (bytes []byte, found bool, err error) {
	var own []byte
	var key sql.NullString
	err = d.db.QueryRowContext(ctx, `SELECT canonical_operation, idempotency_key FROM mail_intent_journal WHERE operation_id = ?`,
		operationID).Scan(&own, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if own != nil || !key.Valid {
		return own, true, nil
	}
	var batch []byte
	err = d.db.QueryRowContext(ctx, `SELECT canonical_operation FROM mail_intent_batch_operations WHERE idempotency_key = ?`,
		key.String).Scan(&batch)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, true, nil
	}
	return batch, true, err
}

// MailIntentSendInFlight is mailIntentSendInFlight(draftID:): a send of the draft is queued, in flight or done.
func (d *DB) MailIntentSendInFlight(ctx context.Context, draftID string) (bool, error) {
	var exists bool
	err := d.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mail_intent_journal
		WHERE kind = 'send' AND draft_id = ? AND state != 'failed')`, draftID).Scan(&exists)
	return exists, err
}

func (d *DB) queryMailIntents(ctx context.Context, where string, args ...any) ([]MailIntentRecord, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT `+mailIntentColumns+` FROM mail_intent_journal `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := []MailIntentRecord{}
	for rows.Next() {
		r, err := scanMailIntent(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// AccountMailSourceOf is mailSource(accountID:): the account's source row; an account with none is Direct at
// generation 0 (Swift's default, as AccountDirectSource reads it).
func (d *DB) AccountMailSourceOf(ctx context.Context, accountID string) (AccountMailSource, error) {
	source := AccountMailSource{AccountID: accountID, Kind: sourceDirect}
	var mode, node, logical, identity sql.NullString
	err := d.db.QueryRowContext(ctx, `SELECT kind, mode, node_id, logical_mailbox_id, provider_identity, generation
		FROM account_mail_sources WHERE account_id = ?`, accountID).Scan(&source.Kind, &mode, &node, &logical, &identity, &source.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return source, nil
	}
	if err != nil {
		return AccountMailSource{}, err
	}
	source.Mode, source.NodeID, source.LogicalMailboxID, source.ProviderIdentity = journalString(mode), journalString(node),
		journalString(logical), journalString(identity)
	source.Recorded = true
	return source, nil
}

// IsNodeMode is a Node-backed source following its Node (not in fallback).
func (s AccountMailSource) IsNodeMode() bool {
	return s.Kind == sourceNodeBacked && s.Mode != nil && *s.Mode == modeNode
}

// IsNodeBacked is a Node-backed source, in either mode.
func (s AccountMailSource) IsNodeBacked() bool { return s.Kind == sourceNodeBacked }

// AccountOfMessage is accountID(forMessageID:): "" when no message has the ID.
func (d *DB) AccountOfMessage(ctx context.Context, messageID string) (string, error) {
	var account sql.NullString
	err := d.queryRow(ctx, `SELECT account_id FROM messages WHERE id = ? AND `+visible(""), messageID).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !account.Valid) {
		return "", nil
	}
	return account.String, err
}

// NodeMessageIDOf is nodeMessageID(for:): the message's Node copy, "" when the mirror hasn't linked it.
func (d *DB) NodeMessageIDOf(ctx context.Context, messageID string) (string, error) {
	var node string
	err := d.db.QueryRowContext(ctx, `SELECT node_message_id FROM node_mirror_message_links WHERE message_id = ?
		ORDER BY node_message_id LIMIT 1`, messageID).Scan(&node)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return node, err
}

// NodeMessageIDsFor are the Node messages a change to messageID goes to, sorted; none when the mirror hasn't linked
// the message. One local message is every folder copy of one RFC message, and a Node on a non-Gmail account holds
// each copy as its own message, so there can be several (MR-2):
//   - a read or star change goes to all of them: the state is the message's;
//   - an archive, delete or move goes to the ones that own the copies the change acts on. Those are the copies the
//     change shown early took out (operationID's queued change); without one, the Inbox copies for an archive and
//     the copies in the message's list folder otherwise;
//   - when none of that names a linked copy, the first by ID, as before.
func (d *DB) NodeMessageIDsFor(ctx context.Context, messageID, operationID string, kind MailIntentKind) ([]string, error) {
	all, err := d.queryStrings(ctx, `SELECT node_message_id FROM node_mirror_message_links WHERE message_id = ? ORDER BY node_message_id`, messageID)
	if err != nil || len(all) <= 1 {
		return all, err
	}
	switch kind {
	case MailIntentArchive, MailIntentDelete, MailIntentMove:
	default:
		return all, nil
	}
	owners := func(query string, args ...any) ([]string, error) {
		return d.queryStrings(ctx, `SELECT DISTINCT link.node_message_id FROM node_mirror_membership_links link
			JOIN node_mirror_message_links message ON message.account_id = link.account_id AND message.node_message_id = link.node_message_id
			WHERE message.message_id = ? AND `+query+` ORDER BY link.node_message_id`, append([]any{messageID}, args...)...)
	}
	if copies, shown, err := d.QueuedCopies(ctx, operationID); err != nil {
		return nil, err
	} else if shown && len(copies) > 0 {
		seen := map[string]bool{}
		var ids []string
		for _, key := range copies {
			found, err := owners(`link.mailbox_path = ? AND link.uid_validity = ? AND link.uid = ?`, key.MailboxPath, key.UIDValidity, key.UID)
			if err != nil {
				return nil, err
			}
			for _, id := range found {
				if !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
		}
		if len(ids) > 0 {
			sort.Strings(ids)
			return ids, nil
		}
	}
	var ids []string
	if kind == MailIntentArchive {
		ids, err = owners(`link.mailbox_path = 'INBOX' COLLATE NOCASE`)
	} else {
		ids, err = owners(`link.mailbox_path = (SELECT mailbox_path FROM messages WHERE id = ?)`, messageID)
	}
	if err != nil || len(ids) > 0 {
		return ids, err
	}
	return all[:1], nil
}

// NodeMirrorBootstrapOf is nodeMirrorAccountBootstrap(accountID:): nil when the account has no bootstrap row.
func (d *DB) NodeMirrorBootstrapOf(ctx context.Context, accountID string) (*NodeMirrorAccountBootstrap, error) {
	var bootstrap *NodeMirrorAccountBootstrap
	err := d.journalReadTx(ctx, func(o *OpTx) (err error) {
		bootstrap, err = fetchMirrorBootstrap(o, accountID)
		return err
	})
	return bootstrap, err
}

// MirrorMayStillLink is NodeMailMirror.mayStillLink: whether the account's mirror may still link a message to its
// Node copy (no bootstrap row for this binding yet, a bootstrap not complete, a snapshot still paging, or a
// reseed owed).
func MirrorMayStillLink(row *NodeMirrorAccountBootstrap, scope NodeMirrorScope) bool {
	if row == nil || row.scope() != scope {
		return true
	}
	return !row.Complete || row.SnapshotCursor != "" || row.NeedsReseed
}

// MessageMailboxKeys is mailboxKeys(of:): the message's copies, before a Direct dispatch changes them.
func (d *DB) MessageMailboxKeys(ctx context.Context, messageID string) ([]StableMessageKey, error) {
	var keys []StableMessageKey
	err := d.journalReadTx(ctx, func(o *OpTx) (err error) {
		keys, err = mailboxKeys(o, messageID)
		return err
	})
	return keys, err
}

// journalReadTx runs fn over a read-only transaction of the writer connection, so the op helpers' reads (which take an
// OpTx) serve a plain read; nothing is written or logged.
func (d *DB) journalReadTx(ctx context.Context, fn func(o *OpTx) error) error {
	tx, err := d.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return fn(&OpTx{Ctx: ctx, Tx: tx})
}
