package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// AI results the list shows (decision 17, P4-d2). Swift's Smart Inbox and Auto Labels stay in Swift (app DB:
// work items, caches, audit); only their writes into moved tables come here, with applySmartInboxWork's and
// recordAutoDone's SQL.

// Classification is one message's Smart Inbox result. Enriched false writes only the category (a work item
// without writes_enriched_projection, or the user's own recategorize).
type Classification struct {
	MessageID      string
	Category       string
	Enriched       bool
	Priority       string // "" is 'normal'
	RequiresAction bool
	Confidence     *float64
}

// SetClassification writes messages.smart_* for a live message; a deleted or missing message is left alone and
// reported as not applied (Swift sets the work item skipped).
func (d *DB) SetClassification(ctx context.Context, c Classification) (applied bool, seq int64, err error) {
	err = d.Update(ctx, func(tx *sql.Tx) error {
		if applied, err = applyClassification(ctx, tx, c); err != nil || !applied {
			return err
		}
		seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, []string{c.MessageID})
		return err
	})
	return applied, seq, err
}

// SetClassifications is SetClassification for many messages: one transaction, one change row naming the applied
// ones (in item order). A deleted or missing message is left alone.
func (d *DB) SetClassifications(ctx context.Context, items []Classification) (applied []string, seq int64, err error) {
	err = d.Update(ctx, func(tx *sql.Tx) error {
		applied = nil
		for _, c := range items {
			ok, err := applyClassification(ctx, tx, c)
			if err != nil {
				return err
			}
			if ok {
				applied = append(applied, c.MessageID)
			}
		}
		if len(applied) == 0 {
			return nil
		}
		seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, applied)
		return err
	})
	return applied, seq, err
}

// applyClassification writes c to its live message; false for a deleted or missing one.
func applyClassification(ctx context.Context, tx *sql.Tx, c Classification) (bool, error) {
	var deleted bool
	if err := tx.QueryRowContext(ctx, `SELECT is_deleted FROM messages WHERE id = ?`, c.MessageID).Scan(&deleted); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if deleted {
		return false, nil
	}
	if c.Enriched {
		priority := c.Priority
		if priority == "" {
			priority = "normal"
		}
		var confidence any
		if c.Confidence != nil {
			confidence = *c.Confidence
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET smart_category = ?, smart_priority = ?, smart_requires_action = ?, smart_confidence = ? WHERE id = ?`,
			c.Category, priority, boolInt(c.RequiresAction), confidence, c.MessageID); err != nil {
			return false, err
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE messages SET smart_category = ? WHERE id = ?`, c.Category, c.MessageID); err != nil {
		return false, err
	}
	return true, refreshSearchIfIndexable(ctx, tx, c.MessageID)
}

// SetAILabels replaces a message's Smart Inbox label assignments (source smartInbox, source_id ”). A label is
// kept only when it exists, is enabled for Smart Inbox with a description, is in the message's account's scope
// and isn't excluded for the message (the user removed it). It returns the label IDs kept.
func (d *DB) SetAILabels(ctx context.Context, messageID string, labelIDs []string) (kept []string, seq int64, err error) {
	err = d.Update(ctx, func(tx *sql.Tx) error {
		var accountID sql.NullString
		var deleted bool
		if err := tx.QueryRowContext(ctx, `SELECT account_id, is_deleted FROM messages WHERE id = ?`, messageID).Scan(&accountID, &deleted); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Refused("Message was not found.")
			}
			return err
		}
		if deleted {
			return Refused("Message was not found.")
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM message_label_assignments WHERE message_id = ? AND source_kind = 'smartInbox' AND source_id = ''`, messageID); err != nil {
			return err
		}
		now := nowSeconds()
		kept = []string{}
		for _, labelID := range uniqueSorted(labelIDs) {
			var ok bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mail_labels l WHERE l.id = ? AND l.smart_inbox_enabled = 1
                AND trim(l.description) <> '' AND (l.scope_account_id IS NULL OR l.scope_account_id = ?)
                AND NOT EXISTS(SELECT 1 FROM message_label_exclusions x WHERE x.message_id = ? AND x.label_id = l.id))`,
				labelID, accountID.String, messageID).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO message_label_assignments (message_id, label_id, source_kind, source_id, created_at)
                VALUES (?, ?, 'smartInbox', '', ?)`, messageID, labelID, now); err != nil {
				return err
			}
			kept = append(kept, labelID)
		}
		if err := rebuildLabelProjection(ctx, tx, messageID); err != nil {
			return err
		}
		seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, []string{messageID})
		return err
	})
	return kept, seq, err
}
