package acceptance

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/assembly"
	"github.com/allhappy-labs/plainpost/services/core/calendar/nodecache"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// fakeCalendarStore is the Node's calendar store for CalendarNodeClient: an in-memory calendar.Store and SetupStore
// that answers the reads the routes make (connections, collections, resources and checkpoints for the window, an
// event, an operation) over seeded rows. The writes the Node would make (sync, setup, commands) aren't reached: this
// Node has no provider network and no delivery owners, so it admits no new work. Packages outside the core never
// link the device's SQLite store (internal/boundary).
type fakeCalendarStore struct {
	calendar.Store
	calendar.SetupStore

	mu          sync.Mutex
	connections []calendar.Connection
	collections []calendar.Collection
	resources   map[calendar.CalendarID][]calendar.Resource
	checkpoints map[calendar.CalendarID]string
	refreshed   time.Time
	operations  map[string]calendar.OperationRecord
}

func newFakeCalendarStore() *fakeCalendarStore {
	return &fakeCalendarStore{resources: map[calendar.CalendarID][]calendar.Resource{}, checkpoints: map[calendar.CalendarID]string{},
		operations: map[string]calendar.OperationRecord{}, refreshed: time.Now().UTC()}
}

func (s *fakeCalendarStore) put(connection calendar.Connection, collection calendar.Collection, checkpoint string, resources []calendar.Resource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connections, s.collections = []calendar.Connection{connection}, []calendar.Collection{collection}
	s.resources[collection.ID] = resources
	s.checkpoints[collection.ID] = checkpoint
	s.refreshed = time.Now().UTC()
}

func (s *fakeCalendarStore) Connections(_ context.Context, a identity.AccountID) ([]calendar.Connection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []calendar.Connection
	for _, c := range s.connections {
		if c.Account == a {
			out = append(out, c)
		}
	}
	return out, nil
}

func (s *fakeCalendarStore) Collections(_ context.Context, _ identity.AccountID, ids []calendar.CalendarID) ([]calendar.Collection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []calendar.Collection
	for _, c := range s.collections {
		if len(ids) == 0 {
			out = append(out, c)
			continue
		}
		for _, id := range ids {
			if c.ID == id {
				out = append(out, c)
			}
		}
	}
	return out, nil
}

func (s *fakeCalendarStore) Checkpoint(_ context.Context, _ identity.AccountID, id calendar.CalendarID) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkpoints[id], nil
}

func (s *fakeCalendarStore) RefreshedAt(context.Context, identity.AccountID, calendar.CalendarID) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refreshed, nil
}

func (s *fakeCalendarStore) Resources(_ context.Context, _ identity.AccountID, ids []calendar.CalendarID) ([]calendar.Resource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []calendar.Resource
	for _, id := range ids {
		out = append(out, s.resources[id]...)
	}
	return out, nil
}

func (s *fakeCalendarStore) Operation(_ context.Context, a identity.AccountID, id string) (calendar.OperationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op, ok := s.operations[id]
	if !ok || op.Account != a {
		return calendar.OperationRecord{}, calendar.ErrNotFound
	}
	return op, nil
}

// CalendarEvent projects the resources (the device store answers from its projection; this one projects on read).
func (s *fakeCalendarStore) CalendarEvent(ctx context.Context, a identity.AccountID, id calendar.EventID) (calendar.Event, error) {
	project := assembly.NewProjector(s)
	// The seeded events are all on 14 September 2026; a projection window is at most 31 days.
	wide := calendar.Window{Start: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), Timezone: "UTC"}
	s.mu.Lock()
	var all []calendar.Resource
	for _, list := range s.resources {
		all = append(all, list...)
	}
	s.mu.Unlock()
	for _, r := range all {
		events, err := project(ctx, r, wide)
		if err != nil {
			continue
		}
		for _, e := range events {
			if e.ID == id && e.Key.Account == a {
				return e, nil
			}
		}
	}
	return calendar.Event{}, calendar.ErrNotFound
}

// memoryNodeCache is core/calendar/nodeclient's Store in memory (the device keeps it in core-calendar.sqlite).
type memoryNodeCache struct {
	mu          sync.Mutex
	state       map[string]nodecache.State
	windows     map[string]nodecache.Window
	events      map[string]nodecache.Event
	invitations map[string]nodecache.Invitations
	intents     map[string]nodecache.Intent
}

func newMemoryNodeCache() *memoryNodeCache {
	return &memoryNodeCache{state: map[string]nodecache.State{}, windows: map[string]nodecache.Window{}, events: map[string]nodecache.Event{},
		invitations: map[string]nodecache.Invitations{}, intents: map[string]nodecache.Intent{}}
}

func (m *memoryNodeCache) NodeState(_ context.Context, account string) (nodecache.State, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.state[account]
	return s, ok, nil
}

func (m *memoryNodeCache) PutNodeCapabilities(_ context.Context, account string, body []byte, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.state[account]
	s.Capabilities, s.CapabilitiesAt = body, at
	m.state[account] = s
	return nil
}

func (m *memoryNodeCache) PutNodeConnections(_ context.Context, account string, body []byte, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.state[account]
	s.Connections, s.ConnectionsAt = body, at
	m.state[account] = s
	return nil
}

func (m *memoryNodeCache) PutNodeWindow(_ context.Context, account string, w nodecache.Window) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.windows[account+"\x00"+w.Key] = w
	for _, e := range w.Events {
		m.events[account+"\x00"+e.ID] = e
	}
	return nil
}

func (m *memoryNodeCache) NodeWindow(_ context.Context, account, key string) (nodecache.Window, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.windows[account+"\x00"+key]
	return w, ok, nil
}

func (m *memoryNodeCache) NodeWindowKeys(_ context.Context, account string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []string
	for key, w := range m.windows {
		if len(key) > len(account) && key[:len(account)] == account {
			keys = append(keys, w.Key)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

func (m *memoryNodeCache) PutNodeEvent(_ context.Context, account string, e nodecache.Event, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events[account+"\x00"+e.ID] = e
	return nil
}

func (m *memoryNodeCache) NodeEvent(_ context.Context, account, id string) ([]byte, time.Time, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.events[account+"\x00"+id]
	return e.Body, time.Time{}, ok, nil
}

func (m *memoryNodeCache) PutNodeInvitations(_ context.Context, account string, byMessage map[string][]byte, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, body := range byMessage {
		m.invitations[account+"\x00"+id] = nodecache.Invitations{Body: body, FetchedAt: at}
	}
	return nil
}

func (m *memoryNodeCache) NodeInvitations(_ context.Context, account string, ids []string) (map[string]nodecache.Invitations, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]nodecache.Invitations{}
	for _, id := range ids {
		if entry, ok := m.invitations[account+"\x00"+id]; ok {
			out[id] = entry
		}
	}
	return out, nil
}

func (m *memoryNodeCache) ForgetNodeInvitations(context.Context, string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.invitations = map[string]nodecache.Invitations{}
	return nil
}

func (m *memoryNodeCache) AddNodeIntent(_ context.Context, intent nodecache.Intent) (nodecache.Intent, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := intent.Account + "\x00" + intent.OperationID
	if existing, ok := m.intents[key]; ok {
		return existing, true, nil
	}
	m.intents[key] = intent
	return intent, false, nil
}

func (m *memoryNodeCache) UpdateNodeIntent(_ context.Context, intent nodecache.Intent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.intents[intent.Account+"\x00"+intent.OperationID] = intent
	return nil
}

func (m *memoryNodeCache) DeleteNodeIntent(_ context.Context, account, operation string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.intents, account+"\x00"+operation)
	return nil
}

func (m *memoryNodeCache) NodeIntents(_ context.Context, account string, ops []string) (map[string]nodecache.Intent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]nodecache.Intent{}
	for _, op := range ops {
		if intent, ok := m.intents[account+"\x00"+op]; ok {
			out[op] = intent
		}
	}
	return out, nil
}

func (m *memoryNodeCache) DueNodeIntents(_ context.Context, now time.Time, limit int) ([]nodecache.Intent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []nodecache.Intent
	for _, intent := range m.intents {
		if !intent.NextCheck.IsZero() && !intent.NextCheck.After(now) {
			out = append(out, intent)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NextCheck.Before(out[j].NextCheck) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *memoryNodeCache) NextNodeIntentCheck(context.Context) (time.Time, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var next time.Time
	for _, intent := range m.intents {
		if !intent.NextCheck.IsZero() && (next.IsZero() || intent.NextCheck.Before(next)) {
			next = intent.NextCheck
		}
	}
	return next, !next.IsZero(), nil
}

func (m *memoryNodeCache) TrimNodeIntents(context.Context, time.Time) (int64, error) { return 0, nil }

// PublishProjection is the read's projection cache, which this store doesn't keep (it projects on every read).
func (s *fakeCalendarStore) PublishProjection(context.Context, identity.AccountID, calendar.ConnectionID, uint64, calendar.CalendarID, string, *calendar.Batch, time.Time, []calendar.Event) error {
	return nil
}
