package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/mail/bodytext"
)

// The HTML preview backfill. Before bodytext.MessagePreview, every writer previewed a message from its plain part
// alone, so a message sent only as HTML was stored with an empty preview: its list row and its notification showed no
// text. The writers now preview such a message from its HTML; this pass gives the rows an older build stored theirs,
// once per file, from the maintenance pass (Maintain), in bounded batches. Progress is saved with each batch
// (core_store_meta 'preview_html_backfill_after'), and 'preview_html_backfill' = 'done' ends it. A fresh file's rows
// all come from the new writers; it runs the pass once and finds nothing.
const (
	previewBackfillMarker = "preview_html_backfill"
	previewBackfillCursor = "preview_html_backfill_after"
	// PreviewBackfillBatch is how many messages one batch reads: one write transaction, so a sync commit waits for at
	// most one.
	PreviewBackfillBatch = 200
)

// FillHTMLPreviews runs the backfill to its end (or until ctx ends) and reports how many previews it wrote.
func (d *DB) FillHTMLPreviews(ctx context.Context) (int, error) {
	total := 0
	for {
		filled, done, err := d.fillHTMLPreviewBatch(ctx, PreviewBackfillBatch)
		total += filled
		if err != nil || done {
			return total, err
		}
	}
}

// fillHTMLPreviewBatch previews up to limit messages after the saved progress: those with no preview, no plain text
// and an HTML body. It sets the marker once none is left, and does nothing when it is set.
func (d *DB) fillHTMLPreviewBatch(ctx context.Context, limit int) (filled int, done bool, err error) {
	err = d.Update(ctx, func(raw *sql.Tx) error {
		tx := newStmtTx(ctx, raw)
		var marker string
		err := tx.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, previewBackfillMarker).Scan(&marker)
		switch {
		case err == nil && marker == "done":
			done = true
			return nil
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("core store: preview backfill marker: %w", err)
		}
		var after string
		err = tx.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, previewBackfillCursor).Scan(&after)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("core store: preview backfill progress: %w", err)
		}
		// Keyset over every message, so the cursor moves past rows whose HTML previews as nothing too.
		ids, err := scanStringsQuery(ctx, tx, `SELECT id FROM messages WHERE id > ? ORDER BY id LIMIT ?`, after, limit)
		if err != nil {
			return fmt.Errorf("core store: preview backfill: %w", err)
		}
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			var html sql.NullString
			err := tx.QueryRowContext(ctx, `SELECT b.body_html FROM messages m JOIN message_bodies b ON b.message_id = m.id
				WHERE m.id = ? AND m.preview = '' AND b.body_text = '' AND COALESCE(b.body_html, '') <> ''`, id).Scan(&html)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("core store: preview backfill: %w", err)
			}
			preview := bodytext.MessagePreview("", html.String, bodytext.DefaultPreviewLimit)
			if preview == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET preview = ? WHERE id = ?`, preview, id); err != nil {
				return fmt.Errorf("core store: preview backfill: %w", err)
			}
			// The search document carries the preview too.
			if _, err := repairSearchDocument(ctx, tx, id); err != nil && !errors.Is(err, errUnreadableSearchSource) {
				return err
			}
			filled++
		}
		if len(ids) < limit {
			if _, err := tx.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES (?, 'done')
				ON CONFLICT(key) DO UPDATE SET value = excluded.value`, previewBackfillMarker); err != nil {
				return fmt.Errorf("core store: preview backfill marker: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM core_store_meta WHERE key = ?`, previewBackfillCursor); err != nil {
				return fmt.Errorf("core store: preview backfill progress: %w", err)
			}
			done = true
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, previewBackfillCursor, ids[len(ids)-1])
		if err != nil {
			return fmt.Errorf("core store: preview backfill progress: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return filled, done, nil
}
