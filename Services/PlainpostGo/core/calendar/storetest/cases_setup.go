package storetest

import (
	"crypto/sha256"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func setupRecord(account identity.AccountID, op string, conn calendar.ConnectionID, expected uint64, code string) calendar.SetupRecord {
	r := calendar.SetupRecord{Account: account, OperationID: op, Connection: conn, ExpectedGeneration: expected, Generation: expected + 1, TrustEpoch: 1, State: "pending", Digest: sha256.Sum256([]byte(op))}
	if code != "" {
		r.AuthorizationDigest = sha256.Sum256([]byte(code))
	}
	return r
}

func pendingConnection(account identity.AccountID, conn calendar.ConnectionID, generation uint64) calendar.Connection {
	c := connection(account, conn, "email")
	// The Node's setup admits the connection enabled at its first generation; a failure disables it.
	c.Generation = generation
	return c
}

func testSetupJournal(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	record := setupRecord(a, "setup-1", connA, 0, "code-1")
	got, err := s.BeginCalendarSetup(t.Context(), record, pendingConnection(a, connA, 1))
	must(t, "begin", err)
	if got.State != "pending" {
		t.Fatalf("begun = %+v", got)
	}
	// An exact retry answers the same record; another request under the same operation conflicts.
	if again, err := s.BeginCalendarSetup(t.Context(), record, pendingConnection(a, connA, 1)); err != nil || again.Digest != record.Digest {
		t.Fatalf("retry = %+v %v", again, err)
	}
	changed := record
	changed.Digest[0] ^= 1
	_, err = s.BeginCalendarSetup(t.Context(), changed, pendingConnection(a, connA, 1))
	wantErr(t, "changed setup", err, calendar.ErrConflict)
	// A consumed authorization code can't start another setup.
	_, err = s.BeginCalendarSetup(t.Context(), setupRecord(a, "setup-2", connB, 0, "code-1"), pendingConnection(a, connB, 1))
	wantErr(t, "code reuse", err, calendar.ErrConflict)
	wantErr(t, "skip in_flight", s.AdvanceCalendarSetup(t.Context(), record, "pending", "confirmed"), calendar.ErrConflict)
	must(t, "in flight", s.AdvanceCalendarSetup(t.Context(), record, "pending", "in_flight"))
	record.State = "in_flight"
	record.Result = `{"kind":"result"}`
	done := connection(a, connA, "email")
	must(t, "complete", s.CompleteCalendarSetup(t.Context(), record, done, []calendar.Collection{collection(calOne, connA)}))
	read, err := s.CalendarSetup(t.Context(), a, "setup-1")
	must(t, "CalendarSetup", err)
	if read.State != "confirmed" || read.Result != `{"kind":"result"}` || read.AuthorizationDigest != record.AuthorizationDigest {
		t.Fatalf("setup = %+v", read)
	}
	conns, _ := s.Connections(t.Context(), a)
	if len(conns) != 1 || !conns[0].Enabled || conns[0].Generation != 1 {
		t.Fatalf("connection = %+v", conns)
	}
	if cols, _ := s.Collections(t.Context(), a, nil); len(cols) != 1 || cols[0].ID != calOne {
		t.Fatalf("collections = %+v", cols)
	}
	_, err = s.CalendarSetup(t.Context(), a, "missing")
	wantErr(t, "missing setup", err, calendar.ErrNotFound)
	// A reconnect settles work admitted under the replaced generation.
	_, err = s.BeginOperation(t.Context(), editOperation(a, connA, "old-edit", "x"))
	must(t, "begin edit", err)
	reconnect := setupRecord(a, "setup-3", connA, 1, "code-3")
	_, err = s.BeginCalendarSetup(t.Context(), reconnect, pendingConnection(a, connA, 2))
	must(t, "begin reconnect", err)
	must(t, "reconnect in flight", s.AdvanceCalendarSetup(t.Context(), reconnect, "pending", "in_flight"))
	reconnect.State = "in_flight"
	next := connection(a, connA, "email")
	next.Generation = 2
	must(t, "complete reconnect", s.CompleteCalendarSetup(t.Context(), reconnect, next, []calendar.Collection{collection(calTwo, connA)}))
	op, err := s.Operation(t.Context(), a, "old-edit")
	must(t, "old edit", err)
	if op.Receipt.Calendar != "failed" || op.Receipt.Delivery != "not_needed" || op.Receipt.Code != "stale_generation" {
		t.Fatalf("old edit = %+v", op.Receipt)
	}
	// Disconnect through the journal, replayed exactly.
	disconnect := calendar.SetupRecord{Account: a, OperationID: "disconnect-1", Connection: connA, ExpectedGeneration: 2, Generation: 3, TrustEpoch: 1, Digest: sha256.Sum256([]byte("disconnect-1"))}
	c, err := s.DisconnectCalendar(t.Context(), disconnect)
	must(t, "DisconnectCalendar", err)
	if c.ID != connA || c.Enabled || c.Generation != 3 || c.Endpoint != "https://calendar.example.test" {
		t.Fatalf("disconnected = %+v", c)
	}
	if replay, err := s.DisconnectCalendar(t.Context(), disconnect); err != nil || replay.ID != connA || replay.Generation != 3 {
		t.Fatalf("replay = %+v %v", replay, err)
	}
	disconnect.Digest[0] ^= 1
	_, err = s.DisconnectCalendar(t.Context(), disconnect)
	wantErr(t, "changed disconnect", err, calendar.ErrConflict)
}

func testFailedCreationSupersedes(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	fail := func(op string, conn calendar.ConnectionID, to calendar.StepState) {
		t.Helper()
		record := setupRecord(a, op, conn, 0, "")
		_, err := s.BeginCalendarSetup(t.Context(), record, pendingConnection(a, conn, 1))
		must(t, "begin "+op, err)
		must(t, "in flight "+op, s.AdvanceCalendarSetup(t.Context(), record, "pending", "in_flight"))
		record.State = "in_flight"
		must(t, "fail "+op, s.AdvanceCalendarSetup(t.Context(), record, "in_flight", to))
	}
	fail("first", connA, "failed")
	conns, _ := s.Connections(t.Context(), a)
	if len(conns) != 1 || conns[0].Enabled || !conns[0].SetupFailed {
		t.Fatalf("failed creation = %+v", conns)
	}
	fail("second", connB, "uncertain")
	conns, _ = s.Connections(t.Context(), a)
	visible := 0
	for _, c := range conns {
		if c.SetupFailed {
			visible++
			if c.ID != connB {
				t.Fatalf("an older attempt stays visible: %+v", c)
			}
		}
	}
	if visible != 1 {
		t.Fatalf("visible failed attempts = %d (%+v)", visible, conns)
	}
	// The visible failed row is removable.
	removal := calendar.SetupRecord{Account: a, OperationID: "remove-b", Connection: connB, ExpectedGeneration: 1, Generation: 2, TrustEpoch: 1, Digest: sha256.Sum256([]byte("remove-b"))}
	if _, err := s.DisconnectCalendar(t.Context(), removal); err != nil {
		t.Fatalf("remove failed attempt: %v", err)
	}
	// The superseded one isn't (its generation moved on).
	stale := calendar.SetupRecord{Account: a, OperationID: "remove-a", Connection: connA, ExpectedGeneration: 1, Generation: 2, TrustEpoch: 1, Digest: sha256.Sum256([]byte("remove-a"))}
	_, err := s.DisconnectCalendar(t.Context(), stale)
	wantErr(t, "remove superseded", err, calendar.ErrStaleGeneration)
}
