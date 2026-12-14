package attachment

import (
	"context"
	"errors"
	"testing"
)

// TestPostgresLifecycleCrashReceiptsRemainRecoverable drives the repository
// against the production ledger contract with deterministic backend outcomes:
// a delete can fail before it reaches storage or lose its acknowledgement after
// exact deletion. In both cases durable quota/binding state is retained until
// a later reconciliation/purge pass has an absence proof.
func TestPostgresLifecycleCrashReceiptsRemainRecoverable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		delete    func(context.Context, StoredObject) error
		loseAfter bool
	}{
		{name: "before backend delete", delete: func(context.Context, StoredObject) error { return ErrUnavailable }},
		{name: "after backend delete lost acknowledgement", loseAfter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := testAttachmentRef(t, "93.1")
			ledger := newMemoryAttachmentLedger(100 << 20)
			descriptor := testPartDescriptor(ref)
			ledger.addRemote(ref, 1)
			ledger.setSource(ref, testPartRequest(ref), descriptor)
			base := newMemoryBlobStore()
			store := &deleteCrashBlobStore{BlobStore: base, fail: tc.delete, loseAfter: tc.loseAfter}
			repository := newRepositoryOwnerFixture(t, ledger, &lockedPartSource{payload: []byte("durable GC receipt"), descriptor: descriptor, completeDigest: true}, store, ref.account)
			if _, err := repository.Hydrate(context.Background(), ref); err != nil {
				t.Fatal("seed available lifecycle receipt")
			}
			if _, err := ledger.prepareAccountPurge(context.Background(), ref.account, repository.now(), 1); err != nil {
				t.Fatal("prepare durable purge receipt")
			}
			result, err := repository.purgeAccount(context.Background(), ref.account)
			if tc.loseAfter {
				if err != nil || result.Deleted != 1 || ledger.usedBytes() != 0 {
					t.Fatalf("post-delete acknowledgement recovery = %+v, %v; want exact absence finalization", result, err)
				}
				return
			}
			if !errors.Is(err, ErrUnavailable) || ledger.usedBytes() == 0 {
				t.Fatalf("pre-delete crash receipt = %+v, %v; quota must remain charged", result, err)
			}
			store.fail = nil
			result, err = repository.purgeAccount(context.Background(), ref.account)
			if err != nil || result.Deleted != 1 || ledger.usedBytes() != 0 {
				t.Fatalf("replayed purge = %+v, %v; exact receipt/quota did not converge", result, err)
			}
		})
	}
}

// TestPostgresPublishReceiptFailureRecoversAfterRestart models the DB crash
// boundary after create-only backend commit but before the exact version/size
// receipt is acknowledged. A fresh repository must adopt that one receipt,
// authenticate it, and make the binding available without another provider
// fetch or backend publication.
func TestPostgresPublishReceiptFailureRecoversAfterRestart(t *testing.T) {
	ref := testAttachmentRef(t, "93.2")
	base := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	base.addRemote(ref, 1)
	base.setSource(ref, testPartRequest(ref), descriptor)
	ledger := &recordPublishedFailpointLedger{memoryAttachmentLedger: base, failOnce: true}
	store := newMemoryBlobStore()
	source := &lockedPartSource{payload: []byte("restart exact publish receipt"), descriptor: descriptor, completeDigest: true}
	repository := newRepositoryOwnerFixtureWithoutAutomaticWake(t, ledger, source, store, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("post-commit receipt failure = %v, want unavailable", err)
	}
	if source.callCount() != 1 || len(store.objects) != 1 || base.reservedBytes() == 0 {
		t.Fatal("post-commit DB failure did not retain one durable publication candidate")
	}
	if err := repository.Close(); err != nil {
		t.Fatal("close crashed publisher")
	}
	restarted, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: source, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: repository.now,
	})
	if err != nil {
		t.Fatal("construct restarted publication reconciler")
	}
	defer restarted.Close()
	if err := restarted.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatalf("restart reconciliation = %v", err)
	}
	reader, err := restarted.Open(context.Background(), ref)
	if err != nil {
		t.Fatalf("reconciled published receipt was not available: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal("close reconciled reader")
	}
	if source.callCount() != 1 || base.reservedBytes() != 0 {
		t.Fatal("restart reconciliation refetched provider bytes or retained publication reservation")
	}
}

type recordPublishedFailpointLedger struct {
	*memoryAttachmentLedger
	failOnce bool
}

func (l *recordPublishedFailpointLedger) recordPublished(ref AttachmentRef, token claimToken, value publication) error {
	if l.failOnce {
		l.failOnce = false
		return ErrUnavailable
	}
	return l.memoryAttachmentLedger.recordPublished(ref, token, value)
}

type deleteCrashBlobStore struct {
	BlobStore
	fail      func(context.Context, StoredObject) error
	loseAfter bool
}

func (s *deleteCrashBlobStore) Delete(ctx context.Context, object StoredObject) error {
	if s.fail != nil {
		if err := s.fail(ctx, object); err != nil {
			return err
		}
	}
	if err := s.BlobStore.Delete(ctx, object); err != nil {
		return err
	}
	if s.loseAfter {
		s.loseAfter = false
		return ErrUnavailable
	}
	return nil
}

// s3DeleteCrashBlobStore exposes the same private ownership seams as the
// concrete S3 adapter while injecting the deterministic Delete failure. The
// generic crash wrapper intentionally has no private seams: otherwise it
// would falsely advertise managed paging for a non-S3 backend.
type s3DeleteCrashBlobStore struct {
	*s3BlobStore
	fail func(context.Context, StoredObject) error
}

func (s *s3DeleteCrashBlobStore) Delete(ctx context.Context, object StoredObject) error {
	if s.fail != nil {
		if err := s.fail(ctx, object); err != nil {
			return err
		}
	}
	return s.s3BlobStore.Delete(ctx, object)
}

func TestDeleteCrashBlobStorePreservesPrivateS3Markers(t *testing.T) {
	base, err := newS3BlobStore(s3BlobStoreConfig{bucket: "plainpost-test", prefix: s3ManagedPrefix, stageRoot: testFilesystemRoot(t), client: newRecordingS3Client()})
	if err != nil {
		t.Fatal("construct S3 failpoint fixture")
	}
	t.Cleanup(func() { _ = base.Close() })
	store := &s3DeleteCrashBlobStore{s3BlobStore: base, fail: func(context.Context, StoredObject) error { return ErrUnavailable }}
	if attachmentBackendFor(store) != attachmentBackendS3 {
		t.Fatal("delete failpoint lost the private S3 backend marker")
	}
	releaser, ok := any(store).(committedStageReleaser)
	if !ok {
		t.Fatal("delete failpoint lost the private committed-stage releaser")
	}
	pager, ok := any(store).(managedScanPager)
	if !ok || pager.managedScanScope() != base.managedScanScope() {
		t.Fatal("delete failpoint lost the private managed-scan pager")
	}
	upload, err := base.client.CreateMultipart(context.Background(), s3CreateMultipartRequest{bucket: base.bucket, key: base.objectKey(testBlobKey(97))})
	if err != nil {
		t.Fatal("create S3 failpoint MPU")
	}
	t.Cleanup(func() {
		_ = base.client.AbortMultipart(context.Background(), s3AbortMultipartRequest{bucket: base.bucket, key: base.objectKey(testBlobKey(97)), uploadID: upload.uploadID})
	})
	sawMultipart := false
	if _, err := pager.visitManagedPage(context.Background(), nil, attachmentReconcileBatch, func(entry ManagedEntry) error {
		sawMultipart = entry.kind == managedMultipart
		return nil
	}); err != nil || !sawMultipart {
		t.Fatal("delete failpoint pager did not forward S3 MPU evidence")
	}
	stage, err := store.Begin(context.Background(), mustStageLimit())
	if err != nil {
		t.Fatal("begin S3 failpoint stage")
	}
	if _, err := stage.Write([]byte("sealed failpoint stage")); err != nil {
		t.Fatal("write S3 failpoint stage")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("seal S3 failpoint stage")
	}
	if err := releaser.discardPublishedStage(context.Background(), stage.ID()); err != nil {
		t.Fatal("forward S3 committed-stage release")
	}
	if _, err := store.Resume(context.Background(), stage.ID()); !errors.Is(err, ErrNotFound) {
		t.Fatal("forwarded S3 committed-stage release retained sealed stage")
	}
}
