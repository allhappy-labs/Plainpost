package postgres

// P7-0a measuring harness (G2, Node window route): the live PostgreSQL window
// read, 1 week and 1 month over 2,000 CalDAV events, through the calendar
// Coordinator with the iCalendar projection. Opt in with
//
//	PLAINPOST_CALENDAR_TIMING=1 TEST_POSTGRES_URL=... go test \
//	  -tags 'libsqlite3 sqlite_omit_load_extension' -run TestCalendarWindowReadTiming -v ./internal/node/postgres/
//
// PLAINPOST_CALENDAR_TIMING_ROUNDS (default 20) sets the timed reads per
// window; PLAINPOST_CALENDAR_TIMING_EVENTS (default 2000) the event count.
// Each window prints one CALENDAR_TIMING line with the median and p95.

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
)

func calendarTimingInt(name string, fallback int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return fallback
}

func TestCalendarWindowReadTiming(t *testing.T) {
	if os.Getenv("PLAINPOST_CALENDAR_TIMING") != "1" {
		t.Skip("set PLAINPOST_CALENDAR_TIMING=1 to measure")
	}
	_, s := calendarLiveStore(t)
	ctx := context.Background()
	rounds := calendarTimingInt("PLAINPOST_CALENDAR_TIMING_ROUNDS", 20)
	n := calendarTimingInt("PLAINPOST_CALENDAR_TIMING_EVENTS", 2000)
	conn := calendarLiveConnection(liveAccount)
	if err := s.PutConnection(ctx, conn, 0); err != nil {
		t.Fatal(err)
	}
	col := calendar.Collection{ID: "cal", Connection: conn.ID, ProviderID: "/cal/", Name: "Timing", Timezone: "Europe/Zurich"}
	if err := s.PutCollections(ctx, liveAccount, conn.ID, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)
	stamp := func(t time.Time) string { return t.Format("20060102T150405") }
	resources := make([]calendar.Resource, n)
	for i := range resources {
		start := base.AddDate(0, 0, i%31).Add(time.Duration(8+(i/31)%10) * time.Hour)
		data := fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost//Timing//EN\r\nBEGIN:VEVENT\r\nDTSTAMP:20260901T080000Z\r\nUID:timing-%d\r\nSUMMARY:Event %d\r\nDTSTART;TZID=Europe/Zurich:%s\r\nDTEND;TZID=Europe/Zurich:%s\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", i, i, stamp(start), stamp(start.Add(45*time.Minute)))
		resources[i] = calendar.Resource{Account: liveAccount, Connection: conn.ID, Calendar: col.ID, Kind: "caldav", ProviderID: fmt.Sprintf("/cal/%d.ics", i), Revision: "v1", Data: []byte(data)}
	}
	batch := calendar.Batch{Complete: true, Reset: true, Checkpoint: "cp1", Resources: resources}
	if err := s.PublishProjection(ctx, liveAccount, conn.ID, 1, col.ID, "", &batch, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	project := func(ctx context.Context, r calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
		doc, err := ical.Decode(r.Data)
		if err != nil {
			return nil, err
		}
		events, err := ical.Project(ctx, doc, calendar.EventKey{Account: r.Account, Connection: r.Connection, Calendar: r.Calendar, ProviderID: r.ProviderID}, w)
		for i := range events {
			events[i].Revision = r.Revision
		}
		return events, err
	}
	c := calendar.NewCoordinator(s, nil, project, time.Now)
	for _, tc := range []struct {
		name string
		days int
	}{{"week", 7}, {"month", 31}} {
		w := calendar.Window{Start: base, End: base.AddDate(0, 0, tc.days), Timezone: "Europe/Zurich"}
		read := func() (time.Duration, int) {
			began := time.Now()
			got, err := c.Read(ctx, liveAccount, []calendar.CalendarID{col.ID}, w)
			if err != nil || got.Coverage != "complete" || len(got.Events) == 0 {
				t.Fatalf("%s read: %d events, coverage %q, %v", tc.name, len(got.Events), got.Coverage, err)
			}
			return time.Since(began), len(got.Events)
		}
		_, events := read() // warm the plan cache and the published mappings
		samples := make([]time.Duration, rounds)
		for i := range samples {
			samples[i], _ = read()
		}
		sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
		p95 := samples[min(len(samples)-1, (len(samples)*95+99)/100-1)]
		t.Logf("CALENDAR_TIMING G2.%s resources=%d events=%d rounds=%d median_ms=%.3f p95_ms=%.3f", tc.name, n, events, rounds,
			float64(samples[len(samples)/2].Microseconds())/1000, float64(p95.Microseconds())/1000)
	}
}
