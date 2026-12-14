package google

import (
	"context"
	"strings"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

func TestProjectWindowRecurrenceBoundsLimitsCancellationAndFold(t *testing.T) {
	client := NewClient(Credential{}, nil, nil)
	loc, _ := time.LoadLocation("Europe/Zurich")
	start := time.Date(2026, 10, 25, 0, 0, 0, 0, loc)
	w := calendar.Window{Start: start, End: start.AddDate(0, 0, 3), Timezone: loc.String()}
	raw := `{"id":"master","iCalUID":"uid","start":{"dateTime":"2026-10-25T02:30:00+02:00","timeZone":"Europe/Zurich"},"end":{"dateTime":"2026-10-25T02:30:00+01:00","timeZone":"Europe/Zurich"},"recurrence":["RRULE:FREQ=DAILY;COUNT=3"]}`
	r := calendar.Resource{ProviderID: "master", Data: []byte(raw)}
	got, err := client.ProjectWindow(context.Background(), calendar.Collection{}, r, w)
	if err != nil || len(got) != 3 {
		t.Fatal(got, err)
	}
	if got[0].Start.Value != "2026-10-25T02:30:00+02:00" || got[0].End.Value != "2026-10-25T02:30:00+01:00" || got[1].Start.Value != "2026-10-26T02:30:00+01:00" {
		t.Fatal("fold or recurrence zone lost", got)
	}
	r.Data = []byte(strings.ReplaceAll(raw, "FREQ=DAILY;COUNT=3", "FREQ=SECONDLY"))
	if got, err := client.ProjectWindow(context.Background(), calendar.Collection{}, r, w); err == nil || len(got) != 0 {
		t.Fatal("unbounded recurrence accepted", len(got), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := client.ProjectWindow(ctx, calendar.Collection{}, r, w); err == nil || len(got) != 0 {
		t.Fatal("cancelled expansion returned data")
	}
}

func TestProjectWindowRecurringAllDayUsesRequestedDate(t *testing.T) {
	client := NewClient(Credential{}, nil, nil)
	loc, _ := time.LoadLocation("Pacific/Pago_Pago")
	start := time.Date(2026, 9, 14, 0, 0, 0, 0, loc)
	w := calendar.Window{Start: start, End: start.AddDate(0, 0, 1), Timezone: loc.String()}
	r := calendar.Resource{ProviderID: "master", Data: []byte(`{"id":"master","iCalUID":"uid","start":{"date":"2026-09-14","timeZone":"Pacific/Kiritimati"},"end":{"date":"2026-09-15","timeZone":"Pacific/Kiritimati"},"recurrence":["RRULE:FREQ=DAILY;COUNT=1"]}`)}
	got, err := client.ProjectWindow(context.Background(), calendar.Collection{}, r, w)
	if err != nil || len(got) != 1 || got[0].Start.Value != "2026-09-14" || got[0].Start.Kind != "date" {
		t.Fatal("all-day recurrence shifted across date line", got, err)
	}
}

func TestProjectWindowRejectsInvalidExceptionIdentity(t *testing.T) {
	client := NewClient(Credential{}, nil, nil)
	start := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)
	w := calendar.Window{Start: start, End: start.AddDate(0, 0, 7), Timezone: "UTC"}
	r := calendar.Resource{ProviderID: "cancel", Deleted: true, Data: []byte(`{"id":"cancel","status":"cancelled","recurringEventId":"master","originalStartTime":{"dateTime":"not-an-instant"}}`)}
	if got, err := client.ProjectWindow(context.Background(), calendar.Collection{}, r, w); err == nil || len(got) != 0 {
		t.Fatal("invalid cancellation identity accepted", got, err)
	}
}

func TestCalendarStoredProjectionUsesPersistedPermissionsWithoutNetwork(t *testing.T) {
	ctx := context.Background()
	col := calendar.Collection{ID: "opaque", ProviderID: "provider", Timezone: "UTC", Writable: true}
	r := calendar.Resource{Calendar: col.ID, ProviderID: "event", Revision: "r", Data: []byte(`{"id":"event","iCalUID":"uid","organizer":{"email":"owner@example.test","self":true},"start":{"dateTime":"2026-09-14T09:00:00Z"},"end":{"dateTime":"2026-09-14T10:00:00Z"}}`)}
	w := calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	events, err := ProjectStoredWindow(ctx, "owner@example.test", col, r, w)
	if err != nil || len(events) != 1 || !events[0].CanEditOccurrence {
		t.Fatal("persisted capability projection", events, err)
	}
}
