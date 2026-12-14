package router

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/policy/snooze"
)

// CR-8: Unsnooze on a Node job is an UpdateScheduledMail whose snooze target is manual (due now, no push), and the
// read gives manual back so the apps leave such a job out of their list. ScheduleMail never makes a manual job.
func TestManualSnoozeTargetIsTheNodePayloadsMarkBothWays(t *testing.T) {
	key := "conv-1"
	target := ScheduleTarget{Snooze: &SnoozeTarget{MessageID: "m1", Subject: "Plans", Sender: "a@example.com", Manual: true, ConversationKey: &key}}
	payload, err := nodePayload(ScheduleSnooze, "sn-1", target)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := snooze.DecodeReturnPayload(payload)
	if err != nil || !decoded.Manual || decoded.Mode != snooze.SnoozeModeStandard {
		t.Fatalf("payload %s decodes to %+v, %v; want manual standard", payload, decoded, err)
	}
	back, ok := nodeTarget(ScheduleSnooze, payload)
	if !ok || back.Snooze == nil || !back.Snooze.Manual || back.Snooze.ConversationKey == nil || *back.Snooze.ConversationKey != key {
		t.Fatalf("read back %+v, %v; want the manual snooze with its conversation", back.Snooze, ok)
	}
	plain, _ := nodePayload(ScheduleSnooze, "sn-1", ScheduleTarget{Snooze: &SnoozeTarget{MessageID: "m1", Subject: "Plans", Sender: "a@example.com"}})
	if back, _ := nodeTarget(ScheduleSnooze, plain); back.Snooze.Manual {
		t.Fatal("a plain snooze reads back manual")
	}
}

func TestScheduleMailRefusesAManualSnooze(t *testing.T) {
	r := &Router{}
	_, err := r.ScheduleMail(context.Background(), ScheduleRequest{Account: "acc", Kind: ScheduleSnooze, JobID: "sn-1", DueAt: time.Unix(4102444800, 0),
		Target: ScheduleTarget{Snooze: &SnoozeTarget{MessageID: "m1", Manual: true}}})
	if !errors.Is(err, ErrInvalidSchedule) {
		t.Fatalf("ScheduleMail(manual) = %v, want ErrInvalidSchedule", err)
	}
}

// A follow-up the Node parked at its time reads back due, so Remind Again finds it; a request's due is never written.
func TestFollowUpDueReadsBackFromTheNodesPayload(t *testing.T) {
	parked, err := wire.EncodeFollowUpJobPayload(wire.FollowUpJobPayload{FollowUpID: "f1", DraftID: "d1", Alerts: true, Due: true, Subject: "Hi"})
	if err != nil {
		t.Fatal(err)
	}
	back, ok := nodeTarget(ScheduleFollowUp, parked)
	if !ok || back.FollowUp == nil || !back.FollowUp.Due {
		t.Fatalf("read back %+v, %v; want due", back.FollowUp, ok)
	}
	written, err := nodePayload(ScheduleFollowUp, "job-1", ScheduleTarget{FollowUp: &FollowUpTarget{DraftID: "d1", FollowUpID: "f1", Alerts: true, Due: true}})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := wire.DecodeFollowUpJobPayload(written)
	if err != nil || decoded.Due {
		t.Fatalf("written %s decodes to %+v, %v; want due false", written, decoded, err)
	}
}
