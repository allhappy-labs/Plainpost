package calendarical

import (
	"strings"
	"testing"
)

const identitySeries = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VTIMEZONE\r\nTZID:Custom/Office\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0300\r\nTZOFFSETTO:+0300\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\nBEGIN:VEVENT\r\nUID:series\r\nDTSTAMP:20260913T080000Z\r\nDTSTART;TZID=Custom/Office:20260914T090000\r\nDTEND;TZID=Custom/Office:20260914T100000\r\nRRULE:FREQ=DAILY;COUNT=5\r\nORGANIZER:mailto:Host@Example.test\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:series\r\nDTSTAMP:20260913T080000Z\r\nRECURRENCE-ID;TZID=Custom/Office:20260915T090000\r\nDTSTART;TZID=Custom/Office:20260915T110000\r\nDTEND;TZID=Custom/Office:20260915T120000\r\nORGANIZER:mailto:Host@Example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// Recurrence identities are indexed as instants using the resource's own
// TZID or VTIMEZONE, so an organizer in another zone still matches.
func TestResourceIdentitiesUseSourceZoneInstants(t *testing.T) {
	rows, err := ResourceIdentities([]byte(identitySeries))
	if err != nil || len(rows) != 2 {
		t.Fatalf("identities = %+v, %v", rows, err)
	}
	if rows[0].RecurrenceKey != "" || !rows[0].Recurring || rows[0].Organizer != "host@example.test" {
		t.Fatalf("master identity = %+v", rows[0])
	}
	if rows[1].RecurrenceKey != "T:2026-09-15T06:00:00Z" || rows[1].NativeRecurrenceID != "20260915T090000" {
		t.Fatalf("exception identity = %+v", rows[1])
	}
	native, err := OccurrenceRecurrenceID([]byte(identitySeries), "series", "T:2026-09-16T06:00:00Z")
	if err != nil || native != "20260916T090000" {
		t.Fatalf("generated occurrence native identity = %q, %v", native, err)
	}
	if _, err := OccurrenceRecurrenceID([]byte(identitySeries), "series", "D:20260916"); err == nil {
		t.Fatal("a date identity matched a timed series")
	}
	if _, err := ResourceIdentities([]byte(strings.Replace(identitySeries, "TZID=Custom/Office:20260915T090000", "TZID=Mars/Olympus:20260915T090000", 1))); err == nil {
		t.Fatal("an unresolvable recurrence identity was indexed")
	}
}
