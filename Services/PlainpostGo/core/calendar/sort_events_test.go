package calendar

import (
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"sync"
	"testing"
)

// TestSortEventsByStartMatchesComparatorSort pins sortEventsByStart to the
// permutation the per-comparison parse produced, including equal starts,
// duplicate IDs and unparseable starts.
func TestSortEventsByStartMatchesComparatorSort(t *testing.T) {
	starts := []CalendarTime{
		{Kind: "date_time", Value: "2026-03-29T01:30:00", Timezone: "Europe/Berlin"},
		{Kind: "date_time", Value: "2026-03-29T00:30:00Z", Timezone: "UTC"},
		{Kind: "date_time", Value: "2026-03-29T02:30:00+01:00", Timezone: "Europe/Berlin"},
		{Kind: "date", Value: "2026-03-29", Timezone: "Europe/Berlin"},
		{Kind: "date", Value: "2026-03-28", Timezone: "America/New_York"},
		{Kind: "date_time", Value: "2026-03-29T01:30:00"},
		{Kind: "date_time", Value: "bad", Timezone: "Europe/Berlin"},
		{Kind: "date_time", Value: "2026-03-29T01:30:00", Timezone: "Not/AZone"},
		{Kind: "date_time", Value: "2026-03-29T01:30:00", Timezone: ""},
		{},
	}
	rng := rand.New(rand.NewSource(1))
	for _, n := range []int{0, 1, 2, 7, 12, 13, 40, 200, 1000} {
		for round := 0; round < 5; round++ {
			events := make([]Event, n)
			for i := range events {
				events[i] = Event{
					ID:    EventID(fmt.Sprintf("e%d", rng.Intn(n/3+1))),
					Title: fmt.Sprintf("t%d", i),
					Start: starts[rng.Intn(len(starts))],
				}
			}
			want := append([]Event(nil), events...)
			sort.Slice(want, func(i, j int) bool {
				a, _, _ := parseCalendarTime(want[i].Start)
				b, _, _ := parseCalendarTime(want[j].Start)
				if a.Equal(b) {
					return want[i].ID < want[j].ID
				}
				return a.Before(b)
			})
			got := append([]Event(nil), events...)
			sortEventsByStart(got)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("n=%d round=%d: order differs", n, round)
			}
		}
	}
}

func TestCalendarLocationCachesOnlySuccess(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := calendarLocation("Europe/Berlin")
			if err != nil || a.String() != "Europe/Berlin" {
				t.Errorf("Europe/Berlin = %v, %v", a, err)
			}
		}()
	}
	wg.Wait()
	a, _ := calendarLocation("Europe/Berlin")
	b, _ := calendarLocation("Europe/Berlin")
	if a != b {
		t.Fatal("second lookup did not reuse the cached location")
	}
	for _, name := range []string{"", "Local", "europe/berlin", "Not/AZone"} {
		if _, err := calendarLocation(name); err == nil {
			t.Fatalf("%q loaded", name)
		}
		if _, ok := calendarLocations.Load(name); ok {
			t.Fatalf("%q cached", name)
		}
	}
}
