package clientapi

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

type isolationProvider struct {
	col       calendar.Collection
	resources []calendar.Resource
	fail      bool
}

func (p *isolationProvider) Collections(context.Context) ([]calendar.Collection, error) {
	return []calendar.Collection{p.col}, nil
}
func (p *isolationProvider) Fetch(context.Context, calendar.Collection, string) (calendar.Batch, error) {
	if p.fail {
		return calendar.Batch{}, errors.New("provider outage")
	}
	return calendar.Batch{Reset: true, Resources: p.resources, Checkpoint: "isolation-1", Complete: true}, nil
}
func (p *isolationProvider) Get(context.Context, calendar.Collection, string) (calendar.Resource, error) {
	return calendar.Resource{}, calendar.ErrNotFound
}
func (p *isolationProvider) Put(context.Context, calendar.Collection, calendar.Resource, string) (calendar.Resource, error) {
	return calendar.Resource{}, errors.New("unused")
}
func (p *isolationProvider) Respond(context.Context, calendar.Collection, calendar.Resource, string, calendar.Participation) (calendar.Resource, error) {
	return calendar.Resource{}, errors.New("unused")
}

func isolationICS(uid, summary, timing, extra string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20260913T120000Z\r\n" + timing + extra + "SUMMARY:" + summary + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

// One unprojectable resource must never blank the calendar or discard its
// cache: it is skipped with a bounded per-connection issue.
func TestCalendarLiveUnprojectableResourcesAreIsolated(t *testing.T) {
	repo, a, _ := liveClientMutationRepository(t)
	ctx := context.Background()
	caldavConn := calendar.Connection{Account: a, ID: "10000000-0000-4000-8000-0000000000c3", Generation: 1, Kind: "caldav", Enabled: true, Delivery: "email"}
	googleConn := calendar.Connection{Account: a, ID: "10000000-0000-4000-8000-0000000000c4", Generation: 1, Kind: "google", Enabled: true, Delivery: "google", AttendeeAddress: "me@example.test"}
	caldavCol := calendar.Collection{ID: "isolation-caldav", Connection: caldavConn.ID, ProviderID: "https://calendar.example.test/cal/", Writable: true}
	googleCol := calendar.Collection{ID: "isolation-google", Connection: googleConn.ID, ProviderID: "primary", Writable: true, Timezone: "UTC"}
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
	day := "DTSTART:20260915T090000Z\r\nDTEND:20260915T100000Z\r\n"
	caldav := func(name, ics string) calendar.Resource {
		return calendar.Resource{Account: a, Connection: caldavConn.ID, Calendar: caldavCol.ID, Kind: "caldav", ProviderID: caldavCol.ProviderID + name + ".ics", Revision: `"` + name + `"`, Data: []byte(ics)}
	}
	attachment := "ATTACH;ENCODING=BASE64;VALUE=BINARY:" + strings.Repeat("QUJD", (2<<20)/4+1) + "\r\n"
	longLine := "X-LONG:" + strings.Repeat("a", 70<<10) + "\r\n"
	longTitle := strings.Repeat("t", 70000)
	caldavResources := []calendar.Resource{
		caldav("good", isolationICS("good", "Good event", day, "")),
		caldav("zero", isolationICS("zero", "Zero duration", "DTSTART:20260915T120000Z\r\n", "")),
		caldav("huge", isolationICS("huge", "Huge event", day, attachment)),
		caldav("line", isolationICS("line", "Long line", day, longLine)),
		caldav("tz", isolationICS("tz", "Unknown zone", "DTSTART;TZID=Mars/Olympus:20260915T090000\r\nDTEND;TZID=Mars/Olympus:20260915T100000\r\n", "")),
		caldav("sequence", isolationICS("sequence", "Huge sequence", day, "SEQUENCE:9007199254740993\r\n")),
	}
	googleResources := []calendar.Resource{
		{Account: a, Connection: googleConn.ID, Calendar: googleCol.ID, Kind: "google", ProviderID: "g-zero", Revision: `"g1"`, Data: []byte(`{"id":"g-zero","etag":"\"g1\"","iCalUID":"g-zero@google.test","summary":"Google zero","status":"confirmed","organizer":{"email":"host@example.test"},"start":{"dateTime":"2026-09-16T10:00:00Z"},"end":{"dateTime":"2026-09-16T10:00:00Z"}}`)},
		// iCalendar lines are bounded below the wire text bound; Google JSON is not.
		{Account: a, Connection: googleConn.ID, Calendar: googleCol.ID, Kind: "google", ProviderID: "g-title", Revision: `"g3"`, Data: []byte(`{"id":"g-title","etag":"\"g3\"","iCalUID":"g-title@google.test","summary":"` + longTitle + `","status":"confirmed","organizer":{"email":"me@example.test","self":true},"start":{"dateTime":"2026-09-17T10:00:00Z"},"end":{"dateTime":"2026-09-17T11:00:00Z"}}`)},
		{Account: a, Connection: googleConn.ID, Calendar: googleCol.ID, Kind: "google", ProviderID: "g-bad", Revision: `"g2"`, Data: []byte(`{"id":"g-bad","etag":"\"g2\"","iCalUID":"g-bad@google.test","summary":"Google bad","start":{"dateTime":"not a time"},"end":{"dateTime":"2026-09-16T10:00:00Z"}}`)},
	}
	providers := map[calendar.ConnectionID]*isolationProvider{
		caldavConn.ID: {col: caldavCol, resources: caldavResources},
		googleConn.ID: {col: googleCol, resources: googleResources},
	}
	factory := func(_ context.Context, c calendar.Connection) (calendar.Provider, error) { return providers[c.ID], nil }
	service := calendarTestService()
	service.calendar = completeCalendarOwners(&CalendarRuntime{Store: repo, Setup: repo, Coordinator: calendar.NewCoordinator(repo, factory, newCalendarProjector(repo), time.Now)})
	principal := clientAPIHTTPPrincipalForPolicy()
	principal.AccountID = a
	w := calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	check := func(label string) {
		t.Helper()
		result, err := service.CalendarWindow(ctx, principal, CalendarWindowRequest{Window: w, Refresh: true})
		if err != nil {
			t.Fatalf("%s window: %v", label, err)
		}
		if _, err := encodeCalendarFamily("window-result", result); err != nil {
			t.Fatalf("%s window result does not fit the closed wire: %v", label, err)
		}
		titles := map[string]CalendarEvent{}
		for _, e := range result.Events {
			titles[e.Title] = e
		}
		for _, want := range []string{"Good event", "Zero duration", "Google zero"} {
			if _, ok := titles[want]; !ok {
				t.Fatalf("%s window lost %q: %+v", label, want, result.Events)
			}
		}
		for _, skipped := range []string{"Huge event", "Long line", "Unknown zone", "Huge sequence", "Google bad"} {
			if _, ok := titles[skipped]; ok {
				t.Fatalf("%s unprojectable resource %q was projected", label, skipped)
			}
		}
		fitted := false
		for title, e := range titles {
			if strings.HasPrefix(title, "ttt") {
				fitted = len([]rune(title)) <= 65536 && !e.CanEditOccurrence && !e.CanEditSeries && e.DisabledReason != ""
			}
		}
		if !fitted {
			t.Fatalf("%s oversized title was not fitted for display as a non-editable event", label)
		}
		if result.Coverage == "failed" || result.Failures[string(caldavConn.ID)] == "" || result.Failures[string(googleConn.ID)] == "" {
			t.Fatalf("%s coverage=%s failures=%v", label, result.Coverage, result.Failures)
		}
		for id, failure := range result.Failures {
			if failure != "events_skipped" && failure != "unavailable" {
				t.Fatalf("%s failure for %s is not bounded: %q", label, id, failure)
			}
		}
	}
	check("refresh")
	// A later provider outage keeps the published projection.
	for _, p := range providers {
		p.fail = true
	}
	// A new Node process has no refresh freshness, so the outage is fetched.
	service.calendar.Coordinator = calendar.NewCoordinator(repo, factory, newCalendarProjector(repo), time.Now)
	check("cached")
}
