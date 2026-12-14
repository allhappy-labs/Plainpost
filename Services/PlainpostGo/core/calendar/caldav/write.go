package caldav

import (
	"context"
	"errors"
	"net/http"
	"strings"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	calendarical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
)

var _ calendar.Provider = (*Client)(nil)

func validTag(tag string) bool {
	return len(tag) >= 2 && tag[0] == '"' && tag[len(tag)-1] == '"' && !strings.ContainsAny(tag[1:len(tag)-1], "\"\r\n")
}
func (c *Client) Put(ctx context.Context, col calendar.Collection, resource calendar.Resource, expected string) (calendar.Resource, error) {
	if !col.Writable {
		return calendar.Resource{}, errors.New("caldav_collection_read_only")
	}
	if expected != "" && !validTag(expected) {
		return calendar.Resource{}, errors.New("caldav_invalid_etag_precondition")
	}
	if resource.ScheduleTag != "" && !validTag(resource.ScheduleTag) {
		return calendar.Resource{}, errors.New("caldav_invalid_schedule_precondition")
	}
	if expected == "" && resource.Revision != "" {
		return calendar.Resource{}, errors.New("caldav_existing_resource_requires_etag")
	}
	if _, err := calendarical.Decode(resource.Data); err != nil {
		return calendar.Resource{}, err
	}
	u, err := c.collectionURL(col)
	if err != nil {
		return calendar.Resource{}, err
	}
	target, err := c.resourceURL(u, resource.ProviderID)
	if err != nil {
		return calendar.Resource{}, err
	}
	headers := http.Header{"Content-Type": {"text/calendar; charset=utf-8"}}
	if expected == "" {
		headers.Set("If-None-Match", "*")
	} else {
		headers.Set("If-Match", expected)
	}
	if resource.ScheduleTag != "" {
		headers.Set("If-Schedule-Tag-Match", resource.ScheduleTag)
	}
	if err := calendar.CheckDispatchFence(ctx); err != nil {
		return calendar.Resource{}, err
	}
	rep, err := c.request(ctx, "PUT", target, resource.Data, headers)
	if err != nil {
		return calendar.Resource{}, writeError(col, err)
	}
	if rep.header.Get("ETag") == "" {
		// Scheduling servers may transform the object; obtain their authoritative
		// representation once, without replaying a successful mutation.
		result, err := c.Get(ctx, col, target.String())
		if err != nil {
			return calendar.Resource{}, writeError(col, err)
		}
		return result, nil
	}
	resource.ProviderID = target.String()
	resource.Revision = rep.header.Get("ETag")
	resource.ScheduleTag = rep.header.Get("Schedule-Tag")
	resource.Calendar = col.ID
	resource.Connection = col.Connection
	resource.Kind = "caldav"
	return resource, nil
}

func writeError(col calendar.Collection, err error) error {
	if col.Scheduling {
		return &calendar.DeliveryError{Owner: "caldav_server", Attempted: true, Err: err}
	}
	return err
}

func (c *Client) Respond(ctx context.Context, col calendar.Collection, resource calendar.Resource, attendee string, participation calendar.Participation) (calendar.Resource, error) {
	u, err := c.collectionURL(col)
	if err != nil {
		return calendar.Resource{}, err
	}
	c.mu.Lock()
	addresses := append([]string(nil), c.scheduling[u.String()]...)
	c.mu.Unlock()
	if !col.Scheduling || !col.Writable || len(addresses) == 0 {
		return calendar.Resource{}, ErrSchedulingUnavailable
	}
	normalized := strings.TrimPrefix(strings.ToLower(attendee), "mailto:")
	recognized := false
	for _, a := range addresses {
		if strings.TrimPrefix(strings.ToLower(a), "mailto:") == normalized {
			recognized = true
		}
	}
	if !recognized {
		return calendar.Resource{}, errors.New("caldav_unknown_attendee_address")
	}
	doc, err := calendarical.Decode(resource.Data)
	if err != nil {
		return calendar.Resource{}, err
	}
	data, err := calendarical.AttendeeCopy(doc, attendee, participation)
	if err != nil {
		return calendar.Resource{}, err
	}
	resource.Data = data
	return c.Put(ctx, col, resource, resource.Revision)
}

// RespondPrepared writes the attendee copy frozen at admission to a scheduling
// collection with ETag and Schedule-Tag preconditions; the server delivers it.
func (c *Client) RespondPrepared(ctx context.Context, col calendar.Collection, source, prepared calendar.Resource, attendee string, response calendar.Participation) (calendar.Resource, error) {
	u, e := c.collectionURL(col)
	if e != nil {
		return calendar.Resource{}, &calendar.NotDispatchedError{Err: e}
	}
	c.mu.Lock()
	addresses := append([]string(nil), c.scheduling[u.String()]...)
	c.mu.Unlock()
	recognized := false
	for _, a := range addresses {
		if strings.EqualFold(strings.TrimPrefix(a, "mailto:"), attendee) {
			recognized = true
		}
	}
	if !col.Scheduling || !col.Writable || !recognized || prepared.ProviderID != source.ProviderID || prepared.Revision != source.Revision {
		// Checked before any request: the server owner cannot accept this response.
		return calendar.Resource{}, &calendar.NotDispatchedError{Err: calendar.ErrConflict}
	}
	return c.Put(ctx, col, prepared, source.Revision)
}
