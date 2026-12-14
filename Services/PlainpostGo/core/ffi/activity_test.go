package ffi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestEveryRequestKindIsClassifiedForTheActor: every submit kind is a mutation kind or names why it isn't, never
// both; every read is neither; every mutation kind that writes no entry says why.
func TestEveryRequestKindIsClassifiedForTheActor(t *testing.T) {
	for _, spec := range submitSpecs {
		_, mutates := mutationKinds[spec.Kind]
		_, exempt := notMutationKinds[spec.Kind]
		switch {
		case mutates && exempt:
			t.Errorf("%s is both a mutation kind and not one", spec.Kind)
		case !mutates && !exempt:
			t.Errorf("%s: add it to mutationKinds (it changes mail state) or notMutationKinds (with why not)", spec.Kind)
		}
	}
	for kind := range readSpecsByKind {
		if _, mutates := mutationKinds[kind]; mutates {
			t.Errorf("%s is a read and a mutation kind", kind)
		}
	}
	for kind, spec := range mutationKinds {
		if submitSpecsByKind[kind] == nil {
			t.Errorf("mutation kind %s isn't a submit kind", kind)
		}
		if _, why := unloggedMutations[kind]; (spec.record == nil) != why {
			t.Errorf("%s: a mutation kind that writes no entry is in unloggedMutations, and only such a kind", kind)
		}
	}
	for kind := range notMutationKinds {
		if submitSpecsByKind[kind] == nil {
			t.Errorf("notMutationKinds names %s, which isn't a submit kind", kind)
		}
	}
}

// activitySeed is a writer core with what the mutation kinds' entries name: message m1 (account acc, thread t1),
// draft d1 (acc, replying in t1), send request srq_d1 (d1's), job job-1 (an Undo Send of acc), journal row op-1 (an
// archive of m1) and a Node-backed account node-acc on logical mailbox lm.
func activitySeed(t *testing.T) (*core, *sqlite.DB, identity.LogicalMailboxID) {
	t.Helper()
	handle, _ := openCore(t, nil, newRecorder().host())
	c := lookup(handle)
	db := c.sync.store
	ctx := context.Background()
	logical := identity.LogicalMailboxID{1, 2, 3}
	for _, statement := range []string{
		`INSERT INTO messages (id, thread_id, from_email, subject, preview, body_text, smart_category, mailbox_path, account_id, sent_at)
			VALUES ('m1', 't1', 'a@example.test', 'Hi', 'Hi', 'Hi', 'personal', 'INBOX', 'acc', 0)`,
		`INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind)
			VALUES ('srq_d1', '{"draftID":"d1","status":"pending"}', 'acc', 'account')`,
		`INSERT INTO core_jobs (id, kind, account_id, due_at, run_at, payload_json, state, created_at)
			VALUES ('job-1', 'undoSend', 'acc', 4000000000, 4000000000, '{}', 'scheduled', 0)`,
		`INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
			VALUES ('node-acc', 'node_backed', 'node', '33333333-3333-4333-8333-333333333333', '` + identity.EncodeLogicalMailboxID(logical) + `', 'p', 1, 0)`,
	} {
		if err := db.ExecForTest(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := db.SaveDraft(ctx, sqlite.DraftRecord{ID: "d1", AccountID: "acc", From: "d@example.test", To: []string{}, Cc: []string{},
		Bcc: []string{}, Subject: "S", BodyPlain: "b", CreatedBy: "local-user", SourceThreadID: some("t1")}, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.ExecForTest(ctx, `INSERT INTO mail_intent_journal (operation_id, account_id, kind, route, state, message_id, created_at, updated_at)
		VALUES ('00000000-0000-4000-8000-0000000000a1', 'acc', 'archive', NULL, 'pending', 'm1', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	return c, db, logical
}

// opOne is the seeded journal row (an archive of m1).
const opOne = "00000000-0000-4000-8000-0000000000a1"

func some[T any](v T) *T { return &v }

// wantEntry is one entry a mutation kind's case writes, without its actor (the case's) and time.
type wantEntry struct {
	action, targetKind, targetID, accountID, threadID, result, operationID, undoOf, logical string
}

func scheduledJobBody(t *testing.T, logical identity.LogicalMailboxID) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"idempotencyKey": "key-1", "jobID": "job-node", "kind": wire.AppScheduledJobOperationKind,
		"logicalMailboxID": identity.EncodeLogicalMailboxID(logical), "operation": wire.ScheduleJob, "jobKind": "send_later",
		"dueAt": "2027-01-01T09:00:00Z", "payload": "eyJ4IjoxfQ"})
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// TestMutationKindsRecordTheirActor runs every mutation kind through runMutation with an answer standing in for its
// handler (the handlers' own behaviour has its own tests; the end-to-end tests below run the real ones): the actor the
// answer sees on its context (what the router journals and a Node change is signed as) and the actor and entries the
// log records are the kind's: the envelope's for an envelope kind (the channel's without one), the request's own for
// PerformAction, Undo and AnswerActionApproval, a rule's for the rule and Smart Inbox kinds, whatever the envelope says.
func TestMutationKindsRecordTheirActor(t *testing.T) {
	envelopeActor := map[string]any{"origin": "agent", "surface": "agent_chat", "runID": "run-env"}
	payloadActor := map[string]any{"origin": "human", "surface": "shortcut"}
	ok := func(result api.Result) api.ResponseEnvelope { return api.ResponseEnvelope{Ok: true, Result: &result} }
	dispatch := func(operationID string) api.ResponseEnvelope {
		return ok(api.Result{MailIntentDispatch: &api.MailIntentDispatch{OperationID: operationID, Outcome: api.MailIntentDispatchOutcomeConfirmed}})
	}
	accepted := ok(api.Result{Accepted: &api.Accepted{}})
	m1 := func(action, result, operationID string) wantEntry {
		return wantEntry{action: action, targetKind: "message", targetID: "m1", accountID: "acc", threadID: "t1", result: result, operationID: operationID}
	}
	cases := []struct {
		kind     string
		request  func(identity.LogicalMailboxID) map[string]any
		response func(t *testing.T) api.ResponseEnvelope
		want     []wantEntry
	}{
		{api.PerformActionKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "PerformAction", "action": map[string]any{"kind": "mail.archive", "messageIDs": []string{"m1", "gone"}},
				"actor": payloadActor, "context": map[string]any{"attended": true, "tainted": false}, "idempotencyKey": "00000000-0000-4000-8000-000000000001"}
		}, func(*testing.T) api.ResponseEnvelope {
			return ok(api.Result{ActionResult: &api.ActionResult{ActionID: "mail.archive", Status: api.ActionResultStatusPartial,
				Targets: []api.ActionTargetResult{{ID: "m1", Outcome: api.ActionTargetResultOutcomeQueued, AccountID: some("acc"), OperationID: some("op-a")},
					{ID: "gone", Outcome: api.ActionTargetResultOutcomeNotFound}}}})
		}, []wantEntry{m1("mail.archive", "applied", "op-a")}},
		{api.UndoKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "Undo", "entryID": "entry-1", "actor": payloadActor}
		}, func(*testing.T) api.ResponseEnvelope {
			return ok(api.Result{UndoResult: &api.UndoResult{EntryID: "entry-1", Steps: []api.UndoStep{{OperationID: opOne, UndoneBy: api.UndoStepUndoneByInverse, InverseOperationID: some("op-inverse")}}}})
		}, []wantEntry{{action: "mail.undo", targetKind: "message", targetID: "m1", accountID: "acc", threadID: "t1", result: "applied", operationID: "op-inverse", undoOf: opOne}}},
		{api.MailboxActionKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "MailboxAction", "accountID": "acc", "messageID": "m1", "action": "deletePermanently"}
		}, func(*testing.T) api.ResponseEnvelope {
			return ok(api.Result{MailboxActionResult: &api.MailboxActionResult{MessageID: "m1"}})
		}, []wantEntry{m1("mail.erase", "applied", "")}},
		{api.PerformMailIntentKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "PerformMailIntent", "messageID": "m1", "intent": "flag"}
		}, func(*testing.T) api.ResponseEnvelope { return dispatch("op-flag") }, []wantEntry{m1("mail.flag", "applied", "op-flag")}},
		{api.JournalArchiveBatchKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "JournalArchiveBatch", "messageIDs": []string{"m1"}, "archiveMailbox": "Archive"}
		}, func(*testing.T) api.ResponseEnvelope {
			return ok(api.Result{JournalArchiveBatchResult: &api.JournalArchiveBatchResult{Intents: []api.JournaledIntent{{MessageID: "m1", OperationID: "op-b"}}}})
		}, []wantEntry{m1("mail.archive", "applied", "op-b")}},
		{api.CancelMailIntentKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "CancelMailIntent", "operationID": opOne}
		}, func(*testing.T) api.ResponseEnvelope { return dispatch(opOne) },
			[]wantEntry{{action: "mail.undo", targetKind: "message", targetID: "m1", accountID: "acc", threadID: "t1", result: "applied", operationID: opOne, undoOf: opOne}}},
		{api.SetMessageLabelKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "SetMessageLabel", "messageID": "m1", "labelID": "l1", "add": true}
		}, func(*testing.T) api.ResponseEnvelope { return accepted }, []wantEntry{m1("mail.label_add", "applied", "")}},
		{api.MailLabelWriteKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "MailLabelWrite", "ops": []any{map[string]any{"kind": "DeleteMailLabel", "labelID": "l1"}}}
		}, func(*testing.T) api.ResponseEnvelope { return accepted }, []wantEntry{{action: "label.delete", targetKind: "label", targetID: "l1", result: "applied"}}},
		{api.SaveDraftKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "SaveDraft", "draft": map[string]any{"id": "d1", "accountID": "acc", "from": "d@example.test", "to": []string{},
				"subject": "S", "bodyPlain": "b", "createdBy": "local-user", "aiGenerated": false}}
		}, func(*testing.T) api.ResponseEnvelope {
			return ok(api.Result{DraftSaved: &api.DraftSaved{DraftID: "d1"}})
		},
			[]wantEntry{{action: "draft.update", targetKind: "draft", targetID: "d1", accountID: "acc", threadID: "t1", result: "applied"}}},
		{api.DeleteDraftKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "DeleteDraft", "draftID": "d1"}
		},
			func(*testing.T) api.ResponseEnvelope { return accepted },
			[]wantEntry{{action: "draft.delete", targetKind: "draft", targetID: "d1", accountID: "acc", threadID: "t1", result: "applied"}}},
		{api.SyncDraftToServerKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "SyncDraftToServer", "draftID": "d1"}
		},
			func(*testing.T) api.ResponseEnvelope {
				return ok(api.Result{DraftServerSynced: &api.DraftServerSynced{DraftID: "d1"}})
			}, []wantEntry{{action: "draft.sync", targetKind: "draft", targetID: "d1", accountID: "acc", threadID: "t1", result: "applied"}}},
		{api.SendDraftKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "SendDraft", "draftID": "d1", "expectedHash": "h"}
		}, func(*testing.T) api.ResponseEnvelope {
			return api.ResponseEnvelope{Error: &api.CoreError{Code: api.CoreErrorCodeSendUncertain, Message: "lost after DATA"}}
		}, []wantEntry{{action: "draft.send", targetKind: "draft", targetID: "d1", accountID: "acc", threadID: "t1", result: "uncertain"}}},
		{api.SaveNodeDraftKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "SaveNodeDraft", "draftID": "d1"}
		},
			func(*testing.T) api.ResponseEnvelope { return dispatch("op-save") },
			[]wantEntry{{action: "draft.save", targetKind: "draft", targetID: "d1", accountID: "acc", threadID: "t1", result: "applied", operationID: "op-save"}}},
		{api.SendMailIntentKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "SendMailIntent", "draftID": "d1"}
		},
			func(*testing.T) api.ResponseEnvelope {
				return ok(api.Result{MailIntentDispatch: &api.MailIntentDispatch{OperationID: "op-send", Outcome: api.MailIntentDispatchOutcomeFailed}})
			}, []wantEntry{{action: "draft.send", targetKind: "draft", targetID: "d1", accountID: "acc", threadID: "t1", result: "rejected", operationID: "op-send"}}},
		{api.RequestSendKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "RequestSend", "draftID": "d1", "actor": map[string]any{"id": "user", "kind": "user", "requestSend": true}}
		}, func(*testing.T) api.ResponseEnvelope {
			return ok(api.Result{SendRequested: &api.SendRequested{Request: api.SendRequestRecord{ID: "srq_d1", DraftID: "d1"}}})
		}, []wantEntry{{action: "send.request", targetKind: "send_request", targetID: "srq_d1", accountID: "acc", threadID: "t1", result: "applied"}}},
		{api.DeliverApprovedSendKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "DeliverApprovedSend", "requestID": "srq_d1", "actorID": "user"}
		}, func(*testing.T) api.ResponseEnvelope {
			return api.ResponseEnvelope{Error: &api.CoreError{Code: api.CoreErrorCodeProviderFailure, Message: "refused"}}
		}, []wantEntry{{action: "send.deliver", targetKind: "send_request", targetID: "srq_d1", accountID: "acc", threadID: "t1", result: "rejected"}}},
		{api.DenySendKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "DenySend", "requestID": "srq_d1", "actorID": "user"}
		}, func(*testing.T) api.ResponseEnvelope { return accepted },
			[]wantEntry{{action: "send.deny", targetKind: "send_request", targetID: "srq_d1", accountID: "acc", threadID: "t1", result: "applied"}}},
		{api.CancelSendRequestKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "CancelSendRequest", "requestID": "srq_d1", "actorID": "user"}
		}, func(*testing.T) api.ResponseEnvelope { return accepted },
			[]wantEntry{{action: "send.cancel", targetKind: "send_request", targetID: "srq_d1", accountID: "acc", threadID: "t1", result: "applied"}}},
		{api.ScheduleJobKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "ScheduleJob", "jobID": "job-snooze", "jobKind": "directSnooze", "accountID": "acc", "dueAt": 4000000000,
				"snooze": map[string]any{"messageID": "m1", "subject": "Hi", "sender": "a@example.test", "mode": "standard"}}
		}, func(*testing.T) api.ResponseEnvelope {
			return ok(api.Result{ScheduleJobResult: &api.ScheduleJobResult{Created: true}})
		}, []wantEntry{m1("mail.snooze", "applied", "job-snooze")}},
		{api.CancelJobKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "CancelJob", "jobID": "job-1"}
		},
			func(*testing.T) api.ResponseEnvelope {
				return ok(api.Result{CancelJobResult: &api.CancelJobResult{Cancelled: true}})
			},
			[]wantEntry{{action: "job.cancel", targetKind: "job", targetID: "job-1", accountID: "acc", result: "applied", operationID: "job-1", undoOf: "job-1"}}},
		{api.SubmitScheduledJobOperationKind, func(logical identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "SubmitScheduledJobOperation", "nodeAccountID": "na", "body": scheduledJobBody(t, logical)}
		}, func(*testing.T) api.ResponseEnvelope {
			return ok(api.Result{ScheduledJobOperationResult: &api.ScheduledJobOperationResult{Status: 200, Body: ""}})
		}, []wantEntry{{action: "job.schedule", targetKind: "scheduled_job", targetID: "job-node", accountID: "node-acc", result: "applied",
			operationID: "key-1", logical: identity.EncodeLogicalMailboxID(identity.LogicalMailboxID{1, 2, 3})}}},
		{api.ScheduleMailKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "ScheduleMail", "accountID": "acc", "scheduleKind": "snooze", "jobID": "job-routed", "dueAt": 4000000000,
				"target": map[string]any{"snooze": map[string]any{"messageID": "m1", "subject": "Hi", "sender": "a@example.test"}}}
		}, func(*testing.T) api.ResponseEnvelope {
			device, created := api.MailScheduleRouteDevice, true
			return ok(api.Result{ScheduleMailResult: &api.ScheduleMailResult{Outcome: api.MailScheduleOutcomeApplied, Route: &device, Created: &created}})
		}, []wantEntry{m1("mail.snooze", "applied", "job-routed")}},
		{api.UpdateScheduledMailKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "UpdateScheduledMail", "accountID": "acc", "scheduleKind": "sendLater", "jobID": "job-later", "dueAt": 4000000000}
		}, func(*testing.T) api.ResponseEnvelope {
			node := api.MailScheduleRouteNode
			return ok(api.Result{ScheduleMailResult: &api.ScheduleMailResult{Outcome: api.MailScheduleOutcomeApplied, Route: &node, IdempotencyKey: some("key-u")}})
		}, []wantEntry{{action: "job.update", targetKind: "scheduled_job", targetID: "job-later", accountID: "acc", result: "applied", operationID: "key-u"}}},
		{api.CancelScheduledMailKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "CancelScheduledMail", "accountID": "acc", "scheduleKind": "followUp", "jobID": "job-follow"}
		}, func(*testing.T) api.ResponseEnvelope {
			device := api.MailScheduleRouteDevice
			return ok(api.Result{ScheduleMailResult: &api.ScheduleMailResult{Outcome: api.MailScheduleOutcomeApplied, Route: &device}})
		}, []wantEntry{{action: "job.cancel", targetKind: "job", targetID: "job-follow", accountID: "acc", result: "applied", operationID: "job-follow", undoOf: "job-follow"}}},
		// The person's answer to an approval this store doesn't hold writes nothing (the end-to-end approval test,
		// TestAHeldChangeRunsOnAPersonsApproval, logs a real one).
		{api.AnswerActionApprovalKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "AnswerActionApproval", "approvalID": "9e8d7c6b-5a49-5382-9170-6f5e4d3c2b1a", "answer": "deny", "answeredBy": payloadActor}
		}, func(*testing.T) api.ResponseEnvelope {
			return api.ResponseEnvelope{Error: &api.CoreError{Code: api.CoreErrorCodeNotFound, Message: "no approval"}}
		}, nil},
		{api.RecordRuleActionsKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "RecordRuleActions", "messageID": "m1", "accountID": "acc", "actions": []string{"skipInbox"},
				"sourceRuleIDs": []string{"r1"}, "junkAvailable": true}
		}, func(*testing.T) api.ResponseEnvelope {
			return ok(api.Result{RuleActionsRecorded: &api.RuleActionsRecorded{Records: []api.RecordedRuleAction{{Action: "skipInbox", JobIDs: []string{"job-rule"}},
				{Action: "suppressNotification"}}}})
		}, []wantEntry{m1("mail.archive", "applied", "job-rule")}},
		{api.MailRuleRunWriteKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "MailRuleRunWrite", "ops": []any{map[string]any{"kind": "FinishRuleRunItem", "runID": "r", "messageID": "m1", "jobIDs": []string{}, "state": "completed"}}}
		}, func(*testing.T) api.ResponseEnvelope { return accepted }, nil},
		// #82: a run's entries are its device items' recorded actions, read from the store after it ran; a run the
		// store doesn't hold logs none, and Undo writes none.
		{api.ApplyRuleToExistingKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "ApplyRuleToExisting", "nodeAccounts": false, "rule": map[string]any{"kind": "mail_rule.v1",
				"id": "r1", "name": "R", "isEnabled": true, "scope": map[string]any{"type": "allAccounts"}, "conditions": []any{},
				"actions": []string{"skipInbox"}, "labelIDs": []string{}, "createdAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-01T00:00:00Z"}}
		}, func(*testing.T) api.ResponseEnvelope {
			return ok(api.Result{MailRuleRunResult: &api.MailRuleRunResult{Run: &api.MailRuleRunState{RunID: "rule_run_none", RuleID: "r1",
				State: api.MailRuleRunStateStateApplied, MessageIDs: []string{}}, Skipped: []api.MailRuleSkippedAccount{}}})
		}, nil},
		{api.CancelRuleRunKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "CancelRuleRun", "runID": "rule_run_none"}
		}, func(*testing.T) api.ResponseEnvelope {
			return ok(api.Result{MailRuleRunCancelled: &api.MailRuleRunCancelled{}})
		}, nil},
		{api.MarkAutoDoneKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "MarkAutoDone", "messageID": "m1", "labelID": "l1", "accountID": "acc"}
		}, func(*testing.T) api.ResponseEnvelope { return accepted }, nil},
		{api.SetClassificationKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "SetClassification", "messageID": "m1", "category": "personal"}
		}, func(*testing.T) api.ResponseEnvelope { return accepted }, nil},
		{api.SetClassificationsKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "SetClassifications", "items": []any{map[string]any{"messageID": "m1", "category": "personal"}}}
		}, func(*testing.T) api.ResponseEnvelope { return accepted }, nil},
		{api.SetAILabelsKind, func(identity.LogicalMailboxID) map[string]any {
			return map[string]any{"kind": "SetAILabels", "messageID": "m1", "labelIDs": []string{}}
		}, func(*testing.T) api.ResponseEnvelope { return accepted }, nil},
	}
	var listed []string
	for _, test := range cases {
		listed = append(listed, test.kind)
	}
	var kinds []string
	for kind := range mutationKinds {
		kinds = append(kinds, kind)
	}
	sort.Strings(listed)
	sort.Strings(kinds)
	if !reflect.DeepEqual(listed, kinds) {
		t.Fatalf("the cases cover %v, the mutation kinds are %v", listed, kinds)
	}
	for _, test := range cases {
		t.Run(test.kind, func(t *testing.T) {
			c, db, logical := activitySeed(t)
			raw, err := json.Marshal(map[string]any{"request": test.request(logical), "actor": envelopeActor})
			if err != nil {
				t.Fatal(err)
			}
			envelope, err := decodeRequest(raw)
			if err != nil {
				t.Fatalf("%s: %v", raw, err)
			}
			spec := mutationKinds[test.kind]
			want := map[actorSource]api.ActionActor{actorEnvelope: decodeActor(t, envelopeActor), actorPayload: decodeActor(t, payloadActor),
				actorRule: ruleActor}[spec.actor]
			var seen *string
			response := c.runMutation(nil, envelope, spec, func(ctx context.Context) api.ResponseEnvelope {
				seen = router.ActorOf(ctx)
				return test.response(t)
			})
			if response.Ok != (test.response(t).Ok) {
				t.Fatalf("response = %+v", response)
			}
			if seen == nil || !reflect.DeepEqual(decodeActor(t, json.RawMessage(*seen)), want) {
				t.Fatalf("the handler ran as %v, want %+v", seen, want)
			}
			got := activityLog(t, db)
			if len(got) != len(test.want) {
				t.Fatalf("entries = %+v, want %+v", got, test.want)
			}
			for i, entry := range got {
				if entry.Actor.Origin != activity.Origin(want.Origin) || entry.Actor.RunID != deref(want.RunID) ||
					entry.Actor.Surface != surfaceOf(want) || entry.Actor.Principal != activity.PrincipalDevice {
					t.Errorf("entry %d's actor = %+v, want %+v", i, entry.Actor, want)
				}
				w := test.want[i]
				gotEntry := wantEntry{action: entry.Action, targetKind: entry.Target.Kind, targetID: entry.Target.ID, accountID: entry.accountID,
					threadID: entry.threadID, result: string(entry.Result), operationID: entry.OperationID, undoOf: entry.undoOf}
				if entry.Target.LogicalMailboxID != (identity.LogicalMailboxID{}) {
					gotEntry.logical = identity.EncodeLogicalMailboxID(entry.Target.LogicalMailboxID)
				}
				if gotEntry != w {
					t.Errorf("entry %d = %+v, want %+v", i, gotEntry, w)
				}
			}
		})
	}
}

func decodeActor(t *testing.T, value any) api.ActionActor {
	t.Helper()
	raw, ok := value.(json.RawMessage)
	if !ok {
		var err error
		if raw, err = json.Marshal(value); err != nil {
			t.Fatal(err)
		}
	}
	var actor api.ActionActor
	if err := json.Unmarshal(raw, &actor); err != nil {
		t.Fatalf("actor %s: %v", raw, err)
	}
	return actor
}

// loggedEntry is an ActivityLog entry decoded as activity.v1 (protocol/activity: the Node's reader), with the
// device log's own members.
type loggedEntry struct {
	activity.Entry
	accountID, threadID, undoOf string
}

// activityLog reads the whole log through ActivityLog, oldest first, and decodes every entry with the Node's
// activity.v1 reader: the core writes the Node's shape, byte for byte.
func activityLog(t *testing.T, db *sqlite.DB) []loggedEntry {
	t.Helper()
	spec := readSpecsByKind[api.ActivityLogKind]
	result, err := spec.Answer(context.Background(), db, api.Request{ActivityLog: &api.ActivityLog{Limit: some(int64(200))}})
	if err != nil {
		t.Fatal(err)
	}
	var out []loggedEntry
	for _, record := range result.ActivityLogResult.Entries {
		raw, err := json.Marshal(record.Entry)
		if err != nil {
			t.Fatal(err)
		}
		// The generated encoder writes kind first; activity.v1's canonical form orders members by name.
		var members map[string]any
		if err := json.Unmarshal(raw, &members); err != nil {
			t.Fatal(err)
		}
		if raw, err = json.Marshal(members); err != nil {
			t.Fatal(err)
		}
		entry, err := activity.Decode(raw)
		if err != nil {
			t.Fatalf("not an activity.v1 entry: %s", raw)
		}
		out = append(out, loggedEntry{Entry: entry, accountID: record.AccountID, threadID: deref(record.ThreadID), undoOf: deref(record.UndoOf)})
	}
	slices.Reverse(out)
	return out
}

// TestMutationActorFromTheChannel: an envelope kind without an actor takes the channel's; without either it is
// refused and its handler never runs; an actor the log can't record is refused too.
func TestMutationActorFromTheChannel(t *testing.T) {
	c, db, _ := activitySeed(t)
	spec := mutationKinds[api.SetMessageLabelKind]
	run := func(envelope string) (api.ResponseEnvelope, bool) {
		parsed, err := decodeRequest([]byte(envelope))
		if err != nil {
			t.Fatal(err)
		}
		ran := false
		response := c.runMutation(nil, parsed, spec, func(context.Context) api.ResponseEnvelope {
			ran = true
			return api.ResponseEnvelope{Ok: true, Result: &api.Result{Accepted: &api.Accepted{}}}
		})
		return response, ran
	}
	label := `{"kind":"SetMessageLabel","messageID":"m1","labelID":"l1","add":false}`
	if response, ran := run(`{"request":` + label + `}`); !response.Ok || !ran {
		t.Fatalf("with the channel = %+v", response)
	}
	if got := activityLog(t, db); len(got) != 1 || got[0].Actor.Origin != activity.OriginHuman || got[0].Actor.Surface != "ui" || got[0].Action != "mail.label_remove" {
		t.Fatalf("the channel's entry = %+v", got)
	}
	c.config.ChannelActor = nil
	if response, ran := run(`{"request":` + label + `}`); response.Ok || ran || response.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("with no actor = %+v (ran %v)", response, ran)
	}
	for _, actor := range []string{`{"origin":"robot"}`, `{"origin":"agent","surface":"mcp"}`, `{"origin":"human","runID":"r"}`, `{"origin":"human","surface":"Bad"}`} {
		if response, ran := run(`{"request":` + label + `,"actor":` + actor + `}`); response.Ok || ran {
			t.Errorf("actor %s = %+v (ran %v)", actor, response, ran)
		}
	}
	if got := activityLog(t, db); len(got) != 1 {
		t.Fatalf("a refused mutation logged %+v", got)
	}
}

// TestActivityKeepsAnUnknownSurface (core-api-v1 surface-unknown-kept): a surface this build has no name for is
// recorded as it came.
func TestActivityKeepsAnUnknownSurface(t *testing.T) {
	c, db, _ := activitySeed(t)
	envelope, err := decodeRequest([]byte(`{"request":{"kind":"SetMessageLabel","messageID":"m1","labelID":"l1","add":true},"actor":{"origin":"human","surface":"watch"}}`))
	if err != nil {
		t.Fatal(err)
	}
	c.runMutation(nil, envelope, mutationKinds[api.SetMessageLabelKind], func(context.Context) api.ResponseEnvelope {
		return api.ResponseEnvelope{Ok: true, Result: &api.Result{Accepted: &api.Accepted{}}}
	})
	if got := activityLog(t, db); len(got) != 1 || got[0].Actor.Surface != "watch" {
		t.Fatalf("entries %+v", got)
	}
}

// TestActivityOfRealRequests runs real requests through the core's entry points, Direct and Node: each lands in the
// log once as its actor, and a journaled change's row carries the actor the Node would sign.
func TestActivityOfRealRequests(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	ctx := context.Background()
	for _, statement := range []string{
		`INSERT INTO messages (id, thread_id, from_email, subject, preview, body_text, smart_category, mailbox_path, account_id, rfc_message_id, sent_at)
			VALUES ('msg-direct', 'td', 'a@example.test', 'Hi', 'Hi', 'Hi', 'personal', 'INBOX', 'acc-direct', '<d@example.test>', 0)`,
		`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES ('acc-direct', 'INBOX', 7, 41, 'msg-direct')`,
	} {
		if err := db.ExecForTest(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	seedNodeAccount(t, db, "node", "msg-1")
	const intentMessage = "msg-1"
	askMail := map[string]any{"origin": "agent", "surface": "agent_chat", "runID": "run-7"}
	// A Node account's change waits for the Node (no client): journaled as Ask Mail's, logged once.
	node := submitEnvelope(t, handle, events, 1, map[string]any{"kind": "PerformMailIntent", "messageID": intentMessage, "intent": "archive"}, askMail)
	if !node.Ok || node.Result.MailIntentDispatch == nil {
		t.Fatalf("PerformMailIntent = %+v (error %+v)", node, node.Error)
	}
	row, err := db.MailIntent(ctx, node.Result.MailIntentDispatch.OperationID)
	if err != nil || row == nil || row.Actor == nil || decodeActor(t, json.RawMessage(*row.Actor)).Origin != "agent" {
		t.Fatalf("the journaled row %+v, %v", row, err)
	}
	// A label on a Direct account's message, as the channel's person.
	label := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"SetMessageLabel","messageID":"msg-direct","labelID":"l-none","add":true}}`)))
	if label.Ok {
		t.Fatalf("a label that isn't there: %+v", label)
	}
	// CancelJob of no job: ok, nothing cancelled, nothing logged.
	if cancel := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"CancelJob","jobID":"job-none"}}`))); !cancel.Ok {
		t.Fatalf("CancelJob = %+v", cancel)
	}
	got := activityLog(t, db)
	if len(got) != 1 || got[0].Action != "mail.archive" || got[0].Actor.RunID != "run-7" || got[0].Actor.Origin != activity.OriginAgent ||
		got[0].OperationID != node.Result.MailIntentDispatch.OperationID || got[0].Result != activity.ResultApplied {
		t.Fatalf("log = %+v", got)
	}
	// The same operation again (a retry under its ID) logs nothing twice.
	again := submitEnvelope(t, handle, events, 2, map[string]any{"kind": "PerformMailIntent", "messageID": intentMessage, "intent": "archive",
		"operationID": node.Result.MailIntentDispatch.OperationID}, askMail)
	if !again.Ok {
		t.Fatalf("retry = %+v", again.Error)
	}
	if got := activityLog(t, db); len(got) != 1 {
		t.Fatalf("a retry logged again: %+v", got)
	}
	// ActivityLog on the account and its conversation.
	page := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"ActivityLog","accountID":"`+intentAccount+`","limit":1}}`)))
	if !page.Ok || len(page.Result.ActivityLogResult.Entries) != 1 || page.Result.ActivityLogResult.More {
		t.Fatalf("page = %+v", page)
	}
	if other := decodeResponse(t, Call(handle, []byte(`{"request":{"kind":"ActivityLog","accountID":"acc-direct"}}`))); !other.Ok || len(other.Result.ActivityLogResult.Entries) != 0 {
		t.Fatalf("another account's page = %+v", other)
	}
}

// submitEnvelope submits request with an envelope actor and waits for its answer.
func submitEnvelope(t *testing.T, handle int64, events *recorder, callID uint64, request map[string]any, actor map[string]any) api.ResponseEnvelope {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"request": request, "actor": actor})
	if err != nil {
		t.Fatal(err)
	}
	Submit(handle, callID, raw)
	return events.callResultWithin(t, callID, 10*time.Second)
}

func surfaceOf(actor api.ActionActor) string {
	if actor.Surface == nil {
		return ""
	}
	return string(*actor.Surface)
}

// TestActivityOfADirectChangeAndItsUndo: a Direct account's store-first archive is logged as the channel's person
// when it is journaled, and the Undo a key press makes of it (cancelled inside its window) as that key's, naming the
// change it undoes; the stored row carries the person, the one the Node or the provider is told about.
func TestActivityOfADirectChangeAndItsUndo(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	seedDirectMessage(t, db, "msg-a4", 41)
	archived := submitIntent(t, handle, events, 1, map[string]any{"kind": "MailboxAction", "accountID": undoAccount, "messageID": "msg-a4",
		"action": "archive", "operationID": opA4, "undoWindowMs": 600000, "undoTitle": "Archived 1 conversation"})
	if !archived.Ok || archived.Result.MailIntentDispatch == nil || archived.Result.MailIntentDispatch.UndoEntryID == nil {
		t.Fatalf("MailboxAction = %+v (error %+v)", archived, archived.Error)
	}
	row, err := db.MailIntent(context.Background(), opA4)
	if err != nil || row == nil || row.Actor == nil || decodeActor(t, json.RawMessage(*row.Actor)).Origin != "human" {
		t.Fatalf("the journaled row %+v, %v", row, err)
	}
	key := map[string]any{"origin": "human", "surface": "shortcut"}
	undone := submitIntent(t, handle, events, 2, map[string]any{"kind": "Undo", "entryID": *archived.Result.MailIntentDispatch.UndoEntryID, "actor": key})
	if !undone.Ok || len(undone.Result.UndoResult.Steps) != 1 {
		t.Fatalf("Undo = %+v (error %+v)", undone, undone.Error)
	}
	got := activityLog(t, db)
	if len(got) != 2 {
		t.Fatalf("log = %+v", got)
	}
	if got[0].Action != "mail.archive" || got[0].Actor.Origin != activity.OriginHuman || got[0].Actor.Surface != "ui" ||
		got[0].OperationID != opA4 || got[0].accountID != undoAccount || got[0].Target.ID != "msg-a4" {
		t.Errorf("the archive's entry = %+v", got[0])
	}
	if got[1].Action != "mail.undo" || got[1].Actor.Origin != activity.OriginHuman || got[1].Actor.Surface != "shortcut" || got[1].undoOf != opA4 ||
		got[1].Target.ID != "msg-a4" {
		t.Errorf("the undo's entry = %+v", got[1])
	}
}

// TestVectorActivityThroughTheCoreAPI is the core's reader of Protocol/node-sync-v1/fixtures/activity-v1.json
// (TF-14: one entry shape for the Node and the core). Every entry the Node's reader takes decodes as core-api-v1's
// activityEntry and encodes back to the same bytes in activity.v1's canonical order, so an app reading the core's
// log reads the Node's entries too; an entry with a member activity.v1 doesn't have is refused by core-api-v1 as well.
func TestVectorActivityThroughTheCoreAPI(t *testing.T) {
	result := contracttest.Run(t, "node-sync-v1", "activity-v1.json", func(t *testing.T, c contracttest.Case) {
		var input struct {
			JSON string `json:"json"`
		}
		var expect struct {
			Error string `json:"error"`
		}
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		var entry api.ActivityEntry
		err := json.Unmarshal([]byte(input.JSON), &entry)
		switch {
		case expect.Error == "none" && err != nil:
			t.Fatalf("[%s] core-api refused an activity.v1 entry: %v", c.ID, err)
		case expect.Error == "none":
			raw, _ := json.Marshal(entry)
			var members map[string]any
			_ = json.Unmarshal(raw, &members)
			canonical, _ := json.Marshal(members)
			if string(canonical) != input.JSON {
				t.Fatalf("[%s] core-api wrote %s", c.ID, canonical)
			}
		case strings.HasPrefix(c.ID, "no-content") && err == nil:
			t.Fatalf("[%s] core-api took an entry with content: %+v", c.ID, entry)
		}
	})
	if result.Ran == 0 || result.Skipped != 0 {
		t.Fatalf("ran %d, skipped %d", result.Ran, result.Skipped)
	}
}

// TestActivityEntryIsTheNodesShape: core-api-v1's activityEntry, activityActor and activityTarget have node-sync-v1's
// members and required members, one for one.
func TestActivityEntryIsTheNodesShape(t *testing.T) {
	defs := func(path string) map[string]struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	} {
		dir, err := contracttest.ProtocolDir()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Defs map[string]struct {
				Required   []string                   `json:"required"`
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"$defs"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		return schema.Defs
	}
	core, node := defs("core-api-v1/core-api.schema.json"), defs("node-sync-v1/node-sync.schema.json")
	for _, name := range []string{"activityEntry", "activityActor", "activityTarget"} {
		var coreMembers, nodeMembers []string
		for member := range core[name].Properties {
			coreMembers = append(coreMembers, member)
		}
		for member := range node[name].Properties {
			nodeMembers = append(nodeMembers, member)
		}
		sort.Strings(coreMembers)
		sort.Strings(nodeMembers)
		coreRequired, nodeRequired := slices.Sorted(slices.Values(core[name].Required)), slices.Sorted(slices.Values(node[name].Required))
		if len(nodeMembers) == 0 || !reflect.DeepEqual(coreMembers, nodeMembers) || !reflect.DeepEqual(coreRequired, nodeRequired) {
			t.Errorf("%s: core-api %v (required %v), node-sync %v (required %v)", name, coreMembers, coreRequired, nodeMembers, nodeRequired)
		}
	}
}
