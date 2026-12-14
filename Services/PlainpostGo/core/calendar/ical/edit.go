package calendarical

import (
	"context"
	"errors"
	"fmt"
	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/emersion/go-ical"
	"strconv"
	"strings"
	"time"
)

// ApplyEdit changes a cloned resource, preserving unrelated properties and
// components. Changing series timing with exceptions requires rebasing those
// exceptions, so it is deliberately rejected as unsupported_scope.
func ApplyEdit(doc Document, recurrenceID string, scope calendar.Scope, edit calendar.Edit) ([]byte, error) {
	if scope != "series" && scope != "occurrence" {
		return nil, errors.New("unsupported_scope")
	}
	c, r, err := editableCopy(doc, recurrenceID)
	if err != nil {
		return nil, err
	}
	if scope == "series" && recurrenceID != "" {
		return nil, errors.New("unsupported_scope")
	}
	if scope == "series" && (edit.Start.Value != "" || edit.End.Value != "") {
		for _, e := range c.Events() {
			if e.Props.Get("RECURRENCE-ID") != nil {
				return nil, errors.New("unsupported_scope")
			}
		}
	}
	target, err := editTarget(c, r, recurrenceID, scope)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(rawProp(target, "STATUS"), "CANCELLED") {
		return nil, errors.New("cancelled_event")
	}
	// Only changed text is written, so parameters (LANGUAGE, ALTREP) and other
	// variants of unchanged fields survive.
	for _, field := range []struct{ name, value string }{{"SUMMARY", edit.Title}, {"LOCATION", edit.Location}, {"DESCRIPTION", edit.Notes}} {
		if textProp(target, field.name) != field.value {
			target.Props.SetText(field.name, field.value)
		}
	}
	if edit.Start.Value != "" || edit.End.Value != "" {
		originalEnd := target.Props.Get("DTEND")
		if originalEnd == nil {
			originalEnd = target.Props.Get("DTSTART")
		}
		start, err := editTime("DTSTART", edit.Start, target.Props.Get("DTSTART"))
		if err != nil {
			return nil, err
		}
		end, err := editTime("DTEND", edit.End, originalEnd)
		if err != nil {
			return nil, err
		}
		for _, p := range []*ical.Prop{start, end} {
			if err := ensureTimezone(c, p); err != nil {
				return nil, err
			}
		}
		if isDate(start) != isDate(end) {
			return nil, errors.New("invalid_edit_interval")
		}
		target.Props.Set(start)
		target.Props.Set(end)
		target.Props.Del("DURATION")
		s, e, err := r.interval(target)
		if err != nil {
			return nil, err
		}
		if !e.After(s) {
			return nil, errors.New("invalid_edit_interval")
		}
	}
	sequence := uint64(0)
	if value := rawProp(target, "SEQUENCE"); value != "" {
		sequence, err = strconv.ParseUint(value, 10, 64)
		if err != nil || sequence == ^uint64(0) {
			return nil, errors.New("invalid_sequence")
		}
	}
	target.Props.Set(&ical.Prop{Name: "SEQUENCE", Value: strconv.FormatUint(sequence+1, 10)})
	target.Props.SetDateTime("DTSTAMP", time.Now().UTC().Truncate(time.Second))
	return encode(c)
}
func editableCopy(doc Document, rid string) (*ical.Calendar, *zoneResolver, error) {
	if doc.Calendar == nil {
		return nil, nil, errors.New("invalid_calendar")
	}
	c := &ical.Calendar{Component: cloneComponent(doc.Calendar.Component)}
	year := time.Now().Year() + 2
	walk(c.Component, func(c *ical.Component) {
		for _, name := range []string{"DTSTART", "DTEND", "RECURRENCE-ID"} {
			v := rawProp(c, name)
			if len(v) >= 4 {
				n, _ := strconv.Atoi(v[:4])
				if n+2 > year {
					year = n + 2
				}
			}
		}
	})
	if len(rid) >= 4 {
		n, _ := strconv.Atoi(rid[:4])
		if n+2 > year {
			year = n + 2
		}
	}
	r := newResolver(Document{Calendar: c}, "UTC", year, &expansion{ctx: context.Background()})
	uid := ""
	for _, e := range c.Events() {
		current := textProp(e.Component, "UID")
		if current == "" {
			return nil, nil, errors.New("missing_uid")
		}
		if uid != "" && uid != current {
			return nil, nil, errors.New("ambiguous_calendar")
		}
		uid = current
		if err := r.check(e.Component); err != nil {
			return nil, nil, err
		}
	}
	return c, r, nil
}
func editTarget(c *ical.Calendar, r *zoneResolver, rid string, scope calendar.Scope) (*ical.Component, error) {
	var master, target *ical.Component
	for _, e := range c.Events() {
		id := rawProp(e.Component, "RECURRENCE-ID")
		if id == "" {
			if master != nil {
				return nil, errors.New("ambiguous_calendar")
			}
			master = e.Component
		} else if id == rid {
			if target != nil {
				return nil, errors.New("ambiguous_calendar")
			}
			target = e.Component
		}
	}
	if scope == "series" {
		if master == nil {
			return nil, errors.New("unsupported_scope")
		}
		return master, nil
	}
	if rid == "" {
		if master == nil || master.Props.Get("RRULE") != nil || master.Props.Get("RDATE") != nil {
			return nil, errors.New("missing_recurrence_id")
		}
		return master, nil
	}
	if target != nil {
		return target, nil
	}
	if master == nil {
		return nil, errors.New("unknown_occurrence")
	}
	start, end, err := r.interval(master)
	if err != nil {
		return nil, err
	}
	source := master.Props.Get("DTSTART")
	identity := *source
	identity.Name = "RECURRENCE-ID"
	identity.Value = rid
	slot, err := r.parse(&identity)
	if err != nil {
		return nil, err
	}
	if identityTime(slot, source) != rid {
		return nil, errors.New("invalid_recurrence_id")
	}
	dates, err := expandDates(master, start, slot.Add(time.Second), r, r.x)
	if err != nil {
		return nil, err
	}
	found := false
	for _, d := range dates.slots {
		if d.Equal(slot) {
			found = true
			break
		}
	}
	if !found {
		return nil, errors.New("unknown_occurrence")
	}
	target = cloneComponent(master)
	for _, name := range []string{"RRULE", "RDATE", "EXDATE"} {
		target.Props.Del(name)
	}
	target.Props.Set(&identity)
	nextStart := *source
	nextStart.Value = identityTime(slot, source)
	target.Props.Set(&nextStart)
	if endProp := master.Props.Get("DTEND"); endProp != nil {
		nextEnd := *endProp
		finish := occurrenceEnd(start, end, slot, source)
		if periodEnd, ok := dates.ends[slot.Unix()]; ok {
			finish = periodEnd
		}
		nextEnd.Value = identityTime(finish.In(end.Location()), endProp)
		target.Props.Set(&nextEnd)
	}
	if periodEnd, ok := dates.ends[slot.Unix()]; ok {
		target.Props.Del("DURATION")
		nextEnd := *source
		nextEnd.Name = "DTEND"
		nextEnd.Value = identityTime(periodEnd.In(slot.Location()), source)
		target.Props.Set(&nextEnd)
	}
	c.Children = append(c.Children, target)
	return target, nil
}

// editTime builds the edited time property. A value in the property's own
// zone keeps its original TZID parameter set; the resource's VTIMEZONE, if any,
// is left untouched.
func editTime(name string, value calendar.CalendarTime, original *ical.Prop) (*ical.Prop, error) {
	p := ical.NewProp(name)
	switch value.Kind {
	case "date":
		t, err := time.Parse("2006-01-02", value.Value)
		if err != nil {
			return nil, errors.New("invalid_edit_time")
		}
		p.SetDate(t)
	case "date_time":
		loc, err := time.LoadLocation(value.Timezone)
		if err != nil {
			return nil, errors.New("unresolved_timezone")
		}
		t, err := time.Parse(time.RFC3339, value.Value)
		if err == nil {
			_, encoded := t.Zone()
			_, actual := t.In(loc).Zone()
			if encoded != actual {
				return nil, errors.New("invalid_timezone_offset")
			}
			t = t.In(loc)
		} else {
			parsed, err := time.Parse("2006-01-02T15:04:05", value.Value)
			if err != nil {
				return nil, errors.New("invalid_edit_time")
			}
			t = calendar.WallInstant(parsed, loc)
			if t.Format("2006-01-02T15:04:05") != value.Value {
				return nil, errors.New("invalid_edit_time")
			}
		}
		// A local time in a DST fold means its first occurrence. The second has no
		// local form, so it is encoded in UTC rather than silently moved.
		if !calendar.WallInstant(t, loc).Equal(t) {
			t = t.UTC()
		}
		p.SetDateTime(t)
		if original != nil && !isDate(original) && original.Params.Get("TZID") == value.Timezone && p.Params.Get("TZID") == value.Timezone {
			kept := ical.NewProp(name)
			for key, values := range original.Params {
				if key != "VALUE" {
					kept.Params[key] = append([]string(nil), values...)
				}
			}
			kept.Value = p.Value
			p = kept
		}
	// Accept the plan's explicit RFC3339 fixture at this adapter boundary. The
	// provider-neutral projected contract always uses date or date_time.
	case "zoned":
		t, err := time.Parse(time.RFC3339, value.Value)
		if err != nil {
			return nil, errors.New("invalid_edit_time")
		}
		loc, err := time.LoadLocation(value.Timezone)
		if err != nil {
			return nil, errors.New("unresolved_timezone")
		}
		p.SetDateTime(t.In(loc))
	default:
		return nil, errors.New("invalid_edit_time")
	}
	return p, nil
}

// InspectEdit derives organizer authority from the current resource, including
// inherited properties on a generated occurrence. No native capability is used.
func InspectEdit(doc Document, attendee, rid string, scope calendar.Scope) (calendar.Event, int, error) {
	c, r, err := editableCopy(doc, rid)
	if err != nil {
		return calendar.Event{}, 0, err
	}
	if scope == "series" {
		rid = ""
	}
	target, err := editTarget(c, r, rid, scope)
	if err != nil {
		return calendar.Event{}, 0, err
	}
	start, end, err := r.interval(target)
	if err != nil {
		return calendar.Event{}, 0, err
	}
	count := len(target.Props["ATTENDEE"])
	organizer := address(rawProp(target, "ORGANIZER"))
	allowed := count == 0 || (attendee != "" && strings.EqualFold(organizer, strings.TrimPrefix(strings.ToLower(attendee), "mailto:")))
	cancelled := strings.EqualFold(rawProp(target, "STATUS"), "CANCELLED")
	e := calendar.Event{Title: textProp(target, "SUMMARY"), Location: textProp(target, "LOCATION"), Notes: textProp(target, "DESCRIPTION"), Start: r.wire(start, target.Props.Get("DTSTART")), End: r.wire(end, target.Props.Get("DTSTART")), Cancelled: cancelled, CanEditOccurrence: allowed, CanEditSeries: allowed, Key: calendar.EventKey{UID: textProp(target, "UID"), Organizer: organizer, RecurrenceID: rid}}
	if !allowed {
		e.DisabledReason = "Only the organizer can edit this meeting."
	}
	return e, count, nil
}

// ensureTimezone gives a TZID written by an edit a VTIMEZONE (RFC 5545 3.6.5).
// An existing definition for that TZID is kept as is; otherwise one is derived
// from the IANA zone database around the edited instant.
func ensureTimezone(c *ical.Calendar, p *ical.Prop) error {
	zone := p.Params.Get("TZID")
	if zone == "" {
		return nil
	}
	for _, child := range c.Children {
		if child.Name == "VTIMEZONE" && textProp(child, "TZID") == zone {
			return nil
		}
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return errors.New("unresolved_timezone")
	}
	at, err := time.ParseInLocation("20060102T150405", p.Value, loc)
	if err != nil {
		return errors.New("invalid_edit_time")
	}
	c.Children = append([]*ical.Component{ianaTimezone(zone, loc, at)}, c.Children...)
	return nil
}

// ianaTimezone lists the zone's observances as explicit transitions from the
// year before the edited instant through the following ten years.
func ianaTimezone(zone string, loc *time.Location, at time.Time) *ical.Component {
	offset := func(seconds int) string {
		sign := "+"
		if seconds < 0 {
			sign, seconds = "-", -seconds
		}
		value := fmt.Sprintf("%s%02d%02d", sign, seconds/3600, seconds/60%60)
		if seconds%60 != 0 {
			value += fmt.Sprintf("%02d", seconds%60)
		}
		return value
	}
	observance := func(dst bool, wall time.Time, from, to int, name string) *ical.Component {
		kind := "STANDARD"
		if dst {
			kind = "DAYLIGHT"
		}
		o := ical.NewComponent(kind)
		// Raw values: DTSTART is a local DATE-TIME and offsets are UTC-OFFSET,
		// so no VALUE parameter may be written.
		set := func(name, value string) {
			p := ical.NewProp(name)
			p.Value = value
			o.Props.Set(p)
		}
		set("DTSTART", wall.Format("20060102T150405"))
		set("TZOFFSETFROM", offset(from))
		set("TZOFFSETTO", offset(to))
		if name != "" {
			set("TZNAME", name)
		}
		return o
	}
	tz := ical.NewComponent("VTIMEZONE")
	tzid := ical.NewProp("TZID")
	tzid.Value = zone
	tz.Props.Set(tzid)
	from := time.Date(at.Year()-1, 1, 1, 0, 0, 0, 0, time.UTC)
	until := time.Date(at.Year()+11, 1, 1, 0, 0, 0, 0, time.UTC)
	cursor := from.In(loc)
	name, current := cursor.Zone()
	tz.Children = append(tz.Children, observance(cursor.IsDST(), cursor.Add(time.Duration(current)*time.Second).UTC(), current, current, name))
	// A day-by-day scan rather than ZoneBounds, which on rule-extended zone data can
	// report the instant itself as a zone's end at a year boundary and never advance.
	// No zone changes twice in a day, so bisecting a changed day finds the transition.
	isDST := cursor.IsDST()
	for day := cursor.AddDate(0, 0, 1); day.Before(until) && len(tz.Children) < 64; day = day.AddDate(0, 0, 1) {
		_, offset := day.Zone()
		if offset == current && day.IsDST() == isDST {
			continue
		}
		low, high := day.Add(-24*time.Hour), day
		for high.Sub(low) > time.Second {
			middle := low.Add(high.Sub(low) / 2)
			_, middleOffset := middle.Zone()
			if middleOffset == current && middle.IsDST() == isDST {
				low = middle
			} else {
				high = middle
			}
		}
		nextName, nextOffset := high.Zone()
		// DTSTART is the local wall time before the transition.
		wall := high.UTC().Add(time.Duration(current) * time.Second)
		tz.Children = append(tz.Children, observance(high.IsDST(), wall, current, nextOffset, nextName))
		current, isDST = nextOffset, high.IsDST()
		cursor = high
	}
	return tz
}
