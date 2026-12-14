package clientapi

import (
	"bytes"
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// mutationApplier keeps the raw durable mutation graph private to clientapi.
// Main swaps only complete *Service values constructed by
// NewRuntimeMutationService.
type mutationApplier interface {
	Apply(context.Context, sessionauth.Principal, []byte) (provider.OperationOutcome, error)
}

// ApplyMutation performs the public canonical gate, then delegates exactly
// once to mutation.Service.Apply, run detached from the request (runMutation).
// Result mapping intentionally retains only the frozen idempotency key and
// terminal/pending state.
func (service *Service) ApplyMutation(ctx context.Context, principal sessionauth.Principal, request MutationRequest) (MutationResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return MutationResult{}, err
	}
	operation, err := DecodeOperationV2(request.CanonicalOperation)
	if err != nil {
		return MutationResult{}, serviceProblem(ProblemInvalidRequest)
	}
	reencoded, err := EncodeOperationV2(operation)
	if err != nil || !bytes.Equal(reencoded, request.CanonicalOperation) {
		return MutationResult{}, serviceProblem(ProblemInvalidRequest)
	}
	if isScheduledJobOperation(operation.Unsigned.Variant.Kind) {
		if service == nil || service.scheduledJobs == nil {
			return MutationResult{}, serviceProblem(ProblemUnavailable)
		}
		return service.scheduledJobs.apply(ctx, principal, operation)
	}
	if service == nil || service.mutations == nil {
		return MutationResult{}, serviceProblem(ProblemUnavailable)
	}
	// A user's mail change spends the tenant's provider-operation budget before
	// anything is recorded; over it, the provider "asked to slow down".
	if err := service.operationLimit.Wait(ctx); err != nil {
		if errors.Is(err, provider.ErrRateLimited) {
			limitedMutations.Add(1)
		}
		return MutationResult{}, mapGoogleSetupError(err)
	}
	// The run is detached from this request and answers pending when it has not
	// finished within mutationAnswerWait (mutation_runs.go).
	outcome, err := service.runMutation(ctx, principal, request.CanonicalOperation)
	if err != nil {
		if errors.Is(err, errMutationRecorded) && request.AcceptsRecorded {
			// Durable and running on the Node, which finishes it without the device.
			return MutationResult{IdempotencyKey: operation.Unsigned.IdempotencyKey, State: "recorded"}, nil
		}
		// An app that predates "recorded" would take it for an unknown answer: it is told
		// "pending" and replays, joining the run or reading its result from the journal.
		if errors.Is(err, errMutationRecorded) || errors.Is(err, mutation.ErrInProgress) || errors.Is(err, mutation.ErrReconciliationRequired) {
			return MutationResult{IdempotencyKey: operation.Unsigned.IdempotencyKey, State: "pending"}, nil
		}
		return MutationResult{}, mapMutationError(err)
	}
	state, ok := publicMutationState(outcome)
	if !ok {
		return MutationResult{}, serviceProblem(ProblemUnavailable)
	}
	return MutationResult{IdempotencyKey: operation.Unsigned.IdempotencyKey, State: state}, nil
}

func mapMutationError(err error) error {
	switch {
	case errors.Is(err, mutation.ErrSendingLimitReached):
		refusedRecipients.Add(1)
		return serviceProblemBecause(ProblemConflict, ReasonSendingLimitReached)
	case errors.Is(err, mutation.ErrUnauthorized):
		return serviceProblem(ProblemUnauthorized)
	case errors.Is(err, mutation.ErrConflict), errors.Is(err, mutation.ErrInvalidRequest):
		return serviceProblem(ProblemConflict)
	case errors.Is(err, mutation.ErrProviderUnavailable), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return serviceProblem(ProblemUnavailable)
	default:
		return serviceProblem(ProblemUnavailable)
	}
}

func publicMutationState(outcome provider.OperationOutcome) (string, bool) {
	switch outcome.State {
	case provider.OutcomeApplied:
		return "applied", true
	case provider.OutcomeRejected:
		return "rejected", true
	case provider.OutcomeConflicted:
		return "conflicted", true
	case provider.OutcomeDeliveryUncertain:
		return "delivery_uncertain", true
	default:
		return "", false
	}
}
