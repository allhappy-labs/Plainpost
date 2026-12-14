package schedule

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The reader of Protocol/scheduled-mail-v1/fixtures/device-v1.json: the device deciders in device.go (CR-11). Go
// only; core/engine/jobs reads the same cases through the job runner on a real store.

// DeviceVectorInput is one device-v1 case's input (every decision's fields; a case sets its own).
type deviceVectorInput struct {
	Decision      string   `json:"decision"`
	Kind          string   `json:"kind"`
	DeviceJobs    []string `json:"deviceJobs"`
	Due           string   `json:"due"`
	Now           string   `json:"now"`
	SentAt        *string  `json:"sentAt"`
	ReceivedAt    string   `json:"receivedAt"`
	From          string   `json:"from"`
	FollowUpFrom  string   `json:"followUpFrom"`
	InSent        bool     `json:"inSent"`
	OwnAddresses  []string `json:"ownAddresses"`
	AutoSubmitted bool     `json:"autoSubmitted"`
	Sent          bool     `json:"sent"`
	HeldBySend    bool     `json:"heldBySend"`
	Answered      bool     `json:"answered"`
	Alerts        bool     `json:"alerts"`
	Recipient     string   `json:"recipient"`
	NodeHolds     string   `json:"nodeHolds"`
	JobState      string   `json:"jobState"`
}

type deviceVectorExpect struct {
	Outcome     *string `json:"outcome,omitempty"`
	Refusal     *string `json:"refusal,omitempty"`
	Action      *string `json:"action,omitempty"`
	Late        *bool   `json:"late,omitempty"`
	LateSeconds *int64  `json:"lateSeconds,omitempty"`
	Completes   *bool   `json:"completes,omitempty"`
	Notify      *bool   `json:"notify,omitempty"`
	Preview     *string `json:"preview,omitempty"`
	Parked      *bool   `json:"parked,omitempty"`
	Edit        *string `json:"edit,omitempty"`
	Reschedule  *string `json:"reschedule,omitempty"`
}

func deviceVectorTime(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestVectorDeviceJobDecisions(t *testing.T) {
	seen := map[string]int{}
	contracttest.Run(t, "scheduled-mail-v1", "device-v1.json", func(t *testing.T, c contracttest.Case) {
		var in deviceVectorInput
		var want deviceVectorExpect
		c.DecodeInput(t, &in)
		c.DecodeExpect(t, &want)
		seen[in.Decision]++
		switch in.Decision {
		case "device-schedule":
			route, refusal := DeviceScheduleRoute(in.Kind, in.DeviceJobs, deviceVectorTime(t, in.Due), deviceVectorTime(t, in.Now))
			if string(route) != *want.Outcome || refusal != *want.Refusal {
				t.Fatalf("[%s] route = %s %q, want %s %q", c.ID, route, refusal, *want.Outcome, *want.Refusal)
			}
		case "device-send":
			send, late, by := DeviceSendDue(deviceVectorTime(t, in.Due), deviceVectorTime(t, in.Now))
			action := "missed"
			if send {
				action = "send"
			}
			if action != *want.Action || late != *want.Late || int64(by/time.Second) != *want.LateSeconds {
				t.Fatalf("[%s] = %s late %v by %v, want %s %v %ds", c.ID, action, late, by, *want.Action, *want.Late, *want.LateSeconds)
			}
		case "device-credentials-unreadable":
			action := "missed"
			if DeviceCredentialsWait(deviceVectorTime(t, in.Due), deviceVectorTime(t, in.Now)) {
				action = "wait"
			}
			if action != *want.Action {
				t.Fatalf("[%s] = %s, want %s", c.ID, action, *want.Action)
			}
		case "device-source-moved":
			if got := DeviceSourceMoved(deviceVectorTime(t, in.Due), deviceVectorTime(t, in.Now), NodeHold(in.NodeHolds)); string(got) != *want.Outcome {
				t.Fatalf("[%s] = %s, want %s", c.ID, got, *want.Outcome)
			}
		case "device-follow-up-reply":
			facts := ReplyFacts{FollowUpFrom: in.FollowUpFrom, ReceivedAt: deviceVectorTime(t, in.ReceivedAt), InSent: in.InSent,
				From: in.From, OwnAddresses: map[string]bool{}, AutoSubmitted: in.AutoSubmitted}
			if in.SentAt != nil {
				at := deviceVectorTime(t, *in.SentAt)
				facts.SentAt = &at
			}
			for _, address := range in.OwnAddresses {
				facts.OwnAddresses[NormalizedAddress(address)] = true
			}
			if got := DeviceFollowUpCompletes(facts); got != *want.Completes {
				t.Fatalf("[%s] completes = %v, want %v", c.ID, got, *want.Completes)
			}
		case "device-follow-up-due":
			action, notify, preview := DeviceFollowUpDue(in.Sent, in.HeldBySend, in.Answered, in.Alerts, in.Recipient)
			if string(action) != *want.Action || notify != *want.Notify || preview != *want.Preview {
				t.Fatalf("[%s] = %s %v %q, want %s %v %q", c.ID, action, notify, preview, *want.Action, *want.Notify, *want.Preview)
			}
		case "device-edit", "device-reschedule", "":
			// A store transaction with no pure decider (SaveDraft's sendLaterJobID, the runner's Reschedule): the job
			// runner's reader runs it.
		default:
			t.Fatalf("[%s] unknown decision %q", c.ID, in.Decision)
		}
	})
	for _, decision := range []string{"device-schedule", "device-send", "device-credentials-unreadable", "device-source-moved", "device-follow-up-reply", "device-follow-up-due"} {
		if seen[decision] == 0 {
			t.Fatalf("no %s case ran", decision)
		}
	}
}
