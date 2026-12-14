// Package admission prepares, inspects and proves calendar creates and edits:
// the frozen provider write a command admits, the event ID a client finds in
// its week, the edit policy a projected event carries, and whether a provider
// copy proves an admitted write applied. It is host-free: the Node's
// clientapi and a device engine run the same admission over their own stores.
package admission

import (
	"bytes"
	"context"
	"sort"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
)

// A first occurrence falls within a week of its start, whatever the preset.
const calendarCreateProjectionDays = 8

// CreateWindow is the window a create's first occurrence is projected and
// refreshed in.
func CreateWindow(start calendar.CalendarTime) (calendar.Window, error) {
	instant, err := calendar.CalendarInstant(start)
	if err != nil {
		return calendar.Window{}, err
	}
	return calendar.Window{Start: instant.Add(-time.Hour), End: instant.AddDate(0, 0, calendarCreateProjectionDays), Timezone: start.Timezone}, nil
}

// PrepareCreate freezes a new event's provider write and names the event ID a
// window read of the provider's copy will find.
func PrepareCreate(ctx context.Context, c calendar.Connection, col calendar.Collection, e calendar.NewEvent, now time.Time) (calendar.PreparedCreate, error) {
	r := calendar.Resource{Account: c.Account, Connection: c.ID, Calendar: col.ID, Kind: c.Kind, ProviderID: e.ProviderID}
	var err error
	var planned calendar.Resource
	switch c.Kind {
	case "google":
		if r.Data, err = google.InsertBody(e); err != nil {
			return calendar.PreparedCreate{}, err
		}
		if planned, err = google.PlannedResource(col, r); err != nil {
			return calendar.PreparedCreate{}, err
		}
	default:
		if r.Data, err = ical.BuildCreatedEvent(e, now); err != nil {
			return calendar.PreparedCreate{}, err
		}
		planned = r
	}
	id, err := calendarCreatedEventID(ctx, c, col, planned, e.Start)
	if err != nil {
		return calendar.PreparedCreate{}, err
	}
	return calendar.PreparedCreate{Resource: r, Event: id}, nil
}

// calendarCreatedEventID projects a resource the way a window read will and names
// the first occurrence, so the ID is the one a client finds in its week.
func calendarCreatedEventID(ctx context.Context, c calendar.Connection, col calendar.Collection, r calendar.Resource, start calendar.CalendarTime) (calendar.EventID, error) {
	w, err := CreateWindow(start)
	if err != nil {
		return "", err
	}
	events, err := projectCalendarCreate(ctx, c, col, r, w)
	if err != nil {
		return "", err
	}
	type slot struct {
		id calendar.EventID
		at time.Time
	}
	slots := make([]slot, 0, len(events))
	for _, event := range events {
		at, err := calendar.CalendarInstant(event.Start)
		if err != nil {
			return "", err
		}
		slots = append(slots, slot{event.ID, at})
	}
	if len(slots) == 0 {
		return "", calendar.ErrInvalid
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i].at.Before(slots[j].at) })
	return slots[0].id, nil
}

func projectCalendarCreate(ctx context.Context, c calendar.Connection, col calendar.Collection, r calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
	if c.Kind == "google" {
		return google.ProjectStoredWindow(ctx, c.AttendeeAddress, col, r, w)
	}
	doc, err := ical.Decode(r.Data)
	if err != nil {
		return nil, err
	}
	return ical.Project(ctx, doc, calendar.EventKey{Account: r.Account, Connection: r.Connection, Calendar: r.Calendar, ProviderID: r.ProviderID}, w)
}

// InspectCreate proves a provider copy is this create and reads what
// the receipt reports about it.
func InspectCreate(ctx context.Context, c calendar.Connection, col calendar.Collection, r calendar.Resource, o calendar.OperationRecord) (calendar.CreatedEvent, bool) {
	if o.Command.Create == nil || o.Frozen == nil || !ReconcileCreate(r, o) {
		return calendar.CreatedEvent{}, false
	}
	r.Account, r.Connection, r.Calendar, r.Kind = o.Account, c.ID, col.ID, c.Kind
	created := calendar.CreatedEvent{}
	// A reply the projection can't read keeps the ID named at admission.
	if id, err := calendarCreatedEventID(ctx, c, col, r, o.Command.Create.Start); err == nil {
		created.ID = id
	}
	if c.Kind == "google" && o.Command.Create.Conference == "google_meet" && google.ConferenceFailed(r) {
		created.Code = calendar.CreateCodeMeetUnavailable
	}
	return created, true
}

// ReconcileCreate proves from a provider copy that the frozen create
// applied.
func ReconcileCreate(r calendar.Resource, o calendar.OperationRecord) bool {
	if r.Deleted || r.ProviderID != o.Frozen.Prepared.ProviderID {
		return false
	}
	if r.Kind == "google" {
		return google.CreatedIdentity(r)
	}
	// A server may rewrite what it stores. Anything but the written intent stays
	// unproven, so a later change can't let this operation's older mail go out.
	return bytes.Equal(r.Data, o.Frozen.Prepared.Data) || ical.SameWrittenIntent(o.Frozen.Prepared.Data, r.Data, o.Frozen.Attendee, false)
}
