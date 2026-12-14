package calendar

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Window refreshes requested by clients coalesce per connection: a collection
// synchronized successfully within the minimum interval is read from the store
// without another provider fetch. Forced refreshes (after writes) always fetch.
func TestRefreshIfStaleCoalescesRepeatedWindowRefreshes(t *testing.T) {
	s, w := syncFixture()
	var fetches atomic.Int32
	fail := false
	p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) {
		fetches.Add(1)
		if fail {
			return Batch{}, errors.New("provider outage")
		}
		return Batch{Complete: true, Checkpoint: "cp", Resources: []Resource{syncResource(s, "e")}}, nil
	}}
	var mu sync.Mutex
	now := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, clock)
	ctx := context.Background()
	if got, err := c.RefreshIfStale(ctx, s.account, nil, w); err != nil || len(got.Events) != 1 || fetches.Load() != 1 {
		t.Fatalf("first refresh = %+v, %v, fetches=%d", got, err, fetches.Load())
	}
	advance(10 * time.Second)
	if got, err := c.RefreshIfStale(ctx, s.account, nil, w); err != nil || len(got.Events) != 1 || fetches.Load() != 1 {
		t.Fatalf("repeated refresh within the interval fetched: %+v, %v, fetches=%d", got, err, fetches.Load())
	}
	if _, err := c.Refresh(ctx, s.account, nil, w); err != nil || fetches.Load() != 2 {
		t.Fatalf("forced refresh did not fetch: %v, fetches=%d", err, fetches.Load())
	}
	advance(MinRefreshInterval + time.Second)
	fail = true
	if _, err := c.RefreshIfStale(ctx, s.account, nil, w); err == nil || fetches.Load() != 3 {
		t.Fatalf("stale refresh did not fetch: %v, fetches=%d", err, fetches.Load())
	}
	// A failed sync never counts as fresh.
	fail = false
	if _, err := c.RefreshIfStale(ctx, s.account, nil, w); err != nil || fetches.Load() != 4 {
		t.Fatalf("refresh after a failure was throttled: %v, fetches=%d", err, fetches.Load())
	}
	// Stopping a connection (disconnect/reconnect) forgets its freshness.
	c.Stop(s.account, "conn")
	if _, err := c.RefreshIfStale(ctx, s.account, nil, w); err != nil || fetches.Load() != 5 {
		t.Fatalf("refresh after stop was throttled: %v, fetches=%d", err, fetches.Load())
	}
}

type hiddenCountingStore struct {
	*memorySyncStore
	single, batch atomic.Int32
	hidden        map[string]map[string]bool
}

func (s *hiddenCountingStore) CalendarResourceHidden(_ context.Context, r Resource) (bool, error) {
	s.single.Add(1)
	return s.hidden[r.ProviderID][r.Revision], nil
}
func (s *hiddenCountingStore) CalendarHiddenResources(context.Context, Connection, CalendarID) (map[string]map[string]bool, error) {
	s.batch.Add(1)
	return s.hidden, nil
}

// Hidden declined copies are looked up once per collection read, not once per
// stored resource.
func TestReadLooksUpHiddenResourcesOncePerCollection(t *testing.T) {
	base, w := syncFixture()
	s := &hiddenCountingStore{memorySyncStore: base, hidden: map[string]map[string]bool{"hidden": {"v1": true}}}
	p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) {
		return Batch{Complete: true, Checkpoint: "cp", Resources: []Resource{syncResource(base, "a"), syncResource(base, "b"), syncResource(base, "hidden")}}, nil
	}}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
	got, err := c.Refresh(context.Background(), base.account, nil, w)
	if err != nil || len(got.Events) != 2 {
		t.Fatalf("refresh = %+v, %v", got, err)
	}
	for _, e := range got.Events {
		if e.Key.ProviderID == "hidden" {
			t.Fatal("hidden declined copy was projected")
		}
	}
	// One lookup per collection pass (cached read, publication, final read),
	// independent of the number of resources.
	if s.single.Load() != 0 || s.batch.Load() == 0 || s.batch.Load() > 3 {
		t.Fatalf("hidden lookups: per-resource=%d batch=%d", s.single.Load(), s.batch.Load())
	}
}

// Zone names are exact IANA identifiers on every host: a case-insensitive
// filesystem must not make a miscased name valid.
func TestCalendarTimeZoneNamesAreCanonicalCase(t *testing.T) {
	for _, zone := range []string{"Europe/Zurich", "America/Port-au-Prince", "Etc/GMT+5", "EST", "UTC"} {
		if !CanonicalTimeZone(zone) {
			t.Fatalf("%s rejected", zone)
		}
	}
	for _, zone := range []string{"europe/zurich", "EUROPE/ZURICH", "Europe/zurich", "utc", "", "Local"} {
		if CanonicalTimeZone(zone) {
			t.Fatalf("%s accepted", zone)
		}
	}
	w := Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC), Timezone: "europe/zurich"}
	if ValidateWindow(w) == nil {
		t.Fatal("miscased window zone accepted")
	}
	if _, _, err := parseCalendarTime(CalendarTime{Kind: "date_time", Value: "2026-09-14T09:00:00+02:00", Timezone: "europe/zurich"}); err == nil {
		t.Fatal("miscased event zone accepted")
	}
}
