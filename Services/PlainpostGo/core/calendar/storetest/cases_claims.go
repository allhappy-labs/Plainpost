package storetest

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/storerules"
)

// advanceTo moves an operation's receipt to next and returns it.
func advanceTo(t *testing.T, s Store, op calendar.OperationRecord, mutate func(*calendar.Receipt)) calendar.OperationRecord {
	t.Helper()
	next := op.Receipt
	mutate(&next)
	must(t, "advance "+op.Receipt.OperationID, s.AdvanceOperation(t.Context(), op.Account, op.Receipt.OperationID, op.Receipt, next))
	op.Receipt = next
	return op
}

// An SMTP submission whose claim expired while in flight can't be read back: the next claim ends it uncertain with
// acceptance_unknown and an unknown sent copy, clears its lease, and never returns it for dispatch again.
func testExpiredDeliveryInFlight(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	connected(t, s, a, connA, "email", calOne)
	op, err := s.BeginOperation(t.Context(), createOperation(a, connA, "create-1", "guest@example.test"))
	must(t, "begin", err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	claimed, err := s.ClaimPending(t.Context(), "worker-1", now)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %+v %v", claimed, err)
	}
	op = advanceTo(t, s, op, func(r *calendar.Receipt) { r.Calendar = "in_flight" })
	op = advanceTo(t, s, op, func(r *calendar.Receipt) { r.Calendar, r.Revision, r.Event = "confirmed", "etag-1", "event-1" })
	// The confirmed write's delivery is claimable work: the worker takes it and starts the submission.
	claimed, err = s.ClaimPending(t.Context(), "worker-1", now.Add(time.Hour))
	if err != nil || len(claimed) != 1 || claimed[0].Receipt.Delivery != "pending" {
		t.Fatalf("delivery claim = %+v %v", claimed, err)
	}
	op = advanceTo(t, s, op, func(r *calendar.Receipt) { r.Delivery = "in_flight" })
	// The worker dies; past its lease the next claim settles the delivery and returns nothing.
	later := now.Add(6 * time.Hour)
	claimed, err = s.ClaimPending(t.Context(), "worker-2", later)
	if err != nil || len(claimed) != 0 {
		t.Fatalf("expired delivery claimed: %+v %v", claimed, err)
	}
	read, err := s.Operation(t.Context(), a, "create-1")
	must(t, "Operation", err)
	if read.Receipt.Calendar != "confirmed" || read.Receipt.Delivery != "uncertain" || read.Receipt.Code != "acceptance_unknown" || read.Receipt.SentCopy != "unknown" || !read.LeaseUntil.IsZero() {
		t.Fatalf("expired delivery = %+v lease %v", read.Receipt, read.LeaseUntil)
	}
	if again, err := s.ClaimPending(t.Context(), "worker-3", later.Add(24*time.Hour)); err != nil || len(again) != 0 {
		t.Fatalf("uncertain delivery claimed again: %+v %v", again, err)
	}
	// An uncertain submission is never sent again: it can't go back to pending or in flight.
	back := read.Receipt
	back.Delivery = "pending"
	wantErr(t, "uncertain delivery to pending", s.AdvanceOperation(t.Context(), a, "create-1", read.Receipt, back), calendar.ErrConflict)
}

// A claim only takes work whose connection is enabled at the generation it was admitted under.
func testClaimSkipsDisabledAndStaleConnections(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	connected(t, s, a, connA, "caldav_server", calOne)
	connected(t, s, a, connB, "caldav_server", calTwo)
	connected(t, s, a, connC, "caldav_server")
	// Each answers its own invitation: one intent apiece, no aliasing.
	response := func(conn calendar.ConnectionID, id string) calendar.OperationRecord {
		op := responseOperation(a, conn, id, false)
		op.Command.Invitation = calendar.InvitationID("inv-" + id)
		return withBody(op)
	}
	_, err := s.BeginOperation(t.Context(), response(connA, "stale"))
	must(t, "begin stale", err)
	_, err = s.BeginOperation(t.Context(), response(connB, "disabled"))
	must(t, "begin disabled", err)
	// connA moves to generation 2 (still enabled); connB is disabled at generation 2.
	next := connection(a, connA, "caldav_server")
	next.Generation = 2
	must(t, "connA generation 2", s.PutConnection(t.Context(), next, 1))
	off := connection(a, connB, "caldav_server")
	off.Generation, off.Enabled = 2, false
	must(t, "connB disabled", s.PutConnection(t.Context(), off, 1))
	now := time.Now().UTC().Truncate(time.Millisecond)
	if claimed, err := s.ClaimPending(t.Context(), "w", now); err != nil || len(claimed) != 0 {
		t.Fatalf("claimed work of a stale or disabled connection: %+v %v", claimed, err)
	}
	// Work on an enabled connection at its generation is still claimed past the skipped rows.
	_, err = s.BeginOperation(t.Context(), response(connC, "fresh"))
	must(t, "begin fresh", err)
	claimed, err := s.ClaimPending(t.Context(), "w", now)
	if err != nil || len(claimed) != 1 || claimed[0].Receipt.OperationID != "fresh" {
		t.Fatalf("claim past skipped work = %+v %v", claimed, err)
	}
	for _, id := range []string{"stale", "disabled"} {
		op, err := s.Operation(t.Context(), a, id)
		must(t, "Operation "+id, err)
		if op.Receipt.Calendar != "pending" || op.Attempts != 0 || !op.LeaseUntil.IsZero() {
			t.Fatalf("%s touched by a claim: %+v attempts %d lease %v", id, op.Receipt, op.Attempts, op.LeaseUntil)
		}
	}
}

// An uncertain write is read back at most calendar.MaxReconcileAttempts times; then no claim returns it.
func testClaimStopsAfterReconcileAttempts(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	connected(t, s, a, connA, "caldav_server", calOne)
	op, err := s.BeginOperation(t.Context(), responseOperation(a, connA, "op-1", false))
	must(t, "begin", err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	if claimed, err := s.ClaimPending(t.Context(), "w", now); err != nil || len(claimed) != 1 {
		t.Fatalf("first claim = %+v %v", claimed, err)
	}
	advanceTo(t, s, op, func(r *calendar.Receipt) { r.Calendar = "in_flight" })
	at := now
	for attempt := 1; attempt <= calendar.MaxReconcileAttempts; attempt++ {
		at = at.Add(3 * time.Hour) // past the longest lease (2 min << 6)
		claimed, err := s.ClaimPending(t.Context(), "w", at)
		if err != nil || len(claimed) != 1 || claimed[0].Receipt.Calendar != "uncertain" || claimed[0].ReconcileAttempts != uint64(attempt) {
			t.Fatalf("reconcile claim %d = %+v %v", attempt, claimed, err)
		}
		if want := storerules.ClaimLeaseFor(true, 0, int64(attempt-1)); !claimed[0].LeaseUntil.Equal(at.Add(want)) {
			t.Fatalf("reconcile claim %d lease until %v, want %v", attempt, claimed[0].LeaseUntil, at.Add(want))
		}
	}
	if claimed, err := s.ClaimPending(t.Context(), "w", at.Add(24*time.Hour)); err != nil || len(claimed) != 0 {
		t.Fatalf("claimed past the reconcile bound: %+v %v", claimed, err)
	}
	read, err := s.Operation(t.Context(), a, "op-1")
	must(t, "Operation", err)
	if read.Receipt.Calendar != "uncertain" || read.ReconcileAttempts != uint64(calendar.MaxReconcileAttempts) {
		t.Fatalf("after the bound = %+v attempts %d", read.Receipt, read.ReconcileAttempts)
	}
}
