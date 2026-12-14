package attachment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestAttachmentDiagnosticFailureUsesFixedFields(t *testing.T) {
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	attachmentDiagnosticFailure("hydrate", "provider-fetch", errors.New("private provider detail"))
	output := logs.String()
	if !strings.Contains(output, `msg=[DEBUG-sync-node-attachment]`) ||
		!strings.Contains(output, "category=hydrate") ||
		!strings.Contains(output, "stage=provider-fetch") ||
		!strings.Contains(output, "outcome=failed") ||
		!strings.Contains(output, "ok=false") ||
		!strings.Contains(output, "count_class=one") ||
		!strings.Contains(output, "error_class=unknown") {
		t.Fatalf("diagnostic record missing fixed fields: %q", output)
	}
	if strings.Contains(output, "private provider detail") {
		t.Fatalf("diagnostic record retained dependency detail: %q", output)
	}
}

func TestAttachmentDiagnosticFailureMapsOnlyFixedErrorClasses(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{name: "invalid", err: ErrInvalid, want: "invalid"},
		{name: "not found", err: ErrNotFound, want: "not_found"},
		{name: "not hydrated", err: ErrNotHydrated, want: "not_hydrated"},
		{name: "quota exceeded", err: ErrQuotaExceeded, want: "quota_exceeded"},
		{name: "conflict", err: ErrConflict, want: "conflict"},
		{name: "corrupt", err: ErrCorrupt, want: "corrupt"},
		{name: "unavailable", err: ErrUnavailable, want: "unavailable"},
		{name: "cleanup required", err: ErrCleanupRequired, want: "cleanup_required"},
		{name: "closed", err: ErrClosed, want: "closed"},
		{name: "canceled", err: context.Canceled, want: "canceled"},
		{name: "deadline", err: context.DeadlineExceeded, want: "deadline"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs strings.Builder
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(previous) })
			attachmentDiagnosticFailure("hydrate", "claim", tc.err)
			if !strings.Contains(logs.String(), "error_class="+tc.want) {
				t.Fatalf("diagnostic error class = %q, want %s", logs.String(), tc.want)
			}
		})
	}
}

func TestCapabilityOpenDiagnosticIdentifiesHydrateHandoff(t *testing.T) {
	account := capabilityAccount(t, "00000000-0000-4000-8000-000000000061")
	logical := capabilityMailbox(t, 61)
	store := &capabilityStoreFake{}
	repository := &capabilityRepositoryFake{hydrateErr: ErrUnavailable}
	service, err := newCapabilityService(store, repository, bytes.NewReader(bytes.Repeat([]byte{21}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	handle, err := service.Issue(context.Background(), account, logical, "message-61", mail.Attachment{PartID: "2.2", Filename: "inline.png", MIME: "image/png", Size: 4, Disposition: mail.DispositionInline})
	if err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	if _, err := service.Open(context.Background(), account, handle); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Open() = %v, want unavailable", err)
	}
	if !strings.Contains(logs.String(), "category=open") || !strings.Contains(logs.String(), "stage=capability-hydrate-handoff") {
		t.Fatalf("capability handoff diagnostic = %q, want fixed resolve/hydrate stage", logs.String())
	}
}

// TestHydrateStreamsProviderThroughEncryption proves the repository does not
// create a plaintext staging object: the fake backend receives PPABLOB1 bytes
// only, while the caller sees plaintext only after the complete read-back and
// available transition.
func TestHydrateStreamsProviderThroughEncryption(t *testing.T) {
	ref := testAttachmentRef(t, "4.2")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	plain := []byte("repository plaintext must never become a stage")
	source := &testPartSource{payload: plain, descriptor: descriptor, completeDigest: true}
	store := newMemoryBlobStore()
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: source, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
		now: func() time.Time { return time.Now().UTC() },
	})
	if err != nil {
		t.Fatal("repository construction rejected valid private dependencies")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	info, err := repository.Hydrate(context.Background(), ref)
	if err != nil || info.State() != AttachmentAvailable || info.Size() != uint64(len(plain)) || !info.HasVerifiedDigest() {
		t.Fatalf("hydration availability = state %q size %d digest %t error %v", info.State(), info.Size(), info.HasVerifiedDigest(), err)
	}
	if source.calls != 1 || source.request.ExpectedSize != nil {
		t.Fatal("hydration did not use exactly one unpinned Task 4 fetch")
	}
	for _, object := range store.objects {
		if bytes.Contains(object.data, plain) {
			t.Fatal("ciphertext backend retained a plaintext stage")
		}
	}
	reader, err := repository.Open(context.Background(), ref)
	if err != nil {
		t.Fatal("Open rejected a complete available attachment")
	}
	got, readErr := io.ReadAll(reader)
	digest, complete := reader.SHA256()
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(got, plain) || !complete || digest != sha256.Sum256(plain) {
		t.Fatal("Open did not expose exactly the authenticated plaintext")
	}
}

// TestHydrateRejectsDirtyEOFDescriptorAndDigestMismatch ensures a provider
// reader cannot publish bytes merely because encryption reached a local EOF.
// The Task 4 completion digest and exact descriptor remain independent proof.
func TestHydrateRejectsDirtyEOFDescriptorAndDigestMismatch(t *testing.T) {
	for _, tc := range []struct {
		name       string
		descriptor provider.PartDescriptor
		complete   bool
	}{
		{name: "dirty EOF", complete: false},
		{name: "descriptor mismatch", descriptor: provider.PartDescriptor{Path: "9.9", Filename: "other", MIMEType: "application/octet-stream", Disposition: provider.DispositionAttachment, DeclaredSize: 1}, complete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := testAttachmentRef(t, "5.1")
			ledger := newMemoryAttachmentLedger(100 << 20)
			expected := testPartDescriptor(ref)
			ledger.addRemote(ref, 1)
			ledger.setSource(ref, testPartRequest(ref), expected)
			actual := tc.descriptor
			if actual.Path == "" {
				actual = expected
			}
			source := &testPartSource{payload: []byte("not publishable"), descriptor: actual, completeDigest: tc.complete}
			repository, err := newAttachmentRepository(repositoryDependencies{
				ledger: ledger, source: source, blobs: newMemoryBlobStore(), roots: fixedAttachmentRootProvider{root: fixedRootKey()},
			})
			if err != nil {
				t.Fatal("repository construction failed")
			}
			startAttachmentRepositoryForTest(t, repository, ref.account)
			if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrCorrupt) && !errors.Is(err, ErrConflict) {
				t.Fatal("dirty provider evidence reached publication")
			}
			if ledger.reservedBytes() != 0 {
				t.Fatal("rejected provider evidence retained a quota reservation")
			}
		})
	}
}

// TestOpenNeverImplicitlyFetches makes the public two-operation interface
// enforce lazy hydration rather than treating Open as a cache-miss fetch.
func TestOpenNeverImplicitlyFetches(t *testing.T) {
	ref := testAttachmentRef(t, "6.1")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	source := &testPartSource{payload: []byte("must stay unfetched"), descriptor: descriptor, completeDigest: true}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: source, blobs: newMemoryBlobStore(), roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Open(context.Background(), ref); !errors.Is(err, ErrNotHydrated) {
		t.Fatal("Open fetched a remote attachment")
	}
	if source.calls != 0 {
		t.Fatal("Open invoked the provider for a remote attachment")
	}
}

// TestHydrateDeduplicatesVerifiedContentWithinOneAccount proves that a second
// logical attachment binding does not publish a second ciphertext object or
// charge unique plaintext quota twice. The second provider read is deliberate:
// mailbox bindings never inherit byte authority merely from matching metadata.
func TestHydrateDeduplicatesVerifiedContentWithinOneAccount(t *testing.T) {
	first := testAttachmentRef(t, "7.1")
	second := testAttachmentRef(t, "7.2")
	ledger := newMemoryAttachmentLedger(100 << 20)
	ledger.addRemote(first, 1)
	ledger.addRemote(second, 1)
	ledger.setSource(first, testPartRequest(first), testPartDescriptor(first))
	ledger.setSource(second, testPartRequest(second), testPartDescriptor(second))
	payload := []byte("same verified bytes under two attachment bindings")
	source := &dedupePartSource{payload: payload}
	store := newMemoryBlobStore()
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: source, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, first.account)
	if _, err := repository.Hydrate(context.Background(), first); err != nil {
		t.Fatal("first hydration failed")
	}
	if _, err := repository.Hydrate(context.Background(), second); err != nil {
		t.Fatal("duplicate hydration was not adopted")
	}
	if source.calls != 2 {
		t.Fatal("each attachment binding did not perform its own authoritative fetch")
	}
	if len(store.objects) != 1 {
		t.Fatal("deduplicated content created more than one ciphertext object")
	}
	ledger.mu.Lock()
	used := ledger.used
	ledger.mu.Unlock()
	if used != uint64(len(payload)) {
		t.Fatal("deduplicated content charged unique plaintext quota more than once")
	}
}

// TestHydrateRecordsPublishingIntentBeforeCommit catches the crash window in
// which a create-only backend commit succeeds but no durable row contains the
// sealed stage, wrappers, token, lease, and cleanup deadline needed to resume
// or authenticate it after a lost acknowledgement.
func TestHydrateRecordsPublishingIntentBeforeCommit(t *testing.T) {
	ref := testAttachmentRef(t, "8.1")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := &publicationOrderBlobStore{
		BlobStore: newMemoryBlobStore(),
		intentRecorded: func() bool {
			ledger.mu.Lock()
			defer ledger.mu.Unlock()
			binding := ledger.bindings[ref]
			return binding != nil && binding.publish != nil && binding.publish.stage != (StageID{}) && binding.publish.publishToken != ([16]byte{}) && binding.publish.envelope.valid() && binding.publish.canonical != (canonicalWrapper{}) && binding.publish.reference != (referenceWrapper{})
		},
	}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger,
		source: &testPartSource{payload: []byte("publish intent must precede object commit"), descriptor: descriptor, completeDigest: true},
		blobs:  store,
		roots:  fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("repository construction failed")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatalf("hydration committed before durable publishing intent: %v", err)
	}
	if !store.observedCommit {
		t.Fatal("hydration did not reach the create-only publication boundary")
	}
}

type publicationOrderBlobStore struct {
	BlobStore
	intentRecorded func() bool
	observedCommit bool
}

func (s *publicationOrderBlobStore) Begin(ctx context.Context, limit StageLimit) (BlobStage, error) {
	stage, err := s.BlobStore.Begin(ctx, limit)
	if err != nil {
		return nil, err
	}
	return publicationOrderStage{BlobStage: stage, store: s}, nil
}

func (s *publicationOrderBlobStore) Resume(ctx context.Context, id StageID) (BlobStage, error) {
	stage, err := s.BlobStore.Resume(ctx, id)
	if err != nil {
		return nil, err
	}
	return publicationOrderStage{BlobStage: stage, store: s}, nil
}

type publicationOrderStage struct {
	BlobStage
	store *publicationOrderBlobStore
}

func (s publicationOrderStage) Commit(ctx context.Context, key BlobKey) (StoredObject, error) {
	s.store.observedCommit = true
	if s.store.intentRecorded == nil || !s.store.intentRecorded() {
		return StoredObject{}, ErrConflict
	}
	return s.BlobStage.Commit(ctx, key)
}

type fixedAttachmentRootProvider struct{ root [32]byte }

func (p fixedAttachmentRootProvider) rootFor(context.Context, identity.AccountID) (attachmentRoots, error) {
	return testRoots(p.root), nil
}

type testPartSource struct {
	payload        []byte
	descriptor     provider.PartDescriptor
	completeDigest bool
	calls          int
	request        provider.PartRequest
	logicalMailbox identity.LogicalMailboxID
}

type dedupePartSource struct {
	payload []byte
	calls   int
}

func (s *dedupePartSource) FetchPart(_ context.Context, _ identity.LogicalMailboxID, request provider.PartRequest) (provider.FetchedPart, error) {
	s.calls++
	descriptor := provider.PartDescriptor{
		Path: request.Path, Filename: "fixture.bin", MIMEType: "application/octet-stream",
		Disposition: provider.DispositionAttachment, DeclaredSize: 0,
	}
	return &testFetchedPart{reader: bytes.NewReader(append([]byte(nil), s.payload...)), descriptor: descriptor, completeDigest: true, hash: sha256.New()}, nil
}

func (s *testPartSource) FetchPart(_ context.Context, mailbox identity.LogicalMailboxID, request provider.PartRequest) (provider.FetchedPart, error) {
	s.calls++
	s.logicalMailbox = mailbox
	s.request = request
	return &testFetchedPart{reader: bytes.NewReader(append([]byte(nil), s.payload...)), descriptor: s.descriptor, completeDigest: s.completeDigest, hash: sha256.New()}, nil
}

type testFetchedPart struct {
	reader         *bytes.Reader
	descriptor     provider.PartDescriptor
	hash           hash.Hash
	read           uint64
	complete       bool
	completeDigest bool
	closed         bool
}

func (p *testFetchedPart) Read(destination []byte) (int, error) {
	if p.closed {
		return 0, ErrClosed
	}
	count, err := p.reader.Read(destination)
	if count > 0 {
		p.read += uint64(count)
		_, _ = p.hash.Write(destination[:count])
	}
	if errors.Is(err, io.EOF) {
		p.complete = true
	}
	return count, err
}

func (p *testFetchedPart) Close() error                        { p.closed = true; return nil }
func (p *testFetchedPart) Descriptor() provider.PartDescriptor { return p.descriptor }
func (p *testFetchedPart) BytesRead() uint64                   { return p.read }
func (p *testFetchedPart) SHA256() ([32]byte, bool) {
	var digest [32]byte
	copy(digest[:], p.hash.Sum(nil))
	return digest, p.complete && p.completeDigest
}

func testPartDescriptor(ref AttachmentRef) provider.PartDescriptor {
	return provider.PartDescriptor{Path: ref.partPath, Filename: "fixture.bin", MIMEType: "application/octet-stream", Disposition: provider.DispositionAttachment, DeclaredSize: 0}
}

func testPartRequest(ref AttachmentRef) provider.PartRequest {
	return provider.PartRequest{Ref: provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: ref.logicalMailbox, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}}, RawID: "raw-id"}, Path: ref.partPath}
}
