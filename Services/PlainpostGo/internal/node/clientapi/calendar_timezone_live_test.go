package clientapi

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

// The window projection keeps every event's source zone: a New York meeting
// viewed in Zurich is still a New York meeting, a floating time stays floating
// and an all-day event stays a date. Clients convert for display.
func TestCalendarLiveWindowKeepsEventSourceTimezone(t *testing.T) {
	repo, a, _ := liveClientMutationRepository(t)
	ctx := context.Background()
	caldavConn := calendar.Connection{Account: a, ID: "10000000-0000-4000-8000-0000000000d1", Generation: 1, Kind: "caldav", Enabled: true, Delivery: "email"}
	googleConn := calendar.Connection{Account: a, ID: "10000000-0000-4000-8000-0000000000d2", Generation: 1, Kind: "google", Enabled: true, Delivery: "google", AttendeeAddress: "me@example.test"}
	caldavCol := calendar.Collection{ID: "tz-caldav", Connection: caldavConn.ID, ProviderID: "https://calendar.example.test/tz/", Writable: true}
	googleCol := calendar.Collection{ID: "tz-google", Connection: googleConn.ID, ProviderID: "primary", Writable: true, Timezone: "Asia/Tokyo"}
	for _, pair := range []struct {
		conn calendar.Connection
		col  calendar.Collection
	}{{caldavConn, caldavCol}, {googleConn, googleCol}} {
		if err := repo.PutConnection(ctx, pair.conn, 0); err != nil {
			t.Fatal(err)
		}
		if err := repo.PutCollections(ctx, a, pair.conn.ID, 1, []calendar.Collection{pair.col}); err != nil {
			t.Fatal(err)
		}
	}
	caldav := func(name, ics string) calendar.Resource {
		return calendar.Resource{Account: a, Connection: caldavConn.ID, Calendar: caldavCol.ID, Kind: "caldav", ProviderID: caldavCol.ProviderID + name + ".ics", Revision: `"` + name + `"`, Data: []byte(ics)}
	}
	google := func(id, data string) calendar.Resource {
		return calendar.Resource{Account: a, Connection: googleConn.ID, Calendar: googleCol.ID, Kind: "google", ProviderID: id, Revision: `"` + id + `"`, Data: []byte(data)}
	}
	providers := map[calendar.ConnectionID]*isolationProvider{
		caldavConn.ID: {col: caldavCol, resources: []calendar.Resource{
			caldav("ny", isolationICS("ny", "New York", "DTSTART;TZID=America/New_York:20260915T090000\r\nDTEND;TZID=America/New_York:20260915T100000\r\n", "")),
			caldav("floating", isolationICS("floating", "Floating", "DTSTART:20260916T140000\r\nDTEND:20260916T150000\r\n", "")),
			caldav("allday", isolationICS("allday", "All day", "DTSTART;VALUE=DATE:20260917\r\nDTEND;VALUE=DATE:20260918\r\n", "")),
		}},
		googleConn.ID: {col: googleCol, resources: []calendar.Resource{
			google("g-la", `{"id":"g-la","etag":"\"g-la\"","iCalUID":"g-la@google.test","summary":"Los Angeles","status":"confirmed","organizer":{"email":"host@example.test"},"start":{"dateTime":"2026-09-15T18:00:00+02:00","timeZone":"America/Los_Angeles"},"end":{"dateTime":"2026-09-15T19:00:00+02:00","timeZone":"America/Los_Angeles"}}`),
			google("g-cal", `{"id":"g-cal","etag":"\"g-cal\"","iCalUID":"g-cal@google.test","summary":"Tokyo calendar","status":"confirmed","organizer":{"email":"host@example.test"},"start":{"dateTime":"2026-09-16T01:00:00Z"},"end":{"dateTime":"2026-09-16T02:00:00Z"}}`),
		}},
	}
	factory := func(_ context.Context, c calendar.Connection) (calendar.Provider, error) { return providers[c.ID], nil }
	service := calendarTestService()
	service.calendar = completeCalendarOwners(&CalendarRuntime{Store: repo, Setup: repo, Coordinator: calendar.NewCoordinator(repo, factory, newCalendarProjector(repo), time.Now)})
	principal := clientAPIHTTPPrincipalForPolicy()
	principal.AccountID = a
	zurich, _ := time.LoadLocation("Europe/Zurich")
	w := calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, zurich), End: time.Date(2026, 9, 21, 0, 0, 0, 0, zurich), Timezone: "Europe/Zurich"}
	want := map[string][2]calendar.CalendarTime{
		"New York":       {{Kind: "date_time", Value: "2026-09-15T09:00:00-04:00", Timezone: "America/New_York"}, {Kind: "date_time", Value: "2026-09-15T10:00:00-04:00", Timezone: "America/New_York"}},
		"Floating":       {{Kind: "date_time", Value: "2026-09-16T14:00:00"}, {Kind: "date_time", Value: "2026-09-16T15:00:00"}},
		"Los Angeles":    {{Kind: "date_time", Value: "2026-09-15T09:00:00-07:00", Timezone: "America/Los_Angeles"}, {Kind: "date_time", Value: "2026-09-15T10:00:00-07:00", Timezone: "America/Los_Angeles"}},
		"Tokyo calendar": {{Kind: "date_time", Value: "2026-09-16T10:00:00+09:00", Timezone: "Asia/Tokyo"}, {Kind: "date_time", Value: "2026-09-16T11:00:00+09:00", Timezone: "Asia/Tokyo"}},
	}
	for _, label := range []string{"refresh", "cached"} {
		result, err := service.CalendarWindow(ctx, principal, CalendarWindowRequest{Window: w, Refresh: true})
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if _, err := encodeCalendarFamily("window-result", result); err != nil {
			t.Fatalf("%s window result does not fit the closed wire: %v", label, err)
		}
		seen := map[string]bool{}
		for _, e := range result.Events {
			seen[e.Title] = true
			if e.Title == "All day" {
				if e.Start.Kind != "date" || e.Start.Value != "2026-09-17" || e.End.Value != "2026-09-18" {
					t.Fatalf("%s all-day = %+v %+v", label, e.Start, e.End)
				}
				continue
			}
			expected, ok := want[e.Title]
			if !ok {
				t.Fatalf("%s unexpected event %q", label, e.Title)
			}
			if e.Start != expected[0] || e.End != expected[1] {
				t.Fatalf("%s %q start=%+v end=%+v, want %+v", label, e.Title, e.Start, e.End, expected)
			}
		}
		if len(seen) != 5 {
			t.Fatalf("%s events = %+v failures=%v", label, result.Events, result.Failures)
		}
		for _, p := range providers {
			p.fail = true
		}
	}
}
