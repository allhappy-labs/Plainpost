package google

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/google/uuid"
)

type checkpoint struct {
	Version                  int
	Scope, Token, Generation string
}

func encodeCheckpoint(cp checkpoint) string {
	b, _ := json.Marshal(cp)
	return base64.RawURLEncoding.EncodeToString(b)
}
func decodeCheckpoint(raw string, col calendar.Collection) (checkpoint, error) {
	if raw == "" {
		return checkpoint{Version: 1, Scope: checkpointScope(col), Generation: uuid.NewString()}, nil
	}
	if len(raw) > 128<<10 {
		return checkpoint{}, errors.New("google_calendar_invalid_checkpoint")
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	var cp checkpoint
	if err != nil || json.Unmarshal(b, &cp) != nil || cp.Version != 1 || cp.Scope != checkpointScope(col) || cp.Generation == "" || cp.Token == "" {
		return checkpoint{}, errors.New("google_calendar_invalid_checkpoint")
	}
	return cp, nil
}
func (c *Client) Fetch(ctx context.Context, col calendar.Collection, rawCheckpoint string) (calendar.Batch, error) {
	if _, err := c.collection(ctx, col, false); err != nil {
		return calendar.Batch{}, err
	}
	cp, err := decodeCheckpoint(rawCheckpoint, col)
	if err != nil {
		return calendar.Batch{}, err
	}
	batch, err := c.fetch(ctx, col, cp)
	var api *APIError
	if cp.Token != "" && errors.As(err, &api) && api.Status == 410 {
		fresh, _ := decodeCheckpoint("", col)
		batch, err = c.fetch(ctx, col, fresh)
		if err == nil {
			batch.Reset = true
		}
	}
	return batch, err
}

// maxEventsPage is the events page size a sync asks for first.
const maxEventsPage = 2500

func (c *Client) fetch(ctx context.Context, col calendar.Collection, cp checkpoint) (calendar.Batch, error) {
	batch := calendar.Batch{}
	page := ""
	seen := map[string]bool{}
	size := maxEventsPage
	for {
		q := url.Values{"singleEvents": {"false"}, "showDeleted": {"true"}, "maxResults": {strconv.Itoa(size)}}
		if cp.Token != "" {
			q.Set("syncToken", cp.Token)
		}
		if page != "" {
			q.Set("pageToken", page)
		}
		data, err := c.request(ctx, "GET", apiURL+"/calendars/"+url.PathEscape(col.ProviderID)+"/events?"+q.Encode(), nil, nil)
		if errors.Is(err, errResponseTooLarge) && size > 1 {
			// A page of long events (Teams and Zoom descriptions) passed the
			// response bound: ask for the same page with half as many. Without
			// this, a full sync failed at the same page on every refresh.
			size /= 2
			continue
		}
		if err != nil {
			return calendar.Batch{}, err
		}
		var result struct {
			Items                        []json.RawMessage
			NextPageToken, NextSyncToken string
		}
		if json.Unmarshal(data, &result) != nil {
			return calendar.Batch{}, invalidResponse()
		}
		for _, item := range result.Items {
			r, err := resource(col, item)
			if err != nil {
				return calendar.Batch{}, err
			}
			batch.Resources = append(batch.Resources, r)
		}
		if len(batch.Resources) > maxEnumeration {
			return calendar.Batch{}, errors.New("google_calendar_enumeration_limit")
		}
		page = result.NextPageToken
		if page == "" {
			if result.NextSyncToken == "" {
				return calendar.Batch{}, errors.New("google_calendar_missing_checkpoint")
			}
			cp.Token = result.NextSyncToken
			batch.Checkpoint = encodeCheckpoint(cp)
			batch.Complete = true
			return batch, nil
		}
		// The page bound scales with a halved page size, so a calendar the full
		// pages could list still fits.
		if len(seen) >= maxPages*(maxEventsPage/size)-1 {
			return calendar.Batch{}, errors.New("google_calendar_enumeration_limit")
		}
		if seen[page] {
			return calendar.Batch{}, errors.New("google_calendar_pagination_cycle")
		}
		seen[page] = true
	}
}

type participant struct {
	Email          string
	Self           bool
	ResponseStatus string
}
type eventTime struct{ Date, DateTime, TimeZone string }
type eventFields struct {
	ID, ETag, ICalUID, Summary, Location, Description, Status, Updated, HTMLLink, RecurringEventID string
	Sequence                                                                                       uint64
	Organizer                                                                                      participant
	Attendees                                                                                      []participant
	GuestsCanModify, Locked                                                                        bool
	Recurrence                                                                                     []string
	Start, End, OriginalStartTime                                                                  eventTime
	HangoutLink                                                                                    string
	ConferenceData                                                                                 conferenceData
}

type conferenceData struct {
	EntryPoints []struct {
		EntryPointType, URI string
	}
	CreateRequest struct {
		Status struct{ StatusCode string }
	}
}

// conferenceURL is the event's video link. Only https links reach a client.
func (e eventFields) conferenceURL() string {
	link := e.HangoutLink
	if link == "" {
		for _, point := range e.ConferenceData.EntryPoints {
			if point.EntryPointType == "video" {
				link = point.URI
				break
			}
		}
	}
	if !strings.HasPrefix(link, "https://") {
		return ""
	}
	return link
}

func fields(data []byte) (eventFields, error) {
	var e eventFields
	if json.Unmarshal(data, &e) != nil {
		return e, invalidResponse()
	}
	return e, nil
}

// identity is the canonical recurrence identity shared with iCalendar:
// yyyymmdd for a date and RFC3339 UTC for an instant.
func (e eventTime) identity() string {
	if e.Date != "" {
		if parsed, err := time.Parse("2006-01-02", e.Date); err == nil {
			return parsed.Format("20060102")
		}
		return e.Date
	}
	if parsed, err := time.Parse(time.RFC3339, e.DateTime); err == nil {
		return parsed.UTC().Format(time.RFC3339)
	}
	return e.DateTime
}

// apiOriginalStart is Google's own form of an original start, used only when
// querying Google.
func (e eventTime) apiOriginalStart() string {
	if e.Date != "" {
		return e.Date
	}
	return e.identity()
}

// calendarTime keeps the event's zone, or its calendar's zone when the event
// names none, with the provider's exact instant at that zone's offset. The
// offset keeps both sides of a repeated DST hour distinct.
func (e eventTime) calendarTime(zone string) calendar.CalendarTime {
	// Only a canonical zone is emitted (calendar.EmittedTimeZone): the event's, else the calendar's, else UTC.
	zone, loc := calendar.EmittedTimeZone(e.TimeZone, zone)
	if e.Date != "" {
		return calendar.CalendarTime{Kind: "date", Value: e.Date, Timezone: zone}
	}
	parsed, err := time.Parse(time.RFC3339, e.DateTime)
	if err != nil {
		return calendar.CalendarTime{Kind: "date_time", Value: e.DateTime, Timezone: zone}
	}
	return calendar.CalendarTime{Kind: "date_time", Value: parsed.In(loc).Format(time.RFC3339), Timezone: zone}
}
func selfAttendee(e eventFields, recipient string) (participant, bool) {
	var self participant
	count := 0
	for _, a := range e.Attendees {
		if a.Self {
			self = a
			count++
		}
	}
	return self, count == 1 && normalizeEmail(self.Email) != "" && normalizeEmail(self.Email) == normalizeEmail(recipient)
}

// Project keeps raw resources authoritative; it projects a master or exception
// without expanding recurrence into a display-window-specific sync stream.
func (c *Client) Project(col calendar.Collection, r calendar.Resource) (calendar.Event, error) {
	e, err := fields(r.Data)
	if err != nil {
		return calendar.Event{}, err
	}
	c.mu.Lock()
	primary := c.primary
	known := c.collections[col.ProviderID]
	c.mu.Unlock()
	self, respond := selfAttendee(e, primary)
	editable := known.Writable && !e.Locked && (e.Organizer.Self || e.GuestsCanModify) && e.Status != "cancelled"
	result := calendar.Event{Key: calendar.EventKey{Account: r.Account, Connection: r.Connection, Calendar: r.Calendar, ProviderID: e.ID, UID: e.ICalUID, Organizer: normalizeEmail(e.Organizer.Email), RecurrenceID: e.OriginalStartTime.identity()}, Revision: r.Revision, Sequence: e.Sequence, Stamp: e.Updated, Title: e.Summary, Location: e.Location, Notes: e.Description, Start: e.Start.calendarTime(known.Timezone), End: e.End.calendarTime(known.Timezone), Recurring: len(e.Recurrence) > 0 || e.RecurringEventID != "", Cancelled: r.Deleted || e.Status == "cancelled", ProviderLink: e.HTMLLink, CanEditOccurrence: editable, CanEditSeries: editable && e.RecurringEventID == "", CanRespond: known.Writable && respond && e.Status != "cancelled", ConferenceURL: e.conferenceURL()}
	identityBytes, _ := json.Marshal(result.Key)
	sum := sha256.Sum256(identityBytes)
	result.ID = calendar.EventID(hex.EncodeToString(sum[:]))
	if respond {
		result.AttendeeAddress = normalizeEmail(self.Email)
		result.Response = calendar.Participation(self.ResponseStatus)
	}
	if !known.Writable {
		result.DisabledReason = "google_calendar_read_only"
	}
	return result, nil
}
