package wire

import (
	"encoding/json"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorScheduledMailPayloadEncode reads scheduled-mail-v1 payload-v1's scheduled_send and follow_up encode cases
// through the core's builders (EncodeScheduledSendPayload, EncodeFollowUpJobPayload; CR-7): the bytes the core
// signs for a routed Send Later or follow-up are the ones a device wrote before (Swift's ScheduledMailPayloadCodec)
// and the Node reads (internal/node/scheduledmail reads every case).
func TestVectorScheduledMailPayloadEncode(t *testing.T) {
	vectors, err := contracttest.Load("scheduled-mail-v1", "payload-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	ran := 0
	for _, c := range vectors.Cases {
		var in struct {
			Op     string          `json:"op"`
			Kind   string          `json:"kind"`
			Fields json.RawMessage `json:"fields"`
		}
		if err := json.Unmarshal(c.Input, &in); err != nil {
			t.Fatal(err)
		}
		if in.Op != "encode" || (in.Kind != ScheduledSendJobKind && in.Kind != FollowUpJobKind) {
			continue
		}
		var want struct {
			JSON string `json:"json"`
		}
		if err := json.Unmarshal(c.Expect, &want); err != nil {
			t.Fatal(err)
		}
		var got []byte
		if in.Kind == ScheduledSendJobKind {
			var f struct {
				DraftID       string   `json:"draftID"`
				To            []string `json:"to"`
				Subject       string   `json:"subject"`
				UndoSend      bool     `json:"undoSend"`
				DraftDigest   string   `json:"draftDigest"`
				DraftRevision string   `json:"draftRevision"`
			}
			if err := json.Unmarshal(in.Fields, &f); err != nil {
				t.Fatal(err)
			}
			got, err = EncodeScheduledSendPayload(ScheduledSendPayload{DraftID: f.DraftID, To: f.To, Subject: f.Subject, UndoSend: f.UndoSend,
				DraftDigest: f.DraftDigest, DraftRevision: f.DraftRevision})
		} else {
			var f struct {
				FollowUpID string   `json:"followUpID"`
				DraftID    string   `json:"draftID"`
				Alerts     bool     `json:"alerts"`
				Sent       bool     `json:"sent"`
				To         []string `json:"to"`
				Subject    string   `json:"subject"`
				Due        bool     `json:"due"`
			}
			if err := json.Unmarshal(in.Fields, &f); err != nil {
				t.Fatal(err)
			}
			got, err = EncodeFollowUpJobPayload(FollowUpJobPayload{FollowUpID: f.FollowUpID, DraftID: f.DraftID, Alerts: f.Alerts, Sent: f.Sent,
				To: f.To, Subject: f.Subject, Due: f.Due})
		}
		if err != nil || string(got) != want.JSON {
			t.Fatalf("[%s] = %s (%v), want %s", c.ID, got, err, want.JSON)
		}
		ran++
	}
	if ran != 5 {
		t.Fatalf("ran %d encode cases, want 5", ran)
	}
}
