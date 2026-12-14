package calendarical

import (
	"strings"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/emersion/go-ical"
)

// BuildCreatedEvent is the iCalendar object of a new event. With guests the
// organizer also attends, accepted; without them the event names only its
// organizer, and a guest equal to the organizer is no guest.
func BuildCreatedEvent(e calendar.NewEvent, now time.Time) ([]byte, error) {
	if e.UID == "" || e.Title == "" {
		return nil, calendar.ErrInvalid
	}
	event := ical.NewComponent("VEVENT")
	event.Props.SetText("UID", e.UID)
	stamp := ical.NewProp("DTSTAMP")
	stamp.SetDateTime(now.UTC())
	event.Props.Set(stamp)
	event.Props.Set(rawCreatedProp("SEQUENCE", "0"))
	event.Props.Set(rawCreatedProp("STATUS", "CONFIRMED"))
	event.Props.SetText("SUMMARY", icalLines(e.Title))
	if e.Location != "" {
		event.Props.SetText("LOCATION", icalLines(e.Location))
	}
	if e.Notes != "" {
		event.Props.SetText("DESCRIPTION", icalLines(e.Notes))
	}
	start, err := createdTime("DTSTART", e.Start, e.Rule != "")
	if err != nil {
		return nil, calendar.ErrInvalid
	}
	end, err := createdTime("DTEND", e.End, e.Rule != "")
	if err != nil {
		return nil, calendar.ErrInvalid
	}
	event.Props.Set(start)
	event.Props.Set(end)
	if e.Rule != "" {
		event.Props.Set(rawCreatedProp("RRULE", e.Rule))
	}
	if e.Organizer != "" {
		event.Props.Set(rawCreatedProp("ORGANIZER", "mailto:"+e.Organizer))
		guests := make([]string, 0, len(e.Guests))
		for _, guest := range e.Guests {
			if !strings.EqualFold(guest, e.Organizer) {
				guests = append(guests, guest)
			}
		}
		if len(guests) > 0 {
			self := rawCreatedProp("ATTENDEE", "mailto:"+e.Organizer)
			self.Params.Set("ROLE", "REQ-PARTICIPANT")
			self.Params.Set("PARTSTAT", "ACCEPTED")
			event.Props.Add(self)
		}
		for _, guest := range guests {
			attendee := rawCreatedProp("ATTENDEE", "mailto:"+guest)
			attendee.Params.Set("ROLE", "REQ-PARTICIPANT")
			attendee.Params.Set("PARTSTAT", "NEEDS-ACTION")
			attendee.Params.Set("RSVP", "TRUE")
			event.Props.Add(attendee)
		}
	}
	c := ical.NewCalendar()
	c.Props.SetText("VERSION", "2.0")
	c.Props.SetText("PRODID", "-//Plainpost//Calendar//EN")
	c.Children = append(c.Children, event)
	if err = ensureTimezone(c, start); err != nil {
		return nil, calendar.ErrInvalid
	}
	if err = ensureTimezone(c, end); err != nil {
		return nil, calendar.ErrInvalid
	}
	return encode(c)
}

// createdTime is editTime, except that a repeating event always keeps local time: a
// UTC start would repeat at a fixed instant, an hour off once the clocks change, and
// its BYDAY could name the wrong day. In a fold that local time is the first
// occurrence, the only one it can mean.
func createdTime(name string, v calendar.CalendarTime, repeating bool) (*ical.Prop, error) {
	p, err := editTime(name, v, nil)
	if err != nil || !repeating || v.Kind != "date_time" || !strings.HasSuffix(p.Value, "Z") || v.Timezone == "UTC" {
		return p, err
	}
	loc, err := time.LoadLocation(v.Timezone)
	if err != nil {
		return nil, err
	}
	at, err := calendar.CalendarInstant(v)
	if err != nil {
		return nil, err
	}
	local := ical.NewProp(name)
	local.SetDateTime(at.In(loc))
	return local, nil
}

// icalLines leaves only line feeds, which text values escape; a bare carriage
// return can't be written.
func icalLines(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
}

func rawCreatedProp(name, value string) *ical.Prop {
	p := ical.NewProp(name)
	p.Value = value
	return p
}

// CreatedEventDetails is what an invitation's subject names: the title and the
// start in the event's own zone.
type CreatedEventDetails struct{ Title, Start string }

// ReadCreatedEventDetails reads them from a new event's object. It is a function
// of the frozen bytes, so a subject never depends on a clock or a host zone.
func ReadCreatedEventDetails(data []byte) (CreatedEventDetails, error) {
	doc, err := Decode(data)
	if err != nil {
		return CreatedEventDetails{}, err
	}
	events := doc.Calendar.Events()
	if len(events) != 1 {
		return CreatedEventDetails{}, calendar.ErrInvalid
	}
	c := events[0].Component
	start := c.Props.Get("DTSTART")
	if start == nil {
		return CreatedEventDetails{}, calendar.ErrInvalid
	}
	details := CreatedEventDetails{Title: textProp(c, "SUMMARY")}
	if isDate(start) {
		day, err := time.Parse("20060102", start.Value)
		if err != nil {
			return CreatedEventDetails{}, calendar.ErrInvalid
		}
		details.Start = day.Format("Mon, 2 Jan 2006")
		return details, nil
	}
	zone := start.Params.Get("TZID")
	if zone == "" {
		at, err := time.Parse("20060102T150405Z", start.Value)
		if err != nil {
			return CreatedEventDetails{}, calendar.ErrInvalid
		}
		details.Start = at.Format("Mon, 2 Jan 2006 15:04 MST")
		return details, nil
	}
	at, err := time.Parse("20060102T150405", start.Value)
	if err != nil {
		return CreatedEventDetails{}, calendar.ErrInvalid
	}
	details.Start = at.Format("Mon, 2 Jan 2006 15:04") + " (" + zone + ")"
	return details, nil
}
