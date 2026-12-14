package storetest

import (
	"bytes"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

func testConnectionGenerationFence(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	c := connection(a, connA, "email")
	must(t, "create", s.PutConnection(t.Context(), c, 0))
	wantErr(t, "create twice", s.PutConnection(t.Context(), c, 0), calendar.ErrStaleGeneration)
	bad := c
	bad.ID = "not-a-uuid"
	wantErr(t, "bad id", s.PutConnection(t.Context(), bad, 0), calendar.ErrInvalid)
	bad = c
	bad.Generation = 3
	wantErr(t, "skipped generation", s.PutConnection(t.Context(), bad, 1), calendar.ErrInvalid)
	next := c
	next.Generation, next.Endpoint = 2, "https://other.example.test"
	must(t, "update", s.PutConnection(t.Context(), next, 1))
	wantErr(t, "stale update", s.PutConnection(t.Context(), next, 1), calendar.ErrStaleGeneration)
	conns, err := s.Connections(t.Context(), a)
	must(t, "Connections", err)
	if len(conns) != 1 || conns[0].Generation != 2 || conns[0].Endpoint != "https://other.example.test" || !conns[0].Enabled || conns[0].SetupFailed {
		t.Fatalf("connections = %+v", conns)
	}
	// Writes under an old generation are fenced.
	wantErr(t, "stale collections", s.PutCollections(t.Context(), a, connA, 1, []calendar.Collection{collection(calOne, connA)}), calendar.ErrStaleGeneration)
	must(t, "collections", s.PutCollections(t.Context(), a, connA, 2, []calendar.Collection{collection(calOne, connA)}))
	wantErr(t, "stale batch", s.CommitBatch(t.Context(), a, connA, 1, calOne, calendar.Batch{Checkpoint: "c", Complete: true}), calendar.ErrStaleGeneration)
	many := make([]calendar.Collection, calendar.MaxConnectionCalendars+1)
	wantErr(t, "catalog bound", s.PutCollections(t.Context(), a, connA, 2, many), calendar.ErrCalendarLimit)
}

func testAccountIsolation(t *testing.T, f Fixture) {
	s, a, b := f.Store, f.Account, f.Other
	connected(t, s, a, connA, "email", calOne)
	connected(t, s, b, connA, "email", calOne)
	synced(t, s, a, connA, calOne, "a-1", res(a, connA, calOne, resource1, "v1", "mine"))
	got, err := s.Resources(t.Context(), b, []calendar.CalendarID{calOne})
	must(t, "other's resources", err)
	if len(got) != 0 {
		t.Fatalf("other account sees %+v", got)
	}
	wantErr(t, "foreign resource", s.CommitBatch(t.Context(), b, connA, 1, calOne, calendar.Batch{Resources: []calendar.Resource{res(a, connA, calOne, resource1, "v1", "x")}, Checkpoint: "b", Complete: true}), calendar.ErrInvalid)
	must(t, "begin a", func() error {
		_, err := s.BeginOperation(t.Context(), editOperation(a, connA, "op-1", "mine"))
		return err
	}())
	_, err = s.Operation(t.Context(), b, "op-1")
	wantErr(t, "other's operation", err, calendar.ErrNotFound)
	if cp, err := s.Checkpoint(t.Context(), b, calOne); err != nil || cp != "" {
		t.Fatalf("other's checkpoint = %q %v", cp, err)
	}
}

func testBatchesAndCheckpoints(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	connected(t, s, a, connA, "email", calOne)
	if cp, err := s.Checkpoint(t.Context(), a, calOne); err != nil || cp != "" {
		t.Fatalf("first checkpoint = %q %v", cp, err)
	}
	first := res(a, connA, calOne, resource1, "v1", "original resource")
	synced(t, s, a, connA, calOne, "c-1", first, res(a, connA, calOne, "/calendars/one/e2.ics", "w1", "second"))
	wantErr(t, "incomplete", s.CommitBatch(t.Context(), a, connA, 1, calOne, calendar.Batch{Resources: []calendar.Resource{first}, Checkpoint: "partial"}), calendar.ErrIncompleteBatch)
	got, err := s.Resources(t.Context(), a, []calendar.CalendarID{calOne})
	must(t, "Resources", err)
	if len(got) != 2 || got[0].ProviderID != resource1 || string(got[0].Data) != "original resource" || got[0].ScheduleTag != "s-v1" || got[0].Kind != "caldav" {
		t.Fatalf("resources = %+v", got)
	}
	if cp, err := s.Checkpoint(t.Context(), a, calOne); err != nil || cp != "c-1" {
		t.Fatalf("checkpoint = %q %v", cp, err)
	}
	if at, err := s.RefreshedAt(t.Context(), a, calOne); err != nil || at.IsZero() || time.Since(at) > time.Hour {
		t.Fatalf("refreshed at = %v %v", at, err)
	}
	// A tombstone without bytes keeps the last bytes.
	gone := first
	gone.Data, gone.Deleted, gone.Revision = nil, true, "v2"
	synced(t, s, a, connA, calOne, "c-2", gone)
	got, _ = s.Resources(t.Context(), a, []calendar.CalendarID{calOne})
	if len(got) != 2 || !got[0].Deleted || string(got[0].Data) != "original resource" || got[0].Revision != "v2" {
		t.Fatalf("tombstone = %+v", got)
	}
	// A reset batch replaces the calendar's resources.
	must(t, "reset", s.CommitBatch(t.Context(), a, connA, 1, calOne, calendar.Batch{Reset: true, Resources: []calendar.Resource{res(a, connA, calOne, "/calendars/one/e3.ics", "x1", "third")}, Checkpoint: "c-3", Complete: true}))
	got, _ = s.Resources(t.Context(), a, []calendar.CalendarID{calOne})
	if len(got) != 1 || got[0].ProviderID != "/calendars/one/e3.ics" {
		t.Fatalf("after reset = %+v", got)
	}
	cols, err := s.Collections(t.Context(), a, nil)
	must(t, "Collections", err)
	if len(cols) != 1 || cols[0].ID != calOne || cols[0].Timezone != "Europe/Berlin" || !cols[0].Writable || !cols[0].SyncCollection {
		t.Fatalf("collections = %+v", cols)
	}
	if none, err := s.Collections(t.Context(), a, []calendar.CalendarID{}); err != nil || len(none) != 0 {
		t.Fatalf("empty selection = %+v %v", none, err)
	}
}

func testProjectionFences(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	connected(t, s, a, connA, "email", calOne)
	r := res(a, connA, calOne, resource1, "etag-1", eventICS)
	batch := calendar.Batch{Resources: []calendar.Resource{r}, Checkpoint: "p-1", Complete: true}
	e := event(a, connA, calOne, "event-1", resource1, "etag-1")
	wantErr(t, "batch without time", s.PublishProjection(t.Context(), a, connA, 1, calOne, "", &batch, time.Time{}, nil), calendar.ErrInvalid)
	wantErr(t, "nothing to extend", s.PublishProjection(t.Context(), a, connA, 1, calOne, "", nil, time.Time{}, []calendar.Event{e}), calendar.ErrConflict)
	must(t, "publish", s.PublishProjection(t.Context(), a, connA, 1, calOne, "", &batch, time.Now(), []calendar.Event{e}))
	got, err := s.CalendarEvent(t.Context(), a, "event-1")
	must(t, "CalendarEvent", err)
	if got.ID != "event-1" || got.Title != "Planning" || got.Revision != "etag-1" || got.Key.ProviderID != resource1 {
		t.Fatalf("event = %+v", got)
	}
	ev, source, err := s.EventResource(t.Context(), a, "event-1")
	must(t, "EventResource", err)
	if ev.ID != "event-1" || source.ProviderID != resource1 || !bytes.Equal(source.Data, []byte(eventICS)) || source.Revision != "etag-1" {
		t.Fatalf("event resource = %+v %+v", ev, source)
	}
	// Stale readers: a checkpoint that moved on, an event of another revision.
	second := e
	second.ID = "event-2"
	wantErr(t, "stale checkpoint", s.PublishProjection(t.Context(), a, connA, 1, calOne, "p-0", nil, time.Time{}, []calendar.Event{second}), calendar.ErrConflict)
	stale := second
	stale.Revision = "etag-0"
	wantErr(t, "stale revision", s.PublishProjection(t.Context(), a, connA, 1, calOne, "p-1", nil, time.Time{}, []calendar.Event{stale}), calendar.ErrConflict)
	must(t, "extend", s.PublishProjection(t.Context(), a, connA, 1, calOne, "p-1", nil, time.Time{}, []calendar.Event{second}))
	// An event ID can't move to another resource coordinate.
	moved := e
	moved.Key.RecurrenceID = "20260914T090000Z"
	wantErr(t, "moved mapping", s.PublishProjection(t.Context(), a, connA, 1, calOne, "p-1", nil, time.Time{}, []calendar.Event{moved}), calendar.ErrConflict)
	// A new resource generation drops the old projection as a whole.
	r2 := r
	r2.Revision = "etag-2"
	batch2 := calendar.Batch{Resources: []calendar.Resource{r2}, Checkpoint: "p-2", Complete: true}
	must(t, "republish", s.PublishProjection(t.Context(), a, connA, 1, calOne, "p-1", &batch2, time.Now(), nil))
	_, err = s.CalendarEvent(t.Context(), a, "event-2")
	wantErr(t, "dropped projection", err, calendar.ErrNotFound)
	_, err = s.CalendarEvent(t.Context(), a, "missing")
	wantErr(t, "missing event", err, calendar.ErrNotFound)
}

func testIndexPendingAndUnsyncable(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	connected(t, s, a, connA, "email", calOne, calTwo)
	v := invitation("m-1", true)
	synced(t, s, a, connA, calOne, "c-1", res(a, connA, calOne, resource1, "etag-1", eventICS))
	// calendar-2 has never synchronized: whether the UID exists is not known yet.
	_, err := s.ResolveInvitation(t.Context(), a, connA, v)
	wantErr(t, "pending index", err, calendar.ErrIndexPending)
	conns, _ := s.Connections(t.Context(), a)
	must(t, "mark", s.MarkCollectionUnsyncable(t.Context(), conns[0], calTwo, "caldav_http_403"))
	match, err := s.ResolveInvitation(t.Context(), a, connA, v)
	must(t, "resolve after mark", err)
	if match.Calendar != calOne || match.ProviderID != resource1 {
		t.Fatalf("match = %+v", match)
	}
	// A complete synchronization clears the mark; it is then indexed.
	synced(t, s, a, connA, calTwo, "c-2")
	if _, err := s.ResolveInvitation(t.Context(), a, connA, v); err != nil {
		t.Fatalf("resolve after sync: %v", err)
	}
	wantErr(t, "bad mark", s.MarkCollectionUnsyncable(t.Context(), conns[0], calTwo, ""), calendar.ErrInvalid)
}
