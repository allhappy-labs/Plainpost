package ffi

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/policy/sendrequest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The send paths' requests over a seeded writer store (P6-r2): calls-intents-send.json pins the refusals a fresh
// core gives; these need rows. No Node client is attached (P6-h0), so a node-mode send waits.

func seedIntentDraft(t *testing.T, db *sqlite.DB, id string) sqlite.DraftRecord {
	t.Helper()
	draft := sqlite.DraftRecord{ID: id, AccountID: intentAccount, From: "user0@example.test", To: []string{"to@example.test"}, Cc: []string{},
		Bcc: []string{}, Subject: "Send", BodyPlain: "Hi " + id, CreatedBy: "codex", AIGenerated: true}
	if _, _, err := db.SaveDraft(context.Background(), draft, nil); err != nil {
		t.Fatal(err)
	}
	return draft
}

func TestSendMailIntentWaitsForTheNodeAndLocksItsDraft(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedNodeAccount(t, db, "node", "msg-1")
	draft := seedIntentDraft(t, db, "drf_send")
	hash := draft.ContentHash()
	response := submitIntent(t, handle, events, 1, map[string]any{"kind": "SendMailIntent", "draftID": draft.ID, "approvedContentHash": hash})
	if !response.Ok || response.Result.MailIntentDispatch == nil {
		t.Fatalf("SendMailIntent = %+v (error %+v)", response, response.Error)
	}
	dispatch := response.Result.MailIntentDispatch
	if dispatch.State != api.MailIntentStatePending || dispatch.Outcome != api.MailIntentDispatchOutcomeWaitingForNode {
		t.Fatalf("dispatch = %+v", dispatch)
	}
	record := journaledIntent(t, db, dispatch.OperationID)
	if record.Kind != sqlite.MailIntentSend || record.ContentHash == nil || *record.ContentHash != hash {
		t.Fatalf("journal row = %+v", record)
	}
	again := submitIntent(t, handle, events, 2, map[string]any{"kind": "SendMailIntent", "draftID": draft.ID})
	if again.Ok || again.Error.Code != api.CoreErrorCodeAlreadySubmitted {
		t.Fatalf("a second send of the draft = %+v", again)
	}
}

func TestSendMailIntentOfADirectAccountIsRefused(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	draft := seedIntentDraft(t, db, "drf_direct")
	response := submitIntent(t, handle, events, 1, map[string]any{"kind": "SendMailIntent", "draftID": draft.ID})
	if response.Ok || response.Error.Code != api.CoreErrorCodeStoreRefused || response.Error.StoreRefusal == nil ||
		*response.Error.StoreRefusal != api.StoreRefusalGenerationConflict {
		t.Fatalf("SendMailIntent = %+v", response)
	}
}

func TestTheArchiveBatchIsJournaledThenDispatched(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedNodeAccount(t, db, "node", "msg-1")
	journaled := submitIntent(t, handle, events, 1, map[string]any{"kind": "JournalArchiveBatch", "messageIDs": []string{"msg-1", "msg-1"},
		"archiveMailbox": "Archive"})
	if !journaled.Ok || len(journaled.Result.JournalArchiveBatchResult.Intents) != 1 {
		t.Fatalf("JournalArchiveBatch = %+v (error %+v)", journaled, journaled.Error)
	}
	intent := journaled.Result.JournalArchiveBatchResult.Intents[0]
	if intent.MessageID != "msg-1" || journaledIntent(t, db, intent.OperationID).Kind != sqlite.MailIntentArchive {
		t.Fatalf("intent = %+v", intent)
	}
	dispatched := submitIntent(t, handle, events, 2, map[string]any{"kind": "DispatchArchiveBatch",
		"operationIDs": []string{intent.OperationID, "00000000-0000-4000-8000-000000000999"}})
	if !dispatched.Ok || len(dispatched.Result.DispatchArchiveBatchResult.Dispatches) != 1 {
		t.Fatalf("DispatchArchiveBatch = %+v (error %+v)", dispatched, dispatched.Error)
	}
	if d := dispatched.Result.DispatchArchiveBatchResult.Dispatches[0]; d.OperationID != intent.OperationID ||
		d.Outcome != api.MailIntentDispatchOutcomeWaitingForNode {
		t.Fatalf("dispatch = %+v", d)
	}
}

func TestApprovedSendRouteRoutesTheHostsClaim(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedNodeAccount(t, db, "node", "msg-1")
	draft := seedIntentDraft(t, db, "drf_agent_1")
	ctx := context.Background()
	request, err := db.RequestSend(ctx, sqlite.RequestSendInput{DraftID: draft.ID, Actor: sendrequest.Actor{ID: "codex", Kind: "agent", RequestSend: true}})
	if err != nil {
		t.Fatal(err)
	}
	unclaimed := submitIntent(t, handle, events, 1, map[string]any{"kind": "ApprovedSendRoute", "sendRequestID": request.Request.ID})
	if unclaimed.Ok || unclaimed.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("an unclaimed request = %+v", unclaimed)
	}
	const operationID = "6a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4e"
	if _, err := db.ClaimSendRequest(ctx, request.Request.ID, "local-user", draft.ContentHash(), operationID); err != nil {
		t.Fatal(err)
	}
	routed := submitIntent(t, handle, events, 2, map[string]any{"kind": "ApprovedSendRoute", "sendRequestID": request.Request.ID})
	if !routed.Ok || routed.Result.ApprovedSendRouteResult == nil {
		t.Fatalf("ApprovedSendRoute = %+v (error %+v)", routed, routed.Error)
	}
	result := routed.Result.ApprovedSendRouteResult
	if result.RequestStatus != sqlite.RequestSending || result.Dispatch == nil || result.Dispatch.OperationID != operationID {
		t.Fatalf("result = %+v", result)
	}
}
