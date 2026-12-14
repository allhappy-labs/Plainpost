package calendar

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ProjectResource is injected by the composition root to choose the provider mapper.
type ProjectResource func(context.Context, Resource, Window) ([]Event, error)
type connectionKey struct {
	account    identity.AccountID
	connection ConnectionID
}
type syncFlight struct {
	publication sync.Mutex
	done        chan struct{}
	cancel      context.CancelFunc
	waiters     int
	generation  uint64
	stopVersion uint64
	results     map[CalendarID]error
}

// Coordinator synchronizes complete provider resources independently of the
// bounded windows requested by readers. Flights are scoped to account/connection.
type Coordinator struct {
	store        Store
	factory      ProviderFactory
	project      ProjectResource
	clock        func() time.Time
	mu           sync.Mutex
	flights      map[connectionKey]*syncFlight
	stopVersions map[connectionKey]uint64
	// fresh records each collection's last successful synchronization for
	// RefreshIfStale, per connection generation.
	fresh map[connectionKey]map[CalendarID]freshness
	// minRefresh is MinRefreshInterval unless a deployment or acceptance
	// harness that models explicit user refreshes overrides it.
	minRefresh time.Duration
	// reads keeps window answers while a VersionedStore is unchanged (read_cache.go).
	reads readCache
}

type freshness struct {
	generation uint64
	at         time.Time
}

// MinRefreshInterval is how long a successful collection synchronization
// satisfies client window refreshes before the provider is fetched again.
const MinRefreshInterval = 30 * time.Second

func NewCoordinator(s Store, f ProviderFactory, p ProjectResource, clock func() time.Time) *Coordinator {
	if clock == nil {
		clock = time.Now
	}
	return &Coordinator{store: s, factory: f, project: p, clock: clock, flights: map[connectionKey]*syncFlight{}, stopVersions: map[connectionKey]uint64{}, fresh: map[connectionKey]map[CalendarID]freshness{}, minRefresh: MinRefreshInterval}
}

// SetMinRefreshInterval changes how long a successful synchronization satisfies
// RefreshIfStale; zero refreshes on every request.
func (c *Coordinator) SetMinRefreshInterval(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.minRefresh = d
}

func (c *Coordinator) Stop(a identity.AccountID, id ConnectionID) {
	c.mu.Lock()
	key := connectionKey{a, id}
	c.stopVersions[key]++
	delete(c.fresh, key)
	f := c.flights[key]
	if f != nil {
		f.cancel()
	}
	c.mu.Unlock()
	// Cancellation must reach a blocked database write before waiting for it.
	if f != nil {
		f.publication.Lock()
		f.publication.Unlock()
	}
}

func (c *Coordinator) selection(ctx context.Context, a identity.AccountID, ids []CalendarID, w Window) ([]Collection, map[ConnectionID]Connection, error) {
	if a.IsZero() {
		return nil, nil, ErrInvalid
	}
	if err := ValidateWindow(w); err != nil {
		return nil, nil, err
	}
	cols, err := c.store.Collections(ctx, a, ids)
	if err != nil {
		return nil, nil, err
	}
	connections, err := c.store.Connections(ctx, a)
	if err != nil {
		return nil, nil, err
	}
	byConn := map[ConnectionID]Connection{}
	for _, conn := range connections {
		if conn.Enabled && conn.Account == a {
			byConn[conn.ID] = conn
		}
	}
	found := map[CalendarID]bool{}
	for _, col := range cols {
		if _, ok := byConn[col.Connection]; !ok {
			return nil, nil, ErrNotFound
		}
		found[col.ID] = true
	}
	for _, id := range ids {
		if !found[id] {
			return nil, nil, ErrNotFound
		}
	}
	return cols, byConn, nil
}
func (c *Coordinator) Refresh(ctx context.Context, a identity.AccountID, ids []CalendarID, w Window) (WindowSnapshot, error) {
	return c.refresh(ctx, a, ids, w, false)
}

// RefreshIfStale is the client window refresh: collections synchronized
// successfully within MinRefreshInterval are read from the store, and the rest
// join (or start) their connection's single refresh flight.
func (c *Coordinator) RefreshIfStale(ctx context.Context, a identity.AccountID, ids []CalendarID, w Window) (WindowSnapshot, error) {
	return c.refresh(ctx, a, ids, w, true)
}

func (c *Coordinator) refresh(ctx context.Context, a identity.AccountID, ids []CalendarID, w Window, throttle bool) (WindowSnapshot, error) {
	cols, conns, err := c.selection(ctx, a, ids, w)
	if err != nil {
		return WindowSnapshot{Window: w, Coverage: "failed"}, err
	}
	cached, _ := c.Read(ctx, a, ids, w)
	groups := map[ConnectionID][]Collection{}
	now := c.clock()
	c.mu.Lock()
	for _, col := range cols {
		if throttle {
			last, ok := c.fresh[connectionKey{a, col.Connection}][col.ID]
			if ok && last.generation == conns[col.Connection].Generation && now.Sub(last.at) < c.minRefresh && !now.Before(last.at) {
				continue
			}
		}
		groups[col.Connection] = append(groups[col.Connection], col)
	}
	c.mu.Unlock()
	var mu sync.Mutex
	failures := map[ConnectionID]string{}
	stopped := map[ConnectionID]bool{}
	var errs []error
	var wg sync.WaitGroup
	for id, group := range groups {
		wg.Add(1)
		go func(id ConnectionID, group []Collection) {
			defer wg.Done()
			// One connection's refresh under its own guard (FFI-1): a panic fails that connection alone, reported as
			// the core's fault, instead of ending the process.
			err := safego.Guard("calendar sync: refresh connection", safego.FaultFrom(ctx), func() error {
				return c.refreshConnection(ctx, conns[id], group, w)
			})
			if err != nil {
				mu.Lock()
				failures[id] = "calendar_sync_failed"
				if errors.Is(err, context.Canceled) {
					stopped[id] = true
				}
				errs = append(errs, err)
				mu.Unlock()
			}
		}(id, group)
	}
	wg.Wait()
	snapshot, readErr := c.read(ctx, a, ids, w, &cached, stopped)
	if readErr != nil {
		errs = append(errs, readErr)
	}
	if snapshot.Failures == nil {
		snapshot.Failures = map[ConnectionID]string{}
	}
	for id, failure := range failures {
		snapshot.Failures[id] = failure
	}
	err = errors.Join(errs...)
	if err != nil {
		snapshot.RefreshedAt = cached.RefreshedAt
		snapshot = MergeCoverage(snapshot, nil, err)
	}
	return snapshot, err
}
func (c *Coordinator) refreshConnection(ctx context.Context, conn Connection, cols []Collection, w Window) error {
	key := connectionKey{conn.Account, conn.ID}
	remaining := append([]Collection(nil), cols...)
	c.mu.Lock()
	version := c.stopVersions[key]
	c.mu.Unlock()
	var errs []error
	for len(remaining) > 0 {
		c.mu.Lock()
		// Keep one stop fence for the entire logical refresh, including selections
		// absent from the flight this caller initially joined.
		if c.stopVersions[key] != version {
			c.mu.Unlock()
			return context.Canceled
		}
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return err
		}
		f := c.flights[key]
		if f == nil {
			workCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			f = &syncFlight{done: make(chan struct{}), cancel: cancel, generation: conn.Generation, stopVersion: version, results: map[CalendarID]error{}}
			c.flights[key] = f
			workCols := append([]Collection(nil), remaining...)
			go func() {
				defer cancel()
				c.syncCollectionsGuarded(workCtx, conn, workCols, w, f)
				c.mu.Lock()
				delete(c.flights, key)
				close(f.done)
				c.mu.Unlock()
			}()
		}
		f.waiters++
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			c.mu.Lock()
			f.waiters--
			if f.waiters == 0 {
				f.cancel()
			}
			c.mu.Unlock()
			return ctx.Err()
		case <-f.done:
		}
		c.mu.Lock()
		f.waiters--
		stopped := c.stopVersions[key] != version
		c.mu.Unlock()
		if stopped {
			return context.Canceled
		}
		// A new authorized refresh may await an older, already-cancelled flight;
		// none of that older flight's results satisfy the new refresh.
		if f.stopVersion != version {
			continue
		}
		next := remaining[:0]
		for _, col := range remaining {
			if err, ok := f.results[col.ID]; ok {
				if f.generation != conn.Generation {
					errs = append(errs, ErrStaleGeneration)
				} else if err != nil {
					errs = append(errs, err)
				}
			} else {
				next = append(next, col)
			}
		}
		remaining = next
	}
	return errors.Join(errs...)
}

// syncCollectionsGuarded is syncCollections under a guard (FFI-1): a panic (a hostile event in a provider's parse)
// becomes the result of every collection the flight hadn't settled, so its waiters fail that refresh instead of
// starting the same flight again, and the flight's done still closes.
func (c *Coordinator) syncCollectionsGuarded(ctx context.Context, conn Connection, cols []Collection, w Window, f *syncFlight) {
	err := safego.Guard("calendar sync: collections", safego.FaultFrom(ctx), func() error {
		c.syncCollections(ctx, conn, cols, w, f)
		return nil
	})
	if err == nil {
		return
	}
	for _, col := range cols {
		if _, settled := f.results[col.ID]; !settled {
			f.results[col.ID] = err
		}
	}
}

func (c *Coordinator) syncCollections(ctx context.Context, conn Connection, cols []Collection, w Window, f *syncFlight) {
	if c.factory == nil {
		for _, col := range cols {
			f.results[col.ID] = ErrInvalid
		}
		return
	}
	p, err := c.factory(ctx, conn)
	for _, col := range cols {
		if err != nil {
			f.results[col.ID] = err
			continue
		}
		f.results[col.ID] = c.syncCollection(ctx, p, conn, col, w, f)
		if code, permanent := PermanentSyncFailure(f.results[col.ID]); permanent {
			if store, ok := c.store.(CollectionSyncFailureStore); ok {
				_ = store.MarkCollectionUnsyncable(ctx, conn, col.ID, code)
			}
		}
		if f.results[col.ID] == nil {
			key := connectionKey{conn.Account, conn.ID}
			c.mu.Lock()
			if c.stopVersions[key] == f.stopVersion {
				if c.fresh[key] == nil {
					c.fresh[key] = map[CalendarID]freshness{}
				}
				c.fresh[key][col.ID] = freshness{generation: conn.Generation, at: c.clock()}
			}
			c.mu.Unlock()
		}
	}
}
func (c *Coordinator) syncCollection(ctx context.Context, p Provider, conn Connection, col Collection, w Window, f *syncFlight) error {
	cp, err := c.store.Checkpoint(ctx, conn.Account, col.ID)
	if err != nil {
		return err
	}
	batch, err := p.Fetch(ctx, col, cp)
	if err != nil {
		return err
	}
	if err = ValidateBatch(batch); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	resources, err := c.store.Resources(ctx, conn.Account, []CalendarID{col.ID})
	if err != nil {
		return err
	}
	merged := map[string]Resource{}
	if !batch.Reset {
		for _, r := range resources {
			merged[r.ProviderID] = r
		}
	}
	seen := map[string]bool{}
	// Adapters have no account credentials in their resource DTOs. Bind their
	// unscoped result to this authorized connection, rejecting explicit foreigners.
	batch.Resources = append([]Resource(nil), batch.Resources...)
	for i, r := range batch.Resources {
		if r.Account.IsZero() {
			r.Account = conn.Account
		}
		if r.Account != conn.Account || r.Connection != conn.ID || r.Calendar != col.ID || r.Kind != conn.Kind || r.ProviderID == "" || seen[r.ProviderID] {
			return ErrInvalid
		}
		seen[r.ProviderID] = true
		if r.Deleted && len(r.Data) == 0 {
			if old, ok := merged[r.ProviderID]; ok {
				r.Data = old.Data
			}
		}
		merged[r.ProviderID] = r
		batch.Resources[i] = r
	}
	hidden, err := c.hiddenResources(ctx, conn, col.ID)
	if err != nil {
		return err
	}
	var events []Event
	for _, r := range merged {
		projected, err := c.projectResourceWith(ctx, r, w, hidden)
		if err != nil {
			// One unprojectable resource is skipped: its stored bytes are still
			// committed and every other resource is published. Readers report it.
			if fatalProjectionError(err) {
				return err
			}
			continue
		}
		events = append(events, projected...)
	}
	events, _ = consolidateProjection(events)
	links, err := c.eventLinks(ctx, conn.Account, conn.ID, col.ID)
	if err != nil {
		return err
	}
	annotateEventLinks(events, links)
	// Stop and publication serialize: no publication can finish after Stop returns.
	// Disconnect additionally fences this write in the store transaction.
	f.publication.Lock()
	defer f.publication.Unlock()
	if err = ctx.Err(); err != nil {
		return err
	}
	return c.store.PublishProjection(ctx, conn.Account, conn.ID, conn.Generation, col.ID, cp, &batch, c.clock(), events)
}
func (c *Coordinator) Read(ctx context.Context, a identity.AccountID, ids []CalendarID, w Window) (WindowSnapshot, error) {
	return c.read(ctx, a, ids, w, nil, nil)
}
func (c *Coordinator) read(ctx context.Context, a identity.AccountID, ids []CalendarID, w Window, cached *WindowSnapshot, stopped map[ConnectionID]bool) (WindowSnapshot, error) {
	out := WindowSnapshot{Window: w, Events: []Event{}, Coverage: "complete", Failures: map[ConnectionID]string{}}
	cols, conns, err := c.selection(ctx, a, ids, w)
	if err != nil {
		out.Coverage = "failed"
		if cached != nil && canRetainCachedProjection(err) {
			out.Events = append(out.Events, cached.Events...)
			out.RefreshedAt = cached.RefreshedAt
			out = MergeCoverage(out, nil, err)
		}
		return out, err
	}
	var errs []error
	allRefreshed := true
	for _, col := range cols {
		var events []Event
		var at time.Time
		var err error
		issues := 0
		if stopped[col.Connection] {
			err = context.Canceled
		} else {
			events, at, issues, err = c.readCollection(ctx, a, conns[col.Connection], col, w)
		}
		if issues > 0 {
			if _, failing := out.Failures[col.Connection]; !failing {
				out.Failures[col.Connection] = ProjectionIssueFailure
			}
		}
		if err != nil {
			// A transient final read must not erase the already-read cache. Never
			// resurrect coordinates rejected by disconnect or account fencing.
			if cached != nil && canRetainCachedProjection(err) {
				for _, event := range cached.Events {
					if event.Key.Calendar == col.ID && event.Key.Connection == col.Connection {
						out.Events = append(out.Events, event)
					}
				}
			}
			out.Failures[col.Connection] = "calendar_projection_failed"
			errs = append(errs, err)
			allRefreshed = false
			continue
		}
		out.Events = append(out.Events, events...)
		if at.IsZero() {
			allRefreshed = false
		} else if out.RefreshedAt.IsZero() || at.Before(out.RefreshedAt) {
			out.RefreshedAt = at
		}
	}
	sortEventsByStart(out.Events)
	if !allRefreshed {
		out.RefreshedAt = time.Time{}
		out = MergeCoverage(out, nil, ErrIncompleteBatch)
	}
	return out, errors.Join(errs...)
}

// sortEventsByStart orders events by start instant, then ID. Each start is
// parsed once; an unparseable start sorts as the zero time. The keyed slice is
// sorted with the same comparator outcomes as sorting events directly, so the
// permutation (including ties) matches sort.Slice over the events.
func sortEventsByStart(events []Event) {
	type keyed struct {
		start time.Time
		event Event
	}
	rows := make([]keyed, len(events))
	for i, event := range events {
		start, _, _ := parseCalendarTime(event.Start)
		rows[i] = keyed{start: start, event: event}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].start.Equal(rows[j].start) {
			return rows[i].event.ID < rows[j].event.ID
		}
		return rows[i].start.Before(rows[j].start)
	})
	for i := range rows {
		events[i] = rows[i].event
	}
}

func (c *Coordinator) readCollection(ctx context.Context, a identity.AccountID, conn Connection, col Collection, w Window) ([]Event, time.Time, int, error) {
	versioned, _ := c.store.(VersionedStore)
	var version uint64
	cacheable := false
	if versioned != nil {
		version, cacheable = versioned.ReadVersion()
	}
	key := newReadKey(a, conn, col, w)
	if cacheable {
		if entry, ok := c.reads.get(version, key); ok {
			return entry.events, entry.at, entry.issues, nil
		}
	}
	events, at, issues, err := c.readCollectionFromStore(ctx, a, conn, col, w)
	if err == nil && cacheable {
		// Kept only if nothing wrote while it was read: the answer is then the version's.
		if now, ok := versioned.ReadVersion(); ok && now == version {
			c.reads.put(version, key, readEntry{events: events, at: at, issues: issues})
		}
	}
	return events, at, issues, err
}

func (c *Coordinator) readCollectionFromStore(ctx context.Context, a identity.AccountID, conn Connection, col Collection, w Window) ([]Event, time.Time, int, error) {
	cp, err := c.store.Checkpoint(ctx, a, col.ID)
	if err != nil {
		return nil, time.Time{}, 0, err
	}
	at, err := c.store.RefreshedAt(ctx, a, col.ID)
	if err != nil {
		return nil, time.Time{}, 0, err
	}
	var resources []Resource
	if windowed, ok := c.store.(WindowResourceStore); ok {
		resources, err = windowed.WindowResources(ctx, a, []CalendarID{col.ID}, w)
	} else {
		resources, err = c.store.Resources(ctx, a, []CalendarID{col.ID})
	}
	if err != nil {
		return nil, time.Time{}, 0, err
	}
	hidden, err := c.hiddenResources(ctx, conn, col.ID)
	if err != nil {
		return nil, time.Time{}, 0, err
	}
	var events []Event
	issues := 0
	for _, r := range resources {
		if r.Account != a || r.Connection != conn.ID || r.Calendar != col.ID {
			return nil, time.Time{}, 0, ErrInvalid
		}
		projected, err := c.projectResourceWith(ctx, r, w, hidden)
		if err != nil {
			if fatalProjectionError(err) {
				return nil, time.Time{}, 0, err
			}
			issues++
			continue
		}
		events = append(events, projected...)
	}
	events, conflicts := consolidateProjection(events)
	issues += conflicts
	links, err := c.eventLinks(ctx, a, conn.ID, col.ID)
	if err != nil {
		return nil, time.Time{}, 0, err
	}
	annotateEventLinks(events, links)
	if !at.IsZero() {
		if err = c.store.PublishProjection(ctx, a, conn.ID, conn.Generation, col.ID, cp, nil, time.Time{}, events); err != nil {
			return nil, time.Time{}, 0, err
		}
	}
	return events, at, issues, nil
}

// ProjectionIssueFailure is the bounded per-connection failure reported when
// individual resources could not be projected. It never carries provider data.
const ProjectionIssueFailure = "calendar_projection_issue"

// fatalProjectionError separates failures of the read itself (cancellation,
// disconnect or generation fencing) from a single resource that cannot be
// projected, which is isolated as a projection issue.
func fatalProjectionError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrStaleGeneration)
}

func canRetainCachedProjection(err error) bool {
	return !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrStaleGeneration) && !errors.Is(err, ErrInvalid)
}
