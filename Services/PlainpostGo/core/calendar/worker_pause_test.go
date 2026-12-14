package calendar

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// pauseStore counts the claims a pass makes, and can hold one open.
type pauseStore struct {
	Store
	claims  int
	entered chan struct{}
	leave   chan struct{}
}

func (store *pauseStore) ClaimPending(context.Context, string, time.Time) ([]OperationRecord, error) {
	store.claims++
	if store.entered != nil {
		store.entered <- struct{}{}
		<-store.leave
	}
	return nil, nil
}

// A paused worker claims nothing, and a pass counts itself before it looks at the
// gate: a pass already claiming shows in InFlight until it ends, so a drain that
// sees zero after pausing knows nothing can be submitted any more.
func TestWorkerPauseStopsClaimsAndCountsBeforeTheGate(t *testing.T) {
	store := &pauseStore{entered: make(chan struct{}, 1), leave: make(chan struct{})}
	worker := &Worker{Service: &ResponseService{Store: store}}
	done := make(chan error, 1)
	go func() { done <- worker.RunOnce(context.Background()) }()
	<-store.entered
	worker.Pause(true)
	if got := worker.InFlight(); got != 1 {
		t.Fatalf("in flight during a claim = %d, want 1", got)
	}
	close(store.leave)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := worker.InFlight(); got != 0 {
		t.Fatalf("in flight after the pass = %d", got)
	}
	store.entered = nil
	claims := store.claims
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.claims != claims {
		t.Fatal("a paused worker claimed")
	}
	if got := worker.InFlight(); got != 0 {
		t.Fatalf("in flight after a paused pass = %d", got)
	}
	worker.Pause(false)
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.claims != claims+1 {
		t.Fatal("a resumed worker did not claim")
	}
}

type pauseInvitationStore struct {
	InvitationReconciliationStore
	pending int
}

func (store *pauseInvitationStore) PendingInvitationJobs(context.Context, identity.AccountID) ([]Invitation, error) {
	store.pending++
	return nil, nil
}

func TestInvitationReconcilerPauseStopsClaims(t *testing.T) {
	store := &pauseInvitationStore{}
	factory := func(context.Context, Connection) (Provider, error) { return nil, nil }
	reconciler := &InvitationReconciler{Store: store, Factory: factory, Apply: func(Resource, Invitation) ([]byte, error) { return nil, nil }}
	id, err := identity.ParseAccountID("40000000-0000-4000-8000-000000000999")
	if err != nil {
		t.Fatal(err)
	}
	reconciler.Pause(true)
	if err := reconciler.RunOnce(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if store.pending != 0 || reconciler.InFlight() != 0 {
		t.Fatalf("paused: pending reads %d, in flight %d", store.pending, reconciler.InFlight())
	}
	reconciler.Pause(false)
	if err := reconciler.RunOnce(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if store.pending != 1 {
		t.Fatalf("resumed: pending reads %d, want 1", store.pending)
	}
}
