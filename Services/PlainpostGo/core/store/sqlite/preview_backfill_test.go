package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// HTML-only mail an older build stored with an empty preview (the Superhuman reminder: a button and a pixel).
const htmlOnlyWithoutPreview = `
INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, body_text, body_html, smart_category,
    labels_json, mailbox_path, sent_at, to_emails) VALUES
    ('h1', 'acc', 't1', 'reminder@example.com', 'Re: Appointment', '', '',
     '<html><body><div><a class="btn" href="https://example.com">Go to the app</a></div><img src="https://example.com/p.gif" width="1" height="1"></body></html>',
     'personal', '[]', 'INBOX', 1700000000, ''),
    ('h2', 'acc', 't2', 'news@example.com', 'Weekly', '', '', '<p>This week&#39;s <b>news</b></p><p>Second line</p>',
     'personal', '[]', 'INBOX', 1700000001, ''),
    ('h3', 'acc', 't3', 'a@example.com', 'Plain', 'kept preview', 'kept preview', '<p>other</p>', 'personal', '[]', 'INBOX',
     1700000002, ''),
    ('h4', 'acc', 't4', 'b@example.com', 'Pixel', '', '', '<img src="https://example.com/p.gif" width="1" height="1">',
     'personal', '[]', 'INBOX', 1700000003, '');`

// TestHTMLPreviewBackfillPreviewsHTMLOnlyMailOnce: the maintenance pass previews an HTML-only message stored without a
// preview from its HTML, leaves a message with a preview or with no readable HTML as it is, saves its progress per
// batch, and runs once per file.
func TestHTMLPreviewBackfillPreviewsHTMLOnlyMailOnce(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	writer, err := Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := writer.ExecScript(ctx, htmlOnlyWithoutPreview); err != nil {
		t.Fatal(err)
	}
	// One message per batch: the cursor carries the pass across batches.
	filled, done, err := writer.fillHTMLPreviewBatch(ctx, 1)
	if err != nil || done || filled != 1 {
		t.Fatalf("first batch: filled %d, done %v, %v", filled, done, err)
	}
	if got := metaValue(t, writer, previewBackfillCursor); got != "h1" {
		t.Fatalf("progress after one batch = %q, want h1", got)
	}
	result, err := writer.Maintain(ctx, time.Now())
	if err != nil || result.PreviewsFilled != 1 {
		t.Fatalf("the pass: filled %d, %v (h2 only: h3 has a preview, h4 reads as nothing)", result.PreviewsFilled, err)
	}
	want := map[string]string{"h1": "Go to the app", "h2": "This week's news Second line", "h3": "kept preview", "h4": ""}
	for id, preview := range want {
		var got string
		if err := writer.db.QueryRow(`SELECT preview FROM messages WHERE id = ?`, id).Scan(&got); err != nil || got != preview {
			t.Fatalf("%s's preview = %q, %v; want %q", id, got, err, preview)
		}
	}
	if got := metaValue(t, writer, previewBackfillMarker); got != "done" {
		t.Fatalf("marker = %q, want done", got)
	}
	if got := metaValue(t, writer, previewBackfillCursor); got != "" {
		t.Fatalf("progress = %q, want it dropped once done", got)
	}
	// Once per file.
	if err := writer.ExecScript(ctx, `UPDATE messages SET preview = '' WHERE id = 'h2'`); err != nil {
		t.Fatal(err)
	}
	if filled, err := writer.FillHTMLPreviews(ctx); err != nil || filled != 0 {
		t.Fatalf("a done file: filled %d, %v", filled, err)
	}
}
