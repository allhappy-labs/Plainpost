//go:build darwin || linux

package attachment

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	s3ManagedPrefix       = attachmentObjectStoragePrefix
	s3ProbePrefix         = "plainpost/attachments/probe/v1/"
	s3MultipartThreshold  = uint64(8 << 20)
	s3MultipartPartSize   = uint64(8 << 20)
	s3RequestTimeout      = 2 * time.Minute
	s3CleanupTimeout      = 10 * time.Second
	s3MaxAttempts         = 3
	s3MaximumManagedPages = 10_000
)

// s3BlobStoreConfig is deliberately private.  The public BlobStore seam never
// exposes a bucket, object key, request, credential, SDK type, or upload ID.
// The production constructor in s3_aws.go injects an AWS SDK v2 client that is
// owned by the runtime boundary, not by the attachment policy module.
type s3BlobStoreConfig struct {
	client    s3Client
	bucket    string
	prefix    string
	stageRoot string
	now       func() time.Time
	// jitter returns a delay in [cap/2, cap]. Tests inject deterministic
	// values; production defaults to a cryptographically selected value.
	jitter func(cap time.Duration) time.Duration
}

// s3Client is a deliberately small adapter around AWS SDK v2.  Its request
// and result values are opaque to callers and retain no logging/string method
// that could expose bucket, key, version, upload ID, or ETag values.
type s3Client interface {
	BucketVersioning(context.Context, string) (s3BucketVersioning, error)
	PutObject(context.Context, s3PutRequest) (s3PutResult, error)
	CreateMultipart(context.Context, s3CreateMultipartRequest) (s3CreateMultipartResult, error)
	UploadPart(context.Context, s3UploadPartRequest) (s3UploadPartResult, error)
	CompleteMultipart(context.Context, s3CompleteMultipartRequest) (s3CompleteMultipartResult, error)
	AbortMultipart(context.Context, s3AbortMultipartRequest) error
	HeadObject(context.Context, s3HeadRequest) (s3HeadResult, error)
	GetObject(context.Context, s3GetRequest) (s3GetResult, error)
	DeleteObject(context.Context, s3DeleteRequest) error
	ListObjectVersions(context.Context, s3ListVersionsRequest) (s3ListVersionsResult, error)
	ListMultipartUploads(context.Context, s3ListMultipartRequest) (s3ListMultipartResult, error)
}

type s3BucketVersioning uint8

const (
	s3VersioningUnknown s3BucketVersioning = iota
	s3VersioningEnabled
	s3VersioningSuspended
)

type s3PutRequest struct {
	bucket      string
	key         string
	body        io.Reader
	size        uint64
	checksum    string
	ifNoneMatch bool
}

type s3PutResult struct{ version string }

type s3CreateMultipartRequest struct {
	bucket string
	key    string
}

type s3CreateMultipartResult struct{ uploadID string }

type s3UploadPartRequest struct {
	bucket   string
	key      string
	uploadID string
	number   int32
	body     io.Reader
	size     uint64
	checksum string
}

type s3UploadPartResult struct {
	etag     string
	checksum string
}

type s3CompletedPart struct {
	number   int32
	etag     string
	checksum string
}

type s3CompleteMultipartRequest struct {
	bucket      string
	key         string
	uploadID    string
	parts       []s3CompletedPart
	size        uint64
	ifNoneMatch bool
}

type s3CompleteMultipartResult struct {
	version  string
	checksum string
}

type s3AbortMultipartRequest struct {
	bucket   string
	key      string
	uploadID string
}

type s3HeadRequest struct {
	bucket  string
	key     string
	version string
}

type s3HeadResult struct {
	version  string
	size     uint64
	created  time.Time
	checksum string
}

type s3GetRequest struct {
	bucket  string
	key     string
	version string
}

type s3GetResult struct {
	body    io.ReadCloser
	version string
	size    uint64
}

type s3DeleteRequest struct {
	bucket  string
	key     string
	version string
}

type s3ListVersionsRequest struct {
	bucket      string
	prefix      string
	keyMarker   string
	versionMark string
	limit       int32
}

type s3ObjectVersion struct {
	key          string
	version      string
	size         uint64
	created      time.Time
	deleteMarker bool
}

type s3ListVersionsResult struct {
	values            []s3ObjectVersion
	nextKeyMarker     string
	nextVersionMarker string
	more              bool
}

type s3ListMultipartRequest struct {
	bucket       string
	prefix       string
	keyMarker    string
	uploadIDMark string
	limit        int32
}

type s3MultipartUpload struct {
	key      string
	uploadID string
	created  time.Time
}

type s3ListMultipartResult struct {
	values           []s3MultipartUpload
	nextKeyMarker    string
	nextUploadMarker string
	more             bool
}

type s3FailureKind uint8

const (
	s3FailureUnknown s3FailureKind = iota
	s3FailureNotFound
	s3FailurePrecondition
	s3FailureConditionalConflict
	s3FailureRetryable
	s3FailureCorrupt
	s3FailurePermission
)

// s3Failure holds only a closed category.  It intentionally does not wrap an
// SDK error because an SDK error can contain endpoints, request IDs, signed
// headers, bucket/key names, or provider diagnostics.
type s3Failure struct {
	kind       s3FailureKind
	retryAfter time.Duration
}

func (s3Failure) Error() string { return "s3 operation failed" }

// s3BlobStore composes the descriptor-safe filesystem stage implementation
// with versioned S3 objects.  The local filesystem adapter is used only for
// PPABLOB1 ciphertext stages; it never publishes its own final object.
type s3BlobStore struct {
	mu sync.Mutex

	client    s3Client
	bucket    string
	prefix    string
	namespace Namespace
	stages    *filesystemBlobStore
	now       func() time.Time
	jitter    func(time.Duration) time.Duration
	closed    bool
	active    map[StageID]*s3Stage
	uploads   map[string]StageID
	receipts  map[[16]byte]s3ManagedReceipt
}

// attachmentBackendKind is a private repository/adapter handshake. It does
// not widen BlobStore's frozen public contract or expose S3 configuration.
func (*s3BlobStore) attachmentBackendKind() attachmentBackendKind { return attachmentBackendS3 }

type s3ManagedReceipt struct {
	entry    ManagedEntry
	key      string
	uploadID string
}

// s3Stage keeps the exact sealed filesystem stage alive across retries.  The
// only buffered object bytes are one ciphertext multipart part.
type s3Stage struct {
	mu sync.Mutex

	store            *s3BlobStore
	stage            *filesystemStage
	committing       bool
	committed        *StoredObject
	key              BlobKey
	providerChecksum string
}

func newS3BlobStore(config s3BlobStoreConfig) (*s3BlobStore, error) {
	// The prefix is exactly one namespace's: the installation's frozen
	// prefix or one tenant's. Local stages live in the same namespace below
	// the stage root, so tenants sharing a stage root never list each
	// other's stages.
	namespace, validPrefix := namespaceForPrefix(config.prefix)
	if config.client == nil || !validS3Bucket(config.bucket) || !validPrefix || config.stageRoot == "" {
		return nil, ErrInvalid
	}
	stages, err := newFilesystemBlobStoreInNamespace(config.stageRoot, namespace)
	if err != nil {
		return nil, err
	}
	if config.now == nil {
		config.now = func() time.Time { return time.Now().UTC() }
	}
	if config.jitter == nil {
		config.jitter = defaultS3Jitter
	}
	return &s3BlobStore{
		client: config.client, bucket: config.bucket, prefix: config.prefix, namespace: namespace, stages: stages,
		now: config.now, jitter: config.jitter, active: make(map[StageID]*s3Stage),
		uploads: make(map[string]StageID), receipts: make(map[[16]byte]s3ManagedReceipt),
	}, nil
}

func (s *s3BlobStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	stages := s.stages
	s.mu.Unlock()
	if stages == nil {
		return nil
	}
	return stages.Close()
}

func (s *s3BlobStore) Begin(ctx context.Context, limit StageLimit) (BlobStage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || limit.bytes == 0 || limit.bytes > maxCiphertextBytes {
		return nil, ErrInvalid
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	stages := s.stages
	s.mu.Unlock()
	base, err := stages.Begin(ctx, limit)
	if err != nil {
		return nil, err
	}
	stage, ok := base.(*filesystemStage)
	if !ok {
		_ = base.Abort(context.Background())
		return nil, ErrCorrupt
	}
	wrapped := &s3Stage{store: s, stage: stage}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = stage.Abort(context.Background())
		return nil, ErrClosed
	}
	s.active[stage.ID()] = wrapped
	s.mu.Unlock()
	return wrapped, nil
}

func (s *s3BlobStore) Resume(ctx context.Context, id StageID) (BlobStage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || id == (StageID{}) {
		return nil, ErrInvalid
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	if stage := s.active[id]; stage != nil {
		s.mu.Unlock()
		return stage, nil
	}
	stages := s.stages
	s.mu.Unlock()
	base, err := stages.Resume(ctx, id)
	if err != nil {
		return nil, err
	}
	stage, ok := base.(*filesystemStage)
	if !ok {
		return nil, ErrCorrupt
	}
	wrapped := &s3Stage{store: s, stage: stage}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	if current := s.active[id]; current != nil {
		s.mu.Unlock()
		return current, nil
	}
	s.active[id] = wrapped
	s.mu.Unlock()
	return wrapped, nil
}

func (s *s3BlobStore) Open(ctx context.Context, object StoredObject) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || !validS3Object(object) {
		return nil, ErrInvalid
	}
	if err := s.open(); err != nil {
		return nil, err
	}
	result, cancel, err := s.get(ctx, object)
	if err != nil {
		return nil, s3StoreError(err)
	}
	if result.body == nil || result.version != object.version || result.size != object.ciphertextSize {
		if result.body != nil {
			_ = result.body.Close()
		}
		cancel()
		return nil, ErrCorrupt
	}
	return &s3ReadCloser{ctx: ctx, body: result.body, cancel: cancel}, nil
}

func (s *s3BlobStore) Check(ctx context.Context, object StoredObject) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	if s == nil || !validS3Object(object) {
		return ObjectInfo{}, ErrInvalid
	}
	if err := s.open(); err != nil {
		return ObjectInfo{}, err
	}
	result, err := s.head(ctx, object)
	if err != nil {
		return ObjectInfo{}, s3StoreError(err)
	}
	if result.version != object.version || result.size != object.ciphertextSize || result.created.IsZero() {
		return ObjectInfo{}, ErrCorrupt
	}
	return ObjectInfo{object: object, createdAt: result.created.UTC()}, nil
}

func (s *s3BlobStore) Delete(ctx context.Context, object StoredObject) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || !validS3Object(object) {
		return ErrInvalid
	}
	if err := s.open(); err != nil {
		return err
	}
	err := s.call(ctx, func(requestCtx context.Context) error {
		return s.client.DeleteObject(requestCtx, s3DeleteRequest{bucket: s.bucket, key: s.objectKey(object.key), version: object.version})
	})
	if err == nil {
		return s.retainedVersion(ctx, object)
	}
	if s3FailureIs(err, s3FailureNotFound) {
		return nil
	}
	return s3StoreError(err)
}

// retainedVersion prevents lifecycle policy from mistaking removal of one
// exact receipt for erasure when a versioned backend still holds another data
// version at that managed key. Delete markers are expected S3 bookkeeping;
// only a remaining non-marker object version needs operator cleanup.
func (s *s3BlobStore) retainedVersion(ctx context.Context, object StoredObject) error {
	key := s.objectKey(object.key)
	var page s3ListVersionsResult
	err := s.call(ctx, func(requestCtx context.Context) error {
		var listErr error
		page, listErr = s.client.ListObjectVersions(requestCtx, s3ListVersionsRequest{bucket: s.bucket, prefix: key, limit: 2})
		return listErr
	})
	if err != nil {
		return s3StoreError(err)
	}
	for _, value := range page.values {
		if value.key == key && !value.deleteMarker {
			return ErrConflict
		}
	}
	return nil
}

// DeleteNamespace deletes the store's own tenant namespace whole: every
// object version and incomplete upload under its prefix, then its local
// stages and stage directories (filesystemBlobStore.DeleteNamespace). It
// never lists outside the prefix, so another tenant's objects stay. The
// store is closed afterwards.
func (s *s3BlobStore) DeleteNamespace(ctx context.Context, ns Namespace) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || !ns.valid || ns.installation() || ns != s.namespace {
		return ErrInvalid
	}
	if err := s.deleteNamespaceEntries(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	stages, closed := s.stages, s.closed
	s.mu.Unlock()
	if closed || stages == nil {
		return ErrClosed
	}
	if err := stages.DeleteNamespace(ctx, ns); err != nil {
		return err
	}
	return s.Close()
}

func (s *s3BlobStore) VisitManaged(ctx context.Context, visit func(ManagedEntry) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || visit == nil {
		return ErrInvalid
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	stages := s.stages
	s.mu.Unlock()
	if err := stages.VisitManaged(ctx, visit); err != nil {
		return err
	}
	if err := s.visitVersions(ctx, visit); err != nil {
		return err
	}
	return s.visitMultipart(ctx, visit)
}

const (
	s3ManagedScanCursorVersion byte = 1
	s3ManagedScanStages        byte = 1
	s3ManagedScanVersions      byte = 2
	s3ManagedScanMultipart     byte = 3
)

type s3ManagedScanCursor struct {
	phase       byte
	stageCursor []byte
	keyMarker   string
	versionMark string
	uploadMark  string
}

func (s *s3BlobStore) managedScanScope() [32]byte {
	if s == nil {
		return [32]byte{}
	}
	s.mu.Lock()
	bucket, prefix, stages := s.bucket, s.prefix, s.stages
	s.mu.Unlock()
	stageScope := [32]byte{}
	if stages != nil {
		stageScope = stages.managedScanScope()
	}
	return managedScannerScope("s3", []byte(bucket), []byte(prefix), stageScope[:])
}

// visitManagedPage is the reconciler-only bounded S3 traversal. Its durable
// opaque cursor contains a phase plus S3's own continuation markers; it never
// converts an upload ID into a process-local StageID for persistence. Local
// ciphertext stages are traversed first, followed by exact object versions and
// incomplete uploads. Only the final MPU EOF returns an empty cursor (wrap).
func (s *s3BlobStore) visitManagedPage(ctx context.Context, encoded []byte, limit uint64, visit func(ManagedEntry) error) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || visit == nil || limit == 0 || limit > attachmentReconcileBatch {
		return nil, ErrInvalid
	}
	if err := s.open(); err != nil {
		return nil, err
	}
	cursor, err := s.decodeManagedScanCursor(encoded)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.closed || s.stages == nil {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	stages := s.stages
	s.mu.Unlock()
	var visited uint64
	visitBounded := func(entry ManagedEntry) error {
		if visited >= limit {
			return ErrConflict
		}
		visited++
		return visit(entry)
	}
	if cursor.phase == s3ManagedScanStages {
		nextStage, stageErr := stages.visitManagedPage(ctx, cursor.stageCursor, limit-visited, visitBounded)
		if stageErr != nil {
			return nil, stageErr
		}
		if len(nextStage) != 0 {
			return s.encodeManagedScanCursor(s3ManagedScanCursor{phase: s3ManagedScanStages, stageCursor: nextStage})
		}
		cursor = s3ManagedScanCursor{phase: s3ManagedScanVersions}
		if visited == limit {
			return s.encodeManagedScanCursor(cursor)
		}
	}
	if cursor.phase == s3ManagedScanVersions {
		next, done, versionsErr := s.visitManagedVersionPage(ctx, cursor, limit-visited, visitBounded)
		if versionsErr != nil {
			return nil, versionsErr
		}
		if !done {
			return s.encodeManagedScanCursor(next)
		}
		cursor = s3ManagedScanCursor{phase: s3ManagedScanMultipart}
		if visited == limit {
			return s.encodeManagedScanCursor(cursor)
		}
	}
	next, done, multipartErr := s.visitManagedMultipartPage(ctx, cursor, limit-visited, visitBounded)
	if multipartErr != nil {
		return nil, multipartErr
	}
	if done {
		return nil, nil
	}
	return s.encodeManagedScanCursor(next)
}

// visitManagedVersionPage makes at most one independently bounded List call.
// A native marker after the last dispatched receipt is durable even when the
// object is deleted during policy execution.
func (s *s3BlobStore) visitManagedVersionPage(ctx context.Context, cursor s3ManagedScanCursor, remaining uint64, visit func(ManagedEntry) error) (s3ManagedScanCursor, bool, error) {
	if cursor.phase != s3ManagedScanVersions || remaining == 0 {
		return s3ManagedScanCursor{}, false, ErrInvalid
	}
	requestLimit := int32(remaining + 1)
	if requestLimit > 1000 {
		requestLimit = 1000
	}
	var page s3ListVersionsResult
	err := s.call(ctx, func(requestCtx context.Context) error {
		var callErr error
		page, callErr = s.client.ListObjectVersions(requestCtx, s3ListVersionsRequest{
			bucket: s.bucket, prefix: s.prefix, keyMarker: cursor.keyMarker, versionMark: cursor.versionMark, limit: requestLimit,
		})
		return callErr
	})
	if err != nil {
		return s3ManagedScanCursor{}, false, s3StoreError(err)
	}
	processed := uint64(0)
	lastKey, lastVersion := "", ""
	for _, value := range page.values {
		if processed == remaining {
			return s3ManagedScanCursor{phase: s3ManagedScanVersions, keyMarker: lastKey, versionMark: lastVersion}, false, nil
		}
		key, ok := s.parseObjectKey(value.key)
		if !ok || value.version == "" || !validBackendVersion(value.version) || value.created.IsZero() || value.size > maxCiphertextBytes {
			return s3ManagedScanCursor{}, false, ErrCorrupt
		}
		object, objectErr := newStoredObject(key, value.version, value.size)
		if objectErr != nil {
			return s3ManagedScanCursor{}, false, ErrCorrupt
		}
		if err := visit(ManagedEntry{kind: managedObject, obj: object, createdAt: value.created.UTC()}); err != nil {
			return s3ManagedScanCursor{}, false, err
		}
		processed++
		lastKey, lastVersion = value.key, value.version
	}
	if !page.more {
		return s3ManagedScanCursor{}, true, nil
	}
	if !s.validManagedVersionMarker(page.nextKeyMarker, page.nextVersionMarker) || (page.nextKeyMarker == cursor.keyMarker && page.nextVersionMarker == cursor.versionMark) {
		return s3ManagedScanCursor{}, false, ErrCorrupt
	}
	return s3ManagedScanCursor{phase: s3ManagedScanVersions, keyMarker: page.nextKeyMarker, versionMark: page.nextVersionMarker}, false, nil
}

func (s *s3BlobStore) visitManagedMultipartPage(ctx context.Context, cursor s3ManagedScanCursor, remaining uint64, visit func(ManagedEntry) error) (s3ManagedScanCursor, bool, error) {
	if cursor.phase != s3ManagedScanMultipart || remaining == 0 {
		return s3ManagedScanCursor{}, false, ErrInvalid
	}
	requestLimit := int32(remaining + 1)
	if requestLimit > 1000 {
		requestLimit = 1000
	}
	var page s3ListMultipartResult
	err := s.call(ctx, func(requestCtx context.Context) error {
		var callErr error
		page, callErr = s.client.ListMultipartUploads(requestCtx, s3ListMultipartRequest{
			bucket: s.bucket, keyMarker: s.multipartListingMarker(cursor.keyMarker), uploadIDMark: cursor.uploadMark, limit: requestLimit,
		})
		return callErr
	})
	if err != nil {
		return s3ManagedScanCursor{}, false, s3StoreError(err)
	}
	processed := uint64(0)
	lastKey, lastUpload := "", ""
	for _, value := range page.values {
		if processed == remaining {
			return s3ManagedScanCursor{phase: s3ManagedScanMultipart, keyMarker: lastKey, uploadMark: lastUpload}, false, nil
		}
		if _, ok := s.parseObjectKey(value.key); !ok {
			continue
		}
		if !validS3ManagedMarker(value.uploadID) || value.created.IsZero() {
			return s3ManagedScanCursor{}, false, ErrCorrupt
		}
		entry, entryErr := s.issueMultipartEntry(value)
		if entryErr != nil {
			return s3ManagedScanCursor{}, false, entryErr
		}
		if err := visit(entry); err != nil {
			return s3ManagedScanCursor{}, false, err
		}
		processed++
		lastKey, lastUpload = value.key, value.uploadID
	}
	if !page.more || s.multipartMarkerPastNamespace(page.nextKeyMarker) {
		return s3ManagedScanCursor{}, true, nil
	}
	if !s.validManagedMultipartMarker(page.nextKeyMarker, page.nextUploadMarker) || (page.nextKeyMarker == cursor.keyMarker && page.nextUploadMarker == cursor.uploadMark) {
		// An unprefixed provider listing may be truncated at a foreign key. Its
		// marker is operator data, so it must never enter the durable cursor.
		// Keep the cleanup obligation instead of claiming namespace absence.
		return s3ManagedScanCursor{}, false, ErrUnavailable
	}
	return s3ManagedScanCursor{phase: s3ManagedScanMultipart, keyMarker: page.nextKeyMarker, uploadMark: page.nextUploadMarker}, false, nil
}

func (s *s3BlobStore) encodeManagedScanCursor(value s3ManagedScanCursor) ([]byte, error) {
	if value.phase != s3ManagedScanStages && value.phase != s3ManagedScanVersions && value.phase != s3ManagedScanMultipart {
		return nil, ErrInvalid
	}
	if value.phase == s3ManagedScanStages {
		if !validManagedEntryCursor(value.stageCursor) || value.keyMarker != "" || value.versionMark != "" || value.uploadMark != "" {
			return nil, ErrInvalid
		}
	} else if value.phase == s3ManagedScanVersions {
		if len(value.stageCursor) != 0 || !s.validManagedVersionMarker(value.keyMarker, value.versionMark) || value.uploadMark != "" {
			return nil, ErrInvalid
		}
	} else if len(value.stageCursor) != 0 || !s.validManagedMultipartMarker(value.keyMarker, value.uploadMark) || value.versionMark != "" {
		return nil, ErrInvalid
	}
	encoded := make([]byte, 2, 2+len(value.stageCursor)+len(value.keyMarker)+len(value.versionMark)+len(value.uploadMark)+8)
	encoded[0], encoded[1] = s3ManagedScanCursorVersion, value.phase
	for _, field := range [][]byte{value.stageCursor, []byte(value.keyMarker), []byte(value.versionMark), []byte(value.uploadMark)} {
		if len(field) > 0xffff || len(encoded)+2+len(field) > managedScanCursorMaximumBytes {
			return nil, ErrInvalid
		}
		var length [2]byte
		binary.BigEndian.PutUint16(length[:], uint16(len(field)))
		encoded = append(encoded, length[:]...)
		encoded = append(encoded, field...)
	}
	return encoded, nil
}

func (s *s3BlobStore) decodeManagedScanCursor(encoded []byte) (s3ManagedScanCursor, error) {
	if len(encoded) == 0 {
		return s3ManagedScanCursor{phase: s3ManagedScanStages}, nil
	}
	if !validManagedScanCursor(encoded) || len(encoded) < 10 || encoded[0] != s3ManagedScanCursorVersion {
		return s3ManagedScanCursor{}, ErrCorrupt
	}
	value := s3ManagedScanCursor{phase: encoded[1]}
	fields := make([][]byte, 0, 4)
	position := 2
	for range 4 {
		if position+2 > len(encoded) {
			return s3ManagedScanCursor{}, ErrCorrupt
		}
		length := int(binary.BigEndian.Uint16(encoded[position : position+2]))
		position += 2
		if length > len(encoded)-position {
			return s3ManagedScanCursor{}, ErrCorrupt
		}
		fields = append(fields, append([]byte(nil), encoded[position:position+length]...))
		position += length
	}
	if position != len(encoded) {
		return s3ManagedScanCursor{}, ErrCorrupt
	}
	value.stageCursor = fields[0]
	value.keyMarker = string(fields[1])
	value.versionMark = string(fields[2])
	value.uploadMark = string(fields[3])
	// Round-trip through the encoder to validate phase-specific fields without
	// accepting an alternate representation of the same continuation state.
	canonical, err := s.encodeManagedScanCursor(value)
	if err != nil || !constantTimeEqual(canonical, encoded) {
		return s3ManagedScanCursor{}, ErrCorrupt
	}
	return value, nil
}

func (s *s3BlobStore) validManagedVersionMarker(key, version string) bool {
	if key == "" && version == "" {
		return true
	}
	_, validKey := s.parseObjectKey(key)
	return validKey && version != "" && validBackendVersion(version)
}

func (s *s3BlobStore) validManagedMultipartMarker(key, upload string) bool {
	if key == "" && upload == "" {
		return true
	}
	_, validKey := s.parseObjectKey(key)
	return validKey && validS3ManagedMarker(upload)
}

func validS3ManagedMarker(value string) bool {
	return value != "" && validBackendVersion(value)
}

func (s *s3BlobStore) Discard(ctx context.Context, entry ManagedEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || entry.receipt == ([16]byte{}) {
		return ErrInvalid
	}
	if entry.kind == managedStage {
		s.mu.Lock()
		stages, closed := s.stages, s.closed
		s.mu.Unlock()
		if closed {
			return ErrClosed
		}
		if err := stages.Discard(ctx, entry); err != nil {
			return err
		}
		// Resume caches the wrapper while a sealed stage is live. Removing only
		// the filesystem receipt would otherwise let that stale wrapper revive a
		// purged receipt after exact object absence has been proven.
		s.mu.Lock()
		delete(s.active, entry.id)
		s.mu.Unlock()
		return nil
	}
	if entry.kind != managedMultipart {
		return ErrInvalid
	}
	s.mu.Lock()
	receipt, found := s.receipts[entry.receipt]
	if !found || !sameManagedEntry(receipt.entry, entry) || s.closed {
		s.mu.Unlock()
		return ErrInvalid
	}
	s.mu.Unlock()
	cleanupCtx, cancel := boundedS3RequestContext(ctx)
	err := s.client.AbortMultipart(cleanupCtx, s3AbortMultipartRequest{bucket: s.bucket, key: receipt.key, uploadID: receipt.uploadID})
	cancel()
	if err != nil && !s3FailureIs(err, s3FailureNotFound) {
		return s3StoreError(err)
	}
	s.mu.Lock()
	delete(s.receipts, entry.receipt)
	delete(s.uploads, receipt.uploadID)
	s.mu.Unlock()
	return nil
}

// Probe proves the configured bucket is safe for attachment publication before
// the runtime reports its backend usable. It uses random non-content bytes and
// removes their exact version. In addition to versioning, the second
// conditional Put proves the backend actually enforces create-only semantics;
// a merely versioned bucket is not sufficient.
func (s *s3BlobStore) Probe(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return ErrInvalid
	}
	if err := s.open(); err != nil {
		return err
	}
	versioning, err := s.bucketVersioning(ctx)
	if err != nil {
		return s3StoreError(err)
	}
	if versioning != s3VersioningEnabled {
		return ErrUnavailable
	}
	now := s.now().UTC()
	if now.IsZero() {
		return ErrUnavailable
	}
	if err := s.reconcileStaleProbeEntries(ctx, now); err != nil {
		return err
	}
	var marker [32]byte
	if _, err := io.ReadFull(rand.Reader, marker[:]); err != nil {
		return ErrUnavailable
	}
	defer wipeBytes(marker[:])
	checksum := sha256.Sum256(marker[:])
	key := s3ProbePrefix + hex.EncodeToString(marker[:])
	var put s3PutResult
	err = s.call(ctx, func(requestCtx context.Context) error {
		result, putErr := s.client.PutObject(requestCtx, s3PutRequest{
			bucket: s.bucket, key: key, body: bytes.NewReader(marker[:]), size: uint64(len(marker)),
			checksum: base64.StdEncoding.EncodeToString(checksum[:]), ifNoneMatch: true,
		})
		put = result
		return putErr
	})
	if err != nil {
		return s3StoreError(err)
	}
	if put.version == "" || !validBackendVersion(put.version) {
		return ErrCorrupt
	}
	probeVersions := []string{put.version}
	deleted := false
	defer func() {
		if deleted {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), s3CleanupTimeout)
		defer cancel()
		for _, version := range probeVersions {
			_ = s.client.DeleteObject(cleanupCtx, s3DeleteRequest{bucket: s.bucket, key: key, version: version})
		}
	}()
	var duplicate s3PutResult
	duplicateErr := s.call(ctx, func(requestCtx context.Context) error {
		result, retryErr := s.client.PutObject(requestCtx, s3PutRequest{
			bucket: s.bucket, key: key, body: bytes.NewReader(marker[:]), size: uint64(len(marker)),
			checksum: base64.StdEncoding.EncodeToString(checksum[:]), ifNoneMatch: true,
		})
		duplicate = result
		return retryErr
	})
	if duplicate.version != "" && duplicate.version != put.version {
		probeVersions = append(probeVersions, duplicate.version)
	}
	if !s3FailureIs(duplicateErr, s3FailurePrecondition) {
		return ErrUnavailable
	}
	head, headErr := s.callHead(ctx, key, put.version)
	if headErr != nil || head.version != put.version || head.size != uint64(len(marker)) || head.checksum != base64.StdEncoding.EncodeToString(checksum[:]) {
		return ErrUnavailable
	}
	deleteErr := s.call(ctx, func(requestCtx context.Context) error {
		return s.client.DeleteObject(requestCtx, s3DeleteRequest{bucket: s.bucket, key: key, version: put.version})
	})
	if deleteErr != nil && !s3FailureIs(deleteErr, s3FailureNotFound) {
		return s3StoreError(deleteErr)
	}
	if len(probeVersions) > 1 {
		duplicateDeleteErr := s.call(ctx, func(requestCtx context.Context) error {
			return s.client.DeleteObject(requestCtx, s3DeleteRequest{bucket: s.bucket, key: key, version: duplicate.version})
		})
		if duplicateDeleteErr != nil && !s3FailureIs(duplicateDeleteErr, s3FailureNotFound) {
			return s3StoreError(duplicateDeleteErr)
		}
	}
	deleted = true
	_, absentErr := s.callHead(ctx, key, put.version)
	if !s3FailureIs(absentErr, s3FailureNotFound) {
		return ErrUnavailable
	}
	return nil
}

// Ready is retained as a package-local convenience for existing startup code;
// callers outside the adapter use Probe so readiness cannot be mistaken for a
// generic BlobStore operation.
func (s *s3BlobStore) Ready(ctx context.Context) error { return s.Probe(ctx) }

// reconcileStaleProbeEntries cleans only the adapter's random non-content
// capability namespace. It is deliberately independent from BlobStore's
// managed object scan because a probe key is never a BlobKey and therefore
// cannot be attributed to an account. Each Probe processes at most one
// bounded version page and one bounded MPU page; fresh evidence remains until
// the ordinary 15-minute stage grace has elapsed.
func (s *s3BlobStore) reconcileStaleProbeEntries(ctx context.Context, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || now.IsZero() {
		return ErrInvalid
	}
	limit := int32(attachmentReconcileBatch)
	var versions s3ListVersionsResult
	err := s.call(ctx, func(requestCtx context.Context) error {
		var listErr error
		versions, listErr = s.client.ListObjectVersions(requestCtx, s3ListVersionsRequest{
			bucket: s.bucket, prefix: s3ProbePrefix, limit: limit,
		})
		return listErr
	})
	if err != nil {
		return s3StoreError(err)
	}
	for _, value := range versions.values {
		if !validS3ProbeKey(value.key) || value.version == "" || !validBackendVersion(value.version) || value.created.IsZero() {
			return ErrCorrupt
		}
		if now.Before(value.created.UTC().Add(attachmentStageGrace)) {
			continue
		}
		deleteErr := s.call(ctx, func(requestCtx context.Context) error {
			return s.client.DeleteObject(requestCtx, s3DeleteRequest{bucket: s.bucket, key: value.key, version: value.version})
		})
		if deleteErr != nil && !s3FailureIs(deleteErr, s3FailureNotFound) {
			return s3StoreError(deleteErr)
		}
	}
	var uploads s3ListMultipartResult
	err = s.call(ctx, func(requestCtx context.Context) error {
		var listErr error
		uploads, listErr = s.client.ListMultipartUploads(requestCtx, s3ListMultipartRequest{
			bucket: s.bucket, prefix: s3ProbePrefix, limit: limit,
		})
		return listErr
	})
	if err != nil {
		return s3StoreError(err)
	}
	for _, value := range uploads.values {
		if !validS3ProbeKey(value.key) || !validS3ManagedMarker(value.uploadID) || value.created.IsZero() {
			return ErrCorrupt
		}
		if now.Before(value.created.UTC().Add(attachmentStageGrace)) {
			continue
		}
		abortErr := s.call(ctx, func(requestCtx context.Context) error {
			return s.client.AbortMultipart(requestCtx, s3AbortMultipartRequest{bucket: s.bucket, key: value.key, uploadID: value.uploadID})
		})
		if abortErr != nil && !s3FailureIs(abortErr, s3FailureNotFound) {
			return s3StoreError(abortErr)
		}
	}
	return nil
}

func validS3ProbeKey(value string) bool {
	if !strings.HasPrefix(value, s3ProbePrefix) || len(value) != len(s3ProbePrefix)+64 {
		return false
	}
	marker := strings.TrimPrefix(value, s3ProbePrefix)
	if marker != strings.ToLower(marker) {
		return false
	}
	decoded, err := hex.DecodeString(marker)
	return err == nil && len(decoded) == 32
}

func (s *s3BlobStore) bucketVersioning(ctx context.Context) (s3BucketVersioning, error) {
	var value s3BucketVersioning
	err := s.call(ctx, func(requestCtx context.Context) error {
		var callErr error
		value, callErr = s.client.BucketVersioning(requestCtx, s.bucket)
		return callErr
	})
	return value, err
}

func (s *s3BlobStore) visitVersions(ctx context.Context, visit func(ManagedEntry) error) error {
	var keyMarker, versionMarker string
	for pages := 0; pages < s3MaximumManagedPages; pages++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var page s3ListVersionsResult
		err := s.call(ctx, func(requestCtx context.Context) error {
			var callErr error
			page, callErr = s.client.ListObjectVersions(requestCtx, s3ListVersionsRequest{bucket: s.bucket, prefix: s.prefix, keyMarker: keyMarker, versionMark: versionMarker})
			return callErr
		})
		if err != nil {
			return s3StoreError(err)
		}
		for _, value := range page.values {
			if err := ctx.Err(); err != nil {
				return err
			}
			key, ok := s.parseObjectKey(value.key)
			if !ok || value.version == "" || !validBackendVersion(value.version) || value.created.IsZero() || value.size > maxCiphertextBytes {
				return ErrCorrupt
			}
			object, err := newStoredObject(key, value.version, value.size)
			if err != nil {
				return ErrCorrupt
			}
			entry := ManagedEntry{kind: managedObject, obj: object, createdAt: value.created.UTC()}
			if err := visit(entry); err != nil {
				return err
			}
		}
		if !page.more {
			return nil
		}
		if page.nextKeyMarker == "" || (page.nextKeyMarker == keyMarker && page.nextVersionMarker == versionMarker) {
			return ErrCorrupt
		}
		keyMarker, versionMarker = page.nextKeyMarker, page.nextVersionMarker
	}
	return ErrUnavailable
}

func (s *s3BlobStore) visitMultipart(ctx context.Context, visit func(ManagedEntry) error) error {
	var keyMarker, uploadMarker string
	for pages := 0; pages < s3MaximumManagedPages; pages++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var page s3ListMultipartResult
		err := s.call(ctx, func(requestCtx context.Context) error {
			var callErr error
			page, callErr = s.client.ListMultipartUploads(requestCtx, s3ListMultipartRequest{bucket: s.bucket, keyMarker: s.multipartListingMarker(keyMarker), uploadIDMark: uploadMarker})
			return callErr
		})
		if err != nil {
			return s3StoreError(err)
		}
		for _, value := range page.values {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, ok := s.parseObjectKey(value.key); !ok {
				continue
			}
			if value.uploadID == "" || value.created.IsZero() {
				return ErrCorrupt
			}
			entry, err := s.issueMultipartEntry(value)
			if err != nil {
				return err
			}
			if err := visit(entry); err != nil {
				return err
			}
		}
		if !page.more || s.multipartMarkerPastNamespace(page.nextKeyMarker) {
			return nil
		}
		if !s.validManagedMultipartMarker(page.nextKeyMarker, page.nextUploadMarker) || (page.nextKeyMarker == keyMarker && page.nextUploadMarker == uploadMarker) {
			return ErrUnavailable
		}
		keyMarker, uploadMarker = page.nextKeyMarker, page.nextUploadMarker
	}
	return ErrUnavailable
}

// Multipart uploads are listed without a provider prefix filter, on purpose:
// some providers' ListMultipartUploads prefix filter omits managed uploads
// (f4a5d993c; TestS3ManagedMultipartTraversalSkipsForeignKeysAndRefusesForeignCursors),
// so the adapter lists the bucket and keeps only keys its namespace parses.
// A page truncated at a key the namespace does not own cannot continue
// durably, because that marker is foreign data.
//
// The installation namespace keeps today's whole-bucket listing, and with it
// today's fail-closed ErrUnavailable on a foreign truncation marker. A tenant
// namespace shares its bucket with other tenants, so a truncation at another
// tenant's key is routine there and must not stall its reconcile. Instead it
// lists only its own key range. ListMultipartUploads returns keys in
// ascending binary order, and every namespace key extends the prefix, so the
// range starts after the prefix itself (a key marker derived from
// configuration, never persisted) and ends at the first truncation marker
// sorting after every key with that prefix. Foreign keys below the range are
// never listed, and foreign keys above it end the scan rather than fail it.
func (s *s3BlobStore) multipartRangeBounded() bool { return !s.namespace.installation() }

// multipartListingMarker is the key marker to send for a durable marker; an
// empty marker starts a tenant namespace at its own range.
func (s *s3BlobStore) multipartListingMarker(marker string) string {
	if marker == "" && s.multipartRangeBounded() {
		return s.prefix
	}
	return marker
}

// multipartMarkerPastNamespace reports whether a truncation marker sorts after
// every key of a tenant namespace, so the rest of the listing is foreign.
func (s *s3BlobStore) multipartMarkerPastNamespace(marker string) bool {
	return s.multipartRangeBounded() && marker > s.prefix && !strings.HasPrefix(marker, s.prefix)
}

func (s *s3BlobStore) issueMultipartEntry(value s3MultipartUpload) (ManagedEntry, error) {
	blob, valid := s.parseObjectKey(value.key)
	if !valid {
		return ManagedEntry{}, ErrCorrupt
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ManagedEntry{}, ErrClosed
	}
	id := s.uploads[value.uploadID]
	if id == (StageID{}) {
		var err error
		id, err = newStageID()
		if err != nil {
			return ManagedEntry{}, err
		}
		s.uploads[value.uploadID] = id
	}
	receipt, err := newManagedReceipt()
	if err != nil {
		return ManagedEntry{}, err
	}
	entry := ManagedEntry{kind: managedMultipart, id: id, blob: blob, createdAt: value.created.UTC(), receipt: receipt}
	s.receipts[receipt] = s3ManagedReceipt{entry: entry, key: value.key, uploadID: value.uploadID}
	return entry, nil
}

func (s *s3BlobStore) objectKey(key BlobKey) string {
	return s.namespace.objectStorageKey(key)
}

func (s *s3BlobStore) parseObjectKey(value string) (BlobKey, bool) {
	return s.namespace.parseObjectStorageKey(value)
}

func (s *s3BlobStore) get(ctx context.Context, object StoredObject) (s3GetResult, context.CancelFunc, error) {
	var result s3GetResult
	if err := ctx.Err(); err != nil {
		return result, nil, err
	}
	var last error
	for attempt := 1; attempt <= s3MaxAttempts; attempt++ {
		if attempt > 1 {
			cap := 250 * time.Millisecond
			if attempt == 3 {
				cap = time.Second
			}
			delay := s.retryDelay(last, cap)
			if err := waitS3Retry(ctx, delay); err != nil {
				return result, nil, err
			}
		}
		requestCtx, cancel := boundedS3RequestContext(ctx)
		result, err := s.client.GetObject(requestCtx, s3GetRequest{bucket: s.bucket, key: s.objectKey(object.key), version: object.version})
		if err == nil {
			return result, cancel, nil
		}
		cancel()
		if contextErr := ctx.Err(); contextErr != nil {
			return s3GetResult{}, nil, contextErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return s3GetResult{}, nil, err
		}
		last = err
		if !s3FailureIs(err, s3FailureRetryable) || attempt == s3MaxAttempts {
			return s3GetResult{}, nil, err
		}
	}
	return s3GetResult{}, nil, last
}

func (s *s3BlobStore) head(ctx context.Context, object StoredObject) (s3HeadResult, error) {
	return s.callHead(ctx, s.objectKey(object.key), object.version)
}

func (s *s3BlobStore) callHead(ctx context.Context, key, version string) (s3HeadResult, error) {
	var result s3HeadResult
	err := s.call(ctx, func(requestCtx context.Context) error {
		var callErr error
		result, callErr = s.client.HeadObject(requestCtx, s3HeadRequest{bucket: s.bucket, key: key, version: version})
		return callErr
	})
	return result, err
}

func (s *s3BlobStore) call(ctx context.Context, request func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if request == nil {
		return ErrInvalid
	}
	var last error
	for attempt := 1; attempt <= s3MaxAttempts; attempt++ {
		if attempt > 1 {
			cap := 250 * time.Millisecond
			if attempt == 3 {
				cap = time.Second
			}
			delay := s.retryDelay(last, cap)
			if err := waitS3Retry(ctx, delay); err != nil {
				return err
			}
		}
		requestCtx, cancel := boundedS3RequestContext(ctx)
		err := request(requestCtx)
		cancel()
		if err == nil {
			return nil
		}
		if contextErr := ctx.Err(); contextErr != nil {
			return contextErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		last = err
		if !s3FailureIs(err, s3FailureRetryable) || attempt == s3MaxAttempts {
			return err
		}
	}
	return last
}

// callOnce applies the per-request deadline without adding an SDK retry.  A
// multipart publication retries only by replaying its entire sealed stage from
// Create through conditional Complete, so a retried part can never be confused
// with an attempt under another upload ID.
func (s *s3BlobStore) callOnce(ctx context.Context, request func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if request == nil {
		return ErrInvalid
	}
	requestCtx, cancel := boundedS3RequestContext(ctx)
	err := request(requestCtx)
	cancel()
	if contextErr := ctx.Err(); contextErr != nil {
		return contextErr
	}
	return err
}

func (s *s3BlobStore) retryDelay(err error, cap time.Duration) time.Duration {
	delay := s.jitter(cap)
	if delay < cap/2 || delay > cap {
		delay = cap / 2
	}
	var failure s3Failure
	if errors.As(err, &failure) && failure.retryAfter > delay {
		delay = failure.retryAfter
	}
	return delay
}

func (s *s3Stage) ID() StageID {
	if s == nil || s.stage == nil {
		return StageID{}
	}
	return s.stage.ID()
}

func (s *s3Stage) Write(value []byte) (int, error) {
	if s == nil || s.store == nil || s.stage == nil {
		return 0, ErrInvalid
	}
	s.mu.Lock()
	if s.committing || s.committed != nil {
		s.mu.Unlock()
		return 0, ErrConflict
	}
	s.mu.Unlock()
	if err := s.store.open(); err != nil {
		return 0, err
	}
	return s.stage.Write(value)
}

func (s *s3Stage) Seal(ctx context.Context) (StageInfo, error) {
	if err := ctx.Err(); err != nil {
		return StageInfo{}, err
	}
	if s == nil || s.store == nil || s.stage == nil {
		return StageInfo{}, ErrInvalid
	}
	s.mu.Lock()
	if s.committing || s.committed != nil {
		s.mu.Unlock()
		return StageInfo{}, ErrConflict
	}
	s.mu.Unlock()
	if err := s.store.open(); err != nil {
		return StageInfo{}, err
	}
	return s.stage.Seal(ctx)
}

func (s *s3Stage) Commit(ctx context.Context, key BlobKey) (StoredObject, error) {
	if err := ctx.Err(); err != nil {
		return StoredObject{}, err
	}
	if s == nil || s.store == nil || s.stage == nil || key == (BlobKey{}) {
		return StoredObject{}, ErrInvalid
	}
	if err := s.store.open(); err != nil {
		return StoredObject{}, err
	}
	s.mu.Lock()
	if s.committed != nil {
		if s.key != key {
			s.mu.Unlock()
			return StoredObject{}, ErrConflict
		}
		object, checksum := *s.committed, s.providerChecksum
		s.mu.Unlock()
		if err := s.store.checkCommitted(ctx, object, checksum); err != nil {
			return StoredObject{}, err
		}
		return object, nil
	}
	if s.committing {
		s.mu.Unlock()
		return StoredObject{}, ErrConflict
	}
	s.committing = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.committing = false
		s.mu.Unlock()
	}()

	info, err := s.stage.Seal(ctx)
	if err != nil {
		return StoredObject{}, err
	}
	var object StoredObject
	var providerChecksum string
	if info.ciphertextSize <= s3MultipartThreshold {
		object, providerChecksum, err = s.store.commitSingle(ctx, s.stage, key, info)
	} else {
		object, providerChecksum, err = s.store.commitMultipart(ctx, s.stage, key, info)
	}
	if err != nil {
		return StoredObject{}, err
	}
	s.mu.Lock()
	s.committed, s.key, s.providerChecksum = &object, key, providerChecksum
	s.mu.Unlock()
	if err := s.store.checkCommitted(ctx, object, providerChecksum); err != nil {
		return StoredObject{}, err
	}
	// Keep the sealed local receipt through the repository's complete
	// authenticated read-back and durable available transaction. A lost process
	// acknowledgement can then resume from this exact ciphertext stage; only
	// the repository's private post-availability hook may remove it.
	return object, nil
}

// discardPublishedStage is intentionally outside BlobStore's frozen public
// seam. The repository calls it only after availability is durable. It may
// also recover a sealed stage after restart, when the durable available row is
// the sole proof that its exact S3 object was already authenticated.
func (s *s3BlobStore) discardPublishedStage(ctx context.Context, id StageID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || id == (StageID{}) {
		return ErrInvalid
	}
	s.mu.Lock()
	if s.closed || s.stages == nil {
		s.mu.Unlock()
		return ErrClosed
	}
	stage := s.active[id]
	stages := s.stages
	s.mu.Unlock()
	var base *filesystemStage
	if stage != nil {
		stage.mu.Lock()
		if stage.committing {
			stage.mu.Unlock()
			return ErrConflict
		}
		base = stage.stage
		stage.mu.Unlock()
	} else {
		resumed, err := stages.Resume(ctx, id)
		if err != nil {
			return err
		}
		var ok bool
		base, ok = resumed.(*filesystemStage)
		if !ok {
			return ErrCorrupt
		}
	}
	if base == nil {
		return ErrCorrupt
	}
	err := base.Abort(ctx)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	s.mu.Lock()
	delete(s.active, id)
	s.mu.Unlock()
	return nil
}

func (s *s3Stage) Abort(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || s.store == nil || s.stage == nil {
		return ErrInvalid
	}
	s.mu.Lock()
	if s.committing || s.committed != nil {
		s.mu.Unlock()
		return ErrConflict
	}
	s.mu.Unlock()
	err := s.stage.Abort(ctx)
	if err == nil || errors.Is(err, ErrNotFound) {
		s.store.mu.Lock()
		delete(s.store.active, s.stage.ID())
		s.store.mu.Unlock()
		return nil
	}
	return err
}

func (s *s3BlobStore) commitSingle(ctx context.Context, stage *filesystemStage, key BlobKey, info StageInfo) (StoredObject, string, error) {
	checksum := base64.StdEncoding.EncodeToString(info.ciphertextDigest[:])
	var result s3PutResult
	err := s.call(ctx, func(requestCtx context.Context) error {
		body, openErr := stage.openSealed(requestCtx)
		if openErr != nil {
			return openErr
		}
		defer body.Close()
		var putErr error
		result, putErr = s.client.PutObject(requestCtx, s3PutRequest{
			bucket: s.bucket, key: s.objectKey(key), body: body, size: info.ciphertextSize,
			checksum: checksum, ifNoneMatch: true,
		})
		return putErr
	})
	if err != nil {
		return StoredObject{}, "", s3StoreError(err)
	}
	if result.version == "" || !validBackendVersion(result.version) {
		return StoredObject{}, "", ErrCorrupt
	}
	object, err := newStoredObject(key, result.version, info.ciphertextSize)
	if err != nil {
		return StoredObject{}, "", ErrCorrupt
	}
	return object, checksum, nil
}

func (s *s3BlobStore) commitMultipart(ctx context.Context, stage *filesystemStage, key BlobKey, info StageInfo) (StoredObject, string, error) {
	var last error
	for attempt := 1; attempt <= s3MaxAttempts; attempt++ {
		object, composite, restart, err := s.commitMultipartAttempt(ctx, stage, key, info)
		if err == nil {
			return object, composite, nil
		}
		last = err
		if !restart || attempt == s3MaxAttempts {
			return StoredObject{}, "", s3StoreError(err)
		}
		cap := 250 * time.Millisecond
		if attempt == 2 {
			cap = time.Second
		}
		if err := waitS3Retry(ctx, s.retryDelay(last, cap)); err != nil {
			return StoredObject{}, "", err
		}
	}
	return StoredObject{}, "", s3StoreError(last)
}

func (s *s3BlobStore) commitMultipartAttempt(ctx context.Context, stage *filesystemStage, key BlobKey, info StageInfo) (StoredObject, string, bool, error) {
	objectKey := s.objectKey(key)
	var created s3CreateMultipartResult
	err := s.callOnce(ctx, func(requestCtx context.Context) error {
		var createErr error
		created, createErr = s.client.CreateMultipart(requestCtx, s3CreateMultipartRequest{bucket: s.bucket, key: objectKey})
		return createErr
	})
	if err != nil {
		return StoredObject{}, "", s3FailureIs(err, s3FailureRetryable), err
	}
	if created.uploadID == "" {
		return StoredObject{}, "", false, ErrCorrupt
	}
	s.mu.Lock()
	s.uploads[created.uploadID] = stage.ID()
	s.mu.Unlock()
	completed := false
	defer func() {
		if completed {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), s3CleanupTimeout)
		defer cancel()
		abortErr := s.client.AbortMultipart(cleanupCtx, s3AbortMultipartRequest{bucket: s.bucket, key: objectKey, uploadID: created.uploadID})
		if abortErr == nil || s3FailureIs(abortErr, s3FailureNotFound) {
			s.mu.Lock()
			delete(s.uploads, created.uploadID)
			s.mu.Unlock()
		}
	}()
	body, err := stage.openSealed(ctx)
	if err != nil {
		return StoredObject{}, "", false, err
	}
	defer body.Close()
	buffer := make([]byte, int(s3MultipartPartSize))
	defer wipeBytes(buffer)
	parts := make([]s3CompletedPart, 0, int((info.ciphertextSize+s3MultipartPartSize-1)/s3MultipartPartSize))
	checksums := make([][32]byte, 0, cap(parts))
	var remaining = info.ciphertextSize
	for number := int32(1); remaining > 0; number++ {
		if err := ctx.Err(); err != nil {
			return StoredObject{}, "", false, err
		}
		partSize := s3MultipartPartSize
		if remaining < partSize {
			partSize = remaining
		}
		if _, err := io.ReadFull(body, buffer[:partSize]); err != nil {
			return StoredObject{}, "", false, ErrCorrupt
		}
		digest := sha256.Sum256(buffer[:partSize])
		checksum := base64.StdEncoding.EncodeToString(digest[:])
		var uploaded s3UploadPartResult
		err := s.callOnce(ctx, func(requestCtx context.Context) error {
			var uploadErr error
			uploaded, uploadErr = s.client.UploadPart(requestCtx, s3UploadPartRequest{
				bucket: s.bucket, key: objectKey, uploadID: created.uploadID, number: number,
				body: bytes.NewReader(buffer[:partSize]), size: partSize, checksum: checksum,
			})
			return uploadErr
		})
		if err != nil {
			return StoredObject{}, "", s3FailureIs(err, s3FailureRetryable), err
		}
		if uploaded.etag == "" || uploaded.checksum != checksum {
			return StoredObject{}, "", false, ErrCorrupt
		}
		parts = append(parts, s3CompletedPart{number: number, etag: uploaded.etag, checksum: checksum})
		checksums = append(checksums, digest)
		remaining -= partSize
	}
	var trailing [1]byte
	if n, readErr := body.Read(trailing[:]); n != 0 || (readErr != nil && !errors.Is(readErr, io.EOF)) {
		return StoredObject{}, "", false, ErrCorrupt
	}
	composite := s3CompositeChecksum(checksums)
	var complete s3CompleteMultipartResult
	err = s.callOnce(ctx, func(requestCtx context.Context) error {
		var completeErr error
		complete, completeErr = s.client.CompleteMultipart(requestCtx, s3CompleteMultipartRequest{
			bucket: s.bucket, key: objectKey, uploadID: created.uploadID, parts: parts,
			size: info.ciphertextSize, ifNoneMatch: true,
		})
		return completeErr
	})
	if err != nil {
		if s3FailureIs(err, s3FailureConditionalConflict) {
			return StoredObject{}, "", true, ErrConflict
		}
		return StoredObject{}, "", s3FailureIs(err, s3FailureRetryable), err
	}
	if complete.version == "" || !validBackendVersion(complete.version) || complete.checksum != composite {
		return StoredObject{}, "", false, ErrCorrupt
	}
	object, objectErr := newStoredObject(key, complete.version, info.ciphertextSize)
	if objectErr != nil {
		return StoredObject{}, "", false, ErrCorrupt
	}
	completed = true
	s.mu.Lock()
	delete(s.uploads, created.uploadID)
	s.mu.Unlock()
	return object, composite, false, nil
}

func (s *s3BlobStore) checkCommitted(ctx context.Context, object StoredObject, providerChecksum string) error {
	head, err := s.head(ctx, object)
	if err != nil {
		return s3StoreError(err)
	}
	if head.version != object.version || head.size != object.ciphertextSize || head.created.IsZero() {
		return ErrCorrupt
	}
	if providerChecksum == "" || head.checksum != providerChecksum {
		return ErrCorrupt
	}
	return nil
}

func (s *s3BlobStore) open() error {
	if s == nil {
		return ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	return nil
}

type s3ReadCloser struct {
	mu     sync.Mutex
	readMu sync.Mutex
	ctx    context.Context
	body   io.ReadCloser
	cancel context.CancelFunc
	closed bool
}

func (r *s3ReadCloser) Read(value []byte) (int, error) {
	if r == nil {
		return 0, ErrClosed
	}
	r.mu.Lock()
	if r.closed || r.body == nil {
		r.mu.Unlock()
		return 0, ErrClosed
	}
	r.mu.Unlock()
	r.readMu.Lock()
	defer r.readMu.Unlock()
	r.mu.Lock()
	if r.closed || r.body == nil {
		r.mu.Unlock()
		return 0, ErrClosed
	}
	ctx, body := r.ctx, r.body
	r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n, err := body.Read(value)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, s3StoreError(err)
	}
	return n, err
}

func (r *s3ReadCloser) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	cancel, body := r.cancel, r.body
	r.cancel, r.body = nil, nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if body == nil {
		return nil
	}
	return s3StoreError(body.Close())
}

func validS3Object(object StoredObject) bool {
	return object.version != "" && validBackendVersion(object.version) && object.ciphertextSize <= maxCiphertextBytes
}

func validS3Bucket(value string) bool {
	if len(value) < 3 || len(value) > 63 || net.ParseIP(value) != nil || strings.Contains(value, "..") {
		return false
	}
	first, last := value[0], value[len(value)-1]
	if !s3BucketAlphanumeric(first) || !s3BucketAlphanumeric(last) {
		return false
	}
	for _, character := range value {
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '.' && character != '-' {
			return false
		}
	}
	return true
}

func s3BucketAlphanumeric(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= '0' && value <= '9'
}

func s3CompositeChecksum(parts [][32]byte) string {
	digest := sha256.New()
	for _, part := range parts {
		_, _ = digest.Write(part[:])
	}
	return base64.StdEncoding.EncodeToString(digest.Sum(nil)) + "-" + strconv.Itoa(len(parts))
}

func boundedS3RequestContext(parent context.Context) (context.Context, context.CancelFunc) {
	if deadline, found := parent.Deadline(); found && time.Until(deadline) <= s3RequestTimeout {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, s3RequestTimeout)
}

func waitS3Retry(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func defaultS3Jitter(cap time.Duration) time.Duration {
	if cap <= 0 {
		return 0
	}
	minimum := cap / 2
	span := cap - minimum
	if span <= 0 {
		return minimum
	}
	var sample [8]byte
	if _, err := io.ReadFull(rand.Reader, sample[:]); err != nil {
		return minimum
	}
	value := uint64(0)
	for _, byteValue := range sample {
		value = value<<8 | uint64(byteValue)
	}
	return minimum + time.Duration(value%uint64(span+1))
}

func s3FailureIs(err error, kind s3FailureKind) bool {
	var failure s3Failure
	return errors.As(err, &failure) && failure.kind == kind
}

func s3StoreError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	var failure s3Failure
	if errors.As(err, &failure) {
		switch failure.kind {
		case s3FailureNotFound:
			return ErrNotFound
		case s3FailurePrecondition, s3FailureConditionalConflict:
			return ErrConflict
		case s3FailureCorrupt:
			return ErrCorrupt
		case s3FailurePermission:
			return sanitized(ErrUnavailable, "s3-auth", failure)
		}
	}
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrConflict) || errors.Is(err, ErrCorrupt) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrClosed) {
		return err
	}
	return sanitized(ErrUnavailable, "s3", err)
}

var _ BlobStore = (*s3BlobStore)(nil)
var _ BlobStage = (*s3Stage)(nil)
