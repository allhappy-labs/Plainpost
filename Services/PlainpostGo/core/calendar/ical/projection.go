package calendarical

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/emersion/go-ical"
	rrule "github.com/teambition/rrule-go"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
)

const maxSteps = 100000
const maxOccurrences = 10000

type expansion struct {
	ctx   context.Context
	steps int
}

func (x *expansion) step() error {
	if err := x.ctx.Err(); err != nil {
		return err
	}
	x.steps++
	if x.steps > maxSteps {
		return errors.New("recurrence_limit")
	}
	return nil
}

// Project expands complete resources; any failure discards the partial result.
// An unresolved timezone or unsupported RANGE is an explicit projection issue.
// Provider layers must retain that issue and must not grant edit capabilities.
func Project(ctx context.Context, doc Document, key calendar.EventKey, window calendar.Window) ([]calendar.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := calendar.ValidateWindow(window); err != nil {
		return nil, err
	}
	if doc.Calendar == nil {
		return nil, errors.New("invalid_calendar")
	}
	x := &expansion{ctx: ctx}
	resolver := newResolver(doc, window.Timezone, window.End.Year()+2, x)
	masters := map[string]*ical.Component{}
	overrides := map[string][]*ical.Component{}
	for _, e := range doc.Calendar.Events() {
		if err := x.step(); err != nil {
			return nil, err
		}
		uid := textProp(e.Component, "UID")
		if uid == "" {
			return nil, errors.New("missing_uid")
		}
		if err := resolver.check(e.Component); err != nil {
			return nil, err
		}
		if e.Props.Get("RECURRENCE-ID") != nil {
			overrides[uid] = append(overrides[uid], e.Component)
		} else {
			if masters[uid] != nil {
				return nil, errors.New("ambiguous_calendar")
			}
			masters[uid] = e.Component
		}
	}
	var out []calendar.Event
	// One revision per resource (callers replace it with the stored ETag); hashing
	// the raw document per occurrence cost seconds for a large recurring resource.
	revSum := sha256.Sum256(doc.Raw)
	rev := hex.EncodeToString(revSum[:])
	appendEvent := func(c *ical.Component, rid string, start, end time.Time, prop *ical.Prop, recurring bool) error {
		if strings.EqualFold(rawProp(c, "STATUS"), "CANCELLED") {
			return nil
		}
		if !start.Before(window.End) || !end.After(window.Start) {
			return nil
		}
		if len(out) >= maxOccurrences {
			return errors.New("recurrence_limit")
		}
		eventKey := key
		eventKey.UID = textProp(c, "UID")
		eventKey.Organizer = address(rawProp(c, "ORGANIZER"))
		eventKey.RecurrenceID = rid
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s", key.Account, key.Connection, key.Calendar, key.ProviderID, eventKey.UID, eventKey.Organizer, rid)))
		seq, _ := strconv.ParseUint(rawProp(c, "SEQUENCE"), 10, 64)
		out = append(out, calendar.Event{ID: calendar.EventID(hex.EncodeToString(sum[:])), Key: eventKey, Revision: rev, Sequence: seq, Stamp: rawProp(c, "DTSTAMP"), Title: textProp(c, "SUMMARY"), Location: textProp(c, "LOCATION"), Notes: textProp(c, "DESCRIPTION"), Start: resolver.wire(start, prop), End: resolver.wire(end, prop), Recurring: recurring})
		return nil
	}
	for uid, master := range masters {
		start, end, err := resolver.interval(master)
		if err != nil {
			return nil, err
		}
		prop := master.Props.Get("DTSTART")
		recurring := master.Props.Get("RRULE") != nil || master.Props.Get("RDATE") != nil || len(overrides[uid]) > 0
		replacements := map[int64]*ical.Component{}
		for _, c := range overrides[uid] {
			rid, err := resolver.parse(c.Props.Get("RECURRENCE-ID"))
			if err != nil {
				return nil, err
			}
			if replacements[rid.Unix()] != nil {
				return nil, errors.New("ambiguous_calendar")
			}
			replacements[rid.Unix()] = c
		}
		dates, err := expandDates(master, start, window.End, resolver, x)
		if err != nil {
			return nil, err
		}
		for _, slot := range dates.slots {
			if err := x.step(); err != nil {
				return nil, err
			}
			if replacements[slot.Unix()] != nil {
				continue
			}
			rid := ""
			if recurring {
				// RDATE may carry a different timezone than DTSTART. Generated
				// identities must use DTSTART's zone, as edit/reply do when
				// interpreting that identity as an original recurrence slot.
				rid = identityTime(slot.In(start.Location()), prop)
			}
			finish := occurrenceEnd(start, end, slot, prop)
			if duration := master.Props.Get("DURATION"); duration != nil {
				finish, err = durationEnd(slot, duration)
				if err != nil {
					return nil, err
				}
			}
			if periodEnd, ok := dates.ends[slot.Unix()]; ok {
				finish = periodEnd
			}
			if err := appendEvent(master, rid, slot, finish, prop, recurring); err != nil {
				return nil, err
			}
		}
		// Overrides are independent of the original slot's window membership.
		for _, c := range overrides[uid] {
			if strings.EqualFold(rawProp(c, "STATUS"), "CANCELLED") {
				continue
			}
			s, e, err := resolver.interval(c)
			if err != nil {
				return nil, err
			}
			if err := appendEvent(c, rawProp(c, "RECURRENCE-ID"), s, e, c.Props.Get("DTSTART"), true); err != nil {
				return nil, err
			}
		}
	}
	for uid, exceptions := range overrides {
		if masters[uid] != nil {
			continue
		}
		for _, c := range exceptions {
			if strings.EqualFold(rawProp(c, "STATUS"), "CANCELLED") {
				continue
			}
			s, e, err := resolver.interval(c)
			if err != nil {
				return nil, err
			}
			if err := appendEvent(c, rawProp(c, "RECURRENCE-ID"), s, e, c.Props.Get("DTSTART"), true); err != nil {
				return nil, err
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Start.Value == b.Start.Value {
			return a.ID < b.ID
		}
		return a.Start.Value < b.Start.Value
	})
	// Sort by actual instants, including events originating in different zones.
	view, _ := resolver.location("")
	sort.SliceStable(out, func(i, j int) bool {
		return wireInstantIn(out[i].Start, view).Before(wireInstantIn(out[j].Start, view))
	})
	return out, nil
}
func wireInstant(v calendar.CalendarTime) time.Time { return wireInstantIn(v, time.UTC) }

// wireInstantIn places a floating value in the view location.
func wireInstantIn(v calendar.CalendarTime, view *time.Location) time.Time {
	if t, err := time.Parse(time.RFC3339, v.Value); err == nil {
		return t
	}
	loc, err := loadZone(v.Timezone)
	if err != nil || v.Timezone == "" {
		loc = view
	}
	if loc == nil {
		loc = time.UTC
	}
	layout := "2006-01-02T15:04:05"
	if v.Kind == "date" {
		layout = "2006-01-02"
	}
	t, _ := time.Parse(layout, v.Value)
	return calendar.WallInstant(t, loc)
}
func address(s string) string {
	if len(s) >= 7 && strings.EqualFold(s[:7], "mailto:") {
		return s[7:]
	}
	return s
}
func isDate(p *ical.Prop) bool {
	return p != nil && (p.Params.Get("VALUE") == "DATE" || len(p.Value) == 8)
}
func identityTime(t time.Time, p *ical.Prop) string {
	if isDate(p) {
		return t.Format("20060102")
	}
	if strings.HasSuffix(p.Value, "Z") {
		return t.UTC().Format("20060102T150405Z")
	}
	return t.In(t.Location()).Format("20060102T150405")
}
func occurrenceEnd(start, end, slot time.Time, p *ical.Prop) time.Time {
	if isDate(p) {
		a := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
		b := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
		y, m, d := slot.Date()
		return calendar.WallDay(y, m, d+int(b.Sub(a)/(24*time.Hour)), slot.Location())
	}
	return slot.Add(end.Sub(start))
}

type recurrenceDates struct {
	slots []time.Time
	ends  map[int64]time.Time
}

func expandDates(c *ical.Component, start, until time.Time, r *zoneResolver, x *expansion) (*recurrenceDates, error) {
	ends := map[int64]time.Time{}
	dates := map[int64]time.Time{start.Unix(): start}
	if len(c.Props.Values("RRULE")) > 1 {
		return nil, errors.New("unsupported_recurrence")
	}
	if p := c.Props.Get("RRULE"); p != nil {
		var generated []time.Time
		startGenerated := false
		if err := iterateRule(p.Value, start, dtstartWall(c.Props.Get("DTSTART"), start), until, x, func(t time.Time) error {
			// A slot is its wall time's first instant (a fold's first occurrence, as
			// EXDATE and RECURRENCE-ID read it); DTSTART's own slot keeps the exact
			// instant supplied, which may be a fold's second side.
			if t.Equal(calendar.WallInstant(start, start.Location())) {
				t = start
				startGenerated = true
			}
			generated = append(generated, t)
			return nil
		}); err != nil {
			return nil, err
		}
		// DTSTART always counts as the first occurrence (RFC 5545 §3.8.5.3; RFC 8984
		// §4.3.3.1 "even if it would normally not match the rule"): one off its rule
		// takes one of COUNT's places, so the rule's last slot goes.
		if count := ruleCount(p.Value); count > 0 && !startGenerated && len(generated) == count {
			generated = generated[:count-1]
		}
		for _, t := range generated {
			dates[t.Unix()] = t
		}
	}
	for _, p := range c.Props.Values("RDATE") {
		for _, value := range strings.Split(p.Value, ",") {
			if err := x.step(); err != nil {
				return nil, err
			}
			q := p
			q.Value = value
			periodEnd := ""
			if p.Params.Get("VALUE") == "PERIOD" {
				parts := strings.Split(value, "/")
				if len(parts) != 2 {
					return nil, errors.New("invalid_recurrence")
				}
				q.Value = parts[0]
				periodEnd = parts[1]
				q.Params = make(ical.Params)
				for k, v := range p.Params {
					q.Params[k] = v
				}
				q.Params.Set("VALUE", "DATE-TIME")
			}
			t, err := r.parse(&q)
			if err != nil {
				return nil, err
			}
			if periodEnd != "" {
				var finish time.Time
				if strings.HasPrefix(periodEnd, "P") || strings.HasPrefix(periodEnd, "+P") {
					duration := ical.NewProp("DURATION")
					duration.Value = periodEnd
					finish, err = durationEnd(t, duration)
				} else {
					q.Value = periodEnd
					finish, err = r.parse(&q)
				}
				if err != nil || !finish.After(t) {
					return nil, errors.New("invalid_recurrence")
				}
				ends[t.Unix()] = finish
			}
			dates[t.Unix()] = t
		}
	}
	for _, p := range c.Props.Values("EXDATE") {
		for _, value := range strings.Split(p.Value, ",") {
			if err := x.step(); err != nil {
				return nil, err
			}
			q := p
			q.Value = value
			t, err := r.parse(&q)
			if err != nil {
				return nil, err
			}
			if isDate(&q) && !isDate(c.Props.Get("DTSTART")) {
				// A DATE exception on a timed series removes every slot starting that
				// day in the series' zone. RFC 5545 §3.8.5.1 allows the DATE type
				// without saying what it matches; libical excludes the whole day.
				day := t.Format("20060102")
				for unix, slot := range dates {
					if slot.In(start.Location()).Format("20060102") == day {
						delete(dates, unix)
					}
				}
				continue
			}
			delete(dates, t.Unix())
		}
	}
	out := make([]time.Time, 0, len(dates))
	for _, t := range dates {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return &recurrenceDates{slots: out, ends: ends}, nil
}

// iterateRule visits a rule's slots up to until, each the instant its wall time
// means in start's zone (calendar.WallInstant: a skipped time past the gap, a
// repeated one its first occurrence; RFC 5545 §3.3.10 reads a computed local time
// as §3.3.5 reads an explicit one). rrule-go builds slots with time.Date, which
// resolves a skipped time either side of the gap (an hour early west of UTC), so
// the rule runs on wall clocks in UTC and each slot is placed afterwards.
// A finite UNTIL and conservative period budget also bound work performed inside
// one library Iterator call when filters produce no occurrences.
//
// wall is DTSTART's own wall clock: the rule repeats it, so a DTSTART in a gap
// (02:30 read as 03:30) still recurs at 02:30 on the days that have one.
//
// Any panic inside rrule-go is the rule's fault, not the process's: it ends this
// rule as invalid_recurrence, as Decode does for go-ical.
func iterateRule(value string, start, wall, until time.Time, x *expansion, visit func(time.Time) error) (err error) {
	if err := x.ctx.Err(); err != nil {
		return err
	}
	inLibrary := false
	defer func() {
		if inLibrary {
			if recover() != nil {
				err = errors.New("invalid_recurrence")
			}
		}
	}()
	loc := start.Location()
	inLibrary = true
	option, err := rrule.StrToROptionInLocation(value, time.UTC)
	inLibrary = false
	if err != nil {
		return errors.New("invalid_recurrence")
	}
	if err := ruleValidation(option); err != nil {
		return err
	}
	var exactUntil time.Time
	if utcUntil(value) {
		// A UTC UNTIL bounds instants; the wall-clock bound below only has to
		// reach past it (an offset change moves the wall clock by hours at most).
		exactUntil = option.Until
		option.Until = wallClock(option.Until.In(loc)).Add(3 * time.Hour)
	}
	start = wallClock(wall)
	option.Dtstart = start
	if wallUntil := wallClock(until.In(loc)).Add(3 * time.Hour); option.Until.IsZero() || option.Until.After(wallUntil) {
		option.Until = wallUntil
	}
	if option.Until.Before(start) {
		return nil
	}
	interval := option.Interval
	if interval < 1 {
		interval = 1
	}
	var periods int64
	seconds := option.Until.Unix() - start.Unix()
	switch option.Freq {
	case rrule.YEARLY:
		periods = int64(option.Until.Year() - start.Year() + 1)
	case rrule.MONTHLY:
		periods = int64((option.Until.Year()-start.Year())*12 + int(option.Until.Month()-start.Month()) + 1)
	case rrule.WEEKLY:
		periods = seconds/(7*86400) + 1
	case rrule.DAILY:
		periods = seconds/86400 + 1
	case rrule.HOURLY:
		periods = seconds/3600 + 1
	case rrule.MINUTELY:
		periods = seconds/60 + 1
	case rrule.SECONDLY:
		periods = seconds + 1
	default:
		return errors.New("invalid_recurrence")
	}
	periods = periods/int64(interval) + 1
	if periods > int64(maxSteps-x.steps) {
		return errors.New("recurrence_limit")
	}
	// Reject a single period's cartesian time expansion before library allocation.
	combinations := 1
	for _, n := range []int{len(option.Byhour), len(option.Byminute), len(option.Bysecond)} {
		if n > 0 {
			combinations *= n
		}
		if combinations > maxSteps {
			return errors.New("recurrence_limit")
		}
	}
	// Account for periods which filters may skip inside the library, plus
	// candidate time combinations before any potentially large allocation. A
	// YEARLY rule with BYMONTH only has those months' days as candidates.
	if option.Freq == rrule.YEARLY && len(option.Bymonth) > 0 && len(option.Byweekno) == 0 && len(option.Byyearday) == 0 {
		combinations *= min(31*len(option.Bymonth), 366)
	} else if option.Freq == rrule.YEARLY {
		combinations *= 366
	} else if option.Freq == rrule.MONTHLY {
		combinations *= 31
	} else if option.Freq == rrule.WEEKLY {
		combinations *= 7
	}
	if int64(combinations)*periods > int64(maxSteps-x.steps) {
		return errors.New("recurrence_limit")
	}
	x.steps += int(periods) * combinations
	inLibrary = true
	rule, err := rrule.NewRRule(*option)
	inLibrary = false
	if err != nil {
		return errors.New("invalid_recurrence")
	}
	inLibrary = true
	next := rule.Iterator()
	inLibrary = false
	for {
		if err := x.step(); err != nil {
			return err
		}
		inLibrary = true
		wall, ok := next()
		inLibrary = false
		if !ok {
			break
		}
		// Placed slots aren't monotonic inside a gap (02:59 lands at 03:59, after
		// 03:00), so a slot past a bound is skipped, not the end; the library's
		// wall-clock UNTIL above ends the run.
		t := calendar.WallInstant(wall, loc)
		if t.After(until) || (!exactUntil.IsZero() && t.After(exactUntil)) {
			continue
		}
		if err := visit(t); err != nil {
			return err
		}
	}
	return nil
}

// ruleValidation is validateRuleParts; a test replaces it to reach the recover.
var ruleValidation = validateRuleParts

// validateRuleParts refuses what RFC 5545 §3.3.10 forbids before rrule-go sees
// it: rrule-go accepts any BYDAY ordinal up to ±53 and indexes past its day mask
// for one the period can't hold (FREQ=MONTHLY;BYDAY=10FR panics). An ordinal is
// only meaningful for MONTHLY and YEARLY, at most 5 inside a month (MONTHLY, or
// YEARLY with BYMONTH) and 53 inside a year, and not with YEARLY;BYWEEKNO.
func validateRuleParts(option *rrule.ROption) error {
	for i := range option.Byweekday {
		n := option.Byweekday[i].N()
		if n == 0 {
			continue
		}
		if n < 0 {
			n = -n
		}
		limit := 0
		switch option.Freq {
		case rrule.MONTHLY:
			limit = 5
		case rrule.YEARLY:
			switch {
			case len(option.Byweekno) > 0:
				limit = 0
			case len(option.Bymonth) > 0:
				limit = 5
			default:
				limit = 53
			}
		}
		if n > limit {
			return errors.New("invalid_recurrence")
		}
	}
	return nil
}

type zoneResolver struct {
	doc  Document
	view string
	year int
	x    *expansion
	// zones is the budget embedded VTIMEZONEs are built on: a zone's
	// observances are not the event's expansion, and an Outlook zone's 1601
	// observances must not use up the event's steps.
	zones *expansion
	cache map[string]*time.Location
}

// systemZones caches successful time.LoadLocation results by exact name;
// LoadLocation reads the zoneinfo file on every call and projection asks per
// event. Failures are not cached, so they keep LoadLocation's own error.
var systemZones sync.Map

func loadZone(name string) (*time.Location, error) {
	if cached, ok := systemZones.Load(name); ok {
		return cached.(*time.Location), nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, err
	}
	systemZones.Store(name, loc)
	return loc, nil
}

func newResolver(doc Document, view string, year int, x *expansion) *zoneResolver {
	return &zoneResolver{doc: doc, view: view, year: year, x: x, cache: map[string]*time.Location{}}
}
func (r *zoneResolver) location(name string) (*time.Location, error) {
	if name == "" {
		name = r.view
	}
	if loc := r.cache[name]; loc != nil {
		return loc, nil
	}
	loc, err := loadZone(name)
	if err != nil {
		loc, err = r.embedded(name)
	}
	if err != nil {
		return nil, err
	}
	r.cache[name] = loc
	return loc, nil
}
func (r *zoneResolver) parse(p *ical.Prop) (time.Time, error) {
	if p == nil {
		return time.Time{}, errors.New("missing_dtstart")
	}
	zone := p.Params.Get("TZID")
	layout := "20060102T150405"
	if isDate(p) {
		layout = "20060102"
	} else if strings.HasSuffix(p.Value, "Z") {
		layout = "20060102T150405Z"
		zone = "UTC"
	}
	loc, err := r.location(zone)
	if err != nil {
		return time.Time{}, err
	}
	t, err := time.Parse(layout, p.Value)
	if err != nil {
		return time.Time{}, errors.New("invalid_calendar_time")
	}
	if layout != "20060102T150405Z" {
		// A repeated local time means its first occurrence and a skipped one is
		// read with the offset before the gap (RFC 5545 §3.3.5); a date is the
		// zone's first instant that day, which a midnight gap moves to 01:00.
		t = calendar.WallInstant(t, loc)
	}
	return t, nil
}
func (r *zoneResolver) check(c *ical.Component) error {
	for _, p := range c.Props.Values("RECURRENCE-ID") {
		if p.Params.Get("RANGE") != "" {
			return errors.New("unsupported_range")
		}
	}
	for _, name := range []string{"DTSTART", "DTEND", "RECURRENCE-ID", "RDATE", "EXDATE"} {
		for _, p := range c.Props.Values(name) {
			if tz := p.Params.Get("TZID"); tz != "" {
				if _, err := r.location(tz); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
func (r *zoneResolver) interval(c *ical.Component) (time.Time, time.Time, error) {
	p := c.Props.Get("DTSTART")
	s, err := r.parse(p)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	var e time.Time
	if end := c.Props.Get("DTEND"); end != nil {
		if isDate(p) != isDate(end) {
			return s, e, errors.New("invalid_interval")
		}
		e, err = r.parse(end)
		if err == nil && e.Before(s) {
			// A DTSTART in a gap reads past it (02:30 is 03:30) and may pass a DTEND
			// just after the gap (03:15): keep the length the wall clocks give.
			if wall := dtstartWall(p, s); !wall.Equal(wallClock(s)) {
				e = s.Add(max(0, wallClock(e.In(s.Location())).Sub(wall)))
			}
		}
	} else if dur := c.Props.Get("DURATION"); dur != nil {
		e, err = durationEnd(s, dur)
	} else if isDate(p) {
		y, m, d := s.Date()
		e = calendar.WallDay(y, m, d+1, s.Location())
	} else {
		e = s
	}
	if err != nil {
		return s, e, err
	}
	if e.Before(s) {
		return s, e, errors.New("invalid_interval")
	}
	return s, e, nil
}

// RFC 5545 week/day durations are nominal calendar units, applied before the
// exact hour/minute/second part so a day can span 23 or 25 hours at DST.
func durationEnd(start time.Time, p *ical.Prop) (time.Time, error) {
	d, err := p.Duration()
	if err != nil || d < 0 {
		return time.Time{}, errors.New("invalid_duration")
	}
	date := strings.SplitN(strings.TrimPrefix(strings.TrimPrefix(p.Value, "+"), "P"), "T", 2)[0]
	days := 0
	if strings.HasSuffix(date, "W") {
		n, e := strconv.Atoi(strings.TrimSuffix(date, "W"))
		if e != nil {
			return time.Time{}, errors.New("invalid_duration")
		}
		days = n * 7
	} else if strings.HasSuffix(date, "D") {
		n, e := strconv.Atoi(strings.TrimSuffix(date, "D"))
		if e != nil {
			return time.Time{}, errors.New("invalid_duration")
		}
		days = n
	}
	// The day part moves the wall clock (a skipped time lands past the gap).
	return calendar.WallInstant(wallClock(start).AddDate(0, 0, days), start.Location()).Add(d - time.Duration(days)*24*time.Hour), nil
}

func (r *zoneResolver) wire(t time.Time, p *ical.Prop) calendar.CalendarTime {
	if isDate(p) {
		zone, _ := calendar.EmittedTimeZone(r.view)
		return calendar.CalendarTime{Kind: "date", Value: t.Format("2006-01-02"), Timezone: zone}
	}
	zone := p.Params.Get("TZID")
	if strings.HasSuffix(p.Value, "Z") {
		zone = "UTC"
	}
	if zone == "" {
		// Floating times stay floating: the wall clock without any zone label.
		return calendar.CalendarTime{Kind: "date_time", Value: t.Format("2006-01-02T15:04:05")}
	}
	// Only a canonical zone is emitted: a custom VTIMEZONE's TZID, Local or a miscased name (which LoadLocation
	// resolves on a case-insensitive filesystem) is shown in the view zone, else UTC, at the same instant.
	zone, loc := calendar.EmittedTimeZone(zone, r.view)
	t = t.In(loc)
	return calendar.CalendarTime{Kind: "date_time", Value: t.Format(time.RFC3339), Timezone: zone}
}

type transition struct {
	at       int64
	from, to int32
	dst      byte
	// onset marks an observance's own DTSTART rather than a slot its rule or
	// RDATE gives.
	onset bool
}

func offset(value string) (int32, error) {
	if (len(value) != 5 && len(value) != 7) || (value[0] != '+' && value[0] != '-') {
		return 0, errors.New("unresolved_timezone")
	}
	h, e1 := strconv.Atoi(value[1:3])
	m, e2 := strconv.Atoi(value[3:5])
	s := 0
	var e3 error
	if len(value) == 7 {
		s, e3 = strconv.Atoi(value[5:7])
	}
	if e1 != nil || e2 != nil || e3 != nil || h > 23 || m > 59 || s > 59 {
		return 0, errors.New("unresolved_timezone")
	}
	v := int32(h*3600 + m*60 + s)
	if value[0] == '-' {
		v = -v
	}
	return v, nil
}

// embedded builds a private TZif location from bounded STANDARD/DAYLIGHT
// observance transitions. The original TZID and components stay in Document.
func (r *zoneResolver) embedded(name string) (*time.Location, error) {
	var zone *ical.Component
	for _, c := range r.doc.Calendar.Children {
		if c.Name == "VTIMEZONE" && rawProp(c, "TZID") == name {
			if zone != nil {
				return nil, errors.New("unresolved_timezone")
			}
			zone = c
		}
	}
	if zone == nil {
		return nil, errors.New("unresolved_timezone")
	}
	if r.zones == nil {
		r.zones = &expansion{ctx: r.x.ctx}
	}
	var transitions []transition
	needed, last, hasNeeded := r.namedYears(name)
	// Cover every value that names the zone, even one past the resolver's year
	// (an occurrence invite's RECURRENCE-ID a year after its DTSTAMP).
	until := time.Date(max(r.year, min(last, r.year+zoneReach)+1), 12, 31, 23, 59, 59, 0, time.UTC)
	for _, c := range zone.Children {
		if c.Name != "STANDARD" && c.Name != "DAYLIGHT" {
			continue
		}
		from, err := offset(rawProp(c, "TZOFFSETFROM"))
		if err != nil {
			return nil, err
		}
		to, err := offset(rawProp(c, "TZOFFSETTO"))
		if err != nil {
			return nil, err
		}
		start, err := time.Parse("20060102T150405", rawProp(c, "DTSTART"))
		if err != nil {
			return nil, errors.New("unresolved_timezone")
		}
		dst := byte(0)
		if c.Name == "DAYLIGHT" {
			dst = 1
		}
		add := func(t time.Time) error {
			transitions = append(transitions, transition{at: t.Unix() - int64(from), from: from, to: to, dst: dst})
			return nil
		}
		transitions = append(transitions, transition{at: start.Unix() - int64(from), from: from, to: to, dst: dst, onset: true})
		if len(c.Props.Values("RRULE")) > 1 {
			return nil, errors.New("unresolved_timezone")
		}
		if p := c.Props.Get("RRULE"); p != nil {
			from := start
			if hasNeeded {
				from = yearlyRuleFrom(p.Value, start, needed)
			}
			if err := iterateRule(p.Value, from, from, until, r.zones, add); err != nil {
				return nil, err
			}
		}
		for _, p := range c.Props.Values("RDATE") {
			for _, v := range strings.Split(p.Value, ",") {
				if err := r.zones.step(); err != nil {
					return nil, err
				}
				t, err := time.Parse("20060102T150405", v)
				if err != nil {
					return nil, errors.New("unresolved_timezone")
				}
				_ = add(t)
			}
		}
	}
	if len(transitions) == 0 {
		return nil, errors.New("unresolved_timezone")
	}
	sort.SliceStable(transitions, func(i, j int) bool { return transitions[i].at < transitions[j].at })
	unique := transitions[:0]
	for _, tr := range transitions {
		if len(unique) > 0 && tr.at == unique[len(unique)-1].at {
			last := &unique[len(unique)-1]
			if tr.to == last.to {
				last.onset = last.onset && tr.onset
				continue
			}
			// Outlook and Exchange start STANDARD and DAYLIGHT both on 1 January
			// 1601, the same instant: placeholder onsets, not transitions. Two
			// onsets that disagree keep the standard one; a real transition beats
			// an onset; two transitions that disagree are no zone.
			switch {
			case last.onset && tr.onset && (last.dst == 0) != (tr.dst == 0):
				if tr.dst == 0 {
					*last = tr
				}
			case last.onset && !tr.onset:
				*last = tr
			case !last.onset && tr.onset:
			default:
				return nil, errors.New("unresolved_timezone")
			}
			continue
		}
		unique = append(unique, tr)
	}
	transitions = unique
	type zoneType struct {
		off int32
		dst byte
	}
	types := []zoneType{{off: transitions[0].from}}
	indices := make([]byte, len(transitions))
	for i, tr := range transitions {
		candidate := zoneType{tr.to, tr.dst}
		found := -1
		for j, z := range types {
			if z == candidate {
				found = j
				break
			}
		}
		if found < 0 {
			if len(types) >= 256 {
				return nil, errors.New("unresolved_timezone")
			}
			found = len(types)
			types = append(types, candidate)
		}
		indices[i] = byte(found)
	}
	var b bytes.Buffer
	header := func(count int) {
		b.WriteString("TZif2")
		b.Write(make([]byte, 15))
		for _, n := range []int{0, 0, 0, count, len(types), 2} {
			_ = binary.Write(&b, binary.BigEndian, uint32(n))
		}
	}
	block := func(wide bool) {
		for _, tr := range transitions {
			if wide {
				_ = binary.Write(&b, binary.BigEndian, tr.at)
			} else {
				_ = binary.Write(&b, binary.BigEndian, int32(tr.at))
			}
		}
		b.Write(indices)
		for _, z := range types {
			_ = binary.Write(&b, binary.BigEndian, z.off)
			b.WriteByte(z.dst)
			b.WriteByte(0)
		}
		b.WriteString("X\x00")
	}
	// Empty compatibility block avoids overflowing pre-1901/post-2038 instants.
	header(0)
	for _, z := range types {
		_ = binary.Write(&b, binary.BigEndian, z.off)
		b.WriteByte(z.dst)
		b.WriteByte(0)
	}
	b.WriteString("X\x00")
	header(len(transitions))
	block(true)
	b.WriteString("\n\n")
	loc, err := time.LoadLocationFromTZData(name, b.Bytes())
	if err != nil {
		return nil, errors.New("unresolved_timezone")
	}
	return loc, nil
}

// zoneLead is how many years before the first value that names a zone its
// observances are expanded from: the offset on 1 January is the previous year's
// last transition.
const zoneLead = 2

// zoneReach bounds how far past the resolver's year a value can extend a zone.
const zoneReach = 10

// namedYears is the earliest and latest year any date-time in the document names
// zone in (DTSTART, DTEND, RECURRENCE-ID, RDATE, EXDATE, a PERIOD's either end),
// outside the VTIMEZONEs themselves. The location the zone builds is only read at
// those values and at the slots a rule derives from them, which never come
// before the earliest.
func (r *zoneResolver) namedYears(zone string) (int, int, bool) {
	first, last, found := 0, 0, false
	var walk func(c *ical.Component)
	walk = func(c *ical.Component) {
		if c.Name == "VTIMEZONE" {
			return
		}
		for _, props := range c.Props {
			for _, p := range props {
				if p.Params.Get("TZID") != zone {
					continue
				}
				for _, v := range strings.FieldsFunc(p.Value, func(r rune) bool { return r == ',' || r == '/' }) {
					if len(v) < 4 {
						continue
					}
					year, err := strconv.Atoi(v[:4])
					if err != nil {
						continue
					}
					if !found || year < first {
						first = year
					}
					if !found || year > last {
						last = year
					}
					found = true
				}
			}
		}
		for _, child := range c.Children {
			walk(child)
		}
	}
	if r.doc.Calendar != nil {
		walk(r.doc.Calendar.Component)
	}
	return first, last, found
}

// yearlyRuleFrom moves an observance's YEARLY rule start forward by whole
// intervals to zoneLead years before year (Outlook and Exchange start every
// observance in 1601). The skipped years are never read: the observance's own
// DTSTART stays the zone's earliest transition, so instants before the first
// generated one keep the offset it sets. A rule with COUNT counts from its own
// start and keeps it; so does a 29 February start, which another year lacks.
func yearlyRuleFrom(rule string, start time.Time, year int) time.Time {
	interval := 1
	for _, part := range strings.Split(rule, ";") {
		name, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		switch strings.ToUpper(name) {
		case "FREQ":
			if !strings.EqualFold(v, "YEARLY") {
				return start
			}
		case "COUNT":
			return start
		case "INTERVAL":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return start
			}
			interval = n
		}
	}
	if !strings.Contains(strings.ToUpper(rule), "FREQ=YEARLY") || (start.Month() == time.February && start.Day() == 29) {
		return start
	}
	skip := (year - zoneLead - start.Year()) / interval * interval
	if skip <= 0 {
		return start
	}
	return start.AddDate(skip, 0, 0)
}

// wallClock is t's local date and clock as a UTC time, to the second.
func wallClock(t time.Time) time.Time {
	_, offset := t.Zone()
	return time.Unix(t.Unix()+int64(offset), 0).UTC()
}

// ruleCount is a rule's COUNT, or 0 without one.
func ruleCount(rule string) int {
	for _, part := range strings.Split(rule, ";") {
		if name, v, ok := strings.Cut(part, "="); ok && strings.EqualFold(name, "COUNT") {
			n, _ := strconv.Atoi(v)
			return n
		}
	}
	return 0
}

// utcUntil reports a rule whose UNTIL is a UTC date-time.
func utcUntil(rule string) bool {
	for _, part := range strings.Split(rule, ";") {
		if name, v, ok := strings.Cut(part, "="); ok && strings.EqualFold(name, "UNTIL") {
			return strings.HasSuffix(strings.ToUpper(v), "Z")
		}
	}
	return false
}

// dtstartWall is DTSTART's wall clock as written (a date's midnight), which a gap
// may move its instant away from; start's own for a UTC value.
func dtstartWall(p *ical.Prop, start time.Time) time.Time {
	for _, layout := range []string{"20060102T150405", "20060102"} {
		if t, err := time.Parse(layout, p.Value); err == nil {
			return t
		}
	}
	return wallClock(start)
}
