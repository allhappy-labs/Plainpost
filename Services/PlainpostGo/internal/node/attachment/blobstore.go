package attachment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"sync"
	"time"
)

// memoryBlobStore is a deterministic ciphertext-only BlobStore adapter used
// by repository tests. It deliberately shares the exact opaque contract with
// filesystem/S3 adapters; it is not part of the caller-facing interface.
type memoryBlobStore struct {
	mu      sync.Mutex
	stages  map[StageID]*memoryStage
	objects map[BlobKey]memoryObject
	entries map[[16]byte]ManagedEntry
	now     func() time.Time
}

type memoryObject struct {
	stored  StoredObject
	data    []byte
	created time.Time
}

type memoryStage struct {
	store     *memoryBlobStore
	id        StageID
	limit     StageLimit
	data      []byte
	sealed    bool
	aborted   bool
	info      StageInfo
	committed *StoredObject
	created   time.Time
}

func newMemoryBlobStore() *memoryBlobStore {
	return &memoryBlobStore{
		stages:  make(map[StageID]*memoryStage),
		objects: make(map[BlobKey]memoryObject),
		entries: make(map[[16]byte]ManagedEntry),
		now:     func() time.Time { return time.Now().UTC() },
	}
}

func (s *memoryBlobStore) Begin(ctx context.Context, limit StageLimit) (BlobStage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit.bytes == 0 || limit.bytes > maxCiphertextBytes {
		return nil, ErrInvalid
	}
	id, err := newStageID()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, found := s.stages[id]; found {
		return nil, ErrUnavailable
	}
	stage := &memoryStage{store: s, id: id, limit: limit, created: s.now()}
	s.stages[id] = stage
	return stage, nil
}

func (s *memoryBlobStore) Resume(ctx context.Context, id StageID) (BlobStage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stage, found := s.stages[id]
	if !found || stage.aborted {
		return nil, ErrNotFound
	}
	if !stage.sealed {
		return nil, ErrConflict
	}
	return stage, nil
}

func (s *memoryBlobStore) Open(ctx context.Context, object StoredObject) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	stored, found := s.objects[object.key]
	s.mu.Unlock()
	if !found {
		return nil, ErrNotFound
	}
	if !sameStoredObject(stored.stored, object) {
		return nil, ErrConflict
	}
	return &contextReadCloser{ctx: ctx, reader: bytes.NewReader(append([]byte(nil), stored.data...))}, nil
}

func (s *memoryBlobStore) Check(ctx context.Context, object StoredObject) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, found := s.objects[object.key]
	if !found {
		return ObjectInfo{}, ErrNotFound
	}
	if !sameStoredObject(stored.stored, object) {
		return ObjectInfo{}, ErrConflict
	}
	return ObjectInfo{object: stored.stored, createdAt: stored.created}, nil
}

func (s *memoryBlobStore) Delete(ctx context.Context, object StoredObject) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, found := s.objects[object.key]
	if !found {
		return nil
	}
	if !sameStoredObject(stored.stored, object) {
		return ErrConflict
	}
	wipeBytes(stored.data)
	delete(s.objects, object.key)
	return nil
}

func (s *memoryBlobStore) VisitManaged(ctx context.Context, visit func(ManagedEntry) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if visit == nil {
		return ErrInvalid
	}
	s.mu.Lock()
	entries := make([]ManagedEntry, 0, len(s.stages)+len(s.objects))
	for _, stage := range s.stages {
		if stage.committed != nil || stage.aborted {
			continue
		}
		receipt, err := newManagedReceipt()
		if err != nil {
			s.mu.Unlock()
			return err
		}
		entry := ManagedEntry{kind: managedStage, id: stage.id, createdAt: stage.created, receipt: receipt}
		s.entries[receipt] = entry
		entries = append(entries, entry)
	}
	for _, object := range s.objects {
		entries = append(entries, ManagedEntry{kind: managedObject, obj: object.stored, createdAt: object.created})
	}
	s.mu.Unlock()
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(entry); err != nil {
			return err
		}
	}
	return nil
}

func (*memoryBlobStore) managedScanScope() [32]byte {
	return managedScannerScope("memory")
}

func (s *memoryBlobStore) visitManagedPage(ctx context.Context, after []byte, limit uint64, visit func(ManagedEntry) error) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || visit == nil || limit == 0 || limit > attachmentReconcileBatch || !validManagedEntryCursorOrEmpty(after) {
		return nil, ErrInvalid
	}
	s.mu.Lock()
	entries := make([]ManagedEntry, 0, len(s.stages)+len(s.objects))
	for _, stage := range s.stages {
		if stage.committed != nil || stage.aborted {
			continue
		}
		receipt, err := newManagedReceipt()
		if err != nil {
			s.mu.Unlock()
			return nil, err
		}
		entry := ManagedEntry{kind: managedStage, id: stage.id, createdAt: stage.created, receipt: receipt}
		s.entries[receipt] = entry
		entries = append(entries, entry)
	}
	for _, object := range s.objects {
		entries = append(entries, ManagedEntry{kind: managedObject, obj: object.stored, createdAt: object.created})
	}
	s.mu.Unlock()
	if err := sortManagedEntries(entries); err != nil {
		return nil, err
	}
	selected := make([]ManagedEntry, 0, limit)
	more := false
	for _, entry := range entries {
		cursor, cursorErr := managedEntryCursor(entry)
		if cursorErr != nil {
			return nil, cursorErr
		}
		if len(after) != 0 && bytes.Compare(cursor, after) <= 0 {
			continue
		}
		if uint64(len(selected)) == limit {
			more = true
			break
		}
		selected = append(selected, entry)
	}
	for _, entry := range selected {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := visit(entry); err != nil {
			return nil, err
		}
	}
	if len(selected) == 0 || !more {
		return nil, nil
	}
	next, err := managedEntryCursor(selected[len(selected)-1])
	if err != nil {
		return nil, err
	}
	return next, nil
}

func validManagedEntryCursorOrEmpty(cursor []byte) bool {
	return len(cursor) == 0 || validManagedEntryCursor(cursor)
}

// DeleteNamespace deletes everything the memory store holds; the store has
// no namespace of its own, so any tenant namespace names it.
func (s *memoryBlobStore) DeleteNamespace(ctx context.Context, ns Namespace) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !ns.valid || ns.installation() {
		return ErrInvalid
	}
	return deleteManagedEntries(ctx, s)
}

func (s *memoryBlobStore) Discard(ctx context.Context, entry ManagedEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if entry.kind != managedStage || entry.receipt == ([16]byte{}) {
		return ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	issued, found := s.entries[entry.receipt]
	if !found || !sameManagedEntry(issued, entry) {
		return ErrInvalid
	}
	stage, found := s.stages[entry.id]
	if !found || stage.aborted || stage.committed != nil {
		return ErrConflict
	}
	stage.aborted = true
	wipeBytes(stage.data)
	stage.data = nil
	delete(s.stages, entry.id)
	delete(s.entries, entry.receipt)
	return nil
}

func (s *memoryStage) ID() StageID { return s.id }

func (s *memoryStage) Write(value []byte) (int, error) {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if s.aborted || s.committed != nil {
		return 0, ErrConflict
	}
	if s.sealed {
		return 0, ErrConflict
	}
	if uint64(len(value)) > s.limit.bytes-uint64(len(s.data)) {
		return 0, ErrInvalid
	}
	s.data = append(s.data, value...)
	return len(value), nil
}

func (s *memoryStage) Seal(ctx context.Context) (StageInfo, error) {
	if err := ctx.Err(); err != nil {
		return StageInfo{}, err
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if s.aborted {
		return StageInfo{}, ErrNotFound
	}
	if s.sealed {
		return s.info, nil
	}
	digest := sha256.Sum256(s.data)
	s.info = StageInfo{ciphertextSize: uint64(len(s.data)), ciphertextDigest: digest}
	s.sealed = true
	return s.info, nil
}

func (s *memoryStage) Commit(ctx context.Context, key BlobKey) (StoredObject, error) {
	if err := ctx.Err(); err != nil {
		return StoredObject{}, err
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if s.aborted {
		return StoredObject{}, ErrNotFound
	}
	if !s.sealed {
		return StoredObject{}, ErrConflict
	}
	if s.committed != nil {
		if s.committed.key == key {
			return *s.committed, nil
		}
		return StoredObject{}, ErrConflict
	}
	if _, found := s.store.objects[key]; found {
		return StoredObject{}, ErrConflict
	}
	object, err := newStoredObject(key, "", s.info.ciphertextSize)
	if err != nil {
		return StoredObject{}, err
	}
	s.store.objects[key] = memoryObject{stored: object, data: append([]byte(nil), s.data...), created: s.store.now()}
	s.committed = &object
	return object, nil
}

func (s *memoryStage) Abort(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if s.committed != nil {
		return ErrConflict
	}
	if s.aborted {
		return nil
	}
	s.aborted = true
	wipeBytes(s.data)
	s.data = nil
	delete(s.store.stages, s.id)
	return nil
}

type contextReadCloser struct {
	ctx    context.Context
	reader *bytes.Reader
	closed bool
}

func (r *contextReadCloser) Read(value []byte) (int, error) {
	if r.closed {
		return 0, ErrClosed
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(value)
}

func (r *contextReadCloser) Close() error {
	r.closed = true
	return nil
}

func sameStoredObject(left, right StoredObject) bool {
	return left.key == right.key && left.version == right.version && left.ciphertextSize == right.ciphertextSize
}

func sameManagedEntry(left, right ManagedEntry) bool {
	return left.kind == right.kind && left.id == right.id && left.blob == right.blob && sameStoredObject(left.obj, right.obj) && left.createdAt.Equal(right.createdAt) && left.receipt == right.receipt
}

var _ BlobStore = (*memoryBlobStore)(nil)
var _ BlobStage = (*memoryStage)(nil)
