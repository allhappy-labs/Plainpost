package google

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

// conferencePendingDelay spaces the bounded re-reads of a pending conference.
var conferencePendingDelay = time.Second

const conferencePendingReads = 2

// InsertBody is the frozen events.insert body of a new event. Google assigns
// iCalUID from the client-chosen id, and the calendar is the organizer.
func InsertBody(e calendar.NewEvent) ([]byte, error) {
	start, err := insertTime(e.Start)
	if err != nil {
		return nil, err
	}
	end, err := insertTime(e.End)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"id": e.ProviderID, "summary": e.Title, "location": e.Location, "description": e.Notes,
		"start": start, "end": end, "reminders": map[string]bool{"useDefault": true},
	}
	if e.Rule != "" {
		body["recurrence"] = []string{"RRULE:" + e.Rule}
	}
	if len(e.Guests) > 0 {
		attendees := make([]map[string]string, len(e.Guests))
		for i, guest := range e.Guests {
			attendees[i] = map[string]string{"email": guest}
		}
		body["attendees"] = attendees
	}
	if e.Meet {
		body["conferenceData"] = map[string]any{"createRequest": map[string]any{
			"requestId":             e.OperationID,
			"conferenceSolutionKey": map[string]string{"type": "hangoutsMeet"},
		}}
	}
	return json.Marshal(body)
}

func insertTime(v calendar.CalendarTime) (map[string]string, error) {
	if v.Kind == "date" {
		return map[string]string{"date": v.Value}, nil
	}
	instant, err := calendar.CalendarInstant(v)
	if err != nil {
		return nil, calendar.ErrInvalid
	}
	return map[string]string{"dateTime": instant.Format(time.RFC3339), "timeZone": v.Timezone}, nil
}

// Create inserts the frozen event once. A 409 means the derived id already
// exists: it is read back and is this create unless it was cancelled. A pending conference is re-read a bounded number of times,
// never requested again.
func (c *Client) Create(ctx context.Context, col calendar.Collection, r calendar.Resource) (calendar.Resource, error) {
	if _, err := c.collection(ctx, col, true); err != nil {
		return calendar.Resource{}, &calendar.NotDispatchedError{Err: err}
	}
	planned, err := fields(r.Data)
	if err != nil || planned.ID == "" || planned.ID != r.ProviderID {
		return calendar.Resource{}, &calendar.NotDispatchedError{Err: calendar.ErrInvalid}
	}
	updates := "none"
	if len(planned.Attendees) > 0 {
		updates = "all"
	}
	q := url.Values{"sendUpdates": {updates}, "conferenceDataVersion": {"1"}}
	if err := calendar.CheckDispatchFence(ctx); err != nil {
		return calendar.Resource{}, err
	}
	body, err := c.request(ctx, "POST", apiURL+"/calendars/"+url.PathEscape(col.ProviderID)+"/events?"+q.Encode(), r.Data, http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		return c.createFailed(ctx, col, r, err)
	}
	result, err := resource(col, body)
	if err != nil {
		return calendar.Resource{}, err
	}
	if result.ProviderID != r.ProviderID || !validETag(result.Revision) {
		return calendar.Resource{}, invalidResponse()
	}
	return c.settleConference(ctx, col, result), nil
}

// createFailed sorts a failed insert: an id already there, a rejection that made
// nothing, a refusal that was never admitted, and anything ambiguous, which the
// caller must read back.
func (c *Client) createFailed(ctx context.Context, col calendar.Collection, r calendar.Resource, failure error) (calendar.Resource, error) {
	var api *APIError
	if !errors.As(failure, &api) {
		return calendar.Resource{}, failure
	}
	switch {
	case api.Status == 409:
		current, err := c.Get(ctx, col, r.ProviderID)
		if err != nil {
			return calendar.Resource{}, err
		}
		if !CreatedIdentity(current) {
			return calendar.Resource{}, calendar.ErrConflict
		}
		return c.settleConference(ctx, col, current), calendar.ErrAlreadyCreated
	case api.Status == 429 || isBackoff(failure) && api.Status < 500:
		// Refused for rate or quota: nothing was made, and it can go again later.
		return calendar.Resource{}, &calendar.NotDispatchedError{Err: failure}
	case api.Status >= 400 && api.Status < 500 && api.Status != 408:
		return calendar.Resource{}, errors.Join(calendar.ErrConflict, failure)
	}
	return calendar.Resource{}, failure
}

func isBackoff(err error) bool {
	var backoff *BackoffError
	return errors.As(err, &backoff)
}

func (c *Client) settleConference(ctx context.Context, col calendar.Collection, result calendar.Resource) calendar.Resource {
	for read := 0; read < conferencePendingReads && conferenceStatus(result) == "pending"; read++ {
		select {
		case <-ctx.Done():
			return result
		case <-time.After(conferencePendingDelay):
		}
		fresh, err := c.Get(ctx, col, result.ProviderID)
		if err != nil {
			return result
		}
		result = fresh
	}
	return result
}

func conferenceStatus(r calendar.Resource) string {
	e, err := fields(r.Data)
	if err != nil {
		return ""
	}
	return e.ConferenceData.CreateRequest.Status.StatusCode
}

// CreatedIdentity reports that a provider copy is the event its client-chosen id
// names. The id comes from a 128-bit seed, so it alone is the proof.
func CreatedIdentity(r calendar.Resource) bool {
	e, err := fields(r.Data)
	return err == nil && e.ID != "" && e.ID == r.ProviderID && e.Status != "cancelled"
}

// ConferenceFailed reports that Google could not add the requested conference.
func ConferenceFailed(r calendar.Resource) bool { return conferenceStatus(r) == "failure" }

// PlannedResource is the copy Google will hold of a frozen insert, as far as the
// event's identity goes, so its opaque ID can be known before the write.
func PlannedResource(col calendar.Collection, r calendar.Resource) (calendar.Resource, error) {
	body, err := object(r.Data)
	if err != nil {
		return r, err
	}
	body["iCalUID"], _ = json.Marshal(r.ProviderID + "@google.com")
	body["organizer"], _ = json.Marshal(map[string]any{"email": col.ProviderID, "self": true})
	data, err := json.Marshal(body)
	if err != nil {
		return r, invalidResponse()
	}
	r.Data = data
	return r, nil
}
