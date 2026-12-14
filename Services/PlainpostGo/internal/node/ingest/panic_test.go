package ingest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// panicSession panics in Apply and MoveMany, as a provider reply that hits a bug would.
type panicSession struct{ provider.ProviderSession }

func (panicSession) Apply(context.Context, provider.Operation) (provider.OperationOutcome, error) {
	var refs []provider.ProviderMessageRef
	_ = refs[3] // index out of range
	return provider.OperationOutcome{}, nil
}

func (panicSession) MoveMany(context.Context, provider.MoveManyOperation) (provider.OperationOutcome, error) {
	panic("poison reply")
}

type panicResolver struct{ fakeResolver }

func (panicResolver) ResolveNodeActionMessage(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (provider.ProviderMessageRef, error) {
	var ref *provider.ProviderMessageRef
	return *ref, nil // nil dereference
}

// A panic on the lane is the claim's failure: retried on the backoff on the attempt its
// claim took, failed once the attempts are spent, and the worker goes on to the next pass.
func TestActionWorkerCountsALanePanicAsAnAttempt(t *testing.T) {
	before := safego.Count(safego.Actions)
	store := &fakeActionStore{claims: []ClaimedAction{junkMove("a1", 2), junkMove("a2", maxActionAttempts)}, outcomes: map[string]ActionOutcome{}}
	worker := actionWorker(store, fakeResolver{}, nil)
	worker.Lane = func(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
		return fn(panicSession{})
	}
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.outcomes["a1"]; got.State != "pending" || got.NextAttempt.IsZero() || !strings.Contains(got.Reason, "node worker panic (actions)") {
		t.Fatalf("a1 = %#v", got)
	}
	if got := store.outcomes["a2"]; got.State != "failed" {
		t.Fatalf("a2 = %#v, want failed after %d attempts", got, maxActionAttempts)
	}
	if got := safego.Count(safego.Actions) - before; got != 2 {
		t.Fatalf("panics counted = %d, want 2", got)
	}
	// The worker keeps serving: the next claim runs on a healthy lane.
	store.claims = []ClaimedAction{junkMove("a3", 1)}
	worker.Lane = func(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
		return fn(&fakeSession{outcome: provider.OperationOutcome{State: provider.OutcomeApplied}})
	}
	if err := worker.RunOnce(context.Background()); err != nil || store.outcomes["a3"].State != "done" {
		t.Fatalf("after the panic: err=%v a3=%#v", err, store.outcomes["a3"])
	}
}

func TestActionWorkerCountsAResolvePanicAsAnAttempt(t *testing.T) {
	store := &fakeActionStore{claims: []ClaimedAction{junkMove("a1", 1)}, outcomes: map[string]ActionOutcome{}}
	session := &fakeSession{outcome: provider.OperationOutcome{State: provider.OutcomeApplied}}
	if err := actionWorker(store, panicResolver{}, session).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.outcomes["a1"]; got.State != "pending" || len(session.applied) != 0 {
		t.Fatalf("a1 = %#v applied = %d", got, len(session.applied))
	}
}

// A batch move that panics fails the batch: each claim waits its backoff, on its attempt.
func TestBulkActionWorkerCountsABatchPanicAsEachClaimsAttempt(t *testing.T) {
	before := safego.Count(safego.BulkActions)
	store := &bulkStore{outcomes: map[string]ActionOutcome{}}
	store.claims = bulkClaims(t, 3, func(i int) string { return "INBOX/" + string(rune('1'+i)) }, Action{DestinationRole: "junk"})
	lanes := 0
	worker := bulkWorker(store, bulkResolver{}, panicSession{}, &lanes)
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.states(); got["pending"] != 3 {
		t.Fatalf("states = %v, want 3 pending", got)
	}
	if safego.Count(safego.BulkActions) == before {
		t.Fatal("the batch panic was not counted")
	}
}

// panicClaimStore panics on every claim: the pass itself panics.
type panicClaimStore struct {
	fakeActionStore
	claimed chan struct{}
}

func (s *panicClaimStore) ClaimIngestActions(context.Context, string, time.Time, time.Duration, int, ActionClass) ([]ClaimedAction, error) {
	select {
	case s.claimed <- struct{}{}:
	default:
	}
	panic("claim bug")
}

// A pass that panics is recovered: the loop keeps running and stops with its context.
func TestActionWorkerLoopSurvivesAPanickingPass(t *testing.T) {
	before := safego.Count(safego.Actions)
	store := &panicClaimStore{claimed: make(chan struct{}, 1)}
	worker := actionWorker(store, fakeResolver{}, &fakeSession{})
	ctx, cancel := context.WithCancel(context.Background())
	done := worker.Start(ctx)
	select {
	case <-store.claimed:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker never passed")
	}
	deadline := time.Now().Add(5 * time.Second)
	for safego.Count(safego.Actions) == before && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if safego.Count(safego.Actions) == before {
		t.Fatal("the pass panic was not counted")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not stop")
	}
}
