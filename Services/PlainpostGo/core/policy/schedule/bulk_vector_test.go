package schedule

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The reader of Protocol/scheduled-mail-v1/fixtures/bulk-decision-v1.json: the deciders in
// bulk.go. Go only; the app reads only the job's state.

type bulkDecisionInput struct {
	Decision        string   `json:"decision"`
	MoveStates      []string `json:"moveStates"`
	Queued          int      `json:"queued"`
	Action          string   `json:"action"`
	DestinationPath string   `json:"destinationPath"`
}

type bulkDecisionExpect struct {
	Step *string `json:"step"`
	Role *string `json:"role"`
	Path *string `json:"path"`
}

func TestVectorScheduledMailBulkDecision(t *testing.T) {
	result := contracttest.Run(t, "scheduled-mail-v1", "bulk-decision-v1.json", func(t *testing.T, c contracttest.Case) {
		var in bulkDecisionInput
		c.DecodeInput(t, &in)
		var want bulkDecisionExpect
		c.DecodeExpect(t, &want)
		switch in.Decision {
		case "run", "after-queue":
			step := DecideBulkRun(in.MoveStates)
			if in.Decision == "after-queue" {
				step = BulkAfterQueue(in.Queued)
			}
			if want.Step == nil || string(step) != *want.Step {
				t.Fatalf("[%s] step = %s, want %v", c.ID, step, want.Step)
			}
		case "destination":
			role, path := BulkMoveDestination(in.Action, in.DestinationPath)
			if want.Role == nil || want.Path == nil || role != *want.Role || path != *want.Path {
				t.Fatalf("[%s] destination = (%q, %q), want (%v, %v)", c.ID, role, path, want.Role, want.Path)
			}
		default:
			t.Fatalf("[%s] unknown decision %q", c.ID, in.Decision)
		}
	})
	if result.Ran != 11 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 11 run and none pending", result)
	}
}
