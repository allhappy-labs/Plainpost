package calendarical

import (
	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"reflect"
	"strings"
	"testing"
)

func TestOccurrenceEditPreservesIdentityAndSeries(t *testing.T) {
	raw := resource(vevent("UID:u\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nRRULE:FREQ=WEEKLY;COUNT=4\r\nSEQUENCE:7\r\nX-KEEP:yes\r\n"))
	doc, _ := Decode([]byte(raw))
	edit := calendar.Edit{Title: "Moved", Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-09-15T11:00:00", Timezone: "UTC"}, End: calendar.CalendarTime{Kind: "date_time", Value: "2026-09-15T12:00:00", Timezone: "UTC"}}
	out, err := ApplyEdit(doc, "20260921T090000Z", "occurrence", edit)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := Decode(out)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(Values(updated, "RECURRENCE-ID"), []string{"20260921T090000Z"}) || len(updated.Calendar.Events()) != 2 || len(Values(updated, "RRULE")) != 1 {
		t.Fatal(string(out))
	}
	series, err := ApplyEdit(updated, "", "series", calendar.Edit{Title: "Series"})
	if err != nil && err.Error() != "unsupported_scope" {
		t.Fatal(err)
	}
	if err == nil && !strings.Contains(string(series), "RECURRENCE-ID:20260921T090000Z") {
		t.Fatal("lost exception")
	}
	if _, err := ApplyEdit(doc, "", "this_and_future", edit); err == nil {
		t.Fatal("accepted bad scope")
	}
}
func TestOccurrenceTitleOnlyUsesOriginalSlot(t *testing.T) {
	doc, _ := Decode([]byte(strings.Replace(literal, "SUMMARY:Old", "SUMMARY:Old\r\nRRULE:FREQ=WEEKLY;COUNT=4", 1)))
	out, err := ApplyEdit(doc, "20260921T090000Z", "occurrence", calendar.Edit{Title: "Next week"})
	if err != nil {
		t.Fatal(err)
	}
	events := project(t, string(out), "2026-09-21T00:00:00Z", "2026-09-22T00:00:00Z", "UTC")
	if len(events) != 1 || events[0].Start.Value != "2026-09-21T09:00:00Z" || events[0].End.Value != "2026-09-21T10:00:00Z" {
		t.Fatal(events)
	}
}

func TestSeriesTimingEditWithExceptionFailsAndOccurrenceUpdatesInPlace(t *testing.T) {
	doc, _ := Decode([]byte(resource(vevent("UID:u\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nRRULE:FREQ=WEEKLY;COUNT=4\r\n") + vevent("UID:u\r\nRECURRENCE-ID:20260921T090000Z\r\nDTSTART:20260922T090000Z\r\nDTEND:20260922T100000Z\r\nX-EXCEPTION:keep\r\n"))))
	_, err := ApplyEdit(doc, "", "series", calendar.Edit{Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-09-15T09:00:00", Timezone: "UTC"}, End: calendar.CalendarTime{Kind: "date_time", Value: "2026-09-15T10:00:00", Timezone: "UTC"}})
	if err == nil || err.Error() != "unsupported_scope" {
		t.Fatal(err)
	}
	out, err := ApplyEdit(doc, "20260921T090000Z", "occurrence", calendar.Edit{Title: "Updated exception"})
	if err != nil {
		t.Fatal(err)
	}
	updated, _ := Decode(out)
	if len(updated.Calendar.Events()) != 2 || !reflect.DeepEqual(Values(updated, "X-EXCEPTION"), []string{"keep"}) {
		t.Fatal(string(out))
	}
}

func TestOccurrenceEditPreservesRDatePeriodDuration(t *testing.T) {
	doc, _ := Decode([]byte(resource(vevent("UID:period\r\nDTSTART:20260914T090000Z\r\nDURATION:PT1H\r\nRDATE;VALUE=PERIOD:20260915T090000Z/PT3H\r\n"))))
	out, err := ApplyEdit(doc, "20260915T090000Z", "occurrence", calendar.Edit{Title: "Period"})
	if err != nil {
		t.Fatal(err)
	}
	events := project(t, string(out), "2026-09-15T00:00:00Z", "2026-09-16T00:00:00Z", "UTC")
	if len(events) != 1 || events[0].End.Value != "2026-09-15T12:00:00Z" {
		t.Fatal(events)
	}
}

func TestMixedTimezoneRDATEEditRoundTrip(t *testing.T) {
	for _, rdate := range []string{"RDATE:20260915T070000Z", "RDATE;TZID=America/New_York:20260915T030000"} {
		t.Run(rdate, func(t *testing.T) {
			raw := mixedTimezoneRDATEFixture(rdate)
			doc, err := Decode([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			events := project(t, raw, "2026-09-15T00:00:00Z", "2026-09-16T00:00:00Z", "UTC")
			if len(events) != 1 {
				t.Fatal(events)
			}
			event := events[0]
			if event.Key.RecurrenceID != "20260915T090000" {
				t.Errorf("identity=%q, want original slot in master timezone", event.Key.RecurrenceID)
			}
			edited, err := ApplyEdit(doc, event.Key.RecurrenceID, "occurrence", calendar.Edit{Title: "Edited RDATE"})
			if err != nil {
				t.Fatal(err)
			}
			result := project(t, string(edited), "2026-09-15T00:00:00Z", "2026-09-16T00:00:00Z", "UTC")
			if len(result) != 1 || result[0].Key.RecurrenceID != "20260915T090000" || result[0].Title != "Edited RDATE" || result[0].Start.Value != "2026-09-15T09:00:00+02:00" || result[0].Start.Timezone != "Europe/Zurich" {
				t.Fatal(result)
			}
		})
	}
}

func TestEditOffsetAndLegacyTimesRoundTrip(t *testing.T) {
	for _, start := range []string{"2026-09-15T11:00:00+02:00", "2026-09-15T11:00:00"} {
		doc, _ := Decode([]byte(literal))
		out, err := ApplyEdit(doc, "", "occurrence", calendar.Edit{Title: "Changed", Start: calendar.CalendarTime{Kind: "date_time", Value: start, Timezone: "Europe/Zurich"}, End: calendar.CalendarTime{Kind: "date_time", Value: "2026-09-15T12:00:00+02:00", Timezone: "Europe/Zurich"}})
		if err != nil {
			t.Fatal(err)
		}
		events := project(t, string(out), "2026-09-15T00:00:00Z", "2026-09-16T00:00:00Z", "UTC")
		if len(events) != 1 || events[0].Start.Value != "2026-09-15T11:00:00+02:00" || events[0].Start.Timezone != "Europe/Zurich" {
			t.Fatal(events)
		}
	}
}
func TestEditCurrentCalDAVOrganizerPermission(t *testing.T) {
	for _, attendee := range []string{"me@example.test", "other@example.test"} {
		doc, _ := Decode([]byte(resource(vevent("UID:u\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nORGANIZER:mailto:me@example.test\r\nATTENDEE:mailto:other@example.test\r\n"))))
		e, count, err := InspectEdit(doc, attendee, "", "occurrence")
		if err != nil || count != 1 || calendar.CanEdit(e, "occurrence") != (attendee == "me@example.test") {
			t.Fatal(e, count, err)
		}
	}
}
