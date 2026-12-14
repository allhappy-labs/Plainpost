package google

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

const meetList = `{"items":[{"id":"me@example.com","primary":true,"accessRole":"owner","timeZone":"Europe/Zurich","conferenceProperties":{"allowedConferenceSolutionTypes":["eventHangout","hangoutsMeet"]}},{"id":"shared","accessRole":"writer","conferenceProperties":{"allowedConferenceSolutionTypes":["eventNamedHangout"]}},{"id":"plain","accessRole":"writer"}]}`

func newEventForTest() calendar.NewEvent {
	return calendar.NewEvent{
		OperationID: "op-1", ProviderID: "0123456789abcdefghijklmnop", Title: "Planning", Location: "Office", Notes: "Agenda",
		Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T09:30:00", Timezone: "Europe/Zurich"},
		End:   calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T10:00:00", Timezone: "Europe/Zurich"},
	}
}

func createdJSON(extra string) string {
	return `{"id":"0123456789abcdefghijklmnop","etag":"\"v1\"","iCalUID":"0123456789abcdefghijklmnop@google.com","organizer":{"email":"me@example.com","self":true},"start":{"dateTime":"2026-10-25T09:30:00+01:00"},"end":{"dateTime":"2026-10-25T10:00:00+01:00"}` + extra + `}`
}

type createCalls struct {
	inserts []*http.Request
	bodies  []map[string]any
	gets    int
}

// createTransport answers the calendar list, then insert and read with the given
// replies; reads past the last reply repeat it.
func createTransport(t *testing.T, calls *createCalls, insert func() (*http.Response, error), reads ...string) transport {
	return func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Path, "calendarList"):
			return response(200, meetList), nil
		case r.Method == "POST":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatal(err)
			}
			calls.inserts = append(calls.inserts, r)
			calls.bodies = append(calls.bodies, body)
			return insert()
		case r.Method == "GET":
			calls.gets++
			index := calls.gets - 1
			if index >= len(reads) {
				index = len(reads) - 1
			}
			if index < 0 {
				return response(404, `{}`), nil
			}
			return response(200, reads[index]), nil
		}
		t.Fatalf("unexpected %s %s", r.Method, r.URL)
		return nil, nil
	}
}

func preparedForTest(t *testing.T, e calendar.NewEvent) calendar.Resource {
	t.Helper()
	data, err := InsertBody(e)
	if err != nil {
		t.Fatal(err)
	}
	return calendar.Resource{Kind: "google", ProviderID: e.ProviderID, Data: data}
}

func TestCreateGoogleInsertsWithDerivedIDAndFields(t *testing.T) {
	calls := &createCalls{}
	c := clientFor(t, createTransport(t, calls, func() (*http.Response, error) { return response(200, createdJSON("")), nil }))
	e := newEventForTest()
	e.Guests, e.Rule, e.Meet = []string{"ada@example.com"}, "FREQ=WEEKLY;BYDAY=SU", true
	got, err := c.Create(ctx, onlyCollection(t, c), preparedForTest(t, e))
	if err != nil || got.Revision != `"v1"` || got.ProviderID != e.ProviderID {
		t.Fatalf("%+v %v", got, err)
	}
	if len(calls.inserts) != 1 {
		t.Fatalf("inserts %d", len(calls.inserts))
	}
	q := calls.inserts[0].URL.Query()
	if q.Get("sendUpdates") != "all" || q.Get("conferenceDataVersion") != "1" || !strings.HasSuffix(calls.inserts[0].URL.Path, "/calendars/me@example.com/events") {
		t.Fatalf("request %s", calls.inserts[0].URL)
	}
	body := calls.bodies[0]
	if _, set := body["iCalUID"]; set {
		t.Fatal("iCalUID must be left to Google")
	}
	for key, want := range map[string]any{"id": e.ProviderID, "summary": "Planning", "location": "Office", "description": "Agenda"} {
		if body[key] != want {
			t.Errorf("%s = %v", key, body[key])
		}
	}
	start := body["start"].(map[string]any)
	if start["dateTime"] != "2026-10-25T09:30:00+01:00" || start["timeZone"] != "Europe/Zurich" {
		t.Errorf("start %v", start)
	}
	if rules := body["recurrence"].([]any); len(rules) != 1 || rules[0] != "RRULE:FREQ=WEEKLY;BYDAY=SU" {
		t.Errorf("recurrence %v", rules)
	}
	if guests := body["attendees"].([]any); len(guests) != 1 || guests[0].(map[string]any)["email"] != "ada@example.com" {
		t.Errorf("attendees %v", guests)
	}
	request := body["conferenceData"].(map[string]any)["createRequest"].(map[string]any)
	if request["requestId"] != "op-1" || request["conferenceSolutionKey"].(map[string]any)["type"] != "hangoutsMeet" {
		t.Errorf("conference %v", request)
	}
	if reminders := body["reminders"].(map[string]any); reminders["useDefault"] != true {
		t.Errorf("reminders %v", reminders)
	}
}

func TestCreateGoogleAllDayUsesDates(t *testing.T) {
	e := newEventForTest()
	e.Start = calendar.CalendarTime{Kind: "date", Value: "2026-10-25", Timezone: "Europe/Zurich"}
	e.End = calendar.CalendarTime{Kind: "date", Value: "2026-10-26", Timezone: "Europe/Zurich"}
	data, err := InsertBody(e)
	if err != nil {
		t.Fatal(err)
	}
	var body struct{ Start, End map[string]string }
	if err = json.Unmarshal(data, &body); err != nil {
		t.Fatal(err)
	}
	if body.Start["date"] != "2026-10-25" || body.End["date"] != "2026-10-26" || body.Start["dateTime"] != "" || body.Start["timeZone"] != "" {
		t.Fatalf("%s", data)
	}
}

func TestCreateGoogleWithoutGuestsSendsNoUpdates(t *testing.T) {
	calls := &createCalls{}
	c := clientFor(t, createTransport(t, calls, func() (*http.Response, error) { return response(200, createdJSON("")), nil }))
	if _, err := c.Create(ctx, onlyCollection(t, c), preparedForTest(t, newEventForTest())); err != nil {
		t.Fatal(err)
	}
	if got := calls.inserts[0].URL.Query().Get("sendUpdates"); got != "none" {
		t.Fatalf("sendUpdates = %q", got)
	}
	if _, set := calls.bodies[0]["attendees"]; set {
		t.Fatal("attendees without guests")
	}
	if _, set := calls.bodies[0]["conferenceData"]; set {
		t.Fatal("conference without Meet")
	}
}

func TestCreateGoogleConflictReadsBackTheSameEvent(t *testing.T) {
	calls := &createCalls{}
	c := clientFor(t, createTransport(t, calls, func() (*http.Response, error) { return response(409, `{}`), nil }, createdJSON("")))
	got, err := c.Create(ctx, onlyCollection(t, c), preparedForTest(t, newEventForTest()))
	if !errors.Is(err, calendar.ErrAlreadyCreated) || got.Revision != `"v1"` || len(calls.inserts) != 1 || calls.gets != 1 {
		t.Fatalf("%+v %v, inserts %d gets %d", got, err, len(calls.inserts), calls.gets)
	}
}

// The derived id alone is the identity: Google's iCalUID format isn't ours to assume.
func TestCreatedIdentityIsTheDerivedID(t *testing.T) {
	r := calendar.Resource{ProviderID: "0123456789abcdefghijklmnop", Data: []byte(strings.Replace(createdJSON(""), "@google.com", "@elsewhere.example", 1))}
	if !CreatedIdentity(r) {
		t.Fatal("a different iCalUID format made a create unprovable")
	}
	r.Data = []byte(createdJSON(`,"status":"cancelled"`))
	if CreatedIdentity(r) {
		t.Fatal("a cancelled event proved a create")
	}
}

func TestCreateGoogleConflictWithAnotherEventConflicts(t *testing.T) {
	calls := &createCalls{}
	foreign := createdJSON(`,"status":"cancelled"`)
	c := clientFor(t, createTransport(t, calls, func() (*http.Response, error) { return response(409, `{}`), nil }, foreign))
	if _, err := c.Create(ctx, onlyCollection(t, c), preparedForTest(t, newEventForTest())); !errors.Is(err, calendar.ErrConflict) {
		t.Fatalf("foreign identity: %v", err)
	}
}

func TestCreateGoogleSortsFailures(t *testing.T) {
	for status, check := range map[int]func(error) bool{
		400: func(e error) bool { return errors.Is(e, calendar.ErrConflict) },
		403: func(e error) bool { return errors.Is(e, calendar.ErrConflict) },
		429: func(e error) bool { var u *calendar.NotDispatchedError; return errors.As(e, &u) },
		503: func(e error) bool {
			var u *calendar.NotDispatchedError
			return !errors.As(e, &u) && !errors.Is(e, calendar.ErrConflict)
		},
	} {
		calls := &createCalls{}
		c := clientFor(t, createTransport(t, calls, func() (*http.Response, error) { return response(status, `{}`), nil }))
		if _, err := c.Create(ctx, onlyCollection(t, c), preparedForTest(t, newEventForTest())); err == nil || !check(err) {
			t.Errorf("status %d: %v", status, err)
		}
	}
}

func TestCreateGoogleQuotaIsNotPermanent(t *testing.T) {
	for _, reason := range []string{"rateLimitExceeded", "userRateLimitExceeded", "quotaExceeded"} {
		calls := &createCalls{}
		c := clientFor(t, createTransport(t, calls, func() (*http.Response, error) {
			return response(403, `{"error":{"errors":[{"reason":"`+reason+`"}]}}`), nil
		}))
		_, err := c.Create(ctx, onlyCollection(t, c), preparedForTest(t, newEventForTest()))
		var undispatched *calendar.NotDispatchedError
		if !errors.As(err, &undispatched) || errors.Is(err, calendar.ErrConflict) {
			t.Errorf("%s: %v", reason, err)
		}
	}
}

func TestCreateFenceFailureNeverInserts(t *testing.T) {
	calls := &createCalls{}
	c := clientFor(t, createTransport(t, calls, func() (*http.Response, error) { return response(200, createdJSON("")), nil }))
	col := onlyCollection(t, c)
	fenced := calendar.WithDispatchFence(ctx, func(context.Context) error { return calendar.ErrTrustChanged })
	var undispatched *calendar.NotDispatchedError
	if _, err := c.Create(fenced, col, preparedForTest(t, newEventForTest())); !errors.As(err, &undispatched) || len(calls.inserts) != 0 {
		t.Fatalf("%v, inserts %d", err, len(calls.inserts))
	}
}

func TestCreateMeetPendingConfirmsWithoutSecondRequest(t *testing.T) {
	previous := conferencePendingDelay
	conferencePendingDelay = time.Millisecond
	defer func() { conferencePendingDelay = previous }()
	pending := createdJSON(`,"conferenceData":{"createRequest":{"status":{"statusCode":"pending"}}}`)
	calls := &createCalls{}
	c := clientFor(t, createTransport(t, calls, func() (*http.Response, error) { return response(200, pending), nil }, pending))
	e := newEventForTest()
	e.Meet = true
	got, err := c.Create(ctx, onlyCollection(t, c), preparedForTest(t, e))
	if err != nil || got.Revision == "" {
		t.Fatalf("still-pending conference must confirm: %+v %v", got, err)
	}
	if len(calls.inserts) != 1 || calls.gets != conferencePendingReads {
		t.Fatalf("inserts %d, re-reads %d", len(calls.inserts), calls.gets)
	}
	if ConferenceFailed(got) {
		t.Fatal("pending is not a failure")
	}
}

func TestCreateMeetPendingStopsAtTheLink(t *testing.T) {
	previous := conferencePendingDelay
	conferencePendingDelay = time.Millisecond
	defer func() { conferencePendingDelay = previous }()
	pending := createdJSON(`,"conferenceData":{"createRequest":{"status":{"statusCode":"pending"}}}`)
	ready := createdJSON(`,"hangoutLink":"https://meet.google.com/abc-defg-hij","conferenceData":{"createRequest":{"status":{"statusCode":"success"}}}`)
	failed := createdJSON(`,"conferenceData":{"createRequest":{"status":{"statusCode":"failure"}}}`)
	for read, wantFailed := range map[string]bool{ready: false, failed: true} {
		calls := &createCalls{}
		c := clientFor(t, createTransport(t, calls, func() (*http.Response, error) { return response(200, pending), nil }, read))
		got, err := c.Create(ctx, onlyCollection(t, c), preparedForTest(t, newEventForTest()))
		if err != nil || calls.gets != 1 || ConferenceFailed(got) != wantFailed {
			t.Fatalf("%v, gets %d, failed %v", err, calls.gets, ConferenceFailed(got))
		}
	}
}

func TestCalendarListMeetFlag(t *testing.T) {
	calls := &createCalls{}
	c := clientFor(t, createTransport(t, calls, nil))
	cols, err := c.Collections(ctx)
	if err != nil || len(cols) != 3 {
		t.Fatalf("%+v %v", cols, err)
	}
	if !cols[0].Meet || cols[1].Meet || cols[2].Meet {
		t.Fatalf("meet %v %v %v", cols[0].Meet, cols[1].Meet, cols[2].Meet)
	}
}

func TestProjectionConferenceURLFromHangoutLinkAndEntryPoints(t *testing.T) {
	calls := &createCalls{}
	c := clientFor(t, createTransport(t, calls, nil))
	col := onlyCollection(t, c)
	for extra, want := range map[string]string{
		"": "",
		`,"hangoutLink":"https://meet.google.com/abc","conferenceData":{"entryPoints":[{"entryPointType":"video","uri":"https://other.example/x"}]}`:                                        "https://meet.google.com/abc",
		`,"conferenceData":{"entryPoints":[{"entryPointType":"phone","uri":"tel:+1"},{"entryPointType":"video","uri":"https://zoom.us/j/1"},{"entryPointType":"video","uri":"https://b"}]}`: "https://zoom.us/j/1",
		`,"conferenceData":{"entryPoints":[{"entryPointType":"phone","uri":"tel:+1"}]}`:                                                                                                     "",
		`,"hangoutLink":"javascript:alert(1)"`: "",
	} {
		event, err := c.Project(col, calendar.Resource{ProviderID: "0123456789abcdefghijklmnop", Data: []byte(createdJSON(extra))})
		if err != nil || event.ConferenceURL != want {
			t.Errorf("%s: %q %v", extra, event.ConferenceURL, err)
		}
	}
}

func TestPlannedResourceProjectsLikeTheProviderCopy(t *testing.T) {
	calls := &createCalls{}
	c := clientFor(t, createTransport(t, calls, nil))
	col := onlyCollection(t, c)
	prepared := preparedForTest(t, newEventForTest())
	planned, err := PlannedResource(col, prepared)
	if err != nil {
		t.Fatal(err)
	}
	want, err := c.Project(col, calendar.Resource{ProviderID: prepared.ProviderID, Data: []byte(createdJSON(""))})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Project(col, planned)
	if err != nil || got.ID != want.ID || got.ID == "" {
		t.Fatalf("planned %q, provider %q, %v", got.ID, want.ID, err)
	}
}
