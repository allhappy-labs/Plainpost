package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Attachments left for later (issue #60). The device's sync stores a part over device.LazyAttachmentBytes without
// its bytes: the row has an empty payload, an empty digest and the size the server declares. The engine downloads
// it when it is opened (device.Engine.DownloadAttachments) and stores it here; from then on the row is like any
// other. Nothing fills these rows in the background.

// pendingAttachmentSQL is true for a row whose bytes are not on the device.
const pendingAttachmentSQL = `length(payload) = 0 AND sha256 = '' AND byte_count > 0`

// PendingAttachment is one part of a message that waits for its download.
type PendingAttachment struct {
	PartPath  string
	ByteCount int64
}

// PendingAttachments are messageID's parts that wait for their download, in order: those named in partPaths, or
// with inlineWithin above zero the images a body can show inline (an image/ part of at most that many bytes, the
// host's InlineImageResolver bound). A part that is not pending, or not there, is left out.
func (d *DB) PendingAttachments(ctx context.Context, messageID string, partPaths []string, inlineWithin int64) ([]PendingAttachment, error) {
	text := `SELECT part_path, byte_count FROM incoming_message_attachments
            WHERE message_id = ? AND ` + visibleMessage("message_id") + ` AND ` + pendingAttachmentSQL
	args := []any{messageID}
	if inlineWithin > 0 {
		text += ` AND lower(mime_type) LIKE 'image/%' AND byte_count <= ?`
		args = append(args, inlineWithin)
	} else {
		text += ` AND part_path IN (` + placeholders(len(partPaths)) + `)`
		args = append(args, toArgs(partPaths)...)
	}
	rows, err := d.query(ctx, text+` ORDER BY ordinal, part_path`, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: pending attachments: %w", err)
	}
	defer rows.Close()
	var out []PendingAttachment
	for rows.Next() {
		var p PendingAttachment
		if err := rows.Scan(&p.PartPath, &p.ByteCount); err != nil {
			return nil, fmt.Errorf("core store: pending attachments: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// StoreAttachmentPayload stores a downloaded part's bytes and digest (lowercase hex) in its pending row, with the
// size they have, and logs the message as changed so its views read it again: it answers that change's seq. Zero:
// the row is gone or no longer pending (another download stored it first), and nothing is written. The message's
// attachments stay within the aggregate bound the reads check: a part that would take them past it is refused as
// store.ErrInvalidAttachments.
func (d *DB) StoreAttachmentPayload(ctx context.Context, messageID, partPath string, payload []byte, sha256Hex string) (int64, error) {
	if len(payload) == 0 || len(payload) > maxBytesPerAttachment || len(sha256Hex) != 64 {
		return 0, store.ErrInvalidAttachments
	}
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		var others sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT (SELECT SUM(byte_count) FROM incoming_message_attachments
                    WHERE message_id = ?1 AND part_path <> ?2)
                FROM incoming_message_attachments WHERE message_id = ?1 AND part_path = ?2 AND `+pendingAttachmentSQL,
			messageID, partPath).Scan(&others)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if others.Int64+int64(len(payload)) > maxAggregateDecodedBytes {
			return store.ErrInvalidAttachments
		}
		if _, err := tx.ExecContext(ctx, `UPDATE incoming_message_attachments SET payload = ?, sha256 = ?, byte_count = ?
                WHERE message_id = ? AND part_path = ?`, payload, sha256Hex, len(payload), messageID, partPath); err != nil {
			return err
		}
		seq, err = AppendChange(ctx, tx, ChangeMailbox, []string{messageID})
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("core store: store attachment: %w", err)
	}
	return seq, nil
}
