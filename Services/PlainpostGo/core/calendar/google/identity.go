package google

import (
	"context"
	"errors"
	"strings"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

var _ calendar.InstanceProvider = (*Client)(nil)

// ResourceIdentities lists the scheduling identity of one stored Google event
// resource: a master (recurring or single) or an exception of a series.
func ResourceIdentities(raw []byte) ([]calendar.ResourceIdentity, error) {
	e, err := fields(raw)
	if err != nil {
		return nil, err
	}
	if e.ICalUID == "" || len(e.ICalUID) > 512 || e.ID == "" {
		return nil, calendar.ErrInvalid
	}
	row := calendar.ResourceIdentity{UID: e.ICalUID, Organizer: normalizeEmail(e.Organizer.Email), Cancelled: e.Status == "cancelled"}
	if len(row.Organizer) > 512 {
		return nil, calendar.ErrInvalid
	}
	if e.RecurringEventID != "" {
		native := e.OriginalStartTime.identity()
		key := calendar.RecurrenceKey(native)
		if native == "" || len(key) < 2 || key[:2] == "X:" {
			return nil, calendar.ErrInvalid
		}
		row.RecurrenceKey, row.NativeRecurrenceID = key, native
	} else {
		row.Recurring = len(e.Recurrence) > 0
	}
	return []calendar.ResourceIdentity{row}, nil
}

// NativeRecurrenceID is the recurrence identity Google events project for a
// canonical key: yyyymmdd for dates and RFC3339 UTC for instants. Floating
// times do not exist in Google Calendar.
func NativeRecurrenceID(key string) (string, error) {
	if len(key) < 3 {
		return "", calendar.ErrInvalid
	}
	value := key[2:]
	switch key[:2] {
	case "D:":
		if len(value) != 8 {
			return "", calendar.ErrInvalid
		}
		return value, nil
	case "T:":
		return value, nil
	}
	return "", calendar.ErrConflict
}

// ResolveInstance finds the provider instance of one generated occurrence of a
// verified stored master, with every page consumed and the identity verified,
// then reads it authoritatively. It never creates or imports an event.
func (c *Client) ResolveInstance(ctx context.Context, col calendar.Collection, master calendar.Resource, recurrenceID, recipient string) (calendar.Resource, error) {
	if _, err := c.collection(ctx, col, false); err != nil {
		return calendar.Resource{}, err
	}
	series, err := fields(master.Data)
	if err != nil {
		return calendar.Resource{}, err
	}
	if series.ID == "" || series.ID != master.ProviderID || series.RecurringEventID != "" || len(series.Recurrence) == 0 || recurrenceID == "" {
		return calendar.Resource{}, calendar.ErrConflict
	}
	wanted := series
	switch key := calendar.RecurrenceKey(recurrenceID); {
	case strings.HasPrefix(key, "D:"):
		wanted.OriginalStartTime = eventTime{Date: key[2:6] + "-" + key[6:8] + "-" + key[8:]}
	default:
		wanted.OriginalStartTime = eventTime{DateTime: recurrenceID}
	}
	id, err := c.resolveInstance(ctx, col, series.ID, wanted, recipient)
	if err != nil {
		return calendar.Resource{}, err
	}
	if id == "" {
		return calendar.Resource{}, calendar.ErrNotFound
	}
	current, err := c.Get(ctx, col, id)
	if err != nil {
		return calendar.Resource{}, err
	}
	actual, err := fields(current.Data)
	if err != nil {
		return calendar.Resource{}, err
	}
	if actual.RecurringEventID != series.ID || !sameInvitation(actual, wanted, recipient) {
		return calendar.Resource{}, errors.New("invitation_unresolved")
	}
	current.Account = master.Account
	return current, nil
}
