package clientapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

func currentAuthorityLoaderStubFor(principal sessionauth.Principal) currentAuthorityLoaderStub {
	return currentAuthorityLoaderStub{state: accounttrust.Head{Checkpoint: trust.TrustCheckpoint{Epoch: principal.TrustEpoch, Revision: 1}, CommitWire: []byte("verified")}}
}

// uploadResolutionStore resolves Drafts through the stub and reads draft uploads from the
// live repository.
type uploadResolutionStore struct {
	*mutationResolutionStoreStub
	repository *postgres.Repository
}

func (s uploadResolutionStore) ReadDraftUploadContent(ctx context.Context, account identity.AccountID, digest [sha256.Size]byte, total int64, now time.Time) ([]byte, error) {
	return s.repository.ReadDraftUploadContent(ctx, account, digest, total, now)
}

// A draft far over the inline cap goes up in chunks, its signed save names it by digest,
// the resolver parses the upload's exact bytes, the Node stores them, and another device
// reads them back through the held-draft reference and chunk reads.
func TestLiveReferencedSaveDraftRoundTripsALargeDraft(t *testing.T) {
	repository, account, logical := liveClientMutationRepository(t)
	ctx := context.Background()
	principal := mutationVerifierPrincipal(t)
	now := time.Now().UTC()
	content := largeDraftRFC5322("drf_large", 3<<20)
	digest := sha256.Sum256(content)
	key := postgres.DraftUploadKey{Digest: digest, TotalBytes: int64(len(content))}

	service := &Service{draftUploads: repository, currentAuthority: currentAuthorityLoaderStubFor(principal)}
	var status DraftUploadStatus
	for offset := 0; offset < len(content); offset += draftUploadChunkBytes {
		chunk := DraftUploadChunk{Digest: digest, TotalBytes: uint32(len(content)), Offset: uint32(offset), Chunk: content[offset:min(len(content), offset+draftUploadChunkBytes)]}
		raw, err := EncodeDraftUploadChunkV1(chunk)
		if err != nil || len(raw) > 1<<20 {
			t.Fatalf("chunk %d wire = %d bytes, %v", offset, len(raw), err)
		}
		if status, err = service.PutDraftUploadChunk(ctx, principal, chunk); err != nil {
			t.Fatalf("chunk %d = %v", offset, err)
		}
	}
	if status.ReceivedBytes != uint32(len(content)) {
		t.Fatalf("upload status = %#v", status)
	}

	_, unsigned := mutationVerifierOperationWithVariant(t, principal, logical, "referenced-live-save", referencedSaveVariant(content, []byte("**Here**")))
	stub := &mutationResolutionStoreStub{destinations: map[provider.SpecialUse]provider.MailboxRef{provider.SpecialUseDrafts: {Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, ExpectedUIDValidity: 17}}}
	resolver, err := newMutationSemanticResolver(uploadResolutionStore{mutationResolutionStoreStub: stub, repository: repository}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	child, err := resolver.ResolveOperationOrdinal(ctx, principal, Operation{Unsigned: unsigned, Signature: make([]byte, 64)}, 0)
	if err != nil || child.Draft == nil || !bytes.Equal(child.Draft.Draft.RFC5322, content) || !bytes.Equal(child.Draft.Draft.ContentDigest, digest[:]) {
		t.Fatalf("resolved = %v", err)
	}

	stored := child.Draft.Draft
	stored.SyncState = mail.DraftAppended
	stored.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "77"}
	if err := repository.SaveDraft(ctx, account, stored, 0); err != nil {
		t.Fatalf("the Node refused to store a %d-byte draft: %v", len(content), err)
	}
	back, err := repository.ReadDraft(ctx, account, stored.ID)
	if err != nil || !bytes.Equal(back.RFC5322, content) || !bytes.Equal(back.ContentDigest, digest[:]) || len(back.Body) > mail.MaxTextBytes {
		t.Fatalf("stored draft = %d bytes, %v", len(back.RFC5322), err)
	}
	// Once the draft holds the bytes, a replay of the same save reads them from it even
	// after the upload expired.
	if got, err := repository.ReadDraftUploadContent(ctx, account, key.Digest, key.TotalBytes, now.Add(postgres.DraftUploadLifetime)); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("replay after expiry = %d bytes, %v", len(got), err)
	}

	scheduleLiveSend(t, repository, account, logical, "job-large", string(stored.ID))
	reader := heldDraftReader{store: repository}
	held, err := reader.readHeldDraft(ctx, account, HeldDraftReadRequest{LogicalMailboxID: logical, DraftID: string(stored.ID)})
	if err != nil || held.RFC5322 != nil || !bytes.Equal(held.RFC5322Digest, digest[:]) || held.RFC5322Bytes != uint32(len(content)) || string(held.BodyMarkdown) != "**Here**" {
		t.Fatalf("held read = %#v, %v", held.RFC5322Bytes, err)
	}
	if _, err := EncodeHeldDraftV1(held); err != nil {
		t.Fatalf("held wire: %v", err)
	}
	var assembled []byte
	for offset := uint32(0); offset < held.RFC5322Bytes; offset += draftUploadChunkBytes {
		chunk, err := reader.readHeldDraftChunk(ctx, account, HeldDraftChunkRequest{LogicalMailboxID: logical, DraftID: string(stored.ID), Revision: held.Revision, Offset: offset})
		if err != nil {
			t.Fatalf("held chunk %d = %v", offset, err)
		}
		assembled = append(assembled, chunk.Chunk...)
	}
	if !bytes.Equal(assembled, content) {
		t.Fatal("held chunks do not reassemble the draft")
	}
}

// A referenced save whose upload the Node does not have is a deterministic, terminal
// parent conflict, and its exact replay stays terminal.
func TestLiveReferencedSaveWithoutItsUploadIsATerminalConflict(t *testing.T) {
	repository, account, logical := liveClientMutationRepository(t)
	principal := mutationVerifierPrincipal(t)
	content := largeDraftRFC5322("drf_missing", 400<<10)
	canonical, unsigned := mutationVerifierOperationWithVariant(t, principal, logical, "referenced-missing-upload", referencedSaveVariant(content, nil))
	stub := &mutationResolutionStoreStub{destinations: map[provider.SpecialUse]provider.MailboxRef{provider.SpecialUseDrafts: {Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, ExpectedUIDValidity: 17}}}
	semantic, err := newMutationSemanticResolver(uploadResolutionStore{mutationResolutionStoreStub: stub, repository: repository}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := newMutationVerifier(&mutationTranscriptAuthorityStub{}, semantic)
	if err != nil {
		t.Fatal(err)
	}
	providerSession := &malformedDraftFlowProviderSession{}
	owner, err := nodesession.New(logical, providerSession)
	if err != nil {
		t.Fatal(err)
	}
	mutations, err := mutation.New(repository, account, verifier, []*nodesession.Owner{owner}, malformedDraftFlowCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{mutations: mutations}
	for attempt := 0; attempt < 2; attempt++ {
		got, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical})
		if err != nil || got != (MutationResult{IdempotencyKey: unsigned.IdempotencyKey, State: "conflicted"}) {
			t.Fatalf("attempt %d = %#v, %v; want terminal conflicted", attempt+1, got, err)
		}
	}
	if len(stub.specialCalls) != 1 || providerSession.calls != 0 {
		t.Fatalf("the terminal replay resolved again: special=%d provider=%d", len(stub.specialCalls), providerSession.calls)
	}
}
