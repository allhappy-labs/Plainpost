package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// The send paths' store-internal reads (P6-r2, decision 6): the archive batch's mirror check and the approved-send
// reconciler's lookups. Like node_journal_reads.go, they read the writer connection and are not exposed to hosts.

// NodeMirrorShowsArchived is nodeMirrorShowsArchived(accountID:nodeMessageID:archiveMailbox:): the mirror (what the
// Node last reported) shows the Node message archived: in archiveMailbox or a folder whose special use is
// Archive or All Mail, and in no Inbox.
func (d *DB) NodeMirrorShowsArchived(ctx context.Context, accountID, nodeMessageID string, archiveMailbox *string) (bool, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT link.mailbox_path, mailbox.special_use FROM node_mirror_membership_links link
		LEFT JOIN mailboxes mailbox ON mailbox.account_id = link.account_id AND mailbox.path = link.mailbox_path
		WHERE link.account_id = ? AND link.node_message_id = ?`, accountID, nodeMessageID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	archived, inbox := false, false
	for rows.Next() {
		var path string
		var specialUse sql.NullString
		if err := rows.Scan(&path, &specialUse); err != nil {
			return false, err
		}
		role := ""
		if specialUse.Valid {
			role = specialUse.String
		} else if mirrored := mirroredSpecialUse(path); mirrored != nil {
			role = *mirrored
		}
		role = strings.ToLower(role)
		if (archiveMailbox != nil && path == *archiveMailbox) || role == `\archive` || role == `\all` {
			archived = true
		}
		if strings.ToUpper(path) == "INBOX" {
			inbox = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return archived && !inbox, nil
}

// SendRequestIDsWithStatus is sendRequestIDs(status:): the send requests in status, by ID.
func (d *DB) SendRequestIDsWithStatus(ctx context.Context, status string) ([]string, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id FROM send_requests WHERE json_extract(payload_json, '$.status') = ? ORDER BY id`, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SendRequestIDForDelivery is sendRequestID(deliveryOperationID:): the request whose approval claimed operationID
// ("" when none).
func (d *DB) SendRequestIDForDelivery(ctx context.Context, operationID string) (string, error) {
	var id string
	err := d.db.QueryRowContext(ctx, `SELECT id FROM send_requests WHERE json_extract(payload_json, '$.deliveryOperationID') = ? ORDER BY id LIMIT 1`, operationID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// SendIntentsSettledAfter is sendIntents(states: [.confirmed, .failed], updatedAfter:): send rows that became
// confirmed or failed after the watermark (seconds since the reference date), oldest change first.
func (d *DB) SendIntentsSettledAfter(ctx context.Context, after float64) ([]MailIntentRecord, error) {
	return d.queryMailIntents(ctx, `WHERE kind = 'send' AND state IN ('confirmed', 'failed') AND updated_at > ?
		ORDER BY updated_at, operation_id`, after)
}
