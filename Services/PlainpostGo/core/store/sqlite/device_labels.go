package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// P4-f1b: the label and rule writes into moved tables that Swift's SQLiteMailStore made itself (label CRUD, pulled
// label records and their merges, a rule's labels, an existing-mail run's items and held rule actions), with
// Swift's SQL. The definition tables (mail_rules, mail_rule_label_actions, splits, the record outboxes, audit)
// stay the app DB's: the host writes them around these ops.

// ChangeLabelDeleted: labels deleted or merged away (label ids). Swift drops what named them in the app DB
// (mail_rule_label_actions: the store_split_label_deleted trigger's cascade for its own deletes).
const ChangeLabelDeleted = "labelDeleted"

// LabelRow is a mail_labels row as Swift's MailLabelDefinition stores it.
type LabelRow struct {
	ID, Title, NormalizedTitle, Description string
	SmartInboxEnabled, AutoDone             bool
	ScopeAccountID                          string // "" is every account
	CreatedAt, UpdatedAt                    float64
}

// LabelOp is one MailLabelWrite op; exactly one field is set.
type LabelOp struct {
	Upsert      *LabelRow
	DeleteID    string
	Merge       *[2]string // from, into
	DropRule    *RuleLabelDrop
	ReplaceRule *RuleLabelReplace
}

// RuleLabelDrop drops a rule's assignments: of LabelIDs, or all of them when AllLabels.
type RuleLabelDrop struct {
	RuleID    string
	LabelIDs  []string
	AllLabels bool
}

// RuleLabelReplace is replaceRuleLabels on one message.
type RuleLabelReplace struct {
	RuleID, MessageID string
	LabelIDs          []string
}

// LabelWriteResult is what a MailLabelWrite changed: the accounts of the messages whose labels changed (for
// MailboxChanged) and the last change logged.
type LabelWriteResult struct {
	AccountIDs []string
	Seq        int64
}

// ApplyLabelOps runs the ops in one transaction, in order, then rebuilds labels_json of every message they
// touched and logs mailboxChanged for those and labelDeleted for the labels that went.
func (d *DB) ApplyLabelOps(ctx context.Context, ops []LabelOp) (LabelWriteResult, error) {
	return d.ApplyLabelOpsFenced(ctx, ops, nil)
}

// ApplyLabelOpsFenced is ApplyLabelOps under a source fence (P6-e): the ops run only while fence's account is at its
// generation, checked in their transaction (ErrSourceChanged otherwise, nothing written). A nil fence is none.
func (d *DB) ApplyLabelOpsFenced(ctx context.Context, ops []LabelOp, fence *SourceFence) (LabelWriteResult, error) {
	var out LabelWriteResult
	err := d.Update(ctx, func(tx *sql.Tx) error {
		if err := fence.check(ctx, tx); err != nil {
			return err
		}
		touched := map[string]bool{}
		var deleted []string
		for _, op := range ops {
			ids, gone, err := applyLabelOp(ctx, tx, op)
			if err != nil {
				return err
			}
			for _, id := range ids {
				touched[id] = true
			}
			deleted = append(deleted, gone...)
		}
		messages := sortedKeys(touched)
		accounts := map[string]bool{}
		for _, id := range messages {
			if err := rebuildLabelProjection(ctx, tx, id); err != nil {
				return err
			}
			var account sql.NullString
			if err := tx.QueryRowContext(ctx, `SELECT account_id FROM messages WHERE id = ?`, id).Scan(&account); err == nil && account.String != "" {
				accounts[account.String] = true
			}
		}
		if len(messages) > 0 {
			seq, err := AppendChange(ctx, tx, store.ChangeMailboxChanged, messages)
			if err != nil {
				return err
			}
			out.Seq = seq
		}
		if len(deleted) > 0 {
			seq, err := AppendChange(ctx, tx, ChangeLabelDeleted, deleted)
			if err != nil {
				return err
			}
			out.Seq = seq
		}
		out.AccountIDs = sortedKeys(accounts)
		return nil
	})
	return out, err
}

// applyLabelOp runs one op and answers the messages whose assignments changed (their labels_json is rebuilt
// after the batch) and the labels it deleted.
func applyLabelOp(ctx context.Context, tx sqlTx, op LabelOp) (messages, deleted []string, err error) {
	switch {
	case op.Upsert != nil:
		return upsertLabel(ctx, tx, *op.Upsert)
	case op.DeleteID != "":
		messages, err := labelMessages(ctx, tx, op.DeleteID)
		if err != nil {
			return nil, nil, err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM mail_labels WHERE id = ?`, op.DeleteID)
		if err != nil {
			return nil, nil, err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return nil, nil, nil
		}
		// The keys cascade; said again so a connection without foreign keys behaves the same.
		if err := deleteLabelRows(ctx, tx, op.DeleteID); err != nil {
			return nil, nil, err
		}
		return messages, []string{op.DeleteID}, nil
	case op.Merge != nil:
		from, into := op.Merge[0], op.Merge[1]
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mail_labels WHERE id = ?)`, into).Scan(&exists); err != nil {
			return nil, nil, err
		}
		if !exists {
			return nil, nil, Refused("Label was not found.")
		}
		messages, err := labelMessages(ctx, tx, from)
		if err != nil {
			return nil, nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO message_label_assignments (message_id, label_id, source_kind, source_id, created_at)
            SELECT message_id, ?, source_kind, source_id, created_at FROM message_label_assignments WHERE label_id = ?`, into, from); err != nil {
			return nil, nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO message_label_exclusions (message_id, label_id, created_at)
            SELECT message_id, ?, created_at FROM message_label_exclusions WHERE label_id = ?`, into, from); err != nil {
			return nil, nil, err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM mail_labels WHERE id = ?`, from)
		if err != nil {
			return nil, nil, err
		}
		if err := deleteLabelRows(ctx, tx, from); err != nil {
			return nil, nil, err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return messages, nil, nil
		}
		return messages, []string{from}, nil
	case op.DropRule != nil:
		return dropRuleLabels(ctx, tx, *op.DropRule)
	case op.ReplaceRule != nil:
		r := *op.ReplaceRule
		var account sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT account_id FROM messages WHERE id = ?`, r.MessageID).Scan(&account); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil, Refused("Message was not found.")
			}
			return nil, nil, err
		}
		if err := replaceRuleLabelsTx(ctx, tx, strings.TrimSpace(r.RuleID), r.LabelIDs, r.MessageID, account.String); err != nil {
			return nil, nil, err
		}
		return []string{r.MessageID}, nil, nil
	}
	return nil, nil, Refused("The label op names nothing to do.")
}

// upsertLabel is SQLiteMailStore.upsertMailLabel. A new label, or one whose title changed, has its messages'
// labels_json rebuilt (saveMailLabel's rebuildEffectiveLabelProjection(labelID:)); the other columns don't reach
// labels_json.
func upsertLabel(ctx context.Context, tx sqlTx, label LabelRow) ([]string, []string, error) {
	var previous sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT title FROM mail_labels WHERE id = ?`, label.ID).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, err
	}
	var scope any
	if label.ScopeAccountID != "" {
		scope = label.ScopeAccountID
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mail_labels (
            id, title, normalized_title, description, smart_inbox_enabled, auto_done,
            scope_account_id, created_at, updated_at, synced
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
        ON CONFLICT(id) DO UPDATE SET
            title = excluded.title,
            normalized_title = excluded.normalized_title,
            description = excluded.description,
            smart_inbox_enabled = excluded.smart_inbox_enabled,
            auto_done = excluded.auto_done,
            updated_at = excluded.updated_at,
            synced = 1`,
		label.ID, label.Title, label.NormalizedTitle, label.Description, label.SmartInboxEnabled, label.AutoDone,
		scope, label.CreatedAt, label.UpdatedAt); err != nil {
		return nil, nil, err
	}
	if previous.Valid && previous.String == label.Title {
		return nil, nil, nil
	}
	messages, err := labelMessages(ctx, tx, label.ID)
	return messages, nil, err
}

func labelMessages(ctx context.Context, tx sqlTx, labelID string) ([]string, error) {
	return scanStringsQuery(ctx, tx, `SELECT DISTINCT message_id FROM message_label_assignments WHERE label_id = ? ORDER BY message_id`, labelID)
}

func deleteLabelRows(ctx context.Context, tx sqlTx, labelID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM message_label_assignments WHERE label_id = ?`, labelID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM message_label_exclusions WHERE label_id = ?`, labelID)
	return err
}

// dropRuleLabels is writeMailRule's removal of the labels a rule no longer has, and removeMailRule's of all of
// them.
func dropRuleLabels(ctx context.Context, tx sqlTx, drop RuleLabelDrop) ([]string, []string, error) {
	query := `FROM message_label_assignments WHERE source_kind = 'rule' AND source_id = ?`
	args := []any{drop.RuleID}
	if !drop.AllLabels {
		if len(drop.LabelIDs) == 0 {
			return nil, nil, nil
		}
		query += ` AND label_id IN (` + strings.TrimSuffix(strings.Repeat("?, ", len(drop.LabelIDs)), ", ") + `)`
		for _, id := range drop.LabelIDs {
			args = append(args, id)
		}
	}
	messages, err := scanStringsQuery(ctx, tx, `SELECT DISTINCT message_id `+query+` ORDER BY message_id`, args...)
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE `+query, args...); err != nil {
		return nil, nil, err
	}
	return messages, nil, nil
}

// replaceRuleLabelsTx is Swift's replaceRuleLabels: the rule's assignments on the message become its labels that
// exist and are in accountID's scope. labels_json is the caller's to rebuild.
func replaceRuleLabelsTx(ctx context.Context, tx sqlTx, ruleID string, labelIDs []string, messageID, accountID string) error {
	if ruleID == "" {
		return nil
	}
	accepted := map[string]bool{}
	for _, labelID := range uniqueSorted(labelIDs) {
		var scope sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT scope_account_id FROM mail_labels WHERE id = ?`, labelID).Scan(&scope)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if scope.Valid && scope.String != accountID {
			continue
		}
		accepted[labelID] = true
	}
	existing, err := scanStringsQuery(ctx, tx, `SELECT label_id FROM message_label_assignments
        WHERE message_id = ? AND source_kind = 'rule' AND source_id = ?`, messageID, ruleID)
	if err != nil {
		return err
	}
	for _, labelID := range existing {
		if accepted[labelID] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM message_label_assignments WHERE message_id = ? AND label_id = ?
            AND source_kind = 'rule' AND source_id = ?`, messageID, labelID, ruleID); err != nil {
			return err
		}
	}
	now := nowSeconds()
	for _, labelID := range sortedKeys(accepted) {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO message_label_assignments (message_id, label_id, source_kind, source_id, created_at)
            VALUES (?, ?, 'rule', ?, ?)`, messageID, labelID, ruleID, now); err != nil {
			return err
		}
	}
	return nil
}

// Held rule actions (enqueueMailRuleActions) and existing-mail run items.

// RuleActionsRequest is RecordRuleActions.
type RuleActionsRequest struct {
	MessageID, AccountID string
	Actions              []string
	SourceRuleIDs        []string
	JunkAvailable        bool
	AvailableAt          float64 // 0: now
	// Fence is the source the actions were decided under (P6-e): checked in the write's transaction.
	Fence *SourceFence
}

// RecordedRuleAction is one action recorded the first time, with the core jobs it queued.
type RecordedRuleAction struct {
	Action string
	JobIDs []string
}

// SeenMutationKey is the seen job's idempotency key for a seen intent (enqueueSeen's, Swift's
// mailboxFlagIdempotencyKey shape): a changed intent is a new key.
func SeenMutationKey(messageID string, desired bool, updatedAt float64) string {
	return "mailbox-flag:" + messageID + ":" + strconv.FormatBool(desired) + ":" + strconv.FormatFloat(updatedAt, 'f', -1, 64)
}

// RuleMoveMutationKey is a held rule row's move job key (enqueuePending's).
func RuleMoveMutationKey(messageID, action string) string {
	return "mailbox-archive:" + messageID + ":" + action
}

// SeenMutationPayload and RuleMovePayload are those jobs' payloads (the journal reads them).
func SeenMutationPayload(messageID string, desired bool) string {
	return `{"messageID":` + strconv.Quote(messageID) + `,"desiredSeen":` + strconv.FormatBool(desired) + `}`
}

func RuleMovePayload(messageID, action string) string {
	return `{"messageID":` + strconv.Quote(messageID) + `,"action":` + strconv.Quote(action) + `}`
}

// RecordRuleActions is enqueueMailRuleActions, in one transaction: Junk wins over Skip Inbox; each action's held
// row is written the first time only, and only then does it act: Mark as Read sets is_seen and the seen intent and
// queues the seen job, Skip Inbox and Move to Junk queue the rule move (or, without a Junk folder, the Junk row
// goes: junkMissing). The jobs use the keys the journal's own pass uses, so it never queues them twice.
func (d *DB) RecordRuleActions(ctx context.Context, r RuleActionsRequest) (records []RecordedRuleAction, junkMissing bool, seq int64, err error) {
	err = d.Update(ctx, func(tx *sql.Tx) error {
		var touched bool
		records, junkMissing, touched, err = recordRuleActionsTx(ctx, tx, r)
		if err != nil || !touched {
			return err
		}
		seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, []string{r.MessageID})
		return err
	})
	return records, junkMissing, seq, err
}

// recordRuleActionsTx is RecordRuleActions inside tx, without the change log entry: touched says the message
// changed (an action recorded, or its Junk row dropped). ApplyRuleToExisting's items run it too (rule_runs.go).
func recordRuleActionsTx(ctx context.Context, tx sqlTx, r RuleActionsRequest) (records []RecordedRuleAction, junkMissing, touched bool, err error) {
	actions := uniqueSorted(r.Actions)
	if slices.Contains(actions, ruleActionMoveToJunk) {
		actions = slices.DeleteFunc(actions, func(a string) bool { return a == ruleActionSkipInbox })
	}
	sources := swiftJSONStrings(uniqueSorted(r.SourceRuleIDs))
	err = func() error {
		records, junkMissing = nil, false
		if err := r.Fence.check(ctx, tx); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE id = ?)`, r.MessageID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return Refused("Message not found.")
		}
		now := nowSeconds()
		available := r.AvailableAt
		if available == 0 {
			available = now
		}
		for _, action := range actions {
			result, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO mail_rule_message_actions (
                    message_id, account_id, action, source_rule_ids_json, created_at
                ) VALUES (?, ?, ?, ?, ?)`, r.MessageID, r.AccountID, action, sources, now)
			if err != nil {
				return err
			}
			if n, _ := result.RowsAffected(); n != 1 {
				continue
			}
			var job Mutation
			switch action {
			case ruleActionMarkAsRead:
				result, err := tx.ExecContext(ctx, `UPDATE messages SET is_seen = 1 WHERE id = ? AND is_deleted = 0`, r.MessageID)
				if err != nil {
					return err
				}
				if n, _ := result.RowsAffected(); n != 1 {
					return Refused("Message not found.")
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO message_seen_intents (message_id, desired_seen, updated_at) VALUES (?, 1, ?)
                    ON CONFLICT(message_id) DO UPDATE SET desired_seen = 1, updated_at = excluded.updated_at`, r.MessageID, now); err != nil {
					return err
				}
				job = Mutation{Kind: MutationSeen, IdempotencyKey: SeenMutationKey(r.MessageID, true, now), PayloadJSON: SeenMutationPayload(r.MessageID, true)}
			case ruleActionSkipInbox, ruleActionMoveToJunk:
				if action == ruleActionMoveToJunk && !r.JunkAvailable {
					if _, err := tx.ExecContext(ctx, `DELETE FROM mail_rule_message_actions WHERE message_id = ? AND action = ? AND released_at IS NULL`,
						r.MessageID, ruleActionMoveToJunk); err != nil {
						return err
					}
					junkMissing = true
					continue
				}
				var inInbox bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = ? AND mm.account_id = ?
                    AND (mm.mailbox_path = 'INBOX' COLLATE NOCASE OR EXISTS(SELECT 1 FROM mailboxes mb
                        WHERE mb.account_id = mm.account_id AND mb.path = mm.mailbox_path AND mb.special_use = '\Inbox' COLLATE NOCASE)))`,
					r.MessageID, r.AccountID).Scan(&inInbox); err != nil {
					return err
				}
				if !inInbox {
					return Refused("Message mailbox membership was not found.")
				}
				job = Mutation{Kind: MutationRuleMove, IdempotencyKey: RuleMoveMutationKey(r.MessageID, action), PayloadJSON: RuleMovePayload(r.MessageID, action)}
			default:
				records = append(records, RecordedRuleAction{Action: action, JobIDs: []string{}})
				continue
			}
			job.AccountID, job.MessageID, job.AvailableAt = r.AccountID, r.MessageID, available
			// A terminal job under the key (a cancelled Undo, an earlier move) is retired: this is a new hold.
			queued, _, err := enqueueMutation(ctx, tx, job, true)
			if err != nil {
				return err
			}
			records = append(records, RecordedRuleAction{Action: action, JobIDs: []string{queued.ID}})
		}
		touched = len(records) > 0 || junkMissing
		return nil
	}()
	return records, junkMissing, touched, err
}

// RuleRunItem is one mail_rule_run_items row to insert.
type RuleRunItem struct {
	Ordinal              int64
	MessageID, AccountID string
	Actions              []string
	State                string
}

// RuleRunOp is one MailRuleRunWrite op; exactly one field is set.
type RuleRunOp struct {
	Insert     *RuleRunInsert
	Finish     *RuleRunFinish
	CancelNode string // run id
	Cancel     *RuleRunCancel
}

type RuleRunInsert struct {
	RunID string
	Items []RuleRunItem
}

type RuleRunFinish struct {
	RunID, MessageID, State string
	JobIDs                  []string
	ErrorMessage            *string
}

type RuleRunCancel struct {
	RunID, MessageID string
	Actions, JobIDs  []string
	Now              float64
}

// ApplyRuleRunOps runs the ops in one transaction and answers each one's changed; restored messages (a
// cancelled item's holds that went) are logged as mailboxChanged.
func (d *DB) ApplyRuleRunOps(ctx context.Context, ops []RuleRunOp) (changed []bool, accountIDs []string, seq int64, err error) {
	err = d.Update(ctx, func(tx *sql.Tx) error {
		changed = make([]bool, len(ops))
		var restored []string
		accounts := map[string]bool{}
		for i, op := range ops {
			switch {
			case op.Insert != nil:
				for _, item := range op.Insert.Items {
					if _, err := tx.ExecContext(ctx, `INSERT INTO mail_rule_run_items (
                            run_id, ordinal, message_id, account_id, actions_json, state, owner_account_id, ownership_kind
                        ) VALUES (?, ?, ?, ?, ?, ?, ?, 'account')`, op.Insert.RunID, item.Ordinal, item.MessageID, item.AccountID,
						swiftJSONStrings(uniqueSorted(item.Actions)), item.State, item.AccountID); err != nil {
						return err
					}
				}
				changed[i] = true
			case op.Finish != nil:
				f := op.Finish
				var message any
				if f.ErrorMessage != nil {
					message = *f.ErrorMessage
				}
				jobs := f.JobIDs
				if jobs == nil {
					jobs = []string{}
				}
				result, err := tx.ExecContext(ctx, `UPDATE mail_rule_run_items SET job_ids_json = ?, state = ?, error_message = ?
                    WHERE run_id = ? AND message_id = ? AND state = 'pending'`, swiftJSONStrings(jobs), f.State, message, f.RunID, f.MessageID)
				if err != nil {
					return err
				}
				n, _ := result.RowsAffected()
				changed[i] = n == 1
			case op.CancelNode != "":
				result, err := tx.ExecContext(ctx, `UPDATE mail_rule_run_items SET state = 'cancelled' WHERE run_id = ? AND state = 'node'`, op.CancelNode)
				if err != nil {
					return err
				}
				n, _ := result.RowsAffected()
				changed[i] = n > 0
			case op.Cancel != nil:
				c := op.Cancel
				all := true
				for _, id := range c.JobIDs {
					result, err := tx.ExecContext(ctx, `UPDATE core_mutations SET state = 'cancelled', updated_at = ?
                        WHERE id = ? AND state = 'queued' AND available_at > ?`, c.Now, id, c.Now)
					if err != nil {
						return err
					}
					if n, _ := result.RowsAffected(); n != 1 {
						all = false
					}
				}
				if !all {
					continue
				}
				for _, action := range c.Actions {
					if action != ruleActionSkipInbox && action != ruleActionMoveToJunk {
						continue
					}
					if _, err := tx.ExecContext(ctx, `DELETE FROM mail_rule_message_actions WHERE message_id = ? AND action = ?`, c.MessageID, action); err != nil {
						return err
					}
				}
				if _, err := tx.ExecContext(ctx, `UPDATE mail_rule_run_items SET state = 'cancelled' WHERE run_id = ? AND message_id = ?`, c.RunID, c.MessageID); err != nil {
					return err
				}
				changed[i] = true
				restored = append(restored, c.MessageID)
				var account sql.NullString
				if err := tx.QueryRowContext(ctx, `SELECT account_id FROM messages WHERE id = ?`, c.MessageID).Scan(&account); err == nil && account.String != "" {
					accounts[account.String] = true
				}
			default:
				return Refused("The run op names nothing to do.")
			}
		}
		accountIDs = sortedKeys(accounts)
		if len(restored) == 0 {
			return nil
		}
		var err error
		seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, uniqueSorted(restored))
		return err
	})
	return changed, accountIDs, seq, err
}
