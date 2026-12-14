package ffi

import (
	"encoding/json"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The user-record sync through the ABI (P6-u1): a writer core's UserRecordSync over its Node lane to nodetest's
// Node, with a rule written by DefinitionWrite, a rule another device wrote, and a host kind delivered through
// UserRecordChanges and answered with PutUserRecord and AckUserRecords.

const syncRule = `{"actions":["moveToJunk"],"conditions":[{"field":"from","id":"cond_1","operator":"domainIs","value":"spam.example"}],"createdAt":"2026-10-01T09:00:00Z","id":"rule_block_1","isEnabled":true,"kind":"mail_rule.v1","labelIDs":[],"name":"Block spam.example","scope":{"type":"allAccounts"},"updatedAt":"2026-10-01T09:00:00Z"}`

const otherRule = `{"actions":["skipInbox"],"conditions":[{"field":"from","id":"cond_1","operator":"domainIs","value":"news.example"}],"createdAt":"2026-10-02T09:00:00Z","id":"rule_other","isEnabled":true,"kind":"mail_rule.v1","labelIDs":[],"name":"Archive news","scope":{"type":"allAccounts"},"updatedAt":"2026-10-02T09:00:00Z"}`

func (w *laneWorld) ok(request any) *api.Result {
	w.t.Helper()
	response := w.submit(request)
	if !response.Ok {
		w.t.Fatalf("%v: %+v", request, response.Error)
	}
	return response.Result
}

func TestUserRecordSyncThroughTheABI(t *testing.T) {
	w := newLaneWorld(t)
	w.node.PutUserRecord("mail_rule.v1", "rule_other", []byte(otherRule))
	w.node.PutUserRecord("template.v1", "from-other", []byte(`{"v":"theirs"}`))

	var rule map[string]any
	if err := json.Unmarshal([]byte(syncRule), &rule); err != nil {
		t.Fatal(err)
	}
	w.ok(map[string]any{"kind": "DefinitionWrite", "ops": []any{map[string]any{"kind": "PutMailRule", "rule": rule}}})
	w.ok(map[string]any{"kind": "SetUserRecordKinds", "kinds": []any{map[string]any{"recordKind": "template.v1", "active": true}}})

	sync := map[string]any{"kind": "UserRecordSync", "nodeAccountID": laneAccount}
	report := w.ok(sync).UserRecordSyncResult
	if report.Failed || report.Unsupported || len(report.FailedKinds) > 0 || report.Pushed != 1 || report.Pulled < 2 ||
		len(report.WaitingKinds) != 1 || report.WaitingKinds[0] != "template.v1" {
		t.Fatalf("report %+v", report)
	}
	byID := map[string]string{}
	for _, r := range w.node.UserRecords() {
		byID[r.Kind+"/"+r.RecordID] = string(r.Payload)
	}
	if byID["mail_rule.v1/rule_block_1"] != syncRule {
		t.Fatalf("the Node has %v", byID)
	}
	defs := w.ok(map[string]any{"kind": "Definitions", "parts": []string{"mailRules"}}).DefinitionsResult
	if len(defs.MailRules) != 2 {
		t.Fatalf("rules %+v", defs.MailRules)
	}

	// Not due again within the interval: an empty answer, nothing sent.
	before := len(w.node.Arrivals())
	if again := w.ok(sync).UserRecordSyncResult; again.Pulled+again.Pushed != 0 || len(w.node.Arrivals()) != before {
		t.Fatalf("an undue sync ran: %+v", again)
	}

	// The host reads its kind's inbox and answers the first-upload request.
	changes := w.ok(map[string]any{"kind": "UserRecordChanges", "kinds": []string{"template.v1"}}).UserRecordChangesResult
	var entries []string
	var through int64
	for _, e := range changes.Entries {
		entries = append(entries, string(e.Entry))
		through = e.Seq
		if e.Entry == api.UserRecordEntryEntryRecord && (e.PayloadJSON == nil || *e.PayloadJSON != `{"v":"theirs"}`) {
			t.Fatalf("record %+v", e)
		}
	}
	if len(entries) != 3 || entries[0] != "reset" || entries[1] != "record" || entries[2] != "initialUpload" {
		t.Fatalf("entries %v", entries)
	}
	w.ok(map[string]any{"kind": "PutUserRecord", "recordKind": "template.v1", "recordID": "mine", "operationID": "op-mine", "payloadJSON": `{"v":"mine"}`})
	ack := w.ok(map[string]any{"kind": "AckUserRecords", "acks": []any{map[string]any{"recordKind": "template.v1", "through": through}}})
	if !ack.AckUserRecordsResult.Changed[0] {
		t.Fatal("nothing acknowledged")
	}
	report = w.ok(sync).UserRecordSyncResult // the Put made it due
	if report.Failed || report.Pushed != 1 || len(report.WaitingKinds) != 0 {
		t.Fatalf("report %+v", report)
	}
	found := false
	for _, r := range w.node.UserRecords() {
		found = found || (r.Kind == "template.v1" && r.RecordID == "mine" && string(r.Payload) == `{"v":"mine"}`)
	}
	if !found {
		t.Fatal("the host's record didn't reach the Node")
	}
	acknowledged := false
	for _, e := range w.ok(map[string]any{"kind": "UserRecordChanges"}).UserRecordChangesResult.Entries {
		acknowledged = acknowledged || (e.Entry == api.UserRecordEntryEntryAcknowledged && len(e.OperationIDs) == 1 && e.OperationIDs[0] == "op-mine")
	}
	if !acknowledged {
		t.Fatal("the host didn't hear its change was taken")
	}
}

func TestAckDiscardsAHostChangeDroppedWhileApplyingAPull(t *testing.T) {
	w := newLaneWorld(t)
	w.ok(map[string]any{"kind": "SetUserRecordKinds", "kinds": []any{map[string]any{"recordKind": "template.v1", "active": true}}})
	w.node.PutUserRecord("template.v1", "used", []byte(`{"v":"newer"}`))
	w.ok(map[string]any{"kind": "PutUserRecord", "recordKind": "template.v1", "recordID": "used", "operationID": "obsolete-use", "payloadJSON": `{"v":"old"}`})
	sync := map[string]any{"kind": "UserRecordSync", "nodeAccountID": laneAccount, "force": true}
	w.ok(sync)
	entries := w.ok(map[string]any{"kind": "UserRecordChanges", "kinds": []string{"template.v1"}}).UserRecordChangesResult.Entries
	through := entries[len(entries)-1].Seq
	w.ok(map[string]any{"kind": "AckUserRecords", "acks": []any{map[string]any{"recordKind": "template.v1", "through": through, "retainedOperationIDs": []string{}}}})
	if report := w.ok(sync).UserRecordSyncResult; report.Pushed != 0 {
		t.Fatalf("obsolete use sent: %+v", report)
	}
	for _, r := range w.node.UserRecords() {
		if r.Kind == "template.v1" && string(r.Payload) != `{"v":"newer"}` {
			t.Fatalf("remote edit overwritten: %+v", r)
		}
	}
}

func TestAckReconciliationKeepsMergedEditsAndIsReplaySafe(t *testing.T) {
	w := newLaneWorld(t)
	w.ok(map[string]any{"kind": "SetUserRecordKinds", "kinds": []any{map[string]any{"recordKind": "template.v1", "active": true}}})
	sync := map[string]any{"kind": "UserRecordSync", "nodeAccountID": laneAccount, "force": true}
	w.ok(sync)
	entries := w.ok(map[string]any{"kind": "UserRecordChanges", "kinds": []string{"template.v1"}}).UserRecordChangesResult.Entries
	put := func(id string) {
		w.ok(map[string]any{"kind": "PutUserRecord", "recordKind": "template.v1", "recordID": "used", "operationID": id, "payloadJSON": `{"v":"merged"}`})
	}
	put("merged-use")
	ack := map[string]any{"kind": "AckUserRecords", "acks": []any{map[string]any{"recordKind": "template.v1", "through": entries[len(entries)-1].Seq, "retainedOperationIDs": []string{"merged-use"}}}}
	w.ok(ack)
	put("later-edit")
	w.ok(ack) // no unread entries: must not reconcile the stale snapshot again
	if report := w.ok(sync).UserRecordSyncResult; report.Pushed != 1 {
		t.Fatalf("later edit discarded: %+v", report)
	}
}
