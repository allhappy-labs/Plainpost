//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// appSchemaFixture is a dump of a freshly migrated Swift app DB (v108). Regenerate it with the one-liner in its
// header (Tests/PlainpostDBTests/CoreStoreSchemaFixtureTests.swift).
const appSchemaFixture = "testdata/app-schema.sql"

// strippedForeignKeys are the only foreign keys of moved tables the core drops: they point at tables that stay
// in the app DB (decision 3). Key: "table → referenced table".
var strippedForeignKeys = map[string]bool{
	"account_mail_sources → accounts":          true,
	"account_sync_readiness → accounts":        true,
	"mail_labels → accounts":                   true,
	"mail_confirmed_changes → accounts":        true,
	"node_mirror_account_bootstrap → accounts": true,
	"node_mirror_message_links → accounts":     true,
	"node_mirror_unread_counts → accounts":     true,
	"mail_intent_journal → accounts":           true,
	"mail_intent_batch_operations → accounts":  true,
	"node_send_intents → accounts":             true,
	"direct_send_intents → accounts":           true,
	"mail_rule_run_items → mail_rule_runs":     true,
}

// triggersLeftInApp are app-DB triggers on moved tables that write Swift-owned tables; decision 9 replaces them
// with change kinds, so the core doesn't carry them.
var triggersLeftInApp = map[string]bool{
	"auto_drafts_message_deleted":                true,
	"auto_drafts_message_rethreaded":             true,
	"auto_drafts_newer_message":                  true,
	"auto_drafts_user_draft":                     true,
	"message_translations_delete_on_soft_delete": true,
}

// coreOnlyIndexes are indexes the core adds to moved tables for its read queries (query_*.go); the app DB
// doesn't have them. Key: index name → table.
var coreOnlyIndexes = map[string]string{
	"mailbox_messages_path_account":     "mailbox_messages",
	"messages_flagged_page":             "messages",
	"messages_account_parent_rfc":       "messages",
	"messages_account_provider_thread":  "messages",
	"messages_account_provider_header":  "messages",
	"messages_account_conversation_key": "messages",
	// The auxiliary indexes (auxiliary.go).
	"messages_account_unread": "messages",
	"threads_account":         "threads",
}

// coreOnlyColumns are the column definitions the core appends to a moved table (phase 5, decision 10): the app DB
// doesn't have them, ImportPending copies by the app DB's columns, so they are compared without them. Key: table.
var coreOnlyColumns = map[string]string{
	"messages":            messagesCoreOnlyColumns,
	"mail_intent_journal": mailIntentJournalCoreOnlyColumns,
	"drafts":              draftsCoreOnlyColumns,
	"auto_done_log":       autoDoneLogCoreOnlyColumns,
}

// coreOnlyColumnNames are the names of coreOnlyColumns' columns, by table.
var coreOnlyColumnNames = map[string][]string{
	"messages":            {"provider_thread_id", "header_thread_id", "auto_submitted", "conversation_key", "parent_rfc_message_id"},
	"mail_intent_journal": {"not_before", "actor", "withdrawal"},
	"drafts":              {"revision", "base_revision", "editor_principal", "editor_device"},
	"auto_done_log":       {"reason"},
}

// movedOutColumns are the columns of a moved table the core keeps in a table of its own, and movedOutTables those
// tables. Schema 25 (ST-8): a message's bodies are in message_bodies, so a messages row is not as fat as its mail.
// The app DB's table is compared with the columns dropped from it, which is what the core's is.
var (
	movedOutColumns = map[string][]string{"messages": {"body_html", "body_text"}}
	movedOutTables  = []string{"message_bodies"}
)

func TestSchemaMatchesMigratedAppDB(t *testing.T) {
	core := openStore(t, t.TempDir(), store.Writer).db
	app := loadAppSchema(t)
	ctx := context.Background()
	for table, columns := range movedOutColumns {
		for _, column := range columns {
			if _, err := app.ExecContext(ctx, "ALTER TABLE "+table+" DROP COLUMN "+column); err != nil {
				t.Fatalf("the app DB's %s has no %s to move out: %v", table, column, err)
			}
		}
	}

	moved := movedTables()
	if dup := duplicates(moved); len(dup) > 0 {
		t.Fatalf("movedTables lists %v twice", dup)
	}
	usedStripped := map[string]bool{}
	usedCoreOnly := map[string]bool{}
	for _, table := range moved {
		t.Run(table, func(t *testing.T) {
			appSQL := objectSQL(t, app, "table", table)
			coreSQL := objectSQL(t, core, "table", table)
			if appSQL == "" {
				t.Fatalf("the app DB has no table %s", table)
			}
			if coreSQL == "" {
				t.Fatalf("the core has no table %s", table)
			}
			// The text minus foreign keys: column definitions, CHECKs, table constraints, virtual-table arguments.
			if extra, ok := coreOnlyColumns[table]; ok {
				stripped := strings.Replace(normalize(coreSQL), normalize(extra), "", 1)
				if stripped == normalize(coreSQL) {
					t.Errorf("coreOnlyColumns lists columns of %s that its SQL doesn't end with", table)
				}
				coreSQL = stripped
			}
			if a, c := withoutForeignKeys(appSQL), withoutForeignKeys(coreSQL); a != c {
				t.Errorf("table SQL (foreign keys aside) differs:\napp:  %s\ncore: %s", a, c)
			}
			coreColumns := pragmaRows(t, core, "table_xinfo", table)
			for _, name := range coreOnlyColumnNames[table] {
				coreColumns = slices.DeleteFunc(coreColumns, func(row string) bool { return strings.Contains(row, " name="+name+" ") })
			}
			assertSameRows(t, "columns", pragmaRows(t, app, "table_xinfo", table), coreColumns)

			appFKs, coreFKs := foreignKeys(t, app, table), foreignKeys(t, core, table)
			var kept []string
			for _, fk := range appFKs {
				key := table + " → " + strings.SplitN(fk, " ", 2)[0]
				if strippedForeignKeys[key] {
					usedStripped[key] = true
					continue
				}
				kept = append(kept, fk)
			}
			assertSameRows(t, "foreign keys", kept, coreFKs)

			var coreIndexes []string
			for _, index := range indexes(t, core, table) {
				name := strings.TrimPrefix(strings.Fields(index)[0], "name=")
				if coreOnlyIndexes[name] == table {
					usedCoreOnly[name] = true
					if objectSQL(t, app, "index", name) != "" {
						t.Errorf("coreOnlyIndexes lists %s, which the app DB has too", name)
					}
					continue
				}
				coreIndexes = append(coreIndexes, index)
			}
			assertSameRows(t, "indexes", indexes(t, app, table), coreIndexes)

			var appTriggers []string
			for _, trigger := range triggers(t, app, table) {
				if !triggersLeftInApp[strings.SplitN(trigger, "\n", 2)[0]] {
					appTriggers = append(appTriggers, trigger)
				}
			}
			assertSameRows(t, "triggers", appTriggers, triggers(t, core, table))
		})
	}
	for key := range strippedForeignKeys {
		if !usedStripped[key] {
			t.Errorf("strippedForeignKeys lists %q, which the app DB doesn't have", key)
		}
	}
	for name := range coreOnlyIndexes {
		if !usedCoreOnly[name] {
			t.Errorf("coreOnlyIndexes lists %s, which the core doesn't have on %s", name, coreOnlyIndexes[name])
		}
	}
	for name := range triggersLeftInApp {
		if objectSQL(t, app, "trigger", name) == "" {
			t.Errorf("triggersLeftInApp lists %q, which the app DB doesn't have", name)
		}
	}

	// The core has nothing else: the moved tables, their FTS5 shadow tables, its own core_* tables (the definitions,
	// P6-u2, and the jobs, P6-j, included) and SQLite's own.
	definitions := []string{"core_mail_rules", "core_mail_rule_status", "core_inbox_splits", "core_sender_split_overrides",
		"core_reminder_returns", "core_reminder_return_messages", "core_inbox_notification_policies", "core_definitions_import",
		// The user-record sync (P6-u1).
		"core_user_record_outbox", "core_user_record_remote", "core_user_record_repull", "core_user_record_sync_state",
		"core_user_record_kinds", "core_user_record_inbox", "core_reminder_removed_mailboxes"}
	rows, err := core.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		switch {
		case slices.Contains(moved, name), slices.Contains(definitions, name), slices.Contains(movedOutTables, name), name == "core_changes", name == "core_sync_cursors", name == "core_mutations", name == "core_server_drafts", name == "core_store_meta", name == "node_client_status", name == "core_jobs", name == "core_direct_snoozes", name == "core_direct_snoozed_messages", name == "core_carried_messages", name == "core_carried_copies", name == "undo_entries", name == "action_requests", name == "action_tokens", name == "agent_grants", name == "action_approvals", name == "action_approval_keys", strings.HasPrefix(name, "core_conversation_"), name == "core_accounts", name == "core_account_deletions", name == "core_activity", name == "core_mail_rule_runs", name == "mail_intent_bulk_jobs", name == "mail_intent_bulk_members", strings.HasPrefix(name, "core_account_purge"), strings.HasPrefix(name, "sqlite_"),
			strings.HasPrefix(name, "mail_search_fts_"):
		default:
			t.Errorf("the core has a table %s that isn't a moved one", name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// TestSchemaLeavesNoMovedTableBehind: every app-DB table is either moved or named as staying, so a table Swift
// adds later gets an explicit decision.
func TestSchemaLeavesNoMovedTableBehind(t *testing.T) {
	app := loadAppSchema(t)
	staying := map[string]bool{
		// Registry, vault, audit, account deletion.
		"accounts": true, "account_authentication": true, "credential_ciphertexts": true,
		"credential_ciphertexts_archive": true, "audit_entries": true, "account_deletion_intents": true,
		"account_deletion_audit_redaction_commits": true, "local_account_orphan_owner_queue": true,
		// Jobs: shared by mail and AI jobs; split with the core's runner (P4-c).
		"durable_jobs": true, "durable_job_terminal_events": true, "durable_job_produced_drafts": true,
		"durable_operation_artifacts": true, "operation_schedules": true, "sync_job_scopes": true,
		// Definition tables (decision 2).
		"mail_rules": true, "mail_rule_conditions": true, "mail_rule_actions": true, "mail_rule_label_actions": true,
		"mail_rule_runs": true, "mail_rule_node_status": true, "mail_rule_sync_pending": true,
		"mail_rule_sync_remote": true, "mail_rule_sync_repull": true, "mail_rule_unresolved_labels": true,
		"mail_templates": true, "mail_template_outbox": true, "mail_template_remote": true,
		"mail_signatures": true, "signature_defaults": true, "inbox_splits": true, "sender_split_overrides": true,
		"unsubscribed_senders": true, "inbox_notification_policies": true, "reminder_returns": true,
		"reminder_return_messages": true, "reminder_removed_mailboxes": true, "user_record_outbox": true,
		"user_record_remote": true, "user_record_repull": true,
		// AI, writing style, notifications, calendar.
		"auto_drafts": true, "auto_draft_attempts": true, "auto_draft_dismissals": true, "auto_draft_usage": true,
		"message_translations": true, "thread_summaries": true, "mail_embedding_chunks": true,
		"smart_inbox_batch_profiles": true, "smart_inbox_classification_cache": true,
		"smart_inbox_failure_suppressions": true, "smart_inbox_incremental_follow_up_demands": true,
		"smart_inbox_label_catalog_snapshots": true, "smart_inbox_policy": true,
		"smart_inbox_promoted_successors": true, "smart_inbox_work_items": true,
		"smart_inbox_work_preparations": true, "writer_profile": true, "writing_style": true,
		"writing_style_outbox": true, "writing_style_remote": true, "writing_style_state": true,
		"mac_new_mail_events": true, "mac_new_mail_deliveries": true, "calendar_event_links": true,
		"calendar_preferences": true,
		// The change log's acknowledged seqs, per consumer (P4-e1, v110).
		"core_change_acks": true,
		// GRDB's migration log.
		"grdb_migrations": true,
	}
	moved := movedTables()
	rows, err := app.Query(`SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'
		AND name NOT LIKE 'mail\_search\_fts\_%' ESCAPE '\'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		seen[name] = true
		if staying[name] == slices.Contains(moved, name) {
			t.Errorf("app table %s: moved %v, staying %v; it needs exactly one", name, slices.Contains(moved, name), staying[name])
		}
	}
	for name := range staying {
		if !seen[name] {
			t.Errorf("staying lists %s, which the app DB doesn't have", name)
		}
	}
}

// loadAppSchema creates the fixture's schema in an in-memory database. FTS5 shadow tables are left to their
// virtual table.
func loadAppSchema(t *testing.T) *sql.DB {
	t.Helper()
	requireSQLite(t)
	text, err := os.ReadFile(appSchemaFixture)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", "file:app-schema?mode=memory")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	header := regexp.MustCompile(`(?m)^-- (table|index|trigger|view) (\S+)$`)
	locs := header.FindAllStringSubmatchIndex(string(text), -1)
	if len(locs) < 100 {
		t.Fatalf("%s has only %d objects", appSchemaFixture, len(locs))
	}
	var virtual []string
	for i, loc := range locs {
		end := len(text)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		name := string(text[loc[4]:loc[5]])
		statement := strings.TrimSpace(string(text[loc[1]:end]))
		if strings.HasPrefix(statement, "CREATE VIRTUAL TABLE") {
			virtual = append(virtual, name)
		}
		if isShadowTable(name, virtual) {
			continue
		}
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("fixture %s: %v", name, err)
		}
	}
	return db
}

// isShadowTable: the fixture lists tables by name, so a virtual table comes before its shadow tables.
func isShadowTable(name string, virtual []string) bool {
	for _, v := range virtual {
		if strings.HasPrefix(name, v+"_") {
			return true
		}
	}
	return false
}

func objectSQL(t *testing.T, db *sql.DB, kind, name string) string {
	t.Helper()
	var text sql.NullString
	err := db.QueryRow(`SELECT sql FROM sqlite_schema WHERE type = ? AND name = ?`, kind, name).Scan(&text)
	if err == sql.ErrNoRows {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return text.String
}

var (
	space            = regexp.MustCompile(`\s+`)
	foreignKeyClause = regexp.MustCompile(`(?i)(,\s*(CONSTRAINT\s+\w+\s+)?FOREIGN\s+KEY\s*\([^)]*\))?\s*REFERENCES\s+"?\w+"?\s*(\([^)]*\))?(\s+ON\s+(DELETE|UPDATE)\s+(CASCADE|SET\s+NULL|SET\s+DEFAULT|RESTRICT|NO\s+ACTION))*(\s+DEFERRABLE\s+INITIALLY\s+DEFERRED)?`)
)

func normalize(text string) string { return strings.TrimSpace(space.ReplaceAllString(text, " ")) }

func withoutForeignKeys(text string) string {
	return normalize(foreignKeyClause.ReplaceAllString(text, ""))
}

// pragmaRows renders each row of PRAGMA name(arg) as text.
func pragmaRows(t *testing.T, db *sql.DB, name, arg string) []string {
	t.Helper()
	rows, err := db.Query(fmt.Sprintf(`SELECT * FROM pragma_%s(?)`, name), arg)
	if err != nil {
		t.Fatalf("pragma %s(%s): %v", name, arg, err)
	}
	defer rows.Close()
	columns, _ := rows.Columns()
	var got []string
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(columns))
		for i, v := range values {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			parts[i] = fmt.Sprintf("%s=%v", columns[i], v)
		}
		got = append(got, strings.Join(parts, " "))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// foreignKeys is each foreign key of table as "referenced(from→to,…) on_update on_delete match", sorted.
func foreignKeys(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT id, "table", "from", coalesce("to", ''), on_update, on_delete, "match"
		FROM pragma_foreign_key_list(?) ORDER BY id, seq`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type fk struct{ table, cols, rest string }
	byID := map[int]*fk{}
	for rows.Next() {
		var id int
		var ref, from, to, onUpdate, onDelete, match string
		if err := rows.Scan(&id, &ref, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			t.Fatal(err)
		}
		if byID[id] == nil {
			byID[id] = &fk{table: ref, rest: onUpdate + " " + onDelete + " " + match}
		}
		byID[id].cols += from + "→" + to + ","
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range byID {
		got = append(got, f.table+" ("+f.cols+") "+f.rest)
	}
	sort.Strings(got)
	return got
}

// indexes is each index of table: its name, uniqueness, origin, partial flag, every column of index_xinfo and its
// SQL, sorted by name.
func indexes(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	var got []string
	for _, row := range pragmaRows(t, db, "index_list", table) {
		row = regexp.MustCompile(`seq=\d+ `).ReplaceAllString(row, "")
		name := strings.TrimPrefix(strings.Fields(row)[0], "name=")
		entry := row + " | " + strings.Join(pragmaRows(t, db, "index_xinfo", name), "; ")
		if text := objectSQL(t, db, "index", name); text != "" {
			entry += " | " + normalize(text)
		}
		got = append(got, entry)
	}
	sort.Strings(got)
	return got
}

// triggers is each trigger on table as "name\nnormalized SQL", sorted.
func triggers(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name, sql FROM sqlite_schema WHERE type = 'trigger' AND tbl_name = ? ORDER BY name`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var name, text string
		if err := rows.Scan(&name, &text); err != nil {
			t.Fatal(err)
		}
		got = append(got, name+"\n"+normalize(text))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

func assertSameRows(t *testing.T, what string, app, core []string) {
	t.Helper()
	if reflect.DeepEqual(app, core) || (len(app) == 0 && len(core) == 0) {
		return
	}
	t.Errorf("%s differ:\napp:\n  %s\ncore:\n  %s", what, strings.Join(app, "\n  "), strings.Join(core, "\n  "))
}

func duplicates(names []string) []string {
	seen := map[string]bool{}
	var dup []string
	for _, n := range names {
		if seen[n] {
			dup = append(dup, n)
		}
		seen[n] = true
	}
	return dup
}
