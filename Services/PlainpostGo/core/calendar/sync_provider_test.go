package calendar_test

import (
	"context"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type projectionStore struct {
	calendar.Store
	conn      calendar.Connection
	resource  calendar.Resource
	published []calendar.Event
}

func (s *projectionStore) Connections(context.Context, identity.AccountID) ([]calendar.Connection, error) {
	return []calendar.Connection{s.conn}, nil
}
func (s *projectionStore) Collections(context.Context, identity.AccountID, []calendar.CalendarID) ([]calendar.Collection, error) {
	return []calendar.Collection{{ID: s.resource.Calendar, Connection: s.conn.ID, ProviderID: "provider"}}, nil
}
func (s *projectionStore) Checkpoint(context.Context, identity.AccountID, calendar.CalendarID) (string, error) {
	return "cp", nil
}
func (s *projectionStore) RefreshedAt(context.Context, identity.AccountID, calendar.CalendarID) (time.Time, error) {
	return time.Unix(1, 0), nil
}
func (s *projectionStore) Resources(context.Context, identity.AccountID, []calendar.CalendarID) ([]calendar.Resource, error) {
	return []calendar.Resource{s.resource}, nil
}
func (s *projectionStore) PublishProjection(_ context.Context, _ identity.AccountID, _ calendar.ConnectionID, _ uint64, _ calendar.CalendarID, _ string, _ *calendar.Batch, _ time.Time, events []calendar.Event) error {
	s.published = events
	return nil
}
func TestSyncRealProviderResourcesPreserveFoldAndLocalDay(t *testing.T) {
	a, _ := identity.ParseAccountID("10000000-0000-0000-0000-000000000001")
	loc, _ := time.LoadLocation("Europe/Zurich")
	for _, kind := range []calendar.ProviderKind{"google", "caldav"} {
		t.Run(string(kind), func(t *testing.T) {
			s := &projectionStore{conn: calendar.Connection{ID: "conn", Account: a, Generation: 1, Kind: kind, Enabled: true}, resource: calendar.Resource{Account: a, Connection: "conn", Calendar: "cal", Kind: kind, ProviderID: "event", Revision: "v1"}}
			var mapper calendar.ProjectResource
			if kind == "google" {
				s.resource.Data = []byte(`{"id":"event","iCalUID":"uid","start":{"dateTime":"2026-10-25T02:30:00+02:00"},"end":{"dateTime":"2026-10-25T02:30:00+01:00"}}`)
				client := google.NewClient(google.Credential{}, nil, nil)
				mapper = func(_ context.Context, r calendar.Resource, _ calendar.Window) ([]calendar.Event, error) {
					e, err := client.Project(calendar.Collection{}, r)
					return []calendar.Event{e}, err
				}
			} else {
				s.resource.Data = []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:uid\r\nDTSTAMP:20260913T000000Z\r\nDTSTART:20261025T003000Z\r\nDTEND:20261025T013000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
				mapper = func(ctx context.Context, r calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
					doc, err := ical.Decode(r.Data)
					if err != nil {
						return nil, err
					}
					events, err := ical.Project(ctx, doc, calendar.EventKey{Account: a, Connection: r.Connection, Calendar: r.Calendar, ProviderID: r.ProviderID}, w)
					for i := range events {
						events[i].Revision = r.Revision
					}
					return events, err
				}
			}
			c := calendar.NewCoordinator(s, nil, mapper, time.Now)
			start := time.Date(2026, 10, 25, 0, 0, 0, 0, loc)
			w := calendar.Window{Start: start, End: start.AddDate(0, 0, 1), Timezone: loc.String()}
			got, err := c.Read(context.Background(), a, []calendar.CalendarID{"cal"}, w)
			if err != nil || len(got.Events) != 1 {
				t.Fatal(got, err)
			}
			e := got.Events[0]
			// Both providers keep the source zone (UTC); the fold instants stay distinct.
			if e.Start.Value != "2026-10-25T00:30:00Z" || e.End.Value != "2026-10-25T01:30:00Z" || e.Start.Timezone != "UTC" {
				t.Fatal("fold lost", e)
			}
			if err := calendar.ValidateEvent(e, a); err != nil {
				t.Fatal(err)
			}
			w.Start = w.End
			w.End = w.Start.AddDate(0, 0, 1)
			got, err = c.Read(context.Background(), a, []calendar.CalendarID{"cal"}, w)
			if err != nil || len(got.Events) != 0 {
				t.Fatal(got, err)
			}
		})
	}
}

type multiProjectionStore struct {
	*projectionStore
	rows []calendar.Resource
}

func (s *multiProjectionStore) Resources(context.Context, identity.AccountID, []calendar.CalendarID) ([]calendar.Resource, error) {
	return s.rows, nil
}
func TestSyncGoogleMasterExceptionsAndMovedWindows(t *testing.T) {
	a, _ := identity.ParseAccountID("10000000-0000-0000-0000-000000000001")
	base := &projectionStore{conn: calendar.Connection{ID: "conn", Account: a, Generation: 1, Enabled: true, Kind: "google"}, resource: calendar.Resource{Account: a, Connection: "conn", Calendar: "cal", Kind: "google"}}
	raws := []string{
		`{"id":"master","iCalUID":"uid","start":{"dateTime":"2026-09-01T09:00:00Z"},"end":{"dateTime":"2026-09-01T10:00:00Z"},"recurrence":["RRULE:FREQ=DAILY;COUNT=30"]}`,
		`{"id":"moved","iCalUID":"uid","recurringEventId":"master","originalStartTime":{"dateTime":"2026-09-14T09:00:00Z"},"start":{"dateTime":"2026-09-14T12:00:00Z"},"end":{"dateTime":"2026-09-14T13:00:00Z"}}`,
		`{"id":"cancelled","status":"cancelled","recurringEventId":"master","originalStartTime":{"dateTime":"2026-09-15T09:00:00Z"}}`,
		`{"id":"moved-in","iCalUID":"uid","recurringEventId":"master","originalStartTime":{"dateTime":"2026-09-01T09:00:00Z"},"start":{"dateTime":"2026-09-16T12:00:00Z"},"end":{"dateTime":"2026-09-16T13:00:00Z"}}`,
		`{"id":"moved-out","iCalUID":"uid","recurringEventId":"master","originalStartTime":{"dateTime":"2026-09-17T09:00:00Z"},"start":{"dateTime":"2026-10-01T12:00:00Z"},"end":{"dateTime":"2026-10-01T13:00:00Z"}}`,
	}
	s := &multiProjectionStore{projectionStore: base}
	for i, raw := range raws {
		r := base.resource
		r.ProviderID = []string{"master", "moved", "cancelled", "moved-in", "moved-out"}[i]
		r.Revision = "v1"
		r.Data = []byte(raw)
		r.Deleted = i == 2
		s.rows = append(s.rows, r)
	}
	client := google.NewClient(google.Credential{}, nil, nil)
	mapper := func(ctx context.Context, r calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
		return client.ProjectWindow(ctx, calendar.Collection{}, r, w)
	}
	c := calendar.NewCoordinator(s, nil, mapper, time.Now)
	start := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)
	w := calendar.Window{Start: start, End: start.AddDate(0, 0, 7), Timezone: "UTC"}
	got, err := c.Read(context.Background(), a, []calendar.CalendarID{"cal"}, w)
	if err != nil || len(got.Events) != 6 {
		t.Fatal("exceptions not consolidated", len(got.Events), got, err)
	}
	counts := map[string]int{}
	for _, e := range got.Events {
		counts[e.Key.RecurrenceID]++
		if e.Key.RecurrenceID == "2026-09-15T09:00:00Z" || e.Key.RecurrenceID == "2026-09-17T09:00:00Z" {
			t.Fatal("cancelled/moved-out slot resurrected", e)
		}
	}
	if counts["2026-09-14T09:00:00Z"] != 1 || counts["2026-09-01T09:00:00Z"] != 1 {
		t.Fatal(counts)
	}
	var originalID calendar.EventID
	for _, e := range got.Events {
		if e.Key.RecurrenceID == "2026-09-14T09:00:00Z" {
			originalID = e.ID
			if e.Key.ProviderID != "moved" {
				t.Fatal(e)
			}
		}
	}
	s.rows = s.rows[:1]
	got, err = c.Read(context.Background(), a, []calendar.CalendarID{"cal"}, w)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range got.Events {
		if e.Key.RecurrenceID == "2026-09-14T09:00:00Z" && e.ID != originalID {
			t.Fatal("exception changed stable occurrence ID")
		}
	}
}
