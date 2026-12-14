package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
)

// The user's mail definitions in the core (phase 6 plan, decision 14; P6-u2): the port of the app DB's definition
// CRUD (SQLiteMailStore's rules, +InboxSplits, +ReminderReturns, the notification policies), the one-time import of
// a Direct device's definitions (ImportUserRecords), and the reads the triage requests use when a request leaves its
// definitions out. Rules and splits are stored as their canonical user records (mail_rule.v1, inbox_split.v1), so the
// sync (P6-u1) uploads them as they are.

// ChangeDefinitionsChanged is the core_changes kind of a definition write; its ids are the families written
// (Definition*), sorted. A host that doesn't know the kind reloads everything (CoreChangeReplayer's .all).
const ChangeDefinitionsChanged = "definitionsChanged"

// Definition families: Definitions' parts and definitionsChanged's ids.
const (
	DefinitionMailRules            = "mailRules"
	DefinitionMailRuleStatuses     = "mailRuleStatuses"
	DefinitionInboxSplits          = "inboxSplits"
	DefinitionSenderSplitOverrides = "senderSplitOverrides"
	DefinitionReminderReturns      = "reminderReturns"
	DefinitionNotificationPolicies = "notificationPolicies"
)

// ErrInvalidDefinition is a definition write the store refuses (the request is malformed for it).
var ErrInvalidDefinition = errors.New("core store: invalid definition")

// StoredSplit is a split with its update time (seconds since 1970).
type StoredSplit struct {
	Split     triage.Split
	UpdatedAt float64
}

// StoredOverride is a sender pinned to Important or a split; Address is normalized.
type StoredOverride struct {
	Address, Target string
	UpdatedAt       float64
}

// StoredReminderReturn is a reminder that came back, in an account here.
type StoredReminderReturn struct {
	JobID, AccountID string
	RFCMessageIDs    []string
	Subject, Sender  string
	ReturnedAt       float64
	SeenAt           *float64
	AlertSettled     bool
}

// RuleStatus is what the Sync Node did with a rule (mail_rule_status.v1); PayloadJSON nil is a deleted status.
type RuleStatus struct {
	RuleID      string
	Revision    int64
	PayloadJSON *string
	// NodeID is the Node the status came from (#76; "" for one written through DefinitionWrite).
	NodeID string
}

// NotificationPolicy is an account's new-mail alert policy: important, all or none.
type NotificationPolicy struct {
	AccountID, Policy string
}

// SplitMove is MoveInboxSplit.
type SplitMove struct {
	SplitID string
	ToIndex int
	Now     float64
}

// ReturnSeen is MarkReminderReturnSeen.
type ReturnSeen struct {
	JobID  string
	SeenAt float64
}

// DefinitionOp is one DefinitionWrite op: exactly one member is set. SetPolicy with Policy "" removes the policy.
type DefinitionOp struct {
	PutRule       *rules.Rule
	DeleteRule    string
	PutRuleStatus *RuleStatus
	PutSplit      *StoredSplit
	DeleteSplit   string
	MoveSplit     *SplitMove
	SetOverride   *StoredOverride
	ClearOverride string
	PutReturn     *StoredReminderReturn
	MarkSeen      *ReturnSeen
	SettleAlerts  []string
	SetPolicy     *NotificationPolicy
}

// ApplyDefinitionOps runs the ops in one write transaction, in order, all or nothing: one changed flag per op, and
// the definitionsChanged entry it logged (0 when nothing changed).
func (d *DB) ApplyDefinitionOps(ctx context.Context, ops []DefinitionOp) ([]bool, int64, error) {
	changed := make([]bool, len(ops))
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		families := map[string]bool{}
		for i, op := range ops {
			deleteNode, err := definitionDeleteNode(ctx, tx, op)
			if err != nil {
				return fmt.Errorf("core store: definition op %d: %w", i, err)
			}
			family, did, err := applyDefinitionOp(ctx, tx, op)
			if err != nil {
				return fmt.Errorf("core store: definition op %d: %w", i, err)
			}
			changed[i] = did
			if did {
				families[family] = true
				// The record a local write changed waits for the Sync Node (P6-u1).
				if err := queueDefinitionChange(ctx, tx, op, deleteNode); err != nil {
					return fmt.Errorf("core store: definition op %d: queue its user record: %w", i, err)
				}
			}
		}
		var err error
		seq, err = logDefinitions(ctx, tx, families)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	return changed, seq, nil
}

func logDefinitions(ctx context.Context, tx *sql.Tx, families map[string]bool) (int64, error) {
	if len(families) == 0 {
		return 0, nil
	}
	ids := make([]string, 0, len(families))
	for family := range families {
		ids = append(ids, family)
	}
	sort.Strings(ids)
	return AppendChange(ctx, tx, ChangeDefinitionsChanged, ids)
}

func applyDefinitionOp(ctx context.Context, tx *sql.Tx, op DefinitionOp) (string, bool, error) {
	switch {
	case op.PutRule != nil:
		did, err := putRule(ctx, tx, *op.PutRule)
		return DefinitionMailRules, did, err
	case op.DeleteRule != "":
		did, err := execChanged(ctx, tx, `DELETE FROM core_mail_rules WHERE id = ?`, op.DeleteRule)
		if err != nil {
			return "", false, err
		}
		status, err := execChanged(ctx, tx, `DELETE FROM core_mail_rule_status WHERE rule_id = ?`, op.DeleteRule)
		return DefinitionMailRules, did || status, err
	case op.PutRuleStatus != nil:
		did, err := putRuleStatus(ctx, tx, *op.PutRuleStatus)
		return DefinitionMailRuleStatuses, did, err
	case op.PutSplit != nil:
		did, err := putSplit(ctx, tx, *op.PutSplit)
		return DefinitionInboxSplits, did, err
	case op.DeleteSplit != "":
		did, err := execChanged(ctx, tx, `DELETE FROM core_inbox_splits WHERE id = ?`, op.DeleteSplit)
		return DefinitionInboxSplits, did, err
	case op.MoveSplit != nil:
		did, err := moveSplit(ctx, tx, *op.MoveSplit)
		return DefinitionInboxSplits, did, err
	case op.SetOverride != nil:
		did, err := setOverride(ctx, tx, *op.SetOverride)
		return DefinitionSenderSplitOverrides, did, err
	case op.ClearOverride != "":
		did, err := execChanged(ctx, tx, `DELETE FROM core_sender_split_overrides WHERE address = ?`,
			triage.NormalizedAddress(op.ClearOverride))
		return DefinitionSenderSplitOverrides, did, err
	case op.PutReturn != nil:
		did, err := putReturn(ctx, tx, *op.PutReturn, false)
		return DefinitionReminderReturns, did, err
	case op.MarkSeen != nil:
		did, err := execChanged(ctx, tx, `UPDATE core_reminder_returns SET seen_at = ? WHERE job_id = ? AND seen_at IS NULL`,
			op.MarkSeen.SeenAt, op.MarkSeen.JobID)
		return DefinitionReminderReturns, did, err
	case len(op.SettleAlerts) > 0:
		b := &binder{}
		did, err := execChanged(ctx, tx, `UPDATE core_reminder_returns SET alert_settled = 1
            WHERE alert_settled = 0 AND job_id IN (`+b.list(op.SettleAlerts)+`)`, b.args...)
		return DefinitionReminderReturns, did, err
	case op.SetPolicy != nil:
		did, err := setPolicy(ctx, tx, *op.SetPolicy, true)
		return DefinitionNotificationPolicies, did, err
	}
	return "", false, fmt.Errorf("%w: an op without a kind", ErrInvalidDefinition)
}

func execChanged(ctx context.Context, tx *sql.Tx, statement string, args ...any) (bool, error) {
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// putRule stores a validated rule as its canonical record.
func putRule(ctx context.Context, tx *sql.Tx, rule rules.Rule) (bool, error) {
	record, err := rules.EncodeRecord(rule)
	if err != nil {
		return false, err
	}
	var stored string
	switch err := tx.QueryRowContext(ctx, `SELECT record_json FROM core_mail_rules WHERE id = ?`, rule.ID).Scan(&stored); {
	case err == nil && stored == string(record):
		return false, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	var scope any
	if rule.Scope.Type == "account" {
		scope = rule.Scope.AccountID
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO core_mail_rules (id, record_json, scope_account_id, updated_at) VALUES (?, ?, ?, ?)
        ON CONFLICT(id) DO UPDATE SET record_json = excluded.record_json, scope_account_id = excluded.scope_account_id,
            updated_at = excluded.updated_at`, rule.ID, string(record), scope, rule.UpdatedAt)
	return err == nil, err
}

func putRuleStatus(ctx context.Context, tx *sql.Tx, s RuleStatus) (bool, error) {
	var revision int64
	var payload sql.NullString
	var node string
	switch err := tx.QueryRowContext(ctx, `SELECT revision, payload_json, node_id FROM core_mail_rule_status WHERE rule_id = ?`, s.RuleID).
		Scan(&revision, &payload, &node); {
	case err == nil:
		// Revisions compare within one Node's history; another Node's status (the rule moved membership) is replaced.
		same := revision == s.Revision && payload.Valid == (s.PayloadJSON != nil) && (!payload.Valid || payload.String == *s.PayloadJSON) &&
			node == s.NodeID
		if (node == s.NodeID && revision > s.Revision) || same {
			return false, nil
		}
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	if s.PayloadJSON != nil && !json.Valid([]byte(*s.PayloadJSON)) {
		return false, fmt.Errorf("%w: a rule status payload that isn't JSON", ErrInvalidDefinition)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO core_mail_rule_status (rule_id, revision, payload_json, node_id) VALUES (?, ?, ?, ?)
        ON CONFLICT(rule_id) DO UPDATE SET revision = excluded.revision, payload_json = excluded.payload_json, node_id = excluded.node_id`,
		s.RuleID, s.Revision, s.PayloadJSON, strings.ToLower(s.NodeID))
	return err == nil, err
}

// putSplit stores a split as its inbox_split.v1 record. The split must be readable (triage.Readable) and not
// Important.
func putSplit(ctx context.Context, tx *sql.Tx, s StoredSplit) (bool, error) {
	if s.Split.ID == "" || s.Split.ID == triage.ImportantID || !triage.Readable(s.Split) {
		return false, fmt.Errorf("%w: a split this core can't store", ErrInvalidDefinition)
	}
	record, err := triage.EncodeSplitRecord(s.Split, s.UpdatedAt)
	if err != nil {
		return false, err
	}
	var stored string
	var position, updated float64
	switch err := tx.QueryRowContext(ctx, `SELECT record_json, position, updated_at FROM core_inbox_splits WHERE id = ?`, s.Split.ID).
		Scan(&stored, &position, &updated); {
	case err == nil && stored == string(record) && position == s.Split.Position && updated == s.UpdatedAt:
		return false, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO core_inbox_splits (id, record_json, position, updated_at) VALUES (?, ?, ?, ?)
        ON CONFLICT(id) DO UPDATE SET record_json = excluded.record_json, position = excluded.position,
            updated_at = excluded.updated_at`, s.Split.ID, string(record), s.Split.Position, s.UpdatedAt)
	return err == nil, err
}

// moveSplit is moveInboxSplit: the midpoint of the split's new neighbours, no other split rewritten.
func moveSplit(ctx context.Context, tx *sql.Tx, m SplitMove) (bool, error) {
	splits, err := storedSplits(ctx, tx)
	if err != nil {
		return false, err
	}
	index := slices.IndexFunc(splits, func(s StoredSplit) bool { return s.Split.ID == m.SplitID })
	if index < 0 {
		return false, nil
	}
	moved := splits[index]
	others := slices.Delete(slices.Clone(splits), index, index+1)
	if len(others) == 0 {
		return false, nil
	}
	to := min(max(m.ToIndex, 0), len(others))
	switch {
	case to == 0:
		moved.Split.Position = others[0].Split.Position - 1
	case to == len(others):
		moved.Split.Position = others[to-1].Split.Position + 1
	default:
		moved.Split.Position = (others[to-1].Split.Position + others[to].Split.Position) / 2
	}
	moved.UpdatedAt = m.Now
	return putSplit(ctx, tx, moved)
}

func setOverride(ctx context.Context, tx *sql.Tx, o StoredOverride) (bool, error) {
	address := triage.NormalizedAddress(o.Address)
	if !triage.IsPlausibleAddress(address) || o.Target == "" {
		return false, fmt.Errorf("%w: an override's address or target", ErrInvalidDefinition)
	}
	var target string
	var updated float64
	switch err := tx.QueryRowContext(ctx, `SELECT target_split_id, updated_at FROM core_sender_split_overrides WHERE address = ?`, address).
		Scan(&target, &updated); {
	case err == nil && target == o.Target && updated == o.UpdatedAt:
		return false, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO core_sender_split_overrides (address, record_id, target_split_id, updated_at)
        VALUES (?, ?, ?, ?)
        ON CONFLICT(address) DO UPDATE SET target_split_id = excluded.target_split_id, updated_at = excluded.updated_at`,
		address, triage.OverrideRecordID(address), o.Target, o.UpdatedAt)
	return err == nil, err
}

// putReturn is writeReminderReturn: an existing return keeps its seen and alert state; its Message-IDs are replaced.
// settled is the alert state of a return stored new.
func putReturn(ctx context.Context, tx *sql.Tx, r StoredReminderReturn, settled bool) (bool, error) {
	if r.JobID == "" || r.AccountID == "" || len(r.RFCMessageIDs) == 0 {
		return false, fmt.Errorf("%w: a reminder return without its job, account or Message-IDs", ErrInvalidDefinition)
	}
	ids, err := marshalUnescaped(r.RFCMessageIDs)
	if err != nil {
		return false, err
	}
	var account, storedIDs, subject, sender string
	var returned float64
	switch err := tx.QueryRowContext(ctx, `SELECT account_id, rfc_message_ids_json, subject, sender, returned_at
        FROM core_reminder_returns WHERE job_id = ?`, r.JobID).Scan(&account, &storedIDs, &subject, &sender, &returned); {
	case err == nil && account == r.AccountID && storedIDs == ids && subject == r.Subject && sender == r.Sender &&
		returned == r.ReturnedAt:
		return false, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO core_reminder_returns
            (job_id, account_id, rfc_message_ids_json, subject, sender, returned_at, alert_settled)
        VALUES (?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(job_id) DO UPDATE SET account_id = excluded.account_id, rfc_message_ids_json = excluded.rfc_message_ids_json,
            subject = excluded.subject, sender = excluded.sender, returned_at = excluded.returned_at`,
		r.JobID, r.AccountID, ids, r.Subject, r.Sender, r.ReturnedAt, settled); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM core_reminder_return_messages WHERE job_id = ?`, r.JobID); err != nil {
		return false, err
	}
	for _, id := range firstOccurrences(r.RFCMessageIDs) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO core_reminder_return_messages (job_id, account_id, rfc_message_id) VALUES (?, ?, ?)`,
			r.JobID, r.AccountID, id); err != nil {
			return false, err
		}
	}
	return true, nil
}

// setPolicy sets an account's policy ("" removes it). replace false keeps a stored one (the import).
func setPolicy(ctx context.Context, tx *sql.Tx, p NotificationPolicy, replace bool) (bool, error) {
	if p.Policy == "" {
		return execChanged(ctx, tx, `DELETE FROM core_inbox_notification_policies WHERE account_id = ?`, p.AccountID)
	}
	switch p.Policy {
	case "important", "all", "none":
	default:
		return false, fmt.Errorf("%w: policy %q", ErrInvalidDefinition, p.Policy)
	}
	if !replace {
		return execChanged(ctx, tx, `INSERT INTO core_inbox_notification_policies (account_id, policy) VALUES (?, ?)
            ON CONFLICT(account_id) DO NOTHING`, p.AccountID, p.Policy)
	}
	return execChanged(ctx, tx, `INSERT INTO core_inbox_notification_policies (account_id, policy) VALUES (?, ?)
        ON CONFLICT(account_id) DO UPDATE SET policy = excluded.policy WHERE policy <> excluded.policy`, p.AccountID, p.Policy)
}

func marshalUnescaped(value any) (string, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

// queryer is a read in a transaction or on the store's connections.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// dbQueryer reads on d's connections (the statement cache included).
type dbQueryer struct{ d *DB }

func (q dbQueryer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return q.d.query(ctx, query, args...)
}

func (q dbQueryer) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return q.d.queryRow(ctx, query, args...)
}

// eachRow runs scan over every row of statement.
func eachRow(ctx context.Context, q queryer, statement string, args []any, scan func(*sql.Rows) error) error {
	rows, err := q.QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// storedSplits are the stored splits this build reads, in order (position, then id): as storedInboxSplits, a record
// that doesn't decode is left out.
func storedSplits(ctx context.Context, q queryer) ([]StoredSplit, error) {
	out := []StoredSplit{}
	err := eachRow(ctx, q, `SELECT record_json, position, updated_at FROM core_inbox_splits ORDER BY position, id`, nil,
		func(rows *sql.Rows) error {
			var record string
			var position, updated float64
			if err := rows.Scan(&record, &position, &updated); err != nil {
				return err
			}
			split, _, err := triage.DecodeSplitRecord([]byte(record))
			if err != nil || !triage.Readable(split) {
				return nil
			}
			split.Position = position
			out = append(out, StoredSplit{Split: split, UpdatedAt: updated})
			return nil
		})
	return out, err
}

func storedOverrides(ctx context.Context, q queryer) ([]StoredOverride, error) {
	out := []StoredOverride{}
	err := eachRow(ctx, q, `SELECT address, target_split_id, updated_at FROM core_sender_split_overrides ORDER BY address`, nil,
		func(rows *sql.Rows) error {
			var o StoredOverride
			if err := rows.Scan(&o.Address, &o.Target, &o.UpdatedAt); err != nil {
				return err
			}
			out = append(out, o)
			return nil
		})
	return out, err
}

// unseenReturns is unseenReturns(in:): one row per Message-ID of each unseen return, the return's own account's.
func unseenReturns(ctx context.Context, q queryer) ([]ReminderReturn, error) {
	out := []ReminderReturn{}
	err := eachRow(ctx, q, `SELECT r.account_id, x.rfc_message_id, r.returned_at
        FROM core_reminder_returns r
        JOIN core_reminder_return_messages x ON x.job_id = r.job_id AND x.account_id = r.account_id
        WHERE r.seen_at IS NULL
        ORDER BY r.job_id, x.rfc_message_id`, nil, func(rows *sql.Rows) error {
		var r ReminderReturn
		if err := rows.Scan(&r.AccountID, &r.RFCMessageID, &r.ReturnedAt); err != nil {
			return err
		}
		out = append(out, r)
		return nil
	})
	return out, err
}

// TriageParts names the definitions a request left out, which the store reads from its own tables.
type TriageParts struct {
	Splits, Overrides, Returns bool
}

// resolveTriage is tc with the parts it leaves out (tc.Stored) read from the stored definitions.
func (d *DB) resolveTriage(ctx context.Context, tc TriageContext) (TriageContext, error) {
	q := dbQueryer{d}
	if tc.Stored.Splits {
		splits, err := storedSplits(ctx, q)
		if err != nil {
			return tc, fmt.Errorf("core store: stored splits: %w", err)
		}
		tc.Splits = make([]triage.Split, len(splits))
		for i, s := range splits {
			tc.Splits[i] = s.Split
		}
	}
	if tc.Stored.Overrides {
		overrides, err := storedOverrides(ctx, q)
		if err != nil {
			return tc, fmt.Errorf("core store: stored overrides: %w", err)
		}
		tc.Overrides = make([]triage.Override, len(overrides))
		for i, o := range overrides {
			tc.Overrides[i] = triage.Override{Address: o.Address, Target: o.Target, UpdatedAt: overrideTime(o.UpdatedAt)}
		}
	}
	if tc.Stored.Returns {
		returns, err := unseenReturns(ctx, q)
		if err != nil {
			return tc, fmt.Errorf("core store: stored returns: %w", err)
		}
		tc.Returns = returns
	}
	tc.Stored = TriageParts{}
	return tc, nil
}

// overrideTime is an override's stored updated_at as the time the inline context's (core/ffi timeFromSeconds) would
// be, so stored and inline overrides order their pins the same. (node_client_status.go's secondsTime rounds to the
// microsecond instead.)
func overrideTime(seconds float64) time.Time {
	whole := math.Floor(seconds)
	return time.Unix(int64(whole), int64(math.Round((seconds-whole)*1e9))).UTC()
}

// Definitions is the Definitions read: the parts asked for (Definition*), each in its order.
type Definitions struct {
	MailRules            []rules.Rule
	MailRuleStatuses     []RuleStatus
	InboxSplits          []StoredSplit
	SenderSplitOverrides []StoredOverride
	ReminderReturns      []StoredReminderReturn
	NotificationPolicies []NotificationPolicy
	// ImportedAt is when ImportUserRecords marked the import; nil before.
	ImportedAt *float64
}

// ReadDefinitions reads the parts asked for, in one read transaction.
func (d *DB) ReadDefinitions(ctx context.Context, parts []string) (Definitions, error) {
	var out Definitions
	tx, err := d.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, fmt.Errorf("core store: definitions: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, part := range parts {
		switch part {
		case DefinitionMailRules:
			out.MailRules = []rules.Rule{}
			err = eachRow(ctx, tx, `SELECT record_json FROM core_mail_rules ORDER BY id`, nil, func(rows *sql.Rows) error {
				var record string
				if err := rows.Scan(&record); err != nil {
					return err
				}
				if rule, err := rules.DecodeRecord([]byte(record)); err == nil {
					out.MailRules = append(out.MailRules, rule)
				}
				return nil
			})
		case DefinitionMailRuleStatuses:
			out.MailRuleStatuses = []RuleStatus{}
			err = eachRow(ctx, tx, `SELECT rule_id, revision, payload_json FROM core_mail_rule_status ORDER BY rule_id`, nil,
				func(rows *sql.Rows) error {
					var s RuleStatus
					var payload sql.NullString
					if err := rows.Scan(&s.RuleID, &s.Revision, &payload); err != nil {
						return err
					}
					if payload.Valid {
						s.PayloadJSON = &payload.String
					}
					out.MailRuleStatuses = append(out.MailRuleStatuses, s)
					return nil
				})
		case DefinitionInboxSplits:
			out.InboxSplits, err = storedSplits(ctx, tx)
		case DefinitionSenderSplitOverrides:
			out.SenderSplitOverrides, err = storedOverrides(ctx, tx)
		case DefinitionReminderReturns:
			out.ReminderReturns, err = storedReturns(ctx, tx)
		case DefinitionNotificationPolicies:
			out.NotificationPolicies = []NotificationPolicy{}
			err = eachRow(ctx, tx, `SELECT account_id, policy FROM core_inbox_notification_policies ORDER BY account_id`, nil,
				func(rows *sql.Rows) error {
					var p NotificationPolicy
					if err := rows.Scan(&p.AccountID, &p.Policy); err != nil {
						return err
					}
					out.NotificationPolicies = append(out.NotificationPolicies, p)
					return nil
				})
		default:
			err = fmt.Errorf("%w: part %q", ErrInvalidDefinition, part)
		}
		if err != nil {
			return Definitions{}, fmt.Errorf("core store: definitions: %w", err)
		}
	}
	var at float64
	switch err := tx.QueryRowContext(ctx, `SELECT imported_at FROM core_definitions_import WHERE id = 1`).Scan(&at); {
	case err == nil:
		out.ImportedAt = &at
	case !errors.Is(err, sql.ErrNoRows):
		return Definitions{}, fmt.Errorf("core store: definitions: %w", err)
	}
	return out, nil
}

func storedReturns(ctx context.Context, q queryer) ([]StoredReminderReturn, error) {
	out := []StoredReminderReturn{}
	err := eachRow(ctx, q, `SELECT job_id, account_id, rfc_message_ids_json, subject, sender, returned_at, seen_at, alert_settled
        FROM core_reminder_returns ORDER BY job_id`, nil, func(rows *sql.Rows) error {
		var r StoredReminderReturn
		var ids string
		var seen sql.NullFloat64
		if err := rows.Scan(&r.JobID, &r.AccountID, &ids, &r.Subject, &r.Sender, &r.ReturnedAt, &seen, &r.AlertSettled); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(ids), &r.RFCMessageIDs); err != nil {
			return err
		}
		if seen.Valid {
			r.SeenAt = &seen.Float64
		}
		out = append(out, r)
		return nil
	})
	return out, err
}

// UserRecord is one record ImportUserRecords copies: its kind, record ID and payload as the Sync Node carries it, and
// for a reminder return the account here it belongs to ("" looks its mailboxID up in account_mail_sources).
type UserRecord struct {
	Kind, RecordID string
	Payload        []byte
	AccountID      string
}

// Import outcomes, one per record.
const (
	ImportImported        = "imported"
	ImportUnchanged       = "unchanged"
	ImportInvalid         = "invalid"
	ImportUnsupportedKind = "unsupportedKind"
	ImportUnknownAccount  = "unknownAccount"
	ImportMissingReturn   = "missingReturn"
)

// Pending-change outcomes (P6-u3), one per PendingUserRecordChange.
const (
	PendingQueued          = "queued"
	PendingUnchanged       = "unchanged"
	PendingInvalid         = "invalid"
	PendingUnsupportedKind = "unsupportedKind"
)

// ImportedPendingKinds are the core kinds whose app-DB outbox changes the import carries over (P6-u3): the kinds a
// device uploads. Rule statuses and returns are the Node's own records.
var ImportedPendingKinds = []string{rules.RecordKind, triage.SplitRecordKind, triage.OverrideRecordKind,
	triage.ReminderSeenRecordKind}

// PendingUserRecordChange is a change the app DB's outbox (user_record_outbox, mail_rule_sync_pending) still waited
// to send: queued in core_user_record_outbox under its operation ID. Payload nil is a delete.
type PendingUserRecordChange struct {
	Kind, RecordID, OperationID string
	Payload                     []byte
}

// ImportResult is ImportUserRecords' answer.
type ImportResult struct {
	Outcomes   []string
	Seq        int64
	ImportedAt *float64
	// PendingOutcomes, one per pending change (nil when none were sent).
	PendingOutcomes []string
}

// ImportUserRecords is ImportUserRecordsWithPending without waiting changes.
func (d *DB) ImportUserRecords(ctx context.Context, records []UserRecord, policies []NotificationPolicy, mark bool, now float64) (ImportResult, error) {
	return d.ImportUserRecordsWithPending(ctx, records, policies, nil, mark, now)
}

// ImportUserRecordsWithPending is the one-time copy of a Direct device's definitions from the app DB (decision 14),
// in one write transaction. A record replaces a stored one only when it is newer, so a repeat changes nothing; seen
// records apply after every return. pending (P6-u3) are the app DB's waiting changes of the core kinds, queued for
// the Node under their own operation IDs after the records; a record already waiting in the core keeps its change,
// and none is queued once the import is marked. mark records the import at now (once).
func (d *DB) ImportUserRecordsWithPending(ctx context.Context, records []UserRecord, policies []NotificationPolicy,
	pending []PendingUserRecordChange, mark bool, now float64) (ImportResult, error) {
	result := ImportResult{Outcomes: make([]string, len(records))}
	if pending != nil {
		result.PendingOutcomes = make([]string, len(pending))
	}
	err := d.Update(ctx, func(tx *sql.Tx) error {
		families := map[string]bool{}
		var seen []int
		for i, record := range records {
			if record.Kind == triage.ReminderSeenRecordKind {
				seen = append(seen, i)
				continue
			}
			outcome, family, err := importRecord(ctx, tx, record)
			if err != nil {
				return fmt.Errorf("core store: import record %d: %w", i, err)
			}
			result.Outcomes[i] = outcome
			if outcome == ImportImported {
				families[family] = true
			}
		}
		for _, i := range seen {
			outcome, err := importSeen(ctx, tx, records[i])
			if err != nil {
				return fmt.Errorf("core store: import record %d: %w", i, err)
			}
			result.Outcomes[i] = outcome
			if outcome == ImportImported {
				families[DefinitionReminderReturns] = true
			}
		}
		for _, p := range policies {
			did, err := setPolicy(ctx, tx, p, false)
			if err != nil {
				return fmt.Errorf("core store: import policy: %w", err)
			}
			if did {
				families[DefinitionNotificationPolicies] = true
			}
		}
		// Once the import is marked, the app DB's waiting changes are stale: the core's outbox has carried them (and
		// may have sent them) since, so a second importer (the Mac app and its service racing at launch) queues none,
		// or it would send an old edit again over a newer one the Node already took.
		var marked bool
		if len(pending) > 0 {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_definitions_import WHERE id = 1)`).
				Scan(&marked); err != nil {
				return err
			}
		}
		for n, change := range pending {
			if marked {
				result.PendingOutcomes[n] = PendingUnchanged
				continue
			}
			outcome, err := importPendingChange(ctx, tx, change)
			if err != nil {
				return fmt.Errorf("core store: import pending change %d: %w", n, err)
			}
			result.PendingOutcomes[n] = outcome
		}
		if mark {
			if _, err := tx.ExecContext(ctx, `INSERT INTO core_definitions_import (id, imported_at) VALUES (1, ?)
                ON CONFLICT(id) DO NOTHING`, now); err != nil {
				return err
			}
		}
		var at float64
		switch err := tx.QueryRowContext(ctx, `SELECT imported_at FROM core_definitions_import WHERE id = 1`).Scan(&at); {
		case err == nil:
			result.ImportedAt = &at
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		var err error
		result.Seq, err = logDefinitions(ctx, tx, families)
		return err
	})
	if err != nil {
		return ImportResult{}, err
	}
	return result, nil
}

// importRecord imports one record that isn't a seen record: its outcome and the family it writes.
func importRecord(ctx context.Context, tx *sql.Tx, record UserRecord) (string, string, error) {
	switch record.Kind {
	case rules.RecordKind:
		rule, err := rules.DecodeRecord(record.Payload)
		if err != nil || rule.ID != record.RecordID {
			return ImportInvalid, "", nil
		}
		var updated string
		switch err := tx.QueryRowContext(ctx, `SELECT updated_at FROM core_mail_rules WHERE id = ?`, rule.ID).Scan(&updated); {
		case err == nil && updated >= rule.UpdatedAt: // canonical timestamps order as text
			return ImportUnchanged, "", nil
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return "", "", err
		}
		did, err := putRule(ctx, tx, rule)
		return importOutcome(did), DefinitionMailRules, err
	case triage.SplitRecordKind:
		split, updatedAt, err := triage.DecodeSplitRecord(record.Payload)
		if err != nil || split.ID != record.RecordID {
			return ImportInvalid, "", nil
		}
		if newer, err := storedNewer(ctx, tx, `SELECT updated_at FROM core_inbox_splits WHERE id = ?`, split.ID, updatedAt); err != nil || newer {
			return ImportUnchanged, "", err
		}
		did, err := putSplit(ctx, tx, StoredSplit{Split: split, UpdatedAt: updatedAt})
		return importOutcome(did), DefinitionInboxSplits, err
	case triage.OverrideRecordKind:
		override, updatedAt, err := triage.DecodeOverrideRecord(record.Payload)
		if err != nil || triage.OverrideRecordID(override.Address) != record.RecordID || !triage.IsPlausibleAddress(override.Address) {
			return ImportInvalid, "", nil
		}
		if newer, err := storedNewer(ctx, tx, `SELECT updated_at FROM core_sender_split_overrides WHERE address = ?`,
			override.Address, updatedAt); err != nil || newer {
			return ImportUnchanged, "", err
		}
		did, err := setOverride(ctx, tx, StoredOverride{Address: override.Address, Target: override.Target, UpdatedAt: updatedAt})
		return importOutcome(did), DefinitionSenderSplitOverrides, err
	case triage.ReminderReturnRecordKind:
		r, err := triage.DecodeReminderReturnRecord(record.Payload)
		if err != nil || r.JobID != record.RecordID {
			return ImportInvalid, "", nil
		}
		account := record.AccountID
		if account == "" {
			switch err := tx.QueryRowContext(ctx, `SELECT account_id FROM account_mail_sources WHERE logical_mailbox_id = ?
                ORDER BY account_id LIMIT 1`, r.MailboxID).Scan(&account); {
			case errors.Is(err, sql.ErrNoRows):
				return ImportUnknownAccount, "", nil
			case err != nil:
				return "", "", err
			}
		}
		did, err := putReturn(ctx, tx, StoredReminderReturn{JobID: r.JobID, AccountID: account, RFCMessageIDs: r.RFCMessageIDs,
			Subject: r.Subject, Sender: r.Sender, ReturnedAt: r.ReturnedAt}, true)
		return importOutcome(did), DefinitionReminderReturns, err
	}
	return ImportUnsupportedKind, "", nil
}

// importPendingChange queues one app-DB waiting change under its own operation ID (P6-u3). A record with a waiting
// change in the core already keeps it: the import runs before the core's own writes, so that one is the same change
// from an earlier try, or newer.
func importPendingChange(ctx context.Context, tx *sql.Tx, change PendingUserRecordChange) (string, error) {
	if !slices.Contains(ImportedPendingKinds, change.Kind) {
		return PendingUnsupportedKind, nil
	}
	if !pendingIdentifier(change.RecordID) || !pendingIdentifier(change.OperationID) ||
		(change.Payload != nil && !json.Valid(change.Payload)) {
		return PendingInvalid, nil
	}
	var other string
	switch err := tx.QueryRowContext(ctx, `SELECT kind || '/' || record_id FROM core_user_record_outbox WHERE operation_id = ?`,
		change.OperationID).Scan(&other); {
	case err == nil && other != change.Kind+"/"+change.RecordID:
		return PendingInvalid, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	var waiting bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_user_record_outbox WHERE kind = ? AND record_id = ?)`,
		change.Kind, change.RecordID).Scan(&waiting); err != nil {
		return "", err
	}
	if waiting {
		return PendingUnchanged, nil
	}
	// Its membership: from the record it carries, else the local copy (a delete), else the personal one's (#76).
	node, err := localRecordNode(ctx, tx, change.Kind, change.RecordID, change.Payload)
	if err != nil {
		return "", err
	}
	if err := queueUserRecordChange(ctx, tx, change.Kind, change.RecordID, change.OperationID, node, change.Payload); err != nil {
		return "", err
	}
	return PendingQueued, nil
}

// pendingIdentifier is the Node's record and operation ID form: [A-Za-z0-9._-]{1,128}, not . or .. (wire's bounds).
func pendingIdentifier(id string) bool {
	if id == "" || len(id) > 128 || id == "." || id == ".." {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// importSeen applies a reminder_seen.v1: the earlier seen time wins.
func importSeen(ctx context.Context, tx *sql.Tx, record UserRecord) (string, error) {
	job, seenAt, err := triage.DecodeReminderSeenRecord(record.Payload)
	if err != nil || job != record.RecordID {
		return ImportInvalid, nil
	}
	var seen sql.NullFloat64
	switch err := tx.QueryRowContext(ctx, `SELECT seen_at FROM core_reminder_returns WHERE job_id = ?`, job).Scan(&seen); {
	case errors.Is(err, sql.ErrNoRows):
		return ImportMissingReturn, nil
	case err != nil:
		return "", err
	case seen.Valid && seen.Float64 <= seenAt:
		return ImportUnchanged, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE core_reminder_returns SET seen_at = ? WHERE job_id = ?`, seenAt, job); err != nil {
		return "", err
	}
	return ImportImported, nil
}

// storedNewer reports whether the stored row's updated_at is at least updatedAt (no row: false).
func storedNewer(ctx context.Context, tx *sql.Tx, statement, key string, updatedAt float64) (bool, error) {
	var stored float64
	switch err := tx.QueryRowContext(ctx, statement, key).Scan(&stored); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	default:
		return stored >= updatedAt, nil
	}
}

func importOutcome(changed bool) string {
	if changed {
		return ImportImported
	}
	return ImportUnchanged
}
