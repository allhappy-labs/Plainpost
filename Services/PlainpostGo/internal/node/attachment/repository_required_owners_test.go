package attachment

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

// TestAttachmentMetadataSyncIsLazy keeps descriptor replay separate from byte
// authority: installing remote metadata must not create a provider read,
// ciphertext stage/object, or quota reservation.
func TestAttachmentMetadataSyncIsLazy(t *testing.T) {
	ref := testAttachmentRef(t, "94.1")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	source := &lockedPartSource{payload: []byte("must remain remote"), descriptor: descriptor, completeDigest: true}
	store := newMemoryBlobStore()
	repository := newRepositoryOwnerFixture(t, ledger, source, store, ref.account)
	if _, err := repository.Open(context.Background(), ref); !errors.Is(err, ErrNotHydrated) {
		t.Fatal("remote metadata implicitly hydrated attachment bytes")
	}
	store.mu.Lock()
	stages, objects := len(store.stages), len(store.objects)
	store.mu.Unlock()
	if source.callCount() != 0 || stages != 0 || objects != 0 || ledger.reservedBytes() != 0 || ledger.usedBytes() != 0 {
		t.Fatal("metadata replay consumed provider, blob, or quota authority")
	}
}

// TestHydrateDoesNotTreatDeclaredSizeAsExpectedSize ensures the provider
// request remains unpinned and the verified actual stream size wins over an
// inaccurate descriptor hint.
func TestHydrateDoesNotTreatDeclaredSizeAsExpectedSize(t *testing.T) {
	ref := testAttachmentRef(t, "94.2")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	descriptor.DeclaredSize = 1
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	payload := []byte("actual bytes exceed descriptor hint")
	source := &testPartSource{payload: payload, descriptor: descriptor, completeDigest: true}
	repository := newRepositoryOwnerFixture(t, ledger, source, newMemoryBlobStore(), ref.account)
	info, err := repository.Hydrate(context.Background(), ref)
	if err != nil || info.Size() != uint64(len(payload)) || source.request.ExpectedSize != nil {
		t.Fatal("hydration treated declared size as an expected provider size")
	}
}

// TestHydrateSameContentDeduplicatesAcrossRefs proves the two references keep
// their own authorization wrappers while accounting one verified blob.
func TestHydrateSameContentDeduplicatesAcrossRefs(t *testing.T) {
	first, second := testAttachmentRef(t, "94.3"), testAttachmentRef(t, "94.4")
	ledger := newMemoryAttachmentLedger(100 << 20)
	for _, ref := range []AttachmentRef{first, second} {
		ledger.addRemote(ref, 1)
		ledger.setSource(ref, testPartRequest(ref), testPartDescriptor(ref))
	}
	payload := []byte("one authenticated account-local blob")
	store := newMemoryBlobStore()
	repository := newRepositoryOwnerFixture(t, ledger, &lockedPartSource{payload: payload, completeDigest: true}, store, first.account)
	for _, ref := range []AttachmentRef{first, second} {
		if _, err := repository.Hydrate(context.Background(), ref); err != nil {
			t.Fatal("same-content reference did not hydrate")
		}
	}
	store.mu.Lock()
	objects := len(store.objects)
	store.mu.Unlock()
	if objects != 1 || ledger.usedBytes() != uint64(len(payload)) || ledger.reservedBytes() != 0 {
		t.Fatal("same-content refs did not converge on one unique quota charge")
	}
	for _, ref := range []AttachmentRef{first, second} {
		reader, err := repository.Open(context.Background(), ref)
		if err != nil {
			t.Fatal("deduplicated reference lost its exact binding authorization")
		}
		_, _ = io.ReadAll(reader)
		_ = reader.Close()
	}
}

// TestHydrateClaimLeaseAndTakeover proves renewal fences a live claim and an
// expired CAS takeover cannot be released by the old token.
func TestHydrateClaimLeaseAndTakeover(t *testing.T) {
	ref := testAttachmentRef(t, "94.5")
	ledger := newMemoryAttachmentLedger(100 << 20)
	ledger.addRemote(ref, 1)
	started := time.Now().UTC().Truncate(time.Microsecond)
	first, err := ledger.claim(context.Background(), ref, started)
	if err != nil {
		t.Fatal("initial claim failed")
	}
	renewed, err := ledger.renew(context.Background(), ref, first.token, started.Add(attachmentClaimRenew))
	if err != nil {
		t.Fatal("live claim did not renew")
	}
	if _, err := ledger.claim(context.Background(), ref, renewed); !errors.Is(err, ErrConflict) {
		t.Fatal("renewed claim was stolen at its lease boundary")
	}
	second, err := ledger.claim(context.Background(), ref, renewed.Add(time.Nanosecond))
	if err != nil || first.token == second.token {
		t.Fatal("expired claim was not fenced by a fresh takeover token")
	}
	if err := ledger.release(ref, first.token); !errors.Is(err, ErrConflict) || ledger.reservedBytes() != maxAttachmentBytes {
		t.Fatal("stale claim token changed the new owner's reservation")
	}
}

// TestHydrateLostCommitResponseAuthenticatesBeforeAdoption recreates a lost
// create-only response and requires restart reconciliation to verify the exact
// ciphertext before making the existing object available.
func TestHydrateLostCommitResponseAuthenticatesBeforeAdoption(t *testing.T) {
	ref := testAttachmentRef(t, "94.6")
	ledger := newMemoryAttachmentLedger(100 << 20)
	descriptor := testPartDescriptor(ref)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	payload := []byte("lost commit response must authenticate")
	source := &lockedPartSource{payload: payload, descriptor: descriptor, completeDigest: true}
	store := &lostCommitResponseBlobStore{BlobStore: newMemoryBlobStore(), loseNext: true}
	first := newRepositoryOwnerFixture(t, ledger, source, store, ref.account)
	if _, err := first.Hydrate(context.Background(), ref); !errors.Is(err, ErrUnavailable) {
		t.Fatal("lost commit response did not stop before availability")
	}
	if err := first.Close(); err != nil {
		t.Fatal("close crashed repository fixture")
	}
	restarted := newRepositoryOwnerFixture(t, ledger, source, store, ref.account)
	reader, err := restarted.Open(context.Background(), ref)
	if err != nil {
		t.Fatal("restart did not authenticate and adopt the exact committed object")
	}
	got, err := io.ReadAll(reader)
	_, complete := reader.SHA256()
	_ = reader.Close()
	if err != nil || !complete || !bytes.Equal(got, payload) || source.callCount() != 1 {
		t.Fatal("lost commit recovery refetched or exposed unauthenticated bytes")
	}
}

// TestQuotaConcurrentClaimsCannotOvershoot makes competing reservations race
// against the real ledger lock and asserts the durable accounting invariant.
func TestQuotaConcurrentClaimsCannotOvershoot(t *testing.T) {
	ledger := newMemoryAttachmentLedger(100 << 20)
	refs := []AttachmentRef{testAttachmentRefFor(t, "quota-a", "1"), testAttachmentRefFor(t, "quota-b", "1"), testAttachmentRefFor(t, "quota-c", "1")}
	for _, ref := range refs {
		ledger.addRemote(ref, 1)
	}
	var group sync.WaitGroup
	results := make(chan hydrationClaim, len(refs))
	for _, ref := range refs {
		group.Add(1)
		go func(ref AttachmentRef) {
			defer group.Done()
			claim, err := ledger.claim(context.Background(), ref, time.Now().UTC())
			if err == nil {
				results <- claim
			}
		}(ref)
	}
	group.Wait()
	close(results)
	claims := make([]hydrationClaim, 0, 2)
	for claim := range results {
		claims = append(claims, claim)
	}
	if len(claims) != 2 || ledger.reservedBytes() != 100<<20 || ledger.usedBytes()+ledger.reservedBytes() > 100<<20 {
		t.Fatal("concurrent claims overshot the exact account quota")
	}
}

// TestQuotaExactLimitPlusOneAndRelease proves a rejected third reservation
// has no side effect and a successful release returns exactly one slot.
func TestQuotaExactLimitPlusOneAndRelease(t *testing.T) {
	ledger := newMemoryAttachmentLedger(100 << 20)
	first, second, third := testAttachmentRefFor(t, "limit-a", "1"), testAttachmentRefFor(t, "limit-b", "1"), testAttachmentRefFor(t, "limit-c", "1")
	for _, ref := range []AttachmentRef{first, second, third} {
		ledger.addRemote(ref, 1)
	}
	one, err := ledger.claim(context.Background(), first, time.Now().UTC())
	if err != nil {
		t.Fatal("first exact reservation failed")
	}
	if _, err := ledger.claim(context.Background(), second, time.Now().UTC()); err != nil {
		t.Fatal("second exact reservation failed")
	}
	if _, err := ledger.claim(context.Background(), third, time.Now().UTC()); !errors.Is(err, ErrQuotaExceeded) || ledger.reservedBytes() != 100<<20 {
		t.Fatal("plus-one reservation changed exact quota accounting")
	}
	if err := ledger.release(first, one.token); err != nil || ledger.reservedBytes() != 50<<20 {
		t.Fatal("release did not return exactly one reservation")
	}
	if _, err := ledger.claim(context.Background(), third, time.Now().UTC()); err != nil || ledger.reservedBytes() != 100<<20 {
		t.Fatal("released quota was not reusable exactly once")
	}
}
