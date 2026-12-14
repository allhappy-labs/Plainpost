package reminderdate

import "math/bits"

type dayKind int

const (
	dayToday dayKind = iota
	dayTomorrow
	dayNextWeek
	dayNextMonth
	dayWeekend
	dayWeekday // weekday, qualifier
	dayMonthDay
	dayMonthDayYear
	dayFraction
	dayDaysAhead
	dayMonthsAhead
	// daySeconds: minutes and hours, added exactly, so no time of day may join them.
	daySeconds
)

type qualifier int

const (
	qualifierNone qualifier = iota
	qualifierThis
	qualifierNext
)

type day struct {
	kind      dayKind
	weekday   int // Sunday 1 to Saturday 7
	qualifier qualifier
	month     int64
	day       int64
	year      int64
	first     int64 // fraction
	second    int64
	count     int64 // days, months or seconds ahead
}

type timeOfDay struct{ hour, minute int64 }

type phrase struct {
	day  *day
	time *timeOfDay
	// "fri, nov 6": the weekday only checks the date. If they disagree, nothing is guessed.
	weekdayOfDate int
}

var (
	weekdays = map[string]int{
		"sunday": 1, "sun": 1, "monday": 2, "mon": 2, "tuesday": 3, "tue": 3, "tues": 3, "wednesday": 4, "wed": 4,
		"thursday": 5, "thu": 5, "thur": 5, "thurs": 5, "friday": 6, "fri": 6, "saturday": 7, "sat": 7,
	}
	months = map[string]int64{
		"january": 1, "jan": 1, "february": 2, "feb": 2, "march": 3, "mar": 3, "april": 4, "apr": 4, "may": 5,
		"june": 6, "jun": 6, "july": 7, "jul": 7, "august": 8, "aug": 8, "september": 9, "sep": 9, "sept": 9,
		"october": 10, "oct": 10, "november": 11, "nov": 11, "december": 12, "dec": 12,
	}
	tonight  = timeOfDay{20, 0}
	endOfDay = timeOfDay{17, 0}
	dayparts = map[string]timeOfDay{
		"morning": {8, 0}, "afternoon": {13, 0}, "evening": {18, 0}, "night": tonight,
	}
	namedTimes = map[string]timeOfDay{"noon": {12, 0}, "midnight": {0, 0}}
	// "2h", "1d", "1w": no "in", and only the units that can't be misread.
	shortUnits = map[string]bool{"h": true, "d": true, "w": true}
	countWords = map[string]int64{
		"a": 1, "an": 1, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8,
		"nine": 9, "ten": 10, "eleven": 11, "twelve": 12,
	}
)

type unitKind int

const (
	unitSeconds unitKind = iota
	unitDays
	unitMonths
)

type unit struct {
	kind  unitKind
	scale int64
}

var units = map[string]unit{
	"min": {unitSeconds, 60}, "mins": {unitSeconds, 60}, "minute": {unitSeconds, 60}, "minutes": {unitSeconds, 60},
	"h": {unitSeconds, 3600}, "hr": {unitSeconds, 3600}, "hrs": {unitSeconds, 3600},
	"hour": {unitSeconds, 3600}, "hours": {unitSeconds, 3600},
	"d": {unitDays, 1}, "day": {unitDays, 1}, "days": {unitDays, 1},
	"w": {unitDays, 7}, "week": {unitDays, 7}, "weeks": {unitDays, 7},
	"month": {unitMonths, 1}, "months": {unitMonths, 1},
}

// grammar reads a date, then a time, in either order: each may appear once.
type grammar struct {
	tokens   []token
	position int
	result   phrase
	failed   bool
}

func (g *grammar) phrase() (phrase, bool) {
	saidTonight := false
	for g.position < len(g.tokens) {
		if word, ok := g.word(0); ok && word == "tonight" {
			if saidTonight || g.result.day != nil {
				return phrase{}, false
			}
			g.position++
			saidTonight = true
			g.result.day = &day{kind: dayToday}
		} else if !(g.takeTime() || g.takeDay()) {
			return phrase{}, false
		}
		if g.failed {
			return phrase{}, false
		}
	}
	if saidTonight {
		if g.result.time == nil {
			t := tonight
			g.result.time = &t
		}
		if g.result.time.hour < tonightEarliestHour {
			return phrase{}, false
		}
	}
	if g.result.day != nil && g.result.day.kind == daySeconds && g.result.time != nil {
		return phrase{}, false
	}
	return g.result, true
}

func (g *grammar) word(offset int) (string, bool) {
	index := g.position + offset
	if index >= len(g.tokens) || g.tokens[index].kind != tokenWord {
		return "", false
	}
	return g.tokens[index].word, true
}

func (g *grammar) wordIs(offset int, value string) bool {
	word, ok := g.word(offset)
	return ok && word == value
}

// setTime and setDay take a part; a second one fails the phrase (and reports it taken, so the loop stops there).
func (g *grammar) setTime(t timeOfDay, consuming int) bool {
	if g.result.time != nil {
		g.failed = true
		return true
	}
	g.result.time = &t
	g.position += consuming
	return true
}

func (g *grammar) setDay(d day, consuming int) bool {
	if g.result.day != nil {
		g.failed = true
		return true
	}
	g.result.day = &d
	g.position += consuming
	return true
}

func meridianTime(hour, minute int64, meridian string) timeOfDay {
	t := timeOfDay{hour: hour % 12, minute: minute}
	if meridian == "pm" {
		t.hour += 12
	}
	return t
}

// takeTime takes a time at the cursor, after an optional "at". Dayparts don't take "at".
func (g *grammar) takeTime() bool {
	start := 0
	if g.wordIs(0, "at") {
		start = 1
	}
	if word, ok := g.word(start); ok {
		if t, ok := namedTimes[word]; ok {
			return g.setTime(t, start+1)
		}
	}
	if start == 0 {
		if word, ok := g.word(0); ok {
			if t, ok := dayparts[word]; ok {
				return g.setTime(t, 1)
			}
		}
	}
	if g.position+start >= len(g.tokens) {
		return false
	}
	meridian, hasMeridian := g.word(start + 1)
	hasMeridian = hasMeridian && (meridian == "am" || meridian == "pm")
	switch t := g.tokens[g.position+start]; t.kind {
	case tokenClock:
		if t.minute >= 60 {
			return false
		}
		if hasMeridian {
			if t.hour < 1 || t.hour > 12 {
				return false
			}
			return g.setTime(meridianTime(t.hour, t.minute, meridian), start+2)
		}
		if !t.unambiguous || t.hour >= 24 {
			return false
		}
		return g.setTime(timeOfDay{t.hour, t.minute}, start+1)
	case tokenNumber:
		if !hasMeridian || t.number < 1 || t.number > 12 {
			return false
		}
		return g.setTime(meridianTime(t.number, 0, meridian), start+2)
	default:
		return false
	}
}

func (g *grammar) takeDay() bool {
	switch t := g.tokens[g.position]; t.kind {
	case tokenFraction:
		return g.setDay(day{kind: dayFraction, first: t.first, second: t.second}, 1)
	case tokenNumber:
		if unit, ok := g.word(1); ok && shortUnits[unit] {
			return g.takeOffset(0)
		}
		return g.takeDayBeforeMonth(t.number)
	case tokenClock:
		return false
	default:
		return g.takeDayStartingWith(t.word)
	}
}

// takeDayBeforeMonth: "3 nov", "3rd nov", "3rd of nov".
func (g *grammar) takeDayBeforeMonth(dayOfMonth int64) bool {
	next := 1
	hasOrdinal := false
	if g.wordIs(next, ordinalSuffix(dayOfMonth)) {
		next++
		hasOrdinal = true
	}
	if g.wordIs(next, "of") {
		if !hasOrdinal {
			return false
		}
		next++
	}
	name, ok := g.word(next)
	if !ok {
		return false
	}
	month, ok := months[name]
	if !ok {
		return false
	}
	if year, ok := g.year(next + 1); ok {
		return g.setDay(day{kind: dayMonthDayYear, month: month, day: dayOfMonth, year: year}, next+2)
	}
	return g.setDay(day{kind: dayMonthDay, month: month, day: dayOfMonth}, next+1)
}

func (g *grammar) takeDayStartingWith(word string) bool {
	switch word {
	case "today":
		return g.setDay(day{kind: dayToday}, 1)
	case "tomorrow", "tmrw":
		return g.setDay(day{kind: dayTomorrow}, 1)
	case "weekend":
		return g.setDay(day{kind: dayWeekend}, 1)
	case "in":
		return g.takeOffset(1)
	case "eod":
		if g.result.day != nil || g.result.time != nil {
			return false
		}
		t := endOfDay
		g.result.day, g.result.time = &day{kind: dayToday}, &t
		g.position++
		return true
	case "this":
		next, ok := g.word(1)
		if !ok {
			return false
		}
		if next == "weekend" {
			return g.setDay(day{kind: dayWeekend}, 2)
		}
		if weekday, ok := weekdays[next]; ok {
			return g.setDay(day{kind: dayWeekday, weekday: weekday, qualifier: qualifierThis}, 2)
		}
		if t, ok := dayparts[next]; ok && g.result.day == nil && g.result.time == nil {
			g.result = phrase{day: &day{kind: dayToday}, time: &t}
			g.position += 2
			return true
		}
		return false
	case "next":
		next, ok := g.word(1)
		if !ok {
			return false
		}
		switch next {
		case "week":
			return g.setDay(day{kind: dayNextWeek}, 2)
		case "month":
			return g.setDay(day{kind: dayNextMonth}, 2)
		}
		if weekday, ok := weekdays[next]; ok {
			return g.setDay(day{kind: dayWeekday, weekday: weekday, qualifier: qualifierNext}, 2)
		}
		return false
	}
	if weekday, ok := weekdays[word]; ok {
		if g.dateFollowsWeekday() {
			if g.result.weekdayOfDate != 0 {
				return false
			}
			g.result.weekdayOfDate = weekday
			g.position++
			return g.takeDay()
		}
		return g.setDay(day{kind: dayWeekday, weekday: weekday, qualifier: qualifierNone}, 1)
	}
	if month, ok := months[word]; ok {
		return g.takeMonthThenDay(month)
	}
	return false
}

// dateFollowsWeekday: after a weekday, a month, or a day number and then a month ("fri nov 6", "fri 6 nov",
// "fri 6th of nov").
func (g *grammar) dateFollowsWeekday() bool {
	if next, ok := g.word(1); ok {
		if _, ok := months[next]; ok {
			return true
		}
	}
	if g.position+1 >= len(g.tokens) || g.tokens[g.position+1].kind != tokenNumber {
		return false
	}
	for offset := 2; offset <= 4; offset++ {
		if word, ok := g.word(offset); ok {
			if _, ok := months[word]; ok {
				return true
			}
		}
	}
	return false
}

// year is a four-digit year: a shorter number ("nov 3 27") could be anything.
func (g *grammar) year(offset int) (int64, bool) {
	index := g.position + offset
	if index >= len(g.tokens) || g.tokens[index].kind != tokenNumber {
		return 0, false
	}
	year := g.tokens[index].number
	return year, year >= 1000 && year <= 9999
}

// takeMonthThenDay: "nov 3", "nov 3rd", "nov 3 2027"; "nov 3pm" is a month and a time, so no day.
func (g *grammar) takeMonthThenDay(month int64) bool {
	if g.position+1 >= len(g.tokens) || g.tokens[g.position+1].kind != tokenNumber {
		return false
	}
	dayOfMonth := g.tokens[g.position+1].number
	hasOrdinal := g.wordIs(2, ordinalSuffix(dayOfMonth))
	if g.wordIs(2, "am") || g.wordIs(2, "pm") {
		return false
	}
	end := 2
	if hasOrdinal {
		end = 3
	}
	if year, ok := g.year(end); ok {
		return g.setDay(day{kind: dayMonthDayYear, month: month, day: dayOfMonth, year: year}, end+1)
	}
	return g.setDay(day{kind: dayMonthDay, month: month, day: dayOfMonth}, end)
}

// takeOffset: a count at countAt, then its unit: "in 3 days", or "3d" with no "in".
func (g *grammar) takeOffset(countAt int) bool {
	if g.position+countAt+1 >= len(g.tokens) {
		return false
	}
	count, ok := g.count(countAt)
	if !ok || count <= 0 {
		return false
	}
	name, ok := g.word(countAt + 1)
	if !ok {
		return false
	}
	u, ok := units[name]
	if !ok {
		return false
	}
	consumed := countAt + 2
	switch u.kind {
	case unitSeconds, unitDays:
		hi, total := bits.Mul64(uint64(count), uint64(u.scale))
		if hi != 0 || total > 1<<63-1 {
			return false
		}
		kind := daySeconds
		if u.kind == unitDays {
			kind = dayDaysAhead
		}
		return g.setDay(day{kind: kind, count: int64(total)}, consumed)
	default:
		return g.setDay(day{kind: dayMonthsAhead, count: count}, consumed)
	}
}

func (g *grammar) count(offset int) (int64, bool) {
	switch t := g.tokens[g.position+offset]; t.kind {
	case tokenNumber:
		return t.number, true
	case tokenWord:
		count, ok := countWords[t.word]
		return count, ok
	default:
		return 0, false
	}
}

func ordinalSuffix(number int64) string {
	if tens := number % 100; tens >= 11 && tens <= 13 {
		return "th"
	}
	switch number % 10 {
	case 1:
		return "st"
	case 2:
		return "nd"
	case 3:
		return "rd"
	default:
		return "th"
	}
}
