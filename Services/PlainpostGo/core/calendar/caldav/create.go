package caldav

import (
	"context"
	"errors"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	calendarical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
)

// Create writes the frozen event once, create-if-absent. A 412 means the derived
// resource already exists: it is read back and is this create only if it carries
// the same UID.
func (c *Client) Create(ctx context.Context, col calendar.Collection, r calendar.Resource) (calendar.Resource, error) {
	wanted, err := calendarical.Decode(r.Data)
	if err != nil {
		return calendar.Resource{}, &calendar.NotDispatchedError{Err: calendar.ErrInvalid}
	}
	written, err := c.Put(ctx, col, r, "")
	if err == nil {
		return written, nil
	}
	if errors.Is(err, calendar.ErrConflict) {
		current, readErr := c.Get(ctx, col, r.ProviderID)
		if readErr != nil {
			return calendar.Resource{}, readErr
		}
		doc, decodeErr := calendarical.Decode(current.Data)
		if decodeErr != nil || calendarical.UID(doc) != calendarical.UID(wanted) {
			return calendar.Resource{}, calendar.ErrConflict
		}
		return current, calendar.ErrAlreadyCreated
	}
	var backoff *BackoffError
	if errors.As(err, &backoff) && backoff.Status == 429 {
		return calendar.Resource{}, &calendar.NotDispatchedError{Err: err}
	}
	var status *statusError
	if errors.As(err, &status) && status.code >= 400 && status.code < 500 && status.code != 408 {
		return calendar.Resource{}, errors.Join(calendar.ErrConflict, err)
	}
	return calendar.Resource{}, err
}
