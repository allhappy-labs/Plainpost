package router

import (
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/activity"
)

// journaledActor reads the actor a change was journaled for. An outside agent's change under a local agent grant
// (agent-actions slice 7) names no run: its grant stands as the run, so the Node records the agent, not the person.
func TestJournaledActorReadsAGrantAsTheAgentsRun(t *testing.T) {
	for _, c := range []struct {
		stored string
		want   activity.OperationActor
		err    error
	}{
		{`{"origin":"agent","surface":"mcp","grantID":"7d2c1f0e-5b6a-5c4d-8e3f-2a1b0c9d8e7f"}`,
			activity.OperationActor{Origin: activity.OriginAgent, RunID: "7d2c1f0e-5b6a-5c4d-8e3f-2a1b0c9d8e7f", Surface: "mcp"}, nil},
		{`{"origin":"agent","runID":"run-1","surface":"agent_chat"}`,
			activity.OperationActor{Origin: activity.OriginAgent, RunID: "run-1", Surface: "agent_chat"}, nil},
		{`{"origin":"agent","surface":"mcp"}`, activity.OperationActor{}, ErrInvalidIntent},
		{`{"origin":"human","grantID":"7d2c1f0e-5b6a-5c4d-8e3f-2a1b0c9d8e7f"}`, activity.OperationActor{Origin: activity.OriginHuman}, nil},
	} {
		stored := c.stored
		got, err := journaledActor(&stored)
		if !errors.Is(err, c.err) || got != c.want {
			t.Errorf("%s: %+v, %v; want %+v, %v", c.stored, got, err, c.want, c.err)
		}
	}
}
