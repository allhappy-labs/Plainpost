package calendarical

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// calendar-recurrence-v1 (P7-v1) pins recurrence expansion: Project over an iCalendar resource, a window and a
// view zone (project-v1.json), and ExpandRecurrence, which Google's projection uses for its RRULE/RDATE/EXDATE
// lines (expand-v1.json). The cases are the lists below; their expect is captured from this package with
// PLAINPOST_VECTOR_CAPTURE=1 (TestCaptureCalendarRecurrence) unless a case is pending on Go, whose expect is the
// intended answer written here. The readers run without the variable. Go only: Swift expands no recurrence.

const recurrenceFamily = "calendar-recurrence-v1"

// recurrenceSummaryLimit: an answer with more events than this is pinned by its count, first three and last three.
const recurrenceSummaryLimit = 40

type recurrenceWindow struct {
	Start    string `json:"start"`
	End      string `json:"end"`
	TimeZone string `json:"timeZone"`
}

func (w recurrenceWindow) window(t testing.TB) calendar.Window {
	t.Helper()
	parse := func(v string) time.Time {
		if v == "" {
			return time.Time{}
		}
		at, err := time.Parse(time.RFC3339, v)
		if err != nil {
			t.Fatalf("window time %q: %v", v, err)
		}
		return at
	}
	return calendar.Window{Start: parse(w.Start), End: parse(w.End), Timezone: w.TimeZone}
}

type projectInput struct {
	// Calendar is the resource's content lines between BEGIN:VCALENDAR/VERSION/PRODID and END:VCALENDAR.
	Calendar []string         `json:"calendar"`
	Window   recurrenceWindow `json:"window"`
}

type projectedEvent struct {
	UID          string                `json:"uid"`
	RecurrenceID string                `json:"recurrenceID"`
	Title        string                `json:"title"`
	Start        calendar.CalendarTime `json:"start"`
	End          calendar.CalendarTime `json:"end"`
	Recurring    bool                  `json:"recurring"`
}

type projectExpect struct {
	Error  string           `json:"error,omitempty"`
	Events []projectedEvent `json:"events,omitzero"`
	Count  int              `json:"count,omitempty"`
	Head   []projectedEvent `json:"head,omitzero"`
	Tail   []projectedEvent `json:"tail,omitzero"`
}

type expandInput struct {
	TimeZone   string           `json:"timeZone"`
	Start      string           `json:"start"`
	End        string           `json:"end"`
	DateOnly   bool             `json:"dateOnly"`
	Recurrence []string         `json:"recurrence"`
	Window     recurrenceWindow `json:"window"`
}

type expandedOccurrence struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type expandExpect struct {
	Error       string               `json:"error,omitempty"`
	Occurrences []expandedOccurrence `json:"occurrences,omitzero"`
	Count       int                  `json:"count,omitempty"`
	Head        []expandedOccurrence `json:"head,omitzero"`
	Tail        []expandedOccurrence `json:"tail,omitzero"`
}

func recurrenceResource(lines []string) []byte {
	return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost//Recurrence vectors//EN\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VCALENDAR\r\n")
}

func runProject(t testing.TB, in projectInput) projectExpect {
	t.Helper()
	doc, err := Decode(recurrenceResource(in.Calendar))
	if err != nil {
		return projectExpect{Error: err.Error()}
	}
	events, err := Project(context.Background(), doc, calendar.EventKey{ProviderID: "resource"}, in.Window.window(t))
	if err != nil {
		return projectExpect{Error: err.Error()}
	}
	out := make([]projectedEvent, 0, len(events))
	for _, e := range events {
		out = append(out, projectedEvent{UID: e.Key.UID, RecurrenceID: e.Key.RecurrenceID, Title: e.Title, Start: e.Start, End: e.End, Recurring: e.Recurring})
	}
	if len(out) > recurrenceSummaryLimit {
		return projectExpect{Count: len(out), Head: out[:3], Tail: out[len(out)-3:]}
	}
	return projectExpect{Events: out}
}

func runExpand(t testing.TB, in expandInput) expandExpect {
	t.Helper()
	loc, err := time.LoadLocation(in.TimeZone)
	if err != nil {
		t.Fatalf("zone %q: %v", in.TimeZone, err)
	}
	instant := func(v string) time.Time {
		at, err := time.Parse(time.RFC3339, v)
		if err != nil {
			t.Fatalf("time %q: %v", v, err)
		}
		return at.In(loc)
	}
	occurrences, err := ExpandRecurrence(context.Background(), instant(in.Start), instant(in.End), in.DateOnly, in.Recurrence, in.Window.window(t))
	if err != nil {
		return expandExpect{Error: err.Error()}
	}
	out := make([]expandedOccurrence, 0, len(occurrences))
	for _, o := range occurrences {
		out = append(out, expandedOccurrence{Start: o.Start.In(loc).Format(time.RFC3339), End: o.End.In(loc).Format(time.RFC3339)})
	}
	if len(out) > recurrenceSummaryLimit {
		return expandExpect{Count: len(out), Head: out[:3], Tail: out[len(out)-3:]}
	}
	return expandExpect{Occurrences: out}
}

func canonicalJSON(t testing.TB, v any) string {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestVectorCalendarRecurrenceProject(t *testing.T) {
	contracttest.Run(t, recurrenceFamily, "project-v1.json", func(t *testing.T, c contracttest.Case) {
		var in projectInput
		c.DecodeInput(t, &in)
		var want projectExpect
		c.DecodeExpect(t, &want)
		if got := runProject(t, in); canonicalJSON(t, got) != canonicalJSON(t, want) {
			t.Fatalf("%s\ngot  %s\nwant %s", c.Doc, canonicalJSON(t, got), canonicalJSON(t, want))
		}
	})
}

func TestVectorCalendarRecurrenceExpand(t *testing.T) {
	contracttest.Run(t, recurrenceFamily, "expand-v1.json", func(t *testing.T, c contracttest.Case) {
		var in expandInput
		c.DecodeInput(t, &in)
		var want expandExpect
		c.DecodeExpect(t, &want)
		if got := runExpand(t, in); canonicalJSON(t, got) != canonicalJSON(t, want) {
			t.Fatalf("%s\ngot  %s\nwant %s", c.Doc, canonicalJSON(t, got), canonicalJSON(t, want))
		}
	})
}

// Case ids are unique across both lists (the family shares one id space).
func TestVectorCalendarRecurrenceCaseLists(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range projectCases() {
		if seen[c.id] {
			t.Fatalf("duplicate id %s", c.id)
		}
		seen[c.id] = true
	}
	for _, c := range expandCases() {
		if seen[c.id] {
			t.Fatalf("duplicate id %s", c.id)
		}
		seen[c.id] = true
	}
}

type vectorEnvelope struct {
	Kind          string       `json:"kind"`
	SchemaVersion int          `json:"schemaVersion"`
	Description   string       `json:"description"`
	Source        string       `json:"source"`
	Cases         []vectorCase `json:"cases"`
}

type vectorCase struct {
	ID      string            `json:"id"`
	Doc     string            `json:"doc"`
	Input   any               `json:"input"`
	Expect  any               `json:"expect"`
	Pending map[string]string `json:"pending,omitempty"`
}

func writeRecurrenceFixture(t *testing.T, file, description string, cases []vectorCase) {
	t.Helper()
	dir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, recurrenceFamily, "fixtures", file)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	doc := vectorEnvelope{Kind: recurrenceFamily + ".vectors", SchemaVersion: 1, Description: description, Source: "go", Cases: cases}
	if err := os.WriteFile(path, []byte(canonicalJSON(t, doc)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestCaptureCalendarRecurrence rewrites both fixtures with PLAINPOST_VECTOR_CAPTURE=1.
func TestCaptureCalendarRecurrence(t *testing.T) {
	if os.Getenv("PLAINPOST_VECTOR_CAPTURE") != "1" {
		t.Skip("set PLAINPOST_VECTOR_CAPTURE=1 to rewrite the fixtures")
	}
	var project []vectorCase
	for _, c := range projectCases() {
		var expect any = runProject(t, c.input)
		if c.pending == nil && c.intended != nil && canonicalJSON(t, expect) != canonicalJSON(t, *c.intended) {
			t.Fatalf("%s: Go no longer gives the expect written in the case list", c.id)
		}
		if c.pending != nil {
			if c.intended == nil {
				t.Fatalf("%s: a case pending on Go needs its intended expect", c.id)
			}
			expect = *c.intended
		}
		project = append(project, vectorCase{ID: c.id, Doc: c.doc, Input: c.input, Expect: expect, Pending: c.pending})
	}
	writeRecurrenceFixture(t, "project-v1.json", "Recurrence expansion (P7-v1): core/calendar/ical.Project over one iCalendar resource (input.calendar: the content lines inside VCALENDAR), a window and its view zone. expect is the projected events in order (uid, the canonical recurrenceID, title, start/end CalendarTimes as the Node emits them, recurring), or {count, head, tail} when more than 40, or {error} (Project's or Decode's refusal; the whole resource fails). Captured from Go with PLAINPOST_VECTOR_CAPTURE=1 (TestCaptureCalendarRecurrence); reader TestVectorCalendarRecurrenceProject (core/calendar/ical). Go only: Swift expands no recurrence.", project)
	var expand []vectorCase
	for _, c := range expandCases() {
		var expect any = runExpand(t, c.input)
		if c.pending == nil && c.intended != nil && canonicalJSON(t, expect) != canonicalJSON(t, *c.intended) {
			t.Fatalf("%s: Go no longer gives the expect written in the case list", c.id)
		}
		if c.pending != nil {
			if c.intended == nil {
				t.Fatalf("%s: a case pending on Go needs its intended expect", c.id)
			}
			expect = *c.intended
		}
		expand = append(expand, vectorCase{ID: c.id, Doc: c.doc, Input: c.input, Expect: expect, Pending: c.pending})
	}
	writeRecurrenceFixture(t, "expand-v1.json", "Recurrence lines expansion (P7-v1): core/calendar/ical.ExpandRecurrence, which Google's projection runs on an event's recurrence lines: an exact start and end instant in input.timeZone (the fold side is the instant's), dateOnly, the RRULE/RDATE/EXDATE lines and a window. expect is the occurrences (RFC 3339 in input.timeZone), {count, head, tail} when more than 40, or {error}. Captured from Go with PLAINPOST_VECTOR_CAPTURE=1 (TestCaptureCalendarRecurrence); reader TestVectorCalendarRecurrenceExpand (core/calendar/ical). Go only.", expand)
}

type projectCase struct {
	id, doc  string
	input    projectInput
	pending  map[string]string
	intended *projectExpect
}

type expandCase struct {
	id, doc  string
	input    expandInput
	pending  map[string]string
	intended *expandExpect
}

// ev is one VEVENT with its UID and a fixed DTSTAMP.
func ev(uid string, props ...string) []string {
	return append(append([]string{"BEGIN:VEVENT", "UID:" + uid, "DTSTAMP:20260901T000000Z"}, props...), "END:VEVENT")
}

func cal(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func win(start, end, zone string) recurrenceWindow {
	return recurrenceWindow{Start: start, End: end, TimeZone: zone}
}

// The default window: the week of Monday 14 September 2026 in Berlin.
var berlinWeek = win("2026-09-13T22:00:00Z", "2026-09-20T22:00:00Z", "Europe/Berlin")

// A Berlin series at 09:00–10:00 from Monday 14 September 2026.
func berlin(rule ...string) []string {
	return append([]string{"DTSTART;TZID=Europe/Berlin:20260914T090000", "DTEND;TZID=Europe/Berlin:20260914T100000"}, rule...)
}

// berlinVTimezone is Europe/Berlin's current rules as a VTIMEZONE named tzid.
func berlinVTimezone(tzid string) []string {
	return []string{
		"BEGIN:VTIMEZONE", "TZID:" + tzid,
		"BEGIN:DAYLIGHT", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200", "DTSTART:19810329T020000", "RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU", "END:DAYLIGHT",
		"BEGIN:STANDARD", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0100", "DTSTART:19961027T030000", "RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU", "END:STANDARD",
		"END:VTIMEZONE",
	}
}

// outlookVTimezone is the VTIMEZONE Outlook and Exchange send: a Windows TZID whose observances start in 1601
// (CAL-2). Shared with the calendar-ical-v1 cases.
func outlookVTimezone() []string {
	return []string{
		"BEGIN:VTIMEZONE", "TZID:W. Europe Standard Time",
		"BEGIN:STANDARD", "DTSTART:16010101T030000", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0100", "RRULE:FREQ=YEARLY;INTERVAL=1;BYDAY=-1SU;BYMONTH=10", "END:STANDARD",
		"BEGIN:DAYLIGHT", "DTSTART:16010101T020000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200", "RRULE:FREQ=YEARLY;INTERVAL=1;BYDAY=-1SU;BYMONTH=3", "END:DAYLIGHT",
		"END:VTIMEZONE",
	}
}

// hostileVTimezone is a VTIMEZONE whose observance rule has a BYDAY ordinal past the month's bounds, which panics
// inside rrule-go unless refused first (CAL-1). Shared with the calendar-ical-v1 cases.
func hostileVTimezone(rule string) []string {
	return []string{
		"BEGIN:VTIMEZONE", "TZID:Evil",
		"BEGIN:STANDARD", "DTSTART:19700101T000000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0100", "RRULE:" + rule, "END:STANDARD",
		"END:VTIMEZONE",
	}
}

// gapPinned: a skipped wall time west of UTC (P7-dst, formerly pending A-7). Go's time.Date resolves it with the
// offset after the gap, an hour early (01:30 EST for New York's 02:30, 23:00 the day before for Santiago's skipped
// midnight); calendar.WallInstant reads it with the offset before the gap (RFC 5545 §3.3.5), as Go already did east
// of UTC. The intended answer stays written here and capture checks Go still gives it.
func gapPinned(pc projectCase, events ...projectedEvent) projectCase {
	pc.intended = &projectExpect{Events: events}
	return pc
}

func timed(uid, zone, rid, start, end string) projectedEvent {
	return projectedEvent{UID: uid, RecurrenceID: rid, Start: calendar.CalendarTime{Kind: "date_time", Value: start, Timezone: zone}, End: calendar.CalendarTime{Kind: "date_time", Value: end, Timezone: zone}, Recurring: true}
}

func allDay(uid, zone, start, end string) projectedEvent {
	return projectedEvent{UID: uid, RecurrenceID: strings.ReplaceAll(start, "-", ""), Start: calendar.CalendarTime{Kind: "date", Value: start, Timezone: zone}, End: calendar.CalendarTime{Kind: "date", Value: end, Timezone: zone}, Recurring: true}
}

func projectCases() []projectCase {
	c := func(id, doc string, lines []string, w recurrenceWindow) projectCase {
		return projectCase{id: id, doc: doc, input: projectInput{Calendar: lines, Window: w}}
	}
	single := func(uid string, props ...string) []string { return ev(uid, props...) }
	month := func(start, end, zone string) recurrenceWindow { return win(start, end, zone) }
	cases := []projectCase{
		// Frequencies and intervals.
		c("single-event-not-recurring", "An event without RRULE, RDATE or overrides is one event, not recurring, with an empty recurrence ID.", single("one", berlin("SUMMARY:Standup")...), berlinWeek),
		c("daily-count", "FREQ=DAILY;COUNT=5 gives five days from DTSTART; the recurrence ID is the slot's local time in DTSTART's zone.", single("daily", berlin("RRULE:FREQ=DAILY;COUNT=5")...), berlinWeek),
		c("daily-interval-2", "INTERVAL=2 skips every other day.", single("daily2", berlin("RRULE:FREQ=DAILY;INTERVAL=2")...), berlinWeek),
		c("daily-count-1", "COUNT=1 is DTSTART alone, still recurring.", single("count1", berlin("RRULE:FREQ=DAILY;COUNT=1")...), berlinWeek),
		c("daily-byday-filter", "FREQ=DAILY;BYDAY=MO,TU keeps only Mondays and Tuesdays.", single("dailyby", berlin("RRULE:FREQ=DAILY;BYDAY=MO,TU")...), month("2026-09-13T22:00:00Z", "2026-09-27T22:00:00Z", "Europe/Berlin")),
		c("daily-bymonth-filter", "FREQ=DAILY;BYMONTH=10 starts in October even though DTSTART is in September: DTSTART is an occurrence and takes one of COUNT's places (RFC 5545 §3.8.5.3), so COUNT=3 is DTSTART and 1–2 October (P7-dst; P7-v1 gave three October days besides it).", single("bymonth", berlin("RRULE:FREQ=DAILY;BYMONTH=10;COUNT=3")...), month("2026-09-13T22:00:00Z", "2026-10-13T22:00:00Z", "Europe/Berlin")),
		c("daily-byhour-byminute", "BYHOUR=9,17;BYMINUTE=0,30 gives four slots a day; DTSTART's 09:00 is among them.", single("hours", berlin("RRULE:FREQ=DAILY;BYHOUR=9,17;BYMINUTE=0,30;COUNT=8")...), berlinWeek),
		c("weekly-default-weekday", "FREQ=WEEKLY repeats on DTSTART's weekday.", single("weekly", berlin("RRULE:FREQ=WEEKLY")...), month("2026-09-13T22:00:00Z", "2026-10-13T22:00:00Z", "Europe/Berlin")),
		c("weekly-byday-mo-we-fr", "BYDAY=MO,WE,FR.", single("mwf", berlin("RRULE:FREQ=WEEKLY;BYDAY=MO,WE,FR")...), month("2026-09-13T22:00:00Z", "2026-09-27T22:00:00Z", "Europe/Berlin")),
		c("weekly-interval-2-byday", "INTERVAL=2;BYDAY=TU,TH: every other week.", single("biweekly", berlin("RRULE:FREQ=WEEKLY;INTERVAL=2;BYDAY=TU,TH")...), month("2026-09-13T22:00:00Z", "2026-10-13T22:00:00Z", "Europe/Berlin")),
		c("weekly-wkst-mo", "RFC 5545's WKST example with WKST=MO: INTERVAL=2;BYDAY=TU,SU;COUNT=4 from a Tuesday.", single("wkstmo", "DTSTART;TZID=Europe/Berlin:20260915T090000", "DTEND;TZID=Europe/Berlin:20260915T100000", "RRULE:FREQ=WEEKLY;INTERVAL=2;COUNT=4;BYDAY=TU,SU;WKST=MO"), month("2026-09-13T22:00:00Z", "2026-10-13T22:00:00Z", "Europe/Berlin")),
		c("weekly-wkst-su", "The same rule with WKST=SU gives different days.", single("wkstsu", "DTSTART;TZID=Europe/Berlin:20260915T090000", "DTEND;TZID=Europe/Berlin:20260915T100000", "RRULE:FREQ=WEEKLY;INTERVAL=2;COUNT=4;BYDAY=TU,SU;WKST=SU"), month("2026-09-13T22:00:00Z", "2026-10-13T22:00:00Z", "Europe/Berlin")),
		c("weekly-dtstart-off-rule", "DTSTART (a Monday) doesn't match BYDAY=TU: it is still an occurrence and takes one of COUNT's places, so COUNT=3 is the Monday and two Tuesdays. RFC 5545 §3.8.5.3 calls an unsynchronised set undefined but says DTSTART always counts as the first occurrence; RFC 8984 §4.3.3.1 counts it explicitly, as libical's iterator does (P7-dst; P7-v1 gave three Tuesdays besides it).", single("offrule", berlin("RRULE:FREQ=WEEKLY;BYDAY=TU;COUNT=3")...), month("2026-09-13T22:00:00Z", "2026-10-13T22:00:00Z", "Europe/Berlin")),
		c("monthly-bymonthday-15", "FREQ=MONTHLY;BYMONTHDAY=15 from a series that started in January.", single("m15", "DTSTART;TZID=Europe/Berlin:20260115T090000", "DTEND;TZID=Europe/Berlin:20260115T100000", "RRULE:FREQ=MONTHLY;BYMONTHDAY=15"), month("2026-08-31T22:00:00Z", "2026-09-30T22:00:00Z", "Europe/Berlin")),
		c("monthly-31st-skips-30-day-month", "FREQ=MONTHLY on the 31st skips a 30-day month: none in November.", single("m31", "DTSTART;TZID=Europe/Berlin:20260131T090000", "DTEND;TZID=Europe/Berlin:20260131T100000", "RRULE:FREQ=MONTHLY"), month("2026-10-31T23:00:00Z", "2026-11-30T23:00:00Z", "Europe/Berlin")),
		c("monthly-31st-in-december", "The same series meets 31 December.", single("m31", "DTSTART;TZID=Europe/Berlin:20260131T090000", "DTEND;TZID=Europe/Berlin:20260131T100000", "RRULE:FREQ=MONTHLY"), month("2026-11-30T23:00:00Z", "2026-12-31T23:00:00Z", "Europe/Berlin")),
		c("monthly-bymonthday-neg1", "BYMONTHDAY=-1 is the last day: 28 February 2027.", single("mlast", "DTSTART;TZID=Europe/Berlin:20260131T090000", "DTEND;TZID=Europe/Berlin:20260131T100000", "RRULE:FREQ=MONTHLY;BYMONTHDAY=-1"), month("2027-01-31T23:00:00Z", "2027-02-28T23:00:00Z", "Europe/Berlin")),
		c("monthly-bymonthday-neg1-leap", "BYMONTHDAY=-1 in a leap February: the 29th.", single("mlast", "DTSTART;TZID=Europe/Berlin:20260131T090000", "DTEND;TZID=Europe/Berlin:20260131T100000", "RRULE:FREQ=MONTHLY;BYMONTHDAY=-1"), month("2028-01-31T23:00:00Z", "2028-02-29T23:00:00Z", "Europe/Berlin")),
		c("monthly-bymonthday-neg2-and-1", "BYMONTHDAY=1,-2: the first and the second-to-last day.", single("mfirst", "DTSTART;TZID=Europe/Berlin:20260901T090000", "DTEND;TZID=Europe/Berlin:20260901T100000", "RRULE:FREQ=MONTHLY;BYMONTHDAY=1,-2"), month("2026-08-31T22:00:00Z", "2026-09-30T22:00:00Z", "Europe/Berlin")),
		c("monthly-byday-neg1fr", "BYDAY=-1FR: the last Friday of the month (25 September 2026).", single("lastfri", "DTSTART;TZID=Europe/Berlin:20260130T090000", "DTEND;TZID=Europe/Berlin:20260130T100000", "RRULE:FREQ=MONTHLY;BYDAY=-1FR"), month("2026-08-31T22:00:00Z", "2026-09-30T22:00:00Z", "Europe/Berlin")),
		c("monthly-byday-2tu", "BYDAY=2TU: the second Tuesday.", single("secondtue", "DTSTART;TZID=Europe/Berlin:20260113T090000", "DTEND;TZID=Europe/Berlin:20260113T100000", "RRULE:FREQ=MONTHLY;BYDAY=2TU"), month("2026-08-31T22:00:00Z", "2026-09-30T22:00:00Z", "Europe/Berlin")),
		c("monthly-byday-5mo-absent", "BYDAY=5MO in a month with four Mondays (February 2027): nothing.", single("fifthmon", "DTSTART;TZID=Europe/Berlin:20260330T090000", "DTEND;TZID=Europe/Berlin:20260330T100000", "RRULE:FREQ=MONTHLY;BYDAY=5MO"), month("2027-01-31T23:00:00Z", "2027-02-28T23:00:00Z", "Europe/Berlin")),
		c("monthly-byday-5mo-present", "BYDAY=5MO in a month with five Mondays (November 2026).", single("fifthmon", "DTSTART;TZID=Europe/Berlin:20260330T090000", "DTEND;TZID=Europe/Berlin:20260330T100000", "RRULE:FREQ=MONTHLY;BYDAY=5MO"), month("2026-10-31T23:00:00Z", "2026-11-30T23:00:00Z", "Europe/Berlin")),
		c("monthly-bysetpos-last-monday", "BYDAY=MO;BYSETPOS=-1: the last Monday.", single("setposmo", "DTSTART;TZID=Europe/Berlin:20260126T090000", "DTEND;TZID=Europe/Berlin:20260126T100000", "RRULE:FREQ=MONTHLY;BYDAY=MO;BYSETPOS=-1"), month("2026-08-31T22:00:00Z", "2026-09-30T22:00:00Z", "Europe/Berlin")),
		c("monthly-bysetpos-first-weekday", "BYDAY=MO,TU,WE,TH,FR;BYSETPOS=1: the first weekday (Thursday 1 October 2026).", single("firstwd", "DTSTART;TZID=Europe/Berlin:20260101T090000", "DTEND;TZID=Europe/Berlin:20260101T100000", "RRULE:FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=1"), month("2026-09-30T22:00:00Z", "2026-10-31T23:00:00Z", "Europe/Berlin")),
		c("monthly-bysetpos-last-weekday", "BYSETPOS=-1 over weekdays: the last weekday (Monday 31 August 2026 is outside; Wednesday 30 September).", single("lastwd", "DTSTART;TZID=Europe/Berlin:20260130T090000", "DTEND;TZID=Europe/Berlin:20260130T100000", "RRULE:FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=-1"), month("2026-08-31T22:00:00Z", "2026-09-30T22:00:00Z", "Europe/Berlin")),
		c("monthly-bysetpos-first-and-last", "BYSETPOS=1,-1 over weekdays.", single("firstlast", "DTSTART;TZID=Europe/Berlin:20260101T090000", "DTEND;TZID=Europe/Berlin:20260101T100000", "RRULE:FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=1,-1"), month("2026-08-31T22:00:00Z", "2026-09-30T22:00:00Z", "Europe/Berlin")),
		c("monthly-friday-13th", "BYDAY=FR;BYMONTHDAY=13: Friday the 13th (November 2026).", single("fri13", "DTSTART;TZID=Europe/Berlin:20260213T090000", "DTEND;TZID=Europe/Berlin:20260213T100000", "RRULE:FREQ=MONTHLY;BYDAY=FR;BYMONTHDAY=13"), month("2026-10-31T23:00:00Z", "2026-11-30T23:00:00Z", "Europe/Berlin")),
		c("yearly-feb29-leap-year", "A yearly 29 February series meets 2028.", single("leap", "DTSTART;TZID=Europe/Berlin:20240229T090000", "DTEND;TZID=Europe/Berlin:20240229T100000", "RRULE:FREQ=YEARLY"), month("2028-01-31T23:00:00Z", "2028-02-29T23:00:00Z", "Europe/Berlin")),
		c("yearly-feb29-common-year", "…and nothing in 2027 (not moved to the 28th).", single("leap", "DTSTART;TZID=Europe/Berlin:20240229T090000", "DTEND;TZID=Europe/Berlin:20240229T100000", "RRULE:FREQ=YEARLY"), month("2027-01-31T23:00:00Z", "2027-02-28T23:00:00Z", "Europe/Berlin")),
		c("yearly-last-sunday-of-march", "BYMONTH=3;BYDAY=-1SU: the last Sunday of March, the day Berlin springs forward.", single("lastsun", "DTSTART;TZID=Europe/Berlin:20250330T090000", "DTEND;TZID=Europe/Berlin:20250330T100000", "RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU"), month("2026-03-14T23:00:00Z", "2026-04-13T22:00:00Z", "Europe/Berlin")),
		c("yearly-byweekno", "BYWEEKNO=38;BYDAY=MO: Monday of ISO week 38.", single("weekno", "DTSTART;TZID=Europe/Berlin:20250915T090000", "DTEND;TZID=Europe/Berlin:20250915T100000", "RRULE:FREQ=YEARLY;BYWEEKNO=38;BYDAY=MO"), berlinWeek),
		c("yearly-byyearday-neg1", "BYYEARDAY=-1: 31 December.", single("yday", "DTSTART;TZID=Europe/Berlin:20251231T090000", "DTEND;TZID=Europe/Berlin:20251231T100000", "RRULE:FREQ=YEARLY;BYYEARDAY=-1"), month("2026-11-30T23:00:00Z", "2026-12-31T23:00:00Z", "Europe/Berlin")),
		c("yearly-bymonth-two-months", "BYMONTH=9,10 with BYMONTHDAY=20.", single("twomonths", "DTSTART;TZID=Europe/Berlin:20250920T090000", "DTEND;TZID=Europe/Berlin:20250920T100000", "RRULE:FREQ=YEARLY;BYMONTH=9,10;BYMONTHDAY=20"), month("2026-09-14T22:00:00Z", "2026-10-14T22:00:00Z", "Europe/Berlin")),
		c("hourly-interval-6", "FREQ=HOURLY;INTERVAL=6 over two days.", single("h6", berlin("RRULE:FREQ=HOURLY;INTERVAL=6")...), win("2026-09-13T22:00:00Z", "2026-09-15T22:00:00Z", "Europe/Berlin")),
		c("minutely-interval-15-count", "FREQ=MINUTELY;INTERVAL=15;COUNT=6.", single("m15m", "DTSTART;TZID=Europe/Berlin:20260914T090000", "DTEND;TZID=Europe/Berlin:20260914T091000", "RRULE:FREQ=MINUTELY;INTERVAL=15;COUNT=6"), berlinWeek),
		c("secondly-count", "FREQ=SECONDLY;INTERVAL=30;COUNT=3 with a ten-second event.", single("secs", "DTSTART;TZID=Europe/Berlin:20260914T090000", "DTEND;TZID=Europe/Berlin:20260914T090010", "RRULE:FREQ=SECONDLY;INTERVAL=30;COUNT=3"), berlinWeek),
		c("two-series-sorted-by-instant", "Two series in one resource interleave by instant, not by zone or UID.", cal(
			ev("zzz-berlin", berlin("RRULE:FREQ=DAILY;COUNT=3")...),
			ev("aaa-new-york", "DTSTART;TZID=America/New_York:20260914T020000", "DTEND;TZID=America/New_York:20260914T023000", "RRULE:FREQ=DAILY;COUNT=3"),
		), berlinWeek),
		// COUNT and UNTIL.
		c("count-exhausted-before-window", "A series whose COUNT ends before the window shows nothing.", single("old", "DTSTART;TZID=Europe/Berlin:20260901T090000", "DTEND;TZID=Europe/Berlin:20260901T100000", "RRULE:FREQ=DAILY;COUNT=5"), berlinWeek),
		c("count-counted-from-dtstart", "COUNT counts from DTSTART, not from the window: a series started before the window shows its remaining slots.", single("cnt", "DTSTART;TZID=Europe/Berlin:20260910T090000", "DTEND;TZID=Europe/Berlin:20260910T100000", "RRULE:FREQ=DAILY;COUNT=7"), berlinWeek),
		c("until-utc-inclusive", "A UTC UNTIL equal to a slot's instant includes it (16 September 07:00Z is 09:00 Berlin).", single("untilz", berlin("RRULE:FREQ=DAILY;UNTIL=20260916T070000Z")...), berlinWeek),
		c("until-utc-one-second-short", "A UTC UNTIL one second before the slot excludes it.", single("untilz2", berlin("RRULE:FREQ=DAILY;UNTIL=20260916T065959Z")...), berlinWeek),
		c("until-local-time-in-series-zone", "A UNTIL without Z on a zoned series is read in DTSTART's zone (RFC 5545 asks for UTC; read leniently).", single("untillocal", berlin("RRULE:FREQ=DAILY;UNTIL=20260916T090000")...), berlinWeek),
		c("until-date-on-timed-series", "UNTIL as a DATE on a timed series is that day's midnight in the series zone, so the slot that day (09:00) is excluded. RFC 5545 §3.3.10 says UNTIL MUST have DTSTART's value type, so this is invalid input read leniently: the literal DATE (midnight), as libical compares it; kept at P7-dst rather than add events other clients don't show.", single("untildate", berlin("RRULE:FREQ=DAILY;UNTIL=20260916")...), berlinWeek),
		c("until-before-dtstart", "UNTIL before DTSTART: DTSTART alone, still recurring.", single("untilearly", berlin("RRULE:FREQ=DAILY;UNTIL=20260901T000000Z")...), berlinWeek),
		c("until-and-count-together", "COUNT and UNTIL together (RFC 5545 forbids it): whichever ends first.", single("both", berlin("RRULE:FREQ=DAILY;COUNT=10;UNTIL=20260916T235959Z")...), berlinWeek),
		c("until-date-on-all-day-series", "UNTIL as a DATE on an all-day series includes that day.", single("adu", "DTSTART;VALUE=DATE:20260914", "DTEND;VALUE=DATE:20260915", "RRULE:FREQ=DAILY;UNTIL=20260916"), berlinWeek),
		c("until-utc-on-all-day-series-berlin", "A UTC UNTIL of 16 September 00:00Z on an all-day series, view Berlin: the 16th's midnight in Berlin is 15 September 22:00Z, so the 16th is in.", single("aduz", "DTSTART;VALUE=DATE:20260914", "DTEND;VALUE=DATE:20260915", "RRULE:FREQ=DAILY;UNTIL=20260916T000000Z"), berlinWeek),
		c("until-utc-on-all-day-series-new-york", "The same series viewed in New York: the 16th's midnight is 04:00Z, after UNTIL, so the 16th is out (all-day slots are the view zone's midnights).", single("aduz", "DTSTART;VALUE=DATE:20260914", "DTEND;VALUE=DATE:20260915", "RRULE:FREQ=DAILY;UNTIL=20260916T000000Z"), win("2026-09-14T04:00:00Z", "2026-09-21T04:00:00Z", "America/New_York")),
		c("until-floating-series-floating-until", "A floating series with a floating UNTIL, read in the view zone.", single("fu", "DTSTART:20260914T090000", "DTEND:20260914T100000", "RRULE:FREQ=DAILY;UNTIL=20260916T090000"), berlinWeek),
		c("until-utc-on-floating-series-berlin", "A floating series with UNTIL=20260916T080000Z, view Berlin: 16 September 09:00 Berlin is 07:00Z, in.", single("fz", "DTSTART:20260914T090000", "DTEND:20260914T100000", "RRULE:FREQ=DAILY;UNTIL=20260916T080000Z"), berlinWeek),
		c("until-utc-on-floating-series-new-york", "The same series, view New York: 16 September 09:00 New York is 13:00Z, out.", single("fz", "DTSTART:20260914T090000", "DTEND:20260914T100000", "RRULE:FREQ=DAILY;UNTIL=20260916T080000Z"), win("2026-09-14T04:00:00Z", "2026-09-21T04:00:00Z", "America/New_York")),
		// EXDATE and RDATE.
		c("exdate-tzid", "EXDATE in the series zone removes that slot.", single("ex", berlin("RRULE:FREQ=DAILY;COUNT=5", "EXDATE;TZID=Europe/Berlin:20260916T090000")...), berlinWeek),
		c("exdate-utc-matches-zoned-slot", "A UTC EXDATE matches a zoned slot by instant.", single("exz", berlin("RRULE:FREQ=DAILY;COUNT=5", "EXDATE:20260916T070000Z")...), berlinWeek),
		c("exdate-list", "A comma list in one EXDATE.", single("exl", berlin("RRULE:FREQ=DAILY;COUNT=5", "EXDATE;TZID=Europe/Berlin:20260915T090000,20260917T090000")...), berlinWeek),
		c("exdate-several-properties", "Several EXDATE properties all apply.", single("exs", berlin("RRULE:FREQ=DAILY;COUNT=5", "EXDATE;TZID=Europe/Berlin:20260915T090000", "EXDATE:20260918T070000Z")...), berlinWeek),
		c("exdate-wrong-time-no-effect", "An EXDATE that matches no slot changes nothing.", single("exw", berlin("RRULE:FREQ=DAILY;COUNT=5", "EXDATE;TZID=Europe/Berlin:20260916T100000")...), berlinWeek),
		c("exdate-date-on-timed-series-removes-day", "EXDATE as a DATE on a timed series removes every slot starting that day in the series zone (the 16th's 09:00). RFC 5545 §3.8.5.1 allows VALUE=DATE on EXDATE without saying what it matches on a DATE-TIME series; libical (icalproperty_recurrence_is_excluded) excludes the whole date, so the author's exception holds (P7-dst; P7-v1 matched nothing).", single("exd", berlin("RRULE:FREQ=DAILY;COUNT=5", "EXDATE;VALUE=DATE:20260916")...), berlinWeek),
		c("exdate-removes-dtstart", "EXDATE can remove DTSTART itself.", single("exstart", berlin("RRULE:FREQ=DAILY;COUNT=3", "EXDATE;TZID=Europe/Berlin:20260914T090000")...), berlinWeek),
		c("exdate-count-still-counts-excluded", "An excluded slot still counts towards COUNT: COUNT=3 with one EXDATE leaves two.", single("excount", berlin("RRULE:FREQ=DAILY;COUNT=3", "EXDATE;TZID=Europe/Berlin:20260915T090000")...), berlinWeek),
		c("exdate-all-day", "EXDATE;VALUE=DATE on an all-day series.", single("exad", "DTSTART;VALUE=DATE:20260914", "DTEND;VALUE=DATE:20260915", "RRULE:FREQ=DAILY;COUNT=4", "EXDATE;VALUE=DATE:20260915"), berlinWeek),
		c("exdate-all-series-removed", "Every slot excluded: nothing.", single("exall", berlin("RRULE:FREQ=DAILY;COUNT=2", "EXDATE;TZID=Europe/Berlin:20260914T090000,20260915T090000")...), berlinWeek),
		c("exdate-unparseable", "An EXDATE that isn't a date-time fails the resource.", single("exbad", berlin("RRULE:FREQ=DAILY;COUNT=2", "EXDATE;TZID=Europe/Berlin:tomorrow")...), berlinWeek),
		c("rdate-extra-slot", "RDATE adds a slot with the master's duration.", single("rd", berlin("RRULE:FREQ=WEEKLY;COUNT=2", "RDATE;TZID=Europe/Berlin:20260916T140000")...), berlinWeek),
		c("rdate-without-rrule", "RDATE alone makes a recurring series of DTSTART plus the dates.", single("rdonly", berlin("RDATE;TZID=Europe/Berlin:20260915T090000,20260917T090000")...), berlinWeek),
		c("rdate-other-zone", "An RDATE in another zone: the recurrence ID is the slot in DTSTART's zone, the times keep DTSTART's zone label.", single("rdzone", berlin("RDATE;TZID=America/New_York:20260916T090000")...), berlinWeek),
		c("rdate-utc", "A UTC RDATE on a zoned series.", single("rdutc", berlin("RDATE:20260916T120000Z")...), berlinWeek),
		c("rdate-duplicates-rule-slot", "An RDATE equal to a rule slot doesn't double it.", single("rddup", berlin("RRULE:FREQ=DAILY;COUNT=3", "RDATE;TZID=Europe/Berlin:20260915T090000")...), berlinWeek),
		c("rdate-period-explicit-end", "RDATE;VALUE=PERIOD with an explicit end: that slot ends there.", single("rdp", berlin("RDATE;VALUE=PERIOD;TZID=Europe/Berlin:20260916T140000/20260916T170000")...), berlinWeek),
		c("rdate-period-duration", "RDATE;VALUE=PERIOD with a duration.", single("rdpd", berlin("RDATE;VALUE=PERIOD:20260916T120000Z/PT2H30M")...), berlinWeek),
		c("rdate-period-end-before-start", "A PERIOD that ends before it starts fails the resource.", single("rdpbad", berlin("RDATE;VALUE=PERIOD:20260916T120000Z/20260916T110000Z")...), berlinWeek),
		c("rdate-period-malformed", "A PERIOD without its end fails the resource.", single("rdpbad2", berlin("RDATE;VALUE=PERIOD:20260916T120000Z")...), berlinWeek),
		c("rdate-before-dtstart", "An RDATE before DTSTART is still a slot.", single("rdearly", berlin("RDATE;TZID=Europe/Berlin:20260913T090000")...), win("2026-09-12T22:00:00Z", "2026-09-19T22:00:00Z", "Europe/Berlin")),
		c("rdate-all-day", "RDATE;VALUE=DATE on an all-day event.", single("rdad", "DTSTART;VALUE=DATE:20260914", "DTEND;VALUE=DATE:20260915", "RDATE;VALUE=DATE:20260917,20260919"), berlinWeek),
		c("rdate-and-exdate-same-slot", "An RDATE that an EXDATE also names is excluded.", single("rdex", berlin("RDATE;TZID=Europe/Berlin:20260916T090000", "EXDATE;TZID=Europe/Berlin:20260916T090000")...), berlinWeek),
		c("rdate-unparseable", "An RDATE that isn't a date-time fails the resource.", single("rdbad", berlin("RDATE;TZID=Europe/Berlin:2026-09-16")...), berlinWeek),
		// RECURRENCE-ID overrides.
		c("override-moved-within-window", "An override moves one occurrence later the same week; the original slot is gone and the override keeps its raw RECURRENCE-ID.", cal(
			ev("ov", berlin("SUMMARY:Sync", "RRULE:FREQ=DAILY;COUNT=5")...),
			ev("ov", "RECURRENCE-ID;TZID=Europe/Berlin:20260915T090000", "SUMMARY:Sync (moved)", "DTSTART;TZID=Europe/Berlin:20260915T150000", "DTEND;TZID=Europe/Berlin:20260915T160000"),
		), berlinWeek),
		c("override-moved-out-of-window", "An override moved past the window hides its original slot in the window.", cal(
			ev("ovout", berlin("RRULE:FREQ=DAILY;COUNT=5")...),
			ev("ovout", "RECURRENCE-ID;TZID=Europe/Berlin:20260915T090000", "DTSTART;TZID=Europe/Berlin:20260925T090000", "DTEND;TZID=Europe/Berlin:20260925T100000"),
		), berlinWeek),
		c("override-moved-into-window", "An override of a slot before the window, moved into it, shows.", cal(
			ev("ovin", "DTSTART;TZID=Europe/Berlin:20260907T090000", "DTEND;TZID=Europe/Berlin:20260907T100000", "RRULE:FREQ=WEEKLY;COUNT=2"),
			ev("ovin", "RECURRENCE-ID;TZID=Europe/Berlin:20260907T090000", "DTSTART;TZID=Europe/Berlin:20260916T090000", "DTEND;TZID=Europe/Berlin:20260916T100000"),
		), berlinWeek),
		c("override-cancelled", "A STATUS:CANCELLED override removes its occurrence.", cal(
			ev("ovc", berlin("RRULE:FREQ=DAILY;COUNT=3")...),
			ev("ovc", "RECURRENCE-ID;TZID=Europe/Berlin:20260915T090000", "STATUS:CANCELLED", "DTSTART;TZID=Europe/Berlin:20260915T090000", "DTEND;TZID=Europe/Berlin:20260915T100000"),
		), berlinWeek),
		c("override-title-and-duration", "An override with its own title and length.", cal(
			ev("ovt", berlin("SUMMARY:Review", "RRULE:FREQ=DAILY;COUNT=3")...),
			ev("ovt", "RECURRENCE-ID;TZID=Europe/Berlin:20260916T090000", "SUMMARY:Long review", "DTSTART;TZID=Europe/Berlin:20260916T090000", "DTEND;TZID=Europe/Berlin:20260916T120000"),
		), berlinWeek),
		c("override-utc-rid-for-zoned-master", "An override whose RECURRENCE-ID is UTC still replaces the zoned slot (matched by instant); its recurrenceID stays the raw UTC value.", cal(
			ev("ovz", berlin("RRULE:FREQ=DAILY;COUNT=3")...),
			ev("ovz", "RECURRENCE-ID:20260915T070000Z", "DTSTART;TZID=Europe/Berlin:20260915T110000", "DTEND;TZID=Europe/Berlin:20260915T120000"),
		), berlinWeek),
		c("override-of-excluded-slot", "An override of a slot EXDATE removed still shows.", cal(
			ev("ovx", berlin("RRULE:FREQ=DAILY;COUNT=3", "EXDATE;TZID=Europe/Berlin:20260915T090000")...),
			ev("ovx", "RECURRENCE-ID;TZID=Europe/Berlin:20260915T090000", "DTSTART;TZID=Europe/Berlin:20260915T130000", "DTEND;TZID=Europe/Berlin:20260915T140000"),
		), berlinWeek),
		c("override-of-nonexistent-slot", "An override whose RECURRENCE-ID matches no slot still shows as itself.", cal(
			ev("ovn", berlin("RRULE:FREQ=DAILY;COUNT=3")...),
			ev("ovn", "RECURRENCE-ID;TZID=Europe/Berlin:20260915T100000", "DTSTART;TZID=Europe/Berlin:20260918T100000", "DTEND;TZID=Europe/Berlin:20260918T110000"),
		), berlinWeek),
		c("override-orphan-without-master", "An override with no master (an invitation to one occurrence) shows alone, recurring.", ev("orphan", "RECURRENCE-ID;TZID=Europe/Berlin:20260915T090000", "SUMMARY:One occurrence", "DTSTART;TZID=Europe/Berlin:20260915T090000", "DTEND;TZID=Europe/Berlin:20260915T100000"), berlinWeek),
		c("override-orphan-cancelled", "A cancelled orphan override shows nothing.", ev("orphanc", "RECURRENCE-ID;TZID=Europe/Berlin:20260915T090000", "STATUS:CANCELLED", "DTSTART;TZID=Europe/Berlin:20260915T090000", "DTEND;TZID=Europe/Berlin:20260915T100000"), berlinWeek),
		c("override-duplicate", "Two overrides of the same slot are ambiguous: the resource fails.", cal(
			ev("ovd", berlin("RRULE:FREQ=DAILY;COUNT=3")...),
			ev("ovd", "RECURRENCE-ID;TZID=Europe/Berlin:20260915T090000", "DTSTART;TZID=Europe/Berlin:20260915T100000", "DTEND;TZID=Europe/Berlin:20260915T110000"),
			ev("ovd", "RECURRENCE-ID:20260915T070000Z", "DTSTART;TZID=Europe/Berlin:20260915T120000", "DTEND;TZID=Europe/Berlin:20260915T130000"),
		), berlinWeek),
		c("override-thisandfuture-unsupported", "RANGE=THISANDFUTURE isn't supported: the resource fails with unsupported_range.", cal(
			ev("ovr", berlin("RRULE:FREQ=DAILY;COUNT=3")...),
			ev("ovr", "RECURRENCE-ID;RANGE=THISANDFUTURE;TZID=Europe/Berlin:20260915T090000", "DTSTART;TZID=Europe/Berlin:20260915T100000", "DTEND;TZID=Europe/Berlin:20260915T110000"),
		), berlinWeek),
		c("override-all-day-series", "An override of an all-day series moved by a day.", cal(
			ev("ovad", "DTSTART;VALUE=DATE:20260914", "DTEND;VALUE=DATE:20260915", "RRULE:FREQ=DAILY;COUNT=3"),
			ev("ovad", "RECURRENCE-ID;VALUE=DATE:20260915", "DTSTART;VALUE=DATE:20260918", "DTEND;VALUE=DATE:20260919"),
		), berlinWeek),
		c("override-master-cancelled", "A cancelled master hides its generated slots; a live override still shows.", cal(
			ev("ovmc", berlin("STATUS:CANCELLED", "RRULE:FREQ=DAILY;COUNT=3")...),
			ev("ovmc", "RECURRENCE-ID;TZID=Europe/Berlin:20260915T090000", "DTSTART;TZID=Europe/Berlin:20260915T090000", "DTEND;TZID=Europe/Berlin:20260915T100000"),
		), berlinWeek),
		c("override-makes-single-event-recurring", "A non-recurring master with an override is recurring, and its own slot gets a recurrence ID.", cal(
			ev("ovs", berlin()...),
			ev("ovs", "RECURRENCE-ID;TZID=Europe/Berlin:20260914T090000", "DTSTART;TZID=Europe/Berlin:20260914T110000", "DTEND;TZID=Europe/Berlin:20260914T120000"),
		), berlinWeek),
		c("override-on-dst-day", "An override on the day Berlin falls back keeps its wall time.", cal(
			ev("ovdst", "DTSTART;TZID=Europe/Berlin:20261023T090000", "DTEND;TZID=Europe/Berlin:20261023T100000", "RRULE:FREQ=DAILY;COUNT=4"),
			ev("ovdst", "RECURRENCE-ID;TZID=Europe/Berlin:20261025T090000", "DTSTART;TZID=Europe/Berlin:20261025T100000", "DTEND;TZID=Europe/Berlin:20261025T110000"),
		), win("2026-10-21T22:00:00Z", "2026-10-28T23:00:00Z", "Europe/Berlin")),
		c("override-rid-in-fold", "An override whose RECURRENCE-ID is a repeated wall time (02:30 on fall-back day) replaces the slot at its first occurrence.", cal(
			ev("ovfold", "DTSTART;TZID=Europe/Berlin:20261024T023000", "DTEND;TZID=Europe/Berlin:20261024T030000", "RRULE:FREQ=DAILY;COUNT=3"),
			ev("ovfold", "RECURRENCE-ID;TZID=Europe/Berlin:20261025T023000", "DTSTART;TZID=Europe/Berlin:20261025T120000", "DTEND;TZID=Europe/Berlin:20261025T123000"),
		), win("2026-10-21T22:00:00Z", "2026-10-28T23:00:00Z", "Europe/Berlin")),
		c("two-masters-same-uid", "Two masters with one UID are ambiguous: the resource fails.", cal(ev("dup", berlin()...), ev("dup", berlin()...)), berlinWeek),
		c("missing-uid", "An event without UID fails the resource.", []string{"BEGIN:VEVENT", "DTSTAMP:20260901T000000Z", "DTSTART;TZID=Europe/Berlin:20260914T090000", "DTEND;TZID=Europe/Berlin:20260914T100000", "END:VEVENT"}, berlinWeek),
		// DST in the series zone.
		c("berlin-daily-across-spring-forward", "A 09:00 Berlin series keeps its wall time across 29 March 2026 (23 h between the slots).", single("spring", "DTSTART;TZID=Europe/Berlin:20260327T090000", "DTEND;TZID=Europe/Berlin:20260327T100000", "RRULE:FREQ=DAILY;COUNT=4"), win("2026-03-26T23:00:00Z", "2026-04-01T22:00:00Z", "Europe/Berlin")),
		c("berlin-daily-across-fall-back", "…and across 25 October 2026 (25 h).", single("fall", "DTSTART;TZID=Europe/Berlin:20261023T090000", "DTEND;TZID=Europe/Berlin:20261023T100000", "RRULE:FREQ=DAILY;COUNT=4"), win("2026-10-21T22:00:00Z", "2026-10-28T23:00:00Z", "Europe/Berlin")),
		c("berlin-skipped-wall-time-slot", "A 02:30 series on the spring-forward day: 02:30 doesn't exist and is read with the offset before the gap (03:30 CEST, RFC 5545 §3.3.5).", single("gap", "DTSTART;TZID=Europe/Berlin:20260327T023000", "DTEND;TZID=Europe/Berlin:20260327T030000", "RRULE:FREQ=DAILY;COUNT=4"), win("2026-03-26T23:00:00Z", "2026-04-01T22:00:00Z", "Europe/Berlin")),
		c("berlin-repeated-wall-time-slot", "A 02:30 series on the fall-back day: the repeated wall time is its first occurrence (+02:00), as calendar-time-v1 reads a fold.", single("fold", "DTSTART;TZID=Europe/Berlin:20261023T023000", "DTEND;TZID=Europe/Berlin:20261023T030000", "RRULE:FREQ=DAILY;COUNT=4"), win("2026-10-21T22:00:00Z", "2026-10-28T23:00:00Z", "Europe/Berlin")),
		c("berlin-dtstart-in-fold", "A DTSTART at a repeated wall time is its first occurrence.", single("foldstart", "DTSTART;TZID=Europe/Berlin:20261025T023000", "DTEND;TZID=Europe/Berlin:20261025T033000", "RRULE:FREQ=WEEKLY;COUNT=2"), win("2026-10-21T22:00:00Z", "2026-11-04T23:00:00Z", "Europe/Berlin")),
		c("berlin-dtstart-in-gap", "DTSTART at the skipped 02:15 reads with the offset before the gap (03:15 CEST), the instant DTEND's 03:15 names: a zero-length event. The rule repeats the written 02:15, so the next week's is at 02:15 (P7-dst review; was 03:15).", single("gapstart", "DTSTART;TZID=Europe/Berlin:20260329T021500", "DTEND;TZID=Europe/Berlin:20260329T031500", "RRULE:FREQ=WEEKLY;COUNT=2"), win("2026-03-26T23:00:00Z", "2026-04-08T22:00:00Z", "Europe/Berlin")),
		c("berlin-exdate-in-fold", "An EXDATE at a repeated wall time removes the slot (both read the first occurrence).", single("foldex", "DTSTART;TZID=Europe/Berlin:20261023T023000", "DTEND;TZID=Europe/Berlin:20261023T030000", "RRULE:FREQ=DAILY;COUNT=4", "EXDATE;TZID=Europe/Berlin:20261025T023000"), win("2026-10-21T22:00:00Z", "2026-10-28T23:00:00Z", "Europe/Berlin")),
		c("berlin-hourly-across-fall-back", "FREQ=HOURLY across the fall-back night: the hours are wall-clock hours, and the repeated 02:00 is one slot (its first occurrence), so COUNT=5 ends at 04:00.", single("hfall", "DTSTART;TZID=Europe/Berlin:20261025T000000", "DTEND;TZID=Europe/Berlin:20261025T003000", "RRULE:FREQ=HOURLY;COUNT=5"), win("2026-10-24T22:00:00Z", "2026-10-25T23:00:00Z", "Europe/Berlin")),
		c("berlin-hourly-across-spring-forward", "FREQ=HOURLY across the spring-forward night: the skipped 02:00 reads as 03:00 and merges with it, so COUNT=5 gives four events. RFC 5545 §3.3.10 computes instances as local times and reads a nonexistent one as §3.3.5 does (the offset before the gap: 03:00 CEST), and §3.8.5.3 counts duplicate instances once; kept at P7-dst (RFC 8984 doesn't say otherwise; libical's ICU build steps elapsed hours instead).", single("hspring", "DTSTART;TZID=Europe/Berlin:20260329T000000", "DTEND;TZID=Europe/Berlin:20260329T003000", "RRULE:FREQ=HOURLY;COUNT=5"), win("2026-03-28T23:00:00Z", "2026-03-29T22:00:00Z", "Europe/Berlin")),
		c("berlin-duration-p1d-across-dst", "DURATION:P1D is a nominal day: across fall-back it spans 25 hours, ending at the same wall time.", single("p1d", "DTSTART;TZID=Europe/Berlin:20261024T120000", "DURATION:P1D", "RRULE:FREQ=DAILY;COUNT=2"), win("2026-10-21T22:00:00Z", "2026-10-28T23:00:00Z", "Europe/Berlin")),
		c("berlin-duration-pt24h-across-dst", "DURATION:PT24H is exact: across fall-back it ends an hour earlier on the wall.", single("pt24h", "DTSTART;TZID=Europe/Berlin:20261024T120000", "DURATION:PT24H", "RRULE:FREQ=DAILY;COUNT=2"), win("2026-10-21T22:00:00Z", "2026-10-28T23:00:00Z", "Europe/Berlin")),
		c("berlin-dtend-across-dst", "A DTEND-based length is exact too: a 24-hour event from 12:00 on 24 October ends at 11:00 on the 25th.", single("dtend24", "DTSTART;TZID=Europe/Berlin:20261024T120000", "DTEND;TZID=Europe/Berlin:20261025T110000", "RRULE:FREQ=DAILY;COUNT=2"), win("2026-10-21T22:00:00Z", "2026-10-28T23:00:00Z", "Europe/Berlin")),
		c("new-york-weekly-across-spring-forward", "A New York weekly series keeps 09:00 across 8 March 2026.", single("nyspring", "DTSTART;TZID=America/New_York:20260302T090000", "DTEND;TZID=America/New_York:20260302T100000", "RRULE:FREQ=WEEKLY;COUNT=3"), win("2026-03-01T05:00:00Z", "2026-03-20T04:00:00Z", "America/New_York")),
		c("new-york-repeated-wall-time", "A 01:30 New York series across 1 November 2026: the repeated 01:30 is its first occurrence (-04:00).", single("nyfold", "DTSTART;TZID=America/New_York:20261031T013000", "DTEND;TZID=America/New_York:20261031T020000", "RRULE:FREQ=DAILY;COUNT=3"), win("2026-10-30T04:00:00Z", "2026-11-04T05:00:00Z", "America/New_York")),
		gapPinned(c("new-york-skipped-wall-time", "A 02:30 New York series across 8 March 2026: 02:30 doesn't exist and is read with the offset before the gap (03:30 EDT), as Berlin's and Lord Howe's are.", single("nygap", "DTSTART;TZID=America/New_York:20260307T023000", "DTEND;TZID=America/New_York:20260307T030000", "RRULE:FREQ=DAILY;COUNT=3"), win("2026-03-06T05:00:00Z", "2026-03-11T04:00:00Z", "America/New_York")),
			timed("nygap", "America/New_York", "20260307T023000", "2026-03-07T02:30:00-05:00", "2026-03-07T03:00:00-05:00"),
			timed("nygap", "America/New_York", "20260308T033000", "2026-03-08T03:30:00-04:00", "2026-03-08T04:00:00-04:00"),
			timed("nygap", "America/New_York", "20260309T023000", "2026-03-09T02:30:00-04:00", "2026-03-09T03:00:00-04:00")),
		c("lord-howe-half-hour-gap", "Lord Howe springs forward 30 minutes (02:00→02:30 on 4 October 2026): a 02:15 slot moves to 02:45.", single("lhgap", "DTSTART;TZID=Australia/Lord_Howe:20261003T021500", "DTEND;TZID=Australia/Lord_Howe:20261003T024500", "RRULE:FREQ=DAILY;COUNT=3"), win("2026-10-02T13:30:00Z", "2026-10-07T13:00:00Z", "Australia/Lord_Howe")),
		c("lord-howe-half-hour-fold", "Lord Howe falls back 30 minutes (02:00→01:30 on 5 April 2026): a 01:45 slot is its first occurrence (+11:00).", single("lhfold", "DTSTART;TZID=Australia/Lord_Howe:20260404T014500", "DTEND;TZID=Australia/Lord_Howe:20260404T020000", "RRULE:FREQ=DAILY;COUNT=3"), win("2026-04-03T13:00:00Z", "2026-04-07T13:30:00Z", "Australia/Lord_Howe")),
		c("utc-series-viewed-in-berlin-across-dst", "A UTC series doesn't move across Berlin's DST change; its times stay UTC.", single("utcs", "DTSTART:20261023T080000Z", "DTEND:20261023T090000Z", "RRULE:FREQ=DAILY;COUNT=4"), win("2026-10-21T22:00:00Z", "2026-10-28T23:00:00Z", "Europe/Berlin")),
		c("berlin-series-viewed-in-new-york", "A Berlin series viewed in New York keeps its Europe/Berlin label; the window is New York's.", single("bny", berlin("RRULE:FREQ=DAILY;COUNT=3")...), win("2026-09-14T04:00:00Z", "2026-09-21T04:00:00Z", "America/New_York")),
		c("etc-gmt-plus-5-series", "Etc/GMT+5 (UTC−5, no DST) is a valid series zone.", single("gmt5", "DTSTART;TZID=Etc/GMT+5:20260914T090000", "DTEND;TZID=Etc/GMT+5:20260914T100000", "RRULE:FREQ=DAILY;COUNT=2"), berlinWeek),
		gapPinned(c("santiago-series-across-midnight-gap", "America/Santiago springs forward at midnight (6 September 2026): a 00:30 series is at 01:30 that day (the offset before the gap), not lost.", single("scl", "DTSTART;TZID=America/Santiago:20260905T003000", "DTEND;TZID=America/Santiago:20260905T010000", "RRULE:FREQ=DAILY;COUNT=3"), win("2026-09-05T00:00:00Z", "2026-09-09T00:00:00Z", "America/Santiago")),
			timed("scl", "America/Santiago", "20260905T003000", "2026-09-05T00:30:00-04:00", "2026-09-05T01:00:00-04:00"),
			timed("scl", "America/Santiago", "20260906T013000", "2026-09-06T01:30:00-03:00", "2026-09-06T02:00:00-03:00"),
			timed("scl", "America/Santiago", "20260907T003000", "2026-09-07T00:30:00-03:00", "2026-09-07T01:00:00-03:00")),
		gapPinned(c("new-york-series-starting-in-gap", "DTSTART is New York's skipped 02:30 on 8 March 2026: that day it is 03:30 EDT, and the rule repeats the written 02:30 on the days that have one (not 03:30). DTEND's 03:15 falls before the moved start, so the event keeps the 45 minutes its wall clocks give rather than being refused.", single("nygapstart", "DTSTART;TZID=America/New_York:20260308T023000", "DTEND;TZID=America/New_York:20260308T031500", "RRULE:FREQ=DAILY;COUNT=3"), win("2026-03-07T05:00:00Z", "2026-03-11T04:00:00Z", "America/New_York")),
			timed("nygapstart", "America/New_York", "20260308T033000", "2026-03-08T03:30:00-04:00", "2026-03-08T04:15:00-04:00"),
			timed("nygapstart", "America/New_York", "20260309T023000", "2026-03-09T02:30:00-04:00", "2026-03-09T03:15:00-04:00"),
			timed("nygapstart", "America/New_York", "20260310T023000", "2026-03-10T02:30:00-04:00", "2026-03-10T03:15:00-04:00")),
		gapPinned(c("santiago-weekly-starting-at-skipped-midnight", "DTSTART is Santiago's skipped midnight on 6 September 2026: that day it is 01:00, and the weekly rule keeps the written 00:00 afterwards.", single("sclgapstart", "DTSTART;TZID=America/Santiago:20260906T000000", "DURATION:PT1H", "RRULE:FREQ=WEEKLY;COUNT=3"), win("2026-09-05T00:00:00Z", "2026-09-30T00:00:00Z", "America/Santiago")),
			timed("sclgapstart", "America/Santiago", "20260906T010000", "2026-09-06T01:00:00-03:00", "2026-09-06T02:00:00-03:00"),
			timed("sclgapstart", "America/Santiago", "20260913T000000", "2026-09-13T00:00:00-03:00", "2026-09-13T01:00:00-03:00"),
			timed("sclgapstart", "America/Santiago", "20260920T000000", "2026-09-20T00:00:00-03:00", "2026-09-20T01:00:00-03:00")),
		c("all-day-series-starting-on-midnight-gap-day", "An all-day series starting on Santiago's gap day (6 September 2026, which starts at 01:00) keeps whole days afterwards: a DATE EXDATE removes the 7th and a DATE RECURRENCE-ID replaces the 8th.", []string{"BEGIN:VEVENT", "UID:adgapstart", "DTSTART;VALUE=DATE:20260906", "DTEND;VALUE=DATE:20260907", "RRULE:FREQ=DAILY;COUNT=4", "EXDATE;VALUE=DATE:20260907", "END:VEVENT", "BEGIN:VEVENT", "UID:adgapstart", "RECURRENCE-ID;VALUE=DATE:20260908", "DTSTART;VALUE=DATE:20260908", "SUMMARY:moved", "END:VEVENT"}, win("2026-09-05T00:00:00Z", "2026-09-30T00:00:00Z", "America/Santiago")),
		// All-day series.
		c("all-day-daily", "An all-day daily series: dates labelled with the view zone, recurrence IDs as dates.", single("ad", "DTSTART;VALUE=DATE:20260914", "DTEND;VALUE=DATE:20260915", "SUMMARY:Holiday", "RRULE:FREQ=DAILY;COUNT=3"), berlinWeek),
		c("all-day-view-zone-new-york", "The same series viewed in New York: same dates, New York's label (decision 11: view-zone days).", single("ad", "DTSTART;VALUE=DATE:20260914", "DTEND;VALUE=DATE:20260915", "SUMMARY:Holiday", "RRULE:FREQ=DAILY;COUNT=3"), win("2026-09-14T04:00:00Z", "2026-09-21T04:00:00Z", "America/New_York")),
		c("all-day-weekly-multi-day", "A weekly three-day all-day series.", single("ad3", "DTSTART;VALUE=DATE:20260914", "DTEND;VALUE=DATE:20260917", "RRULE:FREQ=WEEKLY;COUNT=3"), month("2026-09-13T22:00:00Z", "2026-10-13T22:00:00Z", "Europe/Berlin")),
		c("all-day-no-dtend", "An all-day series without DTEND lasts one day.", single("adnoend", "DTSTART;VALUE=DATE:20260914", "RRULE:FREQ=DAILY;COUNT=2"), berlinWeek),
		c("all-day-duration-p2d", "An all-day series with DURATION:P2D.", single("adp2d", "DTSTART;VALUE=DATE:20260914", "DURATION:P2D", "RRULE:FREQ=WEEKLY;COUNT=2"), month("2026-09-13T22:00:00Z", "2026-09-27T22:00:00Z", "Europe/Berlin")),
		c("all-day-date-without-value-param", "An 8-digit DTSTART without VALUE=DATE is a date.", single("adbare", "DTSTART:20260914", "DTEND:20260915", "RRULE:FREQ=DAILY;COUNT=2"), berlinWeek),
		c("all-day-spanning-window-start", "An all-day event that started before the window and ends inside it shows.", single("adspan", "DTSTART;VALUE=DATE:20260912", "DTEND;VALUE=DATE:20260916", "RRULE:FREQ=WEEKLY;COUNT=2"), berlinWeek),
		c("all-day-dtend-type-mismatch", "A date DTSTART with a date-time DTEND fails the resource.", single("admix", "DTSTART;VALUE=DATE:20260914", "DTEND;TZID=Europe/Berlin:20260915T000000", "RRULE:FREQ=DAILY;COUNT=2"), berlinWeek),
		c("all-day-yearly-feb29", "A yearly all-day 29 February meets only leap years.", single("adleap", "DTSTART;VALUE=DATE:20240229", "DTEND;VALUE=DATE:20240301", "RRULE:FREQ=YEARLY"), month("2028-02-14T23:00:00Z", "2028-03-14T23:00:00Z", "Europe/Berlin")),
		gapPinned(c("all-day-midnight-gap-zone", "An all-day series viewed in America/Santiago across its midnight spring-forward (6 September 2026): every day is there, one day long (decision 11's view-zone days; calendar-time-v1 all-day-midnight-gap starts that day at 01:00).", single("adscl", "DTSTART;VALUE=DATE:20260904", "DTEND;VALUE=DATE:20260905", "RRULE:FREQ=DAILY;COUNT=4"), win("2026-09-04T04:00:00Z", "2026-09-09T04:00:00Z", "America/Santiago")),
			allDay("adscl", "America/Santiago", "2026-09-04", "2026-09-05"),
			allDay("adscl", "America/Santiago", "2026-09-05", "2026-09-06"),
			allDay("adscl", "America/Santiago", "2026-09-06", "2026-09-07"),
			allDay("adscl", "America/Santiago", "2026-09-07", "2026-09-08")),
		c("all-day-across-berlin-dst", "An all-day series across Berlin's fall-back: one date per day.", single("addst", "DTSTART;VALUE=DATE:20261024", "DTEND;VALUE=DATE:20261025", "RRULE:FREQ=DAILY;COUNT=3"), win("2026-10-21T22:00:00Z", "2026-10-28T23:00:00Z", "Europe/Berlin")),
		c("all-day-monthly-last-day", "A monthly all-day series on the last day (BYMONTHDAY=-1).", single("adlast", "DTSTART;VALUE=DATE:20260131", "DTEND;VALUE=DATE:20260201", "RRULE:FREQ=MONTHLY;BYMONTHDAY=-1"), month("2026-08-31T22:00:00Z", "2026-09-30T22:00:00Z", "Europe/Berlin")),
		// Floating series.
		c("floating-series-berlin", "A floating series is read in the view zone and stays floating (no offset, no zone).", single("fl", "DTSTART:20260914T090000", "DTEND:20260914T100000", "RRULE:FREQ=DAILY;COUNT=3"), berlinWeek),
		c("floating-series-window-membership-follows-view", "A floating 23:30 slot on 20 September is inside a Berlin week that ends at 21 September 00:00 Berlin…", single("fledge", "DTSTART:20260920T233000", "DTEND:20260920T234500"), berlinWeek),
		c("floating-series-window-membership-other-view", "…and outside the same instants' window viewed in New York, where 23:30 is 03:30Z the next day, after the end.", single("fledge", "DTSTART:20260920T233000", "DTEND:20260920T234500"), win("2026-09-13T22:00:00Z", "2026-09-20T22:00:00Z", "America/New_York")),
		c("floating-series-in-view-gap", "A floating 02:30 series viewed in Berlin on the spring-forward day.", single("flgap", "DTSTART:20260328T023000", "DTEND:20260328T030000", "RRULE:FREQ=DAILY;COUNT=3"), win("2026-03-26T23:00:00Z", "2026-04-01T22:00:00Z", "Europe/Berlin")),
		c("floating-exdate", "A floating EXDATE removes a floating slot.", single("flex", "DTSTART:20260914T090000", "DTEND:20260914T100000", "RRULE:FREQ=DAILY;COUNT=3", "EXDATE:20260915T090000"), berlinWeek),
		// Time zones.
		c("vtimezone-custom-tzid", "A non-IANA TZID with its VTIMEZONE (Outlook style) resolves through the VTIMEZONE; times are shown in the view zone, since only canonical zones are emitted.", cal(berlinVTimezone("W. Europe Standard Time"), ev("win", "DTSTART;TZID=W. Europe Standard Time:20260914T090000", "DTEND;TZID=W. Europe Standard Time:20260914T100000", "RRULE:FREQ=DAILY;COUNT=2")), win("2026-09-14T04:00:00Z", "2026-09-21T04:00:00Z", "America/New_York")),
		c("vtimezone-custom-tzid-across-dst", "The custom VTIMEZONE's rules carry the series across Berlin's fall-back.", cal(berlinVTimezone("W. Europe Standard Time"), ev("windst", "DTSTART;TZID=W. Europe Standard Time:20261024T090000", "DTEND;TZID=W. Europe Standard Time:20261024T100000", "RRULE:FREQ=DAILY;COUNT=2")), win("2026-10-21T22:00:00Z", "2026-10-28T23:00:00Z", "Europe/Berlin")),
		c("vtimezone-iana-name-system-rules-win", "A VTIMEZONE named Europe/Berlin with wrong offsets: the system's IANA rules win.", cal([]string{"BEGIN:VTIMEZONE", "TZID:Europe/Berlin", "BEGIN:STANDARD", "TZOFFSETFROM:+0500", "TZOFFSETTO:+0500", "DTSTART:19700101T000000", "END:STANDARD", "END:VTIMEZONE"}, ev("sys", berlin("RRULE:FREQ=DAILY;COUNT=2")...)), berlinWeek),
		c("vtimezone-fixed-offset", "A VTIMEZONE with one STANDARD observance (fixed +0530).", cal([]string{"BEGIN:VTIMEZONE", "TZID:Custom India", "BEGIN:STANDARD", "TZOFFSETFROM:+0530", "TZOFFSETTO:+0530", "DTSTART:19700101T000000", "END:STANDARD", "END:VTIMEZONE"}, ev("india", "DTSTART;TZID=Custom India:20260914T090000", "DTEND;TZID=Custom India:20260914T100000", "RRULE:FREQ=DAILY;COUNT=2")), win("2026-09-13T18:30:00Z", "2026-09-20T18:30:00Z", "Asia/Kolkata")),
		c("vtimezone-malformed-offset", "A VTIMEZONE with an unreadable offset leaves the TZID unresolved: the resource fails.", cal([]string{"BEGIN:VTIMEZONE", "TZID:Broken Zone", "BEGIN:STANDARD", "TZOFFSETFROM:+1", "TZOFFSETTO:+1", "DTSTART:19700101T000000", "END:STANDARD", "END:VTIMEZONE"}, ev("broken", "DTSTART;TZID=Broken Zone:20260914T090000", "DTEND;TZID=Broken Zone:20260914T100000")), berlinWeek),
		c("vtimezone-outlook-1601-single", "An Outlook event: a Windows TZID whose VTIMEZONE observances start in 1601 (CAL-2) resolves within the budget; Berlin summer time in September.", cal(outlookVTimezone(), ev("outlook1", "DTSTART;TZID=W. Europe Standard Time:20260915T090000", "DTEND;TZID=W. Europe Standard Time:20260915T100000")), berlinWeek),
		c("vtimezone-outlook-1601-series-from-2019", "An Outlook weekly series since 2019 in the 1601 VTIMEZONE, across Berlin's fall-back: 09:00 local on either side.", cal(outlookVTimezone(), ev("outlook2", "DTSTART;TZID=W. Europe Standard Time:20190107T090000", "DTEND;TZID=W. Europe Standard Time:20190107T100000", "RRULE:FREQ=WEEKLY;BYDAY=MO,FR")), win("2026-10-21T22:00:00Z", "2026-10-28T23:00:00Z", "Europe/Berlin")),
		c("vtimezone-outlook-1601-occurrence", "An Outlook update for one occurrence (RECURRENCE-ID in the 1601 VTIMEZONE, no master): the moved occurrence alone.", cal(outlookVTimezone(), ev("outlook3", "RECURRENCE-ID;TZID=W. Europe Standard Time:20260916T090000", "DTSTART;TZID=W. Europe Standard Time:20260916T140000", "DTEND;TZID=W. Europe Standard Time:20260916T150000")), berlinWeek),
		c("vtimezone-outlook-1601-winter", "The 1601 VTIMEZONE in winter (standard time, +01:00), viewed from New York.", cal(outlookVTimezone(), ev("outlook4", "DTSTART;TZID=W. Europe Standard Time:20261201T090000", "DTEND;TZID=W. Europe Standard Time:20261201T100000")), win("2026-11-29T05:00:00Z", "2026-12-06T05:00:00Z", "America/New_York")),
		c("vtimezone-observance-byday-ordinal-over-month", "A VTIMEZONE observance RRULE with BYDAY=10FR (CAL-1, which panicked inside rrule-go) is refused: the resource fails.", cal(hostileVTimezone("FREQ=MONTHLY;BYDAY=10FR"), ev("evil1", "DTSTART;TZID=Evil:20260916T090000", "DTEND;TZID=Evil:20260916T100000")), berlinWeek),
		c("vtimezone-observance-byday-negative-ordinal-over-month", "A VTIMEZONE observance RRULE with BYDAY=-10FR is refused: the resource fails.", cal(hostileVTimezone("FREQ=MONTHLY;BYDAY=-10FR"), ev("evil2", "DTSTART;TZID=Evil:20260916T090000", "DTEND;TZID=Evil:20260916T100000")), berlinWeek),
		c("unknown-tzid-without-vtimezone", "An unknown TZID with no VTIMEZONE fails the resource (unresolved_timezone).", single("unk", "DTSTART;TZID=Mars/Olympus_Mons:20260914T090000", "DTEND;TZID=Mars/Olympus_Mons:20260914T100000", "RRULE:FREQ=DAILY;COUNT=2"), berlinWeek),
		c("unknown-tzid-in-exdate", "An unknown TZID on an EXDATE alone also fails the resource.", single("unkex", berlin("RRULE:FREQ=DAILY;COUNT=2", "EXDATE;TZID=Mars/Olympus_Mons:20260915T090000")...), berlinWeek),
		c("unknown-tzid-in-override", "An unknown TZID on an override's RECURRENCE-ID fails the resource.", cal(
			ev("unkov", berlin("RRULE:FREQ=DAILY;COUNT=2")...),
			ev("unkov", "RECURRENCE-ID;TZID=Mars/Olympus_Mons:20260915T090000", "DTSTART;TZID=Europe/Berlin:20260915T100000", "DTEND;TZID=Europe/Berlin:20260915T110000"),
		), berlinWeek),
		c("backward-link-zone-kept", "A backward-link IANA name in its exact case (US/Eastern) is canonical and keeps its label.", single("link", "DTSTART;TZID=US/Eastern:20260914T090000", "DTEND;TZID=US/Eastern:20260914T100000", "RRULE:FREQ=DAILY;COUNT=2"), berlinWeek),
		c("tzid-utc", "TZID=UTC is the UTC zone with a UTC label and a local-form recurrence ID.", single("tzutc", "DTSTART;TZID=UTC:20260914T090000", "DTEND;TZID=UTC:20260914T100000", "RRULE:FREQ=DAILY;COUNT=2"), berlinWeek),
		func() projectCase {
			pc := c("miscased-tzid-with-vtimezone", "A miscased TZID (europe/berlin) carrying a VTIMEZONE with Berlin's rules: shown in the view zone at the same instant. On a case-sensitive host it resolves through the VTIMEZONE; on a case-insensitive one (macOS) time.LoadLocation resolves it, and the projection emits only canonical zones (calendar.EmittedTimeZone), so the view zone either way.", cal(berlinVTimezone("europe/berlin"), ev("miscase", "DTSTART;TZID=europe/berlin:20260914T090000", "DTEND;TZID=europe/berlin:20260914T100000", "RRULE:FREQ=DAILY;COUNT=2")), win("2026-09-14T04:00:00Z", "2026-09-21T04:00:00Z", "America/New_York"))
			pc.intended = &projectExpect{Events: []projectedEvent{
				timed("miscase", "America/New_York", "20260914T090000", "2026-09-14T03:00:00-04:00", "2026-09-14T04:00:00-04:00"),
				timed("miscase", "America/New_York", "20260915T090000", "2026-09-15T03:00:00-04:00", "2026-09-15T04:00:00-04:00"),
			}}
			return pc
		}(),
		// The window.
		c("window-cuts-series-start", "An occurrence that started before the window and ends inside it shows.", single("cut", "DTSTART;TZID=Europe/Berlin:20260913T230000", "DTEND;TZID=Europe/Berlin:20260914T010000", "RRULE:FREQ=DAILY;COUNT=2"), berlinWeek),
		c("window-end-exclusive", "An occurrence starting exactly at the window end is outside.", single("endx", "DTSTART;TZID=Europe/Berlin:20260921T000000", "DTEND;TZID=Europe/Berlin:20260921T010000"), berlinWeek),
		c("window-start-exclusive-for-ending-events", "An occurrence ending exactly at the window start is outside.", single("startx", "DTSTART;TZID=Europe/Berlin:20260913T230000", "DTEND;TZID=Europe/Berlin:20260914T000000"), berlinWeek),
		c("window-zero-length-event-at-start", "A zero-length event (no DTEND) at the window start doesn't end after it: outside.", single("zero", "DTSTART;TZID=Europe/Berlin:20260914T000000"), berlinWeek),
		c("window-zero-length-event-inside", "A zero-length event inside the window shows: its end is after the window start.", single("zero2", "DTSTART;TZID=Europe/Berlin:20260915T120000"), berlinWeek),
		c("window-exactly-31-days", "A window of exactly 31 days is accepted.", single("w31", berlin("RRULE:FREQ=WEEKLY")...), win("2026-09-13T22:00:00Z", "2026-10-14T22:00:00Z", "Europe/Berlin")),
		c("window-31-days-plus-a-second", "A window one second over 31 days is refused.", single("w31x", berlin("RRULE:FREQ=WEEKLY")...), win("2026-09-13T22:00:00Z", "2026-10-14T22:00:01Z", "Europe/Berlin")),
		c("window-31-days-across-dst-in-view-zone", "31 days are counted in the view zone: across Berlin's fall-back that is 31 days and an hour of instants, accepted.", single("w31dst", berlin("RRULE:FREQ=WEEKLY")...), win("2026-10-09T22:00:00Z", "2026-11-09T23:00:00Z", "Europe/Berlin")),
		c("window-31-days-across-dst-utc-view", "The same instants viewed in UTC are over 31 days: refused.", single("w31dst", berlin("RRULE:FREQ=WEEKLY")...), win("2026-10-09T22:00:00Z", "2026-11-09T23:00:00Z", "UTC")),
		c("window-end-before-start", "A window whose end isn't after its start is refused.", single("wrev", berlin()...), win("2026-09-20T22:00:00Z", "2026-09-13T22:00:00Z", "Europe/Berlin")),
		c("window-missing-timezone", "A window without a view zone is refused.", single("wnz", berlin()...), win("2026-09-13T22:00:00Z", "2026-09-20T22:00:00Z", "")),
		c("window-local-timezone", "The view zone Local is refused (not canonical).", single("wlocal", berlin()...), win("2026-09-13T22:00:00Z", "2026-09-20T22:00:00Z", "Local")),
		c("window-miscased-timezone", "A miscased view zone is refused.", single("wcase", berlin()...), win("2026-09-13T22:00:00Z", "2026-09-20T22:00:00Z", "europe/berlin")),
		c("window-offset-timezone", "UTC+1 isn't an IANA zone: refused.", single("woff", berlin()...), win("2026-09-13T22:00:00Z", "2026-09-20T22:00:00Z", "UTC+1")),
		// Long and unbounded series, and the budgets.
		c("long-daily-series-from-2000", "An unbounded daily series from 2000 shows only the window's slots.", single("long", "DTSTART;TZID=Europe/Berlin:20000103T090000", "DTEND;TZID=Europe/Berlin:20000103T100000", "RRULE:FREQ=DAILY"), berlinWeek),
		c("infinite-weekly-series-from-1990", "An unbounded weekly series from 1990.", single("w1990", "DTSTART;TZID=Europe/Berlin:19900101T090000", "DTEND;TZID=Europe/Berlin:19900101T100000", "RRULE:FREQ=WEEKLY;BYDAY=MO,TH"), berlinWeek),
		c("infinite-yearly-series-from-1970", "An unbounded yearly series from 1970 (birthday).", single("bday", "DTSTART;VALUE=DATE:19700916", "DTEND;VALUE=DATE:19700917", "RRULE:FREQ=YEARLY"), berlinWeek),
		c("series-starting-after-window", "A series that starts after the window shows nothing.", single("future", "DTSTART;TZID=Europe/Berlin:20261001T090000", "DTEND;TZID=Europe/Berlin:20261001T100000", "RRULE:FREQ=DAILY"), berlinWeek),
		c("hourly-for-a-full-window", "FREQ=HOURLY over a 31-day window: 744 events, summarised.", single("hours31", "DTSTART;TZID=UTC:20260901T000000", "DTEND;TZID=UTC:20260901T003000", "RRULE:FREQ=HOURLY"), win("2026-09-01T00:00:00Z", "2026-10-02T00:00:00Z", "UTC")),
		c("minutely-interval-5-full-window", "Every 5 minutes for 31 days: 8928 events, under the 10,000 cap.", single("m5", "DTSTART:20260901T000000Z", "DTEND:20260901T000100Z", "RRULE:FREQ=MINUTELY;INTERVAL=5"), win("2026-09-01T00:00:00Z", "2026-10-02T00:00:00Z", "UTC")),
		c("event-cap-exactly-10000", "COUNT=10000 minutely events in the window: exactly the cap, accepted.", single("cap", "DTSTART:20260901T000000Z", "DTEND:20260901T000030Z", "RRULE:FREQ=MINUTELY;COUNT=10000"), win("2026-09-01T00:00:00Z", "2026-10-01T00:00:00Z", "UTC")),
		c("event-cap-10001", "COUNT=10001: one over the 10,000-event cap, the resource fails (recurrence_limit).", single("capx", "DTSTART:20260901T000000Z", "DTEND:20260901T000030Z", "RRULE:FREQ=MINUTELY;COUNT=10001"), win("2026-09-01T00:00:00Z", "2026-10-01T00:00:00Z", "UTC")),
		c("event-cap-counts-only-window-events", "Slots outside the window don't count towards the cap: a COUNT=20000 minutely series cut by a one-day window.", single("capcut", "DTSTART:20260901T000000Z", "DTEND:20260901T000030Z", "RRULE:FREQ=MINUTELY;COUNT=20000"), win("2026-09-14T00:00:00Z", "2026-09-14T01:00:00Z", "UTC")),
		c("minutely-series-from-years-ago-over-budget", "An unbounded minutely series from 2020 needs over 100,000 expansion steps to reach the window: the resource fails (recurrence_limit), whatever the window.", single("budget", "DTSTART:20200101T000000Z", "DTEND:20200101T000100Z", "RRULE:FREQ=MINUTELY"), berlinWeek),
		c("byhour-cartesian-over-budget", "A daily series with 24 BYHOURs since 2000: 24 combinations a day for 26 years are over the step budget.", single("cart", "DTSTART;TZID=Europe/Berlin:20000103T000000", "DTEND;TZID=Europe/Berlin:20000103T003000", "RRULE:FREQ=DAILY;BYHOUR=0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23"), berlinWeek),
		c("yearly-byday-from-2000-within-budget", "A yearly rule with day filters since 2000 stays within the budget (366 candidates a year).", single("ybud", "DTSTART;TZID=Europe/Berlin:20000918T090000", "DTEND;TZID=Europe/Berlin:20000918T100000", "RRULE:FREQ=YEARLY;BYMONTH=9;BYDAY=3MO"), month("2026-08-31T22:00:00Z", "2026-09-30T22:00:00Z", "Europe/Berlin")),
		// Refusals.
		c("rrule-unknown-freq", "An unknown FREQ fails the resource.", single("badfreq", berlin("RRULE:FREQ=FORTNIGHTLY")...), berlinWeek),
		c("rrule-bad-byday", "An unreadable BYDAY fails the resource.", single("badbyday", berlin("RRULE:FREQ=WEEKLY;BYDAY=XX")...), berlinWeek),
		c("rrule-monthly-byday-ordinal-over-5", "FREQ=MONTHLY;BYDAY=10FR: a month has at most five of a weekday (RFC 5545 §3.3.10); refused before rrule-go, which panicked on it (CAL-1).", single("ord10", berlin("RRULE:FREQ=MONTHLY;BYDAY=10FR")...), berlinWeek),
		c("rrule-monthly-byday-negative-ordinal-over-5", "FREQ=MONTHLY;BYDAY=-10FR is refused (CAL-1).", single("ordm10", berlin("RRULE:FREQ=MONTHLY;BYDAY=-10FR")...), berlinWeek),
		c("rrule-monthly-byday-ordinal-6", "FREQ=MONTHLY;BYDAY=6MO, one past a month's bound, is refused.", single("ord6", berlin("RRULE:FREQ=MONTHLY;BYDAY=6MO")...), berlinWeek),
		c("rrule-monthly-byday-ordinal-5-accepted", "FREQ=MONTHLY;BYDAY=-5WE (the fifth-last Wednesday) is in bounds: September 2026 has five, the 2nd is its fifth-last.", single("ord5", "DTSTART;TZID=Europe/Berlin:20260902T090000", "DTEND;TZID=Europe/Berlin:20260902T100000", "RRULE:FREQ=MONTHLY;BYDAY=-5WE"), month("2026-08-31T22:00:00Z", "2026-09-30T22:00:00Z", "Europe/Berlin")),
		c("rrule-yearly-bymonth-byday-ordinal-over-5", "FREQ=YEARLY;BYMONTH=3;BYDAY=6SU: inside a month the bound is 5, refused.", single("yord6", berlin("RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=6SU")...), berlinWeek),
		c("rrule-yearly-bymonth-byday-negative-ordinal-over-5", "FREQ=YEARLY;BYMONTH=10;BYDAY=-10SU is refused.", single("yordm10", berlin("RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-10SU")...), berlinWeek),
		c("rrule-yearly-byday-ordinal-37-accepted", "FREQ=YEARLY;BYDAY=37MO without BYMONTH counts in the year (bound 53): 14 September 2026 is 2026's 37th Monday.", single("yord37", "DTSTART;TZID=Europe/Berlin:20250915T090000", "DTEND;TZID=Europe/Berlin:20250915T100000", "RRULE:FREQ=YEARLY;BYDAY=37MO"), berlinWeek),
		c("rrule-yearly-byday-ordinal-54", "FREQ=YEARLY;BYDAY=54MO is past a year's 53 and refused.", single("yord54", berlin("RRULE:FREQ=YEARLY;BYDAY=54MO")...), berlinWeek),
		c("rrule-yearly-byweekno-byday-ordinal", "An ordinal BYDAY with FREQ=YEARLY;BYWEEKNO is forbidden (RFC 5545 §3.3.10) and refused.", single("ywno", berlin("RRULE:FREQ=YEARLY;BYWEEKNO=38;BYDAY=1MO")...), berlinWeek),
		c("rrule-weekly-byday-ordinal", "An ordinal BYDAY is only for MONTHLY and YEARLY: FREQ=WEEKLY;BYDAY=1MO is refused.", single("word", berlin("RRULE:FREQ=WEEKLY;BYDAY=1MO")...), berlinWeek),
		c("rrule-daily-byday-negative-ordinal", "FREQ=DAILY;BYDAY=-1MO is refused.", single("dord", berlin("RRULE:FREQ=DAILY;BYDAY=-1MO")...), berlinWeek),
		c("rrule-without-freq", "An RRULE without FREQ fails the resource.", single("nofreq", berlin("RRULE:COUNT=3")...), berlinWeek),
		c("rrule-two-rules", "Two RRULE properties aren't supported.", single("tworules", berlin("RRULE:FREQ=DAILY;COUNT=2", "RRULE:FREQ=WEEKLY;COUNT=2")...), berlinWeek),
		c("missing-dtstart", "An event without DTSTART fails the resource.", single("nostart", "DTEND;TZID=Europe/Berlin:20260914T100000", "RRULE:FREQ=DAILY;COUNT=2"), berlinWeek),
		c("dtend-before-dtstart", "DTEND before DTSTART fails the resource.", single("backwards", "DTSTART;TZID=Europe/Berlin:20260914T100000", "DTEND;TZID=Europe/Berlin:20260914T090000", "RRULE:FREQ=DAILY;COUNT=2"), berlinWeek),
		c("negative-duration", "A negative DURATION fails the resource.", single("negdur", "DTSTART;TZID=Europe/Berlin:20260914T090000", "DURATION:-PT1H", "RRULE:FREQ=DAILY;COUNT=2"), berlinWeek),
		c("unparseable-dtstart", "An unreadable DTSTART fails the resource.", single("badstart", "DTSTART;TZID=Europe/Berlin:2026-09-14T09:00", "DTEND;TZID=Europe/Berlin:20260914T100000"), berlinWeek),
	}
	return cases
}

func expandCases() []expandCase {
	week := win("2026-09-13T22:00:00Z", "2026-09-20T22:00:00Z", "Europe/Berlin")
	x := func(id, doc, zone, start, end string, dateOnly bool, lines []string, w recurrenceWindow) expandCase {
		return expandCase{id: id, doc: doc, input: expandInput{TimeZone: zone, Start: start, End: end, DateOnly: dateOnly, Recurrence: lines, Window: w}}
	}
	fall := win("2026-10-21T22:00:00Z", "2026-10-28T23:00:00Z", "Europe/Berlin")
	gap := func(ec expandCase, occurrences ...expandedOccurrence) expandCase {
		ec.intended = &expandExpect{Occurrences: occurrences}
		return ec
	}
	return []expandCase{
		gap(x("expand-new-york-gap-slot", "A New York slot at the skipped 02:30 is 03:30 EDT (the offset before the gap).", "America/New_York", "2026-03-07T02:30:00-05:00", "2026-03-07T03:00:00-05:00", false, []string{"RRULE:FREQ=DAILY;COUNT=3"}, win("2026-03-06T05:00:00Z", "2026-03-11T04:00:00Z", "America/New_York")),
			expandedOccurrence{"2026-03-07T02:30:00-05:00", "2026-03-07T03:00:00-05:00"},
			expandedOccurrence{"2026-03-08T03:30:00-04:00", "2026-03-08T04:00:00-04:00"},
			expandedOccurrence{"2026-03-09T02:30:00-04:00", "2026-03-09T03:00:00-04:00"}),
		gap(x("expand-date-only-midnight-gap", "A date-only series (Google all-day) in America/Santiago across the skipped midnight of 6 September 2026: that day starts at 01:00 and none is lost.", "America/Santiago", "2026-09-04T00:00:00-04:00", "2026-09-05T00:00:00-04:00", true, []string{"RRULE:FREQ=DAILY;COUNT=4"}, win("2026-09-04T04:00:00Z", "2026-09-09T04:00:00Z", "America/Santiago")),
			expandedOccurrence{"2026-09-04T00:00:00-04:00", "2026-09-05T00:00:00-04:00"},
			expandedOccurrence{"2026-09-05T00:00:00-04:00", "2026-09-06T01:00:00-03:00"},
			expandedOccurrence{"2026-09-06T01:00:00-03:00", "2026-09-07T00:00:00-03:00"},
			expandedOccurrence{"2026-09-07T00:00:00-03:00", "2026-09-08T00:00:00-03:00"}),
		x("expand-weekly-count", "A weekly rule with COUNT.", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{"RRULE:FREQ=WEEKLY;COUNT=3"}, win("2026-09-13T22:00:00Z", "2026-10-13T22:00:00Z", "Europe/Berlin")),
		x("expand-no-lines", "No recurrence lines: the start alone.", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{}, week),
		x("expand-fold-start-second-side-kept", "A start at the second 02:30 of Berlin's fall-back stays that exact instant; it is the canonical first slot.", "Europe/Berlin", "2026-10-25T02:30:00+01:00", "2026-10-25T03:00:00+01:00", false, []string{"RRULE:FREQ=DAILY;COUNT=3"}, fall),
		x("expand-fold-later-slot-first-side", "A generated slot at a repeated wall time is its first occurrence.", "Europe/Berlin", "2026-10-24T02:30:00+02:00", "2026-10-24T03:00:00+02:00", false, []string{"RRULE:FREQ=DAILY;COUNT=3"}, fall),
		x("expand-gap-slot", "A generated slot at a skipped wall time moves past the gap.", "Europe/Berlin", "2026-03-28T02:30:00+01:00", "2026-03-28T03:00:00+01:00", false, []string{"RRULE:FREQ=DAILY;COUNT=3"}, win("2026-03-26T23:00:00Z", "2026-04-01T22:00:00Z", "Europe/Berlin")),
		x("expand-across-spring-forward", "A 09:00 series keeps its wall time across spring-forward.", "Europe/Berlin", "2026-03-27T09:00:00+01:00", "2026-03-27T10:00:00+01:00", false, []string{"RRULE:FREQ=DAILY;COUNT=4"}, win("2026-03-26T23:00:00Z", "2026-04-01T22:00:00Z", "Europe/Berlin")),
		x("expand-date-only-daily", "A date-only series (Google all-day): midnights in the zone, one-day length.", "Europe/Berlin", "2026-09-14T00:00:00+02:00", "2026-09-15T00:00:00+02:00", true, []string{"RRULE:FREQ=DAILY;COUNT=3"}, week),
		x("expand-date-only-multi-day-across-dst", "A two-day date-only series across fall-back keeps whole days.", "Europe/Berlin", "2026-10-24T00:00:00+02:00", "2026-10-26T00:00:00+01:00", true, []string{"RRULE:FREQ=WEEKLY;COUNT=2"}, win("2026-10-21T22:00:00Z", "2026-11-04T23:00:00Z", "Europe/Berlin")),
		x("expand-exdate", "An EXDATE line in the start's zone.", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{"RRULE:FREQ=DAILY;COUNT=4", "EXDATE;TZID=Europe/Berlin:20260915T090000"}, week),
		x("expand-exdate-utc", "A UTC EXDATE matches by instant.", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{"RRULE:FREQ=DAILY;COUNT=4", "EXDATE:20260916T070000Z"}, week),
		x("expand-rdate-period", "An RDATE PERIOD keeps its own end.", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{"RDATE;VALUE=PERIOD:20260916T120000Z/PT3H"}, week),
		x("expand-rdate-other-zone", "An RDATE in another zone.", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{"RDATE;TZID=America/New_York:20260916T090000"}, week),
		x("expand-until-utc", "A UTC UNTIL ends the series inclusively.", "America/New_York", "2026-09-14T09:00:00-04:00", "2026-09-14T09:30:00-04:00", false, []string{"RRULE:FREQ=DAILY;UNTIL=20260916T130000Z"}, win("2026-09-14T04:00:00Z", "2026-09-21T04:00:00Z", "America/New_York")),
		x("expand-window-cuts", "Only occurrences overlapping the window are returned.", "Europe/Berlin", "2026-09-01T09:00:00+02:00", "2026-09-01T10:00:00+02:00", false, []string{"RRULE:FREQ=DAILY"}, win("2026-09-15T07:30:00Z", "2026-09-17T07:30:00Z", "Europe/Berlin")),
		x("expand-exrule-unsupported", "An EXRULE line is refused (only RRULE, RDATE and EXDATE).", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{"RRULE:FREQ=DAILY;COUNT=3", "EXRULE:FREQ=WEEKLY"}, week),
		x("expand-line-injection-refused", "A line carrying a line break is refused.", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{"RRULE:FREQ=DAILY;COUNT=3\r\nSUMMARY:x"}, week),
		x("expand-lowercase-prefix-refused", "The line prefixes are exact: rrule: is refused.", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{"rrule:FREQ=DAILY;COUNT=3"}, week),
		x("expand-two-rrules", "Two RRULE lines aren't supported.", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{"RRULE:FREQ=DAILY;COUNT=3", "RRULE:FREQ=WEEKLY;COUNT=2"}, week),
		x("expand-monthly-byday-ordinal-over-5", "A Google recurrence line FREQ=MONTHLY;BYDAY=10FR is refused before rrule-go, which panicked on it (CAL-1).", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{"RRULE:FREQ=MONTHLY;BYDAY=10FR"}, week),
		x("expand-monthly-byday-negative-ordinal-over-5", "FREQ=MONTHLY;BYDAY=-10FR is refused (CAL-1).", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{"RRULE:FREQ=MONTHLY;BYDAY=-10FR"}, week),
		x("expand-invalid-rrule", "An unreadable RRULE is refused.", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{"RRULE:FREQ=SOMETIMES"}, week),
		x("expand-end-not-after-start", "An end that isn't after the start is refused.", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T09:00:00+02:00", false, []string{"RRULE:FREQ=DAILY;COUNT=3"}, week),
		x("expand-window-over-31-days", "A window over 31 days is refused.", "Europe/Berlin", "2026-09-14T09:00:00+02:00", "2026-09-14T10:00:00+02:00", false, []string{"RRULE:FREQ=DAILY"}, win("2026-09-01T00:00:00Z", "2026-10-05T00:00:00Z", "Europe/Berlin")),
		x("expand-event-cap", "More than 10,000 occurrences in the window are refused.", "UTC", "2026-09-01T00:00:00Z", "2026-09-01T00:00:30Z", false, []string{"RRULE:FREQ=MINUTELY;INTERVAL=4"}, win("2026-09-01T00:00:00Z", "2026-10-01T00:00:00Z", "UTC")),
		x("expand-summarised-hourly", "An hourly series over a week, summarised.", "Australia/Lord_Howe", "2026-10-01T00:00:00+10:30", "2026-10-01T00:30:00+10:30", false, []string{"RRULE:FREQ=HOURLY"}, win("2026-09-30T13:30:00Z", "2026-10-07T13:00:00Z", "Australia/Lord_Howe")),
	}
}
