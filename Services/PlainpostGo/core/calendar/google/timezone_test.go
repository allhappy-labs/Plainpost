package google

import (
	"net/http"
	"strings"
	"testing"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

// A Google time keeps its event (or calendar) zone, with the instant expressed
// at that zone's offset, instead of being relabelled as UTC.
func TestProjectionKeepsGoogleSourceTimezone(t *testing.T) {
	c := clientFor(t, func(r *http.Request) (*http.Response, error) { return response(200, primaryList), nil })
	col := onlyCollection(t, c)
	for _, tc := range []struct {
		name, data, start, zone string
	}{
		{"event zone", `{"id":"e1","iCalUID":"u1","start":{"dateTime":"2026-09-15T15:00:00+02:00","timeZone":"America/New_York"},"end":{"dateTime":"2026-09-15T16:00:00+02:00","timeZone":"America/New_York"}}`, "2026-09-15T09:00:00-04:00", "America/New_York"},
		{"calendar zone", `{"id":"e2","iCalUID":"u2","start":{"dateTime":"2026-09-15T13:00:00Z"},"end":{"dateTime":"2026-09-15T14:00:00Z"}}`, "2026-09-15T15:00:00+02:00", "Europe/Zurich"},
	} {
		event, err := c.Project(col, calendar.Resource{Connection: "one", Calendar: col.ID, ProviderID: strings.Split(tc.data, `"`)[3], Data: []byte(tc.data)})
		if err != nil {
			t.Fatal(err)
		}
		if event.Start.Value != tc.start || event.Start.Timezone != tc.zone || event.End.Timezone != tc.zone {
			t.Fatalf("%s: start=%+v end=%+v", tc.name, event.Start, event.End)
		}
	}
}

// Google's all-day original start (yyyy-mm-dd) uses the same canonical
// recurrence identity as an iCalendar DATE RECURRENCE-ID (yyyymmdd) at every
// producer; the API form is used only when querying Google.
func TestGoogleAllDayRecurrenceIdentityIsCanonical(t *testing.T) {
	exception := `{"id":"series_20260915","etag":"\"i1\"","iCalUID":"u","recurringEventId":"series","originalStartTime":{"date":"2026-09-15"},"start":{"date":"2026-09-16"},"end":{"date":"2026-09-17"}}`
	c := clientFor(t, func(r *http.Request) (*http.Response, error) { return response(200, primaryList), nil })
	col := onlyCollection(t, c)
	event, err := c.Project(col, calendar.Resource{Connection: "one", Calendar: col.ID, ProviderID: "series_20260915", Data: []byte(exception)})
	if err != nil || event.Key.RecurrenceID != "20260915" {
		t.Fatalf("exception identity = %q, %v", event.Key.RecurrenceID, err)
	}
	identities, err := ResourceIdentities([]byte(exception))
	if err != nil || len(identities) != 1 || identities[0].NativeRecurrenceID != "20260915" || identities[0].RecurrenceKey != "D:20260915" {
		t.Fatalf("identities = %+v, %v", identities, err)
	}
	if native, err := NativeRecurrenceID("D:20260915"); err != nil || native != "20260915" {
		t.Fatalf("native = %q, %v", native, err)
	}
	master := `{"id":"series","iCalUID":"u","start":{"date":"2026-09-14"},"end":{"date":"2026-09-15"},"recurrence":["RRULE:FREQ=DAILY;COUNT=3"]}`
	w := calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	generated, err := c.ProjectWindow(ctx, col, calendar.Resource{Connection: "one", Calendar: col.ID, ProviderID: "series", Data: []byte(master)}, w)
	if err != nil || len(generated) != 3 || generated[1].Key.RecurrenceID != "20260915" {
		t.Fatalf("generated identities = %+v, %v", generated, err)
	}
	// Instance resolution still queries Google with its API date form.
	instance := strings.Replace(exception, `"start":{"date":"2026-09-16"},"end":{"date":"2026-09-17"}`, `"start":{"date":"2026-09-15"},"end":{"date":"2026-09-16"},"organizer":{"email":"host@example.com"},"attendees":[{"email":"me@example.com","self":true}]`, 1)
	resolver := clientFor(t, func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Path, "calendarList"):
			return response(200, primaryList), nil
		case strings.HasSuffix(r.URL.Path, "/instances"):
			if r.URL.Query().Get("originalStart") != "2026-09-15" {
				t.Fatalf("originalStart = %q", r.URL.Query().Get("originalStart"))
			}
			return response(200, `{"items":[`+instance+`]}`), nil
		case strings.HasSuffix(r.URL.Path, "/series_20260915"):
			return response(200, instance), nil
		}
		return response(404, `{}`), nil
	})
	seriesMaster := strings.Replace(master, `"iCalUID":"u"`, `"iCalUID":"u","organizer":{"email":"host@example.com"},"attendees":[{"email":"me@example.com","self":true}]`, 1)
	got, err := resolver.ResolveInstance(ctx, onlyCollection(t, resolver), calendar.Resource{ProviderID: "series", Data: []byte(seriesMaster)}, "20260915", "me@example.com")
	if err != nil || got.ProviderID != "series_20260915" {
		t.Fatalf("instance = %+v, %v", got, err)
	}
}
