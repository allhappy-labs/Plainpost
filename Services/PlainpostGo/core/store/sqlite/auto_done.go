package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Auto Done's log (Auto Done in the core, decisions 5 and 6; docs/plans/2026-11-29-auto-done-in-core-design.md). A
// row in auto_done_log keeps its message from Auto Done for good, whatever its reason:
//   - done: Auto Done marked it Done (MarkAutoDone);
//   - kept: the person moved it back to the Inbox on this device, Undo included (MarkAutoDoneKept, the router's);
//   - leftInbox: a sync saw it leave this device's Inbox while it carried an Auto Done label, whoever moved it
//     (noteAutoDoneLeftInbox, the Direct sync's and the Node mirror's).
//
// For a Node-backed account, done and kept also go to every device through the account's membership as an
// auto_done.v1 record keyed by the Node message (the Node's message ID is the same on every device; the local one
// is not: it is derived from the device's account ID). A pulled record adds a row; a row already here wins (first
// write wins), and a tombstone (the Node's retention) removes nothing.

// The auto_done_log reasons.
const (
	AutoDoneDone      = "done"
	AutoDoneKept      = "kept"
	AutoDoneLeftInbox = "leftInbox"
)

// MarkAutoDone records an Auto Done after its archive went (store first): a new row, or a leftInbox row the archive
// itself left (the sync saw the message go) made done. For a Node-backed account the record is queued for its
// membership's Node. It reports whether the row is new or became done.
func (d *DB) MarkAutoDone(ctx context.Context, messageID, labelID, accountID string) (bool, error) {
	if strings.TrimSpace(messageID) == "" || strings.TrimSpace(labelID) == "" || strings.TrimSpace(accountID) == "" {
		return false, Refused("Auto Done needs a message, label and account.")
	}
	var inserted bool
	err := d.Update(ctx, func(tx *sql.Tx) error {
		now := nowSeconds()
		result, err := tx.ExecContext(ctx, `INSERT INTO auto_done_log (message_id, label_id, account_id, done_at, reason)
            VALUES (?, ?, ?, ?, 'done')
            ON CONFLICT(message_id) DO UPDATE SET label_id = excluded.label_id, account_id = excluded.account_id,
                done_at = excluded.done_at, reason = 'done'
            WHERE auto_done_log.reason = 'leftInbox'`, messageID, labelID, accountID, now)
		if err != nil {
			return err
		}
		n, _ := result.RowsAffected()
		inserted = n == 1
		if !inserted {
			return nil
		}
		if err := queueAutoDoneRecord(ctx, tx, accountID, messageID, triage.AutoDoneRecord{LabelID: labelID,
			Reason: triage.AutoDoneReasonDone, At: now}); err != nil {
			return err
		}
		_, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, []string{messageID})
		return err
	})
	return inserted, err
}

// MarkAutoDoneKept records that the person moved messageIDs back to the Inbox on this device (a move to the Inbox,
// an Undo's inverse): each one Auto Done acted on, or that carries an Auto Done label, is kept from Auto Done for
// good, and for a Node-backed account the record is queued for its Node. Messages with neither are left alone. It
// returns how many rows it wrote.
func (d *DB) MarkAutoDoneKept(ctx context.Context, messageIDs []string) (int, error) {
	ids := firstOccurrences(messageIDs)
	if len(ids) == 0 {
		return 0, nil
	}
	written := 0
	err := d.Update(ctx, func(tx *sql.Tx) error {
		written = 0
		now := nowSeconds()
		for _, id := range ids {
			var account, label, reason sql.NullString
			err := tx.QueryRowContext(ctx, `SELECT m.account_id, COALESCE(d.label_id, (
                    SELECT MIN(a.label_id) FROM message_label_assignments a
                    JOIN mail_labels l ON l.id = a.label_id AND l.auto_done = 1
                    WHERE a.message_id = m.id AND a.source_kind = 'smartInbox')), d.reason
                FROM messages m LEFT JOIN auto_done_log d ON d.message_id = m.id
                WHERE m.id = ? AND `+visible("m"), id).Scan(&account, &label, &reason)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if !label.Valid || label.String == "" || reason.String == AutoDoneKept {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO auto_done_log (message_id, label_id, account_id, done_at, reason)
                VALUES (?, ?, ?, ?, 'kept')
                ON CONFLICT(message_id) DO UPDATE SET reason = 'kept', done_at = excluded.done_at`,
				id, label.String, account.String, now); err != nil {
				return err
			}
			written++
			if err := queueAutoDoneRecord(ctx, tx, account.String, id, triage.AutoDoneRecord{LabelID: label.String,
				Reason: triage.AutoDoneReasonKept, At: now}); err != nil {
				return err
			}
		}
		return nil
	})
	return written, err
}

// noteAutoDoneLeftInbox is a sync's part (decision 5): messageID's Inbox copy is gone, so when no Inbox copy is left
// and the message carries an Auto Done label it stays out of Auto Done for good (leftInbox). A row already there
// stays as it is. Called in the sync's transaction, after the copy went.
func noteAutoDoneLeftInbox(ctx context.Context, tx sqlTx, messageID string) error {
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO auto_done_log (message_id, label_id, account_id, done_at, reason)
        SELECT m.id, MIN(a.label_id), COALESCE(m.account_id, ''), ?, 'leftInbox'
        FROM messages m
        JOIN message_label_assignments a ON a.message_id = m.id AND a.source_kind = 'smartInbox'
        JOIN mail_labels l ON l.id = a.label_id AND l.auto_done = 1 AND m.sent_at >= l.auto_done_since
        WHERE m.id = ? AND NOT EXISTS (
            SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id AND mm.mailbox_path = 'INBOX' COLLATE NOCASE)
        GROUP BY m.id`, nowSeconds(), messageID)
	return err
}

// ForgetAutoDoneLeftInbox undoes the leftInbox row Auto Done's own archive wrote (its store-first change takes the
// Inbox copy out, which writes one) once that archive failed and its copy is back in the Inbox: the message never
// left, so the retry may take it. A done or kept row, or a message still out of the Inbox, is left alone. It reports
// whether it removed a row.
func (d *DB) ForgetAutoDoneLeftInbox(ctx context.Context, messageID string) (bool, error) {
	var removed bool
	err := d.Update(ctx, func(tx *sql.Tx) error {
		did, err := execChanged(ctx, tx, `DELETE FROM auto_done_log WHERE message_id = ? AND reason = 'leftInbox' AND EXISTS (
            SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = auto_done_log.message_id AND mm.mailbox_path = 'INBOX' COLLATE NOCASE)`,
			messageID)
		removed = did
		return err
	})
	return removed, err
}

// queueAutoDoneRecord queues record (its message filled in here) for accountID's Node when the account is
// Node-backed and messageID is a mirrored Node message; a Direct account shares nothing (it has no channel).
func queueAutoDoneRecord(ctx context.Context, tx *sql.Tx, accountID, messageID string, record triage.AutoDoneRecord) error {
	var kind string
	var node sql.NullString
	switch err := tx.QueryRowContext(ctx, `SELECT kind, node_id FROM account_mail_sources WHERE account_id = ?`, accountID).Scan(&kind, &node); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	if kind != sourceNodeBacked {
		return nil
	}
	var nodeMessageID string
	switch err := tx.QueryRowContext(ctx, `SELECT node_message_id FROM node_mirror_message_links
        WHERE account_id = ? AND message_id = ? ORDER BY node_message_id LIMIT 1`, accountID, messageID).Scan(&nodeMessageID); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	record.MessageID = nodeMessageID
	payload, err := triage.EncodeAutoDoneRecord(record)
	if err != nil {
		return err
	}
	return queueUserRecordChange(ctx, tx, triage.AutoDoneRecordKind, triage.AutoDoneRecordID(nodeMessageID), "",
		strings.ToLower(node.String), payload)
}

// autoDoneRecordNode is coreRecordNode for auto_done.v1: the Node of the account that has the record's Node message
// here; not known while no account here mirrored it (a tombstone's payload is gone, so never known).
func autoDoneRecordNode(ctx context.Context, q queryer, payload []byte) (string, bool, error) {
	if payload == nil {
		return "", false, nil
	}
	record, err := triage.DecodeAutoDoneRecord(payload)
	if err != nil {
		return "", false, nil
	}
	var account string
	switch err := q.QueryRowContext(ctx, `SELECT account_id FROM node_mirror_message_links WHERE node_message_id = ?
        ORDER BY account_id LIMIT 1`, record.MessageID).Scan(&account); {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, err
	}
	return accountNode(ctx, q, account)
}

// writeRemoteAutoDoneRecord applies a pulled auto_done.v1: a row for each local copy of its Node message, unless one
// is there (first write wins). Parked while no account here mirrored the message, or when it doesn't read.
func writeRemoteAutoDoneRecord(ctx context.Context, tx *sql.Tx, r RemoteUserRecord) (changed, parked bool, err error) {
	record, decodeErr := triage.DecodeAutoDoneRecord(r.Payload)
	if decodeErr != nil || triage.AutoDoneRecordID(record.MessageID) != r.RecordID {
		return false, true, nil
	}
	type local struct{ account, message string }
	var copies []local
	if err := eachRow(ctx, tx, `SELECT account_id, message_id FROM node_mirror_message_links WHERE node_message_id = ?
        ORDER BY account_id, message_id`, []any{record.MessageID}, func(rows *sql.Rows) error {
		var l local
		if err := rows.Scan(&l.account, &l.message); err != nil {
			return err
		}
		copies = append(copies, l)
		return nil
	}); err != nil {
		return false, false, err
	}
	if len(copies) == 0 {
		return false, true, nil
	}
	for _, l := range copies {
		did, err := execChanged(ctx, tx, `INSERT OR IGNORE INTO auto_done_log (message_id, label_id, account_id, done_at, reason)
            VALUES (?, ?, ?, ?, ?)`, l.message, record.LabelID, l.account, record.At, record.Reason)
		if err != nil {
			return false, false, err
		}
		changed = changed || did
	}
	return changed, false, nil
}

// AutoDoneEnabledKey is the core_store_meta key of the host's Auto Done switch (SetAutoDoneHost's enabled): the Mac
// service runs Auto Done with the app closed, so the last answer is kept with the store.
const autoDoneEnabledKey = "auto_done.enabled"

// AutoDoneHostEnabled is the stored switch (false until the host sets it).
func (d *DB) AutoDoneHostEnabled(ctx context.Context) (bool, error) {
	var value string
	switch err := d.queryRow(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, autoDoneEnabledKey).Scan(&value); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	}
	return value == "1", nil
}

// SetAutoDoneHostEnabled stores the switch; true when it changed. The host renews its holds every minute with the
// same switch, so an unchanged one writes nothing.
func (d *DB) SetAutoDoneHostEnabled(ctx context.Context, enabled bool) (bool, error) {
	value := "0"
	if enabled {
		value = "1"
	}
	var stored string
	if err := d.queryRow(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, autoDoneEnabledKey).Scan(&stored); err == nil && stored == value {
		return false, nil
	}
	var changed bool
	err := d.Update(ctx, func(tx *sql.Tx) error {
		did, err := execChanged(ctx, tx, `INSERT INTO core_store_meta (key, value) VALUES (?, ?)
            ON CONFLICT(key) DO UPDATE SET value = excluded.value WHERE value <> excluded.value`, autoDoneEnabledKey, value)
		changed = did
		return err
	})
	return changed, err
}
