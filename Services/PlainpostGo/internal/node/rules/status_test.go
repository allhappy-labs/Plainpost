package rules

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type fakeStatusStore struct {
	counts  []RuleCounts
	current map[string][]byte
}

func (s fakeStatusStore) RuleActionCounts(context.Context, identity.AccountID, []string) ([]RuleCounts, error) {
	return s.counts, nil
}
func (fakeStatusStore) MailboxIdentities(context.Context, identity.AccountID) ([]MailboxIdentity, error) {
	return []MailboxIdentity{
		{Logical: workLogical, ProviderIdentity: "Me@Work.example"},
		{Logical: personalLogical, ProviderIdentity: "me@personal.example"},
	}, nil
}
func (s fakeStatusStore) RuleStatusRecord(_ context.Context, _ identity.AccountID, ruleID string) ([]byte, bool, error) {
	payload, ok := s.current[ruleID]
	return payload, ok, nil
}

func recordingWriter(written map[string][]byte) StatusWriter {
	return StatusWriterFunc(func(_ context.Context, _ identity.AccountID, ruleID string, payload []byte) error {
		written[ruleID] = payload
		return nil
	})
}

func TestWriteStatusPublishesOneRecordPerRule(t *testing.T) {
	store := fakeStatusStore{counts: []RuleCounts{
		{RuleID: "block", Applied: 12, Failed: 1, Skipped: 2, LastError: "timeout", NoJunkLogical: []identity.LogicalMailboxID{workLogical, personalLogical, workLogical}},
		{RuleID: "quiet", Applied: 3},
	}}
	written := map[string][]byte{}
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	if err := WriteStatus(context.Background(), identity.AccountID{1}, store, recordingWriter(written), []string{"block", "quiet"}, now); err != nil {
		t.Fatal(err)
	}
	var status map[string]any
	if err := json.Unmarshal(written["block"], &status); err != nil {
		t.Fatal(err)
	}
	if status["kind"] != "mail_rule_status.v1" || status["ruleID"] != "block" || status["applied"] != float64(12) || status["failed"] != float64(1) ||
		status["skipped"] != float64(2) || status["lastError"] != "timeout" || status["updatedAt"] != "2026-10-16T12:00:00Z" {
		t.Fatalf("status = %v", status)
	}
	if ids := status["noJunkFolderAccountIDs"].([]any); len(ids) != 2 || ids[0] != "acc2_53a6bf8e3b928c568fb67a835c484ed6" || ids[1] != "acc2_a34228065c08c33a7fec54834937592d" {
		t.Fatalf("noJunkFolderAccountIDs = %v; want each account once, sorted", ids)
	}
	var quiet map[string]any
	if err := json.Unmarshal(written["quiet"], &quiet); err != nil {
		t.Fatal(err)
	}
	if ids, ok := quiet["noJunkFolderAccountIDs"].([]any); !ok || len(ids) != 0 {
		t.Fatalf("a rule with every Junk folder says so with an empty list, not null: %v", quiet)
	}
}

// A pass that changed nothing (an action that only waited) writes no new record.
func TestWriteStatusSkipsARuleWhoseResultsDidNotChange(t *testing.T) {
	previous := []byte(`{"kind":"mail_rule_status.v1","ruleID":"block","applied":12,"failed":0,"skipped":0,"lastError":"","noJunkFolderAccountIDs":[],"updatedAt":"2026-10-16T11:00:00Z"}`)
	store := fakeStatusStore{
		counts:  []RuleCounts{{RuleID: "block", Applied: 12}, {RuleID: "changed", Applied: 2}},
		current: map[string][]byte{"block": previous, "changed": previous},
	}
	written := map[string][]byte{}
	if err := WriteStatus(context.Background(), identity.AccountID{1}, store, recordingWriter(written), []string{"block", "changed"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok := written["block"]; ok {
		t.Fatal("an unchanged status was written again")
	}
	if _, ok := written["changed"]; !ok {
		t.Fatal("a changed status was not written")
	}
}
