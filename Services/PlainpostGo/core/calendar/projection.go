package calendar

import (
	"context"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"strings"
	"time"
	"unicode/utf8"
)

// MergeCoverage retains the last successful refresh time when a fetch fails.
func MergeCoverage(cached WindowSnapshot, refreshed *WindowSnapshot, fetchErr error) WindowSnapshot {
	if fetchErr == nil && refreshed != nil {
		return *refreshed
	}
	cached.Coverage = "cached"
	if cached.RefreshedAt.IsZero() && len(cached.Events) == 0 {
		cached.Coverage = "failed"
	}
	return cached
}

// HiddenResourceStore lists, once per collection, the provider revisions of
// declined copies of not-yet-visible invitations (provider ID to revisions).
// WindowResourceStore is a Store that selects a window's resources by their stored spans (the device store,
// storerules.ResourceSpan): the window read projects those instead of the calendar's every resource. The selection is
// a superset of the resources with an occurrence in the window, so the projection is the same.
type WindowResourceStore interface {
	WindowResources(context.Context, identity.AccountID, []CalendarID, Window) ([]Resource, error)
}

type HiddenResourceStore interface {
	CalendarHiddenResources(context.Context, Connection, CalendarID) (map[string]map[string]bool, error)
}

// hiddenLookup reports whether one resource revision is hidden.
type hiddenLookup func(context.Context, Resource) (bool, error)

func (c *Coordinator) hiddenResources(ctx context.Context, conn Connection, id CalendarID) (hiddenLookup, error) {
	if store, ok := c.store.(HiddenResourceStore); ok {
		rows, err := store.CalendarHiddenResources(ctx, conn, id)
		if err != nil {
			return nil, err
		}
		return func(_ context.Context, r Resource) (bool, error) { return rows[r.ProviderID][r.Revision], nil }, nil
	}
	return c.resourceHidden, nil
}

func (c *Coordinator) resourceHidden(ctx context.Context, r Resource) (bool, error) {
	if hidden, ok := c.store.(interface {
		CalendarResourceHidden(context.Context, Resource) (bool, error)
	}); ok {
		return hidden.CalendarResourceHidden(ctx, r)
	}
	return false, nil
}

func (c *Coordinator) projectResource(ctx context.Context, r Resource, w Window) ([]Event, error) {
	return c.projectResourceWith(ctx, r, w, c.resourceHidden)
}

func (c *Coordinator) projectResourceWith(ctx context.Context, r Resource, w Window, hidden hiddenLookup) ([]Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.Deleted && r.Kind != "google" {
		return nil, nil
	}
	if skip, e := hidden(ctx, r); e != nil {
		return nil, e
	} else if skip {
		return nil, nil
	}
	if c.project == nil {
		return nil, ErrInvalid
	}
	events, err := c.project(ctx, r, w)
	if err != nil {
		return nil, err
	}
	location, err := calendarLocation(w.Timezone)
	if err != nil {
		return nil, err
	}
	out := make([]Event, 0, len(events))
	for _, e := range events {
		if e.Key.Account != r.Account || e.Key.Connection != r.Connection || e.Key.Calendar != r.Calendar || e.Key.ProviderID != r.ProviderID || e.Revision != r.Revision {
			return nil, ErrInvalid
		}
		if e.Cancelled && e.SeriesID != "" {
			if e.Exception && e.Key.RecurrenceID == "" {
				return nil, ErrInvalid
			}
			out = append(out, e)
			continue
		}
		if r.Deleted {
			continue
		}
		// Source zones are kept: a zoned value carries its own offset, a floating
		// value is placed in the requested view and a date is a civil day there.
		start, date, err := parseCalendarTimeIn(e.Start, location)
		if err != nil {
			return nil, err
		}
		end, endDate, err := parseCalendarTimeIn(e.End, location)
		if err != nil {
			return nil, err
		}
		if date != endDate || e.Start.IsFloating() != e.End.IsFloating() || e.Sequence > maxWireCounter {
			return nil, ErrInvalid
		}
		if date {
			// Its days in the view (decision 11), as ResolveTimes reads them.
			resolved, err := ResolveTimes(e.Start, e.End, location)
			if err != nil {
				return nil, err
			}
			start, end = resolved.Start, resolved.End
		} else if !e.Start.IsFloating() {
			// Offset-bearing values keep DST fold instants unambiguous.
			e.Start = CalendarTime{Kind: "date_time", Value: start.Format(time.RFC3339), Timezone: e.Start.Timezone}
			e.End = CalendarTime{Kind: "date_time", Value: end.Format(time.RFC3339), Timezone: e.End.Timezone}
		}
		// A zero-duration timed event is valid; clients give it a minimum height.
		if end.Before(start) || date && !end.After(start) {
			return nil, ErrInvalid
		}
		if err := ValidateEvent(e, r.Account); err != nil {
			return nil, err
		}
		if e, err = fitEventForDisplay(e); err != nil {
			return nil, err
		}
		e.projectionOnly = !start.Before(w.End) || !end.After(w.Start) && !(end.Equal(start) && !start.Before(w.Start))
		if !e.Cancelled && (!e.projectionOnly || e.Exception) {
			out = append(out, e)
		}
	}
	return out, nil
}

// Closed node-calendar-v1 nativeEvent bounds (Unicode scalar values).
const (
	maxWireCounter        = nodecalendarv1.CounterMaximum
	maxEventTitle         = nodecalendarv1.EventTitleMaxLength
	maxEventNotes         = nodecalendarv1.EventNotesMaxLength
	maxEventIdentityField = nodecalendarv1.IdentifierMaxLength
	maxEventStamp         = nodecalendarv1.EventStampMaxLength
	maxEventProviderLink  = nodecalendarv1.EventProviderLinkMaxLength
)

// TextTooLongReason explains why an event whose text was fitted for display
// cannot be edited: saving the fitted text would truncate provider data.
const TextTooLongReason = "This event has more text than Plainpost can edit. Edit it in your calendar provider."

// fitEventForDisplay keeps a read-only presentation of oversized display text
// within the closed wire bounds. A fitted event is never editable. Identity
// fields cannot be altered safely, so an oversized identity is a projection issue.
func fitEventForDisplay(e Event) (Event, error) {
	if !fitsText(e.Key.Organizer, maxEventIdentityField) || !fitsText(e.Key.RecurrenceID, nodecalendarv1.EventKeyRecurrenceIDMaxLength) || !fitsText(e.Revision, maxEventIdentityField) || !fitsText(e.AttendeeAddress, maxEventIdentityField) || !fitsText(string(e.ID), maxEventIdentityField) {
		return e, ErrInvalid
	}
	fitted := false
	fit := func(value string, limit int) string {
		clean := strings.ToValidUTF8(strings.ReplaceAll(value, "\x00", ""), "\uFFFD")
		if utf8.RuneCountInString(clean) > limit {
			count := 0
			for index := range clean {
				if count == limit {
					clean = clean[:index]
					break
				}
				count++
			}
		}
		if clean != value {
			fitted = true
		}
		return clean
	}
	e.Title = fit(e.Title, maxEventTitle)
	e.Location = fit(e.Location, nodecalendarv1.EventLocationMaxLength)
	e.Notes = fit(e.Notes, maxEventNotes)
	if fitted {
		e.CanEditOccurrence, e.CanEditSeries = false, false
		e.DisabledReason = TextTooLongReason
	}
	if !fitsText(e.DisabledReason, maxEventIdentityField) {
		e.DisabledReason = fitDisplayOnly(e.DisabledReason, maxEventIdentityField)
	}
	if !fitsText(e.Stamp, maxEventStamp) {
		e.Stamp = ""
	}
	if !fitsText(e.ProviderLink, maxEventProviderLink) {
		e.ProviderLink = ""
	}
	return e, nil
}

// EventTextFitsWire reports whether an event's editable text can be carried
// losslessly on the closed wire. Edits of events that cannot are refused.
func EventTextFitsWire(e Event) bool {
	return fitsText(e.Title, maxEventTitle) && fitsText(e.Location, nodecalendarv1.EventLocationMaxLength) && fitsText(e.Notes, maxEventNotes)
}

func fitsText(value string, limit int) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0) && utf8.RuneCountInString(value) <= limit
}

func fitDisplayOnly(value string, limit int) string {
	clean := strings.ToValidUTF8(strings.ReplaceAll(value, "\x00", ""), "\uFFFD")
	count := 0
	for index := range clean {
		if count == limit {
			return clean[:index]
		}
		count++
	}
	return clean
}

// consolidateProjection replaces generated slots with explicit exceptions using
// original recurrence identity, not their possibly moved display start time.
// Conflicting exceptions for one slot are dropped and counted as issues.
func consolidateProjection(events []Event) ([]Event, int) {
	type seriesKey struct {
		connection ConnectionID
		calendar   CalendarID
		series     string
	}
	type slotKey struct {
		seriesKey
		recurrence string
	}
	cancelled := map[seriesKey]bool{}
	overrides := map[slotKey]Event{}
	conflicting := map[slotKey]bool{}
	for _, e := range events {
		key := seriesKey{e.Key.Connection, e.Key.Calendar, e.SeriesID}
		if e.SeriesID == "" {
			continue
		}
		if e.Cancelled && !e.Exception {
			cancelled[key] = true
		}
		if e.Exception {
			slot := slotKey{key, e.Key.RecurrenceID}
			if _, exists := overrides[slot]; exists {
				conflicting[slot] = true
			}
			overrides[slot] = e
		}
	}
	out := make([]Event, 0, len(events))
	for _, e := range events {
		key := seriesKey{e.Key.Connection, e.Key.Calendar, e.SeriesID}
		if e.SeriesID != "" {
			if cancelled[key] {
				continue
			}
			slot := slotKey{key, e.Key.RecurrenceID}
			if e.Exception && conflicting[slot] {
				continue
			}
			if !e.Exception {
				if _, exists := overrides[slot]; exists {
					continue
				}
			}
		}
		if !e.Cancelled && !e.projectionOnly {
			out = append(out, e)
		}
	}
	return out, len(conflicting)
}
