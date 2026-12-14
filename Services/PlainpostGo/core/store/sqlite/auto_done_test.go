//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Auto Done's log (auto_done.go): its reasons, the sync's leftInbox, the person's kept, and auto_done.v1.

const (
	autoDoneTestLabel   = "lbl-promo"
	autoDoneTestAccount = "acc-direct"
	autoDoneTestNodeAcc = "acc-node"
	autoDoneTestNode    = "0a1b2c3d-0000-4000-8000-000000000001"
)

func autoDoneStore(t *testing.T) *DB {
	t.Helper()
	db := openStore(t, t.TempDir(), store.Writer)
	autoDoneExec(t, db, `INSERT INTO mail_labels (id, title, normalized_title, description, smart_inbox_enabled, created_at, updated_at, auto_done)
		VALUES (?, 'Promotions', 'promotions', 'Offers', 1, 0, 0, 1)`, autoDoneTestLabel)
	return db
}

func autoDoneExec(t *testing.T, db *DB, query string, args ...any) {
	t.Helper()
	if err := db.ExecForTest(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func autoDoneReason(t *testing.T, db *DB, id string) string {
	t.Helper()
	rows, err := db.DumpRows(context.Background(), `SELECT reason FROM auto_done_log WHERE message_id = ?`, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		return ""
	}
	return rows[0]["reason"].(string)
}

func labelForAutoDone(t *testing.T, db *DB, id string) {
	t.Helper()
	autoDoneExec(t, db, `INSERT INTO message_label_assignments (message_id, label_id, source_kind, source_id, created_at)
		VALUES (?, ?, 'smartInbox', '', 0)`, id, autoDoneTestLabel)
}

// A Direct sync that sees a labelled message leave the Inbox keeps it from Auto Done (leftInbox); an unlabelled one,
// or one with another Inbox copy, is left alone. MarkAutoDone makes a leftInbox row done, once.
func TestAutoDoneLeftInboxFromTheSync(t *testing.T) {
	db := autoDoneStore(t)
	ctx := context.Background()
	if _, _, err := db.RecordMailboxGeneration(ctx, autoDoneTestAccount, "INBOX", 7); err != nil {
		t.Fatal(err)
	}
	sent := TimeSeconds(time.Now().Add(time.Minute))
	commit := store.SyncPageCommit{AccountID: autoDoneTestAccount, MailboxPath: "INBOX", UIDValidity: 7,
		Cursor: store.MailboxSyncCursor{UIDValidity: 7}, Now: sent}
	for i, id := range []string{"m-left", "m-plain"} {
		rfc := "<" + id + "@example.test>"
		commit.Messages = append(commit.Messages, store.IncomingMessage{UID: uint32(i + 1), ID: id, FromEmail: "a@example.test",
			Subject: "Hi", Preview: "Hi", BodyText: "Hi", SmartCategory: "personal", RFCMessageID: &rfc, ThreadSubject: "hi",
			Participants: []string{"a@example.test"}, SentAt: &sent, SearchIdentifiers: []string{rfc}})
	}
	if _, err := db.CommitSyncPage(ctx, commit, nil); err != nil {
		t.Fatal(err)
	}
	autoDoneExec(t, db, `UPDATE messages SET sent_at = ?`, sent)
	labelForAutoDone(t, db, "m-left")
	removal := store.SyncPageCommit{AccountID: autoDoneTestAccount, MailboxPath: "INBOX", UIDValidity: 7, Removed: []uint32{1, 2},
		Cursor: store.MailboxSyncCursor{UIDValidity: 7}, Now: sent}
	if _, err := db.CommitSyncPage(ctx, removal, nil); err != nil {
		t.Fatal(err)
	}
	if got := autoDoneReason(t, db, "m-left"); got != AutoDoneLeftInbox {
		t.Fatalf("m-left = %q, want leftInbox", got)
	}
	if got := autoDoneReason(t, db, "m-plain"); got != "" {
		t.Fatalf("m-plain = %q: it carries no Auto Done label", got)
	}
	if fresh, err := db.MarkAutoDone(ctx, "m-left", autoDoneTestLabel, autoDoneTestAccount); err != nil || !fresh {
		t.Fatalf("MarkAutoDone over leftInbox = %t, %v", fresh, err)
	}
	if fresh, err := db.MarkAutoDone(ctx, "m-left", autoDoneTestLabel, autoDoneTestAccount); err != nil || fresh {
		t.Fatalf("MarkAutoDone again = %t, %v", fresh, err)
	}
	if got := autoDoneReason(t, db, "m-left"); got != AutoDoneDone {
		t.Fatalf("m-left = %q, want done", got)
	}
}

// The person's move back to the Inbox keeps a message Auto Done acted on, or one with an Auto Done label; others
// get no row. Any row keeps a message out of AutoDoneCandidates.
func TestAutoDoneKeptAndCandidates(t *testing.T) {
	db := autoDoneStore(t)
	ctx := context.Background()
	sent := TimeSeconds(time.Now().Add(time.Minute))
	for i, id := range []string{"m-done", "m-labelled", "m-plain", "m-left"} {
		autoDoneExec(t, db, `INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, sent_at)
			VALUES (?, ?, ?, 'a@example.test', 'S', '', 'personal', 'INBOX', ?)`, id, autoDoneTestAccount, "t-"+id, sent)
		autoDoneExec(t, db, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, 'INBOX', 7, ?, ?)`,
			autoDoneTestAccount, i+1, id)
		if id != "m-plain" {
			labelForAutoDone(t, db, id)
		}
	}
	if _, err := db.MarkAutoDone(ctx, "m-done", autoDoneTestLabel, autoDoneTestAccount); err != nil {
		t.Fatal(err)
	}
	autoDoneExec(t, db, `INSERT INTO auto_done_log (message_id, label_id, account_id, done_at, reason) VALUES ('m-left', ?, ?, 0, 'leftInbox')`,
		autoDoneTestLabel, autoDoneTestAccount)
	candidates, err := db.AutoDoneCandidates(ctx, TriageContext{}, 10, nil)
	if err != nil || len(candidates) != 1 || candidates[0].MessageID != "m-labelled" {
		t.Fatalf("candidates = %+v, %v: any row keeps a message out", candidates, err)
	}
	written, err := db.MarkAutoDoneKept(ctx, []string{"m-done", "m-labelled", "m-plain", "m-missing"})
	if err != nil || written != 2 {
		t.Fatalf("MarkAutoDoneKept = %d, %v", written, err)
	}
	for id, want := range map[string]string{"m-done": AutoDoneKept, "m-labelled": AutoDoneKept, "m-plain": "", "m-left": AutoDoneLeftInbox} {
		if got := autoDoneReason(t, db, id); got != want {
			t.Fatalf("%s = %q, want %q", id, got, want)
		}
	}
	if candidates, err := db.AutoDoneCandidates(ctx, TriageContext{}, 10, nil); err != nil || len(candidates) != 0 {
		t.Fatalf("candidates after kept = %+v, %v", candidates, err)
	}
	logged, err := db.AutoDoneLogged(ctx, []string{"m-done", "m-labelled", "m-plain", "m-left"})
	if err != nil || len(logged) != 3 {
		t.Fatalf("AutoDoneLogged = %v, %v: every reason is logged", logged, err)
	}
}

// seedAutoDoneNodeAccount makes autoDoneTestNodeAcc Node-backed with message id linked to Node message node.
func seedAutoDoneNodeAccount(t *testing.T, db *DB) {
	t.Helper()
	autoDoneExec(t, db, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
		VALUES (?, 'node_backed', 'node', ?, 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', 'me@example.test', 1, 0)`, autoDoneTestNodeAcc, autoDoneTestNode)
}

func linkAutoDoneNodeMessage(t *testing.T, db *DB, id, node string) {
	t.Helper()
	autoDoneExec(t, db, `INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, sent_at)
		VALUES (?, ?, 't', 'a@example.test', 'S', '', 'personal', 'INBOX', 0)`, id, autoDoneTestNodeAcc)
	autoDoneExec(t, db, `INSERT INTO node_mirror_message_links (account_id, node_message_id, message_id, hydration_state) VALUES (?, ?, ?, 'complete')`,
		autoDoneTestNodeAcc, node, id)
}

// A Node-backed account's done and kept go to its Node as auto_done.v1, keyed by the Node message; a Direct
// account's stay on the device. A pulled record adds a row for the local copy (first write wins), waits (parked)
// until the message is mirrored here, and its tombstone removes nothing.
func TestAutoDoneRecordsThroughTheNode(t *testing.T) {
	db := autoDoneStore(t)
	ctx := context.Background()
	seedAutoDoneNodeAccount(t, db)
	linkAutoDoneNodeMessage(t, db, "m-node", "node-1")
	if _, err := db.MarkAutoDone(ctx, "m-node", autoDoneTestLabel, autoDoneTestNodeAcc); err != nil {
		t.Fatal(err)
	}
	if _, err := db.MarkAutoDone(ctx, "m-direct", autoDoneTestLabel, autoDoneTestAccount); err != nil {
		t.Fatal(err)
	}
	node := UserRecordNode{ID: autoDoneTestNode}
	pending, err := db.UserRecordPendingChanges(ctx, node, triage.AutoDoneRecordKind)
	if err != nil || len(pending) != 1 || pending[0].RecordID != triage.AutoDoneRecordID("node-1") {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	record, err := triage.DecodeAutoDoneRecord(pending[0].Payload)
	if err != nil || record.MessageID != "node-1" || record.Reason != triage.AutoDoneReasonDone || record.LabelID != autoDoneTestLabel {
		t.Fatalf("record = %+v, %v", record, err)
	}
	if personal, _ := db.UserRecordPendingChanges(ctx, UserRecordNode{Personal: true}, triage.AutoDoneRecordKind); len(personal) != 0 {
		t.Fatalf("a Direct account's row went out: %+v", personal)
	}

	pulled := func(nodeMessage, reason string, revision int64) RemoteUserRecord {
		payload, err := triage.EncodeAutoDoneRecord(triage.AutoDoneRecord{MessageID: nodeMessage, LabelID: autoDoneTestLabel, Reason: reason, At: 1000})
		if err != nil {
			t.Fatal(err)
		}
		return RemoteUserRecord{RecordID: triage.AutoDoneRecordID(nodeMessage), Revision: revision, Payload: payload}
	}
	linkAutoDoneNodeMessage(t, db, "m-elsewhere", "node-2")
	if _, err := db.ApplyRemoteUserRecords(ctx, node, triage.AutoDoneRecordKind, []RemoteUserRecord{
		pulled("node-2", triage.AutoDoneReasonKept, 1), pulled("node-3", triage.AutoDoneReasonDone, 2), pulled("node-1", triage.AutoDoneReasonKept, 3),
	}); err != nil {
		t.Fatal(err)
	}
	if got := autoDoneReason(t, db, "m-elsewhere"); got != AutoDoneKept {
		t.Fatalf("m-elsewhere = %q, want the pulled kept", got)
	}
	if got := autoDoneReason(t, db, "m-node"); got != AutoDoneDone {
		t.Fatalf("m-node = %q: the row here wins", got)
	}
	// node-3 isn't mirrored here yet: parked, then applied once it is.
	linkAutoDoneNodeMessage(t, db, "m-later", "node-3")
	if _, err := db.RetryParkedUserRecords(ctx, node, triage.AutoDoneRecordKind); err != nil {
		t.Fatal(err)
	}
	if got := autoDoneReason(t, db, "m-later"); got != AutoDoneDone {
		t.Fatalf("m-later = %q, want the parked record applied", got)
	}
	// The Node's retention ends the record; the device keeps its row.
	if _, err := db.ApplyRemoteUserRecords(ctx, node, triage.AutoDoneRecordKind, []RemoteUserRecord{
		{RecordID: triage.AutoDoneRecordID("node-2"), Revision: 4, Deleted: true},
	}); err != nil {
		t.Fatal(err)
	}
	if got := autoDoneReason(t, db, "m-elsewhere"); got != AutoDoneKept {
		t.Fatalf("m-elsewhere after the tombstone = %q", got)
	}
}

// A row carried from before schema 35 is done.
func TestAutoDoneLogRowsBeforeTheReasonAreDone(t *testing.T) {
	db := autoDoneStore(t)
	autoDoneExec(t, db, `INSERT INTO auto_done_log (message_id, label_id, account_id, done_at) VALUES ('m-old', ?, ?, 0)`,
		autoDoneTestLabel, autoDoneTestAccount)
	if got := autoDoneReason(t, db, "m-old"); got != AutoDoneDone {
		t.Fatalf("m-old = %q", got)
	}
}

// autoDoneSyncInbox commits a Direct Inbox page holding id at uid (a new message, or the same one again).
func autoDoneSyncInbox(t *testing.T, db *DB, id string, uid uint32, sent float64) {
	t.Helper()
	rfc := "<" + id + "@example.test>"
	commit := store.SyncPageCommit{AccountID: autoDoneTestAccount, MailboxPath: "INBOX", UIDValidity: 7,
		Cursor: store.MailboxSyncCursor{UIDValidity: 7}, Now: sent, Messages: []store.IncomingMessage{{UID: uid, ID: id,
			FromEmail: "a@example.test", Subject: "Hi", Preview: "Hi", BodyText: "Hi", SmartCategory: "personal", RFCMessageID: &rfc,
			ThreadSubject: "hi", Participants: []string{"a@example.test"}, SentAt: &sent, SearchIdentifiers: []string{rfc}}}}
	if _, err := db.CommitSyncPage(context.Background(), commit, nil); err != nil {
		t.Fatal(err)
	}
}

func autoDoneApplyOp(t *testing.T, db *DB, family OpFamily, op map[string]any) {
	t.Helper()
	raw, err := json.Marshal(op)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ApplyOps(context.Background(), family, []json.RawMessage{raw}, time.Now); err != nil {
		t.Fatalf("%v: %v", op["kind"], err)
	}
}

// A store-first change on this device takes the Inbox copy out before any sync (finding: the sync then no longer
// finds it, so it wrote no row): the change itself writes leftInbox, so a later move back to the Inbox elsewhere
// (webmail) is not marked Done again. A done or kept row stays as it is, and a change that keeps the Inbox copy
// (a star) writes none.
func TestAutoDoneLeftInboxFromAStoreFirstChange(t *testing.T) {
	db := autoDoneStore(t)
	ctx := context.Background()
	if _, _, err := db.RecordMailboxGeneration(ctx, autoDoneTestAccount, "INBOX", 7); err != nil {
		t.Fatal(err)
	}
	sent := TimeSeconds(time.Now().Add(time.Minute))
	for i, id := range []string{"m-held", "m-kept", "m-starred", "m-moved"} {
		autoDoneSyncInbox(t, db, id, uint32(i+1), sent)
		labelForAutoDone(t, db, id)
	}
	autoDoneExec(t, db, `UPDATE messages SET sent_at = ?`, sent)
	autoDoneExec(t, db, `INSERT INTO auto_done_log (message_id, label_id, account_id, done_at, reason) VALUES ('m-kept', ?, ?, 0, 'kept')`,
		autoDoneTestLabel, autoDoneTestAccount)
	journal := func(op, kind, id string) {
		autoDoneApplyOp(t, db, FamilyDirect, map[string]any{"kind": "JournalDirectMailIntent", "operationID": op, "accountID": autoDoneTestAccount,
			"intentKind": kind, "messageID": id, "now": sent})
	}
	journal("00000000-0000-4000-8000-0000000000a1", "archive", "m-held")
	journal("00000000-0000-4000-8000-0000000000a2", "archive", "m-kept")
	journal("00000000-0000-4000-8000-0000000000a3", "flag", "m-starred")
	// The Direct engine's provider-first move (no operation ID) takes the copy out in its confirmed write.
	if _, _, _, err := db.ApplyConfirmedAction(ctx, ConfirmedAction{Kind: ConfirmedMove, Destination: "Archive",
		Membership: Membership{AccountID: autoDoneTestAccount, MailboxPath: "INBOX", UIDValidity: 7, UID: 4, MessageID: "m-moved"}}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"m-held": AutoDoneLeftInbox, "m-kept": AutoDoneKept, "m-starred": "", "m-moved": AutoDoneLeftInbox} {
		if got := autoDoneReason(t, db, id); got != want {
			t.Fatalf("%s = %q, want %q", id, got, want)
		}
	}
	// Moved back in webmail: the sync brings it into the Inbox under a new UID.
	autoDoneSyncInbox(t, db, "m-held", 9, sent)
	candidates, err := db.AutoDoneCandidates(ctx, TriageContext{}, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range candidates {
		if c.MessageID == "m-held" {
			t.Fatalf("candidates = %+v: the message the person archived came back and is marked Done again", candidates)
		}
	}
}

// The Node mirror notes leftInbox when a commit takes the Inbox copy away for good (it was archived on the Node),
// not when the Inbox copy only changes its UID (a Node UIDVALIDITY reset, a placeholder replaced): that mail never
// left, and a row would keep it from Auto Done for good.
func TestAutoDoneLeftInboxFromTheNodeMirror(t *testing.T) {
	db := autoDoneStore(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	sent := TimeSeconds(time.Now().Add(time.Minute))
	message := func(id string) map[string]any {
		m := mmMessage(id)
		m["sentAt"] = sent
		return m
	}
	for i, id := range []string{"m-renumbered", "m-archived"} {
		mmApply(t, db, mmCommit{message: message(id), nodeMessage: "node-" + id,
			memberships: []map[string]any{mmMembership("INBOX", 7, int64(i+1))}}.op())
		labelForAutoDone(t, db, id)
	}
	// Re-coordination without content (SyncMirroredMemberships) and a full commit alike.
	mmApply(t, db, map[string]any{"kind": "SyncMirroredMemberships", "scope": mmDefaultScope, "nodeMessageID": "node-m-renumbered",
		"memberships": []map[string]any{mmMembership("INBOX", 8, 41)}})
	mmApply(t, db, mmCommit{message: message("m-renumbered"), nodeMessage: "node-m-renumbered",
		memberships: []map[string]any{mmMembership("INBOX", 9, 42)}}.op())
	mmApply(t, db, map[string]any{"kind": "SyncMirroredMemberships", "scope": mmDefaultScope, "nodeMessageID": "node-m-archived",
		"memberships": []map[string]any{mmMembership("Archive", 7, 9)}})
	if got := mmMemberships(t, db, "m-renumbered"); len(got) != 1 || !strings.HasPrefix(got[0], "INBOX|9|42") {
		t.Fatalf("m-renumbered copies = %v", got)
	}
	// A Node-backed account's store-first archive on this device (E) takes the Inbox copy out before the mirror sees
	// anything: the change itself notes it.
	mmApply(t, db, mmCommit{message: message("m-pressed-e"), nodeMessage: "node-m-pressed-e",
		memberships: []map[string]any{mmMembership("INBOX", 7, 3)}}.op())
	labelForAutoDone(t, db, "m-pressed-e")
	autoDoneApplyOp(t, db, FamilyQueued, map[string]any{"kind": "ShowQueuedMailChange", "operationID": "00000000-0000-4000-8000-0000000000b1",
		"intentKind": "archive", "messageID": "m-pressed-e", "now": sent})
	for id, want := range map[string]string{"m-renumbered": "", "m-archived": AutoDoneLeftInbox, "m-pressed-e": AutoDoneLeftInbox} {
		if got := autoDoneReason(t, db, id); got != want {
			t.Fatalf("%s = %q, want %q", id, got, want)
		}
	}
}

// auto_done.v1's order: a record pulled before its Node message is mirrored here waits (parked) and applies once the
// mirror links the message; a later kept for the same message doesn't replace the done that came first (first write
// wins); the person's own move back here still makes it kept.
func TestAutoDoneRecordImportOrder(t *testing.T) {
	db := autoDoneStore(t)
	ctx := context.Background()
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	node := UserRecordNode{ID: mmNode}
	pulled := func(reason string, revision int64) RemoteUserRecord {
		payload, err := triage.EncodeAutoDoneRecord(triage.AutoDoneRecord{MessageID: "node-9", LabelID: autoDoneTestLabel, Reason: reason, At: 1000})
		if err != nil {
			t.Fatal(err)
		}
		return RemoteUserRecord{RecordID: triage.AutoDoneRecordID("node-9"), Revision: revision, Payload: payload}
	}
	if _, err := db.ApplyRemoteUserRecords(ctx, node, triage.AutoDoneRecordKind, []RemoteUserRecord{pulled(triage.AutoDoneReasonDone, 1)}); err != nil {
		t.Fatal(err)
	}
	if rows, err := db.DumpRows(ctx, `SELECT COUNT(*) AS n FROM auto_done_log`); err != nil || rows[0]["n"].(int64) != 0 {
		t.Fatalf("rows before the message is here = %v, %v", rows, err)
	}
	mmApply(t, db, mmCommit{message: mmMessage("m-9"), nodeMessage: "node-9", memberships: []map[string]any{mmMembership("INBOX", 7, 9)}}.op())
	if _, err := db.RetryParkedUserRecords(ctx, node, triage.AutoDoneRecordKind); err != nil {
		t.Fatal(err)
	}
	if got := autoDoneReason(t, db, "m-9"); got != AutoDoneDone {
		t.Fatalf("m-9 after its mirror link = %q, want the parked done", got)
	}
	if _, err := db.ApplyRemoteUserRecords(ctx, node, triage.AutoDoneRecordKind, []RemoteUserRecord{pulled(triage.AutoDoneReasonKept, 2)}); err != nil {
		t.Fatal(err)
	}
	if got := autoDoneReason(t, db, "m-9"); got != AutoDoneDone {
		t.Fatalf("m-9 after a later kept = %q: the first write wins", got)
	}
	if written, err := db.MarkAutoDoneKept(ctx, []string{"m-9"}); err != nil || written != 1 {
		t.Fatalf("MarkAutoDoneKept = %d, %v", written, err)
	}
	if got := autoDoneReason(t, db, "m-9"); got != AutoDoneKept {
		t.Fatalf("m-9 after the person's move back = %q, want kept", got)
	}
}
