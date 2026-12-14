package admission

import (
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// calendar-draft-v1 (phase 7 P7-v3): the event editor's draft → the wire create
// or the first problem. Captured from Swift's CalendarEventDraft.wireCreate; Go's
// answer is ValidateDraft, and every create it returns must pass the Node's own
// admission (calendar.ValidateCreate).

type draftVectorInput struct {
	Draft Draft `json:"draft"`
	Now   int64 `json:"now"`
}

type draftVectorExpect struct {
	Create  *calendar.Create `json:"create,omitempty"`
	Problem *DraftProblem    `json:"problem,omitempty"`
}

func TestVectorCalendarDraft(t *testing.T) {
	contracttest.Run(t, "calendar-draft-v1", "draft-v1.json", func(t *testing.T, c contracttest.Case) {
		var input draftVectorInput
		var expect draftVectorExpect
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		create, problem := ValidateDraft(input.Draft)
		if expect.Problem != nil {
			if problem == nil || *problem != *expect.Problem {
				t.Fatalf("problem %+v (create %+v), want %+v", problem, create, *expect.Problem)
			}
			return
		}
		if problem != nil {
			t.Fatalf("problem %+v, want a create", *problem)
		}
		if expect.Create == nil {
			t.Fatal("expect has neither create nor problem")
		}
		if !reflect.DeepEqual(create, *expect.Create) {
			t.Fatalf("create\n %+v\nwant\n %+v", create, *expect.Create)
		}
		if err := calendar.ValidateCreate(create); err != nil {
			t.Fatalf("the Node refuses the create: %v", err)
		}
	})
}
