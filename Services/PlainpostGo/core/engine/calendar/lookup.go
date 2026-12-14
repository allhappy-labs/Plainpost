package calendar

import (
	"context"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/assembly"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The window projector asks, for every stored resource, which connection and collection it belongs to (the edit
// policy reads them). On the Node that is two queries per resource; on the device a window read of a few thousand
// events would spend most of its time preparing them (G6). The device answers them from a short-lived cache: one
// lookup per calendar per read. It is a cache of the store's rows for lookupTTL of wall time (a performance bound,
// never a decision), and every setup, disconnect, switch and attach clears it.

const lookupTTL = time.Second

type lookupKey struct {
	account    identity.AccountID
	connection calendar.ConnectionID
	calendar   calendar.CalendarID
}

type lookupEntry struct {
	conn calendar.Connection
	col  calendar.Collection
	err  error
	at   time.Time
}

type resourceLookups struct {
	mu      sync.Mutex
	entries map[lookupKey]lookupEntry
}

func (l *resourceLookups) clear() {
	l.mu.Lock()
	l.entries = nil
	l.mu.Unlock()
}

// lookup is assembly.StoreLookup through the cache.
func (l *resourceLookups) lookup(store calendar.Store) assembly.ResourceLookup {
	read := assembly.StoreLookup(store)
	return func(ctx context.Context, r calendar.Resource) (calendar.Connection, calendar.Collection, error) {
		key := lookupKey{r.Account, r.Connection, r.Calendar}
		now := time.Now()
		l.mu.Lock()
		entry, ok := l.entries[key]
		l.mu.Unlock()
		if ok && now.Sub(entry.at) < lookupTTL && now.After(entry.at.Add(-time.Second)) {
			return entry.conn, entry.col, entry.err
		}
		conn, col, err := read(ctx, r)
		if ctx.Err() != nil {
			return conn, col, err
		}
		l.mu.Lock()
		if l.entries == nil {
			l.entries = map[lookupKey]lookupEntry{}
		}
		l.entries[key] = lookupEntry{conn: conn, col: col, err: err, at: now}
		l.mu.Unlock()
		return conn, col, err
	}
}

// The projector's answers are memoized too: a resource's events in a window depend only on its bytes (its
// revision), the window, and its connection's and collection's policy fields, so a refresh that changed nothing
// projects nothing again. At most maxProjections answers are kept; past that the memo starts over.
const maxProjections = 30000

type projectionKey struct {
	lookupKey
	providerID, revision string
	deleted              bool
	size                 int
	window               string
	generation           uint64
	attendee             string
	writable, scheduling bool
	collection           string
}

type projectionMemo struct {
	mu      sync.Mutex
	entries map[projectionKey][]calendar.Event
}

func (m *projectionMemo) clear() {
	m.mu.Lock()
	m.entries = nil
	m.mu.Unlock()
}

// projector is the device's window projector: assembly.NewProjectorWith over the cached lookup, memoized.
func (e *Engine) projector(store calendar.Store) calendar.ProjectResource {
	lookup := e.lookups.lookup(store)
	project := assembly.NewProjectorWithPolicies(lookup, &e.policies)
	memo := &e.projections
	return func(ctx context.Context, r calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
		conn, col, err := lookup(ctx, r)
		if err != nil {
			return nil, err
		}
		key := projectionKey{lookupKey: lookupKey{r.Account, r.Connection, r.Calendar}, providerID: r.ProviderID, revision: r.Revision, deleted: r.Deleted,
			size: len(r.Data), window: windowKey(w), generation: conn.Generation, attendee: conn.AttendeeAddress, writable: col.Writable,
			scheduling: col.Scheduling, collection: col.ProviderID}
		memo.mu.Lock()
		cached, ok := memo.entries[key]
		memo.mu.Unlock()
		if ok {
			return append([]calendar.Event(nil), cached...), nil
		}
		events, err := project(ctx, r, w)
		if err != nil {
			return events, err
		}
		memo.mu.Lock()
		if memo.entries == nil || len(memo.entries) >= maxProjections {
			memo.entries = map[projectionKey][]calendar.Event{}
		}
		memo.entries[key] = append([]calendar.Event(nil), events...)
		memo.mu.Unlock()
		return events, nil
	}
}
