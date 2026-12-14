package clientapi

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

type countingProvider struct {
	*isolationProvider
	fetches atomic.Int32
}

func (p *countingProvider) Fetch(ctx context.Context, col calendar.Collection, cp string) (calendar.Batch, error) {
	p.fetches.Add(1)
	return p.isolationProvider.Fetch(ctx, col, cp)
}

// A window load fetches from the provider only when it asks to refresh; reads
// (prefetch, later pages) use the stored projection, and repeated refreshes
// within the minimum interval coalesce per connection.
func TestCalendarLiveWindowHonorsRefreshAndCoalesces(t *testing.T) {
	repo, a, _ := liveClientMutationRepository(t)
	ctx := context.Background()
	conn := calendar.Connection{Account: a, ID: "10000000-0000-4000-8000-0000000000e1", Generation: 1, Kind: "caldav", Enabled: true, Delivery: "email"}
	col := calendar.Collection{ID: "refresh-caldav", Connection: conn.ID, ProviderID: "https://calendar.example.test/refresh/", Writable: true}
	if err := repo.PutConnection(ctx, conn, 0); err != nil {
		t.Fatal(err)
	}
	if err := repo.PutCollections(ctx, a, conn.ID, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	resource := calendar.Resource{Account: a, Connection: conn.ID, Calendar: col.ID, Kind: "caldav", ProviderID: col.ProviderID + "e.ics", Revision: `"e"`, Data: []byte(isolationICS("e", "Event", "DTSTART:20260915T090000Z\r\nDTEND:20260915T100000Z\r\n", ""))}
	provider := &countingProvider{isolationProvider: &isolationProvider{col: col, resources: []calendar.Resource{resource}}}
	factory := func(context.Context, calendar.Connection) (calendar.Provider, error) { return provider, nil }
	service := calendarTestService()
	service.calendar = completeCalendarOwners(&CalendarRuntime{Store: repo, Setup: repo, Coordinator: calendar.NewCoordinator(repo, factory, newCalendarProjector(repo), time.Now)})
	principal := clientAPIHTTPPrincipalForPolicy()
	principal.AccountID = a
	w := calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	if _, err := service.CalendarWindow(ctx, principal, CalendarWindowRequest{Window: w}); err != nil {
		t.Fatal(err)
	}
	if provider.fetches.Load() != 0 {
		t.Fatalf("a read (prefetch) fetched from the provider %d times", provider.fetches.Load())
	}
	for i := 0; i < 3; i++ {
		result, err := service.CalendarWindow(ctx, principal, CalendarWindowRequest{Window: w, Refresh: true})
		if err != nil || len(result.Events) != 1 {
			t.Fatalf("refresh %d = %+v, %v", i, result, err)
		}
	}
	if provider.fetches.Load() != 1 {
		t.Fatalf("repeated refreshes within the interval fetched %d times", provider.fetches.Load())
	}
}

// A continuation cursor names the event snapshot, not volatile refresh
// metadata; a changed snapshot is a restartable, bounded conflict.
func TestCalendarWindowCursorSurvivesMetadataAndRestartsChangedSnapshot(t *testing.T) {
	w := calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	snapshot := CalendarWindowResult{Window: w, Coverage: "complete", RefreshedAt: "2026-09-13T00:00:00Z", Failures: map[string]string{}, Events: []CalendarEvent{}}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"} {
		at := calendar.CalendarTime{Kind: "date_time", Value: "2026-09-14T09:00:00Z", Timezone: "UTC"}
		snapshot.Events = append(snapshot.Events, CalendarEvent{ID: id, ConnectionID: "10000000-0000-4000-8000-000000000001", CalendarID: "cal", Start: at, End: at, Notes: strings.Repeat("x", 1<<20)})
	}
	p := clientAPIHTTPPrincipalForPolicy()
	first, err := paginateCalendar(snapshot, CalendarWindowRequest{Window: w, Refresh: true}, p)
	if err != nil || first.NextCursor == "" {
		t.Fatal("first page", err)
	}
	// Page 2 is served from a read whose refresh metadata differs.
	later := snapshot
	later.Coverage, later.RefreshedAt, later.Failures = "cached", "2026-09-13T00:05:00Z", map[string]string{"10000000-0000-4000-8000-000000000001": "unavailable"}
	second, err := paginateCalendar(later, CalendarWindowRequest{Window: w, Cursor: first.NextCursor}, p)
	if err != nil || len(first.Events)+len(second.Events) != 9 {
		t.Fatalf("volatile metadata conflicted page 2: %v", err)
	}
	changed := snapshot
	changed.Events = append([]CalendarEvent(nil), snapshot.Events...)
	changed.Events[8].Title = "Moved meanwhile"
	_, err = paginateCalendar(changed, CalendarWindowRequest{Window: w, Cursor: first.NextCursor}, p)
	if !errors.Is(err, errCalendarSnapshotChanged) || ProblemCategory(err) != ProblemConflict {
		t.Fatalf("changed snapshot = %v", err)
	}
	recorder := httptest.NewRecorder()
	writeCalendarResult(recorder, "window-result", nil, err, CalendarWindowBytes)
	if recorder.Code != 409 || !strings.Contains(recorder.Body.String(), `"code":"snapshot_changed"`) {
		t.Fatalf("problem = %d %s", recorder.Code, recorder.Body.String())
	}
}
