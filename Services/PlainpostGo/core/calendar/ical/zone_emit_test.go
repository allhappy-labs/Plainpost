package calendarical

import (
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

// The projection emits only canonical zones (calendar.CanonicalTimeZone), which calendar-time-v1's strict reader
// takes (zone-local, zone-lowercase): a TZID time.LoadLocation resolves but isn't canonical (Local, or a miscased
// name on a case-insensitive filesystem) is shown in the view zone at the same instant (a window's view zone is canonical: a
// non-canonical one is refused before projection).
func TestProjectionEmitsOnlyCanonicalZones(t *testing.T) {
	for _, tc := range []struct{ tzid, view, want string }{
		{"Local", "America/New_York", "America/New_York"},
		{"europe/berlin", "America/New_York", "America/New_York"},
		{"Europe/Berlin", "America/New_York", "Europe/Berlin"},
	} {
		if _, err := time.LoadLocation(tc.tzid); err != nil {
			// A case-sensitive filesystem: the TZID doesn't resolve at all (unresolved_timezone, not emitted).
			continue
		}
		events := project(t, resource(vevent("UID:z\r\nDTSTART;TZID="+tc.tzid+":20260914T090000\r\nDTEND;TZID="+tc.tzid+":20260914T100000\r\n")),
			"2026-09-13T00:00:00Z", "2026-09-16T00:00:00Z", tc.view)
		if len(events) != 1 {
			t.Fatalf("%s in %s: %+v", tc.tzid, tc.view, events)
		}
		for _, time := range []calendar.CalendarTime{events[0].Start, events[0].End} {
			if time.Timezone != tc.want || !calendar.CanonicalTimeZone(time.Timezone) {
				t.Fatalf("%s in %s: emitted %+v, want zone %s", tc.tzid, tc.view, time, tc.want)
			}
		}
		if location, err := time.LoadLocation(tc.want); err == nil {
			start, err := time.Parse(time.RFC3339, events[0].Start.Value)
			if err != nil {
				t.Fatal(err)
			}
			_, offset := start.Zone()
			if _, want := start.In(location).Zone(); offset != want {
				t.Fatalf("%s: %s isn't at %s's offset", tc.tzid, events[0].Start.Value, tc.want)
			}
		}
	}
}
