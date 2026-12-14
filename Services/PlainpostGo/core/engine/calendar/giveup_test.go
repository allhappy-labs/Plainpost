package calendar

import (
	"context"
	cal "github.com/allhappy-labs/plainpost/services/core/calendar"
	"slices"
	"testing"
	"time"
)

// P7-u1 review: an uncertain write the worker reads back MaxReconcileAttempts times without proof is never claimed
// again. That is a terminal state the API shows: CalendarReceipts lists it as abandoned (its last receipt still there),
// calendarChanged{receipts} names it once, and nothing writes it again.
func TestCalendarDirectGivenUpWriteIsAbandoned(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	connection := w.configureCalDAV("setup-1")
	connections, err := w.engine.Connections(ctx, testAccountID)
	if err != nil || len(connections) != 1 {
		t.Fatalf("connections %+v %v", connections, err)
	}
	w.dav.FailPuts(true)
	if _, err := w.engine.Command(ctx, testAccountID, createCommand("create-lost", connection, connections[0].Calendars[0].ID)); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.announced = nil
	w.mu.Unlock()
	abandoned := func() []string {
		_, _, out, err := w.engine.Receipts(ctx, testAccountID, []string{"create-lost"})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for i := 0; i < 80 && len(abandoned()) == 0; i++ {
		w.pass()
		w.clock.Advance(6 * time.Hour)
	}
	receipts, unknown, given, err := w.engine.Receipts(ctx, testAccountID, []string{"create-lost"})
	if err != nil || len(unknown) != 0 || !slices.Equal(given, []string{"create-lost"}) {
		t.Fatalf("never given up: %+v %v %v %v (journal %s)", receipts, unknown, given, err, w.journal("create-lost"))
	}
	if len(receipts) != 1 || receipts[0].Calendar != "uncertain" {
		t.Fatalf("the last receipt isn't kept: %+v", receipts)
	}
	w.restart()
	if got := abandoned(); !slices.Equal(got, []string{"create-lost"}) {
		t.Fatalf("give-up lost on restart: %v", got)
	}
	puts := w.dav.PutCount()
	for i := 0; i < 4; i++ {
		w.pass()
		w.clock.Advance(24 * time.Hour)
	}
	if n := w.dav.PutCount(); n != puts {
		t.Fatalf("written again after the give-up: %d PUTs, was %d", n, puts)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !slices.Equal(w.announced, []string{"create-lost"}) {
		t.Fatalf("receipts changes %v, want the give-up once", w.announced)
	}
}

func TestCalendarDirectLastReconciliationIsNotPrematurelyAbandoned(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	connection := w.configureCalDAV("setup-final")
	connections, err := w.engine.Connections(ctx, testAccountID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.engine.Command(ctx, testAccountID, createCommand("last-read", connection, connections[0].Calendars[0].ID)); err != nil {
		t.Fatal(err)
	}
	account := w.engine.accountID(testAccountID)
	op, err := w.store.Operation(ctx, account, "last-read")
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []cal.StepState{"in_flight", "uncertain"} {
		next := op.Receipt
		next.Calendar = state
		next.Code = "confirmation_pending"
		if err := w.store.AdvanceOperation(ctx, account, "last-read", op.Receipt, next); err != nil {
			t.Fatal(err)
		}
		op.Receipt = next
	}
	for i := 0; i < cal.MaxReconcileAttempts; i++ {
		w.clock.Advance(3 * time.Hour)
		claimed, err := w.store.ClaimPending(ctx, "test", w.clock.Now())
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim %d: %+v %v", i, claimed, err)
		}
		op = claimed[0]
	}
	_, _, abandoned, err := w.engine.Receipts(ctx, testAccountID, []string{"last-read"})
	if err != nil || len(abandoned) != 0 {
		t.Fatalf("abandoned while final read is in flight: %v %v", abandoned, err)
	}
	next := op.Receipt
	next.Calendar = "confirmed"
	next.Revision = "late-confirmed"
	next.Code = ""
	if err := w.store.AdvanceOperation(ctx, account, "last-read", op.Receipt, next); err != nil {
		t.Fatal(err)
	}
	receipts, _, abandoned, err := w.engine.Receipts(ctx, testAccountID, []string{"last-read"})
	if err != nil || len(abandoned) != 0 || len(receipts) != 1 || receipts[0].Calendar != "confirmed" {
		t.Fatalf("lost final confirmation: %+v %v %v", receipts, abandoned, err)
	}
}
