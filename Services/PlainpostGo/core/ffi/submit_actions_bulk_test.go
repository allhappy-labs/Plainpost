package ffi

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	policy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// seedNodeMessages makes intentAccount a Node account in mode with ids mirrored from its Node (each linked to
// node-<id>), its Node listing features.
func seedNodeMessages(t *testing.T, db *sqlite.DB, mode string, features []string, ids []string) {
	t.Helper()
	logical := identity.EncodeLogicalMailboxID(nodetest.AccountLogical(0))
	nodeID, identityAddress := nodetest.VectorNode, "user0@example.test"
	// The mirror takes messages in Node mode only: a fallback account falls back after they came.
	nodeMode := "node"
	source := sqlite.AccountMailSource{AccountID: intentAccount, Kind: "node_backed", Mode: &nodeMode, NodeID: &nodeID,
		LogicalMailboxID: &logical, ProviderIdentity: &identityAddress, Generation: 1}
	applyIntentOp(t, db, sqlite.FamilyJournal, map[string]any{"kind": "ReplaceMailSource", "source": source, "expectedGeneration": 0,
		"deliveryJobsUnresolved": false, "jobsUnresolved": false, "deletionPending": false})
	scope := map[string]any{"accountID": intentAccount, "nodeID": nodeID, "logicalMailboxID": logical}
	for index, id := range ids {
		message := map[string]any{"id": id, "from": "a@example.test", "subject": "Hi", "preview": "Hi", "body": "Hi", "isSeen": false,
			"mailboxPath": "INBOX", "isDeleted": false, "references": []string{}, "to": []string{"b@example.test"}, "cc": []string{}}
		membership := map[string]any{"key": map[string]any{"accountID": intentAccount, "mailboxPath": "INBOX", "uidValidity": 1, "uid": 100 + index},
			"flags": []string{}}
		applyIntentOp(t, db, sqlite.FamilyMirror, map[string]any{"kind": "CommitMirroredMessage", "message": message,
			"metadata": map[string]any{"to": []string{}, "cc": []string{}, "bcc": []string{}, "attachments": []any{}, "messageIdentifiers": []string{}},
			"scope":    scope, "nodeMessageID": "node-" + id, "memberships": []any{membership}, "notification": map[string]any{"kind": "ineligible"},
			"preserveExistingBodies": false, "hydration": "complete", "nodeAttachmentIDs": []string{}})
	}
	bootstrap := map[string]any{"accountID": intentAccount, "nodeID": nodeID, "logicalMailboxID": logical, "snapshotCursor": "", "complete": true,
		"reconcileState": "none", "snapshotGeneration": 0, "sweepPending": false, "needsReseed": false, "everComplete": true}
	applyIntentOp(t, db, sqlite.FamilyMirror, map[string]any{"kind": "SaveNodeMirrorAccountBootstrap", "bootstrap": bootstrap, "accountExists": true})
	if mode != nodeMode {
		fallen := source
		fallen.Mode, fallen.Generation = &mode, 2
		applyIntentOp(t, db, sqlite.FamilyJournal, map[string]any{"kind": "ReplaceMailSource", "source": fallen, "expectedGeneration": 1,
			"deliveryJobsUnresolved": false, "jobsUnresolved": false, "deletionPending": false})
	}
	if _, err := db.SetNodeFeatures(context.Background(), nodeID, features); err != nil {
		t.Fatal(err)
	}
}

// #46: a person's Done of 500 messages (PerformAction's most) of a Node account whose Node takes bulk intents is one
// core bulk intent: one job holding every target's row, one undo entry over them all, and a retry of the request
// journals nothing new.
func TestPerformActionOnANodeAccountBatchIsOneBulkIntent(t *testing.T) {
	events := newRecorder()
	handle, db := openIntentCore(t, "", events)
	ids := make([]string, 500)
	for index := range ids {
		ids[index] = fmt.Sprintf("msg-%03d", index)
	}
	seedNodeMessages(t, db, "node", []string{policy.BulkMailIntentsCapability}, ids)
	request := map[string]any{"action": map[string]any{"kind": "mail.archive", "messageIDs": ids}, "actor": person, "context": present,
		// A window longer than the test, so the retry is still inside it on a loaded machine.
		"idempotencyKey": actionKey, "undoWindowMs": 600000, "undoTitle": "Done"}
	check := func(callID uint64) api.ActionResult {
		t.Helper()
		// 500 journaled targets under the race detector can outlast callResult's 10 s on a loaded gate machine.
		request["kind"] = "PerformAction"
		raw, err := json.Marshal(map[string]any{"request": request})
		if err != nil {
			t.Fatal(err)
		}
		Submit(handle, callID, raw)
		result := actionResult(t, events.callResultWithin(t, callID, time.Minute))
		if result.Status != api.ActionResultStatusQueued || len(result.Targets) != len(ids) || result.Undo == nil || result.Undo.UndoEntryID == nil ||
			result.LeavesAt == nil {
			t.Fatalf("result %+v", result)
		}
		for _, target := range result.Targets {
			if target.Outcome != api.ActionTargetResultOutcomeQueued || target.OperationID == nil || *target.OperationID != targetOperation(actionKey, target.ID) {
				t.Fatalf("target %+v", target)
			}
		}
		return result
	}
	first := check(1)
	ctx := context.Background()
	jobs, err := db.BulkMailJobs(ctx, intentAccount, sqlite.BulkJobPending)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs = %+v, %v", jobs, err)
	}
	members, err := db.BulkMailJobMembers(ctx, jobs[0].JobID)
	if err != nil || len(members) != len(ids) {
		t.Fatalf("members = %d, %v", len(members), err)
	}
	for index, member := range members {
		if member.OperationID != targetOperation(actionKey, ids[index]) {
			t.Fatalf("member %d = %s, want the target's row in the batch's order", index, member.OperationID)
		}
		record := journaledIntent(t, db, member.OperationID)
		if record.State != sqlite.MailIntentPending || record.Route != nil || record.NotBefore == nil || record.Kind != sqlite.MailIntentArchive {
			t.Fatalf("row %+v", record)
		}
	}
	entry, err := db.UndoEntryByID(ctx, *first.Undo.UndoEntryID)
	if err != nil || entry == nil || len(entry.Operations) != len(ids) || len(entry.Inverse) != len(ids) || entry.Title != "Done" {
		t.Fatalf("undo entry = %+v, %v", entry, err)
	}
	stack, err := db.UndoEntries(ctx, "")
	if err != nil || len(stack) != 1 {
		t.Fatalf("undo stack = %d entries, %v", len(stack), err)
	}
	// The same request again: the same job, the same rows, the same entry.
	again := check(2)
	if *again.Undo.UndoEntryID != *first.Undo.UndoEntryID {
		t.Fatalf("retry's entry %s, first %s", *again.Undo.UndoEntryID, *first.Undo.UndoEntryID)
	}
	if after, _ := db.BulkMailJobs(ctx, intentAccount, sqlite.BulkJobPending, sqlite.BulkJobDispatching); len(after) != 1 || after[0].JobID != jobs[0].JobID {
		t.Fatalf("after a retry, jobs = %+v", after)
	}
	if rows, _ := db.MailIntents(ctx, intentAccount, sqlite.MailIntentPending); len(rows) != len(ids) {
		t.Fatalf("after a retry, %d pending rows", len(rows))
	}
}

// #46: without bulk_mail_intents.v1 (an older Node), or in fallback, a Node account's batch goes per message as
// before: no job.
func TestPerformActionBatchWithoutABulkNodeGoesPerMessage(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		features   []string
	}{{"older Node", "node", []string{}}, {"fallback", "fallback", []string{policy.BulkMailIntentsCapability}}} {
		t.Run(tc.name, func(t *testing.T) {
			events := newRecorder()
			handle, db := openIntentCore(t, "", events)
			ids := make([]string, 60)
			for index := range ids {
				ids[index] = fmt.Sprintf("msg-%03d", index)
			}
			seedNodeMessages(t, db, tc.mode, tc.features, ids)
			result := actionResult(t, perform(t, handle, events, 1, map[string]any{"action": map[string]any{"kind": "mail.archive", "messageIDs": ids},
				"actor": person, "context": present, "idempotencyKey": actionKey, "undoWindowMs": 4000, "undoTitle": "Done"}))
			if len(result.Targets) != len(ids) {
				t.Fatalf("result %+v", result)
			}
			jobs, err := db.BulkMailJobs(context.Background(), intentAccount, sqlite.BulkJobPending, sqlite.BulkJobDispatching, sqlite.BulkJobSubmitted)
			if err != nil || len(jobs) != 0 {
				t.Fatalf("jobs = %+v, %v", jobs, err)
			}
			if record := journaledIntent(t, db, targetOperation(actionKey, ids[0])); record.Kind != sqlite.MailIntentArchive {
				t.Fatalf("row %+v", record)
			}
		})
	}
}
