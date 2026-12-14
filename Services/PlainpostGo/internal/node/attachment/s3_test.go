//go:build darwin || linux

package attachment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestNewS3BlobStoreConsumesPlainpostCredentials keeps the public factory
// free of AWS SDK types and proves the short-lived config credential slices
// are consumed and wiped after the adapter builds its private client.
func TestNewS3BlobStoreConsumesPlainpostCredentials(t *testing.T) {
	accessKey := []byte("synthetic-access-key")
	secretKey := []byte("synthetic-secret-key")
	store, err := NewS3BlobStore(S3BlobStoreConfig{
		Endpoint: "http://127.0.0.1:9000", Region: "us-test-1", Bucket: "plainpost-test",
		Addressing: S3AddressingPath, StageRoot: testFilesystemRoot(t), Namespace: InstallationNamespace,
		Credentials: S3StaticCredentials{AccessKeyID: accessKey, SecretAccessKey: secretKey},
	})
	if err != nil {
		t.Fatal("Plainpost S3 factory rejected valid adapter configuration")
	}
	closer, ok := store.(io.Closer)
	if !ok {
		t.Fatal("Plainpost S3 factory returned an uncloseable store")
	}
	t.Cleanup(func() { _ = closer.Close() })
	for _, value := range accessKey {
		if value != 0 {
			t.Fatal("S3 factory retained caller access credential bytes")
		}
	}
	for _, value := range secretKey {
		if value != 0 {
			t.Fatal("S3 factory retained caller secret credential bytes")
		}
	}
}

// TestS3BlobStoreConditionalVersionedCommit is the first S3 contract gate:
// publication must be create-only, checksum-bearing, and return a nonempty
// exact version.  It intentionally uses only synthetic ciphertext bytes.
func TestS3BlobStoreConditionalVersionedCommit(t *testing.T) {
	client := newRecordingS3Client()
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
	})
	if err != nil {
		t.Fatal("new S3 blob store rejected a valid test configuration")
	}
	t.Cleanup(func() { _ = store.Close() })

	limit, _ := NewStageLimit(128)
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("S3 stage begin failed")
	}
	if _, err := stage.Write([]byte("synthetic ciphertext")); err != nil {
		t.Fatal("S3 stage write failed")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("S3 stage seal failed")
	}
	object, err := stage.Commit(context.Background(), testBlobKey(81))
	if err != nil {
		t.Fatal("S3 conditional commit failed")
	}
	if object.version == "" || client.singlePuts != 1 || !client.sawIfNoneMatch || !client.sawChecksum {
		t.Fatal("S3 single commit did not use conditional versioned checksum publication")
	}
	if _, err := store.Resume(context.Background(), stage.ID()); err != nil {
		t.Fatal("S3 commit removed its sealed local receipt before repository availability")
	}
	if _, err := store.Check(context.Background(), object); err != nil {
		t.Fatal("S3 exact-version head failed")
	}
	reader, err := store.Open(context.Background(), object)
	if err != nil {
		t.Fatal("S3 exact-version open failed")
	}
	got, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if readErr != nil || !bytes.Equal(got, []byte("synthetic ciphertext")) {
		t.Fatal("S3 exact-version object bytes changed")
	}
	if err := store.Delete(context.Background(), object); err != nil {
		t.Fatal("S3 exact-version delete failed")
	}
	if !client.sawExactVersionDelete {
		t.Fatal("S3 delete did not target the stored exact version")
	}
}

func TestS3OpenKeepsGetRequestContextUntilReaderClose(t *testing.T) {
	client := newStreamingGetS3Client()
	object, err := newStoredObject(testBlobKey(86), "test-version-a", 7)
	if err != nil {
		t.Fatal("construct test object")
	}
	body := &contextTrackingReadCloser{payload: []byte("payload")}
	client.getResult = s3GetResult{body: body, version: object.version, size: object.ciphertextSize}
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
	})
	if err != nil {
		t.Fatal("construct S3 store")
	}
	t.Cleanup(func() { _ = store.Close() })

	reader, err := store.Open(context.Background(), object)
	if err != nil {
		t.Fatal("open S3 object")
	}
	got, err := io.ReadAll(reader)
	if err != nil || string(got) != "payload" {
		t.Fatalf("read opened S3 object: got %q err=%v", got, err)
	}
	if body.closeCalls != 0 {
		t.Fatal("S3 Open closed the streaming body before reader Close")
	}
	select {
	case <-client.getContexts[0].Done():
		t.Fatal("S3 Open canceled the GetObject request context before reader Close")
	default:
	}
	if err := reader.Close(); err != nil {
		t.Fatal("close opened S3 object")
	}
	if body.closeCalls != 1 {
		t.Fatalf("body Close calls = %d, want 1", body.closeCalls)
	}
	if err := reader.Close(); err != nil {
		t.Fatal("close opened S3 object twice")
	}
	if body.closeCalls != 1 {
		t.Fatalf("body Close calls after duplicate close = %d, want 1", body.closeCalls)
	}
	select {
	case <-client.getContexts[0].Done():
	default:
		t.Fatal("S3 reader Close did not cancel the GetObject request context")
	}
}

func TestS3OpenInvalidGetResultClosesBodyAndCancelsRequest(t *testing.T) {
	client := newStreamingGetS3Client()
	object, err := newStoredObject(testBlobKey(87), "test-version-a", 7)
	if err != nil {
		t.Fatal("construct test object")
	}
	body := &contextTrackingReadCloser{payload: []byte("payload")}
	client.getResult = s3GetResult{body: body, version: "test-version-other", size: object.ciphertextSize}
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
	})
	if err != nil {
		t.Fatal("construct S3 store")
	}
	t.Cleanup(func() { _ = store.Close() })

	if _, err := store.Open(context.Background(), object); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open invalid result error = %v, want ErrCorrupt", err)
	}
	if body.closeCalls != 1 {
		t.Fatalf("invalid result body Close calls = %d, want 1", body.closeCalls)
	}
	select {
	case <-client.getContexts[0].Done():
	default:
		t.Fatal("invalid S3 result did not cancel the GetObject request context")
	}
}

func TestS3OpenRetryCancelsFailedGetRequestContext(t *testing.T) {
	client := newStreamingGetS3Client()
	client.getErrors = []error{s3Failure{kind: s3FailureRetryable}}
	object, err := newStoredObject(testBlobKey(88), "test-version-a", 7)
	if err != nil {
		t.Fatal("construct test object")
	}
	body := &contextTrackingReadCloser{payload: []byte("payload")}
	client.getResult = s3GetResult{body: body, version: object.version, size: object.ciphertextSize}
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
		jitter: func(time.Duration) time.Duration { return 0 },
	})
	if err != nil {
		t.Fatal("construct S3 store")
	}
	t.Cleanup(func() { _ = store.Close() })

	reader, err := store.Open(context.Background(), object)
	if err != nil {
		t.Fatal("open S3 object after retry")
	}
	defer reader.Close()
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatal("read S3 object after retry")
	}
	if len(client.getContexts) != 2 {
		t.Fatalf("GetObject calls = %d, want 2", len(client.getContexts))
	}
	select {
	case <-client.getContexts[0].Done():
	default:
		t.Fatal("failed GetObject request context was not canceled before retry")
	}
}

func TestS3ReaderCloseCancelsBlockedReadPromptly(t *testing.T) {
	client := newStreamingGetS3Client()
	object, err := newStoredObject(testBlobKey(89), "test-version-a", 7)
	if err != nil {
		t.Fatal("construct test object")
	}
	body := newBlockingContextReadCloser()
	client.getResult = s3GetResult{body: body, version: object.version, size: object.ciphertextSize}
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
	})
	if err != nil {
		t.Fatal("construct S3 store")
	}
	t.Cleanup(func() { _ = store.Close() })

	reader, err := store.Open(context.Background(), object)
	if err != nil {
		t.Fatal("open S3 object")
	}
	readResult := make(chan error, 1)
	go func() {
		_, readErr := reader.Read(make([]byte, 1))
		readResult <- readErr
	}()
	select {
	case <-body.readStarted:
	case <-time.After(time.Second):
		t.Fatal("S3 body Read did not start")
	}

	closeResult := make(chan error, 1)
	go func() { closeResult <- reader.Close() }()
	select {
	case closeErr := <-closeResult:
		if closeErr != nil {
			t.Fatalf("close blocked S3 reader: %v", closeErr)
		}
	case <-time.After(time.Second):
		t.Fatal("S3 reader Close waited for a blocked body Read")
	}
	select {
	case <-readResult:
	case <-time.After(time.Second):
		t.Fatal("S3 body Read did not unblock after reader Close")
	}
	if body.closeCallCount() != 1 {
		t.Fatalf("body Close calls = %d, want 1", body.closeCallCount())
	}
	if err := reader.Close(); err != nil {
		t.Fatal("close S3 reader twice")
	}
	if body.closeCallCount() != 1 {
		t.Fatalf("body Close calls after duplicate close = %d, want 1", body.closeCallCount())
	}
}

func TestS3ReaderSerializesConcurrentReadsAndCloseInterrupts(t *testing.T) {
	client := newStreamingGetS3Client()
	object, err := newStoredObject(testBlobKey(90), "test-version-a", 7)
	if err != nil {
		t.Fatal("construct test object")
	}
	body := newSerializedReadCloser()
	client.getResult = s3GetResult{body: body, version: object.version, size: object.ciphertextSize}
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
	})
	if err != nil {
		t.Fatal("construct S3 store")
	}
	t.Cleanup(func() { _ = store.Close() })

	reader, err := store.Open(context.Background(), object)
	if err != nil {
		t.Fatal("open S3 object")
	}
	firstResult := make(chan error, 1)
	go func() {
		_, readErr := reader.Read(make([]byte, 1))
		firstResult <- readErr
	}()
	select {
	case call := <-body.readEntered:
		if call != 1 {
			t.Fatalf("first body Read call = %d, want 1", call)
		}
	case <-time.After(time.Second):
		t.Fatal("first S3 body Read did not start")
	}

	secondResult := make(chan error, 1)
	go func() {
		_, readErr := reader.Read(make([]byte, 1))
		secondResult <- readErr
	}()
	select {
	case call := <-body.readEntered:
		t.Fatalf("concurrent body Read entered as call %d before first completed", call)
	case <-time.After(100 * time.Millisecond):
	}

	closeResult := make(chan error, 1)
	go func() { closeResult <- reader.Close() }()
	select {
	case closeErr := <-closeResult:
		if closeErr != nil {
			t.Fatalf("close blocked S3 reader: %v", closeErr)
		}
	case <-time.After(time.Second):
		t.Fatal("S3 reader Close waited for a serialized body Read")
	}
	select {
	case <-firstResult:
	case <-time.After(time.Second):
		t.Fatal("first S3 body Read did not finish after Close")
	}
	select {
	case <-secondResult:
	case <-time.After(time.Second):
		t.Fatal("second S3 body Read did not finish after Close")
	}
	if body.maxConcurrentReads() != 1 {
		t.Fatalf("maximum concurrent body Reads = %d, want 1", body.maxConcurrentReads())
	}
}

func TestS3BlobStoreCloseReopenRetainsSealedStage(t *testing.T) {
	client := newRecordingS3Client()
	stageRoot := testFilesystemRoot(t)
	store, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: stageRoot, client: client})
	if err != nil {
		t.Fatal("construct first S3 restart fixture")
	}
	stage, err := store.Begin(context.Background(), mustStageLimit())
	if err != nil {
		t.Fatal("begin sealed restart stage")
	}
	if _, err := stage.Write([]byte("sealed restart stage")); err != nil {
		t.Fatal("write sealed restart stage")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("seal restart stage")
	}
	id := stage.ID()
	if err := store.Close(); err != nil {
		t.Fatal("close first S3 restart fixture")
	}
	restarted, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: stageRoot, client: client})
	if err != nil {
		t.Fatal("reopen S3 sealed-stage fixture")
	}
	t.Cleanup(func() { _ = restarted.Close() })
	resumed, err := restarted.Resume(context.Background(), id)
	if err != nil {
		t.Fatal("resume exact sealed stage after close/reopen")
	}
	if err := resumed.Abort(context.Background()); err != nil {
		t.Fatal("abort resumed sealed stage")
	}
	if _, err := restarted.Resume(context.Background(), id); !errors.Is(err, ErrNotFound) {
		t.Fatal("aborted reopened sealed stage remains")
	}
}

// TestRepositoryS3StageReceiptSurvivesAuthenticatedReadback proves the local
// sealed receipt remains available through the repository's authenticated
// read-back and only disappears after the available transaction succeeds.
func TestRepositoryS3StageReceiptSurvivesAuthenticatedReadback(t *testing.T) {
	client := newRecordingS3Client()
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
	})
	if err != nil {
		t.Fatal("new S3 blob store rejected valid stage receipt fixture")
	}
	t.Cleanup(func() { _ = store.Close() })
	ref := testAttachmentRef(t, "8.71")
	base := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	base.addRemote(ref, 1)
	base.setSource(ref, testPartRequest(ref), descriptor)
	var observed StageID
	ledger := &availableStageObservationLedger{
		memoryAttachmentLedger: base,
		observe: func(stage StageID) error {
			observed = stage
			_, resumeErr := store.Resume(context.Background(), stage)
			return resumeErr
		},
	}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger,
		source: &testPartSource{payload: []byte("authenticated S3 readback"), descriptor: descriptor, completeDigest: true},
		blobs:  store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("repository removed S3 local receipt before available transaction")
	}
	if observed == (StageID{}) {
		t.Fatal("repository did not observe the published S3 stage")
	}
	if _, err := store.Resume(context.Background(), observed); !errors.Is(err, ErrNotFound) {
		t.Fatal("repository retained S3 local receipt after available transaction")
	}
}

type availableStageObservationLedger struct {
	*memoryAttachmentLedger
	observe func(StageID) error
}

func (l *availableStageObservationLedger) available(ref AttachmentRef, token claimToken, value publication) error {
	if err := l.memoryAttachmentLedger.available(ref, token, value); err != nil {
		return err
	}
	if l.observe == nil {
		return nil
	}
	return l.observe(value.stage)
}

// TestRepositoryReconcileReleasesS3StageOnlyAfterAvailable covers the crash
// boundary after a successful S3 Commit but before the first available
// transaction. The sealed receipt survives the failed caller attempt and is
// reclaimed idempotently only when reconciliation authenticates and commits
// availability.
func TestRepositoryReconcileReleasesS3StageOnlyAfterAvailable(t *testing.T) {
	client := newRecordingS3Client()
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
	})
	if err != nil {
		t.Fatal("new S3 blob store rejected reconciliation fixture")
	}
	t.Cleanup(func() { _ = store.Close() })
	ref := testAttachmentRef(t, "8.72")
	base := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	base.addRemote(ref, 1)
	base.setSource(ref, testPartRequest(ref), descriptor)
	ledger := &reconcileAvailableLedger{memoryAttachmentLedger: base, reject: true}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger,
		source: &testPartSource{payload: []byte("reconcile sealed S3 receipt"), descriptor: descriptor, completeDigest: true},
		blobs:  store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTestWithMaintenanceStopped(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrConflict) {
		t.Fatal("fixture did not fail after S3 commit before availability")
	}
	stage := publishingStageID(t, base, ref)
	if _, err := store.Resume(context.Background(), stage); err != nil {
		t.Fatal("failed availability removed the sealed S3 receipt")
	}
	ledger.reject = false
	if _, err := repository.reconcile(context.Background()); err != nil {
		t.Fatal("reconciliation did not authenticate and make S3 publication available")
	}
	if _, err := store.Resume(context.Background(), stage); !errors.Is(err, ErrNotFound) {
		t.Fatal("reconciliation retained sealed S3 receipt after available transaction")
	}
	// A second lifecycle pass must be harmless after the idempotent release.
	if _, err := repository.reconcile(context.Background()); err != nil {
		t.Fatal("repeated reconciliation was not idempotent after S3 stage release")
	}
}

// TestRepositoryPurgeReleasesS3PublishedStageAfterAbsenceProof keeps account
// purge on the same sealed-stage boundary as normal reconciliation: the
// exact object must be deleted and checked absent before its local receipt is
// discarded. A pre-fix purge leaked this committed stage until global grace.
func TestRepositoryPurgeReleasesS3PublishedStageAfterAbsenceProof(t *testing.T) {
	client := newRecordingS3Client()
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
	})
	if err != nil {
		t.Fatal("new S3 blob store rejected purge fixture")
	}
	t.Cleanup(func() { _ = store.Close() })
	ref := testAttachmentRef(t, "8.75")
	base := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	base.addRemote(ref, 1)
	base.setSource(ref, testPartRequest(ref), descriptor)
	ledger := &reconcileAvailableLedger{memoryAttachmentLedger: base, reject: true}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger,
		source: &testPartSource{payload: []byte("purge retained S3 stage"), descriptor: descriptor, completeDigest: true},
		blobs:  store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTestWithMaintenanceStopped(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrConflict) {
		t.Fatal("fixture did not fail availability after committed S3 object")
	}
	stage := publishingStageID(t, base, ref)
	if _, err := store.Resume(context.Background(), stage); err != nil {
		t.Fatal("fixture lost the sealed receipt before purge")
	}
	result, err := repository.purgeAccount(context.Background(), ref.account)
	if err != nil || result.Deleted != 1 || result.DiscardedStages != 1 || result.Remaining != 0 {
		t.Fatal("purge did not delete the exact object and release its sealed receipt")
	}
	if _, err := store.Resume(context.Background(), stage); !errors.Is(err, ErrNotFound) {
		t.Fatal("purge retained sealed S3 stage after exact object absence proof")
	}
}

type reconcileAvailableLedger struct {
	*memoryAttachmentLedger
	reject bool
}

func (l *reconcileAvailableLedger) available(ref AttachmentRef, token claimToken, value publication) error {
	if l.reject {
		return ErrConflict
	}
	return l.memoryAttachmentLedger.available(ref, token, value)
}

func publishingStageID(t *testing.T, ledger *memoryAttachmentLedger, ref AttachmentRef) StageID {
	t.Helper()
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	binding := ledger.bindings[ref]
	if binding == nil || binding.publish == nil || binding.publish.stage == (StageID{}) {
		t.Fatal("publishing stage fixture missing")
	}
	return binding.publish.stage
}

// TestS3BlobStoreMultipartThresholdAndAbort holds the adapter to the fixed
// serialized-ciphertext split.  A terminal part error must abort the private
// MPU without making an object available.
func TestS3BlobStoreMultipartThresholdAndAbort(t *testing.T) {
	client := newRecordingS3Client()
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
	})
	if err != nil {
		t.Fatal("new S3 blob store rejected a valid test configuration")
	}
	t.Cleanup(func() { _ = store.Close() })

	limit, _ := NewStageLimit(uint64(s3MultipartThreshold + 1))
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("S3 stage begin failed")
	}
	if _, err := stage.Write(bytes.Repeat([]byte{'x'}, int(s3MultipartThreshold+1))); err != nil {
		t.Fatal("S3 stage write failed")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("S3 stage seal failed")
	}
	client.failPart = 2
	if _, err := stage.Commit(context.Background(), testBlobKey(82)); !errors.Is(err, ErrUnavailable) {
		t.Fatal("S3 multipart terminal failure did not stay unavailable")
	}
	if client.multipartCreates != 1 || client.multipartAborts != 1 || client.multipartCompletes != 0 {
		t.Fatal("S3 failed multipart was not aborted exactly once")
	}
}

func TestS3BlobStoreMultipartChecksumsAndConditionalComplete(t *testing.T) {
	client := newRecordingS3Client()
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
	})
	if err != nil {
		t.Fatal("new S3 blob store rejected multipart fixture")
	}
	t.Cleanup(func() { _ = store.Close() })
	payload := bytes.Repeat([]byte{'x'}, int(s3MultipartThreshold+1))
	limit, _ := NewStageLimit(uint64(len(payload)))
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("S3 multipart stage begin failed")
	}
	if _, err := stage.Write(payload); err != nil {
		t.Fatal("S3 multipart stage write failed")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("S3 multipart stage seal failed")
	}
	key := testBlobKey(83)
	if _, err := stage.Commit(context.Background(), key); err != nil {
		t.Fatal("S3 multipart commit failed")
	}
	if _, err := store.Resume(context.Background(), stage.ID()); err != nil {
		t.Fatal("S3 multipart commit removed its sealed local receipt before repository availability")
	}
	if client.singlePuts != 0 || client.multipartCreates != 1 || client.multipartCompletes != 1 || client.multipartAborts != 0 || client.uploadedParts != 2 || !client.sawConditionalComplete || !client.sawCompositeChecksum {
		t.Fatal("S3 multipart publication did not use fixed conditional checksum contract")
	}
	client.mu.Lock()
	object := client.objects[store.objectKey(key)]
	var parts [][32]byte
	for _, upload := range client.uploads {
		for _, part := range upload.parts {
			parts = append(parts, sha256.Sum256(part.body))
		}
	}
	client.mu.Unlock()
	whole := sha256.Sum256(payload)
	if object.checksum != s3CompositeChecksum([][32]byte{sha256.Sum256(payload[:s3MultipartThreshold]), sha256.Sum256(payload[s3MultipartThreshold:])}) || object.checksum == base64.StdEncoding.EncodeToString(whole[:]) || len(parts) != 0 {
		t.Fatal("multipart stored checksum was not the exact provider composite contract")
	}
}

func TestS3BlobStoreMultipartConflictRestartsWholeSealedStage(t *testing.T) {
	client := newRecordingS3Client()
	client.completeConflictOnce = true
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
		jitter: func(time.Duration) time.Duration { return 0 },
	})
	if err != nil {
		t.Fatal("new S3 blob store rejected restart fixture")
	}
	t.Cleanup(func() { _ = store.Close() })
	payload := bytes.Repeat([]byte{'x'}, int(s3MultipartThreshold+1))
	limit, _ := NewStageLimit(uint64(len(payload)))
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("S3 restart stage begin failed")
	}
	if _, err := stage.Write(payload); err != nil {
		t.Fatal("S3 restart stage write failed")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("S3 restart stage seal failed")
	}
	if _, err := stage.Commit(context.Background(), testBlobKey(84)); err != nil {
		t.Fatal("S3 multipart conflict was not restarted from the sealed stage")
	}
	if client.multipartCreates != 2 || client.multipartAborts != 1 || client.multipartCompletes != 1 || client.uploadedParts != 4 {
		t.Fatal("S3 multipart conflict did not abort and replay the full stage exactly once")
	}
}

func TestS3BlobStoreMultipartStopsAfterThreeWholeAttempts(t *testing.T) {
	client := newRecordingS3Client()
	client.retryableCreates = s3MaxAttempts
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
		jitter: func(cap time.Duration) time.Duration { return cap / 2 },
	})
	if err != nil {
		t.Fatal("new S3 blob store rejected retry fixture")
	}
	t.Cleanup(func() { _ = store.Close() })
	payload := bytes.Repeat([]byte{'x'}, int(s3MultipartThreshold+1))
	limit, _ := NewStageLimit(uint64(len(payload)))
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("S3 retry stage begin failed")
	}
	if _, err := stage.Write(payload); err != nil {
		t.Fatal("S3 retry stage write failed")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("S3 retry stage seal failed")
	}
	if _, err := stage.Commit(context.Background(), testBlobKey(85)); !errors.Is(err, ErrUnavailable) {
		t.Fatal("S3 retry exhaustion did not become unavailable")
	}
	if client.multipartCreates != s3MaxAttempts || client.multipartAborts != 0 {
		t.Fatal("S3 multipart retry exceeded the three whole-attempt boundary")
	}
}

func TestS3RetryDelayHonorsRetryAfterWithoutChangingJitterCaps(t *testing.T) {
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: newRecordingS3Client(),
		jitter: func(cap time.Duration) time.Duration { return cap / 2 },
	})
	if err != nil {
		t.Fatal("new S3 blob store rejected retry-delay fixture")
	}
	t.Cleanup(func() { _ = store.Close() })
	if got := store.retryDelay(s3Failure{kind: s3FailureRetryable, retryAfter: 2 * time.Second}, 250*time.Millisecond); got != 2*time.Second {
		t.Fatal("S3 retry-after was not honored")
	}
	if got := store.retryDelay(s3Failure{kind: s3FailureRetryable}, time.Second); got != 500*time.Millisecond {
		t.Fatal("S3 retry jitter fell outside the required lower-half range")
	}
}

func TestS3BlobStoreProbeRequiresVersioningAndConditionalPut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client *recordingS3Client
		want   error
	}{
		{name: "enabled conditional", client: newRecordingS3Client()},
		{name: "versioning suspended", client: &recordingS3Client{versioning: s3VersioningSuspended, objects: make(map[string]recordedS3Object), uploads: make(map[string]*recordedS3Upload)}, want: ErrUnavailable},
		{name: "conditional ignored", client: &recordingS3Client{versioning: s3VersioningEnabled, ignoreConditional: true, objects: make(map[string]recordedS3Object), uploads: make(map[string]*recordedS3Upload)}, want: ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := newS3BlobStore(s3BlobStoreConfig{
				bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: tc.client,
			})
			if err != nil {
				t.Fatal("new S3 blob store rejected probe fixture")
			}
			t.Cleanup(func() { _ = store.Close() })
			err = store.Probe(context.Background())
			if tc.want == nil && err != nil {
				t.Fatal("S3 probe rejected enabled conditional fixture")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatal("S3 probe accepted an unsafe capability fixture")
			}
		})
	}
}

// TestS3ProbeReconcilesStaleProbeObjectsAndMultipartUploads keeps capability
// probes from becoming their own unmanaged storage leak after a process dies
// between the test write and exact cleanup. The probe namespace is bounded and
// only entries past the ordinary 15-minute stage grace may be removed.
func TestS3ProbeReconcilesStaleProbeObjectsAndMultipartUploads(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	client := newRecordingS3Client()
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
		now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal("new S3 blob store rejected stale probe fixture")
	}
	t.Cleanup(func() { _ = store.Close() })
	key := s3ProbePrefix + strings.Repeat("a", 64)
	client.mu.Lock()
	client.objects[key] = recordedS3Object{version: "stale-probe-version", body: []byte("probe"), created: now.Add(-attachmentStageGrace - time.Second)}
	client.uploads["stale-probe-upload"] = &recordedS3Upload{key: key, created: now.Add(-attachmentStageGrace - time.Second), parts: make(map[int32]recordedS3Part)}
	client.mu.Unlock()
	if err := store.Probe(context.Background()); err != nil {
		t.Fatal("S3 probe did not reconcile stale capability evidence")
	}
	client.mu.Lock()
	_, objectRemaining := client.objects[key]
	_, uploadRemaining := client.uploads["stale-probe-upload"]
	client.mu.Unlock()
	if objectRemaining || uploadRemaining {
		t.Fatal("S3 probe retained stale capability object or MPU")
	}
}

// TestS3ReadyRevalidatesVersioning proves every readiness check repeats the
// capability contract; a bucket whose versioning changes after startup cannot
// continue to report a usable attachment backend.
func TestS3ReadyRevalidatesVersioning(t *testing.T) {
	client := newRecordingS3Client()
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
	})
	if err != nil {
		t.Fatal("new S3 blob store rejected readiness fixture")
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Ready(context.Background()); err != nil {
		t.Fatal("initial S3 readiness failed")
	}
	client.versioning = s3VersioningSuspended
	if err := store.Ready(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatal("S3 readiness did not revalidate bucket versioning")
	}
}

// TestS3VisitManagedCarriesExactVersionAndMultipartBlob proves that the
// private managed enumeration gives repository policy an exact object receipt
// and opaque BlobKey for an MPU without leaking a bucket key or upload ID.
func TestS3VisitManagedCarriesExactVersionAndMultipartBlob(t *testing.T) {
	client := newRecordingS3Client()
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
	})
	if err != nil {
		t.Fatal("new S3 blob store rejected managed-entry fixture")
	}
	t.Cleanup(func() { _ = store.Close() })
	objectKey := testBlobKey(86)
	multipartKey := testBlobKey(87)
	client.mu.Lock()
	client.objects[store.objectKey(objectKey)] = recordedS3Object{version: "managed-version", body: []byte("ciphertext"), created: time.Now().UTC(), checksum: "checksum"}
	client.uploads["managed-upload"] = &recordedS3Upload{key: store.objectKey(multipartKey), created: time.Now().UTC(), parts: make(map[int32]recordedS3Part)}
	client.mu.Unlock()
	var object, multipart ManagedEntry
	if err := store.VisitManaged(context.Background(), func(entry ManagedEntry) error {
		switch entry.kind {
		case managedObject:
			object = entry
		case managedMultipart:
			multipart = entry
		}
		return nil
	}); err != nil {
		t.Fatal("visit managed S3 entries")
	}
	if object.kind != managedObject || object.obj.key != objectKey || object.obj.version != "managed-version" || object.createdAt.IsZero() {
		t.Fatal("managed S3 object omitted its exact version receipt")
	}
	if multipart.kind != managedMultipart || multipart.blob != multipartKey || multipart.id == (StageID{}) || multipart.createdAt.IsZero() {
		t.Fatal("managed S3 MPU omitted opaque BlobKey/age identity")
	}
}

// TestS3ManagedMultipartTraversalSkipsForeignKeysAndRefusesForeignCursors
// covers providers whose multipart prefix filter omits managed uploads. The
// unprefixed fallback may observe a foreign key, but it neither exposes nor
// deletes it and never persists its marker as a durable continuation.
func TestS3ManagedMultipartTraversalSkipsForeignKeysAndRefusesForeignCursors(t *testing.T) {
	created := time.Unix(1_700_000_000, 0).UTC()
	t.Run("untruncated foreign entries are skipped", func(t *testing.T) {
		client := newRecordingS3Client()
		store, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client})
		if err != nil {
			t.Fatal("construct unprefixed multipart fixture")
		}
		t.Cleanup(func() { _ = store.Close() })
		managed := testBlobKey(188)
		client.mu.Lock()
		client.uploads["foreign-before"] = &recordedS3Upload{key: "aa-foreign-mpu", created: created, parts: make(map[int32]recordedS3Part)}
		client.uploads["managed-upload"] = &recordedS3Upload{key: store.objectKey(managed), created: created, parts: make(map[int32]recordedS3Part)}
		client.uploads["foreign-after"] = &recordedS3Upload{key: "zz-foreign-mpu", created: created, parts: make(map[int32]recordedS3Part)}
		client.mu.Unlock()
		var entries []ManagedEntry
		if err := store.VisitManaged(context.Background(), func(entry ManagedEntry) error {
			if entry.kind == managedMultipart {
				entries = append(entries, entry)
			}
			return nil
		}); err != nil {
			t.Fatal("visit managed multipart entries with foreign siblings")
		}
		if len(entries) != 1 || entries[0].blob != managed {
			t.Fatal("unprefixed multipart traversal exposed a foreign upload")
		}
		if err := store.Discard(context.Background(), entries[0]); err != nil {
			t.Fatal("discard exact managed multipart entry")
		}
		client.mu.Lock()
		_, before := client.uploads["foreign-before"]
		_, after := client.uploads["foreign-after"]
		_, managedRemaining := client.uploads["managed-upload"]
		client.mu.Unlock()
		if !before || !after || managedRemaining {
			t.Fatal("multipart traversal removed a foreign upload or retained the managed upload")
		}
	})
	t.Run("foreign continuation is not durable", func(t *testing.T) {
		client := newRecordingS3Client()
		store, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client})
		if err != nil {
			t.Fatal("construct foreign continuation fixture")
		}
		t.Cleanup(func() { _ = store.Close() })
		client.mu.Lock()
		for index := uint64(0); index <= attachmentReconcileBatch; index++ {
			marker := strconv.FormatUint(index, 10)
			client.uploads["private-"+marker] = &recordedS3Upload{key: "aa-private-marker-" + marker, created: created, parts: make(map[int32]recordedS3Part)}
		}
		client.uploads["managed-after"] = &recordedS3Upload{key: store.objectKey(testBlobKey(189)), created: created, parts: make(map[int32]recordedS3Part)}
		client.mu.Unlock()
		cursor, err := store.encodeManagedScanCursor(s3ManagedScanCursor{phase: s3ManagedScanMultipart})
		if err != nil {
			t.Fatal("encode initial multipart cursor")
		}
		next, err := store.visitManagedPage(context.Background(), cursor, 1, func(ManagedEntry) error { return nil })
		if !errors.Is(err, ErrUnavailable) || len(next) != 0 || strings.Contains(err.Error(), "private-marker") {
			t.Fatal("foreign multipart continuation escaped into reconciliation state")
		}
		ledger := newMemoryAttachmentLedger(100 << 20)
		repository, err := newAttachmentRepository(repositoryDependencies{ledger: ledger, source: &lockedPartSource{}, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}})
		if err != nil {
			t.Fatal("construct foreign continuation repository")
		}
		var reconcileErr error
		for scan := 0; scan < 4; scan++ {
			_, reconcileErr = repository.reconcile(context.Background())
			if reconcileErr != nil {
				break
			}
		}
		if !errors.Is(reconcileErr, ErrUnavailable) || strings.Contains(reconcileErr.Error(), "private-marker") {
			t.Fatal("foreign multipart marker did not remain a private cleanup obligation")
		}
		persisted, err := ledger.managedScanCursor(context.Background(), store.managedScanScope())
		if err != nil || strings.Contains(string(persisted), "private-marker") {
			t.Fatal("foreign multipart marker entered the durable reconciliation cursor")
		}
		tampered := append([]byte(nil), cursor...)
		tampered[0] ^= 1
		if _, err := store.visitManagedPage(context.Background(), tampered, 1, func(ManagedEntry) error { return nil }); !errors.Is(err, ErrCorrupt) {
			t.Fatal("multipart pager accepted a tampered cursor")
		}
		if _, err := store.visitManagedPage(context.Background(), make([]byte, managedScanCursorMaximumBytes+1), 1, func(ManagedEntry) error { return nil }); !errors.Is(err, ErrCorrupt) {
			t.Fatal("multipart pager accepted an oversized cursor")
		}
	})
}

// TestS3ManagedPagerContinuesAcrossVersionsMultipartAndWraps verifies the
// reconciler-only pager uses S3's independent version/upload markers instead
// of process-local receipts. One-entry pages cross the version/MPU phase
// boundary, then return an empty cursor only at complete namespace EOF.
func TestS3ManagedPagerContinuesAcrossVersionsMultipartAndWraps(t *testing.T) {
	client := newRecordingS3Client()
	store, err := newS3BlobStore(s3BlobStoreConfig{
		bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: client,
	})
	if err != nil {
		t.Fatal("new S3 blob store rejected managed pager fixture")
	}
	t.Cleanup(func() { _ = store.Close() })
	firstKey, secondKey, multipartKey := testBlobKey(88), testBlobKey(89), testBlobKey(90)
	created := time.Unix(1_700_000_000, 0).UTC()
	client.mu.Lock()
	client.objects[store.objectKey(firstKey)] = recordedS3Object{version: "managed-page-version-a", body: []byte("one"), created: created}
	client.objects[store.objectKey(secondKey)] = recordedS3Object{version: "managed-page-version-b", body: []byte("two"), created: created}
	client.uploads["managed-page-upload"] = &recordedS3Upload{key: store.objectKey(multipartKey), created: created, parts: make(map[int32]recordedS3Part)}
	client.mu.Unlock()
	page := func(after []byte) ([]ManagedEntry, []byte) {
		entries := make([]ManagedEntry, 0, 1)
		next, pageErr := store.visitManagedPage(context.Background(), after, 1, func(entry ManagedEntry) error {
			entries = append(entries, entry)
			return nil
		})
		if pageErr != nil {
			t.Fatal("S3 managed pager failed")
		}
		return entries, next
	}
	first, cursor := page(nil)
	if len(first) != 1 || first[0].kind != managedObject || len(cursor) == 0 {
		t.Fatal("S3 managed pager did not return its first version page")
	}
	second, cursor := page(cursor)
	if len(second) != 1 || second[0].kind != managedObject || second[0].obj.key == first[0].obj.key || len(cursor) == 0 {
		t.Fatal("S3 managed pager did not continue across the bounded version page")
	}
	multipart, eof := page(cursor)
	if len(multipart) != 1 || multipart[0].kind != managedMultipart || len(eof) != 0 {
		t.Fatal("S3 managed pager did not cross to MPU phase before EOF")
	}
	wrapped, wrapCursor := page(eof)
	if len(wrapped) != 1 || wrapped[0].kind != managedObject || !sameStoredObject(wrapped[0].obj, first[0].obj) || len(wrapCursor) == 0 {
		t.Fatal("S3 managed pager did not wrap after complete MPU EOF")
	}
}

// recordingS3Client is a deliberately small in-process transport.  It stores
// only synthetic test ciphertext, and every assertion above reports a stable
// behavior label rather than request values or opaque identifiers.
type recordingS3Client struct {
	mu sync.Mutex

	singlePuts, multipartCreates, multipartCompletes, multipartAborts  int
	uploadedParts                                                      int
	sawIfNoneMatch, sawChecksum, sawExactVersionDelete                 bool
	sawConditionalComplete, sawCompositeChecksum, completeConflictOnce bool
	retryableCreates                                                   int
	failPart                                                           int32
	versioning                                                         s3BucketVersioning
	ignoreConditional                                                  bool
	objects                                                            map[string]recordedS3Object
	uploads                                                            map[string]*recordedS3Upload
	next                                                               uint64
}

type streamingGetS3Client struct {
	*recordingS3Client
	getResult   s3GetResult
	getErrors   []error
	getContexts []context.Context
}

func newStreamingGetS3Client() *streamingGetS3Client {
	return &streamingGetS3Client{recordingS3Client: newRecordingS3Client()}
}

func (s *streamingGetS3Client) GetObject(ctx context.Context, _ s3GetRequest) (s3GetResult, error) {
	s.getContexts = append(s.getContexts, ctx)
	if len(s.getErrors) > 0 {
		err := s.getErrors[0]
		s.getErrors = s.getErrors[1:]
		return s3GetResult{}, err
	}
	if body, ok := s.getResult.body.(*contextTrackingReadCloser); ok {
		body.ctx = ctx
	}
	if body, ok := s.getResult.body.(*blockingContextReadCloser); ok {
		body.ctx = ctx
	}
	if body, ok := s.getResult.body.(*serializedReadCloser); ok {
		body.ctx = ctx
	}
	return s.getResult, nil
}

type contextTrackingReadCloser struct {
	ctx        context.Context
	payload    []byte
	reader     *bytes.Reader
	closeCalls int
}

type blockingContextReadCloser struct {
	ctx         context.Context
	readStarted chan struct{}
	startOnce   sync.Once
	mu          sync.Mutex
	closeCalls  int
}

type serializedReadCloser struct {
	ctx         context.Context
	readEntered chan int
	release     chan struct{}
	closeOnce   sync.Once
	mu          sync.Mutex
	readCalls   int
	active      int
	maxActive   int
}

func newSerializedReadCloser() *serializedReadCloser {
	return &serializedReadCloser{readEntered: make(chan int, 4), release: make(chan struct{})}
}

func (r *serializedReadCloser) Read([]byte) (int, error) {
	r.mu.Lock()
	r.readCalls++
	call := r.readCalls
	r.active++
	if r.active > r.maxActive {
		r.maxActive = r.active
	}
	r.mu.Unlock()
	r.readEntered <- call
	<-r.release
	r.mu.Lock()
	r.active--
	r.mu.Unlock()
	return 0, r.ctx.Err()
}

func (r *serializedReadCloser) Close() error {
	r.closeOnce.Do(func() { close(r.release) })
	return nil
}

func (r *serializedReadCloser) maxConcurrentReads() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxActive
}

func newBlockingContextReadCloser() *blockingContextReadCloser {
	return &blockingContextReadCloser{readStarted: make(chan struct{})}
}

func (r *blockingContextReadCloser) Read([]byte) (int, error) {
	r.startOnce.Do(func() { close(r.readStarted) })
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func (r *blockingContextReadCloser) Close() error {
	r.mu.Lock()
	r.closeCalls++
	r.mu.Unlock()
	return nil
}

func (r *blockingContextReadCloser) closeCallCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closeCalls
}

func (r *contextTrackingReadCloser) Read(value []byte) (int, error) {
	if r.ctx != nil {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
	}
	if r.reader == nil {
		r.reader = bytes.NewReader(r.payload)
	}
	return r.reader.Read(value)
}

func (r *contextTrackingReadCloser) Close() error {
	r.closeCalls++
	return nil
}

type recordedS3Object struct {
	version  string
	body     []byte
	created  time.Time
	checksum string
}

type recordedS3Upload struct {
	key     string
	created time.Time
	parts   map[int32]recordedS3Part
}

type recordedS3Part struct {
	body     []byte
	checksum string
}

func newRecordingS3Client() *recordingS3Client {
	return &recordingS3Client{versioning: s3VersioningEnabled, objects: make(map[string]recordedS3Object), uploads: make(map[string]*recordedS3Upload)}
}

func (s *recordingS3Client) BucketVersioning(context.Context, string) (s3BucketVersioning, error) {
	return s.versioning, nil
}

func (s *recordingS3Client) PutObject(_ context.Context, request s3PutRequest) (s3PutResult, error) {
	value, err := io.ReadAll(request.body)
	if err != nil || uint64(len(value)) != request.size {
		return s3PutResult{}, s3Failure{kind: s3FailureCorrupt}
	}
	digest := sha256.Sum256(value)
	if !request.ifNoneMatch || request.checksum != base64.StdEncoding.EncodeToString(digest[:]) {
		return s3PutResult{}, s3Failure{kind: s3FailureCorrupt}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.objects[request.key]; exists && !s.ignoreConditional {
		return s3PutResult{}, s3Failure{kind: s3FailurePrecondition}
	}
	s.singlePuts++
	s.sawIfNoneMatch, s.sawChecksum = true, true
	s.next++
	version := "test-version-" + string(rune('a'+s.next))
	s.objects[request.key] = recordedS3Object{version: version, body: append([]byte(nil), value...), created: time.Unix(1_700_000_000, 0).UTC(), checksum: request.checksum}
	return s3PutResult{version: version}, nil
}

func (s *recordingS3Client) CreateMultipart(_ context.Context, request s3CreateMultipartRequest) (s3CreateMultipartResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.multipartCreates++
	if s.retryableCreates > 0 {
		s.retryableCreates--
		return s3CreateMultipartResult{}, s3Failure{kind: s3FailureRetryable}
	}
	s.next++
	id := "test-upload-" + string(rune('a'+s.next))
	s.uploads[id] = &recordedS3Upload{key: request.key, created: time.Now().UTC(), parts: make(map[int32]recordedS3Part)}
	return s3CreateMultipartResult{uploadID: id}, nil
}

func (s *recordingS3Client) UploadPart(_ context.Context, request s3UploadPartRequest) (s3UploadPartResult, error) {
	if request.number == s.failPart {
		return s3UploadPartResult{}, s3Failure{kind: s3FailureUnknown}
	}
	value, err := io.ReadAll(request.body)
	if err != nil || uint64(len(value)) != request.size {
		return s3UploadPartResult{}, s3Failure{kind: s3FailureCorrupt}
	}
	digest := sha256.Sum256(value)
	checksum := base64.StdEncoding.EncodeToString(digest[:])
	if checksum != request.checksum {
		return s3UploadPartResult{}, s3Failure{kind: s3FailureCorrupt}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	upload := s.uploads[request.uploadID]
	if upload == nil || upload.key != request.key {
		return s3UploadPartResult{}, s3Failure{kind: s3FailureNotFound}
	}
	upload.parts[request.number] = recordedS3Part{body: append([]byte(nil), value...), checksum: checksum}
	s.uploadedParts++
	return s3UploadPartResult{etag: "opaque-test-etag", checksum: checksum}, nil
}

func (s *recordingS3Client) CompleteMultipart(_ context.Context, request s3CompleteMultipartRequest) (s3CompleteMultipartResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	upload := s.uploads[request.uploadID]
	if upload == nil || upload.key != request.key {
		return s3CompleteMultipartResult{}, s3Failure{kind: s3FailureNotFound}
	}
	if !request.ifNoneMatch {
		return s3CompleteMultipartResult{}, s3Failure{kind: s3FailureCorrupt}
	}
	s.sawConditionalComplete = true
	if s.completeConflictOnce {
		s.completeConflictOnce = false
		return s3CompleteMultipartResult{}, s3Failure{kind: s3FailureConditionalConflict}
	}
	if _, exists := s.objects[request.key]; exists {
		return s3CompleteMultipartResult{}, s3Failure{kind: s3FailurePrecondition}
	}
	parts := make([][32]byte, 0, len(request.parts))
	var body []byte
	for index, part := range request.parts {
		if part.number != int32(index+1) {
			return s3CompleteMultipartResult{}, s3Failure{kind: s3FailureCorrupt}
		}
		stored, found := upload.parts[part.number]
		if !found || stored.checksum != part.checksum || part.etag == "" {
			return s3CompleteMultipartResult{}, s3Failure{kind: s3FailureCorrupt}
		}
		digest := sha256.Sum256(stored.body)
		parts = append(parts, digest)
		body = append(body, stored.body...)
	}
	if uint64(len(body)) != request.size {
		return s3CompleteMultipartResult{}, s3Failure{kind: s3FailureCorrupt}
	}
	s.next++
	version := "test-version-" + string(rune('a'+s.next))
	checksum := s3CompositeChecksum(parts)
	s.sawCompositeChecksum = true
	s.objects[request.key] = recordedS3Object{version: version, body: body, created: time.Unix(1_700_000_000, 0).UTC(), checksum: checksum}
	delete(s.uploads, request.uploadID)
	s.multipartCompletes++
	return s3CompleteMultipartResult{version: version, checksum: checksum}, nil
}

func (s *recordingS3Client) AbortMultipart(_ context.Context, request s3AbortMultipartRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, found := s.uploads[request.uploadID]; !found {
		return s3Failure{kind: s3FailureNotFound}
	}
	delete(s.uploads, request.uploadID)
	s.multipartAborts++
	return nil
}

func (s *recordingS3Client) HeadObject(_ context.Context, request s3HeadRequest) (s3HeadResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	object, found := s.objects[request.key]
	if !found || object.version != request.version {
		return s3HeadResult{}, s3Failure{kind: s3FailureNotFound}
	}
	return s3HeadResult{version: object.version, size: uint64(len(object.body)), created: object.created, checksum: object.checksum}, nil
}

func (s *recordingS3Client) GetObject(_ context.Context, request s3GetRequest) (s3GetResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	object, found := s.objects[request.key]
	if !found || object.version != request.version {
		return s3GetResult{}, s3Failure{kind: s3FailureNotFound}
	}
	return s3GetResult{body: io.NopCloser(bytes.NewReader(append([]byte(nil), object.body...))), version: object.version, size: uint64(len(object.body))}, nil
}

func (s *recordingS3Client) DeleteObject(_ context.Context, request s3DeleteRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	object, found := s.objects[request.key]
	if !found || object.version != request.version {
		return s3Failure{kind: s3FailureNotFound}
	}
	delete(s.objects, request.key)
	s.sawExactVersionDelete = true
	return nil
}

func (s *recordingS3Client) ListObjectVersions(_ context.Context, request s3ListVersionsRequest) (s3ListVersionsResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	values := make([]s3ObjectVersion, 0, len(s.objects))
	for key, object := range s.objects {
		if !strings.HasPrefix(key, request.prefix) {
			continue
		}
		if request.keyMarker != "" && (key < request.keyMarker || (key == request.keyMarker && object.version <= request.versionMark)) {
			continue
		}
		values = append(values, s3ObjectVersion{key: key, version: object.version, size: uint64(len(object.body)), created: object.created})
	}
	sort.Slice(values, func(left, right int) bool {
		if values[left].key != values[right].key {
			return values[left].key < values[right].key
		}
		return values[left].version < values[right].version
	})
	limit := int(request.limit)
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	result := s3ListVersionsResult{values: values}
	if len(result.values) > limit {
		result.values = result.values[:limit]
		last := result.values[len(result.values)-1]
		result.nextKeyMarker, result.nextVersionMarker, result.more = last.key, last.version, true
	}
	return result, nil
}

func (s *recordingS3Client) ListMultipartUploads(_ context.Context, request s3ListMultipartRequest) (s3ListMultipartResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	values := make([]s3MultipartUpload, 0, len(s.uploads))
	for uploadID, upload := range s.uploads {
		if !strings.HasPrefix(upload.key, request.prefix) {
			continue
		}
		if request.keyMarker != "" && (upload.key < request.keyMarker || (upload.key == request.keyMarker && uploadID <= request.uploadIDMark)) {
			continue
		}
		values = append(values, s3MultipartUpload{key: upload.key, uploadID: uploadID, created: upload.created})
	}
	sort.Slice(values, func(left, right int) bool {
		if values[left].key != values[right].key {
			return values[left].key < values[right].key
		}
		return values[left].uploadID < values[right].uploadID
	})
	limit := int(request.limit)
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	result := s3ListMultipartResult{values: values}
	if len(result.values) > limit {
		result.values = result.values[:limit]
		last := result.values[len(result.values)-1]
		result.nextKeyMarker, result.nextUploadMarker, result.more = last.key, last.uploadID, true
	}
	return result, nil
}
