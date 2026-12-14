package mutation

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/activity"
	wire "github.com/allhappy-labs/plainpost/services/protocol/activity"
)

// ActivityItem is one object a signed operation changes and the action-contract name of
// what it does to it (agent-actions design §2.4).
type ActivityItem struct {
	Action string
	Target wire.Target
}

// ActivityPlanner is the verifier's account of a verified signed operation for the
// activity log: each object it changes. It reads only bytes Preflight (or a recorded
// receipt) already accepted.
type ActivityPlanner interface {
	PlanActivity(canonical []byte) ([]ActivityItem, error)
}

// withActivity wraps a parent's run: once it ends (a terminal outcome, no error), every
// object the operation names gets its activity entry with the parent's actor and result
// (design §2.7, #24). An exact replay of an ended parent appends again, which the log
// skips, so an entry a failed append missed is written by the next replay. A failed
// append fails the call, so the device replays.
func (service *Service) withActivity(ctx context.Context, canonical []byte, parent VerifiedParent) func(provider.OperationOutcome, error) (provider.OperationOutcome, error) {
	return func(outcome provider.OperationOutcome, err error) (provider.OperationOutcome, error) {
		if err != nil {
			return outcome, err
		}
		if err := service.recordActivity(ctx, canonical, parent, outcome); err != nil {
			return provider.OperationOutcome{}, err
		}
		return outcome, nil
	}
}

func (service *Service) recordActivity(ctx context.Context, canonical []byte, parent VerifiedParent, outcome provider.OperationOutcome) error {
	log, ok := service.store.(activity.Log)
	if !ok {
		return nil // a test journal without a log
	}
	planner, ok := service.verifier.(ActivityPlanner)
	if !ok {
		return nil
	}
	result, ok := activity.ResultOf(outcome.State)
	if !ok {
		return nil // not an end: nothing to record yet
	}
	items, err := planner.PlanActivity(canonical)
	if err != nil {
		return ErrConflict
	}
	if len(items) == 0 {
		return nil
	}
	at := activity.Second(service.now())
	records := make([]activity.Record, len(items))
	for index, item := range items {
		records[index] = activity.Record{At: at, Actor: parent.Actor, Action: item.Action, Target: item.Target, Result: result, OperationID: parent.IdempotencyKey}
	}
	// Like the provider outcome's own write, the entry outlives a caller that left.
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), providerOutcomePersistTimeout)
	defer cancel()
	if err := log.AppendActivity(persist, service.account, records); err != nil {
		return mapJournalError(err)
	}
	return nil
}
