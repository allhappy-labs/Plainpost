package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
)

// User records per membership (#76; team-foundations design §4.4 as built). Every record belongs to one membership,
// named by its Node:
//   - a record about an account belongs to the membership owning the account: a Node-backed account's source names
//     its Node; a Direct account is the person's own, so its records are the personal membership's;
//   - a record about no account (a split, a sender override, a rule for every account, a host record the host names
//     no account for) is the personal membership's: never a team Node's;
//   - a host record keeps the membership it came from or was sent to (core_user_record_remote), unless the host names
//     the account it is about.
//
// A pass against a Node sends only that Node's records and applies only the records that Node owns: a record a Node
// sends that belongs to another membership is remembered as seen and never applied, so nothing crosses from a team
// Node to the personal one or back. '' in core_user_record_outbox and core_user_record_repull is the personal
// membership's Node, whichever it is when the change goes.

// UserRecordNode is the Node a sync pass runs against: ID (lowercase) and Personal when it is the person's personal
// membership's Node, which also carries the records that belong to no Node-backed account.
type UserRecordNode struct {
	ID       string
	Personal bool
}

// owns reports whether a record of owner (” : the personal membership) is n's.
func (n UserRecordNode) owns(owner string) bool { return owner == n.ID || (owner == "" && n.Personal) }

// accountNode is the Node of the membership owning accountID: its source's Node when Node-backed, ” (the personal
// membership) when Direct; false when the account isn't on this device.
func accountNode(ctx context.Context, q queryer, accountID string) (string, bool, error) {
	var node sql.NullString
	switch err := q.QueryRowContext(ctx, `SELECT node_id FROM account_mail_sources WHERE account_id = ?`, accountID).Scan(&node); {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, err
	}
	return strings.ToLower(node.String), true, nil
}

// coreRecordNode is the Node of the membership a core kind's record belongs to: from payload, or from the local copy
// when payload is nil (a delete, a tombstone). false: it can't be told yet (its account, label or return isn't here).
func coreRecordNode(ctx context.Context, q queryer, kind, recordID string, payload []byte) (string, bool, error) {
	ruleNode := func(scope sql.NullString) (string, bool, error) {
		if !scope.Valid || scope.String == "" {
			return "", true, nil
		}
		return accountNode(ctx, q, scope.String)
	}
	localRule := func(id string) (string, bool, error) {
		var scope sql.NullString
		switch err := q.QueryRowContext(ctx, `SELECT scope_account_id FROM core_mail_rules WHERE id = ?`, id).Scan(&scope); {
		case errors.Is(err, sql.ErrNoRows):
			return "", false, nil
		case err != nil:
			return "", false, err
		}
		return ruleNode(scope)
	}
	returnNode := func(job string) (string, bool, error) {
		var account string
		switch err := q.QueryRowContext(ctx, `SELECT account_id FROM core_reminder_returns WHERE job_id = ?`, job).Scan(&account); {
		case errors.Is(err, sql.ErrNoRows):
			return "", false, nil
		case err != nil:
			return "", false, err
		}
		return accountNode(ctx, q, account)
	}
	switch kind {
	case rules.RecordKind:
		if payload == nil {
			return localRule(recordID)
		}
		rule, err := rules.DecodeRecord(payload)
		if err != nil {
			return "", false, nil
		}
		if rule.Scope.Type != "account" {
			return "", true, nil
		}
		return ruleNode(sql.NullString{String: rule.Scope.AccountID, Valid: true})
	case rules.StatusRecordKind:
		return localRule(recordID)
	case triage.SplitRecordKind:
		label, ok := strings.CutPrefix(recordID, "label.")
		if !ok {
			return "", true, nil
		}
		var scope sql.NullString
		switch err := q.QueryRowContext(ctx, `SELECT scope_account_id FROM mail_labels WHERE id = ?`, label).Scan(&scope); {
		case errors.Is(err, sql.ErrNoRows):
			return "", false, nil
		case err != nil:
			return "", false, err
		}
		return ruleNode(scope)
	case triage.OverrideRecordKind:
		return "", true, nil
	case triage.ReminderReturnRecordKind:
		if payload == nil {
			return returnNode(recordID)
		}
		value, err := triage.DecodeReminderReturnRecord(payload)
		if err != nil {
			return "", false, nil
		}
		var node sql.NullString
		switch err := q.QueryRowContext(ctx, `SELECT node_id FROM account_mail_sources WHERE logical_mailbox_id = ?
            ORDER BY account_id LIMIT 1`, value.MailboxID).Scan(&node); {
		case errors.Is(err, sql.ErrNoRows):
			return "", false, nil
		case err != nil:
			return "", false, err
		}
		return strings.ToLower(node.String), true, nil
	case triage.ReminderSeenRecordKind:
		return returnNode(recordID)
	case triage.AutoDoneRecordKind:
		return autoDoneRecordNode(ctx, q, payload)
	}
	return "", false, nil
}

// localRecordNode is coreRecordNode for a record changed here. One whose membership can't be told (a rule for an
// account not on this device) belongs to the Node that sent it (core_user_record_remote), else to the personal
// membership.
func localRecordNode(ctx context.Context, q queryer, kind, recordID string, payload []byte) (string, error) {
	node, known, err := coreRecordNode(ctx, q, kind, recordID, payload)
	if err != nil || known {
		return node, err
	}
	var sent string
	switch err := q.QueryRowContext(ctx, `SELECT node_id FROM core_user_record_remote WHERE kind = ? AND record_id = ? AND node_id <> ''
        ORDER BY revision DESC, node_id LIMIT 1`, kind, recordID).Scan(&sent); {
	case err == nil:
		return sent, nil
	case !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	return "", nil
}

// hostRecordNode is the Node of the membership a host kind's record belongs to: the account's, when the host names
// one (an account not here: the personal membership); else the Node the record came from or was sent to
// (core_user_record_remote, then a waiting change); else the personal membership (”).
func hostRecordNode(ctx context.Context, q queryer, kind, recordID, accountID string) (string, error) {
	if accountID != "" {
		node, _, err := accountNode(ctx, q, accountID)
		return node, err
	}
	var node string
	switch err := q.QueryRowContext(ctx, `SELECT node_id FROM core_user_record_remote WHERE kind = ? AND record_id = ? AND node_id <> ''
        ORDER BY node_id LIMIT 1`, kind, recordID).Scan(&node); {
	case err == nil:
		return node, nil
	case !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	switch err := q.QueryRowContext(ctx, `SELECT node_id FROM core_user_record_outbox WHERE kind = ? AND record_id = ?`, kind, recordID).Scan(&node); {
	case err == nil:
		return node, nil
	case !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	return "", nil
}

// hostRecordElsewhere reports whether a host record pulled from n belongs to another membership: another Node sent it
// first, or a change of it waits for another Node.
func hostRecordElsewhere(ctx context.Context, q queryer, n UserRecordNode, kind, recordID string) (bool, error) {
	var other bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_user_record_remote
        WHERE kind = ? AND record_id = ? AND node_id <> '' AND node_id <> ?)`, kind, recordID, n.ID).Scan(&other); err != nil || other {
		return other, err
	}
	var waiting sql.NullString
	switch err := q.QueryRowContext(ctx, `SELECT node_id FROM core_user_record_outbox WHERE kind = ? AND record_id = ?`, kind, recordID).Scan(&waiting); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	}
	return !n.owns(waiting.String), nil
}

// ForgetUnscopedUserRecordRemoteState drops the Node state a carried-over file holds without its Node (node_id ”,
// from before schema 31): the remote rows and the rule statuses. The sync then starts every Node over (pull from 0,
// first upload of what it lacks), so each row it writes again names its Node.
func (d *DB) ForgetUnscopedUserRecordRemoteState(ctx context.Context) error {
	return d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM core_user_record_remote WHERE node_id = ''`); err != nil {
			return err
		}
		did, err := execChanged(ctx, tx, `DELETE FROM core_mail_rule_status WHERE node_id = ''`)
		if err != nil || !did {
			return err
		}
		_, err = logDefinitions(ctx, tx, map[string]bool{DefinitionMailRuleStatuses: true})
		return err
	})
}

// ReleaseUserRecordsOfNode removes, in one transaction, a released membership's user records from this device (#76):
// its Node's side (remote rows, rule statuses, re-pulls) always. A team membership (team) also takes its records:
// the core kinds' local copies it owns (rules of its accounts, its labels' splits, its accounts' returns), its waiting
// changes, and every host record it sent or was sent, which the host hears as tombstones in its inbox; nothing is
// sent to any Node. A personal membership's records stay, as the person's: its waiting changes go to the next personal
// membership's Node (”), its rules and returns stay with the accounts that leave its Node. The Node's conversation
// objects (schema 23, conversation-state design §5.1) go with it: the cache of the objects it let the device read and
// their cursors always; its unsent object writes when the membership is a team's (they belong to its logical
// mailboxes, which no other Node serves), else they stay queued under the released Node, for this device joining the
// same Node again (owner decision 2026-11-21; conversation_object_outbox.go: never sent to another Node, dropped when
// that Node's records are erased). Run before the Node's accounts are released, while their sources still name it.
// True when anything changed.
func (d *DB) ReleaseUserRecordsOfNode(ctx context.Context, nodeID string, team bool) (bool, error) {
	node := strings.ToLower(nodeID)
	if node == "" {
		return false, nil
	}
	changed := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		changed = false
		exec := func(statement string, args ...any) error {
			did, err := execChanged(ctx, tx, statement, args...)
			changed = changed || did
			return err
		}
		families := map[string]bool{}
		// An existing-mail request is about that Node's mail (#82): it never goes to another Node.
		if err := exec(`DELETE FROM core_user_record_outbox WHERE kind = ? AND node_id = ?`, rules.ApplyRecordKind, node); err != nil {
			return err
		}
		if team {
			if err := releaseTeamRecords(ctx, tx, node, families); err != nil {
				return err
			}
			if err := exec(`DELETE FROM core_user_record_outbox WHERE node_id = ?`, node); err != nil {
				return err
			}
		} else if err := exec(`UPDATE core_user_record_outbox SET node_id = '' WHERE node_id = ?`, node); err != nil {
			return err
		}
		statuses, err := execChanged(ctx, tx, `DELETE FROM core_mail_rule_status WHERE node_id = ?`, node)
		if err != nil {
			return err
		}
		if statuses {
			families[DefinitionMailRuleStatuses] = true
		}
		if team {
			if err := exec(`DELETE FROM core_conversation_object_outbox WHERE node_id <> '' AND lower(node_id) = ?`, node); err != nil {
				return err
			}
		}
		for _, statement := range []string{
			`DELETE FROM core_user_record_remote WHERE node_id = ?`,
			`DELETE FROM core_user_record_repull WHERE node_id = ?`,
			`DELETE FROM core_conversation_objects WHERE lower(node_id) = ?`,
			`DELETE FROM core_conversation_object_sync WHERE lower(node_id) = ?`,
		} {
			if err := exec(statement, node); err != nil {
				return err
			}
		}
		changed = changed || len(families) > 0
		_, err = logDefinitions(ctx, tx, families)
		return err
	})
	return changed, err
}

// releaseTeamRecords deletes the local copies a team membership's Node owns and tells the host of its records.
func releaseTeamRecords(ctx context.Context, tx *sql.Tx, node string, families map[string]bool) error {
	ids := func(statement string, args ...any) ([]string, error) {
		var out []string
		err := eachRow(ctx, tx, statement, args, func(rows *sql.Rows) error {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out = append(out, id)
			return nil
		})
		return out, err
	}
	nodeAccounts := `SELECT account_id FROM account_mail_sources WHERE node_id = ?`
	ruleIDs, err := ids(`SELECT id FROM core_mail_rules WHERE scope_account_id IN (`+nodeAccounts+`) ORDER BY id`, node)
	if err != nil {
		return err
	}
	labelSplits, err := ids(`SELECT 'label.' || id FROM mail_labels WHERE scope_account_id IN (`+nodeAccounts+`) ORDER BY id`, node)
	if err != nil {
		return err
	}
	returnIDs, err := ids(`SELECT job_id FROM core_reminder_returns WHERE account_id IN (`+nodeAccounts+`) ORDER BY job_id`, node)
	if err != nil {
		return err
	}
	for _, group := range []struct {
		kind, family string
		ids          []string
		statements   []string
	}{
		{rules.RecordKind, DefinitionMailRules, ruleIDs, []string{`DELETE FROM core_mail_rule_status WHERE rule_id = ?`, `DELETE FROM core_mail_rules WHERE id = ?`}},
		{triage.SplitRecordKind, DefinitionInboxSplits, labelSplits, []string{`DELETE FROM core_inbox_splits WHERE id = ?`}},
		{triage.ReminderReturnRecordKind, DefinitionReminderReturns, returnIDs, []string{
			`DELETE FROM core_reminder_return_messages WHERE job_id = ?`, `DELETE FROM core_reminder_returns WHERE job_id = ?`}},
	} {
		for _, id := range group.ids {
			for _, statement := range group.statements {
				did, err := execChanged(ctx, tx, statement, id)
				if err != nil {
					return err
				}
				if did {
					families[group.family] = true
				}
			}
			kinds := []string{group.kind}
			if group.kind == rules.RecordKind {
				kinds = append(kinds, rules.StatusRecordKind)
			}
			if group.kind == triage.ReminderReturnRecordKind {
				kinds = append(kinds, triage.ReminderSeenRecordKind)
			}
			for _, kind := range kinds {
				if _, err := tx.ExecContext(ctx, `DELETE FROM core_user_record_outbox WHERE kind = ? AND record_id = ?`, kind, id); err != nil {
					return err
				}
			}
		}
	}
	// The host's records: those this Node sent and those waiting for it. The host hasn't read the unread ones and won't.
	type hostRecord struct{ kind, id string }
	var hosted []hostRecord
	if err := eachRow(ctx, tx, `SELECT kind, record_id FROM core_user_record_remote WHERE node_id = ? AND kind IN
            (SELECT kind FROM core_user_record_kinds WHERE host = 1)
        UNION SELECT kind, record_id FROM core_user_record_outbox WHERE node_id = ? AND kind IN
            (SELECT kind FROM core_user_record_kinds WHERE host = 1)
        ORDER BY 1, 2`, []any{node, node}, func(rows *sql.Rows) error {
		var r hostRecord
		if err := rows.Scan(&r.kind, &r.id); err != nil {
			return err
		}
		hosted = append(hosted, r)
		return nil
	}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM core_user_record_inbox WHERE node_id = ? AND entry = 'record'`, node); err != nil {
		return err
	}
	byKind := map[string][]HostUserRecordEntry{}
	var kinds []string
	for _, r := range hosted {
		if byKind[r.kind] == nil {
			kinds = append(kinds, r.kind)
		}
		byKind[r.kind] = append(byKind[r.kind], HostUserRecordEntry{Entry: UserRecordEntryRecord, RecordID: r.id,
			Revision: releasedRevision, Deleted: true, NodeID: node})
	}
	for _, kind := range kinds {
		if err := appendHostEntries(ctx, tx, kind, byKind[kind], nil); err != nil {
			return err
		}
	}
	return nil
}

// releasedRevision is the revision of the tombstone a released team membership's host record is delivered as: past
// any the Node gave, so the host's skip of revisions it applied never keeps the record.
const releasedRevision = 1<<53 - 1
