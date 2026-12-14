package calendarical

import (
	"context"
	"errors"
	"strings"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

// Occurrence retains original instants even when local wall times repeat.
type Occurrence struct{ Start, End time.Time }

// ExpandRecurrence shares the iCalendar parser, recurrence budgets and local-day
// duration rules. Its exact DTSTART instant is supplied separately, since RFC5545
// local DTSTART cannot encode which side of an ambiguous clock hour was intended.
func ExpandRecurrence(ctx context.Context, start, end time.Time, dateOnly bool, lines []string, w calendar.Window) ([]Occurrence, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := calendar.ValidateWindow(w); err != nil {
		return nil, err
	}
	if !end.After(start) {
		return nil, errors.New("invalid_interval")
	}
	prop := "DTSTART;TZID=" + start.Location().String() + ":" + start.Format("20060102T150405")
	if dateOnly {
		prop = "DTSTART;VALUE=DATE:" + start.Format("20060102")
	}
	var raw strings.Builder
	raw.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:recurrence\r\n" + prop + "\r\n")
	for _, line := range lines {
		if strings.ContainsAny(line, "\r\n") || !(strings.HasPrefix(line, "RRULE:") || strings.HasPrefix(line, "RDATE:") || strings.HasPrefix(line, "RDATE;") || strings.HasPrefix(line, "EXDATE:") || strings.HasPrefix(line, "EXDATE;")) {
			return nil, errors.New("unsupported_recurrence")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if raw.Len()+len(line) > 2<<20 {
			return nil, errors.New("calendar_payload_limit")
		}
		raw.WriteString(line)
		raw.WriteString("\r\n")
	}
	raw.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
	doc, err := Decode([]byte(raw.String()))
	if err != nil {
		return nil, err
	}
	component := doc.Calendar.Events()[0].Component
	x := &expansion{ctx: ctx}
	resolver := newResolver(doc, w.Timezone, w.End.Year()+2, x)
	dates, err := expandDates(component, start, w.End, resolver, x)
	if err != nil {
		return nil, err
	}
	out := []Occurrence{}
	for _, slot := range dates.slots {
		if err := x.step(); err != nil {
			return nil, err
		}
		finish := occurrenceEnd(start, end, slot, component.Props.Get("DTSTART"))
		if override, ok := dates.ends[slot.Unix()]; ok {
			finish = override
		}
		if slot.Before(w.End) && finish.After(w.Start) {
			if len(out) >= maxOccurrences {
				return nil, errors.New("recurrence_limit")
			}
			out = append(out, Occurrence{slot, finish})
		}
	}
	return out, nil
}
