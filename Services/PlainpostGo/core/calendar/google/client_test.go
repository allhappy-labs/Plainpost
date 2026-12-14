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
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var ctx = context.Background()

const primaryList = `{"items":[{"id":"me@example.com","primary":true,"accessRole":"owner","timeZone":"Europe/Zurich"}]}`
const eventJSON = `{"id":"event","etag":"\"v1\"","iCalUID":"uid","summary":"Title","organizer":{"email":"host@example.com"},"attendees":[{"email":"me@example.com","self":true,"responseStatus":"needsAction"},{"email":"other@example.com","responseStatus":"accepted"}],"start":{"dateTime":"2026-09-13T10:00:00+02:00","timeZone":"Europe/Zurich"},"end":{"dateTime":"2026-09-13T11:00:00+02:00","timeZone":"Europe/Zurich"},"conferenceData":{"conferenceId":"keep"},"recurrence":["RRULE:FREQ=WEEKLY"],"custom":{"keep":true}}`

func clientFor(t *testing.T, f transport) *Client {
	t.Helper()
	return NewClient(Credential{AccessToken: "access", ExpiresAt: time.Now().Add(time.Hour), Email: "caller-untrusted@example.com", Scopes: []string{calendarListScope, calendarEventsScope}, ClientID: "calendar-client", RedirectURI: "http://127.0.0.1:53682/oauth/calendar/google"}, &http.Client{Transport: f}, nil)
}
func onlyCollection(t *testing.T, c *Client) calendar.Collection {
	t.Helper()
	cols, err := c.Collections(ctx)
	if err != nil || len(cols) == 0 {
		t.Fatalf("collections: %v %#v", err, cols)
	}
	return cols[0]
}
func TestCollectionsAndFullCalendarPagination(t *testing.T) {
	var eventCalls int
	c := clientFor(t, func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if strings.Contains(r.URL.Path, "calendarList") {
			if q.Get("pageToken") == "" {
				return response(200, `{"items":[{"id":"me@example.com","primary":true,"accessRole":"owner"}],"nextPageToken":"two"}`), nil
			}
			return response(200, `{"items":[{"id":"read","accessRole":"reader"},{"id":"busy","accessRole":"freeBusyReader"}]}`), nil
		}
		eventCalls++
		if q.Get("singleEvents") != "false" || q.Get("showDeleted") != "true" || q.Get("timeMin") != "" || q.Get("timeMax") != "" {
			t.Fatalf("windowed or expanded sync: %s", r.URL)
		}
		if q.Get("pageToken") == "" {
			return response(200, `{"items":[`+eventJSON+`],"nextPageToken":"events-two","nextSyncToken":"premature"}`), nil
		}
		return response(200, `{"items":[{"id":"exception","status":"cancelled","recurringEventId":"event","originalStartTime":{"date":"2026-09-20"}}],"nextSyncToken":"final"}`), nil
	})
	cols, err := c.Collections(ctx)
	if err != nil || len(cols) != 3 {
		t.Fatalf("collections %#v %v", cols, err)
	}
	if !cols[0].Writable || cols[1].Writable || cols[2].SyncCollection {
		t.Fatalf("permissions %#v", cols)
	}
	batch, err := c.Fetch(ctx, cols[0], "")
	if err != nil {
		t.Fatal(err)
	}
	if !batch.Complete || len(batch.Resources) != 2 || !batch.Resources[1].Deleted || eventCalls != 2 {
		t.Fatalf("batch %#v", batch)
	}
	cp, err := decodeCheckpoint(batch.Checkpoint, cols[0])
	if err != nil || cp.Token != "final" {
		t.Fatalf("checkpoint %#v %v", cp, err)
	}
	if _, err := c.Fetch(ctx, cols[2], ""); err == nil {
		t.Fatal("freebusy accepted")
	}
	projected, err := c.Project(cols[0], batch.Resources[0])
	if err != nil {
		t.Fatal(err)
	}
	if projected.Title != "Title" || projected.AttendeeAddress != "me@example.com" || !projected.CanRespond || projected.CanEditSeries || !projected.Recurring || projected.Start.Value != "2026-09-13T10:00:00+02:00" || projected.Start.Timezone != "Europe/Zurich" {
		t.Fatalf("projection %#v", projected)
	}
	exception, err := c.Project(cols[0], batch.Resources[1])
	if err != nil || exception.Key.RecurrenceID != "20260920" || !exception.Cancelled {
		t.Fatalf("exception %#v %v", exception, err)
	}
}
func TestExpiredSyncTokenStagesResetAndNeverReturnsPartialCheckpoint(t *testing.T) {
	fail := false
	c := clientFor(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "calendarList") {
			return response(200, primaryList), nil
		}
		q := r.URL.Query()
		if q.Get("syncToken") == "old" {
			return response(410, `{"secret":"redact"}`), nil
		}
		if q.Get("pageToken") == "" {
			return response(200, `{"items":[`+eventJSON+`],"nextPageToken":"two"}`), nil
		}
		if fail {
			return response(503, `{"secret":"redact"}`), nil
		}
		return response(200, `{"items":[],"nextSyncToken":"new"}`), nil
	})
	col := onlyCollection(t, c)
	old := encodeCheckpoint(checkpoint{Version: 1, Scope: checkpointScope(col), Token: "old", Generation: "old-generation"})
	fail = true
	batch, err := c.Fetch(ctx, col, old)
	if err == nil || batch.Complete || batch.Reset || batch.Checkpoint != "" || len(batch.Resources) != 0 {
		t.Fatalf("partial rebuild escaped %#v %v", batch, err)
	}
	fail = false
	batch, err = c.Fetch(ctx, col, old)
	if err != nil || !batch.Reset || !batch.Complete {
		t.Fatalf("reset %#v %v", batch, err)
	}
	cp, _ := decodeCheckpoint(batch.Checkpoint, col)
	if cp.Token != "new" || cp.Generation == "old-generation" {
		t.Fatal("reset reused generation")
	}
}
func TestRefreshRacePreservesTokensAndPinnedConfiguration(t *testing.T) {
	var refreshes, saves atomic.Int32
	credential := Credential{AccessToken: "old", RefreshToken: "refresh", ClientID: "calendar-client", RedirectURI: "http://127.0.0.1:53682/oauth/calendar/google", ExpiresAt: time.Now().Add(-time.Hour), Scopes: []string{calendarListScope, calendarEventsScope}}
	c := NewClient(credential, &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "oauth2.googleapis.com" {
			refreshes.Add(1)
			_ = r.ParseForm()
			if r.Form.Get("client_id") != "calendar-client" || r.Form.Get("refresh_token") != "refresh" {
				t.Error("wrong refresh identity")
			}
			return response(200, `{"access_token":"new","expires_in":3600,"client_id":"mail-client","redirect_uri":"https://evil.example"}`), nil
		}
		if r.Header.Get("Authorization") != "Bearer new" {
			t.Error("unrefreshed request")
		}
		return response(200, primaryList), nil
	})}, func(_ context.Context, got Credential) error {
		saves.Add(1)
		if got.RefreshToken != "refresh" || got.ClientID != credential.ClientID || got.RedirectURI != credential.RedirectURI || !HasCalendarScopes(got.Scopes) {
			t.Error("refresh changed binding")
		}
		return nil
	})
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Collections(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if refreshes.Load() != 1 || saves.Load() != 1 {
		t.Fatalf("refreshes=%d saves=%d", refreshes.Load(), saves.Load())
	}
}
func TestRefreshPersistenceFailureRetriesSaveWithoutRotatingAgain(t *testing.T) {
	refreshes, saves := 0, 0
	c := NewClient(Credential{ClientID: "calendar-client", AccessToken: "old", RefreshToken: "refresh", Scopes: []string{calendarListScope, calendarEventsScope}}, &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "oauth2.googleapis.com" {
			refreshes++
			return response(200, `{"access_token":"new","refresh_token":"rotated","expires_in":3600}`), nil
		}
		return response(200, primaryList), nil
	})}, func(_ context.Context, c Credential) error {
		saves++
		if c.RefreshToken != "rotated" {
			t.Fatal("lost rotation")
		}
		if saves == 1 {
			return errors.New("database secret")
		}
		return nil
	})
	if _, err := c.Collections(ctx); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("persistence failure not redacted")
	}
	if _, err := c.Collections(ctx); err != nil {
		t.Fatal(err)
	}
	if refreshes != 1 || saves != 2 {
		t.Fatalf("refresh=%d save=%d", refreshes, saves)
	}
}
func TestProviderErrorsAreRedactedAndExposeBackoff(t *testing.T) {
	for _, status := range []int{401, 403, 412, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			c := clientFor(t, func(r *http.Request) (*http.Response, error) {
				rep := response(status, `{"error":{"errors":[{"reason":"rateLimitExceeded"}]},"token":"super-secret"}`)
				rep.Header.Set("Retry-After", "17")
				return rep, nil
			})
			_, err := c.Collections(ctx)
			if err == nil || strings.Contains(err.Error(), "super-secret") {
				t.Fatalf("error: %v", err)
			}
			if status == 429 || status == 503 || status == 403 {
				var retry calendar.RetryableError
				if !errors.As(err, &retry) || retry.RetryDelay() != 17*time.Second {
					t.Fatalf("backoff %v", err)
				}
			}
		})
	}
}
func decodeObject(t *testing.T, data []byte) map[string]json.RawMessage {
	t.Helper()
	var v map[string]json.RawMessage
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestOrganizerPutGetsCurrentAndPreservesUntouchedJSON(t *testing.T) {
	current := strings.Replace(eventJSON, `"email":"host@example.com"`, `"email":"host@example.com","self":true`, 1)
	methods := []string{}
	var written map[string]json.RawMessage
	c := clientFor(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "calendarList") {
			return response(200, primaryList), nil
		}
		methods = append(methods, r.Method)
		if r.Method == "GET" {
			return response(200, current), nil
		}
		if r.Header.Get("If-Match") != `"v1"` || r.URL.Query().Get("sendUpdates") != "all" || r.URL.Query().Get("conferenceDataVersion") != "1" {
			t.Fatal("missing conditional provider delivery")
		}
		b, _ := io.ReadAll(r.Body)
		written = decodeObject(t, b)
		return response(200, strings.Replace(current, `"v1"`, `"v2"`, 1)), nil
	})
	col := onlyCollection(t, c)
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	result, err := c.Put(ctx, col, calendar.Resource{Account: account, ProviderID: "event", Data: []byte(`{"summary":"Changed"}`)}, `"v1"`)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(methods, []string{"GET", "PATCH"}) || result.ProviderID != "event" || result.Account != account {
		t.Fatalf("methods %v result %#v", methods, result)
	}
	original := decodeObject(t, []byte(current))
	for k, v := range original {
		if k == "summary" {
			continue
		}
		_ = v
		if _, included := written[k]; included {
			t.Fatalf("PATCH rewrites untouched field %s", k)
		}
	}
	if string(written["summary"]) != `"Changed"` {
		t.Fatal("edit missing")
	}
}
func TestRSVPOnlyPatchesVerifiedSelfAndUsesGoogleDelivery(t *testing.T) {
	calls := 0
	c := clientFor(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "calendarList") {
			return response(200, primaryList), nil
		}
		calls++
		if r.Method == "GET" {
			return response(200, eventJSON), nil
		}
		if r.Method != "PATCH" || r.Header.Get("If-Match") != `"v1"` || r.URL.Query().Get("sendUpdates") != "all" {
			t.Fatal("unsafe RSVP write")
		}
		b, _ := io.ReadAll(r.Body)
		var patch struct {
			AttendeesOmitted bool
			Attendees        []participant
		}
		if json.Unmarshal(b, &patch) != nil {
			t.Fatal("bad body")
		}
		if !patch.AttendeesOmitted || len(patch.Attendees) != 1 || patch.Attendees[0].Email != "me@example.com" || patch.Attendees[0].ResponseStatus != "accepted" || len(decodeObject(t, b)) != 2 {
			t.Fatalf("unsafe patch %s", b)
		}
		return response(200, strings.Replace(eventJSON, `"needsAction"`, `"accepted"`, 1)), nil
	})
	col := onlyCollection(t, c)
	resource := calendar.Resource{ProviderID: "event", Revision: `"v1"`, Data: []byte(eventJSON)}
	result, err := c.Respond(ctx, col, resource, "me@example.com", "accepted")
	if err != nil {
		t.Fatal(err)
	}
	e, _ := fields(result.Data)
	if calls != 2 || e.Attendees[0].ResponseStatus != "accepted" || e.Attendees[1].ResponseStatus != "accepted" {
		t.Fatal("RSVP failed")
	}
}
func TestWritesRejectForeignSelfReadonlyAndUnprivilegedAttendee(t *testing.T) {
	for _, tc := range []struct {
		name, role, event, recipient string
		put                          bool
	}{
		{"foreign self", "owner", strings.Replace(eventJSON, `"email":"me@example.com"`, `"email":"evil@example.com"`, 1), "me@example.com", false},
		{"no self", "owner", strings.Replace(eventJSON, `"self":true`, `"self":false`, 1), "me@example.com", false},
		{"readonly RSVP", "reader", eventJSON, "me@example.com", false},
		{"freebusy RSVP", "freeBusyReader", eventJSON, "me@example.com", false},
		{"attendee organizer edit", "writer", eventJSON, "me@example.com", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			c := clientFor(t, func(r *http.Request) (*http.Response, error) {
				if r.Method != "GET" {
					writes++
				}
				if strings.Contains(r.URL.Path, "calendarList") {
					return response(200, strings.Replace(primaryList, `"owner"`, `"`+tc.role+`"`, 1)), nil
				}
				return response(200, tc.event), nil
			})
			col := onlyCollection(t, c)
			col.Writable = true // A caller cannot elevate a provider role.
			r := calendar.Resource{ProviderID: "event", Revision: `"v1"`, Data: []byte(eventJSON)}
			var err error
			if tc.put {
				_, err = c.Put(ctx, col, r, `"v1"`)
			} else {
				_, err = c.Respond(ctx, col, r, tc.recipient, "accepted")
			}
			if err == nil || writes != 0 {
				t.Fatalf("unsafe write %d %v", writes, err)
			}
		})
	}
}
func TestExplicitGuestsCanModifyAllowsEdit(t *testing.T) {
	event := strings.Replace(eventJSON, `"summary":"Title"`, `"summary":"Title","guestsCanModify":true`, 1)
	c := clientFor(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "calendarList") {
			return response(200, primaryList), nil
		}
		return response(200, event), nil
	})
	col := onlyCollection(t, c)
	projected, err := c.Project(col, calendar.Resource{ProviderID: "event", Data: []byte(event)})
	if err != nil || !projected.CanEditOccurrence || !projected.CanEditSeries || projected.AttendeeAddress != "me@example.com" {
		t.Fatalf("explicit provider capability missing: %#v %v", projected, err)
	}
	if _, err := c.Put(ctx, col, calendar.Resource{ProviderID: "event", Data: []byte(`{"summary":"Allowed"}`)}, `"v1"`); err != nil {
		t.Fatal(err)
	}
}
func TestConditionalConflictAndAttemptedDeliveryError(t *testing.T) {
	for _, status := range []int{412, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			writes := 0
			c := clientFor(t, func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Path, "calendarList") {
					return response(200, primaryList), nil
				}
				if r.Method == "GET" {
					return response(200, eventJSON), nil
				}
				writes++
				return response(status, `{"secret":"private event"}`), nil
			})
			col := onlyCollection(t, c)
			_, err := c.Respond(ctx, col, calendar.Resource{ProviderID: "event", Revision: `"v1"`, Data: []byte(eventJSON)}, "me@example.com", "accepted")
			var delivery *calendar.DeliveryError
			if !errors.As(err, &delivery) || !delivery.Attempted || delivery.Owner != "google" || writes != 1 {
				t.Fatalf("delivery ownership: %v %d", err, writes)
			}
			if status == 412 && !errors.Is(err, calendar.ErrConflict) {
				t.Fatalf("conflict unmapped %v", err)
			}
		})
	}
}
func TestRSVPRejectsStaleCurrentETagBeforeWrite(t *testing.T) {
	writes := 0
	c := clientFor(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "calendarList") {
			return response(200, primaryList), nil
		}
		if r.Method != "GET" {
			writes++
		}
		return response(200, eventJSON), nil
	})
	col := onlyCollection(t, c)
	_, err := c.Respond(ctx, col, calendar.Resource{ProviderID: "event", Revision: `"old"`, Data: []byte(eventJSON)}, "me@example.com", "accepted")
	if !errors.Is(err, calendar.ErrConflict) || writes != 0 {
		t.Fatalf("stale revision %v writes=%d", err, writes)
	}
}
func TestMissingAndImportedInvitationLookupRequiresUniqueVerifiedIdentity(t *testing.T) {
	for _, mode := range []string{"imported", "missing", "absent", "ambiguous", "foreign organizer", "foreign attendee", "wrong recurrence"} {
		t.Run(mode, func(t *testing.T) {
			instance := strings.Replace(eventJSON, `"id":"event"`, `"id":"instance","recurringEventId":"master","originalStartTime":{"dateTime":"2026-09-20T10:00:00+02:00"}`, 1)
			candidate := instance
			switch mode {
			case "foreign organizer":
				candidate = strings.Replace(candidate, "host@example.com", "foreign@example.com", 1)
			case "foreign attendee":
				candidate = strings.Replace(candidate, "me@example.com", "foreign@example.com", 1)
			case "wrong recurrence":
				candidate = strings.Replace(candidate, "2026-09-20T10:00:00+02:00", "2026-09-21T10:00:00+02:00", 1)
			}
			writes, pages, gets := 0, 0, 0
			c := clientFor(t, func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Path, "calendarList") {
					return response(200, primaryList), nil
				}
				if r.Method != "GET" {
					writes++
					if !strings.HasSuffix(r.URL.Path, "/instance") {
						t.Fatal("wrong instance target")
					}
					return response(200, instance), nil
				}
				if strings.HasSuffix(r.URL.Path, "/missing") {
					return response(404, `{}`), nil
				}
				if strings.HasSuffix(r.URL.Path, "/instance") {
					gets++
					return response(200, instance), nil
				}
				pages++
				if r.URL.Query().Get("iCalUID") != "uid" || r.URL.Query().Get("syncToken") != "" {
					t.Fatal("not a UID lookup")
				}
				if r.URL.Query().Get("pageToken") == "" {
					return response(200, `{"items":[],"nextPageToken":"two"}`), nil
				}
				items := candidate
				if mode == "absent" {
					items = ""
				}
				if mode == "ambiguous" {
					items += "," + strings.Replace(candidate, `"id":"instance"`, `"id":"duplicate"`, 1)
				}
				return response(200, `{"items":[`+items+`]}`), nil
			})
			col := onlyCollection(t, c)
			r := calendar.Resource{Data: []byte(instance)}
			if mode == "missing" {
				r.ProviderID = "missing"
			}
			got, err := c.Respond(ctx, col, r, "me@example.com", "accepted")
			if mode == "imported" || mode == "missing" {
				if err != nil || got.ProviderID != "instance" || writes != 1 || pages != 2 || gets != 1 {
					t.Fatalf("lookup result %v writes=%d pages=%d gets=%d", err, writes, pages, gets)
				}
			} else if err == nil || err.Error() != "invitation_unresolved" || writes != 0 {
				t.Fatalf("unsafe resolution %v writes=%d", err, writes)
			}
		})
	}
}

func TestImportedRecurringOccurrenceResolvesGeneratedInstanceFromMaster(t *testing.T) {
	instance := strings.Replace(eventJSON, `"id":"event"`, `"id":"instance","recurringEventId":"event","originalStartTime":{"dateTime":"2026-09-20T10:00:00+02:00"}`, 1)
	instancePages, writes := 0, 0
	c := clientFor(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "calendarList") {
			return response(200, primaryList), nil
		}
		if r.Method != "GET" {
			writes++
			if !strings.HasSuffix(r.URL.Path, "/instance") {
				t.Fatal("wrote master instead of occurrence")
			}
			return response(200, instance), nil
		}
		if strings.HasSuffix(r.URL.Path, "/instances") {
			instancePages++
			if r.URL.Query().Get("originalStart") != "2026-09-20T08:00:00Z" {
				t.Fatalf("wrong occurrence filter %s", r.URL)
			}
			if r.URL.Query().Get("pageToken") == "" {
				return response(200, `{"items":[],"nextPageToken":"two"}`), nil
			}
			return response(200, `{"items":[`+instance+`]}`), nil
		}
		if strings.HasSuffix(r.URL.Path, "/instance") {
			return response(200, instance), nil
		}
		return response(200, `{"items":[`+eventJSON+`]}`), nil
	})
	col := onlyCollection(t, c)
	_, err := c.Respond(ctx, col, calendar.Resource{Data: []byte(instance)}, "me@example.com", "accepted")
	if err != nil || writes != 1 || instancePages != 2 {
		t.Fatalf("generated occurrence unresolved: %v writes=%d instancePages=%d", err, writes, instancePages)
	}
}

func TestLockedEventCannotBeEditedEvenByOrganizer(t *testing.T) {
	locked := strings.Replace(eventJSON, `"email":"host@example.com"`, `"email":"host@example.com","self":true`, 1)
	locked = strings.Replace(locked, `"summary":"Title"`, `"summary":"Title","locked":true`, 1)
	writes := 0
	c := clientFor(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "calendarList") {
			return response(200, primaryList), nil
		}
		if r.Method != "GET" {
			writes++
		}
		return response(200, locked), nil
	})
	col := onlyCollection(t, c)
	r := calendar.Resource{ProviderID: "event", Revision: `"v1"`, Data: []byte(locked)}
	projected, err := c.Project(col, r)
	if err != nil {
		t.Fatal(err)
	}
	if projected.CanEditOccurrence || projected.CanEditSeries {
		t.Fatal("locked event projected as editable")
	}
	if _, err := c.Put(ctx, col, r, r.Revision); err == nil || writes != 0 {
		t.Fatalf("locked event edited: %v %d", err, writes)
	}
}

func TestPermanentProviderErrorsAreNotRetryable(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 410, 412} {
		err := statusError(status, http.Header{}, []byte(`{"error":"secret"}`))
		var retry calendar.RetryableError
		if errors.As(err, &retry) {
			t.Fatalf("permanent status %d exposed automatic retry", status)
		}
	}
}

func TestTimeEditPreservesNestedProviderTimezone(t *testing.T) {
	current := strings.Replace(eventJSON, `"email":"host@example.com"`, `"email":"host@example.com","self":true`, 1)
	c := clientFor(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "calendarList") {
			return response(200, primaryList), nil
		}
		if r.Method != "GET" {
			b, _ := io.ReadAll(r.Body)
			obj := decodeObject(t, b)
			start := decodeObject(t, obj["start"])
			if string(start["timeZone"]) != `"Europe/Zurich"` {
				t.Fatal("time edit erased provider timezone")
			}
		}
		return response(200, current), nil
	})
	col := onlyCollection(t, c)
	_, err := c.Put(ctx, col, calendar.Resource{ProviderID: "event", Data: []byte(`{"start":{"dateTime":"2026-09-13T12:00:00+02:00"}}`)}, `"v1"`)
	if err != nil {
		t.Fatal(err)
	}
}

func TestLateUnauthorizedResponsesDoNotRefreshNewTokenAgain(t *testing.T) {
	var oldRequests, refreshes, saves atomic.Int32
	allOld := make(chan struct{})
	c := NewClient(Credential{AccessToken: "old", RefreshToken: "refresh", ClientID: "calendar-client", Scopes: []string{calendarListScope, calendarEventsScope}, ExpiresAt: time.Now().Add(time.Hour)}, &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "oauth2.googleapis.com" {
			refreshes.Add(1)
			return response(200, `{"access_token":"new","expires_in":3600}`), nil
		}
		if r.Header.Get("Authorization") == "Bearer old" {
			if oldRequests.Add(1) == 8 {
				close(allOld)
			}
			<-allOld
			return response(401, `{}`), nil
		}
		return response(200, primaryList), nil
	})}, func(context.Context, Credential) error { saves.Add(1); return nil })
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Collections(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if refreshes.Load() != 1 || saves.Load() != 1 {
		t.Fatalf("raced refresh %d saves %d", refreshes.Load(), saves.Load())
	}
}

func TestProjectionAssignsStableScopedIDAndPreservesExclusiveAllDayEnd(t *testing.T) {
	c := clientFor(t, func(r *http.Request) (*http.Response, error) { return response(200, primaryList), nil })
	col := onlyCollection(t, c)
	r := calendar.Resource{Connection: "one", Calendar: col.ID, ProviderID: "event", Data: []byte(`{"id":"event","iCalUID":"uid","start":{"date":"2026-09-13"},"end":{"date":"2026-09-15"}}`)}
	first, err := c.Project(col, r)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := c.Project(col, r)
	r.Connection = "two"
	other, _ := c.Project(col, r)
	if first.ID == "" || first.ID != again.ID || first.ID == other.ID {
		t.Fatalf("unscoped event identity: %q %q %q", first.ID, again.ID, other.ID)
	}
	if first.Start.Kind != "date" || first.End.Value != "2026-09-15" || first.Start.Timezone != "Europe/Zurich" {
		t.Fatalf("all day projection %#v", first)
	}
}

func TestProjectionPreservesInstantOrderingAcrossDSTFold(t *testing.T) {
	c := clientFor(t, func(r *http.Request) (*http.Response, error) { return response(200, primaryList), nil })
	col := onlyCollection(t, c)
	account, err := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	r := calendar.Resource{
		Account: account, Connection: "connection", Calendar: col.ID, ProviderID: "fold-event",
		Data: []byte(`{"id":"fold-event","iCalUID":"fold-uid","start":{"dateTime":"2026-10-25T02:45:00+02:00","timeZone":"Europe/Zurich"},"end":{"dateTime":"2026-10-25T02:15:00+01:00","timeZone":"Europe/Zurich"}}`),
	}
	event, err := c.Project(col, r)
	if err != nil {
		t.Fatal(err)
	}
	if err := calendar.ValidateEvent(event, account); err != nil {
		t.Fatalf("valid provider interval lost its fold identity: %v; start=%#v end=%#v", err, event.Start, event.End)
	}
	// The event zone is kept; offsets keep both sides of the repeated hour distinct.
	if event.Start != (calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T02:45:00+02:00", Timezone: "Europe/Zurich"}) || event.End != (calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T02:15:00+01:00", Timezone: "Europe/Zurich"}) {
		t.Fatalf("timed projection must retain unambiguous instants in the event zone: start=%#v end=%#v", event.Start, event.End)
	}
	start, err := time.Parse(time.RFC3339, event.Start.Value)
	if err != nil {
		t.Fatal(err)
	}
	end, err := time.Parse(time.RFC3339, event.End.Value)
	if err != nil {
		t.Fatal(err)
	}
	if !end.After(start) || end.Sub(start) != 30*time.Minute {
		t.Fatalf("provider instants changed: start=%s end=%s duration=%s", start, end, end.Sub(start))
	}
}

func TestEnumerationIsBoundedEvenWhenPagesContainNoItems(t *testing.T) {
	for _, kind := range []string{"collections", "events"} {
		t.Run(kind, func(t *testing.T) {
			calls := 0
			c := clientFor(t, func(r *http.Request) (*http.Response, error) {
				if kind == "events" && strings.Contains(r.URL.Path, "calendarList") {
					return response(200, primaryList), nil
				}
				calls++
				if calls > 130 {
					return response(500, `{}`), nil
				}
				return response(200, fmt.Sprintf(`{"items":[],"nextPageToken":"page-%d"}`, calls)), nil
			})
			var err error
			if kind == "collections" {
				_, err = c.Collections(ctx)
			} else {
				col := onlyCollection(t, c)
				_, err = c.Fetch(ctx, col, "")
			}
			if err == nil || calls > 128 {
				t.Fatalf("unbounded %s enumeration: calls=%d err=%v", kind, calls, err)
			}
		})
	}
}

func TestPutMissingImportedEventReturnsUnresolvedWithoutCreating(t *testing.T) {
	writes := 0
	c := clientFor(t, func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" {
			writes++
		}
		if strings.Contains(r.URL.Path, "calendarList") {
			return response(200, primaryList), nil
		}
		return response(200, `{"items":[]}`), nil
	})
	col := onlyCollection(t, c)
	_, err := c.Put(ctx, col, calendar.Resource{Data: []byte(eventJSON)}, "")
	if err == nil || err.Error() != "invitation_unresolved" || writes != 0 {
		t.Fatalf("unresolved import %v writes=%d", err, writes)
	}
}

func TestRespondPreparedPatchesFrozenPayloadWithETagAndGoogleDelivery(t *testing.T) {
	frozen := []byte(`{"attendees":[{"email":"me@example.com","responseStatus":"accepted"}],"attendeesOmitted":true}`)
	writes := 0
	c := clientFor(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "calendarList") {
			return response(200, primaryList), nil
		}
		if r.Method == "GET" {
			return response(200, eventJSON), nil
		}
		writes++
		b, _ := io.ReadAll(r.Body)
		if r.Method != "PATCH" || r.Header.Get("If-Match") != `"v1"` || r.URL.Query().Get("sendUpdates") != "all" || !bytes.Equal(b, frozen) {
			t.Fatalf("unsafe prepared RSVP %s %s %s", r.Method, r.Header.Get("If-Match"), b)
		}
		return response(200, strings.Replace(eventJSON, `"needsAction"`, `"accepted"`, 1)), nil
	})
	col := onlyCollection(t, c)
	source := calendar.Resource{ProviderID: "event", Revision: `"v1"`, Data: []byte(eventJSON)}
	prepared := source
	prepared.Data = frozen
	if _, err := c.RespondPrepared(ctx, col, source, prepared, "me@example.com", "accepted"); err != nil || writes != 1 {
		t.Fatal(err, writes)
	}
	var undispatched *calendar.NotDispatchedError
	stale := source
	stale.Revision = `"old"`
	stalePrepared := prepared
	stalePrepared.Revision = `"old"`
	if _, err := c.RespondPrepared(ctx, col, stale, stalePrepared, "me@example.com", "accepted"); !errors.As(err, &undispatched) || !errors.Is(err, calendar.ErrConflict) || writes != 1 {
		t.Fatal("stale prepared response must be rejected before PATCH", err, writes)
	}
	fenced := calendar.WithDispatchFence(ctx, func(context.Context) error { return calendar.ErrTrustChanged })
	if _, err := c.RespondPrepared(fenced, col, source, prepared, "me@example.com", "accepted"); !errors.As(err, &undispatched) || writes != 1 {
		t.Fatal("dispatch fence did not block the PATCH", err, writes)
	}
}

// A stored master resolves the provider instance of one generated occurrence
// for a response; it is read back and verified, never created.
func TestResolveInstanceReadsVerifiedGeneratedOccurrence(t *testing.T) {
	instance := strings.Replace(eventJSON, `"id":"event"`, `"id":"event_20260920T080000Z","recurringEventId":"event","originalStartTime":{"dateTime":"2026-09-20T10:00:00+02:00"}`, 1)
	instance = strings.Replace(instance, `"recurrence":["RRULE:FREQ=WEEKLY"],`, "", 1)
	c := clientFor(t, func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Path, "calendarList"):
			return response(200, primaryList), nil
		case r.Method != "GET":
			t.Fatal("instance resolution wrote")
		case strings.HasSuffix(r.URL.Path, "/instances"):
			if r.URL.Query().Get("originalStart") != "2026-09-20T08:00:00Z" {
				t.Fatalf("wrong occurrence filter %s", r.URL)
			}
			return response(200, `{"items":[`+instance+`]}`), nil
		case strings.HasSuffix(r.URL.Path, "/event_20260920T080000Z"):
			return response(200, instance), nil
		}
		return response(404, `{}`), nil
	})
	col := onlyCollection(t, c)
	master := calendar.Resource{ProviderID: "event", Revision: `"v1"`, Data: []byte(eventJSON)}
	got, err := c.ResolveInstance(ctx, col, master, "2026-09-20T08:00:00Z", "me@example.com")
	if err != nil || got.ProviderID != "event_20260920T080000Z" {
		t.Fatalf("instance = %+v, %v", got, err)
	}
	identities, err := ResourceIdentities(got.Data)
	if err != nil || len(identities) != 1 || identities[0].RecurrenceKey != "T:2026-09-20T08:00:00Z" {
		t.Fatalf("instance identity = %+v, %v", identities, err)
	}
	if _, err := c.ResolveInstance(ctx, col, calendar.Resource{ProviderID: "event_20260920T080000Z", Data: []byte(instance)}, "2026-09-20T08:00:00Z", "me@example.com"); err == nil {
		t.Fatal("an exception was used as a series master")
	}
}

// The Node-held client secret authenticates both the authorization-code
// exchange and later token refreshes; it is never stored in the credential.
func TestExchangeAndRefreshSendNodeHeldClientSecret(t *testing.T) {
	var forms []url.Values
	transport := transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == tokenURL {
			body, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(body))
			forms = append(forms, form)
			return response(200, `{"access_token":"fresh","refresh_token":"refresh","expires_in":3600,"scope":"`+calendarListScope+` `+calendarEventsScope+`"}`), nil
		}
		return response(200, primaryList), nil
	})
	loader := func() ([]byte, error) { return []byte("web-client-secret"), nil }
	cfg := OAuthConfig{ClientID: "calendar-client", ClientSecret: loader}
	credential, err := Exchange(ctx, cfg, Authorization{Code: "code", Verifier: strings.Repeat("v", 43), ClientID: cfg.ClientID, RedirectURI: "http://127.0.0.1:53682/oauth/calendar/google"}, &http.Client{Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(credential)
	if bytes.Contains(raw, []byte("web-client-secret")) {
		t.Fatal("client secret stored in the credential")
	}
	credential.ExpiresAt = time.Now().Add(-time.Minute)
	client := NewClient(credential, &http.Client{Transport: transport}, func(context.Context, Credential) error { return nil }).WithClientSecret(loader)
	if _, err := client.Collections(ctx); err != nil {
		t.Fatal(err)
	}
	if len(forms) != 2 || forms[0].Get("client_secret") != "web-client-secret" || forms[0].Get("grant_type") != "authorization_code" || forms[1].Get("client_secret") != "web-client-secret" || forms[1].Get("grant_type") != "refresh_token" {
		t.Fatalf("token requests = %v", forms)
	}
}

// CAL-6: an events page over the 8 MiB bound is asked for again with half as many events, so a full sync of long
// events (Teams and Zoom descriptions) completes instead of failing at the same page on every refresh.
func TestOversizedEventsPageHalvesMaxResults(t *testing.T) {
	const events = 40
	long := strings.Repeat("x", 300<<10)
	var sizes []int
	c := clientFor(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "calendarList") {
			return response(200, primaryList), nil
		}
		q := r.URL.Query()
		size, _ := strconv.Atoi(q.Get("maxResults"))
		sizes = append(sizes, size)
		first := 0
		if p := q.Get("pageToken"); p != "" {
			first, _ = strconv.Atoi(p)
		}
		var items []string
		for i := first; i < events && i < first+size; i++ {
			items = append(items, fmt.Sprintf(`{"id":"e%d","etag":"\"v\"","iCalUID":"u%d","description":%q,"start":{"dateTime":"2026-09-13T10:00:00+02:00"},"end":{"dateTime":"2026-09-13T11:00:00+02:00"}}`, i, i, long))
		}
		next := ""
		if first+size < events {
			next = fmt.Sprintf(`,"nextPageToken":"%d"`, first+size)
		} else {
			next = `,"nextSyncToken":"done"`
		}
		return response(200, `{"items":[`+strings.Join(items, ",")+`]`+next+`}`), nil
	})
	col := onlyCollection(t, c)
	batch, err := c.Fetch(ctx, col, "")
	if err != nil || !batch.Complete || len(batch.Resources) != events {
		t.Fatalf("complete=%v resources=%d err=%v sizes=%v", batch.Complete, len(batch.Resources), err, sizes)
	}
	if sizes[0] != maxEventsPage || sizes[len(sizes)-1] >= 28 {
		t.Fatalf("page sizes %v", sizes)
	}
}
