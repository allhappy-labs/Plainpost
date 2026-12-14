package storetest

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

func testOperationJournal(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	connected(t, s, a, connA, "email", calOne)
	op := editOperation(a, connA, "op-1", "changed")
	first, err := s.BeginOperation(t.Context(), op)
	must(t, "begin", err)
	second, err := s.BeginOperation(t.Context(), op)
	must(t, "begin again", err)
	if first.Receipt != second.Receipt || !first.CreatedAt.Equal(second.CreatedAt) || first.Receipt.Calendar != "pending" {
		t.Fatalf("retry receipt %+v vs %+v", second.Receipt, first.Receipt)
	}
	changed := op
	changed.Digest[0] ^= 1
	_, err = s.BeginOperation(t.Context(), changed)
	wantErr(t, "changed digest", err, calendar.ErrConflict)
	_, err = s.BeginOperation(t.Context(), editOperation(a, connA, "op-1", "different"))
	wantErr(t, "immutable command", err, calendar.ErrConflict)
	stale := editOperation(a, connA, "op-2", "x")
	stale.Command.Generation, stale.Generation = 2, 2
	stale = withBody(stale)
	_, err = s.BeginOperation(t.Context(), stale)
	wantErr(t, "stale generation", err, calendar.ErrStaleGeneration)
	read, err := s.Operation(t.Context(), a, "op-1")
	must(t, "Operation", err)
	if read.Digest != op.Digest || read.Command.Edit == nil || read.Command.Edit.Title != "changed" || read.Generation != 1 {
		t.Fatalf("operation = %+v", read)
	}
	_, err = s.Operation(t.Context(), a, "nope")
	wantErr(t, "unknown", err, calendar.ErrNotFound)
	// The step graph.
	prior := read.Receipt
	next := prior
	next.Calendar = "confirmed"
	wantErr(t, "pending to confirmed", s.AdvanceOperation(t.Context(), a, "op-1", prior, next), calendar.ErrConflict)
	next.Calendar = "in_flight"
	must(t, "to in_flight", s.AdvanceOperation(t.Context(), a, "op-1", prior, next))
	wantErr(t, "lost race", s.AdvanceOperation(t.Context(), a, "op-1", prior, next), calendar.ErrConflict)
	done := next
	done.Calendar, done.Revision, done.SentCopy = "confirmed", "etag-2", "not_applicable"
	must(t, "to confirmed", s.AdvanceOperation(t.Context(), a, "op-1", next, done))
	bad := done
	bad.SentCopy = "bogus"
	wantErr(t, "bad sent copy", s.AdvanceOperation(t.Context(), a, "op-1", done, bad), calendar.ErrInvalid)
	read, _ = s.Operation(t.Context(), a, "op-1")
	if read.Receipt.Calendar != "confirmed" || read.Receipt.Revision != "etag-2" || read.Receipt.SentCopy != "not_applicable" {
		t.Fatalf("advanced = %+v", read.Receipt)
	}
	wantErr(t, "unknown advance", s.AdvanceOperation(t.Context(), a, "nope", calendar.Receipt{OperationID: "nope", Owner: "email", Calendar: "pending", Delivery: "pending"}, calendar.Receipt{OperationID: "nope", Owner: "email", Calendar: "in_flight", Delivery: "pending"}), calendar.ErrStaleGeneration)
}

func testClaimLeasesAndExpiry(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	connected(t, s, a, connA, "caldav_server", calOne)
	op := responseOperation(a, connA, "op-1", false)
	admitted, err := s.BeginOperation(t.Context(), op)
	must(t, "begin", err)
	// Unfrozen work is never claimed.
	connected(t, s, a, connB, "email", calTwo)
	_, err = s.BeginOperation(t.Context(), editOperation(a, connB, "op-edit", "x"))
	must(t, "begin edit", err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	claimed, err := s.ClaimPending(t.Context(), "worker-1", now)
	must(t, "claim", err)
	if len(claimed) != 1 || claimed[0].Receipt.OperationID != "op-1" || claimed[0].Attempts != 1 || claimed[0].LeaseUntil.Before(now.Add(time.Minute)) {
		t.Fatalf("claimed = %+v", claimed)
	}
	if again, err := s.ClaimPending(t.Context(), "worker-2", now.Add(time.Second)); err != nil || len(again) != 0 {
		t.Fatalf("leased work claimed again: %+v %v", again, err)
	}
	// The worker moves it in flight, then dies; after the lease the claim makes it uncertain (read back first).
	flight := admitted.Receipt
	flight.Calendar = "in_flight"
	must(t, "in flight", s.AdvanceOperation(t.Context(), a, "op-1", admitted.Receipt, flight))
	later := now.Add(3 * time.Hour)
	claimed, err = s.ClaimPending(t.Context(), "worker-2", later)
	must(t, "claim expired", err)
	if len(claimed) != 1 || claimed[0].Receipt.Calendar != "uncertain" || claimed[0].Receipt.Code != "reconciliation_required" || claimed[0].ReconcileAttempts != 1 {
		t.Fatalf("expired claim = %+v", claimed)
	}
	// An uncertain response never returns to pending.
	back := claimed[0].Receipt
	back.Calendar = "pending"
	wantErr(t, "uncertain edit to pending", s.AdvanceOperation(t.Context(), a, "op-1", claimed[0].Receipt, back), calendar.ErrConflict)
	if bad, err := s.ClaimPending(t.Context(), "", later); err == nil || bad != nil {
		t.Fatalf("empty worker claimed %v %v", bad, err)
	}
}

func testIntentAliasAndHiddenCopy(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	connected(t, s, a, connA, "caldav_server", calOne)
	r := res(a, connA, calOne, resource1, "etag-1", eventICS)
	synced(t, s, a, connA, calOne, "c-1", r)
	first, err := s.BeginOperation(t.Context(), responseOperation(a, connA, "click-1", true))
	must(t, "begin", err)
	// A repeated click is the same intent: it answers the canonical operation, under its own digest.
	repeat := responseOperation(a, connA, "click-2", true)
	aliased, err := s.BeginOperation(t.Context(), repeat)
	must(t, "repeat", err)
	if aliased.Receipt.OperationID != "click-1" || aliased.Digest != repeat.Digest {
		t.Fatalf("alias = %+v", aliased.Receipt)
	}
	byAlias, err := s.Operation(t.Context(), a, "click-2")
	must(t, "Operation by alias", err)
	if byAlias.Receipt.OperationID != "click-1" || byAlias.Digest != repeat.Digest {
		t.Fatalf("alias read = %+v", byAlias.Receipt)
	}
	if again, err := s.BeginOperation(t.Context(), repeat); err != nil || again.Receipt.OperationID != "click-1" {
		t.Fatalf("alias replay = %+v %v", again.Receipt, err)
	}
	changed := repeat
	changed.Digest[0] ^= 1
	_, err = s.BeginOperation(t.Context(), changed)
	wantErr(t, "alias with another digest", err, calendar.ErrConflict)
	must(t, "SavePrepared", s.SavePrepared(t.Context(), a, "click-1", first.Frozen.Prepared, first.Frozen.Mail))
	other := first.Frozen.Prepared
	other.Data = []byte("other")
	wantErr(t, "SavePrepared replace", s.SavePrepared(t.Context(), a, "click-1", other, first.Frozen.Mail), calendar.ErrConflict)
	// The declined copy, confirmed at the resource's revision, is hidden from the window.
	flight := first.Receipt
	flight.Calendar = "in_flight"
	must(t, "in flight", s.AdvanceOperation(t.Context(), a, "click-1", first.Receipt, flight))
	done := flight
	done.Calendar, done.Revision = "confirmed", "etag-1"
	must(t, "confirmed", s.AdvanceOperation(t.Context(), a, "click-1", flight, done))
	got, err := s.Resources(t.Context(), a, []calendar.CalendarID{calOne})
	must(t, "Resources", err)
	if len(got) != 0 {
		t.Fatalf("hidden copy listed: %+v", got)
	}
	hidden, err := s.CalendarResourceHidden(t.Context(), r)
	if err != nil || !hidden {
		t.Fatalf("CalendarResourceHidden = %v %v", hidden, err)
	}
	conns, _ := s.Connections(t.Context(), a)
	all, err := s.CalendarHiddenResources(t.Context(), conns[0], calOne)
	if err != nil || !all[resource1]["etag-1"] {
		t.Fatalf("CalendarHiddenResources = %v %v", all, err)
	}
	// A new revision of the resource shows again.
	r.Revision = "etag-2"
	synced(t, s, a, connA, calOne, "c-2", r)
	if got, _ := s.Resources(t.Context(), a, []calendar.CalendarID{calOne}); len(got) != 1 {
		t.Fatalf("new revision hidden: %+v", got)
	}
}

func testCreateInvitationAllowance(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	connected(t, s, a, connA, "email", calOne)
	op := createOperation(a, connA, "create-1", "one@example.test", "two@example.test")
	op.InvitationAllowance = 3
	_, err := s.BeginOperation(t.Context(), op)
	must(t, "first create", err)
	// Two identical new events are two intents.
	op2 := createOperation(a, connA, "create-2", "three@example.test", "four@example.test")
	op2.InvitationAllowance = 3
	_, err = s.BeginOperation(t.Context(), op2)
	wantErr(t, "past the allowance", err, calendar.ErrCreateInvitationAllowance)
	op3 := createOperation(a, connA, "create-3", "three@example.test")
	op3.InvitationAllowance = 3
	if got, err := s.BeginOperation(t.Context(), op3); err != nil || got.Receipt.OperationID != "create-3" {
		t.Fatalf("within the allowance: %+v %v", got.Receipt, err)
	}
	// An uncertain create may go back to pending for another write (its identity is derived).
	read, _ := s.Operation(t.Context(), a, "create-1")
	flight := read.Receipt
	flight.Calendar = "in_flight"
	must(t, "in flight", s.AdvanceOperation(t.Context(), a, "create-1", read.Receipt, flight))
	uncertain := flight
	uncertain.Calendar = "uncertain"
	must(t, "uncertain", s.AdvanceOperation(t.Context(), a, "create-1", flight, uncertain))
	back := uncertain
	back.Calendar = "pending"
	must(t, "uncertain create to pending", s.AdvanceOperation(t.Context(), a, "create-1", uncertain, back))
}

func testDisconnectKeepsStartedWork(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	connected(t, s, a, connA, "caldav_server", calOne)
	synced(t, s, a, connA, calOne, "c-1", res(a, connA, calOne, resource1, "etag-1", eventICS))
	started, err := s.BeginOperation(t.Context(), responseOperation(a, connA, "started", false))
	must(t, "begin started", err)
	flight := started.Receipt
	flight.Calendar = "in_flight"
	must(t, "in flight", s.AdvanceOperation(t.Context(), a, "started", started.Receipt, flight))
	_, err = s.BeginOperation(t.Context(), editOperation(a, connA, "queued-edit", "x"))
	wantErr(t, "owner mismatch", err, calendar.ErrConflict)
	wantErr(t, "stale disconnect", s.Disconnect(t.Context(), a, connA, 2), calendar.ErrStaleGeneration)
	must(t, "disconnect", s.Disconnect(t.Context(), a, connA, 1))
	conns, err := s.Connections(t.Context(), a)
	must(t, "Connections", err)
	if len(conns) != 1 || conns[0].Enabled || conns[0].Generation != 2 {
		t.Fatalf("after disconnect = %+v", conns)
	}
	if cols, _ := s.Collections(t.Context(), a, nil); len(cols) != 0 {
		t.Fatalf("collections kept: %+v", cols)
	}
	op, err := s.Operation(t.Context(), a, "started")
	must(t, "started kept", err)
	if op.Receipt.Calendar != "uncertain" || op.Receipt.Code != "disconnected" || op.Frozen == nil || len(op.Frozen.Prepared.Data) != 0 || len(op.Frozen.Source.Data) != 0 {
		t.Fatalf("started after disconnect = %+v frozen %+v", op.Receipt, op.Frozen)
	}
	if claimed, err := s.ClaimPending(t.Context(), "w", time.Now().Add(time.Hour)); err != nil || len(claimed) != 0 {
		t.Fatalf("disconnected work claimed: %+v %v", claimed, err)
	}
	// The same intent after reconnecting replays the kept receipt, never a second send.
	connected(t, s, a, connB, "caldav_server", calTwo)
	again := responseOperation(a, connB, "after", false)
	if got, err := s.BeginOperation(t.Context(), again); err != nil || got.Receipt.OperationID != "started" || got.Receipt.Calendar != "uncertain" {
		t.Fatalf("response after reconnect = %+v %v", got.Receipt, err)
	}
}
