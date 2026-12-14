package calendar

import (
	"fmt"
	"time"
)

// ResolvedTimes is an event's span placed in a view zone (phase 7 decision 11):
// the instants it starts and ends at and, for a date (all-day) end, its day in
// the view. Dates name civil days, which start at the view zone's midnight
// whatever zone the event names; that zone must still be one the wire takes.
type ResolvedTimes struct {
	Start, End       time.Time
	StartDay, EndDay string // "2006-01-02" for a date value, else ""
}

// TimeRefused says which end of an event ResolveTimes could not read.
type TimeRefused struct {
	End bool // false: the start
	Err error
}

func (e *TimeRefused) Error() string {
	side := "start"
	if e.End {
		side = "end"
	}
	return fmt.Sprintf("calendar time refused (%s): %v", side, e.Err)
}

func (e *TimeRefused) Unwrap() error { return e.Err }

// ResolveTimes reads an event's start and end in view, as the window hands them
// to the apps: an offset date_time is its instant (the offset must be its
// zone's), a zoned wall time is read in its zone (a fold's first occurrence; a
// skipped one is refused), a floating one on view's wall clock, and a date is
// its day in view (its first instant: midnight, or a skipped midnight's gap
// end). The start is checked first; a refusal is a *TimeRefused.
func ResolveTimes(start, end CalendarTime, view *time.Location) (ResolvedTimes, error) {
	var out ResolvedTimes
	var err error
	if out.Start, out.StartDay, err = resolveTime(start, view); err != nil {
		return ResolvedTimes{}, &TimeRefused{Err: err}
	}
	if out.End, out.EndDay, err = resolveTime(end, view); err != nil {
		return ResolvedTimes{}, &TimeRefused{End: true, Err: err}
	}
	return out, nil
}

func resolveTime(value CalendarTime, view *time.Location) (time.Time, string, error) {
	t, dateOnly, err := parseCalendarTimeIn(value, view)
	if err != nil || !dateOnly {
		return t, "", err
	}
	// parseCalendarTimeIn has checked the date and its zone; the day itself
	// starts in the view.
	day, _ := time.Parse("2006-01-02", value.Value)
	return WallDay(day.Year(), day.Month(), day.Day(), view), value.Value, nil
}
