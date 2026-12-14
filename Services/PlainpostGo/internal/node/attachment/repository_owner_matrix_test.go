package attachment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestHydrateSameRefIsIdempotent catches a regression where two callers for
// one current descriptor each fetch and publish a separate attachment.
func TestHydrateSameRefIsIdempotent(t *testing.T) {
	ref := testAttachmentRef(t, "91.1")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	source := &lockedPartSource{payload: []byte("one authoritative fetch"), descriptor: descriptor, completeDigest: true}
	repository := newRepositoryOwnerFixture(t, ledger, source, newMemoryBlobStore(), ref.account)

	results := make(chan error, 2)
	for range 2 {
		go func() {
			info, err := repository.Hydrate(context.Background(), ref)
			if err == nil && info.State() != AttachmentAvailable {
				err = ErrCorrupt
			}
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal("same current attachment ref did not converge on one available binding")
		}
	}
	if source.callCount() != 1 {
		t.Fatal("same ref hydration performed more than one provider fetch")
	}
}

// TestHydrateDifferentMailboxBytesFailClosed catches accidental authority
// sharing when a provider presents different bytes for the same canonical
// message and part through two logical mailboxes.
func TestHydrateDifferentMailboxBytesFailClosed(t *testing.T) {
	first := testAttachmentRefForMailbox(t, "shared-message", "91.2", bytes.Repeat([]byte{0x11}, 32))
	second := testAttachmentRefForMailbox(t, "shared-message", "91.2", bytes.Repeat([]byte{0x22}, 32))
	ledger := newMemoryAttachmentLedger(100 << 20)
	for _, ref := range []AttachmentRef{first, second} {
		ledger.addRemote(ref, 1)
		ledger.setSource(ref, testPartRequest(ref), testPartDescriptor(ref))
	}
	source := &mailboxPartSource{parts: map[identity.LogicalMailboxID][]byte{
		first.logicalMailbox:  []byte("mailbox one bytes"),
		second.logicalMailbox: []byte("mailbox two bytes"),
	}}
	repository := newRepositoryOwnerFixture(t, ledger, source, newMemoryBlobStore(), first.account)
	if _, err := repository.Hydrate(context.Background(), first); err != nil {
		t.Fatal("first logical mailbox did not hydrate its own bytes")
	}
	if _, err := repository.Hydrate(context.Background(), second); !errors.Is(err, ErrConflict) {
		t.Fatal("different bytes for the same message/part were not rejected across logical mailboxes")
	}
	if _, err := repository.Open(context.Background(), second); !errors.Is(err, ErrNotHydrated) {
		t.Fatal("rejected second mailbox received the first mailbox binding")
	}
}

// TestHydrateCancellationBoundaryMatrix catches provider work beginning after
// cancellation has reached the repository work fence or the PartSource seam.
func TestHydrateCancellationBoundaryMatrix(t *testing.T) {
	t.Run("before durable claim", func(t *testing.T) {
		ref := testAttachmentRef(t, "91.3")
		ledger := newMemoryAttachmentLedger(100 << 20)
		descriptor := testPartDescriptor(ref)
		ledger.addRemote(ref, 1)
		ledger.setSource(ref, testPartRequest(ref), descriptor)
		source := &lockedPartSource{payload: []byte("must not fetch"), descriptor: descriptor, completeDigest: true}
		repository := newRepositoryOwnerFixture(t, ledger, source, newMemoryBlobStore(), ref.account)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := repository.Hydrate(ctx, ref); !errors.Is(err, context.Canceled) {
			t.Fatal("pre-claim cancellation was not preserved")
		}
		if source.callCount() != 0 || ledger.reservedBytes() != 0 {
			t.Fatal("pre-claim cancellation started provider work or retained quota")
		}
	})
	for _, tc := range []struct {
		name             string
		boundary         string
		partClose        bool
		publishingExists bool
	}{
		{name: "at provider fetch", boundary: "fetch"},
		{name: "at stage begin", boundary: "begin"},
		{name: "at claim stage attachment", boundary: "attach-stage"},
		{name: "while encryption writes ciphertext", boundary: "write"},
		{name: "after clean EOF canonical validation", boundary: "canonical-identity"},
		{name: "at provider close", partClose: true},
		{name: "at stage seal", boundary: "seal"},
		{name: "while checking duplicate canonical content", boundary: "available-blob"},
		{name: "before publication intent", boundary: "publish"},
		{name: "at create-only commit", boundary: "commit", publishingExists: true},
		{name: "while recording exact commit receipt", boundary: "record-published", publishingExists: true},
		{name: "at exact object check", boundary: "check", publishingExists: true},
		{name: "during authenticated read-back open", boundary: "open", publishingExists: true},
		{name: "at available transition", boundary: "available", publishingExists: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := testAttachmentRef(t, "91.4")
			base := newMemoryAttachmentLedger(100 << 20)
			descriptor := testPartDescriptor(ref)
			base.addRemote(ref, 1)
			base.setSource(ref, testPartRequest(ref), descriptor)
			ledger := &cancellationBoundaryLedger{memoryAttachmentLedger: base, boundary: tc.boundary}
			source := &lockedPartSource{payload: []byte("cancellation boundary payload"), descriptor: descriptor, completeDigest: true}
			var partSource PartSource = source
			if tc.boundary == "fetch" {
				source.fetchErr = context.Canceled
			}
			if tc.partClose {
				partSource = cancellationClosePartSource{PartSource: source}
			}
			store := &cancellationBoundaryBlobStore{BlobStore: newMemoryBlobStore(), boundary: tc.boundary}
			if tc.publishingExists {
				repository := newRepositoryOwnerFixtureWithoutAutomaticWake(t, ledger, partSource, store, ref.account)
				if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, context.Canceled) {
					t.Fatalf("Hydrate cancellation at %s = %v", tc.name, err)
				}
				info, _, statusErr := base.status(context.Background(), ref)
				if info.State() != AttachmentHydrating || base.reservedBytes() != maxAttachmentBytes || statusErr != nil {
					t.Fatal("post-publication cancellation lost recoverable claim evidence or quota")
				}
				return
			}
			repository := newRepositoryOwnerFixture(t, ledger, partSource, store, ref.account)
			if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, context.Canceled) {
				t.Fatalf("Hydrate cancellation at %s = %v", tc.name, err)
			}
			info, _, statusErr := base.status(context.Background(), ref)
			if info.State() != AttachmentRemote || base.reservedBytes() != 0 || statusErr != nil {
				t.Fatal("pre-publication cancellation did not release its claim exactly once")
			}
		})
	}
	t.Run("at provider seam reports the caller cancellation unchanged", func(t *testing.T) {
		ref := testAttachmentRef(t, "91.4")
		ledger := newMemoryAttachmentLedger(100 << 20)
		descriptor := testPartDescriptor(ref)
		ledger.addRemote(ref, 1)
		ledger.setSource(ref, testPartRequest(ref), descriptor)
		source := &lockedPartSource{descriptor: descriptor, completeDigest: true, fetchErr: context.Canceled}
		repository := newRepositoryOwnerFixture(t, ledger, source, newMemoryBlobStore(), ref.account)
		if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, context.Canceled) {
			t.Fatal("provider cancellation did not preserve the exact context error")
		}
		if source.callCount() != 1 || ledger.reservedBytes() != 0 {
			t.Fatal("provider cancellation did not release the exact hydration reservation")
		}
	})
}

// TestHydrateCancellationDuringRecordPublishedDoesNotWait proves a canceled
// request cannot remain blocked behind the durable publication receipt. The
// production PostgreSQL implementation must pass the caller context through
// this transaction; the bounded fake below is the deterministic RED seam.
func TestHydrateCancellationDuringRecordPublishedDoesNotWait(t *testing.T) {
	ref := testAttachmentRef(t, "91.40")
	base := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	base.addRemote(ref, 1)
	base.setSource(ref, testPartRequest(ref), descriptor)
	ledger := &blockingRecordPublishedLedger{
		memoryAttachmentLedger: base,
		entered:                make(chan struct{}),
		releaseCh:              make(chan struct{}),
	}
	repository := newRepositoryOwnerFixtureWithoutAutomaticWake(t, ledger, &lockedPartSource{
		payload: []byte("record cancellation boundary"), descriptor: descriptor, completeDigest: true,
	}, newMemoryBlobStore(), ref.account)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := repository.Hydrate(ctx, ref)
		result <- err
	}()
	select {
	case <-ledger.entered:
	case <-time.After(time.Second):
		t.Fatal("recordPublished was not reached")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Hydrate cancellation during recordPublished = %v", err)
		}
	case <-time.After(100 * time.Millisecond):
		close(ledger.releaseCh)
		<-result
		t.Fatal("Hydrate remained blocked after recordPublished caller cancellation")
	}
}

type blockingRecordPublishedLedger struct {
	*memoryAttachmentLedger
	entered   chan struct{}
	releaseCh chan struct{}
}

func (l *blockingRecordPublishedLedger) recordPublished(ref AttachmentRef, token claimToken, value publication) error {
	close(l.entered)
	<-l.releaseCh
	return l.memoryAttachmentLedger.recordPublished(ref, token, value)
}

func (l *blockingRecordPublishedLedger) recordPublishedContext(ctx context.Context, ref AttachmentRef, token claimToken, value publication) error {
	close(l.entered)
	select {
	case <-l.releaseCh:
		return l.memoryAttachmentLedger.recordPublished(ref, token, value)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestOpenRequiresCurrentExactBinding catches a lookup accidentally using a
// blob-wide authorization rather than the current ref-bound wrapper.
func TestOpenRequiresCurrentExactBinding(t *testing.T) {
	ref := testAttachmentRef(t, "91.5")
	otherPart := testAttachmentRefFor(t, string(ref.messageID), "91.6")
	otherMailbox := testAttachmentRefForMailbox(t, ref.messageID, ref.partPath, bytes.Repeat([]byte{0x33}, 32))
	ledger := newMemoryAttachmentLedger(100 << 20)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), testPartDescriptor(ref))
	store := &countingOpenBlobStore{BlobStore: newMemoryBlobStore()}
	repository := newRepositoryOwnerFixture(t, ledger, &lockedPartSource{payload: []byte("exact binding only"), descriptor: testPartDescriptor(ref), completeDigest: true}, store, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("seed exact attachment binding")
	}
	baseline := store.opens
	for _, wrong := range []AttachmentRef{otherPart, otherMailbox} {
		if _, err := repository.Open(context.Background(), wrong); !errors.Is(err, ErrNotFound) {
			t.Fatal("non-current attachment ref opened an available blob")
		}
	}
	if store.opens != baseline {
		t.Fatal("wrong ref reached ciphertext storage before exact binding authorization")
	}
}

// TestOpenCancellationAndCorruptionDoNotMarkSuccess catches a reader that
// reports a digest after either caller cancellation or tampered ciphertext.
func TestOpenCancellationAndCorruptionDoNotMarkSuccess(t *testing.T) {
	ref := testAttachmentRef(t, "91.7")
	ledger := newMemoryAttachmentLedger(100 << 20)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), testPartDescriptor(ref))
	store := &switchableOpenBlobStore{BlobStore: newMemoryBlobStore()}
	repository := newRepositoryOwnerFixture(t, ledger, &lockedPartSource{payload: []byte("authenticated attachment"), descriptor: testPartDescriptor(ref), completeDigest: true}, store, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("seed attachment for Open corruption matrix")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := repository.Open(ctx, ref); !errors.Is(err, context.Canceled) {
		t.Fatal("Open did not preserve caller cancellation before storage access")
	}
	store.tamper = true
	reader, err := repository.Open(context.Background(), ref)
	if reader != nil || !errors.Is(err, ErrCorrupt) {
		t.Fatal("tampered ciphertext was not rejected before a plaintext reader escaped")
	}
}

// TestOpenMidstreamCancellationTruncationAndExtensionNeverCompletes proves a
// returned reader never reports a verified digest for a canceled or malformed
// ciphertext stream. Every branch closes the reader before failing because
// repository Close intentionally drains active readers.
func TestOpenMidstreamCancellationTruncationAndExtensionNeverCompletes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func([]byte) []byte
		cancel bool
	}{
		{name: "midstream cancellation", cancel: true},
		{name: "truncated ciphertext", mutate: func(value []byte) []byte { return append([]byte(nil), value[:len(value)-1]...) }},
		{name: "extra ciphertext", mutate: func(value []byte) []byte { return append(append([]byte(nil), value...), 0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := testAttachmentRef(t, "91.22")
			ledger := newMemoryAttachmentLedger(100 << 20)
			ledger.addRemote(ref, 1)
			ledger.setSource(ref, testPartRequest(ref), testPartDescriptor(ref))
			store := newMemoryBlobStore()
			repository := newRepositoryOwnerFixture(t, ledger, &lockedPartSource{payload: bytes.Repeat([]byte("authenticated stream"), 1024), descriptor: testPartDescriptor(ref), completeDigest: true}, store, ref.account)
			if _, err := repository.Hydrate(context.Background(), ref); err != nil {
				t.Fatal("seed authenticated Open matrix")
			}
			if tc.mutate != nil {
				store.mu.Lock()
				for key, object := range store.objects {
					object.data = tc.mutate(object.data)
					store.objects[key] = object
				}
				store.mu.Unlock()
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reader, err := repository.Open(ctx, ref)
			if err != nil {
				t.Fatalf("Open valid binding = %v", err)
			}
			defer reader.Close()
			buffer := make([]byte, 64)
			_, firstErr := reader.Read(buffer)
			if tc.cancel {
				if firstErr != nil {
					t.Fatalf("initial authenticated read = %v", firstErr)
				}
				cancel()
			}
			_, restErr := io.ReadAll(reader)
			_, complete := reader.SHA256()
			if complete {
				t.Fatal("incomplete/canceled Open stream reported a verified digest")
			}
			if tc.cancel && !errors.Is(restErr, context.Canceled) {
				t.Fatalf("midstream Open cancellation = %v", restErr)
			}
			if tc.mutate != nil && firstErr == nil && restErr == nil {
				t.Fatal("truncated or extended ciphertext reached clean EOF")
			}
		})
	}
}

// TestQuotaDedupeChargesUniquePlaintextOnce catches quota accounting that
// charges a second ref after it adopts an existing account-local blob.
func TestQuotaDedupeChargesUniquePlaintextOnce(t *testing.T) {
	first := testAttachmentRef(t, "91.8")
	second := testAttachmentRef(t, "91.9")
	ledger := newMemoryAttachmentLedger(100 << 20)
	for _, ref := range []AttachmentRef{first, second} {
		ledger.addRemote(ref, 1)
		ledger.setSource(ref, testPartRequest(ref), testPartDescriptor(ref))
	}
	payload := []byte("deduplicated unique plaintext charge")
	repository := newRepositoryOwnerFixture(t, ledger, &lockedPartSource{payload: payload, completeDigest: true}, newMemoryBlobStore(), first.account)
	if _, err := repository.Hydrate(context.Background(), first); err != nil {
		t.Fatal("hydrate first dedupe ref")
	}
	if _, err := repository.Hydrate(context.Background(), second); err != nil {
		t.Fatal("hydrate second dedupe ref")
	}
	if ledger.usedBytes() != uint64(len(payload)) || ledger.reservedBytes() != 0 {
		t.Fatal("deduplicated refs did not leave one exact unique plaintext quota charge")
	}
}

func newRepositoryOwnerFixture(t *testing.T, ledger attachmentLedger, source PartSource, blobs BlobStore, account identity.AccountID) *Repository {
	t.Helper()
	repository, err := newAttachmentRepository(repositoryDependencies{ledger: ledger, source: source, blobs: blobs, roots: fixedAttachmentRootProvider{root: fixedRootKey()}})
	if err != nil {
		t.Fatal("construct repository owner fixture")
	}
	startAttachmentRepositoryForTest(t, repository, account)
	return repository
}

func newRepositoryOwnerFixtureWithoutAutomaticWake(t *testing.T, ledger attachmentLedger, source PartSource, blobs BlobStore, account identity.AccountID) *Repository {
	t.Helper()
	repository, err := newAttachmentRepository(repositoryDependencies{ledger: ledger, source: source, blobs: blobs, roots: fixedAttachmentRootProvider{root: fixedRootKey()}})
	if err != nil {
		t.Fatal("construct repository owner fixture")
	}
	startAttachmentRepositoryForTestWithMaintenanceStopped(t, repository, account)
	return repository
}

type lockedPartSource struct {
	mu             sync.Mutex
	payload        []byte
	descriptor     provider.PartDescriptor
	completeDigest bool
	fetchErr       error
	calls          int
}

func (s *lockedPartSource) FetchPart(_ context.Context, _ identity.LogicalMailboxID, request provider.PartRequest) (provider.FetchedPart, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.fetchErr != nil {
		return nil, s.fetchErr
	}
	descriptor := s.descriptor
	if descriptor.Path == "" {
		descriptor = provider.PartDescriptor{Path: request.Path, Filename: "fixture.bin", MIMEType: "application/octet-stream", Disposition: provider.DispositionAttachment}
	}
	return &testFetchedPart{reader: bytes.NewReader(append([]byte(nil), s.payload...)), descriptor: descriptor, completeDigest: s.completeDigest, hash: sha256.New()}, nil
}

func (s *lockedPartSource) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type mailboxPartSource struct {
	parts map[identity.LogicalMailboxID][]byte
}

func (s *mailboxPartSource) FetchPart(_ context.Context, mailbox identity.LogicalMailboxID, request provider.PartRequest) (provider.FetchedPart, error) {
	payload, found := s.parts[mailbox]
	if !found {
		return nil, ErrNotFound
	}
	descriptor := provider.PartDescriptor{Path: request.Path, Filename: "fixture.bin", MIMEType: "application/octet-stream", Disposition: provider.DispositionAttachment}
	return &testFetchedPart{reader: bytes.NewReader(append([]byte(nil), payload...)), descriptor: descriptor, completeDigest: true, hash: sha256.New()}, nil
}

// cancellationBoundaryBlobStore leaves every unaffected operation delegated to
// the real deterministic BlobStore. Each selected boundary returns the exact
// caller cancellation, which verifies repository cleanup rather than a mock's
// call history.
type cancellationBoundaryBlobStore struct {
	BlobStore
	boundary string
}

func (s *cancellationBoundaryBlobStore) Begin(ctx context.Context, limit StageLimit) (BlobStage, error) {
	if s.boundary == "begin" {
		return nil, context.Canceled
	}
	stage, err := s.BlobStore.Begin(ctx, limit)
	if err != nil {
		return nil, err
	}
	return cancellationBoundaryStage{BlobStage: stage, boundary: s.boundary}, nil
}

func (s *cancellationBoundaryBlobStore) Check(ctx context.Context, object StoredObject) (ObjectInfo, error) {
	if s.boundary == "check" {
		return ObjectInfo{}, context.Canceled
	}
	return s.BlobStore.Check(ctx, object)
}

func (s *cancellationBoundaryBlobStore) Open(ctx context.Context, object StoredObject) (io.ReadCloser, error) {
	if s.boundary == "open" {
		return nil, context.Canceled
	}
	return s.BlobStore.Open(ctx, object)
}

type cancellationBoundaryStage struct {
	BlobStage
	boundary string
}

func (s cancellationBoundaryStage) Write(value []byte) (int, error) {
	if s.boundary == "write" {
		return 0, context.Canceled
	}
	return s.BlobStage.Write(value)
}

func (s cancellationBoundaryStage) Seal(ctx context.Context) (StageInfo, error) {
	if s.boundary == "seal" {
		return StageInfo{}, context.Canceled
	}
	return s.BlobStage.Seal(ctx)
}

func (s cancellationBoundaryStage) Commit(ctx context.Context, key BlobKey) (StoredObject, error) {
	if s.boundary == "commit" {
		return StoredObject{}, context.Canceled
	}
	return s.BlobStage.Commit(ctx, key)
}

type cancellationBoundaryLedger struct {
	*memoryAttachmentLedger
	boundary string
}

func (l *cancellationBoundaryLedger) attachStage(ref AttachmentRef, token claimToken, stage StageID) error {
	if l.boundary == "attach-stage" {
		return context.Canceled
	}
	return l.memoryAttachmentLedger.attachStage(ref, token, stage)
}

func (l *cancellationBoundaryLedger) validateCanonicalIdentity(ctx context.Context, ref AttachmentRef, digest [32]byte, size uint64) error {
	if l.boundary == "canonical-identity" {
		return context.Canceled
	}
	return l.memoryAttachmentLedger.validateCanonicalIdentity(ctx, ref, digest, size)
}

func (l *cancellationBoundaryLedger) availableBlob(ctx context.Context, ref AttachmentRef, token claimToken, blob BlobKey) (storedBlob, error) {
	if l.boundary == "available-blob" {
		return storedBlob{}, context.Canceled
	}
	return l.memoryAttachmentLedger.availableBlob(ctx, ref, token, blob)
}

func (l *cancellationBoundaryLedger) publish(ref AttachmentRef, token claimToken, value publication) error {
	if l.boundary == "publish" {
		return context.Canceled
	}
	return l.memoryAttachmentLedger.publish(ref, token, value)
}

func (l *cancellationBoundaryLedger) recordPublished(ref AttachmentRef, token claimToken, value publication) error {
	if l.boundary == "record-published" {
		return context.Canceled
	}
	return l.memoryAttachmentLedger.recordPublished(ref, token, value)
}

func (l *cancellationBoundaryLedger) available(ref AttachmentRef, token claimToken, value publication) error {
	if l.boundary == "available" {
		return context.Canceled
	}
	return l.memoryAttachmentLedger.available(ref, token, value)
}

type cancellationClosePartSource struct{ PartSource }

func (s cancellationClosePartSource) FetchPart(ctx context.Context, mailbox identity.LogicalMailboxID, request provider.PartRequest) (provider.FetchedPart, error) {
	part, err := s.PartSource.FetchPart(ctx, mailbox, request)
	if err != nil {
		return nil, err
	}
	return cancellationCloseFetchedPart{FetchedPart: part}, nil
}

type cancellationCloseFetchedPart struct{ provider.FetchedPart }

func (p cancellationCloseFetchedPart) Close() error {
	_ = p.FetchedPart.Close()
	return context.Canceled
}

type switchableOpenBlobStore struct {
	BlobStore
	tamper bool
}

func (s *switchableOpenBlobStore) Open(ctx context.Context, object StoredObject) (io.ReadCloser, error) {
	if s.tamper {
		return io.NopCloser(bytes.NewReader([]byte("not a PPABLOB1 object"))), nil
	}
	return s.BlobStore.Open(ctx, object)
}
