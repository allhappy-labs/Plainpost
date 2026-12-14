package google

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

var _ calendar.Provider = (*Client)(nil)

func validETag(tag string) bool {
	return len(tag) >= 2 && tag[0] == '"' && tag[len(tag)-1] == '"' && !strings.ContainsAny(tag[1:len(tag)-1], "\"\r\n")
}
func unresolved() error { return errors.New("invitation_unresolved") }
func sameInvitation(candidate, wanted eventFields, recipient string) bool {
	if wanted.ICalUID == "" || wanted.Organizer.Email == "" || candidate.Status == "cancelled" || candidate.ICalUID != wanted.ICalUID || normalizeEmail(candidate.Organizer.Email) != normalizeEmail(wanted.Organizer.Email) || candidate.OriginalStartTime.identity() != wanted.OriginalStartTime.identity() {
		return false
	}
	if recipient != "" {
		_, ok := selfAttendee(candidate, recipient)
		return ok
	}
	return candidate.Organizer.Self || candidate.GuestsCanModify
}

// resolve never creates or imports an event. Imported invitations and vanished
// provider IDs must resolve uniquely across every UID lookup page, followed by
// an authoritative GET and identity revalidation before a conditional mutation.
func (c *Client) resolve(ctx context.Context, col calendar.Collection, r calendar.Resource, recipient string) (calendar.Resource, error) {
	if r.Calendar != "" && r.Calendar != col.ID || r.Connection != "" && r.Connection != col.Connection {
		return calendar.Resource{}, unresolved()
	}
	wanted, err := fields(r.Data)
	if err != nil {
		return calendar.Resource{}, err
	}
	if r.ProviderID != "" {
		current, err := c.Get(ctx, col, r.ProviderID)
		if err == nil {
			actual, e := fields(current.Data)
			if e != nil {
				return calendar.Resource{}, e
			}
			if wanted.ICalUID != "" && (actual.ICalUID != wanted.ICalUID || normalizeEmail(actual.Organizer.Email) != normalizeEmail(wanted.Organizer.Email) || actual.OriginalStartTime.identity() != wanted.OriginalStartTime.identity()) {
				return calendar.Resource{}, unresolved()
			}
			current.Account = r.Account
			return current, nil
		}
		if !errors.Is(err, calendar.ErrNotFound) {
			return calendar.Resource{}, err
		}
	}
	if wanted.ICalUID == "" || wanted.Organizer.Email == "" {
		return calendar.Resource{}, unresolved()
	}
	page := ""
	seen := map[string]bool{}
	matched := ""
	masters := map[string]bool{}
	count := 0
	for {
		q := url.Values{"iCalUID": {wanted.ICalUID}, "singleEvents": {"false"}, "showDeleted": {"false"}, "maxResults": {"2500"}}
		if page != "" {
			q.Set("pageToken", page)
		}
		data, err := c.request(ctx, "GET", apiURL+"/calendars/"+url.PathEscape(col.ProviderID)+"/events?"+q.Encode(), nil, nil)
		if err != nil {
			return calendar.Resource{}, err
		}
		var result struct {
			Items         []json.RawMessage
			NextPageToken string
		}
		if json.Unmarshal(data, &result) != nil {
			return calendar.Resource{}, invalidResponse()
		}
		for _, item := range result.Items {
			count++
			if count > maxEnumeration {
				return calendar.Resource{}, errors.New("google_calendar_enumeration_limit")
			}
			e, err := fields(item)
			if err != nil {
				return calendar.Resource{}, err
			}
			if sameInvitation(e, wanted, recipient) {
				if e.ID == "" || matched != "" {
					return calendar.Resource{}, unresolved()
				}
				matched = e.ID
			}
			masterIdentity := wanted
			masterIdentity.OriginalStartTime = eventTime{}
			if wanted.OriginalStartTime.identity() != "" && len(e.Recurrence) > 0 && e.ID != "" && sameInvitation(e, masterIdentity, recipient) {
				masters[e.ID] = true
			}
		}
		page = result.NextPageToken
		if page == "" {
			break
		}
		if seen[page] || len(seen) >= maxPages-1 {
			return calendar.Resource{}, errors.New("google_calendar_pagination_cycle")
		}
		seen[page] = true
	}
	for master := range masters {
		instance, err := c.resolveInstance(ctx, col, master, wanted, recipient)
		if err != nil {
			return calendar.Resource{}, err
		}
		if instance != "" {
			if matched != "" && matched != instance {
				return calendar.Resource{}, unresolved()
			}
			matched = instance
		}
	}
	if matched == "" {
		return calendar.Resource{}, unresolved()
	}
	current, err := c.Get(ctx, col, matched)
	if err != nil {
		if errors.Is(err, calendar.ErrNotFound) {
			return calendar.Resource{}, unresolved()
		}
		return calendar.Resource{}, err
	}
	actual, err := fields(current.Data)
	if err != nil {
		return calendar.Resource{}, err
	}
	if !sameInvitation(actual, wanted, recipient) {
		return calendar.Resource{}, unresolved()
	}
	current.Account = r.Account
	return current, nil
}

// A normal generated occurrence is absent from singleEvents=false results.
// Ask the verified master for the exact original start, then still verify every
// returned instance and consume every page before choosing a unique target.
func (c *Client) resolveInstance(ctx context.Context, col calendar.Collection, master string, wanted eventFields, recipient string) (string, error) {
	page, matched := "", ""
	seen := map[string]bool{}
	count := 0
	for {
		q := url.Values{"originalStart": {wanted.OriginalStartTime.apiOriginalStart()}, "showDeleted": {"true"}, "maxResults": {"2500"}}
		if page != "" {
			q.Set("pageToken", page)
		}
		data, err := c.request(ctx, "GET", eventURL(col, master)+"/instances?"+q.Encode(), nil, nil)
		if err != nil {
			return "", err
		}
		var result struct {
			Items         []json.RawMessage
			NextPageToken string
		}
		if json.Unmarshal(data, &result) != nil {
			return "", invalidResponse()
		}
		for _, item := range result.Items {
			count++
			if count > maxEnumeration {
				return "", errors.New("google_calendar_enumeration_limit")
			}
			e, err := fields(item)
			if err != nil {
				return "", err
			}
			if e.RecurringEventID == master && sameInvitation(e, wanted, recipient) {
				if e.ID == "" || matched != "" {
					return "", unresolved()
				}
				matched = e.ID
			}
		}
		page = result.NextPageToken
		if page == "" {
			return matched, nil
		}
		if seen[page] || len(seen) >= maxPages-1 {
			return "", errors.New("google_calendar_pagination_cycle")
		}
		seen[page] = true
	}
}
func (c *Client) Put(ctx context.Context, col calendar.Collection, r calendar.Resource, expected string) (calendar.Resource, error) {
	if _, err := c.collection(ctx, col, true); err != nil {
		return calendar.Resource{}, err
	}
	current, err := c.resolve(ctx, col, r, "")
	if err != nil {
		return calendar.Resource{}, err
	}
	if !validETag(expected) {
		return calendar.Resource{}, errors.New("google_calendar_etag_required")
	}
	if current.Revision != expected {
		return calendar.Resource{}, calendar.ErrConflict
	}
	event, err := fields(current.Data)
	if err != nil {
		return calendar.Resource{}, err
	}
	if event.Status == "cancelled" || event.Locked || (!event.Organizer.Self && !event.GuestsCanModify) {
		return calendar.Resource{}, errors.New("google_calendar_organizer_edit_forbidden")
	}
	wanted, err := object(r.Data)
	if err != nil {
		return calendar.Resource{}, err
	}
	body, err := object(current.Data)
	if err != nil {
		return calendar.Resource{}, err
	}
	// Only shared editor fields are mutable. Everything else comes from the GET,
	// including fields unknown to this client and all conference/guest/series data.
	for _, key := range []string{"summary", "location", "description", "start", "end"} {
		if value, ok := wanted[key]; ok {
			if key == "start" || key == "end" {
				original, err := object(body[key])
				if err != nil {
					return calendar.Resource{}, err
				}
				changes, err := object(value)
				if err != nil {
					return calendar.Resource{}, err
				}
				for field, v := range changes {
					original[field] = v
				}
				if _, date := changes["date"]; date {
					delete(original, "dateTime")
				}
				if _, dateTime := changes["dateTime"]; dateTime {
					delete(original, "date")
				}
				value, err = json.Marshal(original)
				if err != nil {
					return calendar.Resource{}, invalidResponse()
				}
			}
			body[key] = value
		}
	}
	patch := map[string]json.RawMessage{}
	for _, key := range []string{"summary", "location", "description", "start", "end"} {
		if _, changed := wanted[key]; changed {
			patch[key] = body[key]
		}
	}
	data, err := json.Marshal(patch)
	if err != nil {
		return calendar.Resource{}, invalidResponse()
	}
	return c.mutate(ctx, col, current, "PATCH", data)
}
func (c *Client) Respond(ctx context.Context, col calendar.Collection, r calendar.Resource, recipient string, participation calendar.Participation) (calendar.Resource, error) {
	if _, err := c.collection(ctx, col, true); err != nil {
		return calendar.Resource{}, err
	}
	switch participation {
	case "needsAction", "accepted", "tentative", "declined":
	default:
		return calendar.Resource{}, errors.New("google_calendar_invalid_response_status")
	}
	if normalizeEmail(recipient) == "" {
		return calendar.Resource{}, unresolved()
	}
	current, err := c.resolve(ctx, col, r, recipient)
	if err != nil {
		return calendar.Resource{}, err
	}
	if current.ProviderID == r.ProviderID && (!validETag(r.Revision) || r.Revision != current.Revision) {
		return calendar.Resource{}, calendar.ErrConflict
	}
	event, err := fields(current.Data)
	if err != nil {
		return calendar.Resource{}, err
	}
	self, ok := selfAttendee(event, recipient)
	if !ok || event.Status == "cancelled" {
		return calendar.Resource{}, unresolved()
	}
	// Google's attendeesOmitted response semantics update this participant only;
	// other attendees and all other event fields remain provider-owned.
	data, _ := json.Marshal(map[string]any{"attendeesOmitted": true, "attendees": []map[string]string{{"email": self.Email, "responseStatus": string(participation)}}})
	return c.mutate(ctx, col, current, "PATCH", data)
}
func (c *Client) mutate(ctx context.Context, col calendar.Collection, current calendar.Resource, method string, data []byte) (calendar.Resource, error) {
	if !validETag(current.Revision) {
		return calendar.Resource{}, errors.New("google_calendar_etag_required")
	}
	q := url.Values{"sendUpdates": {"all"}, "conferenceDataVersion": {"1"}, "supportsAttachments": {"true"}}
	if err := calendar.CheckDispatchFence(ctx); err != nil {
		return calendar.Resource{}, err
	}
	body, err := c.request(ctx, method, eventURL(col, current.ProviderID)+"?"+q.Encode(), data, http.Header{"Content-Type": {"application/json"}, "If-Match": {current.Revision}})
	if err != nil {
		return calendar.Resource{}, &calendar.DeliveryError{Owner: "google", Attempted: true, Err: err}
	}
	result, err := resource(col, body)
	if err == nil && (result.ProviderID != current.ProviderID || !validETag(result.Revision)) {
		err = invalidResponse()
	}
	if err != nil {
		return calendar.Resource{}, &calendar.DeliveryError{Owner: "google", Attempted: true, Err: err}
	}
	result.Account = current.Account
	return result, nil
}

// RespondPrepared sends the response payload frozen at admission with the
// admitted ETag precondition. Google owns delivery (sendUpdates=all). Every
// failure before the conditional PATCH is reported as not dispatched.
func (c *Client) RespondPrepared(ctx context.Context, col calendar.Collection, source, prepared calendar.Resource, recipient string, participation calendar.Participation) (calendar.Resource, error) {
	current, err := c.preparedResponseTarget(ctx, col, source, prepared, recipient, participation)
	if err != nil {
		return calendar.Resource{}, &calendar.NotDispatchedError{Err: err}
	}
	return c.mutate(ctx, col, current, "PATCH", prepared.Data)
}

func (c *Client) preparedResponseTarget(ctx context.Context, col calendar.Collection, source, prepared calendar.Resource, recipient string, participation calendar.Participation) (calendar.Resource, error) {
	if _, e := c.collection(ctx, col, true); e != nil {
		return calendar.Resource{}, e
	}
	if prepared.ProviderID != source.ProviderID || prepared.Revision != source.Revision || !validETag(source.Revision) {
		return calendar.Resource{}, calendar.ErrConflict
	}
	current, e := c.Get(ctx, col, source.ProviderID)
	if e != nil {
		return calendar.Resource{}, e
	}
	if current.Revision != source.Revision {
		return calendar.Resource{}, calendar.ErrConflict
	}
	event, e := fields(current.Data)
	if e != nil {
		return calendar.Resource{}, e
	}
	self, ok := selfAttendee(event, recipient)
	if !ok || event.Status == "cancelled" {
		return calendar.Resource{}, calendar.ErrConflict
	}
	var frozen struct {
		AttendeesOmitted bool `json:"attendeesOmitted"`
		Attendees        []struct {
			Email          string `json:"email"`
			ResponseStatus string `json:"responseStatus"`
		} `json:"attendees"`
	}
	if json.Unmarshal(prepared.Data, &frozen) != nil || !frozen.AttendeesOmitted || len(frozen.Attendees) != 1 || !strings.EqualFold(frozen.Attendees[0].Email, self.Email) || frozen.Attendees[0].ResponseStatus != string(participation) {
		return calendar.Resource{}, calendar.ErrConflict
	}
	current.Account = source.Account
	return current, nil
}
