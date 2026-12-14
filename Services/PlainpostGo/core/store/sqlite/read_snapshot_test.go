//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// commitBeforeStatement makes the reader's trace commit script through the writer just before the reader's nth
// statement whose text contains marker: a write landing between the statements of one read. The trace runs before
// a statement executes, so with the read in one snapshot (begun by its first statement) the later statements still
// see the file as it was.
func commitBeforeStatement(t *testing.T, reader, writer *DB, marker string, nth int, script string) {
	t.Helper()
	seen := 0
	reader.trace = func(query string, _ []any) {
		if !strings.Contains(query, marker) {
			return
		}
		if seen++; seen == nth {
			if err := writer.ExecScript(context.Background(), script); err != nil {
				t.Errorf("the write between statements: %v", err)
			}
		}
	}
	t.Cleanup(func() { reader.trace = nil })
}

// TestMultiStatementReadsSeeOneSnapshot: SyncStatus, LabelUsage, LabelAssignments and RuleRunItems each read several
// statements; a commit between them doesn't show in the later ones.
func TestMultiStatementReadsSeeOneSnapshot(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	dir := t.TempDir()
	writer := openStore(t, dir, store.Writer)
	if err := writer.ExecScript(ctx, `
        INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category) VALUES
            ('m1', 'acc', 'a@example.com', 'One', '', 'personal'),
            ('m2', 'acc', 'a@example.com', 'Two', '', 'personal');
        INSERT INTO mailbox_sync_state (account_id, mailbox_path, updated_at) VALUES ('acc', 'INBOX', 1);
        INSERT INTO mail_labels (id, title, normalized_title, created_at, updated_at) VALUES ('L', 'Travel', 'travel', 0, 0);
        INSERT INTO message_label_assignments (message_id, label_id, source_kind, created_at) VALUES ('m1', 'L', 'user', 0);`); err != nil {
		t.Fatal(err)
	}
	reader := openStore(t, dir, store.Reader)

	t.Run("SyncStatus", func(t *testing.T) {
		commitBeforeStatement(t, reader, writer, "FROM account_mail_sources", 1,
			`INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc', 'direct', 1, 99)`)
		states, err := reader.SyncStatus(ctx, []string{"acc"})
		if err != nil || len(states) != 1 || len(states[0].Mailboxes) != 1 {
			t.Fatalf("SyncStatus = %+v, %v", states, err)
		}
		if states[0].SourceChangedAt != nil {
			t.Fatalf("the source committed after the mailboxes were read shows: %v", *states[0].SourceChangedAt)
		}
	})
	t.Run("LabelUsage", func(t *testing.T) {
		commitBeforeStatement(t, reader, writer, "FROM message_label_assignments", 1,
			`INSERT INTO message_label_assignments (message_id, label_id, source_kind, created_at) VALUES ('m2', 'L', 'user', 0)`)
		usage, err := reader.LabelUsage(ctx, "L", false)
		if err != nil || !usage.Found || usage.Messages != 1 {
			t.Fatalf("LabelUsage = %+v, %v; want the one message the label had when it was read", usage, err)
		}
	})
	t.Run("LabelAssignments", func(t *testing.T) {
		commitBeforeStatement(t, reader, writer, "FROM message_label_exclusions", 1,
			`DELETE FROM messages WHERE id = 'm1'`)
		rows, err := reader.LabelAssignments(ctx, LabelAssignmentsQuery{MessageIDs: []string{"m1", "m2"}})
		if err != nil || len(rows.Assignments) != 2 || len(rows.Accounts) != 2 {
			t.Fatalf("LabelAssignments = %+v, %v; want both assignments and both messages' accounts", rows, err)
		}
	})
	t.Run("RuleRunItems", func(t *testing.T) {
		if err := writer.ExecScript(ctx, `
            INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category) VALUES
                ('r1', 'acc', 'a@example.com', 'Rule', '', 'personal');
            INSERT INTO mail_rule_run_items (run_id, ordinal, message_id, account_id, actions_json, job_ids_json, state,
                owner_account_id, ownership_kind) VALUES ('run', 0, 'r1', 'acc', '["skipInbox"]', '["job"]', 'queued', 'acc', 'account');
            INSERT INTO core_mutations (id, kind, account_id, message_id, idempotency_key, payload_json, state,
                available_at, created_at, updated_at) VALUES ('job', 'ruleMove', 'acc', 'r1', 'k', '{}', 'running', 0, 0, 0);`); err != nil {
			t.Fatal(err)
		}
		commitBeforeStatement(t, reader, writer, "FROM core_mutations", 1,
			`UPDATE core_mutations SET state = 'completed' WHERE id = 'job'; UPDATE mail_rule_run_items SET state = 'completed'`)
		items, jobs, err := reader.RuleRunItems(ctx, "run", nil)
		if err != nil || len(items) != 1 || len(jobs) != 1 {
			t.Fatalf("RuleRunItems = %+v, %+v, %v", items, jobs, err)
		}
		if items[0].State != "queued" || jobs[0].State != "running" {
			t.Fatalf("item %q with job %q: want the queued item with its running job", items[0].State, jobs[0].State)
		}
	})
}
