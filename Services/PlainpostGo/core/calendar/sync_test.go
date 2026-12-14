package calendar

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type memorySyncStore struct {
	Store
	mu          sync.Mutex
	account     identity.AccountID
	connections []Connection
	collections []Collection
	resources   map[CalendarID]map[string]Resource
	checkpoints map[CalendarID]string
	refreshed   map[CalendarID]time.Time
	events      map[EventID]Event
	commits     int
}

func syncFixture() (*memorySyncStore, Window) {
	a, _ := identity.ParseAccountID("10000000-0000-0000-0000-000000000001")
	s := &memorySyncStore{account: a, connections: []Connection{{Account: a, ID: "conn", Generation: 1, Enabled: true, Kind: "google"}}, collections: []Collection{{ID: "cal", Connection: "conn", ProviderID: "provider-cal"}}, resources: map[CalendarID]map[string]Resource{}, checkpoints: map[CalendarID]string{}, refreshed: map[CalendarID]time.Time{}, events: map[EventID]Event{}}
	return s, Window{Start: time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC), Timezone: "Europe/Zurich"}
}
func (s *memorySyncStore) Connections(ctx context.Context, a identity.AccountID) ([]Connection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a != s.account {
		return nil, nil
	}
	return append([]Connection(nil), s.connections...), nil
}
func (s *memorySyncStore) Collections(ctx context.Context, a identity.AccountID, ids []CalendarID) ([]Collection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Collection
	if a != s.account {
		return out, nil
	}
	// Match PostgreSQL: nil selects every enabled collection; empty selects none.
	enabled := map[ConnectionID]bool{}
	for _, c := range s.connections {
		enabled[c.ID] = c.Enabled
	}
	for _, c := range s.collections {
		if ids == nil {
			if enabled[c.Connection] {
				out = append(out, c)
			}
			continue
		}
		for _, id := range ids {
			if c.ID == id {
				out = append(out, c)
				break
			}
		}
	}
	return out, nil
}
func (s *memorySyncStore) Resources(ctx context.Context, a identity.AccountID, ids []CalendarID) ([]Resource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Resource
	if a != s.account {
		return out, nil
	}
	for _, id := range ids {
		for _, r := range s.resources[id] {
			out = append(out, r)
		}
	}
	return out, nil
}
func (s *memorySyncStore) Checkpoint(ctx context.Context, a identity.AccountID, id CalendarID) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a != s.account {
		return "", ErrNotFound
	}
	return s.checkpoints[id], nil
}
func (s *memorySyncStore) RefreshedAt(ctx context.Context, a identity.AccountID, id CalendarID) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a != s.account {
		return time.Time{}, ErrNotFound
	}
	return s.refreshed[id], nil
}
func (s *memorySyncStore) PublishProjection(ctx context.Context, a identity.AccountID, c ConnectionID, g uint64, id CalendarID, checkpoint string, b *Batch, completedAt time.Time, events []Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if a != s.account {
		return ErrNotFound
	}
	valid := false
	for _, conn := range s.connections {
		if conn.ID == c && conn.Generation == g && conn.Enabled {
			valid = true
		}
	}
	if !valid {
		return ErrStaleGeneration
	}
	if s.checkpoints[id] != checkpoint {
		return ErrConflict
	}
	if b != nil && completedAt.IsZero() {
		return ErrInvalid
	}
	if b != nil && !b.Complete {
		return ErrIncompleteBatch
	}
	resources := map[string]Resource{}
	for k, r := range s.resources[id] {
		resources[k] = r
	}
	if b != nil {
		if b.Reset {
			resources = map[string]Resource{}
		}
		for _, r := range b.Resources {
			if r.Deleted && len(r.Data) == 0 {
				r.Data = resources[r.ProviderID].Data
			}
			resources[r.ProviderID] = r
		}
	}
	for _, e := range events {
		r, ok := resources[e.Key.ProviderID]
		if !ok || r.Deleted || r.Revision != e.Revision || e.Key.Account != a || e.Key.Connection != c || e.Key.Calendar != id {
			return ErrConflict
		}
	}
	if b != nil {
		s.commits++
		for key, e := range s.events {
			if e.Key.Calendar == id {
				delete(s.events, key)
			}
		}
		s.resources[id] = resources
		s.checkpoints[id] = b.Checkpoint
		s.refreshed[id] = completedAt
	}
	for _, e := range events {
		s.events[e.ID] = e
	}
	return nil
}
func (s *memorySyncStore) CommitBatch(ctx context.Context, a identity.AccountID, c ConnectionID, g uint64, id CalendarID, b Batch) error {
	cp, _ := s.Checkpoint(ctx, a, id)
	return s.PublishProjection(ctx, a, c, g, id, cp, &b, time.Now(), nil)
}

type syncProvider struct {
	Provider
	fetch func(context.Context, Collection, string) (Batch, error)
}

func (p syncProvider) Fetch(ctx context.Context, c Collection, cp string) (Batch, error) {
	return p.fetch(ctx, c, cp)
}
func syncProject(ctx context.Context, r Resource, w Window) ([]Event, error) {
	if string(r.Data) == "bad" {
		return nil, errors.New("parser_limit")
	}
	return []Event{{ID: EventID(r.ProviderID), Key: EventKey{Account: r.Account, Connection: r.Connection, Calendar: r.Calendar, ProviderID: r.ProviderID, UID: r.ProviderID}, Revision: r.Revision, Start: CalendarTime{Kind: "date_time", Value: "2026-10-25T00:30:00", Timezone: "UTC"}, End: CalendarTime{Kind: "date_time", Value: "2026-10-25T01:30:00", Timezone: "UTC"}}}, nil
}
func syncResource(s *memorySyncStore, id string) Resource {
	return Resource{Account: s.account, Connection: "conn", Calendar: "cal", Kind: "google", ProviderID: id, Revision: "v1"}
}
func TestSyncCompleteAndFailedRefreshRetention(t *testing.T) {
	s, w := syncFixture()
	fail := false
	p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) {
		if fail {
			return Batch{}, errors.New("page 2 failed")
		}
		return Batch{Complete: true, Checkpoint: "cp1", Resources: []Resource{syncResource(s, "e")}}, nil
	}}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
	got, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w)
	if err != nil || got.Coverage != "complete" || len(got.Events) != 1 {
		t.Fatal(got, err)
	}
	fail = true
	cached, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w)
	if err == nil || cached.Coverage != "cached" || len(cached.Events) != 1 || !cached.RefreshedAt.Equal(got.RefreshedAt) || s.commits != 1 {
		t.Fatal(cached, err, s.commits)
	}
	read, err := NewCoordinator(s, nil, syncProject, time.Now).Read(context.Background(), s.account, []CalendarID{"cal"}, w)
	if err != nil || !read.RefreshedAt.Equal(got.RefreshedAt) {
		t.Fatal(read, err)
	}
}
func TestSyncCoalescesAndStopRejectsLateFetch(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "coalesce", true: "stop"}[stop], func(t *testing.T) {
			s, w := syncFixture()
			entered := make(chan struct{})
			release := make(chan struct{})
			cancelled := make(chan struct{})
			var mu sync.Mutex
			calls := 0
			p := syncProvider{fetch: func(ctx context.Context, _ Collection, _ string) (Batch, error) {
				mu.Lock()
				calls++
				if calls == 1 {
					close(entered)
				}
				mu.Unlock()
				go func() { <-ctx.Done(); close(cancelled) }()
				<-release
				return Batch{Complete: true, Resources: []Resource{syncResource(s, "e")}}, nil
			}}
			c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
			done := make(chan error, 2)
			go func() { _, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w); done <- err }()
			<-entered
			go func() { _, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w); done <- err }()
			// Wait until both callers have joined the same flight, without timing sleeps.
			deadline := time.After(time.Second)
			for {
				c.mu.Lock()
				n := 0
				for _, f := range c.flights {
					n = f.waiters
				}
				c.mu.Unlock()
				if n == 2 {
					break
				}
				select {
				case <-deadline:
					t.Fatal("second waiter did not join")
				default:
				}
			}
			if stop {
				c.Stop(s.account, "conn")
				select {
				case <-cancelled:
				case <-time.After(time.Second):
					t.Fatal("fetch not cancelled")
				}
			}
			close(release)
			for i := 0; i < 2; i++ {
				err := <-done
				if stop && err == nil {
					t.Fatal("late fetch accepted")
				}
				if !stop && err != nil {
					t.Fatal(err)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if calls != 1 {
				t.Fatal("duplicate fetch", calls)
			}
			if stop && s.commits != 0 {
				t.Fatal("late commit")
			}
		})
	}
}
func TestSyncFailedSecondPageAndParserCommitNothing(t *testing.T) {
	for _, mode := range []string{"page2", "incomplete", "parser"} {
		t.Run(mode, func(t *testing.T) {
			s, w := syncFixture()
			r := syncResource(s, "e")
			r.Data = []byte("bad")
			pages := 0
			p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) {
				pages++
				if mode == "page2" {
					pages++
					return Batch{}, errors.New("page 2 failure")
				}
				return Batch{Complete: mode != "incomplete", Reset: true, Checkpoint: "bad", Resources: []Resource{r}}, nil
			}}
			c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
			got, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w)
			if mode == "parser" {
				// A complete snapshot with one unprojectable resource is committed;
				// the resource is skipped and reported as a bounded issue.
				if err != nil || s.commits != 1 || s.checkpoints["cal"] != "bad" || got.Coverage == "failed" || got.Failures["conn"] != ProjectionIssueFailure || len(got.Events) != 0 {
					t.Fatal(got, err, s.commits)
				}
				return
			}
			if err == nil || s.commits != 0 || s.checkpoints["cal"] != "" || got.Coverage != "failed" {
				t.Fatal(got, err, s.commits)
			}
			if mode == "page2" && pages != 2 {
				t.Fatal(pages)
			}
		})
	}
}
func TestSyncAccountIsolationAndPartialConnections(t *testing.T) {
	s, w := syncFixture()
	s.connections = append(s.connections, Connection{ID: "other", Account: s.account, Enabled: true, Generation: 1, Kind: "google"})
	s.collections = append(s.collections, Collection{ID: "other-cal", Connection: "other", ProviderID: "other"})
	p := syncProvider{fetch: func(_ context.Context, c Collection, _ string) (Batch, error) {
		if c.Connection == "other" {
			return Batch{}, errors.New("fail")
		}
		return Batch{Complete: true, Resources: []Resource{syncResource(s, "e")}}, nil
	}}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
	got, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal", "other-cal"}, w)
	if err == nil || got.Coverage == "complete" || len(got.Events) != 1 || got.Failures["other"] == "" {
		t.Fatal(got, err)
	}
	foreign, _ := identity.ParseAccountID("20000000-0000-0000-0000-000000000001")
	got, err = c.Refresh(context.Background(), foreign, []CalendarID{"cal"}, w)
	if err == nil || len(got.Events) != 0 || s.commits != 1 {
		t.Fatal(got, err, s.commits)
	}
}
func TestSyncReadProjectsLocalDaysAndFold(t *testing.T) {
	s, w := syncFixture()
	loc, _ := time.LoadLocation(w.Timezone)
	w.Start = time.Date(2026, 10, 25, 0, 0, 0, 0, loc)
	w.End = w.Start.AddDate(0, 0, 1)
	p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) {
		return Batch{Complete: true, Resources: []Resource{syncResource(s, "e")}}, nil
	}}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
	got, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w)
	if err != nil || len(got.Events) != 1 {
		t.Fatal(got, err)
	}
	e := got.Events[0]
	// The source zone (UTC) is kept; both instants of the Zurich fold stay distinct.
	if e.Start.Value != "2026-10-25T00:30:00Z" || e.End.Value != "2026-10-25T01:30:00Z" || e.Start.Timezone != "UTC" {
		t.Fatal("fold lost", e)
	}
	if err := ValidateEvent(e, s.account); err != nil {
		t.Fatal(err)
	}
	w.Start = w.End
	w.End = w.Start.AddDate(0, 0, 1)
	got, err = c.Read(context.Background(), s.account, []CalendarID{"cal"}, w)
	if err != nil || len(got.Events) != 0 || len(s.events) != 1 {
		t.Fatal("window mapping lost", got, err)
	}
}

func TestSyncDisconnectGenerationRejectsLateFetch(t *testing.T) {
	s, w := syncFixture()
	entered := make(chan struct{})
	release := make(chan struct{})
	p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) {
		close(entered)
		<-release
		return Batch{Complete: true, Resources: []Resource{syncResource(s, "late")}}, nil
	}}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
	done := make(chan error, 1)
	go func() { _, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w); done <- err }()
	<-entered
	s.mu.Lock()
	s.connections[0].Generation++
	s.connections[0].Enabled = false
	s.mu.Unlock()
	close(release)
	if err := <-done; err == nil || s.commits != 0 {
		t.Fatal("late generation published", err, s.commits)
	}
}
func TestSyncResetAndDeltaPreserveAtomicMappings(t *testing.T) {
	s, w := syncFixture()
	a := syncResource(s, "a")
	b := syncResource(s, "b")
	batch := Batch{Complete: true, Checkpoint: "one", Resources: []Resource{a, b}}
	p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) { return batch, nil }}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
	refresh := func(want int, wantErr bool) {
		t.Helper()
		got, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w)
		if (err != nil) != wantErr || len(got.Events) != want {
			t.Fatal(got, err)
		}
	}
	refresh(2, false)
	b.Deleted = true
	batch = Batch{Complete: true, Checkpoint: "two", Resources: []Resource{b}}
	refresh(1, false)
	if len(s.resources["cal"]) != 2 || !s.resources["cal"]["b"].Deleted || len(s.events) != 1 {
		t.Fatal("delta dropped unchanged resource or tombstone")
	}
	bad := syncResource(s, "bad")
	bad.Data = []byte("bad")
	// A complete reset whose only resource cannot be projected is still the
	// provider's snapshot: stored and published, with the resource skipped.
	batch = Batch{Complete: true, Reset: true, Checkpoint: "bad", Resources: []Resource{bad}}
	refresh(0, false)
	if s.checkpoints["cal"] != "bad" || len(s.events) != 0 || len(s.resources["cal"]) != 1 {
		t.Fatal("complete reset with an unprojectable resource was not committed")
	}
	batch = Batch{Reset: true, Checkpoint: "incomplete"}
	refresh(0, true)
	if s.checkpoints["cal"] != "bad" || len(s.resources["cal"]) != 1 {
		t.Fatal("incomplete reset was visible")
	}
	batch = Batch{Complete: true, Reset: true, Checkpoint: "three", Resources: []Resource{syncResource(s, "new")}}
	refresh(1, false)
	if len(s.resources["cal"]) != 1 || len(s.events) != 1 || s.events["new"].ID != "new" {
		t.Fatal("reset retained old resources/mappings")
	}
}
func TestSyncCallerCancellationCancelsUnobservedFlight(t *testing.T) {
	s, w := syncFixture()
	entered := make(chan struct{})
	cancelled := make(chan struct{})
	p := syncProvider{fetch: func(ctx context.Context, _ Collection, _ string) (Batch, error) {
		close(entered)
		<-ctx.Done()
		close(cancelled)
		return Batch{}, ctx.Err()
	}}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := c.Refresh(ctx, s.account, []CalendarID{"cal"}, w); done <- err }()
	<-entered
	cancel()
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("abandoned flight running")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
func TestSyncAllDayUsesRequestedLocalBoundary(t *testing.T) {
	s, w := syncFixture()
	loc, _ := time.LoadLocation("America/New_York")
	w.Start = time.Date(2026, 10, 25, 0, 0, 0, 0, loc)
	w.End = w.Start.AddDate(0, 0, 1)
	w.Timezone = loc.String()
	mapper := func(ctx context.Context, r Resource, w Window) ([]Event, error) {
		es, _ := syncProject(ctx, r, w)
		es[0].Start = CalendarTime{Kind: "date", Value: "2026-10-25", Timezone: "UTC"}
		es[0].End = CalendarTime{Kind: "date", Value: "2026-10-26", Timezone: "UTC"}
		return es, nil
	}
	p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) {
		return Batch{Complete: true, Resources: []Resource{syncResource(s, "all-day")}}, nil
	}}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, mapper, time.Now)
	got, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w)
	if err != nil || len(got.Events) != 1 || got.Events[0].Start.Kind != "date" || got.Events[0].Start.Value != "2026-10-25" {
		t.Fatal(got, err)
	}
	w.Start = w.Start.AddDate(0, 0, -1)
	w.End = w.Start.AddDate(0, 0, 1)
	got, err = c.Read(context.Background(), s.account, []CalendarID{"cal"}, w)
	if err != nil || len(got.Events) != 0 {
		t.Fatal("all-day shifted to prior local day", got, err)
	}
}

// A date starts at its first instant in the view (decision 11, WallDay), also
// where a DST change skips its midnight: Santiago's 6 September 2026 starts at
// 01:00 -03, not at 23:00 -04 the day before (time.ParseInLocation's choice),
// so it is not in the 5 September day view.
func TestSyncAllDayMidnightGapStartsAtTheGapEnd(t *testing.T) {
	s, w := syncFixture()
	loc, _ := time.LoadLocation("America/Santiago")
	w.Start = WallDay(2026, time.September, 5, loc)
	w.End = WallDay(2026, time.September, 6, loc)
	w.Timezone = loc.String()
	mapper := func(ctx context.Context, r Resource, w Window) ([]Event, error) {
		es, _ := syncProject(ctx, r, w)
		es[0].Start = CalendarTime{Kind: "date", Value: "2026-09-06", Timezone: "America/Santiago"}
		es[0].End = CalendarTime{Kind: "date", Value: "2026-09-07", Timezone: "America/Santiago"}
		return es, nil
	}
	p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) {
		return Batch{Complete: true, Resources: []Resource{syncResource(s, "all-day")}}, nil
	}}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, mapper, time.Now)
	got, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w)
	if err != nil || len(got.Events) != 0 {
		t.Fatal("6 September shown on 5 September", got, err)
	}
	w.Start, w.End = w.End, WallDay(2026, time.September, 7, loc)
	got, err = c.Read(context.Background(), s.account, []CalendarID{"cal"}, w)
	if err != nil || len(got.Events) != 1 || got.Events[0].Start.Value != "2026-09-06" {
		t.Fatal("6 September missing from its own day", got, err)
	}
}

func TestSyncPartialFailureDoesNotAdvanceSnapshotRefreshTime(t *testing.T) {
	s, w := syncFixture()
	s.connections = append(s.connections, Connection{ID: "other", Account: s.account, Enabled: true, Generation: 1, Kind: "google"})
	s.collections = append(s.collections, Collection{ID: "other-cal", Connection: "other", ProviderID: "other"})
	p := syncProvider{fetch: func(_ context.Context, col Collection, _ string) (Batch, error) {
		if col.Connection == "other" {
			return Batch{}, errors.New("failed")
		}
		return Batch{Complete: true, Resources: []Resource{syncResource(s, "e")}}, nil
	}}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
	got, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal", "other-cal"}, w)
	if err == nil || len(got.Events) != 1 || !got.RefreshedAt.IsZero() {
		t.Fatal("partial refresh advanced full snapshot timestamp", got, err)
	}
}

func TestSyncPersistsInjectedCompletionClock(t *testing.T) {
	s, w := syncFixture()
	now := time.Unix(12345, 0).UTC()
	p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) { return Batch{Complete: true}, nil }}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, func() time.Time { return now })
	got, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w)
	if err != nil || !got.RefreshedAt.Equal(now) {
		t.Fatal("completion clock not persisted", got, err)
	}
	got, err = NewCoordinator(s, nil, syncProject, time.Now).Read(context.Background(), s.account, []CalendarID{"cal"}, w)
	if err != nil || !got.RefreshedAt.Equal(now) {
		t.Fatal("restart lost completion clock", got, err)
	}
}

type suspendedPublicationStore struct {
	*memorySyncStore
	entered chan struct{}
	release chan struct{}
}

func (s *suspendedPublicationStore) PublishProjection(ctx context.Context, a identity.AccountID, c ConnectionID, g uint64, id CalendarID, cp string, b *Batch, at time.Time, events []Event) error {
	if b != nil {
		close(s.entered)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.release:
		}
	}
	return s.memorySyncStore.PublishProjection(ctx, a, c, g, id, cp, b, at, events)
}
func TestSyncCancellationInterruptsPublication(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "caller", true: "stop"}[stop], func(t *testing.T) {
			base, w := syncFixture()
			s := &suspendedPublicationStore{memorySyncStore: base, entered: make(chan struct{}), release: make(chan struct{})}
			defer close(s.release)
			p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) {
				return Batch{Complete: true, Resources: []Resource{syncResource(base, "e")}}, nil
			}}
			c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := c.Refresh(ctx, s.account, []CalendarID{"cal"}, w); done <- err }()
			<-s.entered
			stopped := make(chan struct{})
			go func() {
				if stop {
					c.Stop(s.account, "conn")
				} else {
					cancel()
				}
				close(stopped)
			}()
			select {
			case <-stopped:
			case <-time.After(time.Second):
				t.Fatal("cancellation blocked by publication")
			}
			select {
			case err := <-done:
				if err == nil || s.commits != 0 {
					t.Fatal("cancelled publication committed", err, s.commits)
				}
			case <-time.After(time.Second):
				t.Fatal("publication context was not cancelled")
			}
		})
	}
}

type failingReadStore struct {
	*memorySyncStore
	fail bool
}

func (s *failingReadStore) Resources(ctx context.Context, a identity.AccountID, ids []CalendarID) ([]Resource, error) {
	if s.fail {
		return nil, errors.New("storage temporarily unavailable")
	}
	return s.memorySyncStore.Resources(ctx, a, ids)
}
func TestSyncFailedFinalReadRetainsCachedEvents(t *testing.T) {
	base, w := syncFixture()
	s := &failingReadStore{memorySyncStore: base}
	failFetch := false
	p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) {
		if failFetch {
			s.fail = true
			return Batch{}, errors.New("page 2 failed")
		}
		return Batch{Complete: true, Resources: []Resource{syncResource(base, "cached")}}, nil
	}}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
	cached, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w)
	if err != nil {
		t.Fatal(err)
	}
	failFetch = true
	got, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w)
	if err == nil || len(got.Events) != 1 || got.Events[0].ID != "cached" || got.Coverage != "cached" || !got.RefreshedAt.Equal(cached.RefreshedAt) {
		t.Fatal("cached events lost on final read failure", got, err)
	}
}

func TestSyncBindsProviderAccountWithoutAcceptingForeignResources(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(map[bool]string{false: "provider-unbound", true: "foreign-rejected"}[foreign], func(t *testing.T) {
			s, w := syncFixture()
			r := syncResource(s, "e")
			r.Account = identity.AccountID{}
			if foreign {
				r.Account, _ = identity.ParseAccountID("20000000-0000-0000-0000-000000000001")
			}
			p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) {
				return Batch{Complete: true, Resources: []Resource{r}}, nil
			}}
			c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
			got, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w)
			if foreign {
				if err == nil || s.commits != 0 {
					t.Fatal("foreign provider resource accepted")
				}
			} else if err != nil || len(got.Events) != 1 || got.Events[0].Key.Account != s.account {
				t.Fatal("provider account was not bound", got, err)
			}
		})
	}
}

type countingPublicationStore struct {
	*memorySyncStore
	publications atomic.Int64
}

func (s *countingPublicationStore) PublishProjection(ctx context.Context, a identity.AccountID, c ConnectionID, g uint64, id CalendarID, cp string, b *Batch, at time.Time, events []Event) error {
	s.publications.Add(1)
	return s.memorySyncStore.PublishProjection(ctx, a, c, g, id, cp, b, at, events)
}
func TestSyncStopFencesFollowOnSelections(t *testing.T) {
	base, w := syncFixture()
	base.collections = append(base.collections, Collection{ID: "cal-b", Connection: "conn", ProviderID: "provider-b"})
	for _, id := range []CalendarID{"cal", "cal-b"} {
		r := syncResource(base, string(id))
		r.Calendar = id
		base.resources[id] = map[string]Resource{r.ProviderID: r}
		base.checkpoints[id] = "seed"
		base.refreshed[id] = time.Unix(1, 0)
	}
	s := &countingPublicationStore{memorySyncStore: base}
	entered := make(chan struct{})
	release := make(chan struct{})
	var fetches atomic.Int64
	p := syncProvider{fetch: func(_ context.Context, col Collection, _ string) (Batch, error) {
		fetches.Add(1)
		if col.ID == "cal" {
			close(entered)
			<-release
		}
		r := syncResource(base, string(col.ID))
		r.Calendar = col.ID
		return Batch{Complete: true, Checkpoint: "new", Resources: []Resource{r}}, nil
	}}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
	done := make(chan error, 2)
	go func() { _, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w); done <- err }()
	<-entered
	go func() { _, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal-b"}, w); done <- err }()
	deadline := time.After(time.Second)
	for {
		c.mu.Lock()
		f := c.flights[connectionKey{s.account, "conn"}]
		joined := f != nil && f.waiters == 2
		c.mu.Unlock()
		if joined {
			break
		}
		select {
		case <-deadline:
			close(release)
			t.Fatal("different selections did not join")
		default:
		}
	}
	c.Stop(s.account, "conn")
	publicationsAtStop := s.publications.Load()
	close(release)
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("stopped logical refresh continued: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("stopped refresh did not finish")
		}
	}
	if fetches.Load() != 1 || s.publications.Load() != publicationsAtStop {
		t.Fatalf("work restarted after Stop: fetches=%d publications=%d/%d", fetches.Load(), s.publications.Load(), publicationsAtStop)
	}
	// Stop is a fence for existing logical refreshes, not a permanent disconnect.
	got, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal-b"}, w)
	if err != nil || len(got.Events) != 1 || fetches.Load() != 2 {
		t.Fatal("later authorized refresh was fenced", got, err, fetches.Load())
	}
}

type failingSelectionStore struct {
	*memorySyncStore
	method       string
	selectionErr error
}

func (s *failingSelectionStore) Collections(ctx context.Context, a identity.AccountID, ids []CalendarID) ([]Collection, error) {
	if s.method == "collections" && s.selectionErr != nil {
		return nil, s.selectionErr
	}
	return s.memorySyncStore.Collections(ctx, a, ids)
}
func (s *failingSelectionStore) Connections(ctx context.Context, a identity.AccountID) ([]Connection, error) {
	if s.method == "connections" && s.selectionErr != nil {
		return nil, s.selectionErr
	}
	return s.memorySyncStore.Connections(ctx, a)
}
func TestSyncFinalSelectionFailureRetainsCacheAndHonorsFences(t *testing.T) {
	for _, method := range []string{"collections", "connections"} {
		for _, tc := range []struct {
			name   string
			err    error
			retain bool
		}{{"transient", errors.New("temporary selection failure"), true}, {"disconnect", ErrNotFound, false}, {"generation", ErrStaleGeneration, false}, {"account", ErrInvalid, false}} {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				base, w := syncFixture()
				s := &failingSelectionStore{memorySyncStore: base, method: method}
				fail := false
				p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) {
					if fail {
						s.selectionErr = tc.err
						return Batch{}, errors.New("page 2 failed")
					}
					return Batch{Complete: true, Resources: []Resource{syncResource(base, "cached")}}, nil
				}}
				c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
				cached, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w)
				if err != nil {
					t.Fatal(err)
				}
				fail = true
				got, err := c.Refresh(context.Background(), s.account, []CalendarID{"cal"}, w)
				if !errors.Is(err, tc.err) {
					t.Fatal("selection failure lost", err)
				}
				if tc.retain {
					if len(got.Events) != 1 || got.Events[0].ID != "cached" || got.Coverage != "cached" || !got.RefreshedAt.Equal(cached.RefreshedAt) {
						t.Fatal("transient selection erased cache", got, err)
					}
				} else if len(got.Events) != 0 {
					t.Fatal("fenced cache resurrected", got, err)
				}
			})
		}
	}
}

// The window API passes a nil calendar selection: it means every enabled
// calendar, matching PostgreSQL. An explicit empty selection reads nothing.
func TestSyncNilSelectionRefreshesEnabledCalendars(t *testing.T) {
	s, w := syncFixture()
	p := syncProvider{fetch: func(context.Context, Collection, string) (Batch, error) {
		return Batch{Complete: true, Checkpoint: "cp1", Resources: []Resource{syncResource(s, "e")}}, nil
	}}
	c := NewCoordinator(s, func(context.Context, Connection) (Provider, error) { return p, nil }, syncProject, time.Now)
	got, err := c.Refresh(context.Background(), s.account, nil, w)
	if err != nil || len(got.Events) != 1 {
		t.Fatal("nil selection must refresh enabled calendars", got, err)
	}
	if read, err := c.Read(context.Background(), s.account, nil, w); err != nil || len(read.Events) != 1 {
		t.Fatal("nil selection must read enabled calendars", read, err)
	}
	if none, err := c.Read(context.Background(), s.account, []CalendarID{}, w); err != nil || len(none.Events) != 0 {
		t.Fatal("empty selection must read nothing", none, err)
	}
	s.mu.Lock()
	s.connections[0].Enabled = false
	s.mu.Unlock()
	if disabled, err := c.Read(context.Background(), s.account, nil, w); err != nil || len(disabled.Events) != 0 {
		t.Fatal("disabled connection calendars selected", disabled, err)
	}
}
