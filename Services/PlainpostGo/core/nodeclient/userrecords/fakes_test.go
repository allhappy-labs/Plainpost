package userrecords

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
)

// fakeServer is FakeNodeUserRecordServer: the Node's user-record semantics in memory: one revision per write, last
// arrival wins, operation IDs replay, a cursor ahead is stale.
type fakeServer struct {
	mu          sync.Mutex
	records     map[string]wire.UserRecord // kind|recordID
	operations  map[string]wire.UserRecordResult
	head        uint64
	unsupported bool
	fromStart   int // Changes calls since 0
	pulls       int // every Changes call
	// sentScopes and sentOptions are what each Changes and each write named: the sync sends today's requests.
	sentScopes  []string
	sentOptions []wire.UserRecordWriteOptions
	// generation, when set, is the restore generation every page carries (a Node that answers
	// user_record_generation.v1, issue #84); nil is a Node that sends none.
	generation *uint64
}

// backup is a copy of the server's records and head, to restore later.
type backup struct {
	records    map[string]wire.UserRecord
	operations map[string]wire.UserRecordResult
	head       uint64
}

func (s *fakeServer) sendGeneration(generation uint64) {
	s.mu.Lock()
	s.generation = &generation
	s.mu.Unlock()
}

func (s *fakeServer) takeBackup() backup {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := backup{records: map[string]wire.UserRecord{}, operations: map[string]wire.UserRecordResult{}, head: s.head}
	for k, v := range s.records {
		b.records[k] = v
	}
	for k, v := range s.operations {
		b.operations[k] = v
	}
	return b
}

// restore puts the server back to b, as the Node's restore of an older backup does, under a new generation when it
// sends one.
func (s *fakeServer) restore(b backup) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records, s.operations, s.head = map[string]wire.UserRecord{}, map[string]wire.UserRecordResult{}, b.head
	for k, v := range b.records {
		s.records[k] = v
	}
	for k, v := range b.operations {
		s.operations[k] = v
	}
	if s.generation != nil {
		next := *s.generation + 1
		s.generation = &next
	}
}

func newFakeServer() *fakeServer {
	return &fakeServer{records: map[string]wire.UserRecord{}, operations: map[string]wire.UserRecordResult{}}
}

func (s *fakeServer) setUnsupported(v bool) { s.mu.Lock(); s.unsupported = v; s.mu.Unlock() }

// restoreToEmpty simulates a restore from an older backup.
func (s *fakeServer) restoreToEmpty() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records, s.operations, s.head = map[string]wire.UserRecord{}, map[string]wire.UserRecordResult{}, 0
}

func (s *fakeServer) pullsFromStart() int { s.mu.Lock(); defer s.mu.Unlock(); return s.fromStart }

func (s *fakeServer) pullCount() int { s.mu.Lock(); defer s.mu.Unlock(); return s.pulls }

func (s *fakeServer) Head() uint64 { s.mu.Lock(); defer s.mu.Unlock(); return s.head }

func (s *fakeServer) record(kind, id string) (wire.UserRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[kind+"|"+id]
	return r, ok
}

func (s *fakeServer) Changes(_ context.Context, scope string, since uint64, limit int) (wire.UserRecordChanges, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sentScopes = append(s.sentScopes, scope)
	if s.unsupported {
		return wire.UserRecordChanges{}, ErrUnsupported
	}
	if since > s.head {
		return wire.UserRecordChanges{}, ErrStaleCursor
	}
	s.pulls++
	if since == 0 {
		s.fromStart++
	}
	var newer []wire.UserRecord
	for _, r := range s.records {
		if r.Revision > since {
			newer = append(newer, r)
		}
	}
	sort.Slice(newer, func(i, j int) bool { return newer[i].Revision < newer[j].Revision })
	more := len(newer) > limit
	if more {
		newer = newer[:limit]
	}
	revision := s.head
	if more {
		revision = newer[len(newer)-1].Revision
	}
	page := wire.UserRecordChanges{Records: newer, Revision: revision, More: more}
	if s.generation != nil {
		generation := *s.generation
		page.Generation = &generation
	}
	return page, nil
}

func (s *fakeServer) Put(_ context.Context, kind, recordID, operationID string, payload []byte, options wire.UserRecordWriteOptions) (wire.UserRecordResult, error) {
	return s.write(kind, recordID, operationID, payload, options)
}

func (s *fakeServer) Delete(_ context.Context, kind, recordID, operationID string, options wire.UserRecordWriteOptions) (wire.UserRecordResult, error) {
	return s.write(kind, recordID, operationID, nil, options)
}

// putAsOther is another device's put, as today's devices send it.
func (s *fakeServer) putAsOther(ctx context.Context, kind, recordID, operationID string, payload []byte) (wire.UserRecordResult, error) {
	return s.Put(ctx, kind, recordID, operationID, payload, wire.UserRecordWriteOptions{})
}

// sent is every scope and option the server was sent.
func (s *fakeServer) sent() ([]string, []wire.UserRecordWriteOptions) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sentScopes...), append([]wire.UserRecordWriteOptions(nil), s.sentOptions...)
}

func (s *fakeServer) write(kind, recordID, operationID string, payload []byte, options wire.UserRecordWriteOptions) (wire.UserRecordResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sentOptions = append(s.sentOptions, options)
	if s.unsupported {
		return wire.UserRecordResult{}, ErrUnsupported
	}
	if replay, ok := s.operations[operationID]; ok {
		return replay, nil
	}
	if len(payload) > wire.MaxUserRecordPayloadBytes {
		return wire.UserRecordResult{}, ErrRefused
	}
	s.head++
	s.records[kind+"|"+recordID] = wire.UserRecord{Kind: kind, RecordID: recordID, Revision: s.head, Payload: payload, Deleted: payload == nil}
	result := wire.UserRecordResult{Kind: kind, RecordID: recordID, Revision: s.head, Deleted: payload == nil}
	s.operations[operationID] = result
	return result, nil
}

// memoryConsumer is InMemoryNodeUserRecordConsumer.
type memoryConsumer struct {
	kind string

	mu             sync.Mutex
	local          map[string][]byte
	pending        []Change
	applied        [][]Record
	initialUploads int
	resets         int
	failReset      bool
	failApply      bool
	inactive       bool
	operations     int
}

func newConsumer(kind string, local map[string][]byte) *memoryConsumer {
	if local == nil {
		local = map[string][]byte{}
	}
	return &memoryConsumer{kind: kind, local: local}
}

func (c *memoryConsumer) Kind() string { return c.kind }

func (c *memoryConsumer) Active(context.Context) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.inactive
}

func (c *memoryConsumer) set(f func(c *memoryConsumer)) { c.mu.Lock(); f(c); c.mu.Unlock() }

// editSequence numbers local edits so each gets its own operation ID.
var editSequence atomic.Int64

// edit is a local edit: stored now, pushed on the next sync.
func (c *memoryConsumer) edit(recordID string, payload []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if payload != nil {
		c.local[recordID] = payload
	} else {
		delete(c.local, recordID)
	}
	c.operations++
	// One ID per edit across every consumer in the process: a clock reading isn't one (macOS's ticks in
	// microseconds, so two devices' edits shared an ID and the Node replayed the first for the second).
	c.pending = append(c.pending, Change{OperationID: fmt.Sprintf("%s-op-%d", c.kind, editSequence.Add(1)), RecordID: recordID, Payload: payload})
}

func (c *memoryConsumer) Local() map[string][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string][]byte{}
	for k, v := range c.local {
		out[k] = v
	}
	return out
}

func (c *memoryConsumer) counts() (uploads, resets int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.initialUploads, c.resets
}

func (c *memoryConsumer) PendingChanges(context.Context) ([]Change, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Change{}, c.pending...), nil
}

func (c *memoryConsumer) Acknowledge(_ context.Context, operationIDs []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	done := map[string]bool{}
	for _, id := range operationIDs {
		done[id] = true
	}
	kept := c.pending[:0]
	for _, change := range c.pending {
		if !done[change.OperationID] {
			kept = append(kept, change)
		}
	}
	c.pending = kept
	return nil
}

func (c *memoryConsumer) ApplyRemote(_ context.Context, records []Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failApply {
		return errors.New("store failed")
	}
	c.applied = append(c.applied, records)
	unacknowledged := map[string]bool{}
	for _, change := range c.pending {
		unacknowledged[change.RecordID] = true
	}
	for _, r := range records {
		if unacknowledged[r.RecordID] {
			continue
		}
		if r.Deleted {
			delete(c.local, r.RecordID)
		} else {
			c.local[r.RecordID] = r.Payload
		}
	}
	return nil
}

func (c *memoryConsumer) InitialUpload(context.Context) ([]Change, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initialUploads++
	ids := make([]string, 0, len(c.local))
	for id := range c.local {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]Change, len(ids))
	for i, id := range ids {
		out[i] = Change{OperationID: fmt.Sprintf("initial-%s-%d", id, c.initialUploads), RecordID: id, Payload: c.local[id]}
	}
	return out, nil
}

func (c *memoryConsumer) ResetForNewNode(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failReset {
		return errors.New("reset failed")
	}
	c.resets++
	return nil
}

// manualClock is a nodeclient.Clock that moves only when told.
type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *manualClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

func (c *manualClock) NewTimer(time.Duration) nodeclient.Timer { panic("not used") }

func (c *manualClock) advance(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }
