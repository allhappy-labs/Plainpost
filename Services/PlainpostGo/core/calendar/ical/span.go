package calendarical

import (
	"time"

	ical "github.com/emersion/go-ical"
)

// SpanMargin widens a resource's span on both sides. The span reads every time as a UTC wall clock, whatever its
// TZID (an embedded VTIMEZONE, a floating time, a date), and no zone is 48 hours from UTC, so the true instants are
// always inside.
const SpanMargin = 48 * time.Hour

// ResourceSpan is a conservative interval holding every occurrence a window projection (Project) can draw from one
// CalDAV resource: from the earliest DTSTART or RECURRENCE-ID of its VEVENTs to the latest end, widened by
// SpanMargin. A recurring component (RRULE) has no end; anything the span can't read (RDATE, a missing or unreadable
// DTSTART, an unreadable DTEND or DURATION, no VEVENT, bytes Decode refuses) has no bounds at all (ok false): the
// window read then always selects the resource, as before spans, so the projection reports what it can't project.
func ResourceSpan(raw []byte) (start time.Time, end time.Time, endless bool, ok bool) {
	doc, err := Decode(raw)
	if err != nil {
		return time.Time{}, time.Time{}, false, false
	}
	events := doc.Calendar.Events()
	if len(events) == 0 {
		return time.Time{}, time.Time{}, false, false
	}
	first := true
	widen := func(from, to time.Time) {
		if first || from.Before(start) {
			start = from
		}
		if first || to.After(end) {
			end = to
		}
		first = false
	}
	for _, event := range events {
		c := event.Component
		if c.Props.Get("RDATE") != nil {
			return time.Time{}, time.Time{}, false, false
		}
		p := c.Props.Get("DTSTART")
		if p == nil {
			return time.Time{}, time.Time{}, false, false
		}
		from, date, ok := wallValue(p)
		if !ok {
			return time.Time{}, time.Time{}, false, false
		}
		to := from
		if date {
			to = from.AddDate(0, 0, 1)
		}
		if e := c.Props.Get("DTEND"); e != nil {
			if to, _, ok = wallValue(e); !ok {
				return time.Time{}, time.Time{}, false, false
			}
		} else if d := c.Props.Get("DURATION"); d != nil {
			if to, err = durationEnd(from, d); err != nil {
				return time.Time{}, time.Time{}, false, false
			}
		}
		if to.Before(from) {
			to = from
		}
		widen(from, to)
		if r := c.Props.Get("RECURRENCE-ID"); r != nil {
			slot, _, ok := wallValue(r)
			if !ok {
				return time.Time{}, time.Time{}, false, false
			}
			widen(slot, slot.AddDate(0, 0, 1))
		}
		if c.Props.Get("RRULE") != nil {
			endless = true
		}
	}
	return start.Add(-SpanMargin), end.Add(SpanMargin), endless, true
}

// wallValue reads a DATE or DATE-TIME value as a UTC wall clock, ignoring its TZID and a trailing Z.
func wallValue(p *ical.Prop) (time.Time, bool, bool) {
	value := p.Value
	if len(value) == 8 {
		t, err := time.Parse("20060102", value)
		return t, true, err == nil
	}
	if len(value) == 16 && value[15] == 'Z' {
		value = value[:15]
	}
	t, err := time.Parse("20060102T150405", value)
	return t, false, err == nil
}
