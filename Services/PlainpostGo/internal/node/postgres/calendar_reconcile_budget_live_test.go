package postgres

import (
	"context"
	"testing"
	"time"
)

// Pending dispatch retries (for example while a mailbox needs remapping) never
// consume the bounded reconciliation budget of a later uncertain write.
func TestCalendarLiveReconcileBudgetIndependentOfPendingRetries(t *testing.T) {
	_, s := calendarLiveDeliveryStore(t)
	ctx := context.Background()
	op := calendarLiveResponse(liveAccount, "long-pending", "accepted")
	if _, err := s.BeginOperation(ctx, op); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i := 0; i < 20; i++ {
		now = now.Add(24 * time.Hour)
		claimed, err := s.ClaimPending(ctx, "retry-worker", now)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("pending claim %d = %v %v", i, claimed, err)
		}
	}
	current, err := s.Operation(ctx, liveAccount, op.Command.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	inFlight := current.Receipt
	inFlight.Calendar = "in_flight"
	if err := s.AdvanceOperation(ctx, liveAccount, op.Command.OperationID, current.Receipt, inFlight); err != nil {
		t.Fatal(err)
	}
	uncertain := inFlight
	uncertain.Calendar, uncertain.Code = "uncertain", "confirmation_pending"
	if err := s.AdvanceOperation(ctx, liveAccount, op.Command.OperationID, inFlight, uncertain); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	claimed, err := s.ClaimPending(ctx, "reconcile-worker", now)
	if err != nil || len(claimed) != 1 || claimed[0].Receipt.Calendar != "uncertain" {
		t.Fatalf("uncertain write after long pending retries was never reconciled: %v %v", claimed, err)
	}
}
