package clientapi

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
)

// A user's mutation past the tenant's provider-operation budget is refused before
// anything is recorded, as the provider asking to slow down: a state the apps handle.
func TestOverLimitMutationIsARateLimitedProblem(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 7)
	first, _ := mutationVerifierOperation(t, principal, logical, "limited-first")
	second, _ := mutationVerifierOperation(t, principal, logical, "limited-second")
	applier := &mutationApplierStub{outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	service := &Service{mutations: applier, operationLimit: provider.NewOperationLimiter(provider.OperationLimit{PerMinute: 1, Burst: 1})}
	if result, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: first}); err != nil || result.State != "applied" {
		t.Fatalf("first = %#v, %v", result, err)
	}
	_, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: second})
	if ProblemCategory(err) != ProblemUnavailable || ProblemReasonOf(err) != ReasonProviderRateLimited {
		t.Fatalf("over the limit = %v (%s, %s)", err, ProblemCategory(err), ProblemReasonOf(err))
	}
	if len(applier.calls) != 1 {
		t.Fatalf("the refused mutation reached the mutation service: %d calls", len(applier.calls))
	}
}

// Scheduling a job is Node-local and a scheduled send runs from the Node's scheduler,
// not a request: neither spends the user's provider budget.
func TestBucketNeverTouchesIdleOrScheduledSend(t *testing.T) {
	limiter := provider.NewOperationLimiter(provider.OperationLimit{PerMinute: 1, Burst: 1})
	if err := limiter.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	principal := clientAPIHTTPPrincipalForPolicy()
	store := &recordingJobStore{state: scheduler.ResultApplied}
	service := &Service{
		scheduledJobs:  &scheduledJobApplier{store: store, authority: recordingAuthority{}, registry: scheduler.NewRegistry()},
		operationLimit: limiter,
	}
	operation := signedScheduleOperation(t, principal)
	operation.Unsigned.Variant.JobKind = scheduler.KindScheduledSend
	canonical, err := EncodeOperationV2(operation)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical}); err != nil || result.State != "applied" {
		t.Fatalf("a schedule with the budget spent = %#v, %v", result, err)
	}
}
