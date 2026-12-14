//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// TestDeferredMirrorSearchWriteMatchesWritingEachTime: a mirror commit writes its message's search document once,
// at its end (P5-f, OpTx.deferSearch), and the document, the FTS rows and every other search row are what writing at
// each upsert and refresh made, across new and re-committed messages, several folders, a rethread, preserved bodies,
// metadata that differs from the message's lists, HTML-only bodies and a folder outside INBOX only.
func TestDeferredMirrorSearchWriteMatchesWritingEachTime(t *testing.T) {
	run := func(deferred bool) []string {
		previous := deferMirrorSearch
		deferMirrorSearch = deferred
		defer func() { deferMirrorSearch = previous }()
		db := mmOpen(t)
		mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
		for _, op := range mirrorSearchScenario() {
			if _, err := mmTry(db, op); err != nil {
				t.Fatalf("deferred=%v %v: %v", deferred, op["nodeMessageID"], err)
			}
		}
		return mirrorSearchRows(t, db)
	}
	eachTime, once := run(false), run(true)
	if len(eachTime) < 8 {
		t.Fatalf("the scenario indexed %d rows", len(eachTime))
	}
	if !reflect.DeepEqual(once, eachTime) {
		for i := range max(len(once), len(eachTime)) {
			var a, b string
			if i < len(eachTime) {
				a = eachTime[i]
			}
			if i < len(once) {
				b = once[i]
			}
			if a != b {
				t.Errorf("row %d\n each time: %s\n deferred:  %s", i, a, b)
			}
		}
	}
}

func mirrorSearchScenario() []map[string]any {
	str := func(s string) *string { return &s }
	commit := func(id, node string, message func(map[string]any), metadata map[string]any, memberships ...map[string]any) map[string]any {
		m := mmMessage(id)
		if message != nil {
			message(m)
		}
		if memberships == nil {
			memberships = []map[string]any{}
		}
		op := mmCommit{message: m, nodeMessage: node, memberships: memberships}.op()
		if metadata != nil {
			op["metadata"] = metadata
		}
		return op
	}
	rich := map[string]any{"to": []string{"Zed@example.test", "amy@example.test", "amy@example.test"},
		"cc": []string{"c@example.test"}, "bcc": []string{"hidden@example.test"},
		"attachments":        []any{map[string]any{"filename": "Plan.pdf", "mimeType": "application/pdf"}, map[string]any{"filename": "b.txt"}},
		"messageIdentifiers": []string{"<root@x>", "<a@x>"}}
	toFromMessage := func(m map[string]any) {
		m["to"] = []string{"listed@example.test", "second@example.test"}
		m["cc"] = []string{"copy@example.test"}
		m["subject"] = "Quarterly project plan"
		m["body"] = "Project notes for the quarter"
	}
	return []map[string]any{
		commit("m1", "n1", toFromMessage, rich, mmMembership("INBOX", 7, 1)),
		commit("m2", "n2", func(m map[string]any) {
			m["rfcMessageID"] = "<root@x>"
			m["sentAt"] = 1_700_000_000.0
		}, nil, mmMembership("Archive", 7, 9, "seen", "flagged"), mmMembership("INBOX", 7, 2, "seen")),
		// A reply before its parent arrives, then the parent: the child is rethreaded inside the parent's commit.
		commit("m3", "n3", func(m map[string]any) {
			m["rfcMessageID"] = "<child@x>"
			m["inReplyTo"] = "<parent@x>"
			m["references"] = []string{"<parent@x>"}
			m["subject"] = "Re: Parent"
		}, rich, mmMembership("INBOX", 7, 3)),
		commit("m4", "n4", func(m map[string]any) {
			m["rfcMessageID"] = "<parent@x>"
			m["subject"] = "Parent"
		}, nil, mmMembership("INBOX", 7, 4)),
		// Re-committed: leaves INBOX, metadata changes.
		commit("m1", "n1", toFromMessage, mmMetadata(), mmMembership("Archive", 7, 10, "seen")),
		commit("m2", "n2", nil, rich, mmMembership("Sent", 7, 11)),
		// HTML-only body; then a commit that keeps the stored bodies.
		commit("m5", "n5", func(m map[string]any) {
			m["body"] = ""
			m["bodyHTML"] = *str("<p>Hello <b>HTML</b> world</p>")
			m["fromDisplayName"] = "Ann Example"
		}, rich, mmMembership("INBOX", 7, 5), mmMembership("Archive", 7, 12)),
		func() map[string]any {
			op := commit("m5", "n5", func(m map[string]any) { m["body"] = ""; m["preview"] = "" }, nil, mmMembership("INBOX", 7, 5))
			op["preserveExistingBodies"] = true
			return op
		}(),
		// A folder of its own only.
		commit("m6", "n6", func(m map[string]any) { m["subject"] = "Folderless" }, rich, mmMembership("Projects/2026", 7, 14)),
		commit("m7", "n7", func(m map[string]any) { m["to"] = []string{} }, rich, mmMembership("Trash", 7, 13, "deleted")),
	}
}

// mirrorSearchRows is every search row, each column quoted, with the FTS index's view of each document.
func mirrorSearchRows(t *testing.T, db *DB) []string {
	t.Helper()
	var out []string
	for _, query := range []string{
		`SELECT quote(message_id), quote(thread_id), quote(account_id), quote(sent_at), quote(sort_date), quote(sender),
		    quote(sender_email), quote(sender_display_name), quote(to_value), quote(cc_value), quote(bcc_value),
		    quote(subject), quote(preview), quote(body_text), quote(body_source_fingerprint), quote(filenames),
		    quote(attachment_metadata_json), quote(identifiers), quote(labels), quote(mailbox_ids), quote(mailbox_names),
		    is_seen, is_flagged, is_delegated, is_deleted, is_trash, is_inbox, is_sent, has_attachments, has_documents
		 FROM mail_search_documents ORDER BY message_id`,
		`SELECT account_id, state FROM mail_search_state ORDER BY account_id`,
	} {
		rows, err := db.db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			parts := make([]string, len(values))
			for i, v := range values {
				parts[i] = fmt.Sprint(v)
				if b, ok := v.([]byte); ok {
					parts[i] = string(b)
				}
			}
			out = append(out, strings.Join(parts, "|"))
		}
		rows.Close()
	}
	for _, term := range []string{"project", "hello", "zed", "hidden", "plan", "listed", "folderless", "parent", "hi"} {
		var ids string
		if err := db.db.QueryRow(`SELECT COALESCE(group_concat(message_id, ','), '') FROM (SELECT d.message_id FROM
		    mail_search_fts f JOIN mail_search_documents d ON d.rowid = f.rowid WHERE mail_search_fts MATCH ?
		    ORDER BY d.message_id)`, term).Scan(&ids); err != nil {
			t.Fatalf("FTS %s: %v", term, err)
		}
		out = append(out, "fts "+term+": "+ids)
	}
	return out
}
