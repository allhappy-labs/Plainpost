package calendar

import (
	"testing"
	"time"
)

// WallInstant follows RFC 5545 §3.3.5 in both hemispheres, east and west of UTC:
// a skipped wall time takes the offset before the gap, a repeated one its first
// occurrence.
func TestWallInstant(t *testing.T) {
	cases := []struct {
		zone, wall, want string
		skipped          bool
	}{
		// Gaps (spring-forward).
		{"America/New_York", "2026-03-08T02:30:00", "2026-03-08T03:30:00-04:00", true},    // north, west
		{"America/Santiago", "2026-09-06T00:00:00", "2026-09-06T01:00:00-03:00", true},    // south, west, midnight
		{"America/Santiago", "2026-09-06T00:30:00", "2026-09-06T01:30:00-03:00", true},    // south, west
		{"America/Sao_Paulo", "2018-11-04T00:00:00", "2018-11-04T01:00:00-02:00", true},   // south, west, midnight
		{"Europe/Berlin", "2026-03-29T02:30:00", "2026-03-29T03:30:00+02:00", true},       // north, east
		{"Australia/Sydney", "2026-10-04T02:30:00", "2026-10-04T03:30:00+11:00", true},    // south, east
		{"Australia/Lord_Howe", "2026-10-04T02:15:00", "2026-10-04T02:45:00+11:00", true}, // south, east, 30 minutes
		{"America/New_York", "2026-03-08T02:00:00", "2026-03-08T03:00:00-04:00", true},    // the gap's first second
		{"America/New_York", "2026-03-08T03:00:00", "2026-03-08T03:00:00-04:00", false},   // the gap's end exists
		{"America/New_York", "2026-03-08T01:59:59", "2026-03-08T01:59:59-05:00", false},   // just before it
		// Folds (fall-back): the first occurrence.
		{"America/New_York", "2026-11-01T01:30:00", "2026-11-01T01:30:00-04:00", false},    // north, west
		{"America/Santiago", "2026-04-04T23:30:00", "2026-04-04T23:30:00-03:00", false},    // south, west
		{"Europe/Berlin", "2026-10-25T02:30:00", "2026-10-25T02:30:00+02:00", false},       // north, east
		{"Australia/Sydney", "2026-04-05T02:30:00", "2026-04-05T02:30:00+11:00", false},    // south, east
		{"Australia/Lord_Howe", "2026-04-05T01:45:00", "2026-04-05T01:45:00+11:00", false}, // south, east, 30 minutes
		// Ordinary times and UTC.
		{"America/New_York", "2026-07-01T09:00:00", "2026-07-01T09:00:00-04:00", false},
		{"UTC", "2026-03-08T02:30:00", "2026-03-08T02:30:00Z", false},
	}
	for _, c := range cases {
		loc, err := time.LoadLocation(c.zone)
		if err != nil {
			t.Fatal(err)
		}
		wall, _ := time.Parse("2006-01-02T15:04:05", c.wall)
		for _, in := range []time.Time{wall, wall.In(loc)} { // only the wall fields count
			if in.Location() == loc {
				in = time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), 0, time.FixedZone("x", 12345))
			}
			got := WallInstant(in, loc)
			if got.Format(time.RFC3339) != c.want || got.Location() != loc {
				t.Errorf("%s %s: got %s (%s), want %s", c.zone, c.wall, got.Format(time.RFC3339), got.Location(), c.want)
			}
		}
		if SkippedWall(wall, loc) != c.skipped {
			t.Errorf("%s %s: skipped = %v, want %v", c.zone, c.wall, !c.skipped, c.skipped)
		}
	}
}

func TestWallDayMidnightGap(t *testing.T) {
	loc, _ := time.LoadLocation("America/Santiago")
	if got := WallDay(2026, time.September, 6, loc).Format(time.RFC3339); got != "2026-09-06T01:00:00-03:00" {
		t.Fatalf("got %s", got)
	}
	if got := WallDay(2026, time.September, 7, loc).Format(time.RFC3339); got != "2026-09-07T00:00:00-03:00" {
		t.Fatalf("got %s", got)
	}
}

// calendar-time-v1 all-day-midnight-gap: a day whose midnight is skipped starts at 01:00.
func TestParseCalendarTimeAllDayMidnightGap(t *testing.T) {
	start, dateOnly, err := parseCalendarTimeIn(CalendarTime{Kind: "date", Value: "2018-11-04", Timezone: "America/Sao_Paulo"}, time.UTC)
	if err != nil || !dateOnly || start.UnixMilli() != 1541300400000 {
		t.Fatalf("start %v %v %v", start, dateOnly, err)
	}
	end, _, err := parseCalendarTimeIn(CalendarTime{Kind: "date", Value: "2018-11-05", Timezone: "America/Sao_Paulo"}, time.UTC)
	if err != nil || end.UnixMilli() != 1541383200000 {
		t.Fatalf("end %v %v", end, err)
	}
	// A skipped zoned wall time is still refused; a floating one in the view is read past the gap.
	if _, _, err := parseCalendarTimeIn(CalendarTime{Kind: "date_time", Value: "2026-03-08T02:30:00", Timezone: "America/New_York"}, time.UTC); err == nil {
		t.Fatal("a skipped zoned wall time was accepted")
	}
	ny, _ := time.LoadLocation("America/New_York")
	floating, _, err := parseCalendarTimeIn(CalendarTime{Kind: "date_time", Value: "2026-03-08T02:30:00"}, ny)
	if err != nil || floating.Format(time.RFC3339) != "2026-03-08T03:30:00-04:00" {
		t.Fatalf("floating %v %v", floating, err)
	}
}
