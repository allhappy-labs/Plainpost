package google

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

const maxBody = 8 << 20
const maxEnumeration = 100000
const maxPages = 128

type Client struct {
	http *http.Client
	// tokens gives every Calendar API request its access token. creds is the
	// same source when it is the Node's stored credential (NewClient), nil when
	// the host supplied its own (NewClientWithTokenSource).
	tokens      TokenSource
	creds       *credentialSource
	mu          sync.Mutex
	primary     string
	collections map[string]calendar.Collection
}

func NewClient(credential Credential, h *http.Client, persist func(context.Context, Credential) error) *Client {
	safe := safeHTTP(h)
	creds := newCredentialSource(credential, safe, persist)
	return &Client{http: safe, tokens: creds, creds: creds}
}

// NewClientWithTokenSource is a Client whose access tokens come from tokens:
// the device's, which asks the account's one refresher (decision 15). The
// Client never refreshes or persists a credential itself.
func NewClientWithTokenSource(tokens TokenSource, h *http.Client) *Client {
	return &Client{http: safeHTTP(h), tokens: tokens}
}

func safeHTTP(h *http.Client) *http.Client {
	if h == nil {
		h = &http.Client{Timeout: 30 * time.Second}
	}
	safe := *h
	safe.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &safe
}

// APIError contains only a stable code and HTTP status, never provider bodies,
// request URLs, tokens, event text, or wrapped transport errors.
type APIError struct {
	Status int
	Code   string
	// oauth is the OAuth error of a token endpoint answer ("invalid_grant",
	// "invalid_client", ...) when it is one of the bounded values below.
	oauth string
}

func (e *APIError) Error() string { return e.Code }

// Only temporary quota and service failures satisfy RetryableError.
type BackoffError struct {
	*APIError
	RetryAfter time.Duration
}

func (e *BackoffError) RetryDelay() time.Duration { return e.RetryAfter }
func (e *BackoffError) Unwrap() error             { return e.APIError }
func (e *APIError) Unwrap() error {
	if e.Code == CodeInsufficientScope {
		return ErrMissingConsent
	}
	switch e.Status {
	case 412:
		return calendar.ErrConflict
	case 404:
		return calendar.ErrNotFound
	}
	return nil
}
func statusError(status int, header http.Header, body []byte) error {
	code := "google_calendar_provider_error"
	delay := time.Duration(0)
	switch status {
	case 401:
		code = "google_calendar_reauthorization_required"
	case 403:
		code = "google_calendar_permission_denied"
	case 404:
		code = "google_calendar_not_found"
	case 410:
		code = "google_calendar_sync_token_expired"
	case 412:
		code = "calendar_conflict"
	case 429:
		code = "google_calendar_rate_limited"
	}
	quota := false
	if status == 403 {
		var v struct {
			Error struct {
				Errors  []struct{ Reason string }
				Details []struct{ Reason string }
			}
		}
		if json.Unmarshal(body, &v) == nil {
			for _, e := range v.Error.Errors {
				if e.Reason == "rateLimitExceeded" || e.Reason == "userRateLimitExceeded" || e.Reason == "quotaExceeded" {
					quota = true
				}
				if e.Reason == "accessNotConfigured" {
					code = CodeAPIDisabled
				}
				if e.Reason == "insufficientPermissions" {
					code = CodeInsufficientScope
				}
			}
			for _, d := range v.Error.Details {
				if d.Reason == "SERVICE_DISABLED" {
					code = CodeAPIDisabled
				}
				if d.Reason == "ACCESS_TOKEN_SCOPE_INSUFFICIENT" {
					code = CodeInsufficientScope
				}
			}
		}
	}
	oauth := ""
	if status == 400 || status == 401 {
		// A token endpoint answers {"error":"invalid_grant"}; Calendar API errors
		// carry an object, which does not decode here.
		var v struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &v) == nil {
			switch v.Error {
			case "invalid_grant", "invalid_client", "unauthorized_client", "invalid_request", "invalid_scope":
				oauth = v.Error
			}
		}
	}
	if status == 429 || status >= 500 || quota {
		code = "google_calendar_backoff"
		delay = time.Second
		if seconds, err := strconv.ParseInt(header.Get("Retry-After"), 10, 32); err == nil && seconds >= 0 {
			delay = time.Duration(seconds) * time.Second
		} else if date, err := http.ParseTime(header.Get("Retry-After")); err == nil && date.After(time.Now()) {
			delay = time.Until(date)
		}
		return &BackoffError{APIError: &APIError{Status: status, Code: code}, RetryAfter: delay}
	}
	return &APIError{Status: status, Code: code, oauth: oauth}
}
func (c *Client) raw(ctx context.Context, method, target string, body []byte, headers http.Header) ([]byte, error) {
	return send(ctx, c.http, method, target, body, headers)
}
func send(ctx context.Context, h *http.Client, method, target string, body []byte, headers http.Header) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("google_calendar_invalid_request")
	}
	req.Header = headers.Clone()
	rep, err := h.Do(req)
	if err != nil {
		return nil, errors.New("google_calendar_transport_failed")
	}
	defer rep.Body.Close()
	data, err := io.ReadAll(io.LimitReader(rep.Body, maxBody+1))
	if err != nil {
		return nil, errors.New("google_calendar_invalid_response")
	}
	if len(data) > maxBody {
		return nil, errResponseTooLarge
	}
	if rep.StatusCode < 200 || rep.StatusCode >= 300 {
		return nil, statusError(rep.StatusCode, rep.Header, data)
	}
	return data, nil
}
func (c *Client) request(ctx context.Context, method, target string, body []byte, headers http.Header) ([]byte, error) {
	token, err := c.tokens.AccessToken(ctx, "")
	if err != nil {
		return nil, err
	}
	if headers == nil {
		headers = make(http.Header)
	} else {
		headers = headers.Clone()
	}
	headers.Set("Authorization", "Bearer "+token)
	data, err := c.raw(ctx, method, target, body, headers)
	var api *APIError
	if errors.As(err, &api) && api.Status == 401 {
		token, err = c.tokens.AccessToken(ctx, token)
		if err != nil {
			return nil, err
		}
		headers.Set("Authorization", "Bearer "+token)
		return c.raw(ctx, method, target, body, headers)
	}
	return data, err
}
func (c *Client) Collections(ctx context.Context) ([]calendar.Collection, error) {
	cols := []calendar.Collection{}
	seen := map[string]bool{}
	ids := map[string]bool{}
	page := ""
	primary := ""
	for {
		q := url.Values{"maxResults": {"250"}}
		if page != "" {
			q.Set("pageToken", page)
		}
		data, err := c.request(ctx, "GET", apiURL+"/users/me/calendarList?"+q.Encode(), nil, nil)
		if err != nil {
			return nil, err
		}
		var result struct {
			Items []struct {
				ID, Summary, BackgroundColor, TimeZone, AccessRole string
				Primary                                            bool
				ConferenceProperties                               struct {
					AllowedConferenceSolutionTypes []string
				}
			}
			NextPageToken string
		}
		if json.Unmarshal(data, &result) != nil {
			return nil, errors.New("google_calendar_invalid_response")
		}
		for _, item := range result.Items {
			if item.ID == "" || ids[item.ID] {
				return nil, errors.New("google_calendar_invalid_collection")
			}
			ids[item.ID] = true
			if item.Primary {
				if primary != "" || !strings.Contains(item.ID, "@") {
					return nil, errors.New("google_calendar_identity_unresolved")
				}
				primary = normalizeEmail(item.ID)
			}
			readable := item.AccessRole == "owner" || item.AccessRole == "writer" || item.AccessRole == "reader"
			writable := item.AccessRole == "owner" || item.AccessRole == "writer"
			cols = append(cols, calendar.Collection{ID: calendar.CalendarID(item.ID), ProviderID: item.ID, Name: item.Summary, Color: item.BackgroundColor, Timezone: item.TimeZone, Writable: writable, Scheduling: writable, SyncCollection: readable, Unreadable: !readable, Meet: slices.Contains(item.ConferenceProperties.AllowedConferenceSolutionTypes, "hangoutsMeet")})
		}
		if len(cols) > maxEnumeration {
			return nil, errors.New("google_calendar_enumeration_limit")
		}
		page = result.NextPageToken
		if page == "" {
			break
		}
		if len(seen) >= maxPages-1 {
			return nil, errors.New("google_calendar_enumeration_limit")
		}
		if seen[page] {
			return nil, errors.New("google_calendar_pagination_cycle")
		}
		seen[page] = true
	}
	if primary == "" {
		return nil, errors.New("google_calendar_identity_unresolved")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.primary != "" && primary != c.primary {
		return nil, errors.New("google_calendar_identity_changed")
	}
	c.primary = primary
	c.collections = make(map[string]calendar.Collection, len(cols))
	for _, col := range cols {
		c.collections[col.ProviderID] = col
	}
	return cols, nil
}
func (c *Client) collection(ctx context.Context, col calendar.Collection, write bool) (calendar.Collection, error) {
	c.mu.Lock()
	loaded := c.collections != nil
	c.mu.Unlock()
	if !loaded {
		if _, err := c.Collections(ctx); err != nil {
			return calendar.Collection{}, err
		}
	}
	c.mu.Lock()
	known, ok := c.collections[col.ProviderID]
	c.mu.Unlock()
	if !ok || !known.SyncCollection || write && !known.Writable {
		return calendar.Collection{}, errors.New("google_calendar_permission_denied")
	}
	known.ID = col.ID
	known.Connection = col.Connection
	return known, nil
}
func eventURL(col calendar.Collection, id string) string {
	return apiURL + "/calendars/" + url.PathEscape(col.ProviderID) + "/events/" + url.PathEscape(id)
}
func normalizeEmail(s string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(s), "mailto:"))
}

// errResponseTooLarge is a reply over maxBody; an events page asks again for
// fewer events.
var errResponseTooLarge = errors.New("google_calendar_response_too_large")

func invalidResponse() error { return errors.New("google_calendar_invalid_response") }
func stringField(v map[string]json.RawMessage, key string) string {
	var s string
	_ = json.Unmarshal(v[key], &s)
	return s
}
func object(data []byte) (map[string]json.RawMessage, error) {
	var v map[string]json.RawMessage
	if json.Unmarshal(data, &v) != nil || v == nil {
		return nil, invalidResponse()
	}
	return v, nil
}
func resource(col calendar.Collection, data []byte) (calendar.Resource, error) {
	v, err := object(data)
	if err != nil {
		return calendar.Resource{}, err
	}
	id := stringField(v, "id")
	if id == "" {
		return calendar.Resource{}, invalidResponse()
	}
	return calendar.Resource{Connection: col.Connection, Calendar: col.ID, Kind: "google", ProviderID: id, Revision: stringField(v, "etag"), Data: append([]byte(nil), data...), Deleted: stringField(v, "status") == "cancelled"}, nil
}
func (c *Client) Get(ctx context.Context, col calendar.Collection, id string) (calendar.Resource, error) {
	if id == "" {
		return calendar.Resource{}, errors.New("invitation_unresolved")
	}
	if _, err := c.collection(ctx, col, false); err != nil {
		return calendar.Resource{}, err
	}
	data, err := c.request(ctx, "GET", eventURL(col, id), nil, nil)
	if err != nil {
		return calendar.Resource{}, err
	}
	result, err := resource(col, data)
	if err != nil {
		return calendar.Resource{}, err
	}
	if result.ProviderID != id || result.Revision == "" {
		return calendar.Resource{}, invalidResponse()
	}
	return result, nil
}
func checkpointScope(col calendar.Collection) string {
	return fmt.Sprintf("%s/%s/%s", col.Connection, col.ID, col.ProviderID)
}
