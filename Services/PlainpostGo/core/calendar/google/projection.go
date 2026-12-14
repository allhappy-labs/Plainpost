package google

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
)

// ProjectWindow expands complete stored resources without fetching a windowed
// provider stream. Exception markers are retained outside the display window so
// the coordinator can replace their original master slots, including cancellations.
func (c *Client) ProjectWindow(ctx context.Context, col calendar.Collection, r calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := calendar.ValidateWindow(w); err != nil {
		return nil, err
	}
	e, err := fields(r.Data)
	if err != nil {
		return nil, err
	}
	base, err := c.Project(col, r)
	if err != nil {
		return nil, err
	}
	if e.ID == "" || e.ID != r.ProviderID {
		return nil, invalidResponse()
	}
	if e.RecurringEventID != "" {
		layout, value := time.RFC3339, e.OriginalStartTime.DateTime
		if e.OriginalStartTime.Date != "" {
			layout, value = "2006-01-02", e.OriginalStartTime.Date
		}
		if _, err := time.Parse(layout, value); err != nil {
			return nil, invalidResponse()
		}
		base.SeriesID = e.RecurringEventID
		base.Exception = true
		if base.Key.RecurrenceID == "" {
			return nil, invalidResponse()
		}
		base.ID = occurrenceID(base)
		return []calendar.Event{base}, nil
	}
	if base.Cancelled {
		base.SeriesID = e.ID
		return []calendar.Event{base}, nil
	}
	if len(e.Recurrence) == 0 {
		return []calendar.Event{base}, nil
	}
	// Only a canonical zone is emitted (calendar.EmittedTimeZone): a timed series expands in the event's zone, else
	// the calendar's, else UTC; an all-day one in the view zone, else UTC.
	zone, loc := calendar.EmittedTimeZone(e.Start.TimeZone, col.Timezone)
	if e.Start.Date != "" {
		zone, loc = calendar.EmittedTimeZone(w.Timezone)
	}
	parse := func(v eventTime) (time.Time, error) {
		if v.Date != "" {
			day, err := time.Parse("2006-01-02", v.Date)
			if err != nil {
				return day, err
			}
			// The view zone's first instant that day: a midnight gap starts it at 01:00.
			return calendar.WallDay(day.Year(), day.Month(), day.Day(), loc), nil
		}
		t, err := time.Parse(time.RFC3339, v.DateTime)
		return t.In(loc), err
	}
	start, err := parse(e.Start)
	if err != nil {
		return nil, err
	}
	end, err := parse(e.End)
	if err != nil {
		return nil, err
	}
	dateOnly := e.Start.Date != ""
	if dateOnly != (e.End.Date != "") {
		return nil, invalidResponse()
	}
	occurrences, err := ical.ExpandRecurrence(ctx, start, end, dateOnly, e.Recurrence, w)
	if err != nil {
		return nil, err
	}
	out := make([]calendar.Event, 0, len(occurrences))
	for _, occurrence := range occurrences {
		event := base
		event.SeriesID = e.ID
		event.Recurring = true
		event.CanEditOccurrence = false
		event.DisabledReason = "Editing generated occurrences is unavailable until an individual provider revision is available."
		if dateOnly {
			event.Start = calendar.CalendarTime{Kind: "date", Value: occurrence.Start.Format("2006-01-02"), Timezone: zone}
			event.End = calendar.CalendarTime{Kind: "date", Value: occurrence.End.Format("2006-01-02"), Timezone: zone}
			event.Key.RecurrenceID = occurrence.Start.Format("20060102")
		} else {
			event.Start = calendar.CalendarTime{Kind: "date_time", Value: occurrence.Start.Format(time.RFC3339), Timezone: zone}
			event.End = calendar.CalendarTime{Kind: "date_time", Value: occurrence.End.Format(time.RFC3339), Timezone: zone}
			event.Key.RecurrenceID = occurrence.Start.UTC().Format(time.RFC3339)
		}
		event.ID = occurrenceID(event)
		out = append(out, event)
	}
	return out, nil
}
func occurrenceID(e calendar.Event) calendar.EventID {
	// An override changes the provider resource, not the original recurrence slot.
	key := []string{e.Key.Account.String(), string(e.Key.Connection), string(e.Key.Calendar), e.SeriesID, e.Key.RecurrenceID}
	raw, _ := json.Marshal(key)
	sum := sha256.Sum256(raw)
	return calendar.EventID(hex.EncodeToString(sum[:]))
}

// ProjectStoredWindow uses account-scoped metadata previously verified by
// discovery. Cached reads do not make a provider request to recover permissions.
func ProjectStoredWindow(ctx context.Context, attendee string, col calendar.Collection, r calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
	c := NewClient(Credential{}, nil, nil)
	c.primary = attendee
	c.collections = map[string]calendar.Collection{col.ProviderID: col}
	return c.ProjectWindow(ctx, col, r, w)
}

// InspectStoredEdit consumes a freshly fetched resource and collection ACLs.
// Generated slots point to a master, so occurrence writes are disabled until a
// separately revisioned instance is mapped. Series timing requires multi-resource
// planning and is conservatively rejected by the editor preparation layer.
func InspectStoredEdit(attendee string, col calendar.Collection, r calendar.Resource, rid string, scope calendar.Scope) (calendar.Event, int, error) {
	c := NewClient(Credential{}, nil, nil)
	c.primary = attendee
	c.collections = map[string]calendar.Collection{col.ProviderID: col}
	e, err := c.Project(col, r)
	if err != nil {
		return e, 0, err
	}
	f, err := fields(r.Data)
	if err != nil {
		return e, 0, err
	}
	if len(f.Recurrence) > 0 && rid != "" {
		e.CanEditOccurrence = false
		e.DisabledReason = "Editing generated occurrences is unavailable until an individual provider revision is available."
	}
	if f.RecurringEventID != "" {
		e.CanEditSeries = false
	}
	return e, len(f.Attendees), nil
}
