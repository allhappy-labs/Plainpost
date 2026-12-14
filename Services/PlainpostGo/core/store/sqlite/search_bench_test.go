//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The engine-only search timing (plan's P5-S1 gate: the 10k p95 at or below the Swift baseline, decision 17). The
// dataset and the workloads are PlainpostSearchBenchmark's (Sources/PlainpostSearchBenchmark/main.swift), as the
// pinned baseline's SwiftSearchTimingBaselineTests copies them: 30 iterations after 3 warm-ups, p50 and p95 of the
// warm calls, the cold first page apart. Opt-in (PLAINPOST_SEARCH_TIMING=1); it prints one GO_SEARCH_TIMING line per
// workload, the shape of the Swift test's SWIFT_SEARCH_TIMING lines, for docs/performance's interleaved comparison.

// syntheticSearchDatasetSQL is the benchmark's dataset SQL for the core's file (the app DB's accounts insert left
// out: the core has no accounts table, and search doesn't read it).
func syntheticSearchDatasetSQL(messageCount int, anchor float64, seed uint64) string {
	threadCount := (messageCount + 4) / 5
	seedHex := strconv.FormatUint(seed, 16)
	anchorText := strconv.FormatFloat(anchor, 'f', 1, 64)
	return fmt.Sprintf(`
INSERT INTO mailboxes(id, account_id, name, path, special_use) VALUES
    ('account-0-inbox', 'account-0', 'Inbox', 'INBOX', '\Inbox'),
    ('account-0-sent', 'account-0', 'Sent', 'Sent', '\Sent'),
    ('account-0-archive', 'account-0', 'Archive', 'Archive', '\Archive'),
    ('account-0-trash', 'account-0', 'Trash', 'Trash', '\Trash'),
    ('account-1-inbox', 'account-1', 'Inbox', 'INBOX', '\Inbox'),
    ('account-1-sent', 'account-1', 'Sent', 'Sent', '\Sent'),
    ('account-1-archive', 'account-1', 'Archive', 'Archive', '\Archive'),
    ('account-1-trash', 'account-1', 'Trash', 'Trash', '\Trash');

WITH RECURSIVE generated(value) AS (
    SELECT 0 UNION ALL SELECT value + 1 FROM generated WHERE value + 1 < %[1]d
)
INSERT INTO threads(id, account_id, subject_normalized, participant_emails)
SELECT
    printf('thread-%%08d', value),
    printf('account-%%d', value %% 2),
    printf('benchmark project thread %%08d', value),
    printf('sender%%03d@example.com\nperson%%03d@example.com', value %% 211, value %% 97)
FROM generated;

WITH RECURSIVE generated(value) AS (
    SELECT 0 UNION ALL SELECT value + 1 FROM generated WHERE value + 1 < %[2]d
)
INSERT INTO messages (
    id, account_id, thread_id, from_email, from_display_name, subject, preview,
    body_text, body_html, smart_category, labels_json, is_seen, mailbox_path,
    is_deleted, sent_at, rfc_message_id, in_reply_to, references_json,
    reply_to_email, to_emails, cc_emails
)
SELECT
    printf('message-%%08d', value),
    printf('account-%%d', value %% 2),
    printf('thread-%%08d', value / 5),
    printf('sender%%03d@example.com', value %% 211),
    printf('Sender %%03d', value %% 211),
    CASE
        WHEN value %% 997 = 0 THEN printf('Nebula rare%%08d quarterly project', value)
        WHEN value %% 10 = 0 THEN 'Quarterly project update'
        ELSE 'Team schedule discussion'
    END,
    printf('Project preview %%08d with deterministic milestones and budget.', value),
    CASE
        WHEN value %% 997 = 0 THEN printf('Deterministic rare token rare%%08d in the project archive.', value)
        WHEN value %% 10 = 0
            THEN 'Common project notes, milestones, budget, participants, and a deterministic message body.'
        ELSE 'Common local mail notes, schedule, participants, and a deterministic message body.'
    END,
    CASE WHEN value %% 13 = 0
         THEN printf('<p>Project HTML body %%08d with a quarterly milestone.</p>', value)
         ELSE NULL END,
    CASE value %% 4 WHEN 0 THEN 'personal' WHEN 1 THEN 'work' WHEN 2 THEN 'newsletter' ELSE 'transaction' END,
    CASE WHEN value %% 17 = 0 THEN '["flagged"]'
         WHEN value %% 29 = 0 THEN '["delegated"]' ELSE '[]' END,
    CASE WHEN value %% 3 = 0 THEN 0 ELSE 1 END,
    CASE WHEN value %% 20 = 0 THEN 'Trash'
         WHEN value %% 20 BETWEEN 1 AND 4 THEN 'Sent'
         WHEN value %% 20 BETWEEN 5 AND 8 THEN 'Archive' ELSE 'INBOX' END,
    0,
    %[3]s - value * 600,
    printf('<benchmark-%[4]s-%%08d@example.com>', value),
    CASE WHEN value %% 5 = 0 THEN NULL ELSE printf('<benchmark-%[4]s-%%08d@example.com>', value - 1) END,
    '[]',
    NULL,
    printf('person%%03d@example.com', value %% 97),
    CASE WHEN value %% 7 = 0 THEN printf('copy%%03d@example.com', value %% 43) ELSE '' END
FROM generated;

WITH RECURSIVE generated(value) AS (
    SELECT 0 UNION ALL SELECT value + 1 FROM generated WHERE value + 1 < %[2]d
)
INSERT INTO mailbox_messages (
    account_id, mailbox_path, uid_validity, uid, message_id,
    flags, mod_sequence, internal_date, byte_size
)
SELECT
    printf('account-%%d', value %% 2),
    CASE WHEN value %% 20 = 0 THEN 'Trash'
         WHEN value %% 20 BETWEEN 1 AND 4 THEN 'Sent'
         WHEN value %% 20 BETWEEN 5 AND 8 THEN 'Archive' ELSE 'INBOX' END,
    1,
    value + 1,
    printf('message-%%08d', value),
    trim((CASE WHEN value %% 3 != 0 THEN '\Seen ' ELSE '' END) ||
         (CASE WHEN value %% 17 = 0 THEN '\Flagged' ELSE '' END)),
    value + 1,
    %[3]s - value * 600,
    512 + (value %% 4096)
FROM generated;

WITH RECURSIVE generated(value) AS (
    SELECT 0 UNION ALL SELECT value + 1 FROM generated WHERE value + 1 < %[2]d
)
INSERT INTO mail_search_documents (
    message_id, thread_id, account_id, sent_at, sort_date,
    sender, sender_email, sender_display_name, to_value, cc_value, bcc_value,
    subject, preview, body_text, filenames, identifiers, labels,
    mailbox_ids, mailbox_names, is_seen, is_flagged, is_delegated, is_deleted,
    is_trash, is_inbox, is_sent, has_attachments, has_documents
)
SELECT
    m.id, m.thread_id, m.account_id, m.sent_at, m.sent_at,
    trim(m.from_display_name || ' ' || m.from_email), m.from_email, m.from_display_name,
    m.to_emails, m.cc_emails, '', m.subject, m.preview, m.body_text,
    CASE WHEN value %% 11 = 0
         THEN CASE WHEN value %% 22 = 0 THEN printf('forecast-%%d.pdf', value)
                   ELSE printf('notes-%%d.txt', value) END
         ELSE '' END,
    m.rfc_message_id,
    CASE WHEN value %% 17 = 0 THEN 'flagged'
         WHEN value %% 29 = 0 THEN 'delegated' ELSE '' END,
    printf('account-%%d-%%s', value %% 2,
        CASE WHEN value %% 20 = 0 THEN 'trash'
             WHEN value %% 20 BETWEEN 1 AND 4 THEN 'sent'
             WHEN value %% 20 BETWEEN 5 AND 8 THEN 'archive' ELSE 'inbox' END),
    CASE WHEN value %% 20 = 0 THEN 'Trash'
         WHEN value %% 20 BETWEEN 1 AND 4 THEN 'Sent'
         WHEN value %% 20 BETWEEN 5 AND 8 THEN 'Archive' ELSE 'Inbox' END,
    m.is_seen,
    CASE WHEN value %% 17 = 0 THEN 1 ELSE 0 END,
    CASE WHEN value %% 29 = 0 THEN 1 ELSE 0 END,
    0,
    CASE WHEN value %% 20 = 0 THEN 1 ELSE 0 END,
    CASE WHEN value %% 20 >= 9 THEN 1 ELSE 0 END,
    CASE WHEN value %% 20 BETWEEN 1 AND 4 THEN 1 ELSE 0 END,
    CASE WHEN value %% 11 = 0 THEN 1 ELSE 0 END,
    CASE WHEN value %% 22 = 0 THEN 1 ELSE 0 END
FROM generated
JOIN messages m ON m.id = printf('message-%%08d', value);

PRAGMA optimize;
`, threadCount, messageCount, anchorText, seedHex)
}

// seedSyntheticSearchStore makes a core file holding the benchmark's dataset of count messages and opens a reader
// on it (the writer stays open, as the apps' would).
func seedSyntheticSearchStore(t testing.TB, count int) (writer, reader *DB) {
	t.Helper()
	if tt, ok := t.(*testing.T); ok {
		requireSQLite(tt)
	}
	dir := t.TempDir()
	ctx := context.Background()
	var err error
	if writer, err = Open(ctx, dir, store.Writer); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	seed := uint64(0x4550_4953_5459_4E22) ^ uint64(count)
	if err := writer.ExecScript(ctx, syntheticSearchDatasetSQL(count, 1_767_225_600, seed)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if reader, err = Open(ctx, dir, store.Reader); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	return writer, reader
}

// searchTimingWorkloads are the benchmark's workloads (paged_message is two pages of 25).
var searchTimingWorkloads = []struct {
	name  string
	query string
	mode  SearchMode
}{
	{"structured", "is:unread in:inbox", SearchMessages},
	{"message_common", "project", SearchMessages},
	{"message_rare", "rare00000000", SearchMessages},
	{"message_phrase", `"quarterly project"`, SearchMessages},
	{"message_fielded", "from:sender017@example.com project", SearchMessages},
	{"conversation_common", "project", SearchConversations},
}

func timingRequest(query string, mode SearchMode, limit int) SearchRequest {
	return SearchRequest{Query: query, Mode: mode, Limit: limit, Now: 1_767_225_600, Location: time.UTC}
}

func percentile(samples []float64, p float64) float64 {
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	index := int(math.Ceil(float64(len(sorted))*p)) - 1
	return sorted[max(0, min(len(sorted)-1, index))]
}

func TestGoSearchTimingOver10kSyntheticMessages(t *testing.T) {
	if os.Getenv("PLAINPOST_SEARCH_TIMING") != "1" {
		t.Skip("opt-in: PLAINPOST_SEARCH_TIMING=1")
	}
	const messages, iterations, warmups = 10_000, 30, 3
	_, reader := seedSyntheticSearchStore(t, messages)
	ctx := context.Background()
	report := func(workload string, samples []float64) {
		line, _ := json.Marshal(map[string]any{"platform": "go", "messages": messages, "workload": workload,
			"p50Ms": percentile(samples, 0.50), "p95Ms": percentile(samples, 0.95), "samplesMs": samples})
		fmt.Printf("GO_SEARCH_TIMING %s\n", line)
	}
	measure := func(operation func()) []float64 {
		for range warmups {
			operation()
		}
		samples := make([]float64, 0, iterations)
		for range iterations {
			start := time.Now()
			operation()
			samples = append(samples, float64(time.Since(start).Nanoseconds())/1e6)
		}
		return samples
	}
	search := func(request SearchRequest) SearchPage {
		page, err := reader.Search(ctx, request)
		if err != nil {
			t.Fatalf("%q: %v", request.Query, err)
		}
		return page
	}
	start := time.Now()
	search(timingRequest("project", SearchMessages, 50))
	report("cold_first_page", []float64{float64(time.Since(start).Nanoseconds()) / 1e6})
	for _, w := range searchTimingWorkloads {
		report(w.name, measure(func() { search(timingRequest(w.query, w.mode, 50)) }))
	}
	report("paged_message", measure(func() {
		first := search(timingRequest("project", SearchMessages, 25))
		if first.NextCursor != nil {
			next := timingRequest("project", SearchMessages, 25)
			next.Cursor = first.NextCursor
			search(next)
		}
	}))
}

// BenchmarkSearch is the workloads as Go benchmarks over 10k messages.
func BenchmarkSearch(b *testing.B) {
	_, reader := seedSyntheticSearchStore(b, 10_000)
	ctx := context.Background()
	for _, w := range searchTimingWorkloads {
		b.Run(w.name, func(b *testing.B) {
			request := timingRequest(w.query, w.mode, 50)
			for b.Loop() {
				if _, err := reader.Search(ctx, request); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
