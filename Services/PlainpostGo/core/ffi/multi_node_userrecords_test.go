package ffi

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
)

// #76: user records per membership through the bridge. Membership A (Node A, acc-a) is the personal one, membership
// B (Node B, acc-b) a team's: each client syncs only its own records, and releasing B takes only B's off the device.

func audienceClientStart(audiences map[string]string, accounts ...string) map[string]any {
	start := twoClientStart(accounts...)
	for _, config := range start["configs"].([]any) {
		c := config.(map[string]any)
		if audience := audiences[c["nodeAccountID"].(string)]; audience != "" {
			c["audience"] = audience
		}
	}
	return start
}

func ruleScoped(t *testing.T, id, account string) map[string]any {
	t.Helper()
	var rule map[string]any
	if err := json.Unmarshal([]byte(strings.Replace(syncRule, `"rule_block_1"`, `"`+id+`"`, 1)), &rule); err != nil {
		t.Fatal(err)
	}
	if account != "" {
		rule["scope"] = map[string]any{"type": "account", "accountID": account}
	}
	return rule
}

func nodeRecordIDs(node *nodetest.Node) []string {
	var out []string
	for _, r := range node.UserRecords() {
		if !r.Deleted {
			out = append(out, r.Kind+"/"+r.RecordID)
		}
	}
	slices.Sort(out)
	return out
}

func TestEachNodeClientSyncsOnlyItsMembershipsUserRecords(t *testing.T) {
	w := newTwoNodeWorld(t)
	audiences := map[string]string{laneAccount: "personal", laneAccountB: "team"}
	if response := w.submit(audienceClientStart(audiences, laneAccount, laneAccountB)); !response.Ok {
		t.Fatalf("start = %+v", response.Error)
	}
	w.ok(map[string]any{"kind": "DefinitionWrite", "ops": []any{
		map[string]any{"kind": "PutMailRule", "rule": ruleScoped(t, "rule_all", "")},
		map[string]any{"kind": "PutMailRule", "rule": ruleScoped(t, "rule_a", "acc-a")},
		map[string]any{"kind": "PutMailRule", "rule": ruleScoped(t, "rule_b", "acc-b")},
	}})
	const kind = "signature.v1"
	w.ok(map[string]any{"kind": "SetUserRecordKinds", "kinds": []any{map[string]any{"recordKind": kind, "active": true}}})
	w.ok(map[string]any{"kind": "PutUserRecord", "recordKind": kind, "recordID": "sig-b", "operationID": "op-sig-b",
		"payloadJSON": `{"v":"b"}`, "accountID": "acc-b"})
	w.ok(map[string]any{"kind": "PutUserRecord", "recordKind": kind, "recordID": "sig-plain", "operationID": "op-sig-plain",
		"payloadJSON": `{"v":"plain"}`})

	// Each client's pass, the host answering its kind's first-upload requests, until both Nodes hold their records.
	wantA := []string{"mail_rule.v1/rule_a", "mail_rule.v1/rule_all", kind + "/sig-plain"}
	wantB := []string{"mail_rule.v1/rule_b", kind + "/sig-b"}
	clientWaitUntil(t, "each Node's records", func() bool {
		for _, account := range []string{laneAccountB, laneAccount} {
			w.submit(map[string]any{"kind": "UserRecordSync", "nodeAccountID": account, "force": true})
		}
		changes := w.ok(map[string]any{"kind": "UserRecordChanges"}).UserRecordChangesResult
		if n := len(changes.Entries); n > 0 {
			w.ok(map[string]any{"kind": "AckUserRecords", "acks": []any{map[string]any{"recordKind": kind, "through": changes.Entries[n-1].Seq}}})
		}
		return slices.Equal(nodeRecordIDs(w.node), wantA) && slices.Equal(nodeRecordIDs(w.nodeB), wantB)
	})
	if got := nodeRecordIDs(w.node); !slices.Equal(got, wantA) {
		t.Fatalf("Node A (personal) has %v", got)
	}
	if got := nodeRecordIDs(w.nodeB); !slices.Equal(got, wantB) {
		t.Fatalf("Node B (team) has %v", got)
	}

	// A record the team Node sends that belongs to no team account never applies here, so never reaches Node A.
	w.nodeB.PutUserRecord("mail_rule.v1", "rule_stray", []byte(strings.Replace(syncRule, `"rule_block_1"`, `"rule_stray"`, 1)))
	w.ok(map[string]any{"kind": "UserRecordSync", "nodeAccountID": laneAccountB, "force": true})
	w.ok(map[string]any{"kind": "UserRecordSync", "nodeAccountID": laneAccount, "force": true})
	defs := w.ok(map[string]any{"kind": "Definitions", "parts": []string{"mailRules"}}).DefinitionsResult
	var ids []string
	for _, r := range defs.MailRules {
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"rule_a", "rule_all", "rule_b"}) {
		t.Fatalf("rules here %v", ids)
	}
	if got := nodeRecordIDs(w.node); slices.Contains(got, "mail_rule.v1/rule_stray") {
		t.Fatalf("the team Node's record reached the personal Node: %v", got)
	}

	// Membership B ends: its client stops, and its release takes its records off this device: the host hears its
	// signature's tombstone, named by Node B; Node A's records stay.
	if response := w.submit(audienceClientStart(audiences, laneAccount)); !response.Ok {
		t.Fatalf("restart without B = %+v", response.Error)
	}
	if response := w.submit(map[string]any{"kind": "ReleaseNodeAccounts", "nodeID": nodeBID}); !response.Ok {
		t.Fatalf("release B = %+v", response.Error)
	}
	changes := w.ok(map[string]any{"kind": "UserRecordChanges"}).UserRecordChangesResult
	tombstone := slices.IndexFunc(changes.Entries, func(e api.UserRecordEntry) bool {
		return e.RecordID != nil && *e.RecordID == "sig-b" && e.Deleted != nil && *e.Deleted && e.NodeID != nil && *e.NodeID == nodeBID
	})
	if tombstone < 0 {
		t.Fatalf("no tombstone for Node B's signature: %+v", changes.Entries)
	}
	defs = w.ok(map[string]any{"kind": "Definitions", "parts": []string{"mailRules"}}).DefinitionsResult
	ids = nil
	for _, r := range defs.MailRules {
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"rule_a", "rule_all"}) {
		t.Fatalf("rules after B's release %v", ids)
	}
	if got := nodeRecordIDs(w.node); !slices.Equal(got, wantA) {
		t.Fatalf("Node A after B's release %v", got)
	}
}
