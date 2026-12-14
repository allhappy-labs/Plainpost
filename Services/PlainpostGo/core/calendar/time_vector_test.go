package calendar

import (
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// calendar-time-v1 (phase 7 P7-v3): an event's start and end CalendarTimes in a
// view zone → instants and all-day days, or which end is refused. Captured from
// Swift's CalendarWeekLayout.date; Go's answer is ResolveTimes.

type timeVectorInput struct {
	Start        CalendarTime `json:"start"`
	End          CalendarTime `json:"end"`
	ViewTimeZone string       `json:"viewTimeZone"`
}

type timeVectorExpect struct {
	StartInstant *int64  `json:"startInstant,omitempty"`
	EndInstant   *int64  `json:"endInstant,omitempty"`
	StartDay     *string `json:"startDay,omitempty"`
	EndDay       *string `json:"endDay,omitempty"`
	Refused      string  `json:"refused,omitempty"`
}

func TestVectorCalendarTime(t *testing.T) {
	contracttest.Run(t, "calendar-time-v1", "time-v1.json", func(t *testing.T, c contracttest.Case) {
		var input timeVectorInput
		var expect timeVectorExpect
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		view, err := calendarLocation(input.ViewTimeZone)
		if err != nil {
			t.Fatalf("view zone %q: %v", input.ViewTimeZone, err)
		}
		got, err := ResolveTimes(input.Start, input.End, view)
		var refused *TimeRefused
		switch {
		case expect.Refused != "":
			if !errors.As(err, &refused) {
				t.Fatalf("got %+v, %v; want the %s refused", got, err, expect.Refused)
			}
			if side := map[bool]string{false: "start", true: "end"}[refused.End]; side != expect.Refused {
				t.Fatalf("refused the %s (%v); want the %s", side, refused.Err, expect.Refused)
			}
			return
		case err != nil:
			t.Fatalf("refused: %v", err)
		}
		want := func(name string, p *int64) int64 {
			if p == nil {
				t.Fatalf("expect has no %s", name)
			}
			return *p
		}
		if g, w := got.Start.UnixMilli(), want("startInstant", expect.StartInstant); g != w {
			t.Errorf("startInstant %d (%s), want %d (%s)", g, got.Start.UTC().Format(time.RFC3339Nano), w, time.UnixMilli(w).UTC().Format(time.RFC3339Nano))
		}
		if g, w := got.End.UnixMilli(), want("endInstant", expect.EndInstant); g != w {
			t.Errorf("endInstant %d (%s), want %d (%s)", g, got.End.UTC().Format(time.RFC3339Nano), w, time.UnixMilli(w).UTC().Format(time.RFC3339Nano))
		}
		day := func(p *string) string {
			if p == nil {
				return ""
			}
			return *p
		}
		if got.StartDay != day(expect.StartDay) || got.EndDay != day(expect.EndDay) {
			t.Errorf("days %q..%q, want %q..%q", got.StartDay, got.EndDay, day(expect.StartDay), day(expect.EndDay))
		}
	})
}
