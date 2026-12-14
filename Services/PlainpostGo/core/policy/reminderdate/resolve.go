package reminderdate

import (
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/internal/gregorian"
)

// Days are start-of-day instants, as Swift kept them: a day moved past a skipped one (Samoa's 2011-12-30) is the
// instant the calendar lands on, and its calendar day is read from it.

// roll is what a day becomes when its time has already passed.
type roll struct {
	kind int // rollNone, rollDays, rollYear
	days int
}

const (
	rollNone = iota
	rollDays
	rollYear
)

type resolver struct {
	now        time.Time
	loc        *time.Location
	monthFirst bool
}

func (r resolver) resolve(p phrase) (time.Time, bool) {
	if p.day != nil && p.day.kind == daySeconds {
		// The caller allows two years ahead at most; anything past it can't be in bounds.
		if p.day.count > 3*366*24*3600 {
			return time.Time{}, false
		}
		return r.now.Add(time.Duration(p.day.count) * time.Second), true
	}
	t := timeOfDay{hour: DefaultHour}
	if p.time != nil {
		t = *p.time
	}
	today := gregorian.StartOfDay(r.now, r.loc)
	d, rl, ok := r.dayAndRoll(p, today)
	if !ok {
		return time.Time{}, false
	}
	resolved, ok := r.wallClock(t, d)
	if !ok {
		return time.Time{}, false
	}
	if !resolved.After(r.now) {
		switch rl.kind {
		case rollNone:
			return time.Time{}, false
		case rollDays:
			if resolved, ok = r.wallClock(t, gregorian.AddDays(d, rl.days, r.loc)); !ok {
				return time.Time{}, false
			}
		case rollYear:
			w := gregorian.WallOf(d, r.loc)
			next, exists := r.existingDay(int64(w.Year)+1, int64(w.Month), int64(w.Day))
			if !exists {
				return time.Time{}, false
			}
			if resolved, ok = r.wallClock(t, next); !ok {
				return time.Time{}, false
			}
		}
	}
	if p.weekdayOfDate != 0 && r.weekday(resolved) != p.weekdayOfDate {
		return time.Time{}, false
	}
	return resolved, true
}

func (r resolver) weekday(t time.Time) int {
	w := gregorian.WallOf(t, r.loc)
	return gregorian.Weekday(w.Year, w.Month, w.Day)
}

func (r resolver) dayAndRoll(p phrase, today time.Time) (time.Time, roll, bool) {
	days := func(n int) time.Time { return gregorian.AddDays(today, n, r.loc) }
	weekdayToday := r.weekday(today)
	ahead := func(weekday int) int { return (weekday - weekdayToday + 7) % 7 }
	// Monday of next week is this many days away (1 on a Sunday, 7 on a Monday).
	toNextMonday := ahead(monday)
	if toNextMonday == 0 {
		toNextMonday = 7
	}
	if p.day == nil {
		return today, roll{kind: rollDays, days: 1}, true
	}
	switch d := *p.day; d.kind {
	case dayToday:
		return today, roll{}, true
	case dayTomorrow:
		return days(1), roll{}, true
	case dayNextWeek:
		return days(toNextMonday), roll{}, true
	case dayNextMonth:
		return gregorian.AddMonths(today, 1, r.loc), roll{}, true
	case dayWeekend:
		return days(ahead(saturday)), roll{kind: rollDays, days: 7}, true
	case dayWeekday:
		switch d.qualifier {
		case qualifierThis:
			return days(ahead(d.weekday)), roll{}, true
		case qualifierNext:
			fromMonday := (d.weekday - monday + 7) % 7
			return days(toNextMonday + fromMonday), roll{}, true
		default:
			// A bare weekday that is today means next week's, unless a time says otherwise.
			offset := ahead(d.weekday)
			if offset == 0 && p.time == nil {
				offset = 7
			}
			return days(offset), roll{kind: rollDays, days: 7}, true
		}
	case dayMonthDay:
		day, ok := r.existingDay(int64(gregorian.WallOf(today, r.loc).Year), d.month, d.day)
		return day, roll{kind: rollYear}, ok
	case dayMonthDayYear:
		day, ok := r.existingDay(d.year, d.month, d.day)
		return day, roll{}, ok
	case dayFraction:
		month, dayOfMonth := d.second, d.first
		if r.monthFirst {
			month, dayOfMonth = d.first, d.second
		}
		day, ok := r.existingDay(int64(gregorian.WallOf(today, r.loc).Year), month, dayOfMonth)
		return day, roll{kind: rollYear}, ok
	case dayDaysAhead:
		if d.count > maximumDaysAhead {
			return time.Time{}, roll{}, false
		}
		return days(int(d.count)), roll{}, true
	case dayMonthsAhead:
		if d.count > maximumMonthsAhead {
			return time.Time{}, roll{}, false
		}
		return gregorian.AddMonths(today, int(d.count), r.loc), roll{}, true
	}
	return time.Time{}, roll{}, false
}

// existingDay is the start of year-month-day, or false when it doesn't exist ("feb 30", or "feb 29" outside a leap
// year).
func (r resolver) existingDay(year, month, dayOfMonth int64) (time.Time, bool) {
	if year < 1 || year > 9999 || month < 1 || month > 12 || dayOfMonth < 1 || dayOfMonth > 31 ||
		!gregorian.ValidDate(int(year), int(month), int(dayOfMonth)) {
		return time.Time{}, false
	}
	at := gregorian.At(gregorian.Wall{Year: int(year), Month: int(month), Day: int(dayOfMonth)}, r.loc)
	return gregorian.StartOfDay(at, r.loc), true
}

// wallClock is t on day's calendar day, in local wall-clock terms (`date(bySettingHour:minute:second:of:)`, a
// repeated time's first occurrence); false when a clock change skips it that day.
func (r resolver) wallClock(t timeOfDay, day time.Time) (time.Time, bool) {
	on := gregorian.WallOf(day, r.loc)
	date := gregorian.At(gregorian.Wall{Year: on.Year, Month: on.Month, Day: on.Day, Hour: int(t.hour), Minute: int(t.minute)}, r.loc)
	w := gregorian.WallOf(date, r.loc)
	if int64(w.Hour) != t.hour || int64(w.Minute) != t.minute || w.Year != on.Year || w.Month != on.Month || w.Day != on.Day {
		return time.Time{}, false
	}
	return date, true
}
