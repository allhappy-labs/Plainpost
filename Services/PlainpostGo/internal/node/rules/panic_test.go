package rules

import (
	"context"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A rule action whose provider run panics is retried on the backoff, on the attempt its
// claim took, and failed once the attempts are spent; the worker keeps serving.
func TestWorkerCountsAPanickingRunAsAnAttempt(t *testing.T) {
	before := safego.Count(safego.Rules)
	store := newFakeWorkerStore(testClaim(ActionMoveToJunk, 2))
	worker := testWorker(store, func(provider.Operation) (provider.OperationOutcome, error) {
		var m map[string]*provider.OperationOutcome
		return *m["x"], nil // nil dereference
	})
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.retried[string(ActionMoveToJunk)].IsZero() || !strings.Contains(store.errors[string(ActionMoveToJunk)], "node worker panic (rules)") {
		t.Fatalf("retried=%v errors=%v", store.retried, store.errors)
	}
	store.claimed = []ClaimedAction{testClaim(ActionMoveToJunk, MaxAttempts)}
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.finished[string(ActionMoveToJunk)]; got != StateFailed {
		t.Fatalf("after %d attempts: %v, want failed", MaxAttempts, got)
	}
	if got := safego.Count(safego.Rules) - before; got != 2 {
		t.Fatalf("panics counted = %d, want 2", got)
	}
}

// A panic resolving the target is the action's failure too.
func TestWorkerCountsAPanickingResolveAsAnAttempt(t *testing.T) {
	store := &panicTargetStore{fakeWorkerStore: newFakeWorkerStore(testClaim(ActionMoveToJunk, 1))}
	ran := false
	worker := testWorker(store, func(provider.Operation) (provider.OperationOutcome, error) { ran = true; return applied() })
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ran || store.retried[string(ActionMoveToJunk)].IsZero() {
		t.Fatalf("ran=%v retried=%v", ran, store.retried)
	}
}

type panicTargetStore struct{ *fakeWorkerStore }

func (*panicTargetStore) RuleActionTarget(context.Context, identity.AccountID, identity.LogicalMailboxID, string, provider.SpecialUse) (provider.ProviderMessageRef, provider.MailboxRef, error) {
	panic("target bug")
}
