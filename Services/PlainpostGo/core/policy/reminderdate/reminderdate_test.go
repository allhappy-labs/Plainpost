package reminderdate

import (
	"testing"
	"time"
)

// Edges beyond the vectors. Every want is what Swift's ReminderDateParser answered on macOS 26 (2026-11-10).
func TestParseEdges(t *testing.T) {
	en := Options{TwentyFourHourClock: true}
	us := Options{MonthFirst: true}
	cases := []struct {
		name, text, now, zone string
		options               Options
		want                  string // a UTC time, or a Kind
	}{
		{"İ lowercases to i and a combining dot, so it isn't 'in'", "İn 2 hours", "2026-11-04T09:00:00Z", "Europe/Berlin", en, "unparseable"},
		{"upper case", "IN 2 HOURS", "2026-11-04T09:00:00Z", "Europe/Berlin", en, "2026-11-04T11:00:00Z"},
		{"a space carrying a combining mark still separates", "tomorrow ́", "2026-11-04T09:00:00Z", "Europe/Berlin", en, "2026-11-05T07:00:00Z"},
		{"the Kelvin sign lowercases to k", "tomorrow 9Km", "2026-11-04T09:00:00Z", "Europe/Berlin", en, "unparseable"},
		// Samoa skipped 2011-12-30: tomorrow is the day the calendar lands on.
		{"tomorrow across a skipped day", "tomorrow", "2011-12-29T12:00:00Z", "Pacific/Apia", en, "2011-12-30T18:00:00Z"},
		{"a week across a skipped day", "1w", "2011-12-29T12:00:00Z", "Pacific/Apia", us, "2012-01-05T18:00:00Z"},
		{"midnight across a skipped day", "midnight", "2011-12-29T12:00:00Z", "Pacific/Apia", en, "2011-12-30T10:00:00Z"},
		{"friday, the skipped day", "friday", "2011-12-29T12:00:00Z", "Pacific/Apia", en, "2011-12-30T18:00:00Z"},
	}
	for _, c := range cases {
		loc, err := time.LoadLocation(c.zone)
		if err != nil {
			t.Fatal(err)
		}
		now, _ := time.Parse(time.RFC3339, c.now)
		c.options.Location = loc
		got := Parse(c.text, now, c.options)
		text := string(got.Kind)
		if got.Kind == Date {
			text = got.Date.UTC().Format(time.RFC3339)
		}
		if text != c.want {
			t.Errorf("%s: %q gave %s, want %s", c.name, c.text, text, c.want)
		}
	}
}

func TestNilLocationIsUTC(t *testing.T) {
	now, _ := time.Parse(time.RFC3339, "2026-11-04T09:00:00Z")
	if got := Parse("tomorrow", now, Options{}); got.Kind != Date || got.Date.UTC().Format(time.RFC3339) != "2026-11-05T08:00:00Z" {
		t.Errorf("got %+v", got)
	}
	if got := Parse(" ,, ", now, Options{}); got.Kind != Empty {
		t.Errorf("got %+v", got)
	}
}
