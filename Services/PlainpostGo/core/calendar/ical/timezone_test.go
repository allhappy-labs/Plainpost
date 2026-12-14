package calendarical

import (
	"context"
	"strings"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/emersion/go-ical"
)

const zurichVTimezone = "BEGIN:VTIMEZONE\r\nTZID:Europe/Zurich\r\nBEGIN:DAYLIGHT\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0200\r\nTZNAME:CEST\r\nDTSTART:19700329T020000\r\nRRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU\r\nEND:DAYLIGHT\r\nBEGIN:STANDARD\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\nTZNAME:CET\r\nDTSTART:19701025T030000\r\nRRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n"

// A projected floating time stays floating: an offset-free wall value with no
// zone, never labelled with the view zone or UTC.
func TestProjectionAndInvitationKeepFloatingTimesFloating(t *testing.T) {
	raw := resource(vevent("UID:floating\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE:mailto:me@example.test\r\nDTSTART:20260915T140000\r\nDTEND:20260915T150000\r\nSUMMARY:Floating\r\n"))
	events := project(t, raw, "2026-09-14T00:00:00Z", "2026-09-21T00:00:00Z", "Europe/Zurich")
	if len(events) != 1 || events[0].Start != (calendar.CalendarTime{Kind: "date_time", Value: "2026-09-15T14:00:00"}) || events[0].End.Value != "2026-09-15T15:00:00" || events[0].End.Timezone != "" {
		t.Fatalf("floating projection = %+v", events)
	}
	payload := strings.Replace(raw, "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:REQUEST\r\n", 1)
	rows, err := ParseInvitations([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	details, err := InvitationDetails(rows[0])
	if err != nil || details.Start == nil || *details.Start != (calendar.CalendarTime{Kind: "date_time", Value: "2026-09-15T14:00:00"}) {
		t.Fatalf("floating invitation labelled with a zone: %+v %v", details.Start, err)
	}
}

func editTimed(t *testing.T, raw string, start, end calendar.CalendarTime) Document {
	t.Helper()
	doc, err := Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	out, err := ApplyEdit(doc, "", "series", calendar.Edit{Title: "Planning", Start: start, End: end})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := Decode(out)
	if err != nil {
		t.Fatal(err)
	}
	return updated
}

// A time edit in the event's own zone rewrites only the wall value: the
// original TZID parameter set and the resource's VTIMEZONE stay intact.
func TestTimeEditInUnchangedZonePreservesTZIDAndVTimezone(t *testing.T) {
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\n" + zurichVTimezone + vevent("UID:zoned\r\nDTSTART;TZID=Europe/Zurich;X-KEEP=1:20260915T090000\r\nDTEND;TZID=Europe/Zurich:20260915T100000\r\nSUMMARY:Planning\r\n") + "END:VCALENDAR\r\n"
	updated := editTimed(t, raw,
		calendar.CalendarTime{Kind: "date_time", Value: "2026-09-16T11:00:00+02:00", Timezone: "Europe/Zurich"},
		calendar.CalendarTime{Kind: "date_time", Value: "2026-09-16T12:00:00+02:00", Timezone: "Europe/Zurich"})
	event := updated.Calendar.Events()[0].Component
	start := event.Props.Get("DTSTART")
	if start.Value != "20260916T110000" || start.Params.Get("TZID") != "Europe/Zurich" || start.Params.Get("X-KEEP") != "1" {
		t.Fatalf("DTSTART = %+v", start)
	}
	zones := 0
	for _, c := range updated.Calendar.Children {
		if c.Name == "VTIMEZONE" {
			zones++
			if rawProp(c, "TZID") != "Europe/Zurich" || len(c.Children) != 2 {
				t.Fatalf("original VTIMEZONE changed: %+v", c)
			}
		}
	}
	if zones != 1 {
		t.Fatalf("VTIMEZONE count = %d", zones)
	}
}

// A time edit into another zone writes that TZID with a matching IANA-derived
// VTIMEZONE, so recipients without the zone database resolve the same instants.
func TestTimeEditChangingZoneEmitsMatchingVTimezone(t *testing.T) {
	raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\n" + zurichVTimezone + vevent("UID:zoned\r\nDTSTART;TZID=Europe/Zurich:20260915T090000\r\nDTEND;TZID=Europe/Zurich:20260915T100000\r\nRRULE:FREQ=WEEKLY;COUNT=30\r\nSUMMARY:Planning\r\n") + "END:VCALENDAR\r\n"
	updated := editTimed(t, raw,
		calendar.CalendarTime{Kind: "date_time", Value: "2026-09-15T09:00:00-04:00", Timezone: "America/New_York"},
		calendar.CalendarTime{Kind: "date_time", Value: "2026-09-15T10:00:00-04:00", Timezone: "America/New_York"})
	event := updated.Calendar.Events()[0].Component
	for _, name := range []string{"DTSTART", "DTEND"} {
		if p := event.Props.Get(name); p.Params.Get("TZID") != "America/New_York" {
			t.Fatalf("%s = %+v", name, p)
		}
	}
	found := false
	for _, c := range updated.Calendar.Children {
		if c.Name == "VTIMEZONE" && rawProp(c, "TZID") == "America/New_York" {
			found = true
		}
	}
	if !found {
		t.Fatal("zone change did not add a VTIMEZONE for America/New_York")
	}
	// Strict servers reject non-default value types on observance properties.
	for _, c := range updated.Calendar.Children {
		if c.Name != "VTIMEZONE" {
			continue
		}
		for _, o := range append([]*ical.Component{c}, c.Children...) {
			for name, props := range o.Props {
				for _, p := range props {
					if len(p.Params) != 0 {
						t.Fatalf("%s %s carries parameters %v", o.Name, name, p.Params)
					}
				}
			}
		}
	}
	// The embedded definition alone reproduces the IANA offsets, including
	// both DST transitions crossed by the series.
	resolver := newResolver(updated, "UTC", 2030, &expansion{ctx: context.Background()})
	embedded, err := resolver.embedded("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	iana, _ := time.LoadLocation("America/New_York")
	for _, instant := range []time.Time{time.Date(2026, 9, 15, 13, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 5, 59, 0, 0, time.UTC), time.Date(2026, 11, 1, 6, 1, 0, 0, time.UTC), time.Date(2027, 3, 14, 6, 59, 0, 0, time.UTC), time.Date(2027, 3, 14, 7, 1, 0, 0, time.UTC), time.Date(2030, 7, 1, 0, 0, 0, 0, time.UTC)} {
		_, want := instant.In(iana).Zone()
		_, got := instant.In(embedded).Zone()
		if want != got {
			t.Fatalf("offset at %s = %d, want %d", instant, got, want)
		}
	}
	events := project(t, string(encodeDoc(t, updated)), "2026-12-01T00:00:00Z", "2026-12-08T00:00:00Z", "Europe/Zurich")
	if len(events) != 1 || events[0].Start.Value != "2026-12-01T09:00:00-05:00" || events[0].Start.Timezone != "America/New_York" {
		t.Fatalf("edited series projection = %+v", events)
	}
}

func encodeDoc(t *testing.T, doc Document) []byte {
	t.Helper()
	out, err := encode(doc.Calendar)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// An edit writes only the fields that changed: parameters and variants of
// unchanged text survive, and absent fields are not added.
func TestEditWritesOnlyChangedTextFields(t *testing.T) {
	raw := resource(vevent("UID:text\r\nDTSTART:20260915T090000Z\r\nDTEND:20260915T100000Z\r\nSUMMARY;LANGUAGE=de:Planung\r\nLOCATION;ALTREP=\"https://rooms.example.test/7\";LANGUAGE=de:Raum 7\r\nDESCRIPTION;LANGUAGE=de:Notizen\r\nDESCRIPTION;LANGUAGE=en:Notes\r\n"))
	doc, err := Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	out, err := ApplyEdit(doc, "", "series", calendar.Edit{Title: "Planning", Location: "Raum 7", Notes: "Notizen"})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := Decode(out)
	if err != nil {
		t.Fatal(err)
	}
	event := updated.Calendar.Events()[0].Component
	if textProp(event, "SUMMARY") != "Planning" {
		t.Fatalf("summary not changed: %s", out)
	}
	location := event.Props.Get("LOCATION")
	if location.Params.Get("ALTREP") != "https://rooms.example.test/7" || location.Params.Get("LANGUAGE") != "de" {
		t.Fatalf("unchanged LOCATION lost its parameters: %+v", location)
	}
	if descriptions := event.Props.Values("DESCRIPTION"); len(descriptions) != 2 || descriptions[1].Params.Get("LANGUAGE") != "en" {
		t.Fatalf("unchanged DESCRIPTION variants collapsed: %+v", descriptions)
	}
	plain, _ := Decode([]byte(resource(vevent("UID:plain\r\nDTSTART:20260915T090000Z\r\nDTEND:20260915T100000Z\r\nSUMMARY:Old\r\n"))))
	out, err = ApplyEdit(plain, "", "series", calendar.Edit{Title: "New"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "LOCATION") || strings.Contains(string(out), "DESCRIPTION") {
		t.Fatalf("absent unchanged fields were added: %s", out)
	}
}
