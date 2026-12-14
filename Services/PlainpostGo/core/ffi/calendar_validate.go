package ffi

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/admission"
)

// Phase 7 decision 11 (P7-t1): the twinned Swift rules answered by the core. ValidateCalendarDraft is the event
// editor's validation and wire create (core/calendar/admission.ValidateDraft, pinned by calendar-draft-v1);
// ResolveCalendarTimes places an event's times in the apps' view zone (core/calendar.ResolveTimes, pinned by
// calendar-time-v1), the one date rule the merged window also applies (resolveWindowEvents). Both are pure: a call
// or submit on either role, before any store exists.

func answerValidateCalendarDraft(_ *core, _ context.Context, request api.Request, _ bool) api.ResponseEnvelope {
	v := request.ValidateCalendarDraft
	create, problem := admission.ValidateDraft(admissionDraft(v.Draft))
	result := &api.ValidateCalendarDraftResult{}
	if problem != nil {
		result.Problem = apiDraftProblem(problem)
	} else {
		result.Create = apiCalendarCreate(create)
	}
	return okResponse(api.Result{ValidateCalendarDraftResult: result})
}

// admissionDraft is the request's draft as admission reads it. An absent calendar stays nil (noCalendar).
func admissionDraft(d api.CalendarDraft) admission.Draft {
	out := admission.Draft{
		Title: d.Title, Guests: d.Guests, Location: d.Location, Notes: d.Notes,
		StartInstant: d.StartInstant, EndInstant: d.EndInstant, AllDay: d.AllDay, TimeZone: d.TimeZone,
		Repeat: string(d.Repeat), Meeting: string(d.Meeting), CalendarID: d.CalendarID, ZoomLink: d.ZoomLink,
	}
	if c := d.Calendar; c != nil {
		out.Calendar = &admission.DraftCollection{
			ID: string(c.ID), Name: c.Name, Color: c.Color, Timezone: c.Timezone,
			Writable: c.Writable, Scheduling: c.Scheduling, Meet: c.Meet,
		}
	}
	return out
}

// apiDraftProblem maps admission's problem field for field: Field and Guest are empty when the code has none.
func apiDraftProblem(p *admission.DraftProblem) *api.CalendarDraftProblem {
	out := &api.CalendarDraftProblem{Code: api.CalendarDraftProblemCode(p.Code)}
	if p.Field != "" {
		field := api.CalendarDraftField(p.Field)
		out.Field = &field
	}
	if p.Guest != "" {
		guest := p.Guest
		out.Guest = &guest
	}
	return out
}

func apiCalendarCreate(c calendar.Create) *api.CalendarWireCreate {
	guests := c.Guests
	if guests == nil {
		guests = []string{}
	}
	return &api.CalendarWireCreate{
		CalendarID: api.CalendarWireIdentifier(c.Calendar), Title: c.Title, Location: c.Location, Notes: c.Notes,
		Start: apiCalendarTime(c.Start), End: apiCalendarTime(c.End), Repeat: api.CalendarWireRepeat(c.Repeat),
		Guests: guests, Conference: api.CalendarWireConference(c.Conference),
	}
}

func apiCalendarTime(t calendar.CalendarTime) api.CalendarWireTime {
	return api.CalendarWireTime{Kind: api.CalendarWireTimeKind(t.Kind), Value: t.Value, Timezone: api.CalendarWireTimeZone(t.Timezone)}
}

func answerResolveCalendarTimes(_ *core, _ context.Context, request api.Request, _ bool) api.ResponseEnvelope {
	r := request.ResolveCalendarTimes
	view, err := calendar.ViewLocation(r.ViewTimeZone)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "ResolveCalendarTimes: viewTimeZone isn't a canonical IANA zone")
	}
	spans := make([]api.CalendarResolvedTimes, 0, len(r.Spans))
	for _, span := range r.Spans {
		start := calendar.CalendarTime{Kind: string(span.Start.Kind), Value: span.Start.Value, Timezone: span.Start.Timezone}
		end := calendar.CalendarTime{Kind: string(span.End.Kind), Value: span.End.Value, Timezone: span.End.Timezone}
		resolved, err := calendar.ResolveTimes(start, end, view)
		var refused *calendar.TimeRefused
		switch {
		case errors.As(err, &refused):
			side := api.CalendarResolvedTimesRefused("start")
			if refused.End {
				side = "end"
			}
			spans = append(spans, api.CalendarResolvedTimes{Refused: &side})
		case err != nil:
			return errorResponse(api.CoreErrorCodeInternal, "ResolveCalendarTimes: "+err.Error())
		default:
			startInstant, endInstant := resolved.Start.UnixMilli(), resolved.End.UnixMilli()
			out := api.CalendarResolvedTimes{StartInstant: &startInstant, EndInstant: &endInstant}
			if resolved.StartDay != "" {
				day := resolved.StartDay
				out.StartDay = &day
			}
			if resolved.EndDay != "" {
				day := resolved.EndDay
				out.EndDay = &day
			}
			spans = append(spans, out)
		}
	}
	return okResponse(api.Result{ResolveCalendarTimesResult: &api.ResolveCalendarTimesResult{Spans: spans}})
}

// resolveWindowEvents is the merged window's date rule (decision 11): every event's startInstant, endInstant and,
// for a date, startDay and endDay come from ResolveTimes in the window's zone, whatever its engine answered, so
// the window and ResolveCalendarTimes never disagree. An event whose times don't resolve is left out (the wire
// codec already refused such a value from the Node; a cached or device row that slipped through would draw nowhere).
func resolveWindowEvents(events []api.CalendarWindowEvent, zone string) []api.CalendarWindowEvent {
	view, err := calendar.ViewLocation(zone)
	if err != nil {
		return events // validateCalendarRequest has checked the window's zone
	}
	out := events[:0]
	for _, event := range events {
		start := calendar.CalendarTime{Kind: string(event.Event.Start.Kind), Value: event.Event.Start.Value, Timezone: string(event.Event.Start.Timezone)}
		end := calendar.CalendarTime{Kind: string(event.Event.End.Kind), Value: event.Event.End.Value, Timezone: string(event.Event.End.Timezone)}
		resolved, err := calendar.ResolveTimes(start, end, view)
		if err != nil {
			continue
		}
		event.StartInstant, event.EndInstant = resolved.Start.UnixMilli(), resolved.End.UnixMilli()
		event.StartDay, event.EndDay = nil, nil
		if resolved.StartDay != "" {
			day := resolved.StartDay
			event.StartDay = &day
		}
		if resolved.EndDay != "" {
			day := resolved.EndDay
			event.EndDay = &day
		}
		out = append(out, event)
	}
	return out
}

func init() {
	registerCalendarUnrouted(api.ValidateCalendarDraftKind, answerValidateCalendarDraft)
	// Pure: a reader answers it before any file exists.
	registerRead(readSpec{Kind: api.ResolveCalendarTimesKind, Has: func(r api.Request) bool { return r.ResolveCalendarTimes != nil },
		Direct: answerResolveCalendarTimes,
	})
}
