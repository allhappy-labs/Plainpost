package jobs

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The core readers of snooze-v1 and scheduled-mail-v1 (phase 6 plan, decision 10; P6-j): the cases whose decision
// the local job runner makes, read through this package's deciders (decide.go), so a job on the device decides as
// the Sync Node's scheduler and snooze worker do. The other cases (follow-ups, replies, rescues, caps) are the Node's
// alone; core/policy's own readers run every case.
//
//   - scheduled-mail-v1 decision-v1 "schedule-time" of a new scheduled_send → ScheduleRefusal(undoSend)
//   - scheduled-mail-v1 decision-v1 "sent-push" → Lateness and Reports (an Undo Send's when undoSend, else a
//     reminder's)
//   - snooze-v1 decision-v1 "schedule" → ScheduleRefusal(directSnooze) and ScheduleRefusal(directRemind)
//   - snooze-v1 decision-v1 "local-end" → a local snooze ended on a real store through the runner
//     (TestVectorLocalSnoozeDecisions, snooze_test.go): the Inbox shows it again, a return is recorded, JobDue notifies

func vectorTime(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// decodeLoose reads only the fields a reader needs from a case whose other fields belong to other deciders.
func decodeLoose(t *testing.T, c contracttest.Case, raw json.RawMessage, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("[%s] %v", c.ID, err)
	}
}

func TestVectorScheduledMailJobDecisions(t *testing.T) {
	var scheduleTime, sentPush int
	contracttest.Run(t, "scheduled-mail-v1", "decision-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Decision  string  `json:"decision"`
			Kind      string  `json:"kind"`
			Operation string  `json:"operation"`
			Due       string  `json:"due"`
			Now       string  `json:"now"`
			Began     *string `json:"began"`
			UndoSend  bool    `json:"undoSend"`
		}
		decodeLoose(t, c, c.Input, &in)
		switch {
		case in.Decision == "schedule-time" && in.Kind == "scheduled_send" && in.Operation == "schedule_job":
			scheduleTime++
			var want struct {
				Refusal string `json:"refusal"`
			}
			c.DecodeExpect(t, &want)
			if got := ScheduleRefusal(sqlite.JobKindUndoSend, vectorTime(t, in.Due), vectorTime(t, in.Now)); got != want.Refusal {
				t.Fatalf("[%s] refusal %q, want %q", c.ID, got, want.Refusal)
			}
		case in.Decision == "sent-push":
			sentPush++
			var want struct {
				Late        bool  `json:"late"`
				LateSeconds int64 `json:"lateSeconds"`
				Pushes      bool  `json:"pushes"`
			}
			c.DecodeExpect(t, &want)
			var began time.Time
			if in.Began != nil {
				began = vectorTime(t, *in.Began)
			}
			kind := sqlite.JobKindDirectRemind
			if in.UndoSend {
				kind = sqlite.JobKindUndoSend
			}
			late, by := Lateness(vectorTime(t, in.Due), began)
			if late != want.Late || int64(by/time.Second) != want.LateSeconds || Reports(kind, late) != want.Pushes {
				t.Fatalf("[%s] late %v by %v reports %v, want %+v", c.ID, late, by, Reports(kind, late), want)
			}
		}
	})
	if scheduleTime != 3 || sentPush != 7 {
		t.Fatalf("read %d schedule-time and %d sent-push cases, want 3 and 7", scheduleTime, sentPush)
	}
}

func TestVectorSnoozeJobDecisions(t *testing.T) {
	read := 0
	contracttest.Run(t, "snooze-v1", "decision-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Op    string `json:"op"`
			DueAt string `json:"dueAt"`
			Now   string `json:"now"`
		}
		decodeLoose(t, c, c.Input, &in)
		if in.Op != "schedule" {
			return
		}
		read++
		var want struct {
			Allowed bool `json:"allowed"`
		}
		c.DecodeExpect(t, &want)
		for _, kind := range []string{sqlite.JobKindDirectSnooze, sqlite.JobKindDirectRemind} {
			refusal := ScheduleRefusal(kind, vectorTime(t, in.DueAt), vectorTime(t, in.Now))
			if (refusal == "") != want.Allowed {
				t.Fatalf("[%s] %s refusal %q, want allowed %v", c.ID, kind, refusal, want.Allowed)
			}
		}
	})
	if read != 3 {
		t.Fatalf("read %d schedule cases, want 3", read)
	}
}
