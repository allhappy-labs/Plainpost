package schedule

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The reader of Protocol/scheduled-mail-v1/fixtures/decision-v1.json: the deciders in decide.go
// and JobChangeable.
// Go only; the app asks the Node rather than deciding these itself.

type decisionVectorInput struct {
	Decision        string   `json:"decision"`
	Kind            string   `json:"kind"`
	Operation       string   `json:"operation"`
	Due             string   `json:"due"`
	Now             string   `json:"now"`
	OtherDue        *string  `json:"otherDue"`
	Began           *string  `json:"began"`
	UndoSend        bool     `json:"undoSend"`
	Sent            bool     `json:"sent"`
	DraftSentAt     *string  `json:"draftSentAt"`
	SentCopyAt      *string  `json:"sentCopyAt"`
	Standing        bool     `json:"standing"`
	State           string   `json:"state"`
	HeldBySend      bool     `json:"heldBySend"`
	Answered        bool     `json:"answered"`
	Alerts          bool     `json:"alerts"`
	Recipient       string   `json:"recipient"`
	SentAt          *string  `json:"sentAt"`
	FollowUpFrom    string   `json:"followUpFrom"`
	ReceivedAt      string   `json:"receivedAt"`
	InSent          bool     `json:"inSent"`
	From            string   `json:"from"`
	OwnAddresses    []string `json:"ownAddresses"`
	AutoSubmitted   bool     `json:"autoSubmitted"`
	PayloadDue      bool     `json:"payloadDue"`
	SendDue         *string  `json:"sendDue"`
	Limit           int      `json:"limit"`
	JobKind         string   `json:"jobKind"`
	JobExists       bool     `json:"jobExists"`
	CreatedInWindow int      `json:"createdInWindow"`
	To              int      `json:"to"`
	CC              int      `json:"cc"`
	BCC             int      `json:"bcc"`
}

// decisionVectorExpect holds every decision's answer; a case sets only its own.
type decisionVectorExpect struct {
	Refusal     *string `json:"refusal,omitempty"`
	Late        *bool   `json:"late,omitempty"`
	LateSeconds *int64  `json:"lateSeconds,omitempty"`
	Pushes      *bool   `json:"pushes,omitempty"`
	Defers      *bool   `json:"defers,omitempty"`
	ClockStart  *string `json:"clockStart,omitempty"`
	Action      *string `json:"action,omitempty"`
	Push        *bool   `json:"push,omitempty"`
	Preview     *string `json:"preview,omitempty"`
	Transition  *string `json:"transition,omitempty"`
	Dismisses   *bool   `json:"dismisses,omitempty"`
	Changeable  *bool   `json:"changeable,omitempty"`
	Applies     *bool   `json:"applies,omitempty"`
	Refused     *bool   `json:"refused,omitempty"`
	WindowStart *string `json:"windowStart,omitempty"`
}

func vectorTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		t.Fatalf("time %q: %v", value, err)
	}
	return parsed.UTC()
}

func vectorOptionalTime(t *testing.T, value *string) *time.Time {
	t.Helper()
	if value == nil {
		return nil
	}
	parsed := vectorTime(t, *value)
	return &parsed
}

func ptr[T any](value T) *T { return &value }

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func formatOptionalTime(value *time.Time) *string {
	if value == nil {
		return nil
	}
	return ptr(value.UTC().Format(time.RFC3339))
}

// decide runs one case's decider and spells its answer as the vectors do.
func decide(t *testing.T, in decisionVectorInput) decisionVectorExpect {
	t.Helper()
	switch in.Decision {
	case "schedule-time":
		return decisionVectorExpect{Refusal: ptr(ScheduleTimeRefusal(in.Kind, in.Operation, vectorTime(t, in.Due), vectorTime(t, in.Now)))}
	case "order":
		other := vectorOptionalTime(t, in.OtherDue)
		var otherDue time.Time
		if other != nil {
			otherDue = *other
		}
		if in.Kind == KindScheduledSend {
			return decisionVectorExpect{Refusal: ptr(SendBeforeReminderRefusal(vectorTime(t, in.Due), otherDue, other != nil))}
		}
		return decisionVectorExpect{Refusal: ptr(ReminderAfterSendRefusal(vectorTime(t, in.Due), otherDue, other != nil))}
	case "sent-push":
		var began time.Time
		if at := vectorOptionalTime(t, in.Began); at != nil {
			began = *at
		}
		late, by := SentLateness(vectorTime(t, in.Due), began)
		return decisionVectorExpect{Late: ptr(late), LateSeconds: ptr(int64(by / time.Second)), Pushes: ptr(SentPushes(in.UndoSend, late))}
	case "saving-wait":
		return decisionVectorExpect{Defers: ptr(SavingWaitDefers(vectorTime(t, in.Due), vectorTime(t, in.Now)))}
	case "follow-up-clock":
		start := FollowUpClockStart(in.Sent, vectorTime(t, in.Now), vectorOptionalTime(t, in.DraftSentAt), vectorOptionalTime(t, in.SentCopyAt))
		return decisionVectorExpect{ClockStart: formatOptionalTime(start)}
	case "follow-up-run":
		action := DecideFollowUpRun(FollowUpRunFacts{Standing: in.Standing, State: in.State, Sent: in.Sent, HeldBySend: in.HeldBySend, Answered: in.Answered})
		push, preview := action == FollowUpComeDue && in.Alerts, ""
		if push {
			preview = FollowUpDuePreview(in.Recipient)
		}
		return decisionVectorExpect{Action: ptr(string(action)), Push: ptr(push), Preview: ptr(preview)}
	case "follow-up-reply":
		own := map[string]bool{}
		for _, address := range in.OwnAddresses {
			own[NormalizedAddress(address)] = true
		}
		return decisionVectorExpect{Transition: ptr(ReplyTransition(ReplyFacts{
			State: in.State, SentAt: vectorOptionalTime(t, in.SentAt), FollowUpFrom: in.FollowUpFrom,
			ReceivedAt: vectorTime(t, in.ReceivedAt), InSent: in.InSent, From: in.From, OwnAddresses: own,
			AutoSubmitted: in.AutoSubmitted,
		}))}
	case "follow-up-change":
		if in.Operation == OperationCancel {
			return decisionVectorExpect{Dismisses: ptr(FollowUpChangeable(in.Standing, in.State))}
		}
		facts := FollowUpUpdateFacts{PayloadDue: in.PayloadDue, Due: vectorTime(t, in.Due), Now: vectorTime(t, in.Now), Standing: in.Standing, State: in.State, Sent: in.Sent}
		if sendDue := vectorOptionalTime(t, in.SendDue); sendDue != nil {
			facts.SendHeld, facts.SendDue = true, *sendDue
		}
		return decisionVectorExpect{Refusal: ptr(FollowUpUpdateRefusal(facts))}
	case "daily-cap":
		applies := DailySendCapApplies(in.Limit, in.Operation, in.JobKind)
		return decisionVectorExpect{
			Applies: ptr(applies), Refused: ptr(applies && DailySendCapRefuses(in.Limit, in.JobExists, in.CreatedInWindow)),
			WindowStart: ptr(DailySendCapWindowStart(vectorTime(t, in.Now)).Format(time.RFC3339)),
		}
	case "job-change":
		return decisionVectorExpect{Changeable: ptr(JobChangeable(in.State))}
	case "recipient-cap":
		return decisionVectorExpect{Refusal: ptr(RecipientLimitRefusal(in.Limit, in.To, in.CC, in.BCC))}
	}
	t.Fatalf("unknown decision %q", in.Decision)
	return decisionVectorExpect{}
}

func TestVectorScheduledMailDecision(t *testing.T) {
	result := contracttest.Run(t, "scheduled-mail-v1", "decision-v1.json", func(t *testing.T, c contracttest.Case) {
		var in decisionVectorInput
		c.DecodeInput(t, &in)
		var want decisionVectorExpect
		c.DecodeExpect(t, &want)
		got := decide(t, in)
		if gotJSON, wantJSON := mustJSON(t, got), mustJSON(t, want); gotJSON != wantJSON {
			t.Fatalf("[%s] got %s, want %s", c.ID, gotJSON, wantJSON)
		}
	})
	if result.Ran != 83 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 83 run and none pending", result)
	}
}
