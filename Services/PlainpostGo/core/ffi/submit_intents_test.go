package ffi

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The router's requests over a seeded writer store (P6-r1): calls-intents.json pins the refusals a fresh core gives;
// these need rows.

const intentAccount = "acc-node"

// openIntentCore opens a writer core on dir (a fresh one when ""), and returns its store.
func openIntentCore(t *testing.T, dir string, events *recorder) (int64, *sqlite.DB) {
	t.Helper()
	if dir == "" {
		dir = t.TempDir()
	}
	raw, err := json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "writer", "dataDir": dir, "channelActor": testChannelActor})
	if err != nil {
		t.Fatal(err)
	}
	handle := Open(raw, events.host())
	if handle <= 0 {
		t.Fatalf("Open = %d", handle)
	}
	t.Cleanup(func() { Close(handle) })
	return handle, lookup(handle).sync.store
}

func applyIntentOp(t *testing.T, db *sqlite.DB, family sqlite.OpFamily, op map[string]any) {
	t.Helper()
	raw, err := json.Marshal(op)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ApplyOps(context.Background(), family, []json.RawMessage{raw}, time.Now); err != nil {
		t.Fatalf("%s: %v", op["kind"], err)
	}
}

// seedNodeAccount makes intentAccount Node-backed in mode (node or fallback) with message msgID mirrored from its
// Node, as the router's world does.
func seedNodeAccount(t *testing.T, db *sqlite.DB, mode, msgID string) {
	t.Helper()
	logical := identity.EncodeLogicalMailboxID(nodetest.AccountLogical(0))
	nodeID, identityAddress := nodetest.VectorNode, "user0@example.test"
	source := sqlite.AccountMailSource{AccountID: intentAccount, Kind: "node_backed", Mode: &mode, NodeID: &nodeID,
		LogicalMailboxID: &logical, ProviderIdentity: &identityAddress, Generation: 1}
	applyIntentOp(t, db, sqlite.FamilyJournal, map[string]any{"kind": "ReplaceMailSource", "source": source, "expectedGeneration": 0,
		"deliveryJobsUnresolved": false, "jobsUnresolved": false, "deletionPending": false})
	scope := map[string]any{"accountID": intentAccount, "nodeID": nodeID, "logicalMailboxID": logical}
	message := map[string]any{"id": msgID, "from": "a@example.test", "subject": "Hi", "preview": "Hi", "body": "Hi", "isSeen": false,
		"mailboxPath": "INBOX", "isDeleted": false, "references": []string{}, "to": []string{"b@example.test"}, "cc": []string{}}
	membership := map[string]any{"key": map[string]any{"accountID": intentAccount, "mailboxPath": "INBOX", "uidValidity": 1, "uid": 41}, "flags": []string{}}
	applyIntentOp(t, db, sqlite.FamilyMirror, map[string]any{"kind": "CommitMirroredMessage", "message": message,
		"metadata": map[string]any{"to": []string{}, "cc": []string{}, "bcc": []string{}, "attachments": []any{}, "messageIdentifiers": []string{}},
		"scope":    scope, "nodeMessageID": "node-" + msgID, "memberships": []any{membership}, "notification": map[string]any{"kind": "ineligible"},
		"preserveExistingBodies": false, "hydration": "complete", "nodeAttachmentIDs": []string{}})
	bootstrap := map[string]any{"accountID": intentAccount, "nodeID": nodeID, "logicalMailboxID": logical, "snapshotCursor": "", "complete": true,
		"reconcileState": "none", "snapshotGeneration": 0, "sweepPending": false, "needsReseed": false, "everComplete": true}
	applyIntentOp(t, db, sqlite.FamilyMirror, map[string]any{"kind": "SaveNodeMirrorAccountBootstrap", "bootstrap": bootstrap, "accountExists": true})
}

func submitIntent(t *testing.T, handle int64, events *recorder, callID uint64, request map[string]any) api.ResponseEnvelope {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"request": request})
	if err != nil {
		t.Fatal(err)
	}
	Submit(handle, callID, raw)
	return events.callResult(t, callID)
}

func journaledIntent(t *testing.T, db *sqlite.DB, operationID string) sqlite.MailIntentRecord {
	t.Helper()
	record, err := db.MailIntent(context.Background(), operationID)
	if err != nil || record == nil {
		t.Fatalf("MailIntent(%s) = %v, %v", operationID, record, err)
	}
	return *record
}

// A node-mode change with no Node client attached (NodeClientStart is P6-h0's) is journaled and waits: pending,
// waitingForNode, no route.
func TestPerformMailIntentWaitsForTheNodeWithNoClient(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedNodeAccount(t, db, "node", "msg-1")
	const operationID = "6a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	response := submitIntent(t, handle, events, 1, map[string]any{"kind": "PerformMailIntent", "messageID": "msg-1", "intent": "flag",
		"operationID": operationID})
	if !response.Ok || response.Result == nil || response.Result.MailIntentDispatch == nil {
		t.Fatalf("PerformMailIntent = %+v (error %+v)", response, response.Error)
	}
	dispatch := response.Result.MailIntentDispatch
	if dispatch.OperationID != operationID || dispatch.State != api.MailIntentStatePending ||
		dispatch.Outcome != api.MailIntentDispatchOutcomeWaitingForNode || dispatch.Route != nil || dispatch.Failure != nil {
		t.Fatalf("dispatch = %+v", dispatch)
	}
	record := journaledIntent(t, db, operationID)
	if record.AccountID != intentAccount || record.Kind != sqlite.MailIntentFlag || record.State != sqlite.MailIntentPending ||
		record.MessageID == nil || *record.MessageID != "msg-1" {
		t.Fatalf("journal row = %+v", record)
	}
	// The same operation ID again is the stored row, not a second one.
	again := submitIntent(t, handle, events, 2, map[string]any{"kind": "PerformMailIntent", "messageID": "msg-1", "intent": "flag",
		"operationID": operationID})
	if !again.Ok || again.Result.MailIntentDispatch.OperationID != operationID || again.Result.MailIntentDispatch.State != api.MailIntentStatePending {
		t.Fatalf("retried PerformMailIntent = %+v (error %+v)", again, again.Error)
	}
	// Without an operation ID the router mints one.
	fresh := submitIntent(t, handle, events, 3, map[string]any{"kind": "PerformMailIntent", "messageID": "msg-1", "intent": "mark_read"})
	if !fresh.Ok || fresh.Result.MailIntentDispatch.OperationID == "" || fresh.Result.MailIntentDispatch.OperationID == operationID {
		t.Fatalf("PerformMailIntent without an operation ID = %+v (error %+v)", fresh, fresh.Error)
	}
	journaledIntent(t, db, fresh.Result.MailIntentDispatch.OperationID)
}

// A Node draft save with no client attached waits too.
func TestSaveNodeDraftIntentWaitsForTheNodeWithNoClient(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedNodeAccount(t, db, "node", "msg-1")
	if _, _, err := db.SaveDraft(context.Background(), sqlite.DraftRecord{ID: "drf_intent", AccountID: intentAccount, From: "user0@example.test",
		To: []string{"to@example.test"}, Cc: []string{}, Bcc: []string{}, Subject: "Intent", BodyPlain: "Hi", CreatedBy: "local-user"}, nil); err != nil {
		t.Fatal(err)
	}
	response := submitIntent(t, handle, events, 1, map[string]any{"kind": "SaveNodeDraft", "draftID": "drf_intent"})
	if !response.Ok || response.Result.MailIntentDispatch == nil {
		t.Fatalf("SaveNodeDraft = %+v (error %+v)", response, response.Error)
	}
	dispatch := response.Result.MailIntentDispatch
	if dispatch.State != api.MailIntentStatePending || dispatch.Outcome != api.MailIntentDispatchOutcomeWaitingForNode || dispatch.SavedRevision != nil {
		t.Fatalf("dispatch = %+v", dispatch)
	}
	record := journaledIntent(t, db, dispatch.OperationID)
	if record.Kind != sqlite.MailIntentSaveDraft || record.DraftID == nil || *record.DraftID != "drf_intent" {
		t.Fatalf("journal row = %+v", record)
	}
}

// Client-runtime slice A2: a pure Direct account's message change is journaled and goes the router's Direct account
// route (router-v1's direct cases); its draft save still never reaches the journal: store_refused
// (generationConflict), as MailboxAction answers a Node-backed one.
func TestIntentsOfADirectAccount(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	ctx := context.Background()
	if err := db.ExecForTest(ctx, `INSERT INTO messages (id, from_email, subject, preview, body_text, smart_category, mailbox_path, account_id,
		rfc_message_id, sent_at) VALUES ('msg-direct', 'a@example.test', 'Hi', 'Hi', 'Hi', 'personal', 'INBOX', 'acc-direct', '<d@example.test>', 0)`); err != nil {
		t.Fatal(err)
	}
	if err := db.ExecForTest(ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
		VALUES ('acc-direct', 'INBOX', 7, 41, 'msg-direct')`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.SaveDraft(ctx, sqlite.DraftRecord{ID: "drf_direct", AccountID: "acc-direct", From: "d@example.test",
		To: []string{}, Cc: []string{}, Bcc: []string{}, Subject: "Direct", BodyPlain: "Hi", CreatedBy: "local-user"}, nil); err != nil {
		t.Fatal(err)
	}
	performed := submitIntent(t, handle, events, 1, map[string]any{"kind": "PerformMailIntent", "messageID": "msg-direct", "intent": "archive"})
	if !performed.Ok || performed.Result == nil || performed.Result.MailIntentDispatch == nil {
		t.Fatalf("PerformMailIntent = %+v (error %+v)", performed, performed.Error)
	}
	rows, err := db.MailIntents(ctx, "acc-direct", sqlite.MailIntentPending, sqlite.MailIntentDispatching, sqlite.MailIntentConfirmed,
		sqlite.MailIntentFailed)
	if err != nil || len(rows) != 1 {
		t.Fatalf("journal rows = %v, %v", rows, err)
	}
	saved := submitIntent(t, handle, events, 2, map[string]any{"kind": "SaveNodeDraft", "draftID": "drf_direct"})
	if saved.Ok || saved.Error.Code != api.CoreErrorCodeStoreRefused || saved.Error.StoreRefusal == nil ||
		*saved.Error.StoreRefusal != api.StoreRefusalGenerationConflict {
		t.Fatalf("SaveNodeDraft = %+v (error %+v)", saved, saved.Error)
	}
}

// Restart recovery's cutoff is the writer core's open (decision 4): a dispatching(node) row last written before the
// open becomes uncertain before the router's first dispatch (and not before: the Swift router still owns the
// journal until the hosts switch); a dispatching(direct) one is left as it is.
func TestIntentRouterRecoversAtOpen(t *testing.T) {
	dir := t.TempDir()
	events := newRecorder()
	handle, db := openIntentCore(t, dir, events)
	seedNodeAccount(t, db, "node", "msg-1")
	before := sqlite.TimeSeconds(time.Now().Add(-time.Hour))
	nodeRow, directRow := "11111111-2222-4333-8444-555555555555", "11111111-2222-4333-8444-666666666666"
	for _, row := range []struct {
		id, route string
	}{{nodeRow, "node"}, {directRow, "direct"}} {
		applyIntentOp(t, db, sqlite.FamilyJournal, map[string]any{"kind": "JournalMailIntent", "operationID": row.id, "accountID": intentAccount,
			"intentKind": "flag", "messageID": "msg-1", "now": before})
		applyIntentOp(t, db, sqlite.FamilyJournal, map[string]any{"kind": "BeginMailIntentDispatch", "operationID": row.id, "route": row.route,
			"now": before})
	}
	if state := journaledIntent(t, db, nodeRow).State; state != sqlite.MailIntentDispatching {
		t.Fatalf("seeded node row = %s", state)
	}
	Close(handle)

	reopenedEvents := newRecorder()
	reopened, db := openIntentCore(t, dir, reopenedEvents)
	if state := journaledIntent(t, db, nodeRow).State; state != sqlite.MailIntentDispatching {
		t.Fatalf("node row right after open = %s, want dispatching until the router's first dispatch", state)
	}
	if response := submitIntent(t, reopened, reopenedEvents, 1, map[string]any{"kind": "PerformMailIntent", "messageID": "msg-1",
		"intent": "mark_read"}); !response.Ok {
		t.Fatalf("PerformMailIntent = %+v", response.Error)
	}
	if state := journaledIntent(t, db, nodeRow).State; state != sqlite.MailIntentUncertain {
		t.Fatalf("node row after open = %s, want uncertain", state)
	}
	if state := journaledIntent(t, db, directRow).State; state != sqlite.MailIntentDispatching {
		t.Fatalf("direct row after open = %s, want dispatching", state)
	}
	c := lookup(reopened)
	if c.sync.router == nil || c.sync.openedAt.IsZero() {
		t.Fatal("the writer core has no router")
	}
	// A row this process dispatches after the open isn't the restart's: a later router (ResetStore, CarryOverHeld)
	// keeps the open's cutoff.
	after := "11111111-2222-4333-8444-777777777777"
	now := sqlite.TimeSeconds(time.Now())
	applyIntentOp(t, db, sqlite.FamilyJournal, map[string]any{"kind": "JournalMailIntent", "operationID": after, "accountID": intentAccount,
		"intentKind": "unflag", "messageID": "msg-1", "now": now})
	applyIntentOp(t, db, sqlite.FamilyJournal, map[string]any{"kind": "BeginMailIntentDispatch", "operationID": after, "route": "node", "now": now})
	c.sync.swap.Lock()
	c.startRouter()
	c.sync.swap.Unlock()
	if response := submitIntent(t, reopened, reopenedEvents, 2, map[string]any{"kind": "PerformMailIntent", "messageID": "msg-1",
		"intent": "mark_unread"}); !response.Ok {
		t.Fatalf("PerformMailIntent = %+v", response.Error)
	}
	if state := journaledIntent(t, db, after).State; state != sqlite.MailIntentDispatching {
		t.Fatalf("a row dispatched after the open = %s, want dispatching", state)
	}
}

// ResetStore makes the router again over the new store.
func TestIntentRouterFollowsTheStore(t *testing.T) {
	events := newRecorder()
	handle, _ := openIntentCore(t, "", events)
	c := lookup(handle)
	first := c.sync.router
	if first == nil {
		t.Fatal("no router at open")
	}
	Submit(handle, 1, []byte(`{"request":{"kind":"ResetStore"}}`))
	if response := events.callResult(t, 1); !response.Ok {
		t.Fatalf("ResetStore = %+v", response.Error)
	}
	release := c.useStore()
	second := c.sync.router
	release()
	if second == nil || second == first {
		t.Fatalf("router after ResetStore = %p (was %p)", second, first)
	}
	response := submitIntent(t, handle, events, 2, map[string]any{"kind": "PerformMailIntent", "messageID": "msg-x", "intent": "mark_read"})
	if response.Ok || response.Error.Code != api.CoreErrorCodeNotFound {
		t.Fatalf("PerformMailIntent after ResetStore = %+v", response.Error)
	}
}
