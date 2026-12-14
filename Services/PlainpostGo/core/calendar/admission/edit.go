package admission

import (
	"encoding/json"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// InspectEdit is the edit policy of one stored event: what may be edited
// (occurrence, series) and why not, with the number of verified guests.
func InspectEdit(conn calendar.Connection, col calendar.Collection, r calendar.Resource, rid string, scope calendar.Scope) (calendar.Event, int, error) {
	e, n, err := inspectProviderEdit(conn, col, r, rid, scope)
	if err == nil && !calendar.EventTextFitsWire(e) {
		// The client only ever saw fitted text; saving it would truncate data.
		e.CanEditOccurrence, e.CanEditSeries = false, false
		e.DisabledReason = calendar.TextTooLongReason
	}
	return e, n, err
}

func inspectProviderEdit(conn calendar.Connection, col calendar.Collection, r calendar.Resource, rid string, scope calendar.Scope) (calendar.Event, int, error) {
	if r.Kind == "google" {
		return google.InspectStoredEdit(conn.AttendeeAddress, col, r, rid, scope)
	}
	doc, err := ical.Decode(r.Data)
	if err != nil {
		return calendar.Event{}, 0, err
	}
	e, n, err := ical.InspectEdit(doc, conn.AttendeeAddress, rid, scope)
	e.Revision = r.Revision
	e.CanEditOccurrence = e.CanEditOccurrence && col.Writable
	e.CanEditSeries = e.CanEditSeries && col.Writable
	if !col.Writable {
		e.DisabledReason = "This calendar is read-only."
	}
	if !col.Scheduling && n > 0 && conn.SendingMailbox == (identity.LogicalMailboxID{}) {
		e.CanEditOccurrence = false
		e.CanEditSeries = false
		e.DisabledReason = "Meeting updates require a mapped sending mailbox."
	}
	return e, n, err
}

// PrepareEdit freezes an edit's provider write over the re-read resource.
func PrepareEdit(r calendar.Resource, rid string, scope calendar.Scope, edit calendar.Edit) (calendar.Resource, error) {
	if scope != "series" && scope != "occurrence" {
		return r, calendar.ErrInvalid
	}
	if r.Kind == "caldav" {
		doc, err := ical.Decode(r.Data)
		if err != nil {
			return r, err
		}
		if scope == "series" {
			if (edit.Start.Value != "" || edit.End.Value != "") && (len(ical.Values(doc, "RRULE")) > 0 || len(ical.Values(doc, "RDATE")) > 0 || len(ical.Values(doc, "RECURRENCE-ID")) > 0) {
				return r, calendar.ErrConflict
			}
			rid = ""
		}
		r.Data, err = ical.ApplyEdit(doc, rid, scope, edit)
		return r, err
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(r.Data, &data) != nil {
		return r, calendar.ErrInvalid
	}
	if scope == "occurrence" && rid != "" && len(data["recurringEventId"]) == 0 {
		return r, calendar.ErrConflict
	}
	if scope == "series" && len(data["recurringEventId"]) > 0 {
		return r, calendar.ErrConflict
	}
	if scope == "series" && len(data["recurrence"]) > 0 && (edit.Start.Value != "" || edit.End.Value != "") {
		return r, calendar.ErrConflict
	}
	for k, v := range map[string]string{"summary": edit.Title, "location": edit.Location, "description": edit.Notes} {
		data[k], _ = json.Marshal(v)
	}
	if edit.Start.Value != "" || edit.End.Value != "" {
		for k, v := range map[string]calendar.CalendarTime{"start": edit.Start, "end": edit.End} {
			fields := map[string]any{}
			if len(data[k]) > 0 && json.Unmarshal(data[k], &fields) != nil {
				return r, calendar.ErrInvalid
			}
			if v.Kind == "date" {
				delete(fields, "dateTime")
				delete(fields, "timeZone")
				fields["date"] = v.Value
			} else {
				instant, err := EditInstant(v)
				if err != nil {
					return r, err
				}
				delete(fields, "date")
				fields["dateTime"] = instant.Format(time.RFC3339)
				fields["timeZone"] = v.Timezone
			}
			data[k], _ = json.Marshal(fields)
		}
	}
	if edit.Start.Value == "" && edit.End.Value == "" {
		delete(data, "start")
		delete(data, "end")
	}
	var err error
	r.Data, err = json.Marshal(data)
	return r, err
}

// WindowZone is the zone of a refresh window around an event; a
// floating event has none, so UTC stands in.
func WindowZone(v calendar.CalendarTime) string {
	if v.Timezone == "" {
		return "UTC"
	}
	return v.Timezone
}

// EditInstant is the instant of an edit's or invitation's calendar time.
func EditInstant(v calendar.CalendarTime) (time.Time, error) {
	loc, err := time.LoadLocation(v.Timezone)
	if err != nil {
		return time.Time{}, calendar.ErrInvalid
	}
	if v.Kind == "date" {
		return time.ParseInLocation("2006-01-02", v.Value, loc)
	}
	if t, err := time.Parse(time.RFC3339, v.Value); err == nil {
		return t.In(loc), nil
	}
	return time.ParseInLocation("2006-01-02T15:04:05", v.Value, loc)
}
