package router_test

import (
	"encoding/hex"
	"strings"
	"testing"

	coreidentity "github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

func (w *world) rows(query string, args ...any) []map[string]any {
	w.t.Helper()
	rows, err := w.db.DumpRows(w.ctx, query, args...)
	if err != nil {
		w.t.Fatal(err)
	}
	return rows
}

// (e) docs/plans/2026-12-03-sent-copy-design.md: a send the Sync Node confirmed shows in Sent at once, as it went out
// (the HTML body, the attachment's bytes, the Bcc), and the Node's copy the mirror brings later lands on the same
// message, replacing the local key: one message, one Sent membership.
func TestANodeSendShowsItsSentCopyAndTheMirrorReplacesIt(t *testing.T) {
	w := scenario(t, "node")
	account := w.accounts[0]
	pdf := []byte("%PDF node send")
	markdown := "Hello **there**"
	draft := w.storeDraft(sqlite.DraftRecord{ID: "drf_node_sent", AccountID: account, From: "user0@example.test",
		To: []string{"to@example.test"}, Cc: []string{}, Bcc: []string{"hidden@example.test"}, Subject: "Report",
		BodyPlain: "Hello there", BodyMarkdown: &markdown, CreatedBy: "local-user",
		Attachments: []sqlite.DraftAttachment{{ID: "a1", Filename: "report.pdf", MIMEType: "application/pdf", Data: pdf}}})
	d := w.sendDraft(draft.ID)
	if d.Outcome != router.OutcomeConfirmed || d.Route == nil || *d.Route != sqlite.MailIntentRouteNode {
		t.Fatalf("dispatch %+v", d)
	}
	id := coreidentity.SentMessageID(account, draft.ID)
	if mirrored, _ := coreidentity.MirrorMessageID(account, "<"+draft.ID+"@plainpost.local>", nil); mirrored != id {
		t.Fatalf("the mirror files the Node's copy as %s, not on the local copy %s", mirrored, id)
	}
	row := w.rows(`SELECT m.to_emails, m.bcc_emails, m.is_seen, m.mailbox_path, b.body_html FROM messages m
		JOIN message_bodies b ON b.message_id = m.id WHERE m.id = ?`, id)
	if len(row) != 1 {
		t.Fatal("no local Sent copy")
	}
	html, _ := row[0]["body_html"].(string)
	if row[0]["to_emails"] != "to@example.test" || row[0]["bcc_emails"] != "hidden@example.test" || row[0]["is_seen"] != int64(1) ||
		row[0]["mailbox_path"] != "Sent" || !strings.Contains(html, "<strong>there</strong>") {
		t.Fatalf("copy %v", row[0])
	}
	attachments := w.rows(`SELECT filename, hex(payload) AS payload FROM incoming_message_attachments WHERE message_id = ?`, id)
	if len(attachments) != 1 || attachments[0]["filename"] != "report.pdf" || attachments[0]["payload"] != strings.ToUpper(hex.EncodeToString(pdf)) {
		t.Fatalf("attachments %v", attachments)
	}
	memberships := w.rows(`SELECT mailbox_path, uid_validity, uid FROM mailbox_messages WHERE message_id = ?`, id)
	if len(memberships) != 1 || memberships[0]["mailbox_path"] != "Sent" || memberships[0]["uid_validity"] != int64(0) {
		t.Fatalf("local membership %v", memberships)
	}

	w.commitCopy("node-sent-1", id, "Sent", 41)
	if n := w.rows(`SELECT count(*) AS n FROM messages WHERE id = ? OR subject = 'Report'`, id)[0]["n"]; n != int64(1) {
		t.Fatalf("%v messages", n)
	}
	memberships = w.rows(`SELECT mailbox_path, uid_validity, uid FROM mailbox_messages WHERE message_id = ?`, id)
	if len(memberships) != 1 || memberships[0]["mailbox_path"] != "Sent" || memberships[0]["uid_validity"] != int64(1) || memberships[0]["uid"] != int64(41) {
		t.Fatalf("memberships after the mirror %v", memberships)
	}
}

func (w *world) sendPlainDraft(t *testing.T, draftID string) string {
	t.Helper()
	w.storeDraft(sqlite.DraftRecord{ID: draftID, AccountID: w.accounts[0], From: "user0@example.test", To: []string{"to@example.test"},
		Cc: []string{}, Bcc: []string{}, Subject: "Report", BodyPlain: "Hello", CreatedBy: "local-user"})
	if d := w.sendDraft(draftID); d.Outcome != router.OutcomeConfirmed {
		t.Fatalf("dispatch %+v", d)
	}
	return coreidentity.SentMessageID(w.accounts[0], draftID)
}

// A Node whose Sent folder isn't "Sent": once the mirror has shown the folder, the local copy goes in it; before,
// the copy's local folder goes when the mirror's copy arrives in the Node's Sent folder. No second Sent folder stays.
func TestANodeSendFilesItsCopyInTheNodesSentFolder(t *testing.T) {
	t.Run("known folder", func(t *testing.T) {
		w := scenario(t, "node")
		w.commitCopy("node-earlier", "msg_earlier", "Sent Items", 7)
		id := w.sendPlainDraft(t, "drf_known")
		memberships := w.rows(`SELECT mailbox_path, uid_validity FROM mailbox_messages WHERE message_id = ?`, id)
		if len(memberships) != 1 || memberships[0]["mailbox_path"] != "Sent Items" {
			t.Fatalf("local copy in %v", memberships)
		}
		w.commitCopy("node-sent", id, "Sent Items", 8)
		w.checkOneSentFolder(t, id, 8)
	})
	t.Run("not mirrored yet", func(t *testing.T) {
		w := scenario(t, "node")
		id := w.sendPlainDraft(t, "drf_unknown")
		w.commitCopy("node-sent", id, "Sent Items", 8)
		w.checkOneSentFolder(t, id, 8)
	})
}

func (w *world) checkOneSentFolder(t *testing.T, id string, uid int64) {
	t.Helper()
	memberships := w.rows(`SELECT mailbox_path, uid_validity, uid FROM mailbox_messages WHERE message_id = ?`, id)
	if len(memberships) != 1 || memberships[0]["mailbox_path"] != "Sent Items" || memberships[0]["uid"] != uid {
		t.Fatalf("memberships %v", memberships)
	}
	if row := w.rows(`SELECT mailbox_path FROM messages WHERE id = ?`, id); row[0]["mailbox_path"] != "Sent Items" {
		t.Fatalf("message in %v", row[0]["mailbox_path"])
	}
	folders := w.rows(`SELECT path FROM mailboxes WHERE account_id = ? AND special_use = '\Sent'`, w.accounts[0])
	if len(folders) != 1 || folders[0]["path"] != "Sent Items" {
		t.Fatalf("Sent folders %v", folders)
	}
}

// The mirror can bring the Node's copy before the router records the send's confirmation: the local copy then
// leaves it as it is, with no local key beside it.
func TestANodeSentCopyLeavesTheMirroredCopyThatCameFirst(t *testing.T) {
	w := scenario(t, "node")
	draftID := "drf_mirrored_first"
	id := coreidentity.SentMessageID(w.accounts[0], draftID)
	w.commitCopy("node-sent", id, "Sent", 41)
	w.sendPlainDraft(t, draftID)
	memberships := w.rows(`SELECT mailbox_path, uid_validity, uid FROM mailbox_messages WHERE message_id = ?`, id)
	if len(memberships) != 1 || memberships[0]["uid"] != int64(41) {
		t.Fatalf("memberships %v", memberships)
	}
	if subject := w.rows(`SELECT subject FROM messages WHERE id = ?`, id)[0]["subject"]; subject != "Hi" {
		t.Fatalf("subject %v, want the mirrored copy's", subject)
	}
}
