package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The deterministic triage reads beside the split tabs (P5-T1): unknown-category mail for the Mac's new-mail alerts
// and Auto Done's candidates, each the port of its Swift query with the context's definitions bound.

// UnknownCategoryMessages is Swift `unknownCategoryMessageIDs`: those of messageIDs whose stored rule category reads
// as unknown (a value this build doesn't know included) and whose sender isn't pinned to Important or to a split of
// the context, in request order. A message not stored is left out.
func (d *DB) UnknownCategoryMessages(ctx context.Context, tc TriageContext, messageIDs []string) ([]string, error) {
	tc, err := d.resolveTriage(ctx, tc)
	if err != nil {
		return nil, err
	}
	live := map[string]bool{triage.ImportantID: true}
	for _, s := range triage.NewPlan(tc.Splits, nil).Splits { // the readable splits
		live[s.ID] = true
	}
	var pins []string
	for _, o := range tc.Overrides {
		if live[o.Target] {
			pins = append(pins, o.Address)
		}
	}
	type fact struct {
		unknown, pinned bool
	}
	facts := map[string]fact{}
	ids := firstOccurrences(messageIDs)
	for start := 0; start < len(ids); start += splitIDChunk {
		chunk := ids[start:min(start+splitIDChunk, len(ids))]
		b := &binder{}
		t := newTriageSQL(b, tc)
		rows, err := d.query(ctx, `SELECT m.id, m.smart_category, `+t.pinned(pins)+` AS pinned
            FROM messages m WHERE m.id IN (`+b.list(chunk)+`) AND `+visible("m"), b.args...)
		if err != nil {
			return nil, fmt.Errorf("core store: unknown categories: %w", err)
		}
		for rows.Next() {
			var id string
			var category sql.NullString
			var pinned bool
			if err := rows.Scan(&id, &category, &pinned); err != nil {
				rows.Close()
				return nil, fmt.Errorf("core store: unknown categories: %w", err)
			}
			facts[id] = fact{unknown: triage.KnownCategory(category.String) == triage.CategoryUnknown, pinned: pinned}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("core store: unknown categories: %w", err)
		}
	}
	out := []string{}
	for _, id := range messageIDs { // Swift answers per request entry, duplicates included
		if f, ok := facts[id]; ok && f.unknown && !f.pinned {
			out = append(out, id)
		}
	}
	return out, nil
}

// AutoDoneCandidate is a message Auto Done should act on, with the label that makes it one.
type AutoDoneCandidate struct {
	MessageID string
	AccountID string
	LabelID   string
}

// AutoDoneCandidates is Swift `autoDoneCandidates(limit:accountIDs:)`: Inbox messages, newest first, that a Smart
// Inbox label with Auto Done labelled after Auto Done was turned on, and:
//   - they haven't been auto-done before, and the user didn't take the label off;
//   - their conversation isn't one the account wrote in, or one moved back from Done;
//   - their sender isn't pinned Always Important.
//
// accounts nil is every account; an empty list is none.
func (d *DB) AutoDoneCandidates(ctx context.Context, tc TriageContext, limit int, accounts []string) ([]AutoDoneCandidate, error) {
	var enabled bool
	if err := d.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM mail_labels WHERE auto_done = 1)`).Scan(&enabled); err != nil {
		return nil, fmt.Errorf("core store: auto done: %w", err)
	}
	if !enabled || (accounts != nil && len(accounts) == 0) {
		return []AutoDoneCandidate{}, nil
	}
	tc, err := d.resolveTriage(ctx, tc)
	if err != nil {
		return nil, err
	}
	b := &binder{}
	t := newTriageSQL(b, tc)
	inbox, err := d.inboxFilter(ctx, b, store.AllAccounts(), "")
	if err != nil {
		return nil, err
	}
	accountSQL := ""
	if accounts != nil {
		accountSQL = "AND m.account_id IN (" + b.list(accounts) + ")"
	}
	var important []string
	for _, o := range tc.Overrides {
		if o.Target == triage.ImportantID {
			important = append(important, o.Address)
		}
	}
	statement := `SELECT m.id AS message_id, COALESCE(m.account_id, '') AS account_id, MIN(a.label_id) AS label_id
            FROM messages m
            JOIN message_label_assignments a ON a.message_id = m.id AND a.source_kind = 'smartInbox'
            JOIN mail_labels l ON l.id = a.label_id AND l.auto_done = 1 AND m.sent_at >= l.auto_done_since
            ` + inbox + `
              AND ` + liveRow("m") + ` ` + accountSQL + `
              AND NOT EXISTS (SELECT 1 FROM auto_done_log d WHERE d.message_id = m.id)
              AND NOT EXISTS (
                  SELECT 1 FROM message_label_exclusions x
                  WHERE x.message_id = m.id AND x.label_id = a.label_id
              )
              AND NOT (` + t.writtenIn() + `)
              AND NOT (` + t.pinned(important) + `)
              AND NOT (m.thread_id IS NOT NULL AND EXISTS (
                  SELECT 1 FROM auto_done_log d JOIN messages s ON s.id = d.message_id
                  WHERE s.thread_id = m.thread_id AND s.account_id IS m.account_id AND ` + liveRow("s") + `
                    AND (EXISTS (
                            SELECT 1 FROM mailbox_messages mm
                            WHERE mm.message_id = s.id AND mm.mailbox_path = 'INBOX' COLLATE NOCASE
                         )
                         OR (s.mailbox_path = 'INBOX' COLLATE NOCASE
                             AND NOT EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = s.id)))
              ))
            GROUP BY m.id
            ORDER BY m.sent_at DESC, m.id DESC
            LIMIT ` + b.bind(limit)
	rows, err := d.query(ctx, statement, b.args...)
	if err != nil {
		return nil, fmt.Errorf("core store: auto done: %w", err)
	}
	defer rows.Close()
	out := []AutoDoneCandidate{}
	for rows.Next() {
		var c AutoDoneCandidate
		if err := rows.Scan(&c.MessageID, &c.AccountID, &c.LabelID); err != nil {
			return nil, fmt.Errorf("core store: auto done: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: auto done: %w", err)
	}
	return out, nil
}

// SplitQueryPlans are the query plans of the tab counts and a tab's first page (Swift `inboxSplitQueryPlans`), for
// the index tests.
func (d *DB) SplitQueryPlans(ctx context.Context, tc TriageContext, split string) (counts, list string, err error) {
	if tc, err = d.resolveTriage(ctx, tc); err != nil {
		return "", "", err
	}
	explain := func(statement string, args []any) (string, error) {
		rows, err := d.query(ctx, "EXPLAIN QUERY PLAN "+statement, args...)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				return "", err
			}
			lines = append(lines, detail)
		}
		return strings.Join(lines, "\n"), rows.Err()
	}
	b := &binder{}
	statement, err := d.splitCountStatement(ctx, newTriageSQL(b, tc), store.AllAccounts(), "", SplitCountOverlay{})
	if err != nil {
		return "", "", err
	}
	if counts, err = explain(statement, b.args); err != nil {
		return "", "", err
	}
	page, args, err := d.splitPageStatement(ctx, SplitQuery{Triage: tc, Accounts: store.AllAccounts(), SplitID: split, Limit: 200})
	if err != nil {
		return "", "", err
	}
	list, err = explain(page, args)
	return counts, list, err
}
