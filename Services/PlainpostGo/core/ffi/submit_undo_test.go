package ffi

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The undo requests over a seeded writer store (client-runtime A4, #34): MailboxAction's store-first route, its undo
// window and undo entry, CancelMailIntent, Undo and UndoStack. calls-intents.json pins what a fresh core answers.

const undoAccount = "acc-direct"

// Operation IDs are canonical lowercase UUIDs (the journal's rule).
const (
	opA4   = "0b4c7c1e-5a0d-4f6e-9c1a-7d2e3f4a5b6c"
	opSpam = "1c5d8d2f-6b1e-4a7f-8d2b-8e3f4a5b6c7d"
)

// seedDirectMessage gives the pure Direct account undoAccount the message id in its INBOX (no source row: Direct at
// generation 0; no registered account, so nothing it journals can leave).
func seedDirectMessage(t *testing.T, db *sqlite.DB, id string, uid int) {
	t.Helper()
	ctx := context.Background()
	if err := db.ExecForTest(ctx, `INSERT INTO messages (id, from_email, subject, preview, body_text, smart_category, mailbox_path, account_id,
		rfc_message_id, sent_at) VALUES (?, 'a@example.test', 'Hi', 'Hi', 'Hi', 'personal', 'INBOX', ?, ?, 0)`, id, undoAccount, "<"+id+"@example.test>"); err != nil {
		t.Fatal(err)
	}
	if err := db.ExecForTest(ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
		VALUES (?, 'INBOX', 7, ?, ?)`, undoAccount, uid, id); err != nil {
		t.Fatal(err)
	}
}

func callCore(t *testing.T, handle int64, request map[string]any) api.ResponseEnvelope {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"request": request})
	if err != nil {
		t.Fatal(err)
	}
	var response api.ResponseEnvelope
	if err := json.Unmarshal(Call(handle, raw), &response); err != nil {
		t.Fatal(err)
	}
	return response
}

func inboxCopies(t *testing.T, db *sqlite.DB, id string) int64 {
	t.Helper()
	rows, err := db.DumpRows(context.Background(), `SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND mailbox_path = 'INBOX'`, id)
	if err != nil {
		t.Fatal(err)
	}
	return rows[0]["count(*)"].(int64)
}

func undoStack(t *testing.T, handle int64) []api.UndoEntry {
	t.Helper()
	response := callCore(t, handle, map[string]any{"kind": "UndoStack"})
	if !response.Ok || response.Result.UndoStackResult == nil {
		t.Fatalf("UndoStack = %+v (error %+v)", response, response.Error)
	}
	return response.Result.UndoStackResult.Entries
}

func mailboxChangedFor(events *recorder, account string) int {
	n := 0
	for _, e := range events.snapshot() {
		if e.Event.MailboxChanged != nil && e.Event.MailboxChanged.AccountID == account {
			n++
		}
	}
	return n
}

func errorCode(response api.ResponseEnvelope) api.CoreErrorCode {
	if response.Error == nil {
		return ""
	}
	return response.Error.Code
}

// An archive with an undo window and an undo title is journaled and shown at once, stays inside its window, is
// cancelled exactly, and its entry stays on the stack until Undo marks it undone.
func TestMailboxActionStoreFirstWindowCancelAndStack(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "msg-a4", 41)

	before := time.Now()
	archived := submitIntent(t, handle, events, 1, map[string]any{"kind": "MailboxAction", "accountID": undoAccount, "messageID": "msg-a4",
		"action": "archive", "operationID": opA4, "undoWindowMs": 600000, "undoTitle": "Archived 1 conversation"})
	if !archived.Ok || archived.Result.MailIntentDispatch == nil {
		t.Fatalf("MailboxAction = %+v (error %+v)", archived, archived.Error)
	}
	d := archived.Result.MailIntentDispatch
	if d.OperationID != opA4 || d.State != api.MailIntentStatePending || d.Outcome != api.MailIntentDispatchOutcomeWaitingForNode ||
		d.Route != nil || d.UndoEntryID == nil || d.NotBefore == nil || *d.NotBefore < sqlite.TimeSeconds(before.Add(599*time.Second)) {
		t.Fatalf("dispatch %+v", d)
	}
	if inboxCopies(t, db, "msg-a4") != 0 {
		t.Fatal("the archive isn't shown at once")
	}
	if mailboxChangedFor(events, undoAccount) == 0 {
		t.Fatal("no MailboxChanged after the journal write")
	}
	stack := undoStack(t, handle)
	if len(stack) != 1 || stack[0].ID != *d.UndoEntryID || stack[0].Title != "Archived 1 conversation" || stack[0].State != api.UndoEntryStateOpen ||
		len(stack[0].OperationIDs) != 1 || stack[0].OperationIDs[0] != opA4 || math.Abs(stack[0].ExpiresAt-stack[0].CreatedAt-600) > 0.01 {
		t.Fatalf("stack %+v", stack)
	}
	read := callCore(t, handle, map[string]any{"kind": "MailIntents", "operationIDs": []string{opA4}})
	if !read.Ok || len(read.Result.MailIntentsResult.Intents) != 1 || read.Result.MailIntentsResult.Intents[0].NotBefore == nil {
		t.Fatalf("MailIntents = %+v", read)
	}

	// A retry with the same operation ID gets the stored row again, with no second entry.
	again := submitIntent(t, handle, events, 2, map[string]any{"kind": "MailboxAction", "accountID": undoAccount, "messageID": "msg-a4",
		"action": "archive", "operationID": opA4, "undoWindowMs": 600000, "undoTitle": "Archived 1 conversation"})
	if !again.Ok || again.Result.MailIntentDispatch.OperationID != opA4 || len(undoStack(t, handle)) != 1 {
		t.Fatalf("retry = %+v (error %+v)", again, again.Error)
	}

	cancelled := callCore(t, handle, map[string]any{"kind": "CancelMailIntent", "operationID": opA4})
	if !cancelled.Ok || cancelled.Result.MailIntentDispatch.Outcome != api.MailIntentDispatchOutcomeCancelled ||
		cancelled.Result.MailIntentDispatch.State != api.MailIntentStateFailed {
		t.Fatalf("CancelMailIntent = %+v (error %+v)", cancelled, cancelled.Error)
	}
	if inboxCopies(t, db, "msg-a4") != 1 {
		t.Fatal("the cancel didn't put the INBOX copy back")
	}
	read = callCore(t, handle, map[string]any{"kind": "MailIntents", "operationIDs": []string{opA4}})
	if record := read.Result.MailIntentsResult.Intents[0]; record.Withdrawal == nil || *record.Withdrawal != api.MailIntentRecordWithdrawalCancelled {
		t.Fatalf("record %+v", record)
	}
	if again := callCore(t, handle, map[string]any{"kind": "CancelMailIntent", "operationID": opA4}); errorCode(again) != api.CoreErrorCodeNotCancellable {
		t.Fatalf("second cancel = %+v", again)
	}

	// Undo of the entry finds its only change ended without effect: no steps, and the entry is undone.
	undone := submitIntent(t, handle, events, 3, map[string]any{"kind": "Undo", "entryID": *d.UndoEntryID, "actor": person})
	if !undone.Ok || undone.Result.UndoResult == nil || len(undone.Result.UndoResult.Steps) != 0 {
		t.Fatalf("Undo = %+v (error %+v)", undone, undone.Error)
	}
	if stack := undoStack(t, handle); len(stack) != 1 || stack[0].State != api.UndoEntryStateUndone {
		t.Fatalf("stack after undo %+v", stack)
	}
	if again := submitIntent(t, handle, events, 4, map[string]any{"kind": "Undo", "entryID": *d.UndoEntryID, "actor": person}); errorCode(again) != api.CoreErrorCodeAlreadyUndone {
		t.Fatalf("second undo = %+v", again)
	}
}

// Undo inside the window cancels the change; Undo of an entry past its 10 minutes is undo_expired.
func TestUndoCancelsInsideTheWindowAndExpires(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "msg-u1", 41)
	seedDirectMessage(t, db, "msg-u2", 42)
	perform := func(callID uint64, id string) string {
		response := submitIntent(t, handle, events, callID, map[string]any{"kind": "MailboxAction", "accountID": undoAccount, "messageID": id,
			"action": "delete", "undoWindowMs": 600000, "undoTitle": "Deleted"})
		if !response.Ok || response.Result.MailIntentDispatch.UndoEntryID == nil {
			t.Fatalf("MailboxAction = %+v (error %+v)", response, response.Error)
		}
		return *response.Result.MailIntentDispatch.UndoEntryID
	}
	if err := db.ExecForTest(context.Background(), `INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES ('mb-trash', ?, 'Trash', 'Trash', '\Trash')`, undoAccount); err != nil {
		t.Fatal(err)
	}
	first := perform(1, "msg-u1")
	undone := submitIntent(t, handle, events, 2, map[string]any{"kind": "Undo", "entryID": first, "actor": person})
	if !undone.Ok || len(undone.Result.UndoResult.Steps) != 1 || undone.Result.UndoResult.Steps[0].UndoneBy != api.UndoStepUndoneByCancel ||
		undone.Result.UndoResult.Steps[0].InverseOperationID != nil {
		t.Fatalf("Undo = %+v (error %+v)", undone, undone.Error)
	}
	if inboxCopies(t, db, "msg-u1") != 1 {
		t.Fatal("undo inside the window didn't put the message back")
	}

	second := perform(3, "msg-u2")
	if err := db.ExecForTest(context.Background(), `UPDATE undo_entries SET expires_at = 1 WHERE id = ?`, second); err != nil {
		t.Fatal(err)
	}
	if stack := undoStack(t, handle); stack[0].ID != second || stack[0].State != api.UndoEntryStateExpired {
		t.Fatalf("stack %+v", stack)
	}
	if expired := submitIntent(t, handle, events, 4, map[string]any{"kind": "Undo", "entryID": second, "actor": person}); errorCode(expired) != api.CoreErrorCodeUndoExpired {
		t.Fatalf("expired undo = %+v", expired)
	}
}

// The store-first route's checks: the message's account, the source generation, a Junk folder for Mark as Spam, a
// Trash folder for a delete; and Mark as Spam journals a move to the account's Junk.
func TestMailboxActionStoreFirstChecks(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "msg-c1", 41)
	action := func(callID uint64, extra map[string]any) api.ResponseEnvelope {
		request := map[string]any{"kind": "MailboxAction", "accountID": undoAccount, "messageID": "msg-c1", "action": "markAsJunk", "undoWindowMs": 600000}
		for k, v := range extra {
			request[k] = v
		}
		return submitIntent(t, handle, events, callID, request)
	}
	if r := action(1, map[string]any{"accountID": "acc-other"}); errorCode(r) != api.CoreErrorCodeWrongAccount {
		t.Fatalf("another account = %+v", r)
	}
	if r := action(2, map[string]any{"expectedSourceGeneration": 3}); errorCode(r) != api.CoreErrorCodeStoreRefused ||
		r.Error.StoreRefusal == nil || *r.Error.StoreRefusal != api.StoreRefusalGenerationConflict {
		t.Fatalf("another generation = %+v", r)
	}
	if r := action(3, nil); errorCode(r) != api.CoreErrorCodeMailRefused {
		t.Fatalf("no Junk folder = %+v", r)
	}
	if r := action(4, map[string]any{"action": "delete"}); errorCode(r) != api.CoreErrorCodeMailRefused {
		t.Fatalf("no Trash folder = %+v", r)
	}
	if err := db.ExecForTest(context.Background(), `INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES ('mb-junk', ?, 'Spam', 'Spam', '\Junk')`, undoAccount); err != nil {
		t.Fatal(err)
	}
	spam := action(5, map[string]any{"expectedSourceGeneration": 0, "operationID": opSpam})
	if !spam.Ok || spam.Result.MailIntentDispatch.UndoEntryID != nil {
		t.Fatalf("Mark as Spam = %+v (error %+v)", spam, spam.Error)
	}
	record := journaledIntent(t, db, opSpam)
	if record.Kind != sqlite.MailIntentMove || record.ArchiveMailbox == nil || *record.ArchiveMailbox != "Spam" {
		t.Fatalf("record %+v", record)
	}
	if len(undoStack(t, handle)) != 0 {
		t.Fatal("no undoTitle, yet an undo entry")
	}
}

// Config.Ended's handler: a change a pass ended is MailIntentEnded with what its request would have answered.
func TestIntentEndedIsAnEvent(t *testing.T) {
	events := newRecorder()
	handle, _ := openIntentCore(t, "", events)
	route := sqlite.MailIntentRouteDirect
	lookup(handle).intentEnded(undoAccount, router.Dispatch{OperationID: "op-e", Route: &route, State: sqlite.MailIntentFailed,
		Outcome: router.OutcomeFailed, Failure: "Couldn't move to Projects: the folder no longer exists."})
	event := events.waitFor(t, "MailIntentEnded", func(e api.EventEnvelope) bool { return e.Event.MailIntentEnded != nil })
	ended := event.Event.MailIntentEnded
	if ended.AccountID != undoAccount || ended.Dispatch.OperationID != "op-e" || ended.Dispatch.Outcome != api.MailIntentDispatchOutcomeFailed ||
		ended.Dispatch.Failure == nil || *ended.Dispatch.Failure != "Couldn't move to Projects: the folder no longer exists." {
		t.Fatalf("event %+v", ended)
	}
}
