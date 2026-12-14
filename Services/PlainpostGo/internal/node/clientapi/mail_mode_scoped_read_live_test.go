package clientapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment/attachmenttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// End to end over the durable projection, the durable capability store and
// the production attachment repository: with two provider accounts in one
// Plainpost account, account B's message and attachment are not found through
// account A's scope (and the provider is never asked for the part), are served
// through B's scope, and the legacy routes still serve both accounts.
func TestMailModeLiveScopedReadsServeOnlyTheScopedProviderAccount(t *testing.T) {
	repository, account, accountA := liveClientMutationRepository(t)
	ctx := context.Background()
	principal := mutationVerifierPrincipal(t)
	accountB, absent := clientMailbox(t, 112), clientMailbox(t, 113)
	for logical, identityValue := range map[identity.LogicalMailboxID]string{accountA: "ada@example.test", accountB: "grace@example.test"} {
		if err := repository.EnsureGenericProviderSession(ctx, account, logical, "DRAFTS", 1, liveMailModeGenericConfig(account, logical, identityValue)); err != nil {
			t.Fatal(err)
		}
	}
	commitLiveScopedMessage(t, repository, account, accountA, "scoped-a", time.Date(2026, 9, 17, 9, 0, 0, 0, time.UTC))
	commitLiveScopedMessage(t, repository, account, accountB, "scoped-b", time.Date(2026, 9, 17, 10, 0, 0, 0, time.UTC))

	secretStore := &clientProjectionSecretStore{key: cursorKey(111)}
	root := attachmenttest.Root(t)
	blobs, err := attachment.NewFilesystemBlobStore(root, attachment.InstallationNamespace)
	if err != nil {
		t.Fatal(err)
	}
	source := &liveScopedPartSource{}
	attachments, err := repository.NewAttachmentRepository(ctx, secretStore, source, blobs, 100<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = attachments.Close() })
	if err := attachments.StartMaintenance(ctx, account); err != nil {
		t.Fatal(err)
	}
	counting := &liveScopedAttachmentRepository{inner: attachments}
	capabilities, err := attachment.NewCapabilityService(repository, counting)
	if err != nil {
		t.Fatal(err)
	}
	service := newService(postgresProjectionStore{repository: repository}, secretStore, capabilities)

	// The test verifier always presents sequence 1, so each request gets a
	// fresh sequence window.
	serve := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		sessionauth.Middleware(clientAPIHTTPVerifier{principal: principal}, sessionauth.NewSequenceWindow())(newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady})).ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response
	}
	messageB := mailScopedMessageSegment("scoped-b")
	messageA := mailScopedMessageSegment("scoped-a")

	// B's message through A's scope, and through a logical mailbox the
	// account does not have: the legacy not-found.
	for _, scope := range []identity.LogicalMailboxID{accountA, absent} {
		assertClientAPIProblem(t, serve(mailScopedPath("messages", scope, messageB)), http.StatusNotFound, ProblemConflict)
	}
	assertClientAPIProblem(t, serve(mailScopedPath("messages", accountA, mailScopedMessageSegment("scoped-missing"))), http.StatusNotFound, ProblemConflict)

	// B's message through B's scope carries exactly the legacy bytes.
	scopedB := serve(mailScopedPath("messages", accountB, messageB))
	legacyB := serve("/v1/messages/" + messageB)
	if scopedB.Code != http.StatusOK || legacyB.Code != http.StatusOK || !bytes.Equal(scopedB.Body.Bytes(), legacyB.Body.Bytes()) {
		t.Fatalf("B through B's scope = %d %s; legacy = %d %s", scopedB.Code, scopedB.Body.String(), legacyB.Code, legacyB.Body.String())
	}
	resultB, err := DecodeMessageResultV1(scopedB.Body.Bytes())
	if err != nil || resultB.Message.ID != "scoped-b" || len(resultB.Message.Attachments) != 1 {
		t.Fatalf("B message family = %#v, %v", resultB, err)
	}
	capabilityB := resultB.Message.Attachments[0].ID
	legacyA := serve("/v1/messages/" + messageA)
	resultA, err := DecodeMessageResultV1(legacyA.Body.Bytes())
	if legacyA.Code != http.StatusOK || err != nil || len(resultA.Message.Attachments) != 1 {
		t.Fatalf("legacy A message = %d %#v, %v", legacyA.Code, resultA, err)
	}
	capabilityA := resultA.Message.Attachments[0].ID
	if scopedA := serve(mailScopedPath("messages", accountA, messageA)); scopedA.Code != http.StatusOK || !bytes.Equal(scopedA.Body.Bytes(), legacyA.Body.Bytes()) {
		t.Fatalf("A through A's scope = %d %s", scopedA.Code, scopedA.Body.String())
	}
	assertClientAPIProblem(t, serve(mailScopedPath("messages", accountB, messageA)), http.StatusNotFound, ProblemConflict)

	// B's attachment through A's scope (and a foreign logical mailbox) is not
	// found before any hydrate, open or provider fetch.
	for _, scope := range []identity.LogicalMailboxID{accountA, absent} {
		assertClientAPIProblem(t, serve(mailScopedPath("attachments", scope, capabilityB)), http.StatusNotFound, ProblemConflict)
	}
	assertClientAPIProblem(t, serve(mailScopedPath("attachments", accountB, capabilityA)), http.StatusNotFound, ProblemConflict)
	if hydrates, opens := counting.counts(); hydrates != 0 || opens != 0 || source.fetchCount() != 0 {
		t.Fatalf("refused scoped attachment opens reached the repository: hydrate=%d open=%d fetch=%d", hydrates, opens, source.fetchCount())
	}

	// Through B's scope the attachment streams; the legacy route still serves
	// both accounts' attachments.
	for _, test := range []struct{ name, path, want string }{
		{name: "B through B's scope", path: mailScopedPath("attachments", accountB, capabilityB), want: "scoped-b"},
		{name: "B through the legacy route", path: "/v1/attachments/" + capabilityB, want: "scoped-b"},
		{name: "A through A's scope", path: mailScopedPath("attachments", accountA, capabilityA), want: "scoped-a"},
		{name: "A through the legacy route", path: "/v1/attachments/" + capabilityA, want: "scoped-a"},
	} {
		response := serve(test.path)
		if response.Code != http.StatusOK || response.Body.String() != liveScopedPartBytes(test.want) {
			t.Fatalf("%s = %d %q", test.name, response.Code, response.Body.String())
		}
	}
	if hydrates, opens := counting.counts(); hydrates != 4 || opens != 4 {
		t.Fatalf("served attachment opens: hydrate=%d open=%d, want 4/4", hydrates, opens)
	}
}

// commitLiveScopedMessage commits one baseline-complete page whose message
// has one remote 4-byte text/plain attachment at the canonical part path "2".
func commitLiveScopedMessage(t *testing.T, repository *postgres.Repository, account identity.AccountID, logical identity.LogicalMailboxID, id string, receivedAt time.Time) {
	t.Helper()
	ctx := context.Background()
	checkpoint, err := repository.LoadMailboxCheckpoint(ctx, account, logical, "DRAFTS")
	if err != nil {
		t.Fatal(err)
	}
	delta := liveClientProjectionDelta(logical, id, "thread-"+id, "raw-"+id, "mailmode "+id, checkpoint.Revision)
	delta.ExpectedCursor, delta.Cursor = checkpoint.Cursor, checkpoint.Cursor+"+"+id
	delta.BaselineComplete = true
	delta.Messages[0].ReceivedAt = receivedAt
	delta.Messages[0].Attachments[0].PartID = liveScopedPartPath
	if _, err := repository.CommitProjectionDelta(ctx, account, delta); err != nil {
		t.Fatal(err)
	}
}

const liveScopedPartPath = "2"

// liveScopedPartBytes is the 4-byte part body of a live scoped message.
func liveScopedPartBytes(messageID string) string {
	return messageID[len(messageID)-4:]
}

type liveScopedAttachmentRepository struct {
	inner          attachment.AttachmentRepository
	mu             sync.Mutex
	hydrate, opens int
}

func (repository *liveScopedAttachmentRepository) Hydrate(ctx context.Context, ref attachment.AttachmentRef) (attachment.AttachmentInfo, error) {
	repository.mu.Lock()
	repository.hydrate++
	repository.mu.Unlock()
	return repository.inner.Hydrate(ctx, ref)
}

func (repository *liveScopedAttachmentRepository) Open(ctx context.Context, ref attachment.AttachmentRef) (attachment.AttachmentReader, error) {
	repository.mu.Lock()
	repository.opens++
	repository.mu.Unlock()
	return repository.inner.Open(ctx, ref)
}

func (repository *liveScopedAttachmentRepository) counts() (int, int) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	return repository.hydrate, repository.opens
}

// liveScopedPartSource serves the synthetic part of a live mail-mode message
// from its raw provider ID, standing in for the provider session.
type liveScopedPartSource struct {
	mu      sync.Mutex
	fetches int
}

func (source *liveScopedPartSource) FetchPart(_ context.Context, _ identity.LogicalMailboxID, request provider.PartRequest) (provider.FetchedPart, error) {
	source.mu.Lock()
	source.fetches++
	source.mu.Unlock()
	messageID := strings.TrimPrefix(request.Ref.RawID, "raw-")
	body := []byte(liveScopedPartBytes(messageID))
	return &liveScopedFetchedPart{reader: bytes.NewReader(body), digest: sha256.Sum256(body), descriptor: provider.PartDescriptor{
		Path: request.Path, Filename: "attachment-" + messageID, MIMEType: "text/plain", Disposition: provider.DispositionNone, DeclaredSize: uint64(len(body)),
	}}, nil
}

func (source *liveScopedPartSource) fetchCount() int {
	source.mu.Lock()
	defer source.mu.Unlock()
	return source.fetches
}

type liveScopedFetchedPart struct {
	reader     *bytes.Reader
	read       uint64
	digest     [32]byte
	descriptor provider.PartDescriptor
}

func (part *liveScopedFetchedPart) Read(destination []byte) (int, error) {
	count, err := part.reader.Read(destination)
	part.read += uint64(count)
	return count, err
}
func (part *liveScopedFetchedPart) Close() error                        { return nil }
func (part *liveScopedFetchedPart) Descriptor() provider.PartDescriptor { return part.descriptor }
func (part *liveScopedFetchedPart) BytesRead() uint64                   { return part.read }
func (part *liveScopedFetchedPart) SHA256() ([sha256.Size]byte, bool) {
	return part.digest, part.read == uint64(part.reader.Size())
}

var (
	_ attachment.PartSource = (*liveScopedPartSource)(nil)
	_ io.ReadCloser         = (*liveScopedFetchedPart)(nil)
)
