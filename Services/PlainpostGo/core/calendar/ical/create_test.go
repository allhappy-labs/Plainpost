package calendarical

import (
	"archive/zip"
	"context"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

func createdEventForTest() calendar.NewEvent {
	return calendar.NewEvent{
		OperationID: "op", ProviderID: "https://dav.example.test/cal/abc.ics", UID: "abc@plainpost", Organizer: "me@example.test",
		Title: "Plan; the, week", Location: "Room 1", Notes: "Line one\nLine two",
		Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T09:30:00", Timezone: "Europe/Zurich"},
		End:   calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T10:00:00", Timezone: "Europe/Zurich"},
	}
}

var createdNow = time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC)

func unfolded(raw []byte) string { return strings.ReplaceAll(string(raw), "\r\n ", "") }

func TestBuildCreatedEventFields(t *testing.T) {
	e := createdEventForTest()
	e.Guests, e.Rule = []string{"ada@example.test"}, "FREQ=WEEKLY;BYDAY=SU"
	raw, err := BuildCreatedEvent(e, createdNow)
	if err != nil {
		t.Fatal(err)
	}
	text := unfolded(raw)
	for _, want := range []string{
		"UID:abc@plainpost\r\n", "DTSTAMP:20261020T080000Z\r\n", "SEQUENCE:0\r\n", "STATUS:CONFIRMED\r\n",
		`SUMMARY:Plan\; the\, week`, "LOCATION:Room 1\r\n", `DESCRIPTION:Line one\nLine two`,
		"DTSTART;TZID=Europe/Zurich:20261025T093000\r\n", "DTEND;TZID=Europe/Zurich:20261025T100000\r\n",
		"RRULE:FREQ=WEEKLY;BYDAY=SU\r\n", "ORGANIZER:mailto:me@example.test\r\n",
		"BEGIN:VTIMEZONE", "TZID:Europe/Zurich",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	rows, err := ParseInvitations(raw)
	if err != nil || len(rows) != 1 {
		t.Fatalf("%+v %v", rows, err)
	}
	if rows[0].Organizer != "me@example.test" || strings.Join(rows[0].Attendees, ",") == "" {
		t.Fatalf("%+v", rows[0])
	}
	var guest, self string
	for _, line := range strings.Split(text, "\r\n") {
		if strings.HasPrefix(line, "ATTENDEE") && strings.Contains(line, "ada@example.test") {
			guest = line
		}
		if strings.HasPrefix(line, "ATTENDEE") && strings.Contains(line, "me@example.test") {
			self = line
		}
	}
	for _, want := range []string{"ROLE=REQ-PARTICIPANT", "PARTSTAT=NEEDS-ACTION", "RSVP=TRUE"} {
		if !strings.Contains(guest, want) {
			t.Errorf("guest %q lacks %s", guest, want)
		}
	}
	if !strings.Contains(self, "PARTSTAT=ACCEPTED") {
		t.Errorf("organizer attendee %q", self)
	}
}

func TestBuildCreatedEventAllDayAndNoGuests(t *testing.T) {
	e := createdEventForTest()
	e.Location, e.Notes = "", ""
	e.Start = calendar.CalendarTime{Kind: "date", Value: "2026-10-25", Timezone: "Europe/Zurich"}
	e.End = calendar.CalendarTime{Kind: "date", Value: "2026-10-26", Timezone: "Europe/Zurich"}
	raw, err := BuildCreatedEvent(e, createdNow)
	if err != nil {
		t.Fatal(err)
	}
	text := unfolded(raw)
	for _, want := range []string{"DTSTART;VALUE=DATE:20261025\r\n", "DTEND;VALUE=DATE:20261026\r\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"ATTENDEE", "VTIMEZONE", "LOCATION", "DESCRIPTION", "RRULE"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("unexpected %s in\n%s", unwanted, text)
		}
	}
}

func TestBuildCreatedEventDropsOrganizerFromGuests(t *testing.T) {
	e := createdEventForTest()
	e.Guests = []string{"me@example.test"}
	raw, err := BuildCreatedEvent(e, createdNow)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(unfolded(raw), "ATTENDEE") {
		t.Fatalf("the organizer alone is no guest:\n%s", raw)
	}
}

// The new event decodes and projects like one a server sent.
func TestBuildCreatedEventProjects(t *testing.T) {
	e := createdEventForTest()
	raw, err := BuildCreatedEvent(e, createdNow)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if UID(doc) != "abc@plainpost" {
		t.Fatalf("uid %q", UID(doc))
	}
	start := time.Date(2026, 10, 24, 0, 0, 0, 0, time.UTC)
	events, err := Project(context.Background(), doc, calendar.EventKey{Connection: "c", Calendar: "cal", ProviderID: e.ProviderID}, calendar.Window{Start: start, End: start.AddDate(0, 0, 3), Timezone: "Europe/Zurich"})
	if err != nil || len(events) != 1 {
		t.Fatalf("%+v %v", events, err)
	}
	if events[0].Title != e.Title || events[0].Notes != e.Notes || events[0].Key.Organizer != "me@example.test" {
		t.Fatalf("%+v", events[0])
	}
}

func slimZone(t *testing.T, name string) *time.Location {
	t.Helper()
	archive, err := zip.OpenReader(filepath.Join(runtime.GOROOT(), "lib", "time", "zoneinfo.zip"))
	if err != nil {
		t.Skip("no slim zoneinfo here: ", err)
	}
	defer archive.Close()
	entry, err := archive.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer entry.Close()
	raw, err := io.ReadAll(entry)
	if err != nil {
		t.Fatal(err)
	}
	loc, err := time.LoadLocationFromTZData(name, raw)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// The Node image embeds time/tzdata, whose slim zones extend by rule; ZoneBounds
// can stop advancing at a year end. Each year must finish, with every transition.
func TestIANATimezoneEndsOnSlimAndSystemZoneData(t *testing.T) {
	system := func(name string) *time.Location {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		return loc
	}
	for _, name := range []string{"Europe/Zurich", "America/New_York"} {
		for _, loc := range []*time.Location{slimZone(t, name), system(name)} {
			for _, year := range []int{2026, 2030, 2031, 2037, 2038, 2039, 2100} {
				at := time.Date(year, 6, 1, 12, 0, 0, 0, loc)
				done := make(chan int, 1)
				go func() { done <- len(ianaTimezone(name, loc, at).Children) }()
				select {
				case got := <-done:
					// One initial observance and two transitions a year for twelve years.
					if got != 25 {
						t.Errorf("%s %d: %d observances", name, year, got)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("%s %d: never finished", name, year)
				}
			}
		}
	}
}

// Everything the Node accepts can be written.
func TestBuildCreatedEventWritesTheLargestAcceptedText(t *testing.T) {
	e := createdEventForTest()
	e.Title = strings.Repeat("😀", 1024)
	e.Location = strings.Repeat("😀", 4096)
	e.Notes = strings.Repeat("😀", 16000)
	if _, err := BuildCreatedEvent(e, createdNow); err != nil {
		t.Fatal(err)
	}
	e.Notes = strings.Repeat("\n", 16000)
	if _, err := BuildCreatedEvent(e, createdNow); err != nil {
		t.Fatal(err)
	}
}

// An ambiguous wall time means its first occurrence (RFC 5545). A repeating event
// must keep local time, so it is never written in UTC; a one-off second occurrence
// has no other form than UTC. Each case is read back through the Node's projection.
func TestBuildCreatedEventInADSTFold(t *testing.T) {
	cases := []struct {
		zone, wall, secondValue string
		first, second           time.Time
		weekday                 time.Weekday
	}{
		{"Europe/Berlin", "2026-10-25T02:30:00", "2026-10-25T02:30:00+01:00", time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC), time.Date(2026, 10, 25, 1, 30, 0, 0, time.UTC), time.Sunday},
		{"Pacific/Auckland", "2027-04-04T02:30:00", "2027-04-04T02:30:00+12:00", time.Date(2027, 4, 3, 13, 30, 0, 0, time.UTC), time.Date(2027, 4, 3, 14, 30, 0, 0, time.UTC), time.Sunday},
		{"America/New_York", "2026-11-01T01:30:00", "2026-11-01T01:30:00-05:00", time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC), time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC), time.Sunday},
	}
	project := func(t *testing.T, raw []byte, zone string, from time.Time, days int) []calendar.Event {
		t.Helper()
		doc, err := Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		events, err := Project(context.Background(), doc, calendar.EventKey{Connection: "c", Calendar: "cal", ProviderID: "p"}, calendar.Window{Start: from, End: from.AddDate(0, 0, days), Timezone: zone})
		if err != nil {
			t.Fatal(err)
		}
		return events
	}
	for _, c := range cases {
		loc, err := time.LoadLocation(c.zone)
		if err != nil {
			t.Fatal(err)
		}
		event := func(value, rule string) calendar.NewEvent {
			e := createdEventForTest()
			e.Rule = rule
			e.Start = calendar.CalendarTime{Kind: "date_time", Value: value, Timezone: c.zone}
			e.End = calendar.CalendarTime{Kind: "date_time", Value: c.second.Add(4 * time.Hour).In(loc).Format("2006-01-02T15:04:05"), Timezone: c.zone}
			return e
		}
		instant := func(t *testing.T, e calendar.Event) time.Time {
			t.Helper()
			at, err := calendar.CalendarInstant(e.Start)
			if err != nil {
				t.Fatal(err)
			}
			return at
		}
		t.Run(c.zone, func(t *testing.T) {
			if got, err := calendar.CalendarInstant(calendar.CalendarTime{Kind: "date_time", Value: c.wall, Timezone: c.zone}); err != nil || !got.Equal(c.first) {
				t.Fatalf("wall time means %v, %v", got, err)
			}
			wallForm := "DTSTART;TZID=" + c.zone + ":" + strings.NewReplacer("-", "", ":", "").Replace(c.wall)
			from := c.first.Add(-time.Hour)
			for name, value := range map[string]string{"wall": c.wall, "first": c.first.In(loc).Format(time.RFC3339)} {
				raw, err := BuildCreatedEvent(event(value, ""), createdNow)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(unfolded(raw), wallForm) {
					t.Fatalf("%s isn't written as wall time:\n%s", name, raw)
				}
				if got := project(t, raw, c.zone, from, 2); len(got) != 1 || !instant(t, got[0]).Equal(c.first) {
					t.Fatalf("%s projects to %+v", name, got)
				}
			}
			raw, err := BuildCreatedEvent(event(c.secondValue, ""), createdNow)
			if err != nil {
				t.Fatal(err)
			}
			if want := "DTSTART:" + c.second.Format("20060102T150405Z"); !strings.Contains(unfolded(raw), want) {
				t.Fatalf("one-off second occurrence, want %s:\n%s", want, raw)
			}
			if got := project(t, raw, c.zone, from, 2); len(got) != 1 || !instant(t, got[0]).Equal(c.second) {
				t.Fatalf("second occurrence projects to %+v", got)
			}
			for name, value := range map[string]string{"wall": c.wall, "second": c.secondValue} {
				rule, err := calendar.RepeatRule("weekly", calendar.CalendarTime{Kind: "date_time", Value: value, Timezone: c.zone})
				if err != nil {
					t.Fatal(err)
				}
				if !strings.HasSuffix(rule, "BYDAY=SU") {
					t.Fatalf("%s rule %s", name, rule)
				}
				raw, err := BuildCreatedEvent(event(value, rule), createdNow)
				if err != nil {
					t.Fatal(err)
				}
				_, text, _ := strings.Cut(unfolded(raw), "BEGIN:VEVENT")
				if !strings.Contains(text, wallForm) || strings.Contains(text, "DTSTART:") || strings.Contains(text, "DTEND:") {
					t.Fatalf("repeating %s isn't local time:\n%s", name, raw)
				}
				got := project(t, raw, c.zone, from, 22)
				if len(got) != 4 {
					t.Fatalf("repeating %s: %d occurrences", name, len(got))
				}
				for _, occurrence := range got {
					local := instant(t, occurrence).In(loc)
					if local.Weekday() != c.weekday || local.Format("15:04") != c.wall[11:16] {
						t.Fatalf("repeating %s moved to %v", name, local)
					}
				}
			}
		})
	}
}

// A series crossing a fold: what EXDATE, RECURRENCE-ID and the rule call the fold-day
// occurrence must be one instant, east and west of UTC, or a deleted occurrence
// returns and a moved one shows twice.
func TestSeriesExceptionsOnAFoldDay(t *testing.T) {
	for _, c := range []struct{ zone, start, fold string }{
		{"Europe/Berlin", "2026-10-11T02:30:00", "20261025T023000"},
		{"Europe/Kyiv", "2026-10-11T03:30:00", "20261025T033000"},
		{"Pacific/Auckland", "2027-03-21T02:30:00", "20270404T023000"},
		{"America/New_York", "2026-10-18T01:30:00", "20261101T013000"},
	} {
		t.Run(c.zone, func(t *testing.T) {
			e := createdEventForTest()
			e.Rule = "FREQ=WEEKLY;COUNT=4"
			begin, err := time.Parse("2006-01-02T15:04:05", c.start)
			if err != nil {
				t.Fatal(err)
			}
			e.Start = calendar.CalendarTime{Kind: "date_time", Value: c.start, Timezone: c.zone}
			e.End = calendar.CalendarTime{Kind: "date_time", Value: begin.Add(time.Hour).Format("2006-01-02T15:04:05"), Timezone: c.zone}
			raw, err := BuildCreatedEvent(e, createdNow)
			if err != nil {
				t.Fatal(err)
			}
			project := func(text string) []calendar.Event {
				doc, err := Decode([]byte(text))
				if err != nil {
					t.Fatal(err)
				}
				events, err := Project(context.Background(), doc, calendar.EventKey{Connection: "c", Calendar: "cal", ProviderID: "p"}, calendar.Window{Start: begin.AddDate(0, 0, -1), End: begin.AddDate(0, 0, 30), Timezone: c.zone})
				if err != nil {
					t.Fatal(err)
				}
				return events
			}
			if got := project(string(raw)); len(got) != 4 {
				t.Fatalf("plain series: %d occurrences", len(got))
			}
			excluded := strings.Replace(string(raw), "END:VEVENT", "EXDATE;TZID="+c.zone+":"+c.fold+"\r\nEND:VEVENT", 1)
			if got := project(excluded); len(got) != 3 {
				t.Fatalf("deleted occurrence came back: %d occurrences", len(got))
			}
			override := "BEGIN:VEVENT\r\nUID:abc@plainpost\r\nDTSTAMP:20261020T080000Z\r\nRECURRENCE-ID;TZID=" + c.zone + ":" + c.fold + "\r\nDTSTART;TZID=" + c.zone + ":" + c.fold[:9] + "100000\r\nDTEND;TZID=" + c.zone + ":" + c.fold[:9] + "110000\r\nSUMMARY:moved\r\nEND:VEVENT\r\nEND:VCALENDAR"
			moved := strings.Replace(string(raw), "END:VCALENDAR", override, 1)
			got := project(moved)
			titles := 0
			for _, event := range got {
				if event.Title == "moved" {
					titles++
				}
			}
			if len(got) != 4 || titles != 1 {
				t.Fatalf("moved occurrence shows beside its slot: %d occurrences, %d moved", len(got), titles)
			}
		})
	}
}
