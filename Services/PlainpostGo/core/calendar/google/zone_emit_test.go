package google

import (
	"context"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

// Google's producers emit only canonical zones (calendar.CanonicalTimeZone): an event zone time.LoadLocation
// resolves but isn't canonical (Local, or a miscased name on a case-insensitive filesystem) falls back to the
// calendar's zone, then UTC, at the same instant.
func TestGoogleTimesEmitOnlyCanonicalZones(t *testing.T) {
	for _, tc := range []struct{ event, calendar, want string }{
		{"Local", "Europe/Zurich", "Europe/Zurich"},
		{"europe/berlin", "Europe/Zurich", "Europe/Zurich"},
		{"Local", "Local", "UTC"},
		{"", "europe/zurich", "UTC"},
		{"America/New_York", "Europe/Zurich", "America/New_York"},
	} {
		got := eventTime{DateTime: "2026-09-15T13:00:00Z", TimeZone: tc.event}.calendarTime(tc.calendar)
		if got.Timezone != tc.want || !calendar.CanonicalTimeZone(got.Timezone) {
			t.Fatalf("event %q calendar %q: %+v, want %s", tc.event, tc.calendar, got, tc.want)
		}
		if at, err := time.Parse(time.RFC3339, got.Value); err != nil || !at.Equal(time.Date(2026, 9, 15, 13, 0, 0, 0, time.UTC)) {
			t.Fatalf("event %q: instant moved: %+v", tc.event, got)
		}
		day := eventTime{Date: "2026-09-15", TimeZone: tc.event}.calendarTime(tc.calendar)
		if day.Timezone != tc.want {
			t.Fatalf("all-day event %q calendar %q: %+v, want %s", tc.event, tc.calendar, day, tc.want)
		}
	}
}

func TestGoogleRecurrenceEmitsOnlyCanonicalZones(t *testing.T) {
	client := NewClient(Credential{}, nil, nil)
	start := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ event, collection, view, kind, want string }{
		{"Local", "Europe/Zurich", "UTC", "dateTime", "Europe/Zurich"},
		{"Local", "", "UTC", "dateTime", "UTC"},
		{"europe/berlin", "", "UTC", "dateTime", "UTC"},
		{"Europe/Berlin", "", "UTC", "dateTime", "Europe/Berlin"},
		{"Europe/Berlin", "", "America/New_York", "date", "America/New_York"},
	} {
		value := `"2026-09-14T09:00:00Z"`
		end := `"2026-09-14T10:00:00Z"`
		if tc.kind == "date" {
			value, end = `"2026-09-14"`, `"2026-09-15"`
		}
		raw := `{"id":"master","iCalUID":"uid","start":{"` + tc.kind + `":` + value + `,"timeZone":"` + tc.event + `"},"end":{"` + tc.kind + `":` + end + `,"timeZone":"` + tc.event + `"},"recurrence":["RRULE:FREQ=DAILY;COUNT=2"]}`
		got, err := client.ProjectWindow(context.Background(), calendar.Collection{Timezone: tc.collection},
			calendar.Resource{ProviderID: "master", Data: []byte(raw)}, calendar.Window{Start: start, End: start.AddDate(0, 0, 3), Timezone: tc.view})
		if err != nil || len(got) != 2 {
			t.Fatalf("%+v: %+v %v", tc, got, err)
		}
		for _, event := range got {
			if event.Start.Timezone != tc.want || event.End.Timezone != tc.want {
				t.Fatalf("%+v: emitted %+v / %+v, want %s", tc, event.Start, event.End, tc.want)
			}
		}
		if tc.kind == "dateTime" {
			if at, _ := time.Parse(time.RFC3339, got[0].Start.Value); !at.Equal(time.Date(2026, 9, 14, 9, 0, 0, 0, time.UTC)) {
				t.Fatalf("%+v: instant moved: %+v", tc, got[0].Start)
			}
		}
	}
}
