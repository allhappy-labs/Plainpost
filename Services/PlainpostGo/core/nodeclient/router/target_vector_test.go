package router_test

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorScheduleTargets reads ScheduleMail's targets (core-account-registry design §3, CR-7):
// scheduled-mail-v1 target-v1 (Send Later, follow-ups) and snooze-v1 target-v1 (snooze, Remind Me), through
// router.ScheduleJobOf, the builder ScheduleMail routes with. The apps have no reader: they ask the core.
func TestVectorScheduleTargets(t *testing.T) {
	type input struct {
		Kind   string `json:"kind"`
		JobID  string `json:"jobID"`
		Target struct {
			Snooze *struct {
				MessageID       string  `json:"messageID"`
				Subject         string  `json:"subject"`
				Sender          string  `json:"sender"`
				Mode            string  `json:"mode"`
				ConversationKey *string `json:"conversationKey"`
			} `json:"snooze"`
			Send *struct {
				DraftID       string   `json:"draftID"`
				To            []string `json:"to"`
				Subject       string   `json:"subject"`
				UndoSend      bool     `json:"undoSend"`
				DraftDigest   string   `json:"draftDigest"`
				DraftRevision string   `json:"draftRevision"`
			} `json:"send"`
			FollowUp *struct {
				DraftID    string   `json:"draftID"`
				FollowUpID string   `json:"followUpID"`
				Alerts     bool     `json:"alerts"`
				Sent       bool     `json:"sent"`
				To         []string `json:"to"`
				Subject    string   `json:"subject"`
			} `json:"followUp"`
		} `json:"target"`
	}
	type expect struct {
		NodeJobKind   string `json:"nodeJobKind"`
		DeviceJobKind string `json:"deviceJobKind"`
		Payload       string `json:"payload"`
		Refused       bool   `json:"refused"`
	}
	read := func(t *testing.T, c contracttest.Case) {
		var in input
		c.DecodeInput(t, &in)
		var want expect
		c.DecodeExpect(t, &want)
		var target router.ScheduleTarget
		if s := in.Target.Snooze; s != nil {
			target.Snooze = &router.SnoozeTarget{MessageID: s.MessageID, Subject: s.Subject, Sender: s.Sender, Mode: s.Mode, ConversationKey: s.ConversationKey}
		}
		if s := in.Target.Send; s != nil {
			target.Send = &router.SendTarget{DraftID: s.DraftID, To: s.To, Subject: s.Subject, UndoSend: s.UndoSend, DraftDigest: s.DraftDigest,
				DraftRevision: s.DraftRevision}
		}
		if f := in.Target.FollowUp; f != nil {
			target.FollowUp = &router.FollowUpTarget{DraftID: f.DraftID, FollowUpID: f.FollowUpID, Alerts: f.Alerts, Sent: f.Sent, To: f.To, Subject: f.Subject}
		}
		jobID := in.JobID
		if jobID == "" {
			jobID = "job-1"
		}
		nodeKind, deviceKind, payload, err := router.ScheduleJobOf(router.ScheduleKind(in.Kind), jobID, target)
		switch {
		case want.Refused && err == nil:
			t.Fatalf("[%s] accepted (%s, %s, %s), want refused", c.ID, nodeKind, deviceKind, payload)
		case want.Refused:
		case err != nil:
			t.Fatalf("[%s] refused: %v", c.ID, err)
		case nodeKind != want.NodeJobKind || deviceKind != want.DeviceJobKind || string(payload) != want.Payload:
			t.Fatalf("[%s] = %s, %s, %s\nwant %s, %s, %s", c.ID, nodeKind, deviceKind, payload, want.NodeJobKind, want.DeviceJobKind, want.Payload)
		}
	}
	for _, fixture := range []struct {
		family string
		cases  int
	}{{"scheduled-mail-v1", 8}, {"snooze-v1", 7}} {
		result := contracttest.Run(t, fixture.family, "target-v1.json", read)
		if result.Ran != fixture.cases || result.Skipped != 0 {
			t.Fatalf("%s: %+v, want %d run", fixture.family, result, fixture.cases)
		}
	}
}
