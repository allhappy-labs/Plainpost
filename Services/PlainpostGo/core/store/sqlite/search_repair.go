package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// The search repair pass (plan decision 9, P5-S1). ImportPending copies Swift's search documents into the core's
// file and deletes the search_repair marker in its copy transaction; the pass then recomputes every imported
// message's document with the core's projection writer, in bounded batches, keeping the sync metadata each was stored
// with (search_projection.go's keepSyncMetadata). The upsert writes only rows that differ, so it fixes what Swift's
// release builds left behind (labels from the legacy label backfill, HTML-only bodies the HTML backfill hadn't
// reached) and nothing else; the index stays ready, and only rewritten rows bump the revision. Fresh and carried-over
// files have the marker from the DDL and never run it.
//
// Progress is saved with each batch (core_store_meta 'search_repair_after', the last message ID checked), so a pass
// cut short by a close or a crash resumes where it stopped.

const (
	searchRepairMarker = "search_repair"
	searchRepairCursor = "search_repair_after"
	// SearchRepairBatch is how many messages one batch checks: a batch is one write transaction, so a ResetStore or
	// a sync commit waits for at most one.
	SearchRepairBatch = 200
)

// SearchRepairProgress is what a batch (or a whole pass) did.
type SearchRepairProgress struct {
	// Checked counts the messages recomputed; Rewritten the documents written (inserted, changed or removed).
	Checked, Rewritten int
	// Skipped counts the messages whose stored data the projection can't decode (errUnreadableSearchSource); they
	// keep the document they have. SkippedErrors are the first maxSkippedErrors of their errors, for the log.
	Skipped       int
	SkippedErrors []string
	// Done: the marker is set, now or already.
	Done bool
}

// maxSkippedErrors bounds SearchRepairProgress.SkippedErrors.
const maxSkippedErrors = 10

// SearchRepairPending reports whether the file lacks its search_repair marker: an ImportPending copy not yet repaired.
func (d *DB) SearchRepairPending(ctx context.Context) (bool, error) {
	var value string
	err := d.db.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, searchRepairMarker).Scan(&value)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("core store: search repair marker: %w", err)
	}
	return value != "done", nil
}

// RepairSearchBatch recomputes the documents of up to limit messages after the saved progress, in one write
// transaction, and sets the marker once none is left. It does nothing when the marker is set.
func (d *DB) RepairSearchBatch(ctx context.Context, limit int) (SearchRepairProgress, error) {
	var progress SearchRepairProgress
	if limit < 1 {
		limit = 1
	}
	err := d.Update(ctx, func(raw *sql.Tx) error {
		tx := newStmtTx(ctx, raw)
		var marker string
		err := tx.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, searchRepairMarker).Scan(&marker)
		switch {
		case err == nil && marker == "done":
			progress.Done = true
			return nil
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("core store: search repair marker: %w", err)
		}
		var after string
		err = tx.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, searchRepairCursor).Scan(&after)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("core store: search repair progress: %w", err)
		}
		ids, err := scanStringsQuery(ctx, tx, `SELECT id FROM messages WHERE id > ? ORDER BY id LIMIT ?`, after, limit)
		if err != nil {
			return fmt.Errorf("core store: search repair: %w", err)
		}
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			written, err := repairSearchDocument(ctx, tx, id)
			if errors.Is(err, errUnreadableSearchSource) {
				// One bad row (undecodable labels_json, say) keeps the document it has and doesn't stop the pass:
				// failing the batch would roll back its progress, and every later pass would stop on it again.
				progress.Skipped++
				if len(progress.SkippedErrors) < maxSkippedErrors {
					progress.SkippedErrors = append(progress.SkippedErrors, err.Error())
				}
				continue
			}
			if err != nil {
				return err
			}
			progress.Checked++
			if written {
				progress.Rewritten++
			}
		}
		if len(ids) < limit {
			if _, err := tx.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES (?, 'done')
                ON CONFLICT(key) DO UPDATE SET value = excluded.value`, searchRepairMarker); err != nil {
				return fmt.Errorf("core store: search repair marker: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM core_store_meta WHERE key = ?`, searchRepairCursor); err != nil {
				return fmt.Errorf("core store: search repair progress: %w", err)
			}
			progress.Done = true
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES (?, ?)
            ON CONFLICT(key) DO UPDATE SET value = excluded.value`, searchRepairCursor, ids[len(ids)-1])
		if err != nil {
			return fmt.Errorf("core store: search repair progress: %w", err)
		}
		return nil
	})
	if err != nil {
		return SearchRepairProgress{}, err
	}
	return progress, nil
}

// RepairSearch runs the whole pass in batches of SearchRepairBatch, until the marker is set or ctx ends.
func (d *DB) RepairSearch(ctx context.Context) (SearchRepairProgress, error) {
	var total SearchRepairProgress
	for {
		batch, err := d.RepairSearchBatch(ctx, SearchRepairBatch)
		if err != nil {
			return total, err
		}
		total.Checked += batch.Checked
		total.Rewritten += batch.Rewritten
		total.Skipped += batch.Skipped
		for _, e := range batch.SkippedErrors {
			if len(total.SkippedErrors) < maxSkippedErrors {
				total.SkippedErrors = append(total.SkippedErrors, e)
			}
		}
		if batch.Done {
			total.Done = true
			return total, nil
		}
	}
}

// repairSearchDocument recomputes one message's document (refreshSearchIfIndexable with the stored sync metadata
// kept) and reports whether it wrote one.
func repairSearchDocument(ctx context.Context, tx sqlTx, messageID string) (bool, error) {
	indexable, err := searchIndexable(ctx, tx, messageID)
	if err != nil {
		return false, err
	}
	if !indexable {
		result, err := tx.ExecContext(ctx, `DELETE FROM mail_search_documents WHERE message_id = ?`, messageID)
		if err != nil {
			return false, fmt.Errorf("core store: search repair: %w", err)
		}
		n, err := result.RowsAffected()
		return n > 0, err
	}
	return writeSearchDocument(ctx, tx, messageID, nil, true)
}

// The Sync Node search catch-up (P5-f). Before 9b45c2f1a the Node mirror's ops wrote no search documents (the
// projection hook was never installed in the core), so Sync Node mail mirrored by an older build is in `messages`
// but not in the index, and neither the device's search nor Ask Mail finds it. The repair pass already recomputes a
// missing document (from the messages row; the sync's To/Cc/Bcc lists are the row's, its attachment names and
// identifiers are lost), so the catch-up only makes the pass run once more on such a file: a writer's open asks
// ScheduleSearchBackfill, which clears the repair marker when a mirrored message has no document, and records that it asked
// (core_store_meta 'search_backfill_node', 'done'), so it runs once per file. A fresh or reset file has nothing to
// catch up; ImportPending's copy has its own pass. This is a one-time catch-up: once every file in the field has
// been opened by a build with it, it can go.
const searchBackfillMarker = "search_backfill_node"

// ScheduleSearchBackfill runs the catch-up's check once per file: when a Sync Node mirrored message (one with a
// node_mirror_message_links row) has no search document it clears
// the repair marker and any saved progress, so the next repair pass recomputes every document from the first. It
// reports whether it changed either. A pending pass with progress saved starts over (its cursor could be past the
// unindexed messages); one without is left as it is.
func (d *DB) ScheduleSearchBackfill(ctx context.Context) (bool, error) {
	scheduled := false
	err := d.Update(ctx, func(raw *sql.Tx) error {
		tx := newStmtTx(ctx, raw)
		var value string
		err := tx.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, searchBackfillMarker).Scan(&value)
		switch {
		case err == nil:
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("core store: search backfill marker: %w", err)
		}
		var missing bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM node_mirror_message_links l
                WHERE NOT EXISTS (SELECT 1 FROM mail_search_documents d WHERE d.message_id = l.message_id))`).Scan(&missing); err != nil {
			return fmt.Errorf("core store: search backfill: %w", err)
		}
		if missing {
			// The marker goes, and so does any saved progress: a pending pass's cursor would skip mirrored
			// messages whose IDs sort below it, and those would never be indexed.
			result, err := tx.ExecContext(ctx, `DELETE FROM core_store_meta WHERE key IN (?, ?)`,
				searchRepairMarker, searchRepairCursor)
			if err != nil {
				return fmt.Errorf("core store: search backfill: %w", err)
			}
			n, err := result.RowsAffected()
			if err != nil {
				return fmt.Errorf("core store: search backfill: %w", err)
			}
			scheduled = n > 0
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES (?, 'done')`,
			searchBackfillMarker); err != nil {
			return fmt.Errorf("core store: search backfill marker: %w", err)
		}
		return nil
	})
	return scheduled, err
}
