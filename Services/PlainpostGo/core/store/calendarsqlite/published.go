package calendarsqlite

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/allhappy-labs/plainpost/services/core/store"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The read-time publication's memo (G5, phase 7 plan "Performance gates"). Every window read re-publishes the
// events it projected (calendar.Coordinator.readCollection: PublishProjection without a batch), so CalendarEvent
// finds an event the window showed. Published unchanged, that was a write transaction of one SELECT and one upsert
// per event on every read: 80 % of a 2,000-event month's call. The memo remembers what the last extending
// publication of a calendar wrote; while no other write transaction has finished since (writes), the store is as
// that publication left it, so publishing a subset of the same events, at the same generation and checkpoint,
// would change nothing and is skipped. Any other write, including a batch publication, a disconnect or an erasure,
// moves writes on and the next publication goes to the store again.

type publishedKey struct {
	account    identity.AccountID
	connection calendar.ConnectionID
	calendar   calendar.CalendarID
}

type publishedState struct {
	writes     uint64 // the store's write count when the publication that recorded this finished
	generation uint64
	checkpoint string
	events     map[calendar.EventID]calendar.Event
}

type publishedMemo struct {
	writes atomic.Uint64 // write transactions finished (committed or not) on this store, but extending publications
	mu     sync.Mutex
	states map[publishedKey]publishedState
}

// unchanged: every event is already published, as it is, by the memo's publication, and nothing wrote since.
func (m *publishedMemo) unchanged(key publishedKey, generation uint64, checkpoint string, events []calendar.Event) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	state, ok := m.states[key]
	if !ok || state.writes != m.writes.Load() || state.generation != generation || state.checkpoint != checkpoint {
		return false
	}
	for _, event := range events {
		if published, ok := state.events[event.ID]; !ok || published != event {
			return false
		}
	}
	return true
}

// record notes an extending publication begun when the write count was before and finished when it was after. Only
// when no other write finished in between is the store known to hold the earlier state plus these events.
func (m *publishedMemo) record(key publishedKey, before, after uint64, generation uint64, checkpoint string, events []calendar.Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.states == nil {
		m.states = map[publishedKey]publishedState{}
	}
	if after != before {
		delete(m.states, key)
		return
	}
	state, ok := m.states[key]
	if !ok || state.writes != before || state.generation != generation || state.checkpoint != checkpoint {
		state = publishedState{generation: generation, checkpoint: checkpoint, events: make(map[calendar.EventID]calendar.Event, len(events))}
	}
	state.writes = after
	for _, event := range events {
		state.events[event.ID] = event
	}
	m.states[key] = state
}

// ReadVersion is calendar.VersionedStore's. The writer's is its count of write transactions, which an extending
// publication doesn't move (it changes no window answer). A reader's is SQLite's data_version on a connection it keeps
// for that: it changes whenever another connection, the writer's in another process included, commits.
func (d *DB) ReadVersion() (uint64, bool) {
	if d.role == store.Writer {
		return d.published.writes.Load(), true
	}
	return d.readerVersion()
}

// readerVersion reads data_version on the reader's version connection, opening it on first use. Any failure answers
// no version, so nothing is cached.
func (d *DB) readerVersion() (uint64, bool) {
	d.versionMu.Lock()
	defer d.versionMu.Unlock()
	if d.versionClosed {
		return 0, false
	}
	ctx := context.Background()
	if d.versionConn == nil {
		conn, err := d.db.Conn(ctx)
		if err != nil {
			return 0, false
		}
		d.versionConn = conn
	}
	var version uint64
	if err := d.versionConn.QueryRowContext(ctx, "PRAGMA data_version").Scan(&version); err != nil {
		_ = d.versionConn.Close()
		d.versionConn = nil
		return 0, false
	}
	return version, true
}

// closeVersion gives the version connection back before the pool closes; no version is read after.
func (d *DB) closeVersion() {
	d.versionMu.Lock()
	defer d.versionMu.Unlock()
	d.versionClosed = true
	if d.versionConn != nil {
		_ = d.versionConn.Close()
		d.versionConn = nil
	}
}
