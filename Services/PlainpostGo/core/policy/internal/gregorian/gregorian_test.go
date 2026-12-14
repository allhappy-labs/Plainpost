package gregorian

import (
	"testing"
	"time"
)

// Every want here is what Foundation's Gregorian Calendar answered on macOS 26 (2026-11-10), with the same zone.

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func instant(t *testing.T, text string) time.Time {
	t.Helper()
	value, err := time.Parse(time.RFC3339, text)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestAddKeepsWallClockAndSourceOffset(t *testing.T) {
	const berlin, newYork = "Europe/Berlin", "America/New_York"
	cases := []struct {
		name, zone, from string
		days, months     int
		want             string
	}{
		{"day into a skipped hour", berlin, "2026-03-28T01:30:00Z", 1, 0, "2026-03-29T03:30:00+02:00"},
		{"day into a repeated hour from summer time", berlin, "2026-10-24T00:30:00Z", 1, 0, "2026-10-25T02:30:00+02:00"},
		{"days back into a repeated hour from winter time", berlin, "2026-11-01T01:30:00Z", -7, 0, "2026-10-25T02:30:00+01:00"},
		{"days into a skipped hour from summer time", berlin, "2025-09-29T00:30:00Z", 181, 0, "2026-03-29T03:30:00+02:00"},
		{"month into a repeated hour from summer time", berlin, "2026-09-25T00:30:00Z", 0, 1, "2026-10-25T02:30:00+02:00"},
		{"month into a repeated hour from winter time", berlin, "2026-11-25T01:30:00Z", 0, -1, "2026-10-25T02:30:00+01:00"},
		{"month into a skipped hour from summer time", berlin, "2026-04-29T00:30:00Z", 0, -1, "2026-03-29T03:30:00+02:00"},
		{"months into a skipped hour from winter time", berlin, "2025-12-29T01:30:00Z", 0, 3, "2026-03-29T03:30:00+02:00"},
		{"year into a repeated hour from daylight time", newYork, "2025-11-01T05:30:00Z", 0, 12, "2026-11-01T01:30:00-04:00"},
		{"month into a repeated hour from standard time", newYork, "2026-12-01T06:30:00Z", 0, -1, "2026-11-01T01:30:00-05:00"},
		{"week back into a repeated hour from standard time", newYork, "2026-11-08T06:30:00Z", -7, 0, "2026-11-01T01:30:00-05:00"},
		{"week into a repeated hour from daylight time", newYork, "2026-10-25T05:30:00Z", 7, 0, "2026-11-01T01:30:00-04:00"},
		{"month clamps to the month's length", "UTC", "2026-03-31T10:00:00Z", 0, -1, "2026-02-28T10:00:00Z"},
		// Samoa skipped 2011-12-30: the offset jump (-10 to +14) is a whole day, which ICU's adjustment drops.
		{"day into a skipped day", "Pacific/Apia", "2011-12-29T10:00:00Z", 1, 0, "2011-12-31T00:00:00+14:00"},
		{"days across a skipped day", "Pacific/Apia", "2011-12-29T10:00:00Z", 2, 0, "2012-01-01T00:00:00+14:00"},
		{"week across a skipped day", "Pacific/Apia", "2011-12-29T10:00:00Z", 7, 0, "2012-01-06T00:00:00+14:00"},
		{"day back before a skipped day", "Pacific/Apia", "2011-12-29T10:00:00Z", -1, 0, "2011-12-28T00:00:00-10:00"},
		{"month into a skipped day", "Pacific/Apia", "2011-11-30T12:00:00Z", 0, 1, "2011-12-31T02:00:00+14:00"},
	}
	for _, c := range cases {
		loc := zone(t, c.zone)
		from := instant(t, c.from)
		var got time.Time
		if c.months != 0 {
			got = AddMonths(from, c.months, loc)
		} else {
			got = AddDays(from, c.days, loc)
		}
		if formatted := got.Format(time.RFC3339); formatted != c.want {
			t.Errorf("%s: %s, want %s", c.name, formatted, c.want)
		}
	}
}

func TestAtAndStartOfDay(t *testing.T) {
	berlin := zone(t, "Europe/Berlin")
	if got := At(Wall{2026, 10, 25, 2, 30, 0}, berlin).Format(time.RFC3339); got != "2026-10-25T02:30:00+02:00" {
		t.Errorf("repeated wall time: %s, want the first", got)
	}
	if got := At(Wall{2026, 3, 29, 2, 30, 0}, berlin).Format(time.RFC3339); got != "2026-03-29T03:30:00+02:00" {
		t.Errorf("skipped wall time: %s, want it moved past the gap", got)
	}
	// Cuba's last fall-back so far repeated midnight (2024-11-03, 01:00 CDT to 00:00 CST). It has kept -4 since March
	// 2026 in both Apple's and the system's zone data (2026f).
	havana := zone(t, "America/Havana")
	if got := StartOfDay(instant(t, "2024-11-03T17:00:00Z"), havana).Format(time.RFC3339); got != "2024-11-03T00:00:00-04:00" {
		t.Errorf("repeated midnight: %s", got)
	}
	if got := AddDays(StartOfDay(instant(t, "2024-11-02T17:00:00Z"), havana), 1, havana).Format(time.RFC3339); got != "2024-11-03T00:00:00-04:00" {
		t.Errorf("day onto a repeated midnight: %s", got)
	}
	if got := AddDays(instant(t, "2024-11-03T05:00:00Z"), -1, havana).Format(time.RFC3339); got != "2024-11-02T00:00:00-04:00" {
		t.Errorf("day back from a repeated midnight's second occurrence: %s", got)
	}
	apia := zone(t, "Pacific/Apia")
	if got := At(Wall{Year: 2011, Month: 12, Day: 30}, apia).Format(time.RFC3339); got != "2011-12-31T00:00:00+14:00" {
		t.Errorf("skipped day: %s", got)
	}
	saoPaulo := zone(t, "America/Sao_Paulo")
	if got := StartOfDay(instant(t, "2018-11-04T15:00:00Z"), saoPaulo).Format(time.RFC3339); got != "2018-11-04T01:00:00-02:00" {
		t.Errorf("skipped midnight: %s", got)
	}
}

func TestCivilArithmetic(t *testing.T) {
	if y, m, d := AddCivilMonths(2027, 1, 31, 1); y != 2027 || m != 2 || d != 28 {
		t.Errorf("Jan 31 + 1 month: %d-%d-%d", y, m, d)
	}
	if y, m, d := AddCivilMonths(2026, 1, 15, -13); y != 2024 || m != 12 || d != 15 {
		t.Errorf("Jan 15 - 13 months: %d-%d-%d", y, m, d)
	}
	if !ValidDate(2028, 2, 29) || ValidDate(2027, 2, 29) || ValidDate(2026, 13, 1) || ValidDate(2026, 4, 31) {
		t.Error("ValidDate")
	}
	if Weekday(2026, 11, 8) != 1 || Weekday(2026, 11, 7) != 7 {
		t.Error("Weekday: Sunday is 1, Saturday 7")
	}
}
