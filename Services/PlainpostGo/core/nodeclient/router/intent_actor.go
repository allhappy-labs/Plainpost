package router

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/allhappy-labs/plainpost/services/protocol/activity"
)

// journaledActor is the Node operation actor of a journaled change (node-sync.operation.v2, #24): the actor
// PerformAction or Undo journaled (core-api ActionActor as JSON: origin, runID, surface, grantID), so an Ask Mail change is
// signed as its agent run and a rule's as the rule, never as the person. A row with no actor is the person's own
// change (the zero actor). A stored actor that does not decode, or that the Node's actor rules refuse, is
// ErrInvalidIntent: signing it as the person instead would put an agent's change in the person's name.
func journaledActor(stored *string) (activity.OperationActor, error) {
	if stored == nil || strings.TrimSpace(*stored) == "" {
		return activity.OperationActor{}, nil
	}
	var wire struct {
		Origin  string  `json:"origin"`
		RunID   *string `json:"runID"`
		Surface *string `json:"surface"`
		GrantID *string `json:"grantID"`
	}
	if err := json.Unmarshal([]byte(*stored), &wire); err != nil {
		return activity.OperationActor{}, ErrInvalidIntent
	}
	actor := activity.OperationActor{Origin: activity.Origin(wire.Origin)}
	if wire.RunID != nil {
		actor.RunID = *wire.RunID
	} else if wire.GrantID != nil && actor.Origin == activity.OriginAgent {
		// An outside agent's change under a local agent grant (agent-actions slice 7): the grant the core verified
		// stands as its run until TF-15 names agent runs, so the Node records the agent, never the person.
		actor.RunID = *wire.GrantID
	}
	if wire.Surface != nil {
		actor.Surface = *wire.Surface
	}
	if actor.Validate() != nil {
		return activity.OperationActor{}, ErrInvalidIntent
	}
	return actor, nil
}

type actorKey struct{}

// WithActor is ctx carrying the actor of the request it serves (core-api ActionActor as JSON, #24; TF-14): every row
// the router journals under ctx without an actor of its own (IntentOptions.Actor) takes it, so a change is signed and
// recorded as whoever asked for it. nil leaves the person's (the zero actor).
func WithActor(ctx context.Context, actor *string) context.Context {
	if actor == nil {
		return ctx
	}
	return context.WithValue(ctx, actorKey{}, *actor)
}

// ActorOf is the actor WithActor put on ctx, or nil.
func ActorOf(ctx context.Context) *string {
	if actor, ok := ctx.Value(actorKey{}).(string); ok {
		return &actor
	}
	return nil
}
