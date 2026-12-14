package calendar

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestFailedRefreshKeepsCachedEvents(t *testing.T) {
	cached := WindowSnapshot{Events: []Event{{ID: "event-1"}}, Coverage: "complete", RefreshedAt: time.Unix(100, 0)}
	got := MergeCoverage(cached, nil, errors.New("timeout"))
	if got.Coverage != "cached" || len(got.Events) != 1 || got.Events[0].ID != "event-1" || !got.RefreshedAt.Equal(cached.RefreshedAt) {
		t.Fatal("failure presented as empty calendar", got)
	}
	if got := MergeCoverage(WindowSnapshot{}, nil, errors.New("timeout")); got.Coverage != "failed" {
		t.Fatal(got)
	}
	fresh := WindowSnapshot{Coverage: "complete", RefreshedAt: time.Unix(200, 0)}
	if got := MergeCoverage(cached, &fresh, nil); !got.RefreshedAt.Equal(fresh.RefreshedAt) {
		t.Fatal(got)
	}
}

func TestProjectionTimeOffsetsMustMatchNamedZone(t *testing.T) {
	for _, value := range []string{"2026-10-25T02:30:00+02:00", "2026-10-25T02:30:00+01:00", "2026-10-25T02:30:00"} {
		if _, _, err := parseCalendarTime(CalendarTime{Kind: "date_time", Value: value, Timezone: "Europe/Zurich"}); err != nil {
			t.Fatal(value, err)
		}
	}
	for _, value := range []string{"2026-10-25T02:30:00+03:00", "2026-03-29T02:30:00+01:00", "2026-03-29T02:30:00+02:00"} {
		if _, _, err := parseCalendarTime(CalendarTime{Kind: "date_time", Value: value, Timezone: "Europe/Zurich"}); err == nil {
			t.Fatal("invalid offset accepted", value)
		}
	}
}

type hiddenCalendarStore struct{ Store }

func (hiddenCalendarStore) CalendarResourceHidden(context.Context, Resource) (bool, error) {
	return true, nil
}
func TestCalendarProjectionHidesUnseenDeclinedCopy(t *testing.T) {
	c := NewCoordinator(hiddenCalendarStore{}, nil, func(context.Context, Resource, Window) ([]Event, error) {
		t.Fatal("hidden copy projected")
		return nil, nil
	}, time.Now)
	events, e := c.projectResource(context.Background(), Resource{ProviderID: "hidden", Data: []byte("hidden")}, Window{})
	if e != nil || len(events) != 0 {
		t.Fatal(events, e)
	}
}

// Two provider exceptions claiming one original slot cannot both be shown;
// they are dropped as an issue while every other event stays visible.
func TestConsolidateProjectionIsolatesConflictingExceptions(t *testing.T) {
	slot := EventKey{Connection: "c", Calendar: "cal", RecurrenceID: "2026-09-15T08:00:00Z"}
	first := Event{ID: "x1", Key: slot, SeriesID: "series", Exception: true}
	second := Event{ID: "x2", Key: slot, SeriesID: "series", Exception: true}
	other := Event{ID: "other", Key: EventKey{Connection: "c", Calendar: "cal"}}
	out, issues := consolidateProjection([]Event{first, second, other})
	if issues != 1 || len(out) != 1 || out[0].ID != "other" {
		t.Fatalf("conflicting exceptions: issues=%d events=%+v", issues, out)
	}
}
