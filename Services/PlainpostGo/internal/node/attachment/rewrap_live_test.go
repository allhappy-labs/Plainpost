package attachment

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"os"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// revisionedTestSecrets is an in-memory secrets.SecretStore with revisions.
// failPut, when set, fails the next PutIfRevision (a crash between rewrap
// and drop).
type revisionedTestSecrets struct {
	mu        sync.Mutex
	values    map[secrets.SecretRef][]byte
	revisions map[secrets.SecretRef]uint64
	failPut   error
}

func newRevisionedTestSecrets() *revisionedTestSecrets {
	return &revisionedTestSecrets{values: map[secrets.SecretRef][]byte{}, revisions: map[secrets.SecretRef]uint64{}}
}

func (s *revisionedTestSecrets) Put(_ context.Context, ref secrets.SecretRef, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.values[ref]; ok {
		return secrets.ErrConflict
	}
	s.values[ref], s.revisions[ref] = bytes.Clone(value), 1
	return nil
}

func (s *revisionedTestSecrets) Get(_ context.Context, ref secrets.SecretRef) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.values[ref]
	if !ok {
		return nil, secrets.ErrNotFound
	}
	return bytes.Clone(value), nil
}

func (s *revisionedTestSecrets) Delete(_ context.Context, ref secrets.SecretRef) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, ref)
	delete(s.revisions, ref)
	return nil
}

func (s *revisionedTestSecrets) Rotate(context.Context, secrets.KeyVersion) error { return nil }

func (s *revisionedTestSecrets) GetRevision(_ context.Context, ref secrets.SecretRef) ([]byte, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.values[ref]
	if !ok {
		return nil, 0, secrets.ErrNotFound
	}
	return bytes.Clone(value), s.revisions[ref], nil
}

func (s *revisionedTestSecrets) PutIfRevision(_ context.Context, ref secrets.SecretRef, value []byte, expected uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failPut; err != nil {
		s.failPut = nil
		return err
	}
	if s.revisions[ref] != expected {
		return secrets.ErrConflict
	}
	s.values[ref] = bytes.Clone(value)
	s.revisions[ref]++
	return nil
}

func (s *revisionedTestSecrets) wrapGenerations(t *testing.T, ref secrets.SecretRef) []uint64 {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	value := s.values[ref]
	var out []uint64
	for len(value) >= 40 {
		out = append(out, binary.BigEndian.Uint64(value[:8]))
		value = value[40:]
	}
	return out
}

// TestLiveWrapRootRotation rotates the wrap root of an account with one
// available blob and binding in PostgreSQL: every wrapper moves to the new
// generation and still opens, the blob ID and the blob are unchanged, the
// old generation is dropped and no longer opens a wrapper, and a rotation
// that failed before its drop is finished by the next call.
func TestLiveWrapRootRotation(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	ledger, store, ref, root := seedLivePostgresRestoreCandidate(t)
	pool := ledger.pool.(*pgxpool.Pool)
	store.mu.Lock()
	objects := len(store.objects)
	var objectBytes []byte
	for _, object := range store.objects {
		objectBytes = bytes.Clone(object.data)
	}
	store.mu.Unlock()

	// The seeded wrappers are generation 1 of testRoots(root): store that.
	vault := newRevisionedTestSecrets()
	locatorRef, err := secrets.NewAccountSecretRef(ref.account, secrets.SecretKindAttachmentBlobLocatorKey)
	if err != nil {
		t.Fatal(err)
	}
	wrapRef, err := secrets.NewAccountSecretRef(ref.account, secrets.SecretKindAttachmentBlobWrapRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.Put(ctx, locatorRef, root.root[:]); err != nil {
		t.Fatal(err)
	}
	if err := vault.Put(ctx, wrapRef, append(binary.BigEndian.AppendUint64(nil, 1), root.root[:]...)); err != nil {
		t.Fatal(err)
	}
	provider, err := newSecretAttachmentRootProvider(vault, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	source := &testPartSource{descriptor: testPartDescriptor(ref), completeDigest: true}
	repository, err := newAttachmentRepository(repositoryDependencies{ledger: ledger, source: source, blobs: store, roots: provider})
	if err != nil {
		t.Fatal(err)
	}
	// Install the keys as StartMaintenance does, without its reconciliation
	// pass (this schema has no reconciliation tables).
	roots, err := provider.rootFor(ctx, ref.account)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := deriveAttachmentSubkeys(roots)
	roots.wipe()
	if err != nil {
		t.Fatal(err)
	}
	repository.mu.Lock()
	repository.maintenanceStarted = true
	repository.mu.Unlock()
	if err := repository.installKeyMaterial(ref.account, installed); err != nil {
		t.Fatal(err)
	}
	wipeAttachmentSubkeys(&installed)
	t.Cleanup(func() { _ = repository.Close() })

	type stored struct{ blobID, canonicalNonce, canonical, reference []byte }
	read := func() stored {
		t.Helper()
		var value stored
		if err := pool.QueryRow(ctx, `SELECT blob.blob_id,blob.canonical_wrap_nonce,blob.canonical_wrapped_data_key,binding.ref_wrapped_data_key
			FROM node_attachment_blobs AS blob JOIN node_attachment_bindings AS binding ON binding.account_id=blob.account_id AND binding.blob_id=blob.blob_id
			WHERE blob.account_id=$1`, ref.account.String()).Scan(&value.blobID, &value.canonicalNonce, &value.canonical, &value.reference); err != nil {
			t.Fatal(err)
		}
		return value
	}
	generationOf := func(wrapped []byte) uint64 { return binary.BigEndian.Uint64(wrapped[:8]) }
	opens := func(t *testing.T) {
		t.Helper()
		keys, err := repository.ownedSubkeys(ref.account)
		if err != nil {
			t.Fatal(err)
		}
		defer wipeAttachmentSubkeys(&keys)
		if err := repository.validateRestoreCandidate(ctx, ref.account, keys); err != nil {
			t.Fatalf("wrappers do not open under the installed keys: %v", err)
		}
	}
	before := read()
	if generationOf(before.canonical) != 1 || generationOf(before.reference) != 1 {
		t.Fatal("seeded wrappers are not generation 1")
	}

	// The drop fails: the wrappers are rewrapped, generation 1 stays.
	mintThenFail := &failingDropRotator{secretAttachmentRootProvider: provider}
	repository.roots = mintThenFail
	result, err := repository.RotateWrapRoot(ctx, ref.account)
	if !errors.Is(err, ErrUnavailable) || result.Done || result.Generation != 2 || result.Rewrapped != 2 {
		t.Fatalf("rotation with a failing drop = %+v, %v", result, err)
	}
	if got := vault.wrapGenerations(t, wrapRef); len(got) != 2 || got[0] != 2 || got[1] != 1 {
		t.Fatalf("wrap root after the failed drop = %v, want [2 1]", got)
	}
	opens(t)

	// A crash between two rewrap batches leaves a wrapper under generation
	// 1; the next call rewraps it and drops generation 1.
	if _, err := pool.Exec(ctx, `UPDATE node_attachment_blobs SET canonical_wrap_nonce=$2,canonical_wrapped_data_key=$3 WHERE account_id=$1`,
		ref.account.String(), before.canonicalNonce, before.canonical); err != nil {
		t.Fatal(err)
	}
	repository.roots = provider
	result, err = repository.RotateWrapRoot(ctx, ref.account)
	if err != nil || !result.Done || result.Generation != 2 || result.Rewrapped != 1 {
		t.Fatalf("resumed rotation = %+v, %v; want done at generation 2 after 1 rewrap", result, err)
	}
	if got := vault.wrapGenerations(t, wrapRef); len(got) != 1 || got[0] != 2 {
		t.Fatalf("wrap root after the drop = %v, want [2]", got)
	}
	after := read()
	if !bytes.Equal(after.blobID, before.blobID) || generationOf(after.canonical) != 2 || generationOf(after.reference) != 2 {
		t.Fatalf("after rotation: same blob %t, generations %d/%d", bytes.Equal(after.blobID, before.blobID), generationOf(after.canonical), generationOf(after.reference))
	}
	opens(t)
	store.mu.Lock()
	for _, object := range store.objects {
		if len(store.objects) != objects || !bytes.Equal(object.data, objectBytes) {
			t.Error("rotation re-encrypted or renamed the blob")
		}
	}
	store.mu.Unlock()

	// Generation 1 is gone: a wrapper still under it no longer opens.
	if _, err := pool.Exec(ctx, `UPDATE node_attachment_blobs SET canonical_wrap_nonce=$2,canonical_wrapped_data_key=$3 WHERE account_id=$1`,
		ref.account.String(), before.canonicalNonce, before.canonical); err != nil {
		t.Fatal(err)
	}
	keys, err := repository.ownedSubkeys(ref.account)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.validateRestoreCandidate(ctx, ref.account, keys); err == nil {
		t.Fatal("a generation-1 wrapper opened after generation 1 was dropped")
	}
	wipeAttachmentSubkeys(&keys)

	// Another rotation, one wrapper per batch, goes to generation 3 and
	// leaves the locator key alone.
	defer func(size int) { rewrapBatchSize = size }(rewrapBatchSize)
	rewrapBatchSize = 1
	if _, err := pool.Exec(ctx, `UPDATE node_attachment_blobs SET canonical_wrap_nonce=$2,canonical_wrapped_data_key=$3 WHERE account_id=$1`,
		ref.account.String(), after.canonicalNonce, after.canonical); err != nil {
		t.Fatal(err)
	}
	result, err = repository.RotateWrapRoot(ctx, ref.account)
	if err != nil || !result.Done || result.Generation != 3 || result.Rewrapped != 2 {
		t.Fatalf("second rotation = %+v, %v", result, err)
	}
	if value, _ := vault.Get(ctx, locatorRef); !bytes.Equal(value, root.root[:]) {
		t.Fatal("rotation changed the locator key")
	}
	opens(t)
}

// failingDropRotator mints like the provider and fails every drop.
type failingDropRotator struct{ *secretAttachmentRootProvider }

func (p *failingDropRotator) dropWrapGeneration(context.Context, identity.AccountID, uint64) (attachmentRoots, error) {
	return attachmentRoots{}, ErrUnavailable
}
