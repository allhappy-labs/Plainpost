package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Labels and rule bookkeeping (P5-r3): the reads SQLiteMailStore+LabelReads, +AutoLabels, +UserRecordSync and
// +MailRuleSync made of the core's label, assignment, exclusion, Auto Done and rule tables, row for row
// (testdata/query-fixture-labels-expected.json pins that against Swift's own answers). The joins with app-DB tables
// (rules, rule runs, user-record bookkeeping) happen in Swift, over these rows (plan decision 6).

// Label is one mail_labels row (Swift MailLabelDefinition plus the synced flag).
type Label struct {
	ID                string
	Title             string
	NormalizedTitle   string
	Description       string
	SmartInboxEnabled bool
	AutoDone          bool
	ScopeAccountID    *string
	CreatedAt         float64
	UpdatedAt         float64
	Synced            bool
}

// LabelsQuery narrows Labels: ids (nil is every label), effectiveFor (a label for every account or for that one),
// and titleOrder (title, then id) instead of the catalog order (labels for every account first, then title, then id).
type LabelsQuery struct {
	IDs          []string
	EffectiveFor *string
	TitleOrder   bool
}

const labelColumns = `id, title, normalized_title, description, smart_inbox_enabled, auto_done, scope_account_id,
            created_at, updated_at, synced`

// Labels is Swift `mailLabels(effectiveFor:)`, `mailLabel(id:)` and the label reads of the label writes.
func (d *DB) Labels(ctx context.Context, q LabelsQuery) ([]Label, error) {
	b := &binder{}
	var where []string
	if q.IDs != nil {
		where = append(where, "id IN ("+b.list(q.IDs)+")")
	}
	if q.EffectiveFor != nil {
		where = append(where, "(scope_account_id IS NULL OR scope_account_id = "+b.bind(*q.EffectiveFor)+")")
	}
	statement := "SELECT " + labelColumns + " FROM mail_labels"
	if len(where) > 0 {
		statement += " WHERE " + strings.Join(where, " AND ")
	}
	if q.TitleOrder {
		statement += " ORDER BY title COLLATE NOCASE, id"
	} else {
		statement += " ORDER BY CASE WHEN scope_account_id IS NULL THEN 0 ELSE 1 END, title COLLATE NOCASE, id"
	}
	rows, err := d.query(ctx, statement, b.args...)
	if err != nil {
		return nil, fmt.Errorf("core store: labels: %w", err)
	}
	defer rows.Close()
	out := []Label{}
	for rows.Next() {
		var l Label
		var scope sql.NullString
		if err := rows.Scan(&l.ID, &l.Title, &l.NormalizedTitle, &l.Description, &l.SmartInboxEnabled, &l.AutoDone, &scope,
			&l.CreatedAt, &l.UpdatedAt, &l.Synced); err != nil {
			return nil, fmt.Errorf("core store: labels: %w", err)
		}
		l.ScopeAccountID = nullString(scope)
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: labels: %w", err)
	}
	return out, nil
}

// LabelAssignment is one message_label_assignments row.
type LabelAssignment struct {
	MessageID  string
	LabelID    string
	SourceKind string
	SourceID   string
	CreatedAt  float64
}

// LabelExclusion is one message_label_exclusions row.
type LabelExclusion struct {
	MessageID string
	LabelID   string
	CreatedAt float64
}

// LabelMessageAccount is the account a message's labels are scoped by (Swift `messageAccountID(database:messageID:)`:
// its first membership's account, Inbox first, else its own, else its thread's; each trimmed, empty as none).
type LabelMessageAccount struct {
	MessageID string
	AccountID *string
}

// LabelAssignmentsQuery narrows LabelAssignments; every filter given applies. RuleID reads only the rule's own
// assignments (and no exclusions).
type LabelAssignmentsQuery struct {
	MessageIDs []string
	LabelID    *string
	RuleID     *string
}

// LabelAssignmentRows are a query's assignments (by message, label, source kind, source), exclusions (by message,
// label) and, for MessageIDs, the stored messages' label accounts (by message).
type LabelAssignmentRows struct {
	Assignments []LabelAssignment
	Exclusions  []LabelExclusion
	Accounts    []LabelMessageAccount
}

// labelMessageAccountSQL is Swift `smartInboxMessageAccountExpression(messageAlias: "m")`.
const labelMessageAccountSQL = `COALESCE(
            (SELECT NULLIF(trim(mm.account_id), '') FROM mailbox_messages mm WHERE mm.message_id = m.id
             ORDER BY CASE WHEN mm.mailbox_path = 'INBOX' COLLATE NOCASE THEN 0 ELSE 1 END, mm.mailbox_path, mm.uid
             LIMIT 1),
            NULLIF(trim(m.account_id), ''),
            (SELECT NULLIF(trim(t.account_id), '') FROM threads t WHERE t.id = m.thread_id LIMIT 1)
        )`

// LabelAssignments is Swift `labelAssignments(for:)`, `labelExclusions(for:)`, `messageLabelActionSnapshot`'s rows and
// the assignment reads of the label and rule writes (`labelAssignmentExists`, `removeMailLabel`, `removeMailRule`,
// `writeMailRule`, `mergeMailLabel`, `rebuildEffectiveLabelProjection(labelID:)`).
func (d *DB) LabelAssignments(ctx context.Context, q LabelAssignmentsQuery) (LabelAssignmentRows, error) {
	out := LabelAssignmentRows{Assignments: []LabelAssignment{}, Exclusions: []LabelExclusion{}, Accounts: []LabelMessageAccount{}}
	chunks := [][]string{nil}
	if q.MessageIDs != nil {
		chunks = nil
		ids := firstOccurrences(q.MessageIDs)
		for start := 0; start < len(ids); start += splitIDChunk {
			chunks = append(chunks, ids[start:min(start+splitIDChunk, len(ids))])
		}
	}
	// One snapshot: the assignments, exclusions and accounts of every chunk agree.
	if err := d.readSnapshot(ctx, func(rq searchQuerier) error {
		for _, chunk := range chunks {
			if err := labelAssignmentChunk(ctx, rq, q, chunk, &out); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return LabelAssignmentRows{}, err
	}
	if len(chunks) > 1 {
		sort.Slice(out.Assignments, func(i, j int) bool {
			a, b := out.Assignments[i], out.Assignments[j]
			return a.MessageID+"\x00"+a.LabelID+"\x00"+a.SourceKind+"\x00"+a.SourceID <
				b.MessageID+"\x00"+b.LabelID+"\x00"+b.SourceKind+"\x00"+b.SourceID
		})
		sort.Slice(out.Exclusions, func(i, j int) bool {
			a, b := out.Exclusions[i], out.Exclusions[j]
			return a.MessageID+"\x00"+a.LabelID < b.MessageID+"\x00"+b.LabelID
		})
		sort.Slice(out.Accounts, func(i, j int) bool { return out.Accounts[i].MessageID < out.Accounts[j].MessageID })
	}
	return out, nil
}

func labelAssignmentChunk(ctx context.Context, rq searchQuerier, q LabelAssignmentsQuery, chunk []string, out *LabelAssignmentRows) error {
	b := &binder{}
	var where []string
	if chunk != nil {
		where = append(where, "message_id IN ("+b.list(chunk)+")")
	}
	if q.LabelID != nil {
		where = append(where, "label_id = "+b.bind(*q.LabelID))
	}
	if q.RuleID != nil {
		where = append(where, "source_kind = 'rule' AND source_id = "+b.bind(*q.RuleID))
	}
	rows, err := rq.QueryContext(ctx, `SELECT message_id, label_id, source_kind, source_id, created_at
            FROM message_label_assignments WHERE `+strings.Join(where, " AND ")+`
            ORDER BY message_id, label_id, source_kind, source_id`, b.args...)
	if err != nil {
		return fmt.Errorf("core store: label assignments: %w", err)
	}
	for rows.Next() {
		var a LabelAssignment
		if err := rows.Scan(&a.MessageID, &a.LabelID, &a.SourceKind, &a.SourceID, &a.CreatedAt); err != nil {
			rows.Close()
			return fmt.Errorf("core store: label assignments: %w", err)
		}
		out.Assignments = append(out.Assignments, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("core store: label assignments: %w", err)
	}
	if q.RuleID == nil {
		eb := &binder{}
		var conditions []string
		if chunk != nil {
			conditions = append(conditions, "message_id IN ("+eb.list(chunk)+")")
		}
		if q.LabelID != nil {
			conditions = append(conditions, "label_id = "+eb.bind(*q.LabelID))
		}
		rows, err := rq.QueryContext(ctx, `SELECT message_id, label_id, created_at FROM message_label_exclusions
            WHERE `+strings.Join(conditions, " AND ")+` ORDER BY message_id, label_id`, eb.args...)
		if err != nil {
			return fmt.Errorf("core store: label exclusions: %w", err)
		}
		for rows.Next() {
			var x LabelExclusion
			if err := rows.Scan(&x.MessageID, &x.LabelID, &x.CreatedAt); err != nil {
				rows.Close()
				return fmt.Errorf("core store: label exclusions: %w", err)
			}
			out.Exclusions = append(out.Exclusions, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("core store: label exclusions: %w", err)
		}
	}
	if chunk != nil {
		ab := &binder{}
		rows, err := rq.QueryContext(ctx, `SELECT m.id, `+labelMessageAccountSQL+` FROM messages m
            WHERE m.id IN (`+ab.list(chunk)+`) AND `+visible("m")+` ORDER BY m.id`, ab.args...)
		if err != nil {
			return fmt.Errorf("core store: label accounts: %w", err)
		}
		for rows.Next() {
			var a LabelMessageAccount
			var account sql.NullString
			if err := rows.Scan(&a.MessageID, &account); err != nil {
				rows.Close()
				return fmt.Errorf("core store: label accounts: %w", err)
			}
			a.AccountID = nullString(account)
			out.Accounts = append(out.Accounts, a)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("core store: label accounts: %w", err)
		}
	}
	return nil
}

// readSnapshot runs fn in one read transaction on one connection (searchSnapshot's), so a read of several
// statements sees one state of the file: the reader pool would hand each statement its own connection, and on the
// writer a commit could land between them.
func (d *DB) readSnapshot(ctx context.Context, fn func(q searchQuerier) error) error {
	return d.searchSnapshot(ctx, fn)
}

// LabelUsage is what the label sheets preview: the label's scope, how many messages carry it, and with
// scopeMessages how many live messages its scope covers (a Smart Inbox reclassification's size).
type LabelUsage struct {
	Found          bool
	ScopeAccountID *string
	Messages       int
	ScopeMessages  *int
}

// LabelUsage is Swift `previewMailLabelDeletion` and `previewMailLabelReclassification`'s counts.
func (d *DB) LabelUsage(ctx context.Context, labelID string, scopeMessages bool) (LabelUsage, error) {
	var usage LabelUsage
	// One snapshot: the label, its count and its scope's count agree.
	err := d.readSnapshot(ctx, func(q searchQuerier) error {
		usage = LabelUsage{}
		var scope sql.NullString
		switch err := q.QueryRowContext(ctx, `SELECT scope_account_id FROM mail_labels WHERE id = ?`, labelID).Scan(&scope); err {
		case nil:
		case sql.ErrNoRows:
			return nil
		default:
			return fmt.Errorf("core store: label usage: %w", err)
		}
		usage.Found = true
		usage.ScopeAccountID = nullString(scope)
		if err := q.QueryRowContext(ctx, `SELECT COUNT(DISTINCT message_id) FROM message_label_assignments WHERE label_id = ?`,
			labelID).Scan(&usage.Messages); err != nil {
			return fmt.Errorf("core store: label usage: %w", err)
		}
		if scopeMessages {
			var count int
			var err error
			if scope.Valid {
				err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages m WHERE `+liveRow("m")+` AND `+labelMessageAccountSQL+` = ?`,
					scope.String).Scan(&count)
			} else {
				err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE `+liveRow("")).Scan(&count)
			}
			if err != nil {
				return fmt.Errorf("core store: label usage: %w", err)
			}
			usage.ScopeMessages = &count
		}
		return nil
	})
	if err != nil {
		return LabelUsage{}, err
	}
	return usage, nil
}

// RuleAction is one mail_rule_message_actions row: a rule's action on a message, held until released.
type RuleAction struct {
	MessageID string
	AccountID string
	Action    string
	Released  bool
}

// RuleActions is Swift `hasMailRuleAction`, `hasActiveMailRuleHold` and `enqueueMailRuleActionsInCore`'s check: the
// messages' rule actions, by message and action.
func (d *DB) RuleActions(ctx context.Context, messageIDs []string) ([]RuleAction, error) {
	out := []RuleAction{}
	ids := firstOccurrences(messageIDs)
	for start := 0; start < len(ids); start += splitIDChunk {
		chunk := ids[start:min(start+splitIDChunk, len(ids))]
		b := &binder{}
		rows, err := d.query(ctx, `SELECT message_id, account_id, action, released_at IS NOT NULL
            FROM mail_rule_message_actions WHERE message_id IN (`+b.list(chunk)+`) ORDER BY message_id, action`, b.args...)
		if err != nil {
			return nil, fmt.Errorf("core store: rule actions: %w", err)
		}
		for rows.Next() {
			var a RuleAction
			if err := rows.Scan(&a.MessageID, &a.AccountID, &a.Action, &a.Released); err != nil {
				rows.Close()
				return nil, fmt.Errorf("core store: rule actions: %w", err)
			}
			out = append(out, a)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("core store: rule actions: %w", err)
		}
	}
	if len(ids) > splitIDChunk {
		sort.SliceStable(out, func(i, j int) bool {
			return out[i].MessageID+"\x00"+out[i].Action < out[j].MessageID+"\x00"+out[j].Action
		})
	}
	return out, nil
}

// StoredRuleRunItem is one mail_rule_run_items row.
type StoredRuleRunItem struct {
	Ordinal   int64
	MessageID string
	AccountID string
	Actions   []string
	JobIDs    []string
	State     string
}

// RuleRunJob is one of the core's jobs (core_mutations) a run item queued, and its state.
type RuleRunJob struct {
	ID    string
	State string
}

// RuleRunItems is Swift `mailRuleRun(id:)`'s and the run cancels' reads: the run's items in order (those in states,
// when given) and the state of every core job they queued that the core still has (by job ID).
func (d *DB) RuleRunItems(ctx context.Context, runID string, states []string) ([]StoredRuleRunItem, []RuleRunJob, error) {
	var items []StoredRuleRunItem
	var jobs []RuleRunJob
	// One snapshot: the items and the core jobs they queued agree.
	err := d.readSnapshot(ctx, func(q searchQuerier) error {
		b := &binder{}
		statement := `SELECT ordinal, message_id, account_id, actions_json, job_ids_json, state
            FROM mail_rule_run_items WHERE run_id = ` + b.bind(runID)
		if states != nil {
			statement += " AND state IN (" + b.list(states) + ")"
		}
		rows, err := q.QueryContext(ctx, statement+" ORDER BY ordinal", b.args...)
		if err != nil {
			return fmt.Errorf("core store: rule run items: %w", err)
		}
		items = []StoredRuleRunItem{}
		for rows.Next() {
			var item StoredRuleRunItem
			var actions, jobIDsJSON string
			if err := rows.Scan(&item.Ordinal, &item.MessageID, &item.AccountID, &actions, &jobIDsJSON, &item.State); err != nil {
				rows.Close()
				return fmt.Errorf("core store: rule run items: %w", err)
			}
			if err := json.Unmarshal([]byte(actions), &item.Actions); err != nil {
				rows.Close()
				return fmt.Errorf("core store: rule run items: actions of %s: %w", item.MessageID, err)
			}
			if err := json.Unmarshal([]byte(jobIDsJSON), &item.JobIDs); err != nil {
				rows.Close()
				return fmt.Errorf("core store: rule run items: jobs of %s: %w", item.MessageID, err)
			}
			if item.Actions == nil {
				item.Actions = []string{}
			}
			if item.JobIDs == nil {
				item.JobIDs = []string{}
			}
			items = append(items, item)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("core store: rule run items: %w", err)
		}
		var jobIDs []string
		for _, item := range items {
			jobIDs = append(jobIDs, item.JobIDs...)
		}
		jobIDs = firstOccurrences(jobIDs)
		jobs = []RuleRunJob{}
		for start := 0; start < len(jobIDs); start += splitIDChunk {
			chunk := jobIDs[start:min(start+splitIDChunk, len(jobIDs))]
			jb := &binder{}
			rows, err := q.QueryContext(ctx, `SELECT id, state FROM core_mutations WHERE id IN (`+jb.list(chunk)+`)`, jb.args...)
			if err != nil {
				return fmt.Errorf("core store: rule run jobs: %w", err)
			}
			for rows.Next() {
				var job RuleRunJob
				if err := rows.Scan(&job.ID, &job.State); err != nil {
					rows.Close()
					return fmt.Errorf("core store: rule run jobs: %w", err)
				}
				jobs = append(jobs, job)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("core store: rule run jobs: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].ID < jobs[j].ID })
	return items, jobs, nil
}

// RuleCandidate is a message a rule run over existing mail evaluates, with the account it runs in.
type RuleCandidate struct {
	AccountID string
	Message   store.MessageSummary
}

// RuleCandidateCursor is the last candidate of a page: the next starts after it.
type RuleCandidateCursor struct {
	SentAt float64
	ID     string
}

// ruleCandidateAccountSQL is the account a candidate runs in: its first membership's (Inbox first), else its own.
const ruleCandidateAccountSQL = `COALESCE(
                (SELECT mm.account_id FROM mailbox_messages mm
                 WHERE mm.message_id = m.id
                 ORDER BY CASE WHEN mm.mailbox_path = 'INBOX' COLLATE NOCASE THEN 0 ELSE 1 END,
                     mm.mailbox_path, mm.uid
                 LIMIT 1),
                m.account_id
            )`

// RuleCandidates is Swift `mailRuleCandidateMessages(accountID:)` a page at a time: the live messages with an
// account (that one, when given), oldest first (no date as 0, then id), after the cursor.
func (d *DB) RuleCandidates(ctx context.Context, accountID *string, after *RuleCandidateCursor, limit int) ([]RuleCandidate, error) {
	b := &binder{}
	where := liveRow("m") + " AND " + ruleCandidateAccountSQL + " IS NOT NULL"
	if accountID != nil {
		where += " AND " + ruleCandidateAccountSQL + " = " + b.bind(*accountID)
	}
	if after != nil {
		sentAt, id := b.bind(after.SentAt), b.bind(after.ID)
		where += " AND (COALESCE(m.sent_at, 0) > " + sentAt + " OR (COALESCE(m.sent_at, 0) = " + sentAt + " AND m.id > " + id + "))"
	}
	limitSQL := b.bind(limit)
	rows, err := d.query(ctx, `SELECT `+ruleCandidateAccountSQL+` AS rule_account_id, m.id
            FROM messages m WHERE `+where+`
            ORDER BY COALESCE(m.sent_at, 0), m.id LIMIT `+limitSQL, b.args...)
	if err != nil {
		return nil, fmt.Errorf("core store: rule candidates: %w", err)
	}
	var accounts, ids []string
	for rows.Next() {
		var account, id string
		if err := rows.Scan(&account, &id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("core store: rule candidates: %w", err)
		}
		accounts, ids = append(accounts, account), append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: rule candidates: %w", err)
	}
	out := make([]RuleCandidate, 0, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	// Swift's row has no List-Unsubscribe or conversation key column, so its summary has neither.
	summaries, err := d.querySummaries(ctx, false, `SELECT id, thread_id, from_email, from_display_name, subject, preview,
                `+bodyTextOf("messages.id")+`, `+bodyHTMLOf("messages.id")+`, smart_category, labels_json, is_seen, is_flagged, mailbox_path, is_deleted, sent_at,
                rfc_message_id, in_reply_to, references_json, reply_to_email, to_emails, cc_emails, NULL, NULL
            FROM messages WHERE id IN (`+placeholders(len(ids))+`) AND `+visible(""), toArgs(ids)...)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]store.MessageSummary, len(summaries))
	for _, s := range summaries {
		byID[s.ID] = s
	}
	for i, id := range ids {
		if s, ok := byID[id]; ok {
			out = append(out, RuleCandidate{AccountID: accounts[i], Message: s})
		}
	}
	return out, nil
}

// AutoDoneLogged is Swift `autoDoneLogged`: those of messageIDs auto-done before, in request order.
func (d *DB) AutoDoneLogged(ctx context.Context, messageIDs []string) ([]string, error) {
	logged := map[string]bool{}
	ids := firstOccurrences(messageIDs)
	for start := 0; start < len(ids); start += splitIDChunk {
		chunk := ids[start:min(start+splitIDChunk, len(ids))]
		b := &binder{}
		rows, err := d.query(ctx, `SELECT message_id FROM auto_done_log WHERE message_id IN (`+b.list(chunk)+`)`, b.args...)
		if err != nil {
			return nil, fmt.Errorf("core store: auto done log: %w", err)
		}
		found, err := scanStrings(rows)
		if err != nil {
			return nil, err
		}
		for _, id := range found {
			logged[id] = true
		}
	}
	out := []string{}
	for _, id := range ids {
		if logged[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// AutoDoneConversation is Swift `autoDoneConversationIsBlocked` and `autoDoneConversationKeys` for one
// conversation's messages: whether anything keeps them from Auto Done for labelID (the account wrote in it, a sender
// is pinned Always Important, one predates Auto Done on the label or had the label taken off), and what a saved
// reply draft names them by (their thread, or the message itself), sorted.
func (d *DB) AutoDoneConversation(ctx context.Context, tc TriageContext, labelID string, messageIDs []string) (bool, []string, error) {
	ids := firstOccurrences(messageIDs)
	if len(ids) == 0 {
		return false, []string{}, nil
	}
	tc, err := d.resolveTriage(ctx, tc)
	if err != nil {
		return false, nil, err
	}
	blocked := false
	keys := map[string]bool{}
	var important []string
	for _, o := range tc.Overrides {
		if o.Target == triage.ImportantID {
			important = append(important, o.Address)
		}
	}
	for start := 0; start < len(ids); start += splitIDChunk {
		chunk := ids[start:min(start+splitIDChunk, len(ids))]
		if !blocked {
			b := &binder{}
			t := newTriageSQL(b, tc)
			label := b.bind(labelID)
			list := b.list(chunk)
			var found bool
			if err := d.queryRow(ctx, `SELECT EXISTS(
                    SELECT 1 FROM messages m JOIN mail_labels l ON l.id = `+label+`
                    WHERE m.id IN (`+list+`) AND `+visible("m")+` AND (
                        (`+t.writtenIn()+`)
                        OR (`+t.pinned(important)+`)
                        OR COALESCE(m.sent_at, 0) < COALESCE(l.auto_done_since, 9e18)
                        OR EXISTS (
                            SELECT 1 FROM message_label_exclusions x WHERE x.message_id = m.id AND x.label_id = l.id
                        )
                    )
                )`, b.args...).Scan(&found); err != nil {
				return false, nil, fmt.Errorf("core store: auto done conversation: %w", err)
			}
			blocked = found
		}
		kb := &binder{}
		rows, err := d.query(ctx, `SELECT COALESCE(thread_id, id) FROM messages WHERE id IN (`+kb.list(chunk)+`) AND `+visible(""), kb.args...)
		if err != nil {
			return false, nil, fmt.Errorf("core store: auto done conversation: %w", err)
		}
		found, err := scanStrings(rows)
		if err != nil {
			return false, nil, err
		}
		for _, key := range found {
			keys[key] = true
		}
	}
	out := make([]string, 0, len(keys))
	for key := range keys {
		out = append(out, key)
	}
	sort.Strings(out)
	return blocked, out, nil
}

// MessagesInTrashOrSpam is Swift `messageIsInTrashOrSpam` for each of messageIDs: those stored whose every copy is
// in Trash or Junk (a message without memberships by its own path), in request order. A folder is Trash or Junk as
// MailMailboxFilter.isTrashOrJunk says, given the special use of the message's account's folder at that path and
// whether the account marks a folder \Trash.
func (d *DB) MessagesInTrashOrSpam(ctx context.Context, messageIDs []string) ([]string, error) {
	ids := firstOccurrences(messageIDs)
	type message struct {
		account *string
		path    string
		copies  []string
	}
	messages := map[string]*message{}
	accounts := map[string]bool{}
	for start := 0; start < len(ids); start += splitIDChunk {
		chunk := ids[start:min(start+splitIDChunk, len(ids))]
		b := &binder{}
		rows, err := d.query(ctx, `SELECT id, account_id, mailbox_path FROM messages WHERE id IN (`+b.list(chunk)+`) AND `+visible(""), b.args...)
		if err != nil {
			return nil, fmt.Errorf("core store: trash or spam: %w", err)
		}
		for rows.Next() {
			var id string
			var account sql.NullString
			var m message
			if err := rows.Scan(&id, &account, &m.path); err != nil {
				rows.Close()
				return nil, fmt.Errorf("core store: trash or spam: %w", err)
			}
			m.account = nullString(account)
			if m.account != nil {
				accounts[*m.account] = true
			}
			messages[id] = &m
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("core store: trash or spam: %w", err)
		}
		mb := &binder{}
		rows, err = d.query(ctx, `SELECT message_id, mailbox_path FROM mailbox_messages WHERE message_id IN (`+mb.list(chunk)+`) AND `+visible(""), mb.args...)
		if err != nil {
			return nil, fmt.Errorf("core store: trash or spam: %w", err)
		}
		for rows.Next() {
			var id, path string
			if err := rows.Scan(&id, &path); err != nil {
				rows.Close()
				return nil, fmt.Errorf("core store: trash or spam: %w", err)
			}
			if m := messages[id]; m != nil {
				m.copies = append(m.copies, path)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("core store: trash or spam: %w", err)
		}
	}
	type folders struct {
		specialUse  map[string]*string
		markedTrash bool
	}
	catalogs := map[string]*folders{}
	if len(accounts) > 0 {
		list := make([]string, 0, len(accounts))
		for account := range accounts {
			list = append(list, account)
		}
		b := &binder{}
		rows, err := d.query(ctx, `SELECT account_id, path, special_use FROM mailboxes WHERE account_id IN (`+b.list(list)+`)
            ORDER BY rowid`, b.args...)
		if err != nil {
			return nil, fmt.Errorf("core store: trash or spam: %w", err)
		}
		for rows.Next() {
			var account, path string
			var use sql.NullString
			if err := rows.Scan(&account, &path, &use); err != nil {
				rows.Close()
				return nil, fmt.Errorf("core store: trash or spam: %w", err)
			}
			catalog := catalogs[account]
			if catalog == nil {
				catalog = &folders{specialUse: map[string]*string{}}
				catalogs[account] = catalog
			}
			if _, seen := catalog.specialUse[path]; !seen {
				catalog.specialUse[path] = nullString(use)
			}
			if use.Valid && asciiEqualFold(use.String, `\Trash`) {
				catalog.markedTrash = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("core store: trash or spam: %w", err)
		}
	}
	out := []string{}
	for _, id := range ids {
		m := messages[id]
		if m == nil {
			continue
		}
		catalog := &folders{specialUse: map[string]*string{}}
		if m.account != nil && catalogs[*m.account] != nil {
			catalog = catalogs[*m.account]
		}
		trashOrJunk := func(path string) bool {
			use := ""
			if u := catalog.specialUse[path]; u != nil {
				use = *u
			}
			return IsTrashOrJunk(path, use, catalog.markedTrash)
		}
		copies := m.copies
		if len(copies) == 0 {
			copies = []string{m.path}
		}
		inside := true
		for _, path := range copies {
			if !trashOrJunk(path) {
				inside = false
				break
			}
		}
		if inside {
			out = append(out, id)
		}
	}
	return out, nil
}

// IsTrashOrJunk is MailMailboxFilter.isTrashOrJunk(_:specialUse:accountHasMarkedTrash:): Trash by special use, by
// TrashMailbox's names (unless the account marks a folder \Trash), Junk by special use, or a path naming junk or spam
// (or trash or deleted, unless the account marks a folder \Trash). specialUse "" is none.
func IsTrashOrJunk(path, specialUse string, accountHasMarkedTrash bool) bool {
	if strings.EqualFold(specialUse, `\Trash`) || strings.EqualFold(specialUse, `\Junk`) {
		return true
	}
	if !accountHasMarkedTrash {
		if _, named := TrashNameRank(path, specialUse); named {
			return true
		}
	}
	lowered := strings.ToLower(path)
	if strings.Contains(lowered, "junk") || strings.Contains(lowered, "spam") {
		return true
	}
	return !accountHasMarkedTrash && (strings.Contains(lowered, "trash") || strings.Contains(lowered, "deleted"))
}

// asciiEqualFold is SQLite's NOCASE comparison: ASCII letters only.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}
