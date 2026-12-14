//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// P5-S1's repair gate (plan decision 9): over a Swift-projected corpus the repair pass rewrites only the expected
// label and HTML-backfill documents and leaves search ready. Swift's digests of its own projection
// (testdata/search-repair-swift.json, written by Tests/PlainpostDBTests/SearchRepairCorpusFixtureTests.swift) prove
// that the core's projection of the same corpus is byte for byte the Swift-projected one; the pass then runs over it.
// Any other rewrite would mean the core's projection (bodytext.HTMLText, the sort orders, the roles) and Swift's
// disagree, which would change matches.

// searchDocumentLines is the Swift capture's documentLines: one line per document, quote() of every column.
const searchDocumentLines = `SELECT message_id,
    quote(thread_id) || '|' || quote(account_id) || '|' || quote(sent_at) || '|' || quote(sort_date) || '|' ||
    quote(sender) || '|' || quote(sender_email) || '|' || quote(sender_display_name) || '|' ||
    quote(to_value) || '|' || quote(cc_value) || '|' || quote(bcc_value) || '|' || quote(subject) || '|' ||
    quote(preview) || '|' || quote(body_text) || '|' || quote(body_source_fingerprint) || '|' ||
    quote(filenames) || '|' || quote(attachment_metadata_json) || '|' || quote(identifiers) || '|' ||
    quote(labels) || '|' || quote(mailbox_ids) || '|' || quote(mailbox_names) || '|' ||
    is_seen || is_flagged || is_delegated || is_deleted || is_trash || is_inbox || is_sent ||
    has_attachments || has_documents AS line
FROM mail_search_documents
ORDER BY message_id`

type documentLine struct{ id, line string }

func documentLines(t testing.TB, db *DB) []documentLine {
	t.Helper()
	rows, err := db.db.Query(searchDocumentLines)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var lines []documentLine
	for rows.Next() {
		var l documentLine
		if err := rows.Scan(&l.id, &l.line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, l)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return lines
}

// lineDigests is the Swift capture's digest: SHA-256 over "id\tline\n", in total and per block.
func lineDigests(lines []documentLine, blockSize int) (string, []string) {
	total := sha256.New()
	var blocks []string
	block := sha256.New()
	in := 0
	for _, l := range lines {
		data := []byte(l.id + "\t" + l.line + "\n")
		total.Write(data)
		block.Write(data)
		in++
		if in == blockSize {
			blocks = append(blocks, hex.EncodeToString(block.Sum(nil)))
			block.Reset()
			in = 0
		}
	}
	if in > 0 {
		blocks = append(blocks, hex.EncodeToString(block.Sum(nil)))
	}
	return hex.EncodeToString(total.Sum(nil)), blocks
}

type repairManifest struct {
	Comment       string `json:"comment"`
	SQLiteVersion string `json:"sqliteVersion"`
	VectorCases   []struct {
		File      string `json:"file"`
		ID        string `json:"id"`
		Documents int    `json:"documents"`
		Digest    string `json:"digest"`
	} `json:"vectorCases"`
	Synthetic struct {
		Documents        int      `json:"documents"`
		BlockSize        int      `json:"blockSize"`
		Blocks           []string `json:"blocks"`
		Digest           string   `json:"digest"`
		ExpectedRewrites int      `json:"expectedRewrites"`
	} `json:"synthetic"`
}

func loadRepairManifest(t *testing.T) repairManifest {
	t.Helper()
	raw, err := os.ReadFile("testdata/search-repair-swift.json")
	if err != nil {
		t.Fatal(err)
	}
	var m repairManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func sqliteVersion(t *testing.T, db *DB) string {
	var version string
	if err := db.db.QueryRow(`SELECT sqlite_version()`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

// importPendingMarker deletes the marker as ImportPending's copy transaction does.
func importPendingMarker(t testing.TB, db *DB) {
	t.Helper()
	if err := db.ExecScript(context.Background(), `DELETE FROM core_store_meta WHERE key = 'search_repair'`); err != nil {
		t.Fatal(err)
	}
}

func indexStates(t testing.TB, db *DB) []string {
	t.Helper()
	rows, err := db.db.Query(`SELECT DISTINCT state FROM mail_search_state ORDER BY state`)
	if err != nil {
		t.Fatal(err)
	}
	states, err := scanStrings(rows)
	if err != nil {
		t.Fatal(err)
	}
	return states
}

func revisionTotal(t testing.TB, db *DB) int64 {
	t.Helper()
	var total sql.NullInt64
	if err := db.db.QueryRow(`SELECT SUM(revision) FROM mail_search_state`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	return total.Int64
}

// repairAll runs the pass in batches of batch until the marker is set.
func repairAll(t testing.TB, db *DB, batch int) SearchRepairProgress {
	t.Helper()
	var total SearchRepairProgress
	for range 1_000_000 {
		progress, err := db.RepairSearchBatch(context.Background(), batch)
		if err != nil {
			t.Fatal(err)
		}
		total.Checked += progress.Checked
		total.Rewritten += progress.Rewritten
		if progress.Done {
			total.Done = true
			return total
		}
	}
	t.Fatal("the pass never finished")
	return total
}

// rewrittenIDs are the documents whose line changed (or that appeared or went).
func rewrittenIDs(before, after []documentLine) []string {
	old := map[string]string{}
	for _, l := range before {
		old[l.id] = l.line
	}
	var changed []string
	seen := map[string]bool{}
	for _, l := range after {
		seen[l.id] = true
		if previous, ok := old[l.id]; !ok || previous != l.line {
			changed = append(changed, l.id)
		}
	}
	for id := range old {
		if !seen[id] {
			changed = append(changed, id)
		}
	}
	slices.Sort(changed)
	return changed
}

func TestSearchRepairPassOverTheSwiftProjectedVectorCorpus(t *testing.T) {
	requireSQLite(t)
	manifest := loadRepairManifest(t)
	inputs := map[string]map[string]json.RawMessage{}
	for _, file := range []string{"search-v1.json", "knowledge-v1.json"} {
		vectors, err := contracttest.Load("search-results-v1", file)
		if err != nil {
			t.Fatal(err)
		}
		inputs[file] = map[string]json.RawMessage{}
		for _, c := range vectors.Cases {
			inputs[file][c.ID] = c.Input
		}
	}
	if len(manifest.VectorCases) != 173 {
		t.Fatalf("the manifest digests %d cases, want 173", len(manifest.VectorCases))
	}
	for _, digested := range manifest.VectorCases {
		raw := inputs[digested.File][digested.ID]
		var in struct {
			Mailboxes []corpusMailbox `json:"mailboxes"`
			Messages  []corpusMessage `json:"messages"`
			Steps     []struct {
				Commit *corpusMessage `json:"commit"`
			} `json:"steps"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			t.Fatalf("%s: %v", digested.ID, err)
		}
		messages := in.Messages
		for _, step := range in.Steps {
			if step.Commit != nil {
				messages = append(messages, *step.Commit)
			}
		}
		writer, _ := openCorpusStore(t, in.Mailboxes, messages)
		before := documentLines(t, writer)
		digest, _ := lineDigests(before, len(before)+1)
		if len(before) != digested.Documents || digest != digested.Digest {
			t.Errorf("%s: the core's projection differs from Swift's (%d documents, Swift %d)", digested.ID,
				len(before), digested.Documents)
			continue
		}
		importPendingMarker(t, writer)
		revision := revisionTotal(t, writer)
		progress := repairAll(t, writer, 2)
		after := documentLines(t, writer)
		if changed := rewrittenIDs(before, after); len(changed) > 0 || progress.Rewritten != 0 {
			t.Errorf("%s: the pass rewrote %v (%d), want none", digested.ID, changed, progress.Rewritten)
		}
		if !progress.Done || progress.Checked < len(in.Messages) || revisionTotal(t, writer) != revision {
			t.Errorf("%s: pass %+v, revision %d → %d", digested.ID, progress, revision, revisionTotal(t, writer))
		}
		if states := indexStates(t, writer); len(states) > 0 && !slices.Equal(states, []string{"ready"}) {
			t.Errorf("%s: index states %v after the pass", digested.ID, states)
		}
	}
}

func TestSearchRepairPassOverTheSwiftProjectedSyntheticCorpus(t *testing.T) {
	requireSQLite(t)
	if testing.Short() {
		t.Skip("projects 10k messages")
	}
	manifest := loadRepairManifest(t)
	ctx := context.Background()
	writer, err := Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	generator, err := os.ReadFile("testdata/search-repair-synthetic.sql")
	if err != nil {
		t.Fatal(err)
	}
	gaps, err := os.ReadFile("testdata/search-repair-gaps.sql")
	if err != nil {
		t.Fatal(err)
	}
	err = writer.Update(ctx, func(raw *sql.Tx) error {
		// The generator and the gaps are written for the app DB's messages, bodies in the row.
		if err := execAppScript(ctx, raw, string(generator)); err != nil {
			return err
		}
		rows, err := raw.QueryContext(ctx, `SELECT message_id, to_json, cc_json, bcc_json, attachments_json,
            identifiers_json FROM search_repair_metadata ORDER BY message_id`)
		if err != nil {
			return err
		}
		type entry struct {
			id       string
			metadata searchMetadata
		}
		var entries []entry
		for rows.Next() {
			var id, to, cc, bcc, attachments, identifiers string
			if err := rows.Scan(&id, &to, &cc, &bcc, &attachments, &identifiers); err != nil {
				rows.Close()
				return err
			}
			var m searchMetadata
			for target, text := range map[*[]string]string{&m.to: to, &m.cc: cc, &m.bcc: bcc, &m.identifiers: identifiers} {
				if err := json.Unmarshal([]byte(text), target); err != nil {
					rows.Close()
					return err
				}
			}
			if err := json.Unmarshal([]byte(attachments), &m.attachments); err != nil {
				rows.Close()
				return err
			}
			entries = append(entries, entry{id: id, metadata: m})
		}
		rows.Close()
		tx := newStmtTx(ctx, raw)
		for _, e := range entries {
			if err := upsertSearch(ctx, tx, e.id, &e.metadata); err != nil {
				return err
			}
		}
		return execAppScript(ctx, raw, string(gaps))
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("SQLite %s here, %s for Swift's capture", sqliteVersion(t, writer), manifest.SQLiteVersion)
	before := documentLines(t, writer)
	if path := os.Getenv("PLAINPOST_SEARCH_REPAIR_GO_LINES"); path != "" {
		var dump []byte
		for _, l := range before {
			dump = append(dump, l.id+"\t"+l.line+"\n"...)
		}
		_ = os.WriteFile(path, dump, 0o600)
	}
	digest, blocks := lineDigests(before, manifest.Synthetic.BlockSize)
	if len(before) != manifest.Synthetic.Documents || digest != manifest.Synthetic.Digest {
		var differing []int
		for i := range max(len(blocks), len(manifest.Synthetic.Blocks)) {
			if i >= len(blocks) || i >= len(manifest.Synthetic.Blocks) || blocks[i] != manifest.Synthetic.Blocks[i] {
				differing = append(differing, i)
			}
		}
		t.Fatalf("the core's projection of the synthetic corpus differs from Swift's: %d documents (Swift %d), blocks %v of %d differ",
			len(before), manifest.Synthetic.Documents, differing, len(blocks))
	}
	expected, err := scanStringsQuery(ctx, writer.db, `SELECT message_id FROM search_repair_expected ORDER BY message_id`)
	if err != nil {
		t.Fatal(err)
	}
	if len(expected) != manifest.Synthetic.ExpectedRewrites || len(expected) == 0 {
		t.Fatalf("%d expected rewrites, Swift's capture %d", len(expected), manifest.Synthetic.ExpectedRewrites)
	}

	importPendingMarker(t, writer)
	revision := revisionTotal(t, writer)
	progress := repairAll(t, writer, 333)
	after := documentLines(t, writer)
	changed := rewrittenIDs(before, after)
	if !slices.Equal(changed, expected) {
		unexpected, missed := difference(changed, expected), difference(expected, changed)
		t.Fatalf("the pass rewrote %d documents, want the %d expected; unexpected %v, missed %v", len(changed),
			len(expected), head(unexpected, 10), head(missed, 10))
	}
	if !progress.Done || progress.Checked != 10_000 || progress.Rewritten != len(expected) {
		t.Fatalf("pass %+v, want done, 10000 checked, %d rewritten", progress, len(expected))
	}
	if bumped := revisionTotal(t, writer) - revision; bumped != int64(len(expected)) {
		t.Fatalf("the revisions moved by %d, want one per rewritten document (%d)", bumped, len(expected))
	}
	if states := indexStates(t, writer); !slices.Equal(states, []string{"ready"}) {
		t.Fatalf("index states %v after the pass, want ready", states)
	}
	pending, err := writer.SearchRepairPending(ctx)
	if err != nil || pending {
		t.Fatalf("the marker after the pass: pending %v, %v", pending, err)
	}
	// The rewritten documents now hold what the canonical rows say: the backfilled labels and HTML text.
	reader, err := Open(ctx, writer.path[:len(writer.path)-len("/"+store.FileName)], store.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	page, err := reader.Search(ctx, SearchRequest{Query: `"legacy receipts"`, Mode: SearchMessages, Limit: 100,
		Now: 1_767_225_600})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Hits) == 0 {
		t.Fatal("the backfilled labels aren't searchable")
	}
	// And a second pass, should ImportPending's marker go again, rewrites nothing.
	importPendingMarker(t, writer)
	if again := repairAll(t, writer, 5_000); again.Rewritten != 0 || !again.Done {
		t.Fatalf("a second pass %+v, want nothing rewritten", again)
	}
}

func difference(a, b []string) []string {
	set := map[string]bool{}
	for _, v := range b {
		set[v] = true
	}
	var out []string
	for _, v := range a {
		if !set[v] {
			out = append(out, v)
		}
	}
	return out
}

func head(values []string, n int) []string { return values[:min(n, len(values))] }

// TestSearchRepairPassResumesAndSkipsADoneFile: progress survives between batches, a done file isn't touched, and a
// message that lost its account loses its document.
func TestSearchRepairPassResumesAndSkipsADoneFile(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	writer, err := Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if pending, err := writer.SearchRepairPending(ctx); err != nil || pending {
		t.Fatalf("a fresh file: pending %v, %v (the DDL marks it done)", pending, err)
	}
	if progress := repairAll(t, writer, 10); progress.Checked != 0 || !progress.Done {
		t.Fatalf("a done file's pass %+v", progress)
	}
	script := ""
	for i := range 25 {
		script += fmt.Sprintf(`INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category,
            labels_json, sent_at) VALUES ('m%02d', 'acc', 'a@example.com', 'Subject %d', '', 'personal', '["Travel"]', %d);
            INSERT INTO mail_search_documents (message_id, account_id, sort_date, sender, sender_email, subject,
            labels, is_seen, is_flagged, is_delegated, is_deleted, is_trash, is_inbox, is_sent, has_attachments,
            has_documents) VALUES ('m%02d', 'acc', %d, 'a@example.com', 'a@example.com', 'Subject %d', '',
            0, 0, 0, 0, 0, 0, 0, 0, 0);`, i, i, 1700000000+i, i, 1700000000+i, i)
	}
	// An orphaned row whose message has no account at all: the pass removes it.
	script += `INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category) VALUES
        ('zz', NULL, 'b@example.com', 'No account', '', 'personal');
        INSERT INTO mail_search_documents (message_id, account_id, sort_date, sender, sender_email, subject, is_seen,
        is_flagged, is_delegated, is_deleted, is_trash, is_inbox, is_sent, has_attachments, has_documents) VALUES
        ('zz', 'gone', 0, 'b@example.com', 'b@example.com', 'No account', 0, 0, 0, 0, 0, 0, 0, 0, 0);`
	if err := writer.ExecScript(ctx, script); err != nil {
		t.Fatal(err)
	}
	importPendingMarker(t, writer)
	first, err := writer.RepairSearchBatch(ctx, 10)
	if err != nil || first.Done || first.Checked != 10 || first.Rewritten != 10 {
		t.Fatalf("first batch %+v, %v", first, err)
	}
	var after string
	if err := writer.db.QueryRow(`SELECT value FROM core_store_meta WHERE key = 'search_repair_after'`).Scan(&after); err != nil || after != "m09" {
		t.Fatalf("saved progress %q, %v", after, err)
	}
	rest := repairAll(t, writer, 10)
	if !rest.Done || rest.Checked != 16 || rest.Rewritten != 16 {
		t.Fatalf("the rest %+v, want 16 checked and rewritten (15 labels and the orphan)", rest)
	}
	var left int
	if err := writer.db.QueryRow(`SELECT count(*) FROM core_store_meta WHERE key = 'search_repair_after'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("progress left behind: %d, %v", left, err)
	}
	var orphan int
	if err := writer.db.QueryRow(`SELECT count(*) FROM mail_search_documents WHERE message_id = 'zz'`).Scan(&orphan); err != nil || orphan != 0 {
		t.Fatalf("the accountless message keeps its row: %d, %v", orphan, err)
	}
	// A cancelled batch writes nothing and keeps the marker absent.
	importPendingMarker(t, writer)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := writer.RepairSearchBatch(cancelled, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled batch = %v", err)
	}
	if pending, _ := writer.SearchRepairPending(ctx); !pending {
		t.Fatal("a cancelled batch set the marker")
	}
}

// TestSearchRepairPassSkipsAnUndecodableRow: a message whose labels_json isn't JSON keeps its document and doesn't stop
// the pass; the batch's progress commits, the rest are repaired and the marker is set.
func TestSearchRepairPassSkipsAnUndecodableRow(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	writer, err := Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	script := ""
	for i := range 6 {
		labels := `'["Travel"]'`
		if i == 2 {
			labels = `'not json ['`
		}
		script += fmt.Sprintf(`INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category,
            labels_json, sent_at) VALUES ('m%02d', 'acc', 'a@example.com', 'Subject %d', '', 'personal', %s, %d);`,
			i, i, labels, 1700000000+i)
	}
	if err := writer.ExecScript(ctx, script); err != nil {
		t.Fatal(err)
	}
	importPendingMarker(t, writer)
	first, err := writer.RepairSearchBatch(ctx, 4)
	if err != nil || first.Done || first.Checked != 3 || first.Skipped != 1 || len(first.SkippedErrors) != 1 ||
		!strings.Contains(first.SkippedErrors[0], "m02") {
		t.Fatalf("the batch with the bad row %+v, %v", first, err)
	}
	if got := metaValue(t, writer, searchRepairCursor); got != "m03" {
		t.Fatalf("progress = %q, want m03 (past the bad row)", got)
	}
	total, err := writer.RepairSearch(ctx)
	if err != nil || !total.Done || total.Checked != 2 || total.Skipped != 0 {
		t.Fatalf("the rest %+v, %v", total, err)
	}
	if pending, err := writer.SearchRepairPending(ctx); err != nil || pending {
		t.Fatalf("pending after the pass: %v, %v", pending, err)
	}
	var docs int
	if err := writer.db.QueryRow(`SELECT count(*) FROM mail_search_documents`).Scan(&docs); err != nil || docs != 5 {
		t.Fatalf("documents %d, %v; want the 5 readable messages", docs, err)
	}
}

// nodeMirroredWithoutSearch is Sync Node mail an older build mirrored: messages with their links and no search
// documents (before 9b45c2f1a the Node ops wrote none), beside a Direct message that has its document.
const nodeMirroredWithoutSearch = `
INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES ('mb-inbox', 'acc', 'Inbox', 'INBOX', '\Inbox');
INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, body_text, smart_category, labels_json,
    mailbox_path, sent_at, to_emails) VALUES
    ('n1', 'acc', 't1', 'a@example.com', 'Quarterly ledger', '', 'ledger body', 'personal', '[]', 'INBOX', 1700000000,
     'me@example.com'),
    ('n2', 'acc', 't2', 'b@example.com', 'Harbour pass', '', 'harbour body', 'personal', '[]', 'INBOX', 1700000001, '');
INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES
    ('acc', 'INBOX', 1, 1, 'n1'), ('acc', 'INBOX', 1, 2, 'n2');
INSERT INTO node_mirror_message_links (account_id, node_message_id, message_id, hydration_state) VALUES
    ('acc', 'node-1', 'n1', 'complete'), ('acc', 'node-2', 'n2', 'complete');`

// TestSearchBackfillReindexesNodeMailOnce: a file holding Sync Node mail mirrored without search documents gets the
// repair pass once (ScheduleSearchBackfill clears its marker), which writes the missing documents; the catch-up's
// own marker keeps it from running again; a pending pass with saved progress starts over, one without is left as it is.
func TestSearchBackfillReindexesNodeMailOnce(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()

	// A fresh file: nothing to catch up, the marker is recorded.
	fresh, err := Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if scheduled, err := fresh.ScheduleSearchBackfill(ctx); err != nil || scheduled {
		t.Fatalf("a fresh file: scheduled %v, %v", scheduled, err)
	}
	if got := metaValue(t, fresh, searchBackfillMarker); got != "done" {
		t.Fatalf("a fresh file's backfill marker = %q, want done", got)
	}

	writer, err := Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := writer.ExecScript(ctx, nodeMirroredWithoutSearch); err != nil {
		t.Fatal(err)
	}
	if pending, err := writer.SearchRepairPending(ctx); err != nil || pending {
		t.Fatalf("before the catch-up: pending %v, %v (the DDL marks the pass done)", pending, err)
	}
	scheduled, err := writer.ScheduleSearchBackfill(ctx)
	if err != nil || !scheduled {
		t.Fatalf("Node mail without documents: scheduled %v, %v", scheduled, err)
	}
	if pending, err := writer.SearchRepairPending(ctx); err != nil || !pending {
		t.Fatalf("after the catch-up: pending %v, %v", pending, err)
	}
	progress := repairAll(t, writer, 10)
	if !progress.Done || progress.Checked != 2 || progress.Rewritten != 2 {
		t.Fatalf("the pass %+v, want both mirrored messages written", progress)
	}
	ids, err := writer.PhraseSearch(ctx, "harbour", 10)
	if err != nil || !slices.Equal(ids, []string{"n2"}) {
		t.Fatalf("search after the catch-up = %v, %v", ids, err)
	}
	var to string
	if err := writer.db.QueryRow(`SELECT to_value FROM mail_search_documents WHERE message_id = 'n1'`).Scan(&to); err != nil ||
		to != "me@example.com" {
		t.Fatalf("n1's to_value = %q, %v (the messages row's list)", to, err)
	}

	// Once per file: a later gap (none expected after 9b45c2f1a) doesn't run it again.
	if err := writer.ExecScript(ctx, `DELETE FROM mail_search_documents WHERE message_id = 'n1'`); err != nil {
		t.Fatal(err)
	}
	if scheduled, err := writer.ScheduleSearchBackfill(ctx); err != nil || scheduled {
		t.Fatalf("a second open: scheduled %v, %v", scheduled, err)
	}
	if pending, err := writer.SearchRepairPending(ctx); err != nil || pending {
		t.Fatalf("a second open left the pass pending: %v, %v", pending, err)
	}

	// An ImportPending copy (its pass already pending, progress saved past n1): the catch-up drops that progress, so
	// the pass starts over and indexes n1, which a resumed pass would have skipped.
	copied, err := Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer copied.Close()
	if err := copied.ExecScript(ctx, nodeMirroredWithoutSearch+`
        DELETE FROM core_store_meta WHERE key = 'search_repair';
        INSERT INTO core_store_meta (key, value) VALUES ('search_repair_after', 'n1');`); err != nil {
		t.Fatal(err)
	}
	if scheduled, err := copied.ScheduleSearchBackfill(ctx); err != nil || !scheduled {
		t.Fatalf("a pending pass with progress: scheduled %v, %v", scheduled, err)
	}
	if got := metaValue(t, copied, searchRepairCursor); got != "" {
		t.Fatalf("the pending pass's progress = %q, want it dropped", got)
	}
	if progress := repairAll(t, copied, 10); !progress.Done || progress.Checked != 2 {
		t.Fatalf("the restarted pass %+v, want both mirrored messages checked", progress)
	}
	if ids, err := copied.PhraseSearch(ctx, "ledger", 10); err != nil || !slices.Equal(ids, []string{"n1"}) {
		t.Fatalf("n1 (below the old progress) after the catch-up = %v, %v", ids, err)
	}

	// A pending pass with no progress saved is left as it is.
	pending, err := Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Close()
	if err := pending.ExecScript(ctx, nodeMirroredWithoutSearch+`DELETE FROM core_store_meta WHERE key = 'search_repair';`); err != nil {
		t.Fatal(err)
	}
	if scheduled, err := pending.ScheduleSearchBackfill(ctx); err != nil || scheduled {
		t.Fatalf("a pending pass without progress: scheduled %v, %v", scheduled, err)
	}
	if p, err := pending.SearchRepairPending(ctx); err != nil || !p {
		t.Fatalf("the pass is still pending: %v, %v", p, err)
	}
}
