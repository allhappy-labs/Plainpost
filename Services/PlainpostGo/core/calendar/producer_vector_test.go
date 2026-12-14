package calendar_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	calendarical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorCalendarTimeProducer reads calendar-time-v1's producer-v1.json: the zone each Node calendar producer
// labels an event time with is canonical (the first canonical candidate, else UTC), so the strict reader never
// refuses a synced event's time.
func TestVectorCalendarTimeProducer(t *testing.T) {
	result := contracttest.Run(t, "calendar-time-v1", "producer-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Producer         string `json:"producer"`
			Timezone         string `json:"timezone"`
			FallbackTimeZone string `json:"fallbackTimeZone"`
		}
		c.DecodeInput(t, &in)
		var want struct {
			Timezone string `json:"timezone"`
		}
		c.DecodeExpect(t, &want)
		var events []calendar.Event
		switch in.Producer {
		case "icalendar":
			events = projectICalendar(t, in.Timezone, in.FallbackTimeZone)
		case "google":
			events = projectGoogle(t, in.Timezone, in.FallbackTimeZone)
		default:
			t.Fatalf("[%s] unknown producer %q", c.ID, in.Producer)
		}
		if len(events) != 1 {
			t.Fatalf("[%s] projected %d events, want 1", c.ID, len(events))
		}
		for _, value := range []calendar.CalendarTime{events[0].Start, events[0].End} {
			if value.Timezone != want.Timezone {
				t.Errorf("[%s] emitted %+v, want zone %s", c.ID, value, want.Timezone)
			}
			if !calendar.CanonicalTimeZone(value.Timezone) {
				t.Errorf("[%s] emitted a zone the strict reader refuses: %q", c.ID, value.Timezone)
			}
		}
	})
	if result.Ran == 0 {
		t.Fatal("no producer-v1 case ran")
	}
}

var producerDay = time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)

func projectICalendar(t *testing.T, tzid, view string) []calendar.Event {
	t.Helper()
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\nBEGIN:VEVENT\r\nUID:producer\r\nDTSTAMP:20260301T080000Z\r\n" +
		"DTSTART;TZID=" + tzid + ":20260310T090000\r\nDTEND;TZID=" + tzid + ":20260310T100000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	doc, err := calendarical.Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	events, err := calendarical.Project(context.Background(), doc, calendar.EventKey{ProviderID: "resource"},
		calendar.Window{Start: producerDay.AddDate(0, 0, -1), End: producerDay.AddDate(0, 0, 2), Timezone: view})
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func projectGoogle(t *testing.T, zone, calendarZone string) []calendar.Event {
	t.Helper()
	encode := func(v any) string {
		out, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	raw := `{"id":"master","iCalUID":"uid","start":{"dateTime":"2026-03-10T08:00:00Z","timeZone":` + encode(zone) +
		`},"end":{"dateTime":"2026-03-10T09:00:00Z","timeZone":` + encode(zone) + `},"recurrence":["RRULE:FREQ=DAILY;COUNT=1"]}`
	events, err := google.NewClient(google.Credential{}, nil, nil).ProjectWindow(context.Background(),
		calendar.Collection{Timezone: calendarZone}, calendar.Resource{ProviderID: "master", Data: []byte(raw)},
		calendar.Window{Start: producerDay.AddDate(0, 0, -1), End: producerDay.AddDate(0, 0, 2), Timezone: "UTC"})
	if err != nil {
		t.Fatal(err)
	}
	return events
}
