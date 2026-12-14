package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestCalendarLiveProjectionResetAtomicity(t *testing.T) {
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	c := calendarLiveConnection(liveAccount)
	if err := s.PutConnection(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	col := calendar.Collection{ID: "cal", Connection: c.ID, ProviderID: "/cal"}
	if err := s.PutCollections(ctx, liveAccount, c.ID, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	resource := calendar.Resource{Account: liveAccount, Connection: c.ID, Calendar: col.ID, Kind: "caldav", ProviderID: "/old", Revision: "v1", Data: []byte("old")}
	event := calendar.Event{ID: "old", Key: calendar.EventKey{Account: liveAccount, Connection: c.ID, Calendar: col.ID, ProviderID: resource.ProviderID, UID: "uid", RecurrenceID: "first"}, Revision: "v1"}
	batch := calendar.Batch{Complete: true, Checkpoint: "cp1", Resources: []calendar.Resource{resource}}
	if err := s.PublishProjection(ctx, liveAccount, c.ID, 1, col.ID, "", &batch, time.Unix(12345, 0), []calendar.Event{event}); err != nil {
		t.Fatal(err)
	}
	assert := func(cp string, resources, mappings int) {
		t.Helper()
		got, err := s.Checkpoint(ctx, liveAccount, col.ID)
		if err != nil || got != cp {
			t.Fatal(got, err)
		}
		rs, err := s.Resources(ctx, liveAccount, []calendar.CalendarID{col.ID})
		if err != nil || len(rs) != resources {
			t.Fatal(rs, err)
		}
		var count int
		if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM node_calendar_events WHERE account_id=$1", liveAccount.String()).Scan(&count); err != nil || count != mappings {
			t.Fatal(count, err)
		}
	}
	assert("cp1", 1, 1)
	at, err := s.RefreshedAt(ctx, liveAccount, col.ID)
	if err != nil || !at.Equal(time.Unix(12345, 0)) {
		t.Fatal(at, err)
	}
	// Another bounded window adds coordinates, without deleting earlier mappings.
	later := event
	later.ID = "later"
	later.Key.RecurrenceID = "later"
	if err := s.PublishProjection(ctx, liveAccount, c.ID, 1, col.ID, "cp1", nil, time.Unix(12345, 0), []calendar.Event{later}); err != nil {
		t.Fatal(err)
	}
	assert("cp1", 1, 2)
	at2, _ := s.RefreshedAt(ctx, liveAccount, col.ID)
	if !at.Equal(at2) {
		t.Fatal("read advanced refresh time")
	}
	reset := calendar.Batch{Reset: true, Checkpoint: "cp2"}
	if err := s.PublishProjection(ctx, liveAccount, c.ID, 1, col.ID, "cp1", &reset, time.Unix(12345, 0), nil); !errors.Is(err, calendar.ErrIncompleteBatch) {
		t.Fatal(err)
	}
	assert("cp1", 1, 2)
	// A valid resource reset and invalid mapping must roll back together.
	reset.Complete = true
	next := resource
	next.ProviderID = "/new"
	reset.Resources = []calendar.Resource{next}
	if err := s.PublishProjection(ctx, liveAccount, c.ID, 1, col.ID, "cp1", &reset, time.Unix(12345, 0), []calendar.Event{event}); err == nil {
		t.Fatal("dangling mapping accepted")
	}
	assert("cp1", 1, 2)
	nextEvent := event
	nextEvent.ID = "new"
	nextEvent.Key.ProviderID = "/new"
	if err := s.PublishProjection(ctx, liveAccount, c.ID, 1, col.ID, "cp1", &reset, time.Unix(12345, 0), []calendar.Event{nextEvent}); err != nil {
		t.Fatal(err)
	}
	assert("cp2", 1, 1)
	// Both modes reject stale completed checkpoints.
	for _, b := range []*calendar.Batch{nil, &batch} {
		if err := s.PublishProjection(ctx, liveAccount, c.ID, 1, col.ID, "cp1", b, time.Unix(12345, 0), []calendar.Event{event}); !errors.Is(err, calendar.ErrConflict) {
			t.Fatal(err)
		}
		assert("cp2", 1, 1)
	}
	tomb := next
	tomb.Deleted = true
	delta := calendar.Batch{Complete: true, Checkpoint: "cp3", Resources: []calendar.Resource{tomb}}
	if err := s.PublishProjection(ctx, liveAccount, c.ID, 1, col.ID, "cp2", &delta, time.Unix(12345, 0), nil); err != nil {
		t.Fatal(err)
	}
	assert("cp3", 1, 0)
	rs, _ := s.Resources(ctx, liveAccount, []calendar.CalendarID{col.ID})
	if !rs[0].Deleted {
		t.Fatal("tombstone missing")
	}
	// Bare CommitBatch must honor Reset too, including all old mappings/resources.
	if err := s.CommitBatch(ctx, liveAccount, c.ID, 1, col.ID, calendar.Batch{Complete: true, Reset: true, Checkpoint: "cp4"}); err != nil {
		t.Fatal(err)
	}
	assert("cp4", 0, 0)
	foreign, _ := identity.ParseAccountID("20000000-0000-0000-0000-000000000002")
	cols, err := s.Collections(ctx, foreign, []calendar.CalendarID{col.ID})
	if err != nil || len(cols) != 0 {
		t.Fatal(cols, err)
	}
	cols, err = s.Collections(ctx, liveAccount, []calendar.CalendarID{col.ID})
	if err != nil || len(cols) != 1 || cols[0].ProviderID != "/cal" {
		t.Fatal(cols, err)
	}
	if err := s.Disconnect(ctx, liveAccount, c.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishProjection(ctx, liveAccount, c.ID, 1, col.ID, "cp4", nil, time.Unix(12345, 0), nil); !errors.Is(err, calendar.ErrStaleGeneration) {
		t.Fatal(err)
	}
}
func TestCalendarLiveProjectionConcurrentCheckpointFence(t *testing.T) {
	for _, nilBatch := range []bool{true, false} {
		t.Run(map[bool]string{true: "projection", false: "batch"}[nilBatch], func(t *testing.T) {
			r, s := calendarLiveStore(t)
			ctx := context.Background()
			c := calendarLiveConnection(liveAccount)
			if err := s.PutConnection(ctx, c, 0); err != nil {
				t.Fatal(err)
			}
			if err := s.PutCollections(ctx, liveAccount, c.ID, 1, []calendar.Collection{{ID: "cal", Connection: c.ID, ProviderID: "/cal"}}); err != nil {
				t.Fatal(err)
			}
			if err := s.CommitBatch(ctx, liveAccount, c.ID, 1, "cal", calendar.Batch{Complete: true, Checkpoint: "cp1"}); err != nil {
				t.Fatal(err)
			}
			tx, err := r.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if err := lockCalendarConnection(ctx, tx, liveAccount, c.ID, 1); err != nil {
				t.Fatal(err)
			}
			finished := make(chan error, 1)
			go func() {
				var b *calendar.Batch
				if !nilBatch {
					b = &calendar.Batch{Complete: true, Checkpoint: "late"}
				}
				finished <- s.PublishProjection(ctx, liveAccount, c.ID, 1, "cal", "cp1", b, time.Unix(12345, 0), nil)
			}()
			// Advance while owning the serialization lock; the blocked writer must read
			// the checkpoint after acquiring that lock, not before it.
			if _, err := tx.Exec(ctx, "UPDATE node_calendar_sync_generations SET checkpoint='cp2',revision=revision+1 WHERE account_id=$1", liveAccount.String()); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-finished:
				if !errors.Is(err, calendar.ErrConflict) {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("blocked publication")
			}
			cp, _ := s.Checkpoint(ctx, liveAccount, "cal")
			if cp != "cp2" {
				t.Fatal(cp)
			}
		})
	}
}

type liveCalendarProvider struct {
	calendar.Provider
	batch calendar.Batch
}

func (p *liveCalendarProvider) Fetch(context.Context, calendar.Collection, string) (calendar.Batch, error) {
	return p.batch, nil
}
func TestCalendarLiveGoogleExceptionTombstoneSurvivesReload(t *testing.T) {
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	conn := calendarLiveConnection(liveAccount)
	conn.Kind = "google"
	conn.Delivery = "google"
	if err := s.PutConnection(ctx, conn, 0); err != nil {
		t.Fatal(err)
	}
	col := calendar.Collection{ID: "cal", Connection: conn.ID, ProviderID: "provider", Timezone: "UTC"}
	if err := s.PutCollections(ctx, liveAccount, conn.ID, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	master := calendar.Resource{Account: liveAccount, Connection: conn.ID, Calendar: col.ID, Kind: "google", ProviderID: "master", Revision: "v1", Data: []byte(`{"id":"master","iCalUID":"uid","start":{"dateTime":"2026-09-14T09:00:00Z"},"end":{"dateTime":"2026-09-14T10:00:00Z"},"recurrence":["RRULE:FREQ=DAILY;COUNT=3"]}`)}
	exception := master
	exception.ProviderID = "exception"
	exception.Data = []byte(`{"id":"exception","iCalUID":"uid","recurringEventId":"master","originalStartTime":{"dateTime":"2026-09-15T09:00:00Z"},"start":{"dateTime":"2026-09-15T12:00:00Z"},"end":{"dateTime":"2026-09-15T13:00:00Z"}}`)
	p := &liveCalendarProvider{batch: calendar.Batch{Complete: true, Checkpoint: "cp1", Resources: []calendar.Resource{master, exception}}}
	client := google.NewClient(google.Credential{}, nil, nil)
	mapper := func(ctx context.Context, r calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
		return client.ProjectWindow(ctx, col, r, w)
	}
	factory := func(context.Context, calendar.Connection) (calendar.Provider, error) { return p, nil }
	c := calendar.NewCoordinator(s, factory, mapper, time.Now)
	start := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)
	w := calendar.Window{Start: start, End: start.AddDate(0, 0, 3), Timezone: "UTC"}
	got, err := c.Refresh(ctx, liveAccount, []calendar.CalendarID{col.ID}, w)
	if err != nil || len(got.Events) != 3 {
		t.Fatal(got, err)
	}
	exception.Deleted = true
	exception.Data = nil
	exception.Revision = "deleted"
	p.batch = calendar.Batch{Complete: true, Checkpoint: "cp2", Resources: []calendar.Resource{exception}}
	got, err = c.Refresh(ctx, liveAccount, []calendar.CalendarID{col.ID}, w)
	if err != nil || len(got.Events) != 2 {
		t.Fatal("tombstone suppression failed", got, err)
	}
	got, err = calendar.NewCoordinator(s, nil, mapper, time.Now).Read(ctx, liveAccount, []calendar.CalendarID{col.ID}, w)
	if err != nil || len(got.Events) != 2 {
		t.Fatal("reload resurrected exception", got, err)
	}
	resources, err := s.Resources(ctx, liveAccount, []calendar.CalendarID{col.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, resource := range resources {
		if resource.ProviderID == "exception" && (!resource.Deleted || len(resource.Data) == 0) {
			t.Fatal("tombstone identity was discarded", resource)
		}
	}
	var count int
	if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM node_calendar_events WHERE account_id=$1 AND recurrence_id='2026-09-15T09:00:00Z'", liveAccount.String()).Scan(&count); err != nil || count != 0 {
		t.Fatal("cancelled mapping survived", count, err)
	}
}
