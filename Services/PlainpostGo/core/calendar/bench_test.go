package calendar

// P7-0a measuring harness (G1). Run with:
//
//	go test -tags 'libsqlite3 sqlite_omit_load_extension' -run x \
//	  -bench 'BenchmarkCalendar(Project|WindowRead)' -count 10 ./internal/node/calendar/
//
// The project function is synthetic so these measure the engine (projection,
// display fitting, consolidation, store reads, sort and publication), not
// iCalendar parsing; ical/bench_test.go covers the parser and expansion.

import (
	"context"
	"fmt"
	"testing"
	"time"
)

var benchBase = time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)

// benchStore holds n resources per calendar spread over 31 days, three per
// hour from 08:00 to 18:00, each projecting one event.
func benchStore(n int, calendars []CalendarID) *memorySyncStore {
	s, _ := syncFixture()
	s.collections = nil
	for _, id := range calendars {
		s.collections = append(s.collections, Collection{ID: id, Connection: "conn", ProviderID: "provider-" + string(id)})
		s.resources[id] = map[string]Resource{}
		s.checkpoints[id] = "cp"
		s.refreshed[id] = benchBase
		for i := 0; i < n; i++ {
			pid := fmt.Sprintf("%s-%05d", id, i)
			s.resources[id][pid] = Resource{Account: s.account, Connection: "conn", Calendar: id, Kind: "caldav", ProviderID: pid, Revision: "v1", Data: []byte(fmt.Sprint(i))}
		}
	}
	return s
}

func benchEvent(r Resource) Event {
	var i int
	fmt.Sscan(string(r.Data), &i)
	start := benchBase.AddDate(0, 0, i%31).Add(time.Duration(8+(i/31)%10)*time.Hour + time.Duration(i%3)*20*time.Minute)
	end := start.Add(45 * time.Minute)
	return Event{ID: EventID(r.ProviderID), Key: EventKey{Account: r.Account, Connection: r.Connection, Calendar: r.Calendar, ProviderID: r.ProviderID, UID: r.ProviderID}, Revision: r.Revision, Title: "Event " + r.ProviderID,
		Start: CalendarTime{Kind: "date_time", Value: start.Format("2006-01-02T15:04:05"), Timezone: "Europe/Zurich"},
		End:   CalendarTime{Kind: "date_time", Value: end.Format("2006-01-02T15:04:05"), Timezone: "Europe/Zurich"}}
}

func benchProject(_ context.Context, r Resource, _ Window) ([]Event, error) {
	return []Event{benchEvent(r)}, nil
}

func benchWindow(days int) Window {
	return Window{Start: benchBase, End: benchBase.AddDate(0, 0, days), Timezone: "Europe/Zurich"}
}

// BenchmarkCalendarProject: per-resource projection of one collection.
func BenchmarkCalendarProject(b *testing.B) {
	for _, tc := range []struct {
		name string
		n    int
		days int
	}{{"week_500", 500, 7}, {"month_2000", 2000, 31}} {
		b.Run(tc.name, func(b *testing.B) {
			s := benchStore(tc.n, []CalendarID{"cal"})
			c := NewCoordinator(s, nil, benchProject, time.Now)
			w := benchWindow(tc.days)
			var resources []Resource
			for _, r := range s.resources["cal"] {
				resources = append(resources, r)
			}
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				var out []Event
				for _, r := range resources {
					events, err := c.projectResource(ctx, r, w)
					if err != nil {
						b.Fatal(err)
					}
					out = append(out, events...)
				}
				if out, _ = consolidateProjection(out); len(out) == 0 {
					b.Fatal("empty projection")
				}
			}
		})
	}
}

// BenchmarkCalendarWindowRead: Coordinator.Read over the store, one calendar
// and three merged (n events in total).
func BenchmarkCalendarWindowRead(b *testing.B) {
	for _, tc := range []struct {
		name      string
		n         int
		days      int
		calendars []CalendarID
	}{
		{"week_500", 500, 7, []CalendarID{"cal"}},
		{"week_500_merged3", 500, 7, []CalendarID{"cal", "cal2", "cal3"}},
		{"month_2000", 2000, 31, []CalendarID{"cal"}},
		{"month_2000_merged3", 2000, 31, []CalendarID{"cal", "cal2", "cal3"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s := benchStore(tc.n/len(tc.calendars), tc.calendars) // total n, split across calendars
			c := NewCoordinator(s, nil, benchProject, time.Now)
			w := benchWindow(tc.days)
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				got, err := c.Read(ctx, s.account, tc.calendars, w)
				if err != nil || len(got.Events) == 0 {
					b.Fatal(len(got.Events), err)
				}
			}
		})
	}
}
