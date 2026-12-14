//go:build darwin || linux

package attachment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestMinIOVersionedBlobStore(t *testing.T) {
	store := liveMinIOBlobStore(t)

	t.Run("single exact version", func(t *testing.T) {
		assertLiveMinIORoundTrip(t, store, testBlobKey(231), bytes.Repeat([]byte{0x31}, 4096))
	})
	t.Run("multipart exact version", func(t *testing.T) {
		assertLiveMinIORoundTrip(t, store, testBlobKey(232), bytes.Repeat([]byte{0x32}, int(s3MultipartThreshold+1)))
	})
}

// TestMinIOSingleStageCommitThroughDescriptorReader isolates the SigV4 stage
// path used by hydration. It is a live owner for the descriptor-backed sealed
// reader's rewindable single-put contract and reports only a safe phase/error
// shape if a provider or SDK rejects it.
func TestMinIOSingleStageCommitThroughDescriptorReader(t *testing.T) {
	store := liveMinIOBlobStore(t)
	stage, err := store.Begin(context.Background(), mustStageLimit())
	if err != nil {
		t.Fatal(minioLiveFailure("stage-begin", err))
	}
	var object StoredObject
	registerLiveMinIOStageCleanup(t, store, stage, &object)
	if _, err := stage.Write([]byte("single-stage descriptor reader")); err != nil {
		t.Fatal(minioLiveFailure("stage-write", err))
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal(minioLiveFailure("stage-seal", err))
	}
	object, err = stage.Commit(context.Background(), testBlobKey(255))
	if err != nil {
		t.Fatal(minioLiveFailure("stage-commit", err))
	}
	if err := store.Delete(context.Background(), object); err != nil {
		t.Fatal(minioLiveFailure("exact-delete", err))
	}
}

// TestMinIOProductionFactoryMountedRootBeginSealCommitCheckAndOpen exercises
// the exact production factory against the caller-provided final filesystem
// mount. Commit performs its first exact-version Head; the explicit Check
// below must perform a second Head before the object is opened and deleted.
// Every failure crosses only the fixed phase/category boundary.
func TestMinIOProductionFactoryMountedRootBeginSealCommitCheckAndOpen(t *testing.T) {
	stageRoot := os.Getenv("TEST_ATTACHMENT_FILESYSTEM_ROOT")
	if stageRoot == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_ATTACHMENT_FILESYSTEM") == "1" {
			t.Fatal("TEST_ATTACHMENT_FILESYSTEM_ROOT is required for the mounted S3 owner")
		}
		t.Skip("TEST_ATTACHMENT_FILESYSTEM_ROOT is not configured")
	}
	store := liveMinIOBlobStoreAtStageRoot(t, os.Getenv("TEST_MINIO_ENDPOINT"), stageRoot)

	payload := bytes.Repeat([]byte{0}, 256<<10)
	payloadDigest := sha256.Sum256(payload)
	limit, err := NewStageLimit(uint64(len(payload)))
	if err != nil {
		t.Fatalf("phase=stage-limit category=%s", minioLiveErrorCategory(err))
	}
	beginContext, beginCancel := context.WithTimeout(context.Background(), 30*time.Second)
	stage, err := store.Begin(beginContext, limit)
	beginCancel()
	if err != nil {
		t.Fatalf("phase=stage-begin category=%s", minioLiveErrorCategory(err))
	}
	var object StoredObject
	registerLiveMinIOStageCleanup(t, store, stage, &object)
	written, err := stage.Write(payload)
	if err != nil || written != len(payload) {
		t.Fatalf("phase=stage-write category=%s", minioLiveErrorCategory(err))
	}
	sealContext, sealCancel := context.WithTimeout(context.Background(), 30*time.Second)
	sealed, err := stage.Seal(sealContext)
	sealCancel()
	if err != nil || sealed.ciphertextSize == 0 {
		t.Fatalf("phase=stage-seal category=%s", minioLiveErrorCategory(err))
	}
	commitContext, commitCancel := context.WithTimeout(context.Background(), 30*time.Second)
	object, err = stage.Commit(commitContext, testBlobKey(254))
	commitCancel()
	if err != nil || object.version == "" {
		t.Fatalf("phase=stage-commit category=%s", minioLiveErrorCategory(err))
	}

	checkContext, checkCancel := context.WithTimeout(context.Background(), 30*time.Second)
	checked, err := store.Check(checkContext, object)
	checkCancel()
	if err != nil || checked.CiphertextSize() != object.ciphertextSize {
		t.Fatalf("phase=object-check category=%s", minioLiveErrorCategory(err))
	}

	openContext, openCancel := context.WithTimeout(context.Background(), 30*time.Second)
	reader, err := store.Open(openContext, object)
	if err != nil {
		openCancel()
		t.Fatalf("phase=object-open category=%s", minioLiveErrorCategory(err))
	}
	actual, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	openCancel()
	actualDigest := sha256.Sum256(actual)
	if readErr != nil || closeErr != nil {
		t.Fatalf("phase=object-read category=%s", minioLiveErrorCategory(firstLiveMinIOError(readErr, closeErr)))
	}
	if len(actual) != len(payload) || actualDigest != payloadDigest {
		t.Fatal("phase=object-read category=corrupt")
	}

	deleteContext, deleteCancel := context.WithTimeout(context.Background(), 30*time.Second)
	err = store.Delete(deleteContext, object)
	deleteCancel()
	if err != nil {
		t.Fatalf("phase=exact-delete category=%s", minioLiveErrorCategory(err))
	}
	absentContext, absentCancel := context.WithTimeout(context.Background(), 30*time.Second)
	_, err = store.Check(absentContext, object)
	absentCancel()
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("phase=exact-delete-check category=%s", minioLiveErrorCategory(err))
	}
}

func firstLiveMinIOError(values ...error) error {
	for _, err := range values {
		if err != nil {
			return err
		}
	}
	return nil
}

// TestMinIOCloseReopenRetainsSealedStage is the real crash/restart owner for
// local S3 staging: the first adapter is closed before a second adapter opens
// the same root and resumes then removes the exact sealed receipt.
func TestMinIOCloseReopenRetainsSealedStage(t *testing.T) {
	endpoint := os.Getenv("TEST_MINIO_ENDPOINT")
	if endpoint == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_MINIO") == "1" {
			t.Fatal("live MinIO endpoint is required")
		}
		t.Skip("live MinIO endpoint is not configured")
	}
	stageRoot := testFilesystemRoot(t)
	store := liveMinIOBlobStoreAtStageRoot(t, endpoint, stageRoot).(*s3BlobStore)
	stage, err := store.Begin(context.Background(), mustStageLimit())
	if err != nil {
		t.Fatal(minioLiveFailure("stage-begin", err))
	}
	if _, err := stage.Write([]byte("reopen sealed stage")); err != nil {
		t.Fatal(minioLiveFailure("stage-write", err))
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal(minioLiveFailure("stage-seal", err))
	}
	id := stage.ID()
	if err := store.Close(); err != nil {
		t.Fatal(minioLiveFailure("first-close", err))
	}
	restarted := liveMinIOBlobStoreAtStageRoot(t, endpoint, stageRoot).(*s3BlobStore)
	t.Cleanup(func() { _ = restarted.Close() })
	resumed, err := restarted.Resume(context.Background(), id)
	if err != nil {
		t.Fatal(minioLiveFailure("restart-resume", err))
	}
	if err := resumed.Abort(context.Background()); err != nil {
		t.Fatal(minioLiveFailure("restart-abort", err))
	}
	if _, err := restarted.Resume(context.Background(), id); !errors.Is(err, ErrNotFound) {
		t.Fatal(minioLiveFailure("restart-absence", err))
	}
}

func minioLiveFailure(phase string, err error) string {
	return fmt.Sprintf("phase=%s category=%s code=%s chain=%q", phase, minioLiveErrorCategory(err), minioLiveErrorCode(err), minioLiveErrorTypes(err))
}

func minioLiveErrorCategory(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, ErrInvalid):
		return "invalid"
	case errors.Is(err, ErrConflict):
		return "conflict"
	case errors.Is(err, ErrCorrupt):
		return "corrupt"
	case errors.Is(err, ErrUnavailable):
		return "unavailable"
	case errors.Is(err, ErrNotFound):
		return "not-found"
	default:
		return "other"
	}
}

func minioLiveErrorCode(err error) string {
	var operation *operationError
	if !errors.As(err, &operation) {
		return "none"
	}
	switch operation.code {
	case "stage-begin", "stage-seal", "stage-commit", "object-check":
		return operation.code
	default:
		return "other"
	}
}

func minioLiveErrorTypes(err error) string {
	if err == nil {
		return "none"
	}
	parts := make([]string, 0, 4)
	for index := 0; index < 4 && err != nil; index++ {
		parts = append(parts, fmt.Sprintf("%T", err))
		err = errors.Unwrap(err)
	}
	return strings.Join(parts, ",")
}

func liveMinIOBlobStore(t *testing.T) BlobStore {
	t.Helper()
	endpoint := os.Getenv("TEST_MINIO_ENDPOINT")
	if endpoint == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_MINIO") == "1" {
			t.Fatal("live MinIO endpoint is required")
		}
		t.Skip("live MinIO endpoint is not configured")
	}
	return liveMinIOBlobStoreAt(t, endpoint)
}

func liveMinIOBlobStoreAt(t *testing.T, endpoint string) BlobStore {
	return liveMinIOBlobStoreAtStageRoot(t, endpoint, testFilesystemRoot(t))
}

func liveMinIOBlobStoreAtStageRoot(t *testing.T, endpoint, stageRoot string) BlobStore {
	t.Helper()
	accessKey, err := os.ReadFile(os.Getenv("TEST_MINIO_ACCESS_KEY_FILE"))
	if err != nil {
		t.Fatal("read live MinIO access credential")
	}
	secretKey, err := os.ReadFile(os.Getenv("TEST_MINIO_SECRET_KEY_FILE"))
	if err != nil {
		for index := range accessKey {
			accessKey[index] = 0
		}
		t.Fatal("read live MinIO secret credential")
	}
	store, err := NewS3BlobStore(S3BlobStoreConfig{
		Endpoint:    endpoint,
		Region:      os.Getenv("TEST_MINIO_REGION"),
		Bucket:      os.Getenv("TEST_MINIO_BUCKET"),
		Addressing:  S3AddressingPath,
		StageRoot:   stageRoot,
		Namespace:   InstallationNamespace,
		Credentials: S3StaticCredentials{AccessKeyID: accessKey, SecretAccessKey: secretKey},
	})
	if err != nil {
		t.Fatal(minioLiveFailure("construct", err))
	}
	closer := store.(io.Closer)
	t.Cleanup(func() { _ = closer.Close() })
	prober, ok := store.(interface{ Probe(context.Context) error })
	if !ok {
		t.Fatal("live MinIO blob store has no probe")
	}
	probeContext, probeCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer probeCancel()
	if err := prober.Probe(probeContext); err != nil {
		t.Fatal(minioLiveFailure("probe", err))
	}
	return store
}

func TestMinIOSinglePutThreshold(t *testing.T) {
	proxy := newLiveMinIOFaultProxy(t, minioFaultObservePublication)
	store := liveMinIOBlobStoreAt(t, proxy.Endpoint())
	assertLiveMinIORoundTrip(t, store, testBlobKey(233), bytes.Repeat([]byte{0x33}, int(s3MultipartThreshold)))
	assertLiveMinIORoundTrip(t, store, testBlobKey(234), bytes.Repeat([]byte{0x34}, int(s3MultipartThreshold+1)))
	puts, creates, parts, completes, _ := proxy.publicationObservations()
	if puts != 1 || creates != 1 || parts != 2 || completes != 1 {
		t.Fatalf("MinIO threshold operations = put:%d create:%d part:%d complete:%d, want 1/1/2/1", puts, creates, parts, completes)
	}
}

func TestMinIOConditionalConcurrentFirstWriterWins(t *testing.T) {
	store := liveMinIOBlobStore(t)
	limit, _ := NewStageLimit(32)
	stages := make([]BlobStage, 2)
	for index := range stages {
		stage, err := store.Begin(context.Background(), limit)
		if err != nil {
			t.Fatal("begin concurrent MinIO stage")
		}
		_, _ = stage.Write(bytes.Repeat([]byte{byte(index + 1)}, 32))
		if _, err := stage.Seal(context.Background()); err != nil {
			t.Fatal("seal concurrent MinIO stage")
		}
		stages[index] = stage
	}
	key := testBlobKey(235)
	type outcome struct {
		object StoredObject
		err    error
	}
	results := make(chan outcome, 2)
	for _, stage := range stages {
		go func(stage BlobStage) {
			object, err := stage.Commit(context.Background(), key)
			results <- outcome{object: object, err: err}
		}(stage)
	}
	var winner StoredObject
	var successes, conflicts int
	for range stages {
		result := <-results
		switch {
		case result.err == nil:
			successes++
			winner = result.object
		case errors.Is(result.err, ErrConflict):
			conflicts++
		default:
			t.Fatal("unexpected concurrent MinIO publication outcome")
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatal("concurrent MinIO publication did not produce one winner")
	}
	if err := store.Delete(context.Background(), winner); err != nil {
		t.Fatal("delete concurrent MinIO winner")
	}
}

// TestMinIOMultipartCompleteConflictRestartsWholeUpload proves the adapter
// abandons the first upload after MinIO returns the conditional-complete race
// response, then replays the sealed ciphertext under a fresh upload ID.
func TestMinIOMultipartCompleteConflictRestartsWholeUpload(t *testing.T) {
	proxy := newLiveMinIOFaultProxy(t, minioFaultCompleteConflict)
	store := liveMinIOBlobStoreAt(t, proxy.Endpoint())
	assertLiveMinIORoundTrip(t, store, testBlobKey(237), bytes.Repeat([]byte{0x37}, int(s3MultipartThreshold+1)))
	if proxy.Hits() != 1 {
		t.Fatal("MinIO complete-conflict fault was not observed exactly once")
	}
}

// TestMinIOCompleteLostResponseReconcilesExactVersion proves a completed MPU
// whose response is lost is discovered from its exact managed version during
// publishing reconciliation, rather than published again under a new version.
func TestMinIOCompleteLostResponseReconcilesExactVersion(t *testing.T) {
	proxy := newLiveMinIOFaultProxy(t, minioFaultCompleteLostResponse)
	store := liveMinIOBlobStoreAt(t, proxy.Endpoint())
	ref := testAttachmentRef(t, "8.902")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	payload := bytes.Repeat([]byte{0x38}, int(s3MultipartThreshold+1))
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: payload, descriptor: descriptor, completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return time.Now().UTC() },
	})
	if err != nil {
		t.Fatal("construct lost-response MinIO repository")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrConflict) {
		t.Fatal("lost MinIO complete response did not leave a publishing claim")
	}
	if _, err := repository.reconcile(context.Background()); err != nil {
		t.Fatal("lost MinIO complete response did not reconcile the exact version")
	}
	reader, err := repository.Open(context.Background(), ref)
	if err != nil {
		t.Fatal("reconciled MinIO object was not available for authenticated open")
	}
	actual, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(actual, payload) {
		t.Fatal("reconciled MinIO object did not preserve authenticated plaintext")
	}
	if proxy.Hits() != 1 {
		t.Fatal("MinIO lost-response fault was not observed exactly once")
	}
}

// TestMinIOMultipartCancelAndFailureAbort proves terminal upload failure and
// caller cancellation both leave no managed multipart upload behind.
func TestMinIOMultipartCancelAndFailureAbort(t *testing.T) {
	t.Run("checksum failure", func(t *testing.T) {
		proxy := newLiveMinIOFaultProxy(t, minioFaultUploadChecksumFailure)
		store := liveMinIOBlobStoreAt(t, proxy.Endpoint())
		stage := liveMinIOMultipartStage(t, store)
		if _, err := stage.Commit(context.Background(), testBlobKey(238)); !errors.Is(err, ErrCorrupt) {
			t.Fatal("terminal MinIO multipart failure did not remain corrupt")
		}
		assertNoLiveMinIOMultipart(t, store)
	})
	t.Run("cancellation", func(t *testing.T) {
		proxy := newLiveMinIOFaultProxy(t, minioFaultUploadBlock)
		store := liveMinIOBlobStoreAt(t, proxy.Endpoint())
		stage := liveMinIOMultipartStage(t, store)
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := stage.Commit(ctx, testBlobKey(239))
			result <- err
		}()
		proxy.WaitHit(t)
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatal("canceled MinIO multipart commit did not preserve cancellation")
		}
		assertNoLiveMinIOMultipart(t, store)
	})
}

// TestMinIOProbeRejectsVersioningFailure proves live readiness fails closed
// when the backend's versioning capability is unavailable.
func TestMinIOProbeRejectsVersioningFailure(t *testing.T) {
	proxy := newLiveMinIOFaultProxy(t, minioFaultVersioningSuspended)
	store := liveMinIOBlobStoreAt(t, proxy.Endpoint())
	prober, ok := store.(interface{ Probe(context.Context) error })
	if !ok || !errors.Is(prober.Probe(context.Background()), ErrUnavailable) {
		t.Fatal("MinIO probe accepted unavailable versioning capability")
	}
	if proxy.Hits() != 1 {
		t.Fatal("MinIO versioning capability fault was not observed exactly once")
	}
}

// TestMinIOChecksumLengthAndETagSemantics exercises both MinIO publication
// paths and then relies on the adapter's exact-version Head/Get checks rather
// than treating an opaque ETag as any content digest.
func TestMinIOChecksumLengthAndETagSemantics(t *testing.T) {
	single := bytes.Repeat([]byte{0x40}, 4096)
	multipart := bytes.Repeat([]byte{0x41}, int(s3MultipartThreshold+1))
	full := sha256.Sum256(single)
	firstPart := sha256.Sum256(multipart[:s3MultipartPartSize])
	secondPart := sha256.Sum256(multipart[s3MultipartPartSize:])
	wantFull := base64.StdEncoding.EncodeToString(full[:])
	wantParts := []string{base64.StdEncoding.EncodeToString(firstPart[:]), base64.StdEncoding.EncodeToString(secondPart[:])}
	wantComposite := s3CompositeChecksum([][32]byte{firstPart, secondPart})
	proxy := newLiveMinIOFaultProxy(t, minioFaultObservePublication)
	proxy.expectPublicationChecksums(wantFull, wantParts, wantComposite)
	store := liveMinIOBlobStoreAt(t, proxy.Endpoint())
	assertLiveMinIORoundTrip(t, store, testBlobKey(240), single)
	assertLiveMinIORoundTrip(t, store, testBlobKey(241), multipart)
	observed := proxy.publicationChecksumObservations()
	if observed.puts != 1 || observed.creates != 1 || observed.parts != uint64(len(wantParts)) || observed.completes != 1 || observed.mismatches != 0 {
		t.Fatal("MinIO checksum publication contract mismatch")
	}
	// A server-controlled ETag is deliberately not a content-integrity input.
	// This proxy substitutes an implausible ETag while retaining the provider's
	// checksum/version response; publication and authenticated read-back must
	// still work.
	misleading := newLiveMinIOFaultProxy(t, minioFaultMisleadingETag)
	misleadingStore := liveMinIOBlobStoreAt(t, misleading.Endpoint())
	assertLiveMinIORoundTrip(t, misleadingStore, testBlobKey(249), []byte("misleading-etag-is-not-a-checksum"))
	if misleading.Hits() != 1 {
		t.Fatal("MinIO proxy did not replace the deliberately misleading ETag")
	}
	// The returned opaque receipt may have an ETag internally, but the only
	// accepted persistence/read contract is exact VersionID plus ciphertext
	// length and authenticated full GET. A differently sized exact object must
	// fail Check rather than being accepted through an ETag-shaped comparison.
	object := commitLiveMinIOStage(t, store, testBlobKey(250), []byte("etag-is-not-a-digest"))
	wrong, err := newStoredObject(object.key, object.version, object.ciphertextSize+1)
	if err != nil {
		t.Fatal("construct wrong-length exact version fixture")
	}
	if _, err := store.Check(context.Background(), wrong); !errors.Is(err, ErrCorrupt) {
		t.Fatal("MinIO Check accepted an exact version with a mismatched ciphertext length")
	}
	if err := store.Delete(context.Background(), object); err != nil {
		t.Fatal("delete ETag semantics fixture")
	}
}

// TestMinIORestartReconcilesPublishingAndOrphans proves exact managed
// versions and unfinished uploads survive adapter restart and can be removed
// only through their returned opaque managed receipts.
func TestMinIORestartReconcilesPublishingAndOrphans(t *testing.T) {
	endpoint := os.Getenv("TEST_MINIO_ENDPOINT")
	if endpoint == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_MINIO") == "1" {
			t.Fatal("live MinIO endpoint is required")
		}
		t.Skip("live MinIO endpoint is not configured")
	}
	stageRoot := testFilesystemRoot(t)
	store := liveMinIOBlobStoreAtStageRoot(t, endpoint, stageRoot).(*s3BlobStore)
	ref := testAttachmentRef(t, "8.904")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	publishingLedger := &reconcileAvailableLedger{memoryAttachmentLedger: ledger, reject: true}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: publishingLedger, source: &testPartSource{payload: []byte("restart publishing recovery"), descriptor: descriptor, completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return time.Now().UTC() },
	})
	if err != nil {
		t.Fatal("construct MinIO publishing restart fixture")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrConflict) {
		t.Fatal("fixture did not retain MinIO publishing state before restart")
	}
	stage := publishingStageID(t, ledger, ref)
	if err := repository.Close(); err != nil {
		t.Fatal("close publishing repository before MinIO recovery restart")
	}
	restartedStore := liveMinIOBlobStoreAtStageRoot(t, endpoint, stageRoot)
	restarted, err := newAttachmentRepository(repositoryDependencies{
		ledger: publishingLedger, source: &testPartSource{descriptor: descriptor, completeDigest: true},
		blobs: restartedStore, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return time.Now().UTC() },
	})
	if err != nil {
		t.Fatal("construct restarted MinIO publishing repository")
	}
	defer restarted.Close()
	publishingLedger.reject = false
	if _, err := restarted.reconcile(context.Background()); err != nil {
		t.Fatal("restarted repository did not reconcile sealed MinIO publishing receipt")
	}
	if _, err := restarted.Open(context.Background(), ref); err != nil {
		t.Fatal("restarted repository did not make reconciled MinIO object readable")
	}
	if _, err := restartedStore.Resume(context.Background(), stage); !errors.Is(err, ErrNotFound) {
		t.Fatal("restarted repository retained sealed MinIO receipt after durable availability")
	}

	liveStore := restartedStore.(*s3BlobStore)
	key := testBlobKey(242)
	object := commitLiveMinIOStage(t, liveStore, key, []byte("orphan ciphertext"))
	upload, err := liveStore.client.CreateMultipart(context.Background(), s3CreateMultipartRequest{bucket: liveStore.bucket, key: liveStore.objectKey(testBlobKey(243))})
	if err != nil || upload.uploadID == "" {
		t.Fatal("create live MinIO orphan multipart upload")
	}
	orphanAdapter, err := newS3BlobStore(s3BlobStoreConfig{client: liveStore.client, bucket: liveStore.bucket, prefix: s3ManagedPrefix, stageRoot: stageRoot})
	if err != nil {
		t.Fatal("construct restarted MinIO adapter")
	}
	t.Cleanup(func() { _ = orphanAdapter.Close() })
	var foundObject, foundMultipart ManagedEntry
	if err := orphanAdapter.VisitManaged(context.Background(), func(entry ManagedEntry) error {
		switch entry.kind {
		case managedObject:
			if sameStoredObject(entry.obj, object) {
				foundObject = entry
			}
		case managedMultipart:
			if entry.blob == testBlobKey(243) {
				foundMultipart = entry
			}
		}
		return nil
	}); err != nil || foundObject.kind != managedObject || foundMultipart.kind != managedMultipart {
		t.Fatal("restarted MinIO adapter did not enumerate exact orphan receipts")
	}
	if err := orphanAdapter.Discard(context.Background(), foundMultipart); err != nil {
		t.Fatal("discard restarted MinIO multipart receipt")
	}
	if err := orphanAdapter.Delete(context.Background(), foundObject.obj); err != nil {
		t.Fatal("delete restarted MinIO exact orphan version")
	}
	if _, err := orphanAdapter.Check(context.Background(), foundObject.obj); !errors.Is(err, ErrNotFound) {
		t.Fatal("restarted MinIO orphan exact version remained after cleanup")
	}
}

// TestMinIOManagedPrefixIsolation proves one-entry managed pages advance
// across live object versions without visiting a neighboring non-managed key.
func TestMinIOManagedPrefixIsolation(t *testing.T) {
	store := liveMinIOBlobStore(t).(*s3BlobStore)
	first := commitLiveMinIOStage(t, store, testBlobKey(244), []byte("managed page one"))
	second := commitLiveMinIOStage(t, store, testBlobKey(245), []byte("managed page two"))
	checksum := sha256.Sum256([]byte("adjacent object"))
	adjacentKey := "plainpost/adjacent/not-managed"
	adjacent, err := store.client.PutObject(context.Background(), s3PutRequest{bucket: store.bucket, key: adjacentKey, body: bytes.NewReader([]byte("adjacent object")), size: uint64(len("adjacent object")), checksum: base64.StdEncoding.EncodeToString(checksum[:])})
	if err != nil || adjacent.version == "" {
		t.Fatal("create live MinIO adjacent object")
	}
	defer func() {
		_ = store.client.DeleteObject(context.Background(), s3DeleteRequest{bucket: store.bucket, key: adjacentKey, version: adjacent.version})
	}()
	var cursor []byte
	seen := make(map[StoredObject]bool)
	for pages := 0; pages < 4; pages++ {
		next, pageErr := store.visitManagedPage(context.Background(), cursor, 1, func(entry ManagedEntry) error {
			if entry.kind == managedObject {
				seen[entry.obj] = true
			}
			return nil
		})
		if pageErr != nil {
			t.Fatal("page live MinIO managed prefix")
		}
		cursor = next
		if len(cursor) == 0 {
			break
		}
	}
	if !seen[first] || !seen[second] || len(seen) != 2 {
		t.Fatal("bounded live MinIO managed pages crossed prefix isolation")
	}
	_ = store.Delete(context.Background(), first)
	_ = store.Delete(context.Background(), second)
}

// TestMinIOVersionRetentionBecomesCleanupRequired proves exact deletion never
// claims a blob erased while MinIO still retains a second object version.
func TestMinIOVersionRetentionBecomesCleanupRequired(t *testing.T) {
	store := liveMinIOBlobStore(t).(*s3BlobStore)
	key := testBlobKey(246)
	object := commitLiveMinIOStage(t, store, key, []byte("owned version"))
	checksum := sha256.Sum256([]byte("retained version"))
	retained, err := store.client.PutObject(context.Background(), s3PutRequest{bucket: store.bucket, key: store.objectKey(key), body: bytes.NewReader([]byte("retained version")), size: uint64(len("retained version")), checksum: base64.StdEncoding.EncodeToString(checksum[:])})
	if err != nil || retained.version == "" {
		t.Fatal("create retained live MinIO version")
	}
	if err := store.Delete(context.Background(), object); !errors.Is(err, ErrConflict) {
		t.Fatal("retained MinIO version did not require cleanup")
	}
	if _, err := store.client.HeadObject(context.Background(), s3HeadRequest{bucket: store.bucket, key: store.objectKey(key), version: retained.version}); err != nil {
		t.Fatal("retained MinIO version disappeared unexpectedly")
	}
	_ = store.client.DeleteObject(context.Background(), s3DeleteRequest{bucket: store.bucket, key: store.objectKey(key), version: retained.version})
}

// TestMinIOCredentialsAndErrorsNeverLeak uses synthetic file-backed
// credentials and a hostile backend response. Only closed attachment error
// categories and count-level proxy evidence may reach test diagnostics.
func TestMinIOCredentialsAndErrorsNeverLeak(t *testing.T) {
	proxy := newLiveMinIOFaultProxy(t, minioFaultSecrecyFailure)
	credentialRoot := t.TempDir()
	accessPath := credentialRoot + "/access"
	secretPath := credentialRoot + "/secret"
	if err := os.WriteFile(accessPath, []byte(minioSecrecyMarkerValues[0]), 0o600); err != nil {
		t.Fatal("write synthetic MinIO access credential")
	}
	if err := os.WriteFile(secretPath, []byte(minioSecrecyMarkerValues[1]), 0o600); err != nil {
		t.Fatal("write synthetic MinIO secret credential")
	}
	t.Setenv("TEST_MINIO_ACCESS_KEY_FILE", accessPath)
	t.Setenv("TEST_MINIO_SECRET_KEY_FILE", secretPath)
	accessKey, err := os.ReadFile(os.Getenv("TEST_MINIO_ACCESS_KEY_FILE"))
	if err != nil {
		t.Fatal("read synthetic MinIO access credential")
	}
	secretKey, err := os.ReadFile(os.Getenv("TEST_MINIO_SECRET_KEY_FILE"))
	if err != nil {
		t.Fatal("read synthetic MinIO secret credential")
	}
	config := S3BlobStoreConfig{
		Endpoint: proxy.Endpoint(), Region: os.Getenv("TEST_MINIO_REGION"), Bucket: os.Getenv("TEST_MINIO_BUCKET"),
		Addressing: S3AddressingPath, StageRoot: testFilesystemRoot(t), Namespace: InstallationNamespace,
		Credentials: S3StaticCredentials{AccessKeyID: accessKey, SecretAccessKey: secretKey},
	}
	store, err := NewS3BlobStore(config)
	if err != nil {
		t.Fatal("construct synthetic-credential MinIO store")
	}
	closer := store.(io.Closer)
	t.Cleanup(func() { _ = closer.Close() })
	err = store.(interface{ Probe(context.Context) error }).Probe(context.Background())
	if !errors.Is(err, ErrUnavailable) || err.Error() != "attachment unavailable" {
		t.Fatal("live MinIO backend error exposed dependency detail")
	}

	limit, limitErr := NewStageLimit(32)
	if limitErr != nil {
		t.Fatal("construct secrecy test stage limit")
	}
	stage, beginErr := store.Begin(context.Background(), limit)
	if beginErr != nil {
		t.Fatal("begin secrecy test stage")
	}
	if _, writeErr := stage.Write([]byte("synthetic ciphertext")); writeErr != nil {
		t.Fatal("write secrecy test stage")
	}
	if _, sealErr := stage.Seal(context.Background()); sealErr != nil {
		t.Fatal("seal secrecy test stage")
	}
	if _, commitErr := stage.Commit(context.Background(), testBlobKey(246)); !errors.Is(commitErr, ErrUnavailable) || commitErr.Error() != "attachment unavailable" {
		t.Fatal("live MinIO object request exposed dependency detail")
	}

	requests, signed, objects := proxy.secrecyObservations()
	if requests < 2 || signed < 2 || objects == 0 {
		t.Fatal("MinIO secrecy proxy did not observe signed readiness and object requests")
	}
	// config is deliberately captured only after the factory has consumed and
	// wiped its caller-owned credential slices. The remaining surfaces are the
	// returned errors, fixed diagnostic label, and count-only proxy record.
	surfaces := []string{
		err.Error(),
		"attachment backend failure: " + err.Error(),
		fmt.Sprintf("%#v", config),
		fmt.Sprintf("requests=%d signed=%d objects=%d", requests, signed, objects),
	}
	for _, marker := range minioSecrecyMarkers() {
		for _, surface := range surfaces {
			if strings.Contains(surface, marker) {
				t.Fatal("MinIO secrecy boundary leaked a forbidden marker")
			}
		}
	}
}

// TestMinIOReadBackTamperKeepsBindingUnavailable proves a ciphertext changed
// after Commit cannot pass the repository's required authenticated read-back.
func TestMinIOReadBackTamperKeepsBindingUnavailable(t *testing.T) {
	proxy := newLiveMinIOFaultProxy(t, minioFaultGetTamper)
	store := liveMinIOBlobStoreAt(t, proxy.Endpoint())
	ref := testAttachmentRef(t, "8.903")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("tamper before available"), descriptor: descriptor, completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return time.Now().UTC() },
	})
	if err != nil {
		t.Fatal("construct tamper MinIO repository")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrCorrupt) {
		t.Fatal("tampered MinIO read-back did not fail closed")
	}
	if _, err := repository.Open(context.Background(), ref); !errors.Is(err, ErrNotHydrated) {
		t.Fatal("tampered MinIO binding became readable")
	}
	if proxy.Hits() != 1 {
		t.Fatal("MinIO read-back tamper fault was not observed exactly once")
	}
}

func TestMinIOExactVersionOpenAndDelete(t *testing.T) {
	store := liveMinIOBlobStore(t)
	key := testBlobKey(236)
	payload := []byte("exact-version")
	object := commitLiveMinIOStage(t, store, key, payload)
	reader, err := store.Open(context.Background(), object)
	if err != nil {
		t.Fatal("open recorded exact MinIO version")
	}
	actual, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(actual, payload) {
		t.Fatal("recorded exact MinIO version did not return its ciphertext")
	}
	client := store.(*s3BlobStore).client
	checksum := sha256.Sum256([]byte("later version"))
	later, err := client.PutObject(context.Background(), s3PutRequest{
		bucket: store.(*s3BlobStore).bucket, key: store.(*s3BlobStore).objectKey(key), body: bytes.NewReader([]byte("later version")),
		size: uint64(len("later version")), checksum: base64.StdEncoding.EncodeToString(checksum[:]),
	})
	if err != nil || later.version == "" {
		t.Fatal("create independent later MinIO version")
	}
	if err := store.Delete(context.Background(), object); !errors.Is(err, ErrConflict) {
		t.Fatal("retained MinIO version did not block erase claim")
	}
	if _, err := store.Check(context.Background(), object); !errors.Is(err, ErrNotFound) {
		t.Fatal("deleted exact MinIO version remains readable")
	}
	if _, err := client.HeadObject(context.Background(), s3HeadRequest{bucket: store.(*s3BlobStore).bucket, key: store.(*s3BlobStore).objectKey(key), version: later.version}); err != nil {
		t.Fatal("exact-version MinIO delete removed a later version")
	}
	_ = client.DeleteObject(context.Background(), s3DeleteRequest{bucket: store.(*s3BlobStore).bucket, key: store.(*s3BlobStore).objectKey(key), version: later.version})
}

func TestAttachmentProviderDeletePurgesMinIOVersionWithinPolicy(t *testing.T) {
	store := liveMinIOBlobStore(t)
	ref := testAttachmentRef(t, "8.901")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("provider deleted MinIO attachment"), descriptor: descriptor, completeDigest: true},
		blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return time.Now().UTC() },
	})
	if err != nil {
		t.Fatal("construct live MinIO repository")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("hydrate live MinIO provider-delete fixture")
	}
	job, err := ledger.scheduleProviderConfirmedDeletion(ref, time.Now().UTC())
	if err != nil {
		t.Fatal("schedule live MinIO provider deletion")
	}
	result, err := repository.reconcile(context.Background())
	if err != nil || result.Deleted != 1 {
		t.Fatal("reconcile live MinIO provider deletion")
	}
	if _, err := store.Check(context.Background(), job.object); !errors.Is(err, ErrNotFound) {
		t.Fatal("provider-deleted MinIO exact version remains")
	}
}

// TestMinIOAccountPurgeRestartRetainsOnlyUnprovenManagedData is the live
// account-erasure owner. It uses the disposable, versioned MinIO fixture to
// prove a failed exact delete is recoverable after adapter restart: the target
// account's exact object and local sealed stage disappear, while a separately
// owned account object survives. A freshly created MPU has no account receipt,
// so the public purge must retain it as cleanup evidence instead of claiming
// storage absence.
func TestMinIOAccountPurgeRestartRetainsOnlyUnprovenManagedData(t *testing.T) {
	endpoint := os.Getenv("TEST_MINIO_ENDPOINT")
	if endpoint == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_MINIO") == "1" {
			t.Fatal("live MinIO endpoint is required")
		}
		t.Skip("live MinIO endpoint is not configured")
	}
	stageRoot := testFilesystemRoot(t)
	store := liveMinIOBlobStoreAtStageRoot(t, endpoint, stageRoot).(*s3BlobStore)
	ledger := &crossAccountManagedLedger{memoryAttachmentLedger: newMemoryAttachmentLedger(100 << 20)}
	target := testAttachmentRef(t, "8.910")
	ledger.addRemote(target, 1)
	ledger.setSource(target, testPartRequest(target), testPartDescriptor(target))
	targetSource := &testPartSource{payload: []byte("target account MinIO erase"), descriptor: testPartDescriptor(target), completeDigest: true}
	foreignKey := testBlobKey(252)
	foreignBytes := []byte("foreign account MinIO retain")
	foreignChecksum := sha256.Sum256(foreignBytes)
	foreignPut, err := store.client.PutObject(context.Background(), s3PutRequest{
		bucket: store.bucket, key: store.objectKey(foreignKey), body: bytes.NewReader(foreignBytes), size: uint64(len(foreignBytes)), checksum: base64.StdEncoding.EncodeToString(foreignChecksum[:]), ifNoneMatch: true,
	})
	if err != nil || foreignPut.version == "" {
		t.Fatal("create wrong-account MinIO object version")
	}
	foreignObject, err := newStoredObject(foreignKey, foreignPut.version, uint64(len(foreignBytes)))
	if err != nil {
		t.Fatal("record wrong-account MinIO object receipt")
	}
	ledger.retained = foreignObject
	targetRepository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: targetSource, blobs: &s3DeleteCrashBlobStore{s3BlobStore: store, fail: func(context.Context, StoredObject) error { return ErrUnavailable }}, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return time.Now().UTC() },
	})
	if err != nil {
		t.Fatal("construct target MinIO repository")
	}
	startAttachmentRepositoryForTest(t, targetRepository, target.account)
	if _, err := targetRepository.Hydrate(context.Background(), target); err != nil {
		t.Fatal(minioLiveFailure("hydrate", err))
	}
	targetObject := minioLiveLedgerObject(t, ledger, target)

	stageRef := testAttachmentRef(t, "8.912")
	ledger.addRemote(stageRef, 1)
	ledger.setSource(stageRef, testPartRequest(stageRef), testPartDescriptor(stageRef))
	claim, err := ledger.claim(context.Background(), stageRef, time.Now().UTC())
	if err != nil {
		t.Fatal("claim target sealed-stage fixture")
	}
	stage, err := store.Begin(context.Background(), mustStageLimit())
	if err != nil {
		t.Fatal("begin target sealed-stage fixture")
	}
	if _, err := stage.Write([]byte("target sealed ciphertext stage")); err != nil {
		t.Fatal("write target sealed-stage fixture")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("seal target sealed-stage fixture")
	}
	if err := ledger.attachStage(stageRef, claim.token, stage.ID()); err != nil {
		t.Fatal("record target sealed-stage ownership")
	}
	upload, err := store.client.CreateMultipart(context.Background(), s3CreateMultipartRequest{bucket: store.bucket, key: store.objectKey(testBlobKey(253))})
	if err != nil || upload.uploadID == "" {
		t.Fatal("create managed MinIO MPU without an account receipt")
	}
	part := []byte("retained cleanup MPU part")
	partDigest := sha256.Sum256(part)
	partChecksum := base64.StdEncoding.EncodeToString(partDigest[:])
	uploaded, err := store.client.UploadPart(context.Background(), s3UploadPartRequest{
		bucket: store.bucket, key: store.objectKey(testBlobKey(253)), uploadID: upload.uploadID, number: 1,
		body: bytes.NewReader(part), size: uint64(len(part)), checksum: partChecksum,
	})
	if err != nil || uploaded.etag == "" || uploaded.checksum != partChecksum {
		t.Fatal("make managed MinIO MPU visible without an account receipt")
	}
	createdMPUs, createdAge, createdTotal, createdParsed := minioLiveMultipartObservation(t, store, upload.uploadID)
	if createdMPUs != 1 || createdAge != "fresh" || createdTotal != 1 || createdParsed != 1 {
		t.Fatal("fresh exact managed MinIO MPU is not visible before purge")
	}
	t.Cleanup(func() {
		_ = store.client.AbortMultipart(context.Background(), s3AbortMultipartRequest{bucket: store.bucket, key: store.objectKey(testBlobKey(253)), uploadID: upload.uploadID})
	})

	if err := targetRepository.PurgeAccount(context.Background(), target.account); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("partial target purge = %v, want unavailable", err)
	}
	if _, err := store.Check(context.Background(), targetObject); err != nil {
		t.Fatal("partial target purge falsely cleared its exact object receipt")
	}
	if err := targetRepository.Close(); err != nil {
		t.Fatal("close target repository before restart")
	}
	if err := store.Close(); err != nil {
		t.Fatal("close target MinIO adapter before restart")
	}

	restartedStore := liveMinIOBlobStoreAtStageRoot(t, endpoint, stageRoot).(*s3BlobStore)
	restarted, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: targetSource, blobs: restartedStore, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return time.Now().UTC() },
	})
	if err != nil {
		t.Fatal("construct restarted target MinIO repository")
	}
	startAttachmentRepositoryForTest(t, restarted, target.account)
	if err := restarted.PurgeAccount(context.Background(), target.account); !errors.Is(err, ErrCleanupRequired) {
		t.Fatalf("restarted target purge = %v, want retained cleanup obligation", err)
	}
	if _, err := restartedStore.Check(context.Background(), targetObject); !errors.Is(err, ErrNotFound) {
		t.Fatal("restarted target purge retained its exact object version")
	}
	if _, err := restartedStore.Resume(context.Background(), stage.ID()); !errors.Is(err, ErrNotFound) {
		t.Fatal("restarted target purge retained its sealed stage")
	}
	if _, err := restartedStore.Check(context.Background(), foreignObject); err != nil {
		t.Fatal("target purge removed a wrong-account object version")
	}
	if targetSource.calls != 1 {
		t.Fatal("account purge issued provider work after hydration")
	}
	retainedMPUs, retainedAge, retainedTotal, retainedParsed := minioLiveMultipartObservation(t, restartedStore, upload.uploadID)
	if retainedMPUs != 1 || retainedAge != "fresh" || retainedTotal != 1 || retainedParsed != 1 {
		t.Fatal("restarted purge claimed cleanup obligation after removing its retained MPU")
	}
}

// minioLiveMultipartObservation asserts a single exact fixture MPU is visible
// through the same unprefixed, exact-key-filtered namespace the adapter uses.
func minioLiveMultipartObservation(t *testing.T, store *s3BlobStore, uploadID string) (int, string, int, int) {
	t.Helper()
	page, err := store.client.ListMultipartUploads(context.Background(), s3ListMultipartRequest{bucket: store.bucket, limit: 10})
	if err != nil {
		t.Fatal("list live MinIO fixture MPU")
	}
	count := 0
	parsed := 0
	age := "absent"
	now := time.Now().UTC()
	for _, candidate := range page.values {
		if _, ok := store.parseObjectKey(candidate.key); ok {
			parsed++
		}
		if candidate.uploadID != uploadID {
			continue
		}
		count++
		if candidate.created.IsZero() {
			age = "unknown"
		} else if now.Before(candidate.created.UTC().Add(attachmentStageGrace)) {
			age = "fresh"
		} else {
			age = "stale"
		}
	}
	return count, age, len(page.values), parsed
}

func minioLiveLedgerObject(t *testing.T, ledger *crossAccountManagedLedger, ref AttachmentRef) StoredObject {
	t.Helper()
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	binding := ledger.bindings[ref]
	if binding == nil || binding.object == nil {
		t.Fatal("live MinIO fixture has no exact object receipt")
	}
	return *binding.object
}

func assertLiveMinIORoundTrip(t *testing.T, store BlobStore, key BlobKey, payload []byte) {
	t.Helper()
	limit, err := NewStageLimit(uint64(len(payload)))
	if err != nil {
		t.Fatal("create live MinIO stage limit")
	}
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("begin live MinIO stage")
	}
	var object StoredObject
	registerLiveMinIOStageCleanup(t, store, stage, &object)
	if _, err := stage.Write(payload); err != nil {
		t.Fatal("write live MinIO stage")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("seal live MinIO stage")
	}
	object = commitLiveMinIOSealedStage(t, store, stage, key)
	if object.version == "" {
		t.Fatal("live MinIO commit omitted exact version")
	}
	replayed, err := stage.Commit(context.Background(), key)
	if err != nil || !sameStoredObject(replayed, object) {
		t.Fatal("live MinIO same-stage commit was not idempotent")
	}
	second, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("begin competing live MinIO stage")
	}
	defer second.Abort(context.Background())
	if _, err := second.Write(payload); err != nil {
		t.Fatal("write competing live MinIO stage")
	}
	if _, err := second.Seal(context.Background()); err != nil {
		t.Fatal("seal competing live MinIO stage")
	}
	if _, err := second.Commit(context.Background(), key); !errors.Is(err, ErrConflict) {
		t.Fatal("live MinIO distinct-stage conditional duplicate did not conflict")
	}
	if _, err := store.Check(context.Background(), object); err != nil {
		t.Fatal("check live MinIO exact version")
	}
	reader, err := store.Open(context.Background(), object)
	if err != nil {
		t.Fatal("open live MinIO exact version")
	}
	actual, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("phase=object-read category=%s", minioLiveErrorCategory(firstLiveMinIOError(readErr, closeErr)))
	}
	if !bytes.Equal(actual, payload) {
		t.Fatal("phase=object-read category=corrupt")
	}
	if err := store.Delete(context.Background(), object); err != nil {
		t.Fatal("delete live MinIO exact version")
	}
	if _, err := store.Check(context.Background(), object); !errors.Is(err, ErrNotFound) {
		t.Fatal("live MinIO exact version remained after delete")
	}
}

func commitLiveMinIOStage(t *testing.T, store BlobStore, key BlobKey, payload []byte) StoredObject {
	t.Helper()
	limit, err := NewStageLimit(uint64(len(payload)))
	if err != nil {
		t.Fatal("create live MinIO stage limit")
	}
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("begin live MinIO stage")
	}
	var object StoredObject
	registerLiveMinIOStageCleanup(t, store, stage, &object)
	if _, err := stage.Write(payload); err != nil {
		t.Fatal("write live MinIO stage")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("seal live MinIO stage")
	}
	object = commitLiveMinIOSealedStage(t, store, stage, key)
	return object
}

func registerLiveMinIOStageCleanup(t *testing.T, store BlobStore, stage BlobStage, object *StoredObject) {
	t.Helper()
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if object != nil && object.version != "" {
			_ = store.Delete(cleanupContext, *object)
		}
		if s3Store, ok := store.(*s3BlobStore); ok {
			_ = s3Store.discardPublishedStage(cleanupContext, stage.ID())
		} else {
			_ = stage.Abort(cleanupContext)
		}
	})
}

func commitLiveMinIOSealedStage(t *testing.T, store BlobStore, stage BlobStage, key BlobKey) StoredObject {
	t.Helper()
	object, err := stage.Commit(context.Background(), key)
	if err != nil {
		t.Fatal("commit live MinIO stage")
	}
	return object
}

func liveMinIOMultipartStage(t *testing.T, store BlobStore) BlobStage {
	t.Helper()
	limit, err := NewStageLimit(s3MultipartThreshold + 1)
	if err != nil {
		t.Fatal("create live MinIO multipart stage limit")
	}
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("begin live MinIO multipart stage")
	}
	if _, err := stage.Write(bytes.Repeat([]byte{0x39}, int(s3MultipartThreshold+1))); err != nil {
		t.Fatal("write live MinIO multipart stage")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("seal live MinIO multipart stage")
	}
	return stage
}

func assertNoLiveMinIOMultipart(t *testing.T, store BlobStore) {
	t.Helper()
	var multiparts uint64
	if err := store.VisitManaged(context.Background(), func(entry ManagedEntry) error {
		if entry.kind == managedMultipart {
			multiparts++
		}
		return nil
	}); err != nil {
		t.Fatal("enumerate live MinIO managed entries after terminal multipart")
	}
	if multiparts != 0 {
		t.Fatal("terminal live MinIO multipart upload remained managed")
	}
}
