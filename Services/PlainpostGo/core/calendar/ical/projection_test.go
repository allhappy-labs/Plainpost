package calendarical

import (
	"context"
	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	rrule "github.com/teambition/rrule-go"
)

func resource(events string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\n" + events + "END:VCALENDAR\r\n"
}
func vevent(props string) string {
	return "BEGIN:VEVENT\r\nDTSTAMP:20260913T080000Z\r\n" + props + "END:VEVENT\r\n"
}
func project(t *testing.T, raw, start, end, zone string) []calendar.Event {
	t.Helper()
	doc, err := Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := time.Parse(time.RFC3339, start)
	b, _ := time.Parse(time.RFC3339, end)
	events, err := Project(context.Background(), doc, calendar.EventKey{ProviderID: "resource"}, calendar.Window{Start: a, End: b, Timezone: zone})
	if err != nil {
		t.Fatal(err)
	}
	return events
}
func TestZurichDST(t *testing.T) {
	for _, tc := range []struct{ date, start, end string }{{"20260328", "2026-03-28T00:00:00Z", "2026-03-31T00:00:00Z"}, {"20261024", "2026-10-24T00:00:00Z", "2026-10-27T00:00:00Z"}} {
		t.Run(tc.date, func(t *testing.T) {
			events := project(t, resource(vevent("UID:dst\r\nDTSTART;TZID=Europe/Zurich:"+tc.date+"T090000\r\nDTEND;TZID=Europe/Zurich:"+tc.date+"T100000\r\nRRULE:FREQ=DAILY;COUNT=3\r\n")), tc.start, tc.end, "UTC")
			if len(events) != 3 {
				t.Fatal(events)
			}
			for _, e := range events {
				if !strings.Contains(e.Start.Value, "T09:00:00") || e.Start.Timezone != "Europe/Zurich" {
					t.Fatal(e)
				}
			}
			a, _ := time.Parse(time.RFC3339, events[0].Start.Value)
			b, _ := time.Parse(time.RFC3339, events[1].Start.Value)
			want := 23 * time.Hour
			if tc.date == "20261024" {
				want = 25 * time.Hour
			}
			if b.Sub(a) != want {
				t.Fatal(b.Sub(a))
			}
		})
	}
}
func TestFloatingAndAllDay(t *testing.T) {
	for _, zone := range []string{"Europe/Zurich", "America/New_York"} {
		events := project(t, resource(vevent("UID:float\r\nDTSTART:20260914T090000\r\nDTEND:20260914T100000\r\n")+vevent("UID:days\r\nDTSTART;VALUE=DATE:20260913\r\nDTEND;VALUE=DATE:20260916\r\n")), "2026-09-14T00:00:00Z", "2026-09-16T12:00:00Z", zone)
		if len(events) != 2 {
			t.Fatal(events)
		}
		for _, e := range events {
			// Floating stays floating (no zone); an all-day date is read in the view.
			if e.Key.UID == "float" && (e.Start.Timezone != "" || e.Start.Value != "2026-09-14T09:00:00") || e.Key.UID == "days" && e.Start.Timezone != zone {
				t.Fatal(e)
			}
			if e.Key.UID == "days" && (e.Start.Kind != "date" || e.End.Value != "2026-09-16") {
				t.Fatal(e)
			}
		}
	}
}
func TestMovedCancelledAndRecurrenceSets(t *testing.T) {
	raw, err := os.ReadFile("testdata/weekly-exception.ics")
	if err != nil {
		t.Fatal(err)
	}
	events := project(t, string(raw), "2026-09-14T00:00:00Z", "2026-09-21T00:00:00Z", "UTC")
	if len(events) != 2 {
		t.Fatalf("events=%+v", events)
	}
	if events[0].Key.RecurrenceID != "20260928T090000Z" || events[0].Start.Value != "2026-09-15T11:00:00Z" {
		t.Fatal(events[0])
	}
	if events[1].Key.RecurrenceID != "20260917T090000Z" {
		t.Fatal(events[1])
	}
}
func windowsZone() string {
	return "BEGIN:VTIMEZONE\r\nTZID:W. Europe Standard Time\r\nBEGIN:STANDARD\r\nDTSTART:19701025T030000\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\nRRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU\r\nEND:STANDARD\r\nBEGIN:DAYLIGHT\r\nDTSTART:19700329T020000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0200\r\nRRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU\r\nEND:DAYLIGHT\r\nEND:VTIMEZONE\r\n"
}
func TestEmbeddedWindowsTimezone(t *testing.T) {
	raw := resource(windowsZone() + vevent("UID:win\r\nDTSTART;TZID=W. Europe Standard Time:20260329T090000\r\nDTEND;TZID=W. Europe Standard Time:20260329T100000\r\n"))
	events := project(t, raw, "2026-03-29T06:30:00Z", "2026-03-29T07:30:00Z", "UTC")
	if len(events) != 1 || events[0].Start.Value != "2026-03-29T07:00:00Z" || events[0].Start.Timezone != "UTC" {
		t.Fatal(events)
	}
}
func TestProjectionRejectsUnsafeRulesAndHonorsCancellation(t *testing.T) {
	for _, tc := range []struct{ props, want string }{{"DTSTART;TZID=Unknown:20260914T090000\r\n", "unresolved_timezone"}, {"DTSTART:20260914T090000Z\r\nRECURRENCE-ID;RANGE=THISANDFUTURE:20260914T090000Z\r\n", "unsupported_range"}, {"DTSTART:20260914T000000Z\r\nRRULE:FREQ=SECONDLY\r\n", "recurrence_limit"}, {"DTSTART:16000101T000000Z\r\nRRULE:FREQ=DAILY\r\n", "recurrence_limit"}} {
		t.Run(tc.want+tc.props, func(t *testing.T) {
			doc, err := Decode([]byte(resource(vevent("UID:u\r\n" + tc.props))))
			if err != nil {
				t.Fatal(err)
			}
			_, err = Project(context.Background(), doc, calendar.EventKey{}, calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Timezone: "UTC"})
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err=%v want %s", err, tc.want)
			}
			if tc.want != "recurrence_limit" {
				if _, err := ApplyEdit(doc, "", "series", calendar.Edit{Title: "unsafe"}); err == nil {
					t.Fatal("unsafe edit allowed")
				}
			}
		})
	}
	doc, _ := Decode([]byte(literal))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Project(ctx, doc, calendar.EventKey{}, calendar.Window{Start: time.Now(), End: time.Now().Add(time.Hour), Timezone: "UTC"})
	if err != context.Canceled {
		t.Fatal(err)
	}
}

func TestCrossZoneEndAndCustomZoneWinter(t *testing.T) {
	events := project(t, resource(vevent("UID:cross\r\nDTSTART;TZID=Europe/Zurich:20260914T090000\r\nDTEND:20260914T080000Z\r\n")), "2026-09-14T00:00:00Z", "2026-09-15T00:00:00Z", "UTC")
	if len(events) != 1 || events[0].End.Value != "2026-09-14T10:00:00+02:00" || events[0].End.Timezone != "Europe/Zurich" {
		t.Fatal(events)
	}
	events = project(t, resource(windowsZone()+vevent("UID:win\r\nDTSTART;TZID=W. Europe Standard Time:20261025T090000\r\nDTEND;TZID=W. Europe Standard Time:20261025T100000\r\n")), "2026-10-25T07:30:00Z", "2026-10-25T08:30:00Z", "UTC")
	if len(events) != 1 || events[0].Start.Value != "2026-10-25T08:00:00Z" {
		t.Fatal(events)
	}
}
func TestCancellationDoesNotReturnPartialResults(t *testing.T) {
	doc, _ := Decode([]byte(resource(vevent("UID:a\r\nDTSTART:20260914T000000Z\r\nRRULE:FREQ=SECONDLY;COUNT=10002\r\nDURATION:PT1S\r\n"))))
	events, err := Project(context.Background(), doc, calendar.EventKey{}, calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 14, 4, 0, 0, 0, time.UTC), Timezone: "UTC"})
	if events != nil || err == nil || err.Error() != "recurrence_limit" {
		t.Fatal(len(events), err)
	}
}

func TestNominalDurationAcrossDST(t *testing.T) {
	events := project(t, resource(vevent("UID:duration\r\nDTSTART;TZID=Europe/Zurich:20260328T090000\r\nDURATION:P1D\r\nRRULE:FREQ=DAILY;COUNT=2\r\n")), "2026-03-28T00:00:00Z", "2026-03-31T00:00:00Z", "UTC")
	if len(events) != 2 {
		t.Fatal(events)
	}
	for _, e := range events {
		if !strings.Contains(e.End.Value, "T09:00:00") {
			t.Fatal(e)
		}
	}
}
func TestAllDayRecurrenceKeepsExclusiveEndAcrossDST(t *testing.T) {
	events := project(t, resource(vevent("UID:date\r\nDTSTART;VALUE=DATE:20260328\r\nDTEND;VALUE=DATE:20260330\r\nRRULE:FREQ=DAILY;COUNT=2\r\n")), "2026-03-28T00:00:00Z", "2026-03-31T00:00:00Z", "Europe/Zurich")
	if len(events) != 2 || events[0].End.Value != "2026-03-30" || events[1].End.Value != "2026-03-31" {
		t.Fatal(events)
	}
}

func TestRDatePeriodsKeepTheirOwnDurations(t *testing.T) {
	events := project(t, resource(vevent("UID:period\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nRDATE;VALUE=PERIOD:20260915T090000Z/20260915T120000Z,20260916T090000Z/PT2H\r\n")), "2026-09-14T00:00:00Z", "2026-09-17T00:00:00Z", "UTC")
	if len(events) != 3 || events[1].End.Value != "2026-09-15T12:00:00Z" || events[2].End.Value != "2026-09-16T11:00:00Z" {
		t.Fatal(events)
	}
}

func mixedTimezoneRDATEFixture(rdate string) string {
	return resource(vevent("UID:mixed\r\nDTSTART;TZID=Europe/Zurich:20260914T090000\r\nDTEND;TZID=Europe/Zurich:20260914T100000\r\n" + rdate + "\r\nSEQUENCE:5\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE:mailto:jane@example.test\r\n"))
}

// CAL-1: a rule rrule-go panics on ends as invalid_recurrence even if validation let it through.
func TestIterateRuleRecoversLibraryPanic(t *testing.T) {
	saved := ruleValidation
	ruleValidation = func(*rrule.ROption) error { return nil }
	defer func() { ruleValidation = saved }()
	raw := resource(vevent("UID:p\r\nDTSTART;TZID=Europe/Berlin:20260914T090000\r\nDTEND;TZID=Europe/Berlin:20260914T100000\r\nRRULE:FREQ=MONTHLY;BYDAY=10FR\r\n"))
	doc, err := Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	a := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	_, err = Project(context.Background(), doc, calendar.EventKey{ProviderID: "resource"}, calendar.Window{Start: a, End: a.AddDate(0, 0, 30), Timezone: "UTC"})
	if err == nil || err.Error() != "invalid_recurrence" {
		t.Fatalf("err = %v, want invalid_recurrence", err)
	}
}

// CAL-1: every BYDAY ordinal validation admits is one rrule-go expands without panicking, for each FREQ and with or
// without BYMONTH/BYWEEKNO, across a leap year's months.
func TestRuleValidationAdmitsNoLibraryPanic(t *testing.T) {
	for _, base := range []string{"FREQ=MONTHLY", "FREQ=YEARLY", "FREQ=YEARLY;BYMONTH=2", "FREQ=YEARLY;BYMONTH=12", "FREQ=YEARLY;BYWEEKNO=1", "FREQ=WEEKLY", "FREQ=DAILY"} {
		for n := -60; n <= 60; n++ {
			for _, day := range []string{"MO", "SU"} {
				value := base + ";BYDAY=" + strconv.Itoa(n) + day
				option, err := rrule.StrToROptionInLocation(value, time.UTC)
				if err != nil || validateRuleParts(option) != nil {
					continue
				}
				option.Dtstart = time.Date(2028, 1, 1, 9, 0, 0, 0, time.UTC)
				option.Until = option.Dtstart.AddDate(2, 0, 0)
				func() {
					defer func() {
						if p := recover(); p != nil {
							t.Fatalf("%s admitted but panics: %v", value, p)
						}
					}()
					rule, err := rrule.NewRRule(*option)
					if err != nil {
						return
					}
					_ = rule.All()
				}()
			}
		}
	}
}

// CAL-2: an Outlook zone's 1601 observances resolve, cost little, and are charged to the zone budget, not the event's.
func TestOutlookZoneUsesItsOwnBudget(t *testing.T) {
	doc, err := Decode(recurrenceResource(cal(outlookVTimezone(), ev("o", "DTSTART;TZID=W. Europe Standard Time:20260915T090000", "DTEND;TZID=W. Europe Standard Time:20260915T100000"))))
	if err != nil {
		t.Fatal(err)
	}
	x := &expansion{ctx: context.Background()}
	r := newResolver(doc, "UTC", 2028, x)
	loc, err := r.location("W. Europe Standard Time")
	if err != nil {
		t.Fatal(err)
	}
	if x.steps != 0 {
		t.Fatalf("event budget charged %d steps for the zone", x.steps)
	}
	if r.zones.steps > 2000 {
		t.Fatalf("zone cost %d steps; 1601 is not skipped", r.zones.steps)
	}
	for at, want := range map[time.Time]int{
		time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC):  7200,
		time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC): 3600,
		time.Date(2026, 3, 29, 0, 59, 0, 0, time.UTC): 3600,
		time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC):  7200,
	} {
		if _, off := at.In(loc).Zone(); off != want {
			t.Errorf("%v: offset %d, want %d", at, off, want)
		}
	}
}

func TestYearlyRuleFromKeepsCountAndLeapDay(t *testing.T) {
	start := time.Date(1601, 1, 1, 3, 0, 0, 0, time.UTC)
	if got := yearlyRuleFrom("FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU", start, 2026); got.Year() != 2024 {
		t.Fatalf("from = %v", got)
	}
	if got := yearlyRuleFrom("FREQ=YEARLY;INTERVAL=4;BYMONTH=10;BYDAY=-1SU", start, 2026); got.Year() != 2021 {
		t.Fatalf("interval from = %v", got)
	}
	for _, rule := range []string{"FREQ=YEARLY;COUNT=500;BYMONTH=10;BYDAY=-1SU", "FREQ=MONTHLY;BYDAY=-1SU"} {
		if got := yearlyRuleFrom(rule, start, 2026); !got.Equal(start) {
			t.Fatalf("%s moved to %v", rule, got)
		}
	}
	leap := time.Date(1604, 2, 29, 3, 0, 0, 0, time.UTC)
	if got := yearlyRuleFrom("FREQ=YEARLY", leap, 2026); !got.Equal(leap) {
		t.Fatalf("leap day moved to %v", got)
	}
}
