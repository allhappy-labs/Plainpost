package calendarical

import (
	"errors"
	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/emersion/go-ical"
	"strings"
	"time"
)

// AttendeeCopy updates a server-owned scheduling resource while preserving all
// attendees, recurrence components, and vendor data. Unlike an iTIP Reply, this
// is a complete calendar object suitable for conditional CalDAV PUT.
func AttendeeCopy(doc Document, attendee string, participation calendar.Participation) ([]byte, error) {
	statuses := map[calendar.Participation]string{"accepted": "ACCEPTED", "tentative": "TENTATIVE", "declined": "DECLINED", "needsAction": "NEEDS-ACTION"}
	status, ok := statuses[participation]
	if !ok {
		return nil, errors.New("invalid_response")
	}
	if doc.Calendar == nil {
		return nil, errors.New("invalid_calendar")
	}
	c := ical.NewCalendar()
	c.Component = cloneComponent(doc.Calendar.Component)
	matched := false
	for _, event := range c.Events() {
		if rawProp(event.Component, "ORGANIZER") == "" {
			return nil, errors.New("missing_organizer")
		}
		agent := event.Props.Get("ORGANIZER").Params.Get("SCHEDULE-AGENT")
		if agent != "" && !strings.EqualFold(agent, "SERVER") {
			return nil, errors.New("calendar_server_delivery_not_owned")
		}
		props := event.Props.Values("ATTENDEE")
		count := 0
		for i := range props {
			if strings.EqualFold(address(props[i].Value), address(attendee)) {
				count++
				props[i].Params.Set("PARTSTAT", status)
				props[i].Params.Del("RSVP")
				matched = true
			}
		}
		if count > 1 {
			return nil, errors.New("ambiguous_attendee")
		}
		event.Props["ATTENDEE"] = props
	}
	if !matched {
		return nil, errors.New("missing_attendee")
	}
	c.Props.Del("METHOD")
	return encode(c)
}

// Reply builds an iTIP REPLY containing only the responding attendee and target
// occurrence. Organizer SEQUENCE and original recurrence identity are retained.
func Reply(doc Document, recurrenceID, attendee string, participation calendar.Participation) ([]byte, error) {
	statuses := map[calendar.Participation]string{"accepted": "ACCEPTED", "tentative": "TENTATIVE", "declined": "DECLINED", "needsAction": "NEEDS-ACTION"}
	status, ok := statuses[participation]
	if !ok {
		return nil, errors.New("invalid_response")
	}
	c, r, err := editableCopy(doc, recurrenceID)
	if err != nil {
		return nil, err
	}
	scope := calendar.Scope("series")
	if recurrenceID != "" {
		scope = "occurrence"
	}
	target, err := editTarget(c, r, recurrenceID, scope)
	if err != nil {
		return nil, err
	}
	if rawProp(target, "ORGANIZER") == "" {
		return nil, errors.New("missing_organizer")
	}
	var selected *ical.Prop
	for _, p := range target.Props.Values("ATTENDEE") {
		if strings.EqualFold(address(p.Value), address(attendee)) {
			if selected != nil {
				return nil, errors.New("ambiguous_attendee")
			}
			q := p
			selected = &q
		}
	}
	if selected == nil {
		return nil, errors.New("missing_attendee")
	}
	selected.Params.Set("PARTSTAT", status)
	selected.Params.Del("RSVP")
	target.Props.Set(selected)
	target.Props.SetDateTime("DTSTAMP", time.Now().UTC().Truncate(time.Second))
	c.Props.SetText("METHOD", "REPLY")
	children := make([]*ical.Component, 0, len(c.Children))
	for _, child := range c.Children {
		if child.Name != "VEVENT" || child == target {
			children = append(children, child)
		}
	}
	c.Children = children
	return encode(c)
}

// AttendeeOccurrenceCopy preserves the series and every other attendee while
// changing only the selected original recurrence identity.
func AttendeeOccurrenceCopy(doc Document, rid, attendee string, participation calendar.Participation) ([]byte, error) {
	statuses := map[calendar.Participation]string{"accepted": "ACCEPTED", "tentative": "TENTATIVE", "declined": "DECLINED", "needsAction": "NEEDS-ACTION"}
	status, ok := statuses[participation]
	if !ok {
		return nil, calendar.ErrInvalid
	}
	c, r, e := editableCopy(doc, rid)
	if e != nil {
		return nil, e
	}
	scope := calendar.Scope("series")
	if rid != "" {
		scope = "occurrence"
	}
	target, e := editTarget(c, r, rid, scope)
	if e != nil {
		return nil, e
	}
	found := false
	for i := range target.Props["ATTENDEE"] {
		p := &target.Props["ATTENDEE"][i]
		if strings.EqualFold(address(p.Value), address(attendee)) {
			if found {
				return nil, calendar.ErrConflict
			}
			found = true
			p.Params.Set("PARTSTAT", status)
			p.Params.Del("RSVP")
		}
	}
	if !found {
		return nil, calendar.ErrConflict
	}
	c.Props.Del("METHOD")
	return encode(c)
}
