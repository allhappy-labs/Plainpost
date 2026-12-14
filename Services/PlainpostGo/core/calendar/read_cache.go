package calendar

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// VersionedStore is a Store that can say when nothing it holds has changed (G5, phase 7 plan "Performance gates"):
// ReadVersion moves on every write that can change a window read's answer (resources, collections, connections,
// operations, links). ok is false where the store can't know, as on a reader whose writer is another process.
type VersionedStore interface {
	ReadVersion() (version uint64, ok bool)
}

// ReceiptStore is a Store that reads many operations' receipts at once (G5: CalendarReceipts with 200 IDs). An ID
// missing from the answer is read with Operation (an alias, or unknown).
type ReceiptStore interface {
	OperationReceipts(ctx context.Context, account identity.AccountID, ids []string) (map[string]OperationRecord, error)
}

// maxCachedReadEvents bounds the read cache: past it the cache starts over.
const maxCachedReadEvents = 50_000

type readKey struct {
	account    identity.AccountID
	connection ConnectionID
	generation uint64
	calendar   CalendarID
	start, end int64
	timezone   string
}

type readEntry struct {
	events []Event
	at     time.Time
	issues int
}

// readCache keeps each collection's window answer (readCollection's) at one store version. The apps read the same
// window again on every calendarChanged and redraw; while the store is unchanged the answer is the same, so it's
// not read, projected, sorted and published again.
type readCache struct {
	mu      sync.Mutex
	version uint64
	entries map[readKey]readEntry
	events  int
}

func newReadKey(a identity.AccountID, conn Connection, col Collection, w Window) readKey {
	return readKey{account: a, connection: conn.ID, generation: conn.Generation, calendar: col.ID,
		start: w.Start.UnixNano(), end: w.End.UnixNano(), timezone: w.Timezone}
}

func (c *readCache) get(version uint64, key readKey) (readEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version != version {
		return readEntry{}, false
	}
	entry, ok := c.entries[key]
	if !ok {
		return readEntry{}, false
	}
	entry.events = slices.Clone(entry.events)
	return entry, true
}

func (c *readCache) put(version uint64, key readKey, entry readEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version != version || c.entries == nil || c.events+len(entry.events) > maxCachedReadEvents {
		c.version, c.entries, c.events = version, map[readKey]readEntry{}, 0
	}
	if len(entry.events) > maxCachedReadEvents {
		return
	}
	if old, ok := c.entries[key]; ok {
		c.events -= len(old.events)
	}
	entry.events = slices.Clone(entry.events)
	c.entries[key] = entry
	c.events += len(entry.events)
}
