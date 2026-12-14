// Package gregorian is the calendar arithmetic the apps' grammars did with Foundation's Gregorian `Calendar` in a
// time zone: the start of a day, a wall-clock time on a day, and adding days, weeks, months or years while keeping the
// wall clock. The search grammar (core/policy/searchquery) and Remind Me's (core/policy/reminderdate) share it, so the
// two read daylight-saving edges the same way Swift did:
//
//   - A wall time that a clock change repeats resolves to its first occurrence (`date(from:)`, `startOfDay`,
//     `date(bySettingHour:)`). Adding to a date keeps the source's UTC offset when the result can have it, as
//     Foundation does: a week back from 01:30 EST lands on 01:30 EST, not EDT.
//   - A wall time that a clock change skips moves forward by the gap: 02:30 on a spring-forward day is 03:30.
//
// Days are proleptic Gregorian. Foundation switches to the Julian calendar before 1582-10-15, which is why the
// grammars accept nothing earlier (searchquery.MinimumSupportedDate); from that day on every calendar names the same
// days. The zone rules come from the Go runtime's tzdata, which the core embeds (core/cmd/libplainpostcore).
//
// Behaviour pinned against Foundation on macOS 26 (2026-11-10): Europe/Berlin and America/New_York repeated and
// skipped hours for day, week, month and year adds from either offset; America/Havana's repeated midnight (2024);
// America/Sao_Paulo's skipped midnight; Pacific/Apia's skipped day.
package gregorian

import (
	"time"
)

// Wall is a civil date and time with no zone: what a calendar's components say.
type Wall struct {
	Year, Month, Day, Hour, Minute, Second int
}

// seconds is the wall time as seconds since the epoch, read as if it were UTC.
func (w Wall) seconds() int64 {
	return time.Date(w.Year, time.Month(w.Month), w.Day, w.Hour, w.Minute, w.Second, 0, time.UTC).Unix()
}

// WallOf is t's wall clock in loc.
func WallOf(t time.Time, loc *time.Location) Wall {
	local := t.In(loc)
	return Wall{local.Year(), int(local.Month()), local.Day(), local.Hour(), local.Minute(), local.Second()}
}

// DaysIn is the length of month in year (proleptic Gregorian).
func DaysIn(year, month int) int {
	return time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// ValidDate reports whether year-month-day names a day (`DateComponents.isValidDate`).
func ValidDate(year, month, day int) bool {
	return month >= 1 && month <= 12 && day >= 1 && day <= DaysIn(year, month)
}

// AddCivilDays is the civil date n days after year-month-day.
func AddCivilDays(year, month, day, n int) (int, int, int) {
	d := time.Date(year, time.Month(month), day+n, 12, 0, 0, 0, time.UTC)
	return d.Year(), int(d.Month()), d.Day()
}

// AddCivilMonths is the civil date n months after year-month-day, the day clamped to the month's length (Jan 31 + 1
// month is Feb 28 or 29), as Foundation's month and year addition does.
func AddCivilMonths(year, month, day, n int) (int, int, int) {
	total := year*12 + (month - 1) + n
	y, m := floorDiv(total, 12), total-floorDiv(total, 12)*12+1
	return y, m, min(day, DaysIn(y, m))
}

// Weekday is year-month-day's weekday, Sunday 1 to Saturday 7 (`Calendar.component(.weekday, …)`).
func Weekday(year, month, day int) int {
	return int(time.Date(year, time.Month(month), day, 12, 0, 0, 0, time.UTC).Weekday()) + 1
}

// At is the instant of w in loc (`Calendar.date(from:)`): a repeated wall time is its first occurrence, a skipped one
// moves forward by the gap.
func At(w Wall, loc *time.Location) time.Time {
	return time.Unix(resolveFirst(w.seconds(), loc), 0).In(loc)
}

// StartOfDay is the first instant of t's day in loc (`Calendar.startOfDay(for:)`). A day whose midnight is skipped
// starts when the clock jumps.
func StartOfDay(t time.Time, loc *time.Location) time.Time {
	w := WallOf(t, loc)
	return At(Wall{Year: w.Year, Month: w.Month, Day: w.Day}, loc)
}

// AddDays is t moved n days on the wall clock (`Calendar.date(byAdding: .day, …)`; a week is 7 days).
func AddDays(t time.Time, n int, loc *time.Location) time.Time {
	w := WallOf(t, loc)
	y, m, d := AddCivilDays(w.Year, w.Month, w.Day, n)
	return keepingOffset(t, Wall{y, m, d, w.Hour, w.Minute, w.Second}, loc)
}

// AddMonths is t moved n months on the wall clock, the day clamped to the month's length
// (`Calendar.date(byAdding: .month, …)`; a year is 12 months).
func AddMonths(t time.Time, n int, loc *time.Location) time.Time {
	w := WallOf(t, loc)
	y, m, d := AddCivilMonths(w.Year, w.Month, w.Day, n)
	return keepingOffset(t, Wall{y, m, d, w.Hour, w.Minute, w.Second}, loc)
}

// keepingOffset is target in loc, preferring source's UTC offset, and keeps source's fraction of a second. It is
// ICU's wall-time-invariant add, which Foundation's Gregorian calendar keeps: move by the wall-clock difference at
// the source's offset; if the zone has another offset there, shift by the difference, taken modulo a day (so a zone
// that skips a whole day, as Samoa did on 2011-12-30, lands a day later instead); and if that doesn't give the time
// of day back (a skipped hour), take the later instant.
func keepingOffset(source time.Time, target Wall, loc *time.Location) time.Time {
	local := source.In(loc)
	_, sourceOffset := local.Zone()
	timeOfDay := local.Hour()*3600 + local.Minute()*60 + local.Second()
	t := target.seconds() - int64(sourceOffset)
	result := t
	if newOffset := offsetAt(t, loc); newOffset != sourceOffset {
		adjust := int64(sourceOffset-newOffset) % 86400 // Go's % truncates toward zero, as ICU's does
		if adjust != 0 {
			adjusted := t + adjust
			result = adjusted
			if secondsInDay(adjusted, loc) != timeOfDay && adjust < 0 {
				result = t
			}
		}
	}
	return time.Unix(result, int64(source.Nanosecond())).In(loc)
}

func secondsInDay(unix int64, loc *time.Location) int {
	local := time.Unix(unix, 0).In(loc)
	return local.Hour()*3600 + local.Minute()*60 + local.Second()
}

// resolveFirst is the earliest instant whose wall clock in loc is wall, or, for a skipped wall time, wall read with
// the offset in force before the gap.
func resolveFirst(wall int64, loc *time.Location) int64 {
	// Every offset in force within a day and a half either side: a UTC offset is under 16 hours.
	const span = 36 * 3600
	type zone struct {
		offset int
		end    int64 // the zone's last instant + 1; 0 when it runs on
	}
	var zones []zone
	t := time.Unix(wall-span, 0).In(loc)
	for range 64 {
		_, offset := t.Zone()
		_, end := t.ZoneBounds()
		z := zone{offset: offset}
		if !end.IsZero() {
			z.end = end.Unix()
		}
		zones = append(zones, z)
		if z.end == 0 || z.end > wall+span {
			break
		}
		t = end.In(loc)
	}
	found := false
	var first int64
	for _, z := range zones {
		candidate := wall - int64(z.offset)
		if offsetAt(candidate, loc) == z.offset && (!found || candidate < first) {
			first, found = candidate, true
		}
	}
	if found {
		return first
	}
	for i := 0; i+1 < len(zones); i++ {
		jump := zones[i].end
		if jump+int64(zones[i].offset) <= wall && wall < jump+int64(zones[i+1].offset) {
			return wall - int64(zones[i].offset)
		}
	}
	return wall - int64(offsetAt(wall-int64(offsetAt(wall, loc)), loc))
}

func offsetAt(unix int64, loc *time.Location) int {
	_, offset := time.Unix(unix, 0).In(loc).Zone()
	return offset
}

func floorDiv(a, b int) int {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}
