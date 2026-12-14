package reminderdate

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// localeFacts maps each vector locale to what Foundation reports for it, which is what the apps pass: month first
// when the region is US, a 24-hour clock when the hour cycle is 0–23 or 1–24.
var localeFacts = map[string]struct{ monthFirst, twentyFourHourClock bool }{
	"en_US": {monthFirst: true, twentyFourHourClock: false},
	"en_GB": {monthFirst: false, twentyFourHourClock: true},
	"de_DE": {monthFirst: false, twentyFourHourClock: true},
}

// TestVectorReminderDate reads Protocol/reminder-date-v1/fixtures/parse-v1.json, captured from Swift's
// ReminderDateParser. Its Swift reader is Tests/PlainpostCoreTests/ReminderDateVectorTests.swift.
func TestVectorReminderDate(t *testing.T) {
	result := contracttest.Run(t, "reminder-date-v1", "parse-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Text     string `json:"text"`
			Now      string `json:"now"`
			TimeZone string `json:"timeZone"`
			Locale   string `json:"locale"`
		}
		c.DecodeInput(t, &in)
		var want struct {
			Result string `json:"result"`
			Date   string `json:"date"`
			Local  string `json:"local"`
		}
		c.DecodeExpect(t, &want)
		now, err := time.Parse(time.RFC3339, in.Now)
		if err != nil {
			t.Fatalf("[%s] now: %v", c.ID, err)
		}
		loc, err := time.LoadLocation(in.TimeZone)
		if err != nil {
			t.Fatalf("[%s] time zone: %v", c.ID, err)
		}
		facts, ok := localeFacts[in.Locale]
		if !ok {
			t.Fatalf("[%s] no locale facts for %q; add Foundation's region and hour cycle for it", c.ID, in.Locale)
		}
		got := Parse(in.Text, now, Options{Location: loc, MonthFirst: facts.monthFirst, TwentyFourHourClock: facts.twentyFourHourClock})
		if string(got.Kind) != want.Result {
			t.Fatalf("[%s] %q: %s %v, want %s %s", c.ID, in.Text, got.Kind, got.Date, want.Result, want.Local)
		}
		if got.Kind != Date {
			return
		}
		if got.Date.Nanosecond() != 0 {
			t.Fatalf("[%s] %v has a fraction of a second", c.ID, got.Date)
		}
		if date, local := got.Date.UTC().Format(time.RFC3339), got.Date.In(loc).Format(time.RFC3339); date != want.Date || local != want.Local {
			t.Fatalf("[%s] %q: %s (%s), want %s (%s)", c.ID, in.Text, date, local, want.Date, want.Local)
		}
	})
	if result.Ran != 153 || result.Skipped != 0 {
		t.Fatalf("reminder-date-v1 ran %d, skipped %d; want 153 and none pending", result.Ran, result.Skipped)
	}
}
