package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Existing-mail runs in the core (issue #82; core-account-registry design CR-9, CR-10): ApplyRuleToExisting's run
// (core_mail_rule_runs) and its items (mail_rule_run_items), the device items' rule actions and labels, and the Node
// request (mail_rule_apply.v1, record ID = run ID) as a core user-record kind in core_user_record_outbox, held there
// until the run's Undo window ends (available_at). core/engine/device decides what a run does (PreviewRule's routing
// and matches) and drives it; Protocol/mail-rules-v1 apply-v1 pins the whole.
//
// Resumable: a run's header and every item are written in one transaction before any item runs; the device items
// then run in batches, each batch one transaction, so a crash leaves a run "applying" with pending items, which the
// writer's next open finishes (UnfinishedRuleRuns). Idempotent per rule revision: a run of the same rule, revision
// and nodeAccounts that isn't cancelled is answered again instead of a new one (core_mail_rule_runs_revision).

// Run states.
const (
	RuleRunApplying  = "applying"
	RuleRunApplied   = "applied"
	RuleRunCancelled = "cancelled"
)

// Item states (mail_rule_run_items.state).
const (
	ruleItemPending   = "pending"
	ruleItemEnqueued  = "enqueued"
	ruleItemCompleted = "completed"
	ruleItemFailed    = "failed"
	ruleItemNode      = "node"
	ruleItemCancelled = "cancelled"
)

// ErrRuleRunNotFound is a run this store doesn't have.
var ErrRuleRunNotFound = errors.New("core store: mail rule run not found")

// NoSourceRow is a fence's generation for an account that had no source row when the run started (it read as Direct).
const NoSourceRow int64 = -1

// RuleRunStart is a run to start: its header, its items (state pending for this device, node for the Node's) and,
// when NodeID is set, its Node request's payload.
type RuleRunStart struct {
	RunID, RuleID, RuleRevision string
	NodeAccounts                bool
	Now                         float64
	// AvailableAt is the Undo window's end (0: none): the device items' jobs and the Node request wait until then.
	AvailableAt float64
	NodeID      string
	Request     []byte
	// Fences are the device-routed accounts' Direct source generations the run was decided under.
	Fences   map[string]int64
	LabelIDs []string
	Items    []RuleRunItem
}

// RuleRun is a run's header.
type RuleRun struct {
	ID, RuleID, RuleRevision string
	NodeAccounts             bool
	State                    string
	CreatedAt                float64
	AvailableAt              float64 // 0: none
	NodeID                   string
	Fences                   map[string]int64
	LabelIDs                 []string
	Total, Enqueued          int64
}

// StartRuleRun writes the run, its items and its Node request in one transaction. existing: a run of the same rule
// revision and nodeAccounts that isn't cancelled was there, and nothing was written (its ID is answered).
func (d *DB) StartRuleRun(ctx context.Context, s RuleRunStart) (runID string, existing bool, err error) {
	err = d.Update(ctx, func(tx *sql.Tx) error {
		runID, existing = "", false
		switch err := tx.QueryRowContext(ctx, `SELECT id FROM core_mail_rule_runs WHERE rule_id = ? AND rule_revision = ?
            AND node_accounts = ? AND state <> 'cancelled'`, s.RuleID, s.RuleRevision, s.NodeAccounts).Scan(&runID); {
		case err == nil:
			existing = true
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		runID = s.RunID
		fences, err := json.Marshal(nonNilFences(s.Fences))
		if err != nil {
			return err
		}
		state := RuleRunApplied
		for _, item := range s.Items {
			if item.State == ruleItemPending {
				state = RuleRunApplying
			}
		}
		var available any
		if s.AvailableAt > 0 {
			available = s.AvailableAt
		}
		node := strings.ToLower(s.NodeID)
		if _, err := tx.ExecContext(ctx, `INSERT INTO core_mail_rule_runs (id, rule_id, rule_revision, node_accounts, state,
                created_at, available_at, node_id, fences_json, label_ids_json, total_items, enqueued_items)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`, runID, s.RuleID, s.RuleRevision, s.NodeAccounts, state, s.Now,
			available, node, string(fences), swiftJSONStrings(uniqueSorted(s.LabelIDs)), len(s.Items)); err != nil {
			return err
		}
		for _, item := range s.Items {
			if _, err := tx.ExecContext(ctx, `INSERT INTO mail_rule_run_items (
                    run_id, ordinal, message_id, account_id, actions_json, state, owner_account_id, ownership_kind
                ) VALUES (?, ?, ?, ?, ?, ?, ?, 'account')`, runID, item.Ordinal, item.MessageID, item.AccountID,
				swiftJSONStrings(uniqueSorted(item.Actions)), item.State, item.AccountID); err != nil {
				return err
			}
		}
		if node == "" {
			return nil
		}
		return queueRuleApplyChange(ctx, tx, runID, node, s.Request, s.AvailableAt)
	})
	return runID, existing, err
}

func nonNilFences(fences map[string]int64) map[string]int64 {
	if fences == nil {
		return map[string]int64{}
	}
	return fences
}

// queueRuleApplyChange makes run runID's mail_rule_apply.v1 change (payload nil: its delete) the record's one waiting
// change for node, held until availableAt (0: none).
func queueRuleApplyChange(ctx context.Context, tx sqlTx, runID, node string, payload []byte, availableAt float64) error {
	sqlTx, ok := tx.(*sql.Tx)
	if !ok {
		return fmt.Errorf("core store: rule run: the apply request needs a write transaction")
	}
	if err := queueUserRecordChange(ctx, sqlTx, rules.ApplyRecordKind, runID, "", node, payload); err != nil {
		return err
	}
	var available any
	if availableAt > 0 {
		available = availableAt
	}
	_, err := tx.ExecContext(ctx, `UPDATE core_user_record_outbox SET available_at = ? WHERE kind = ? AND record_id = ?`,
		available, rules.ApplyRecordKind, runID)
	return err
}

// ReadRuleRun is a run's header.
func (d *DB) ReadRuleRun(ctx context.Context, runID string) (RuleRun, error) {
	return readRuleRun(ctx, dbQueryer{d}, runID)
}

func readRuleRun(ctx context.Context, q queryer, runID string) (RuleRun, error) {
	var run RuleRun
	var available sql.NullFloat64
	var fences, labels string
	err := q.QueryRowContext(ctx, `SELECT id, rule_id, rule_revision, node_accounts, state, created_at, available_at, node_id,
            fences_json, label_ids_json, total_items, enqueued_items FROM core_mail_rule_runs WHERE id = ?`, runID).Scan(
		&run.ID, &run.RuleID, &run.RuleRevision, &run.NodeAccounts, &run.State, &run.CreatedAt, &available, &run.NodeID,
		&fences, &labels, &run.Total, &run.Enqueued)
	if errors.Is(err, sql.ErrNoRows) {
		return RuleRun{}, ErrRuleRunNotFound
	}
	if err != nil {
		return RuleRun{}, err
	}
	run.AvailableAt = available.Float64
	if err := json.Unmarshal([]byte(fences), &run.Fences); err != nil {
		return RuleRun{}, fmt.Errorf("core store: rule run %s: fences: %w", runID, err)
	}
	if err := json.Unmarshal([]byte(labels), &run.LabelIDs); err != nil {
		return RuleRun{}, fmt.Errorf("core store: rule run %s: labels: %w", runID, err)
	}
	return run, nil
}

// UnfinishedRuleRuns are the runs with device items still to run, oldest first (the writer's open finishes them).
func (d *DB) UnfinishedRuleRuns(ctx context.Context) ([]string, error) {
	return ruleRunStrings(ctx, dbQueryer{d}, `SELECT id FROM core_mail_rule_runs WHERE state = 'applying' ORDER BY created_at, id`)
}

// RuleRunBatch is what one RunRuleRunItems did.
type RuleRunBatch struct {
	Ran, Remaining int
	AccountIDs     []string
	Seq            int64
}

// RunRuleRunItems runs at most limit of the run's pending device items, in order, in one transaction. Each item runs
// alone (a savepoint): its account must still be the Direct source the run was decided under (the run's fence),
// then its rule actions are recorded (RecordRuleActions: jobs held until the run's Undo window ends; junk says
// whether its account has a Junk folder) and the run's labels replace the rule's on it. An item that can't be done
// fails alone, with the reason. The run is applied once none is pending. A run that isn't applying (applied, or
// cancelled by Undo) runs nothing.
func (d *DB) RunRuleRunItems(ctx context.Context, runID string, limit int, junk map[string]bool) (RuleRunBatch, error) {
	var out RuleRunBatch
	err := d.Update(ctx, func(tx *sql.Tx) error {
		out = RuleRunBatch{}
		run, err := readRuleRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if run.State != RuleRunApplying {
			return nil
		}
		type pending struct {
			messageID, accountID string
			actions              []string
		}
		var items []pending
		if err := eachRow(ctx, tx, `SELECT message_id, account_id, actions_json FROM mail_rule_run_items
            WHERE run_id = ? AND state = 'pending' ORDER BY ordinal LIMIT ?`, []any{runID, limit}, func(rows *sql.Rows) error {
			var it pending
			var actions string
			if err := rows.Scan(&it.messageID, &it.accountID, &actions); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(actions), &it.actions); err != nil {
				it.actions = nil
			}
			items = append(items, it)
			return nil
		}); err != nil {
			return err
		}
		touched := map[string]bool{}
		accounts := map[string]bool{}
		enqueued := 0
		for _, it := range items {
			state, jobs, message, changed, err := runRuleRunItem(ctx, tx, run, it.messageID, it.accountID, it.actions, junk[it.accountID])
			if err != nil {
				return err
			}
			var errorMessage any
			if message != "" {
				errorMessage = message
			}
			if _, err := tx.ExecContext(ctx, `UPDATE mail_rule_run_items SET job_ids_json = ?, state = ?, error_message = ?
                WHERE run_id = ? AND message_id = ? AND state = 'pending'`, swiftJSONStrings(jobs), state, errorMessage,
				runID, it.messageID); err != nil {
				return err
			}
			if state != ruleItemFailed {
				enqueued++
			}
			if changed {
				touched[it.messageID] = true
				accounts[it.accountID] = true
			}
		}
		out.Ran = len(items)
		var remaining int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM mail_rule_run_items WHERE run_id = ? AND state = 'pending'`,
			runID).Scan(&remaining); err != nil {
			return err
		}
		out.Remaining = remaining
		state := RuleRunApplying
		if remaining == 0 {
			state = RuleRunApplied
		}
		if _, err := tx.ExecContext(ctx, `UPDATE core_mail_rule_runs SET enqueued_items = enqueued_items + ?, state = ? WHERE id = ?`,
			enqueued, state, runID); err != nil {
			return err
		}
		out.AccountIDs = sortedKeys(accounts)
		if len(touched) == 0 {
			return nil
		}
		out.Seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, sortedKeys(touched))
		return err
	})
	return out, err
}

// runRuleRunItem is one item under a savepoint: its new state, the jobs it queued, the reason it failed, and whether
// its message changed. Only a store failure is returned as an error; a refusal fails the item.
func runRuleRunItem(ctx context.Context, tx *sql.Tx, run RuleRun, messageID, accountID string, actions []string, junk bool) (state string, jobs []string, message string, changed bool, err error) {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT rule_run_item`); err != nil {
		return "", nil, "", false, err
	}
	fail := func(cause error) (string, []string, string, bool, error) {
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO rule_run_item`); err != nil {
			return "", nil, "", false, err
		}
		if _, err := tx.ExecContext(ctx, `RELEASE rule_run_item`); err != nil {
			return "", nil, "", false, err
		}
		text := cause.Error()
		if errors.Is(cause, ErrSourceChanged) {
			text = "The account's mail source changed since the run started."
		}
		if len(text) > 8192 {
			text = text[:8192]
		}
		return ruleItemFailed, []string{}, text, false, nil
	}
	// The fence: the account is still the Direct source the run started on (a generation below 0: it had no source
	// row then, so it read as Direct; it must still have none, or a Direct one).
	generation, fenced := run.Fences[accountID]
	if !fenced {
		return fail(ErrSourceChanged)
	}
	var kind string
	var current int64
	switch err := tx.QueryRowContext(ctx, `SELECT kind, generation FROM account_mail_sources WHERE account_id = ?`, accountID).Scan(&kind, &current); {
	case errors.Is(err, sql.ErrNoRows):
		if generation >= 0 {
			return fail(ErrSourceChanged)
		}
	case err != nil:
		return fail(ErrSourceChanged) // an unreadable source is never taken for Direct
	case kind != sourceDirect || (generation >= 0 && current != generation):
		return fail(ErrSourceChanged)
	}
	records, junkMissing, touchedActions, err := recordRuleActionsTx(ctx, tx, RuleActionsRequest{MessageID: messageID,
		AccountID: accountID, Actions: actions, SourceRuleIDs: []string{run.RuleID}, JunkAvailable: junk, AvailableAt: run.AvailableAt})
	if err != nil {
		var refused *ActionRefusal
		if errors.As(err, &refused) {
			return fail(err)
		}
		return "", nil, "", false, err
	}
	_ = junkMissing
	jobs = []string{}
	for _, record := range records {
		jobs = append(jobs, record.JobIDs...)
	}
	labelsChanged, err := replaceRunLabels(ctx, tx, run.RuleID, run.LabelIDs, messageID, accountID)
	if err != nil {
		return "", nil, "", false, err
	}
	if _, err := tx.ExecContext(ctx, `RELEASE rule_run_item`); err != nil {
		return "", nil, "", false, err
	}
	state = ruleItemCompleted
	if len(jobs) > 0 {
		state = ruleItemEnqueued
	}
	return state, jobs, "", touchedActions || labelsChanged, nil
}

// replaceRunLabels is the label op ReplaceRuleLabels for one item, with the message's labels_json rebuilt. A run
// without labels leaves the rule's labels on the message as they are.
func replaceRunLabels(ctx context.Context, tx sqlTx, ruleID string, labelIDs []string, messageID, accountID string) (bool, error) {
	if len(labelIDs) == 0 {
		return false, nil
	}
	if err := replaceRuleLabelsTx(ctx, tx, strings.TrimSpace(ruleID), labelIDs, messageID, accountID); err != nil {
		return false, err
	}
	return true, rebuildLabelProjection(ctx, tx, messageID)
}

// RuleRunCancellation is CancelRuleRun's answer: messages back in the Inbox, those already moved (a job that ran or
// is due), and the Node's messages that may have moved (its request may have left).
type RuleRunCancellation struct {
	Restored, AlreadyMoved, MayHaveMoved int
	AccountIDs                           []string
	Seq                                  int64
	// NodeDelete: a delete of the run's request was queued for the Node (send it now).
	NodeDelete bool
}

// CancelRuleRun is Undo for a run (cancelMailRuleRun), in one transaction:
//   - the Node's items: a request still held here (now before its window's end) is withdrawn and they count as
//     restored; one that may have left (due, or acknowledged by the Node) gets its delete queued, sent at once, and
//     each counts as may have moved while this device still sees it in the Inbox, else already moved;
//   - each device item with jobs: when all of them are still queued and not yet available, they are cancelled, its
//     Skip Inbox and Move to Junk holds go (it shows in the Inbox again) and it counts as restored; else already
//     moved. An item still pending never ran: it is cancelled and counts in neither;
//   - the run is cancelled, so its revision may run again. Cancelling a cancelled run answers zero counts.
func (d *DB) CancelRuleRun(ctx context.Context, runID string, now float64) (RuleRunCancellation, error) {
	var out RuleRunCancellation
	err := d.Update(ctx, func(tx *sql.Tx) error {
		out = RuleRunCancellation{}
		run, err := readRuleRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if run.State == RuleRunCancelled {
			return nil
		}
		type item struct {
			messageID, accountID, state string
			actions, jobs               []string
		}
		var items []item
		if err := eachRow(ctx, tx, `SELECT message_id, account_id, state, actions_json, job_ids_json FROM mail_rule_run_items
            WHERE run_id = ? ORDER BY ordinal`, []any{runID}, func(rows *sql.Rows) error {
			var it item
			var actions, jobs string
			if err := rows.Scan(&it.messageID, &it.accountID, &it.state, &actions, &jobs); err != nil {
				return err
			}
			_ = json.Unmarshal([]byte(actions), &it.actions)
			_ = json.Unmarshal([]byte(jobs), &it.jobs)
			items = append(items, it)
			return nil
		}); err != nil {
			return err
		}
		restored := []string{}
		accounts := map[string]bool{}
		nodeItems := 0
		for _, it := range items {
			if it.state == ruleItemNode {
				nodeItems++
			}
		}
		if nodeItems > 0 {
			var payload []byte
			var available sql.NullFloat64
			held := false
			switch err := tx.QueryRowContext(ctx, `SELECT payload, available_at FROM core_user_record_outbox WHERE kind = ? AND record_id = ?`,
				rules.ApplyRecordKind, runID).Scan(&payload, &available); {
			case err == nil:
				held = payload != nil && available.Valid && now < available.Float64
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
			if held {
				if _, err := tx.ExecContext(ctx, `DELETE FROM core_user_record_outbox WHERE kind = ? AND record_id = ?`,
					rules.ApplyRecordKind, runID); err != nil {
					return err
				}
				out.Restored += nodeItems
			} else {
				if err := queueRuleApplyChange(ctx, tx, runID, run.NodeID, nil, 0); err != nil {
					return err
				}
				out.NodeDelete = true
				for _, it := range items {
					if it.state != ruleItemNode {
						continue
					}
					inInbox, err := inInboxTx(ctx, tx, it.messageID, it.accountID)
					if err != nil {
						return err
					}
					if inInbox {
						out.MayHaveMoved++
					} else {
						out.AlreadyMoved++
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE mail_rule_run_items SET state = 'cancelled' WHERE run_id = ? AND state = 'node'`, runID); err != nil {
				return err
			}
		}
		for _, it := range items {
			switch {
			case it.state == ruleItemPending:
				if _, err := tx.ExecContext(ctx, `UPDATE mail_rule_run_items SET state = 'cancelled' WHERE run_id = ? AND message_id = ?`,
					runID, it.messageID); err != nil {
					return err
				}
				continue
			case it.state == ruleItemNode || it.state == ruleItemCancelled || len(it.jobs) == 0:
				continue
			}
			all := true
			for _, id := range it.jobs {
				did, err := execChanged(ctx, tx, `UPDATE core_mutations SET state = 'cancelled', updated_at = ?
                    WHERE id = ? AND state = 'queued' AND available_at > ?`, now, id, now)
				if err != nil {
					return err
				}
				all = all && did
			}
			if !all {
				out.AlreadyMoved++
				continue
			}
			for _, action := range it.actions {
				if action != ruleActionSkipInbox && action != ruleActionMoveToJunk {
					continue
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM mail_rule_message_actions WHERE message_id = ? AND action = ?`, it.messageID, action); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE mail_rule_run_items SET state = 'cancelled' WHERE run_id = ? AND message_id = ?`,
				runID, it.messageID); err != nil {
				return err
			}
			out.Restored++
			restored = append(restored, it.messageID)
			accounts[it.accountID] = true
		}
		if _, err := tx.ExecContext(ctx, `UPDATE core_mail_rule_runs SET state = 'cancelled' WHERE id = ?`, runID); err != nil {
			return err
		}
		out.AccountIDs = sortedKeys(accounts)
		if len(restored) == 0 {
			return nil
		}
		out.Seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, uniqueSorted(restored))
		return err
	})
	return out, err
}

// inInboxTx says whether the message has an Inbox copy in its account (RecordRuleActions' check).
func inInboxTx(ctx context.Context, tx sqlTx, messageID, accountID string) (bool, error) {
	var in bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = ? AND mm.account_id = ?
        AND (mm.mailbox_path = 'INBOX' COLLATE NOCASE OR EXISTS(SELECT 1 FROM mailboxes mb
            WHERE mb.account_id = mm.account_id AND mb.path = mm.mailbox_path AND mb.special_use = '\Inbox' COLLATE NOCASE)))`,
		messageID, accountID).Scan(&in)
	return in, err
}

// RuleRunStatus is a run with its counts (mailRuleRun(id:)): an item is completed when it queued nothing or all its
// jobs completed, failed when it failed or one of its jobs failed, was cancelled or is uncertain; cancelled items
// count in neither. A job the core no longer has reads as queued.
type RuleRunStatus struct {
	Run               RuleRun
	Items             []StoredRuleRunItem
	Completed, Failed int
}

// ReadRuleRunStatus is RuleRunStatus for runID.
func (d *DB) ReadRuleRunStatus(ctx context.Context, runID string) (RuleRunStatus, error) {
	run, err := d.ReadRuleRun(ctx, runID)
	if err != nil {
		return RuleRunStatus{}, err
	}
	items, jobs, err := d.RuleRunItems(ctx, runID, nil)
	if err != nil {
		return RuleRunStatus{}, err
	}
	states := make(map[string]string, len(jobs))
	for _, job := range jobs {
		states[job.ID] = job.State
	}
	out := RuleRunStatus{Run: run, Items: items}
	for _, item := range items {
		switch item.State {
		case ruleItemCancelled, ruleItemPending, ruleItemNode:
			continue
		case ruleItemFailed:
			out.Failed++
			continue
		case ruleItemCompleted:
			out.Completed++
			continue
		}
		done := len(item.JobIDs) > 0
		failed := false
		for _, id := range item.JobIDs {
			state, known := states[id]
			if !known {
				state = "queued"
			}
			failed = failed || state == "failed" || state == "cancelled" || state == "uncertain"
			done = done && state == "completed"
		}
		switch {
		case failed:
			out.Failed++
		case done:
			out.Completed++
		}
	}
	return out, nil
}

// HeldUserRecordChangeEnd is the earliest end of a hold on a waiting change after now (ok false: none), so the core
// asks for a pass when it ends.
func (d *DB) HeldUserRecordChangeEnd(ctx context.Context, now float64) (float64, bool, error) {
	var end sql.NullFloat64
	if err := d.queryRow(ctx, `SELECT MIN(available_at) FROM core_user_record_outbox WHERE available_at > ?`, now).Scan(&end); err != nil {
		return 0, false, err
	}
	return end.Float64, end.Valid, nil
}

// RuleApplyRequestsOf are the runs whose waiting request (a put, not a delete) is one of operationIDs: read before
// the Node's acknowledgement removes them, so the core shows those runs' Junk moves (ShowNodeRuleRuns).
func (d *DB) RuleApplyRequestsOf(ctx context.Context, operationIDs []string) ([]string, error) {
	if len(operationIDs) == 0 {
		return nil, nil
	}
	b := &binder{}
	return ruleRunStrings(ctx, dbQueryer{d}, `SELECT record_id FROM core_user_record_outbox WHERE kind = `+b.bind(rules.ApplyRecordKind)+`
        AND payload IS NOT NULL AND operation_id IN (`+b.list(operationIDs)+`) ORDER BY record_id`, b.args...)
}

// ShowNodeMailRuleRun is showNodeMailRuleRun in its own write (the Node took the run's request): junkFolders are the
// accounts' single Junk folders. seq is the change log entry it wrote (0: nothing moved).
func (d *DB) ShowNodeMailRuleRun(ctx context.Context, runID string, junkFolders map[string]string, now time.Time) (shown bool, seq int64, err error) {
	err = d.Update(ctx, func(tx *sql.Tx) error {
		o := &OpTx{Ctx: ctx, Tx: tx, Now: func() time.Time { return now }}
		var err error
		if shown, err = showNodeMailRuleRun(o, runID, junkFolders, TimeSeconds(now)); err != nil || !shown {
			return err
		}
		if err := o.flush(); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM core_changes`).Scan(&seq)
	})
	return shown, seq, err
}

// RuleRunImport is one of the app DB's existing-mail runs (mail_rule_runs, and its request still waiting in
// mail_rule_sync_pending), handed to the core once before the app DB drops those tables (CR-10).
type RuleRunImport struct {
	RunID, RuleID   string
	CreatedAt       float64
	Total, Enqueued int64
	NodeID          string
	Request         []byte // nil: no waiting request (or Delete)
	Delete          bool   // the waiting change is the request's delete (an Undo after it left)
	OperationID     string // the waiting change's operation ID ("" : none)
	AvailableAt     float64
}

// ImportRuleRuns writes the app DB's runs that the core doesn't have (state applied; their revision is unknown, so
// they never answer an apply) and their waiting Node changes under their own operation IDs, in one transaction. The
// host's old registration of mail_rule_apply.v1 as its own kind, and that kind's inbox, go: the core sends it now.
// True for each run written. A repeat writes nothing.
func (d *DB) ImportRuleRuns(ctx context.Context, runs []RuleRunImport) ([]bool, error) {
	out := make([]bool, len(runs))
	err := d.Update(ctx, func(tx *sql.Tx) error {
		for i := range out {
			out[i] = false
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM core_user_record_kinds WHERE kind = ? AND host = 1`, rules.ApplyRecordKind); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM core_user_record_inbox WHERE kind = ?`, rules.ApplyRecordKind); err != nil {
			return err
		}
		for i, r := range runs {
			did, err := execChanged(ctx, tx, `INSERT OR IGNORE INTO core_mail_rule_runs (id, rule_id, rule_revision, node_accounts,
                    state, created_at, node_id, total_items, enqueued_items)
                VALUES (?, ?, ?, ?, 'applied', ?, ?, ?, ?)`, r.RunID, r.RuleID, "imported:"+r.RunID, r.NodeID != "", r.CreatedAt,
				strings.ToLower(r.NodeID), max(r.Total, 0), max(r.Enqueued, 0))
			if err != nil {
				return err
			}
			out[i] = did
			if !did || r.NodeID == "" || (r.Request == nil && !r.Delete) {
				continue
			}
			var waiting bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_user_record_outbox WHERE kind = ? AND record_id = ?)`,
				rules.ApplyRecordKind, r.RunID).Scan(&waiting); err != nil {
				return err
			}
			if waiting {
				continue
			}
			payload := r.Request
			if r.Delete {
				payload = nil
			}
			if err := queueUserRecordChange(ctx, tx, rules.ApplyRecordKind, r.RunID, r.OperationID, strings.ToLower(r.NodeID), payload); err != nil {
				return err
			}
			var available any
			if r.AvailableAt > 0 && payload != nil {
				available = r.AvailableAt
			}
			if _, err := tx.ExecContext(ctx, `UPDATE core_user_record_outbox SET available_at = ? WHERE kind = ? AND record_id = ?`,
				available, rules.ApplyRecordKind, r.RunID); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// ruleRunStrings is a one-column read.
func ruleRunStrings(ctx context.Context, q queryer, statement string, args ...any) ([]string, error) {
	out := []string{}
	err := eachRow(ctx, q, statement, args, func(rows *sql.Rows) error {
		var v string
		if err := rows.Scan(&v); err != nil {
			return err
		}
		out = append(out, v)
		return nil
	})
	return out, err
}

// StoredRuleRecord is the rule's stored mail_rule.v1 record (ok false: none).
func (d *DB) StoredRuleRecord(ctx context.Context, ruleID string) ([]byte, bool, error) {
	var record string
	switch err := d.queryRow(ctx, `SELECT record_json FROM core_mail_rules WHERE id = ?`, ruleID).Scan(&record); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	return []byte(record), true, nil
}

// SourceAccountIDs are the accounts with a mail source row, readable or not.
func (d *DB) SourceAccountIDs(ctx context.Context) ([]string, error) {
	return ruleRunStrings(ctx, dbQueryer{d}, `SELECT account_id FROM account_mail_sources ORDER BY account_id`)
}
