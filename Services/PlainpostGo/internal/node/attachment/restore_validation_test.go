package attachment

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestAttachmentRestoreCandidateTamperStaysQuarantined catches startup
// reconciliation mutating a restored candidate before its exact database and
// backend snapshot has passed full authentication. The candidate must remain
// untouched so Task 9 can discard or inspect the quarantine as one unit.
func TestAttachmentRestoreCandidateTamperStaysQuarantined(t *testing.T) {
	ref := testAttachmentRef(t, "9.1")
	descriptor := testPartDescriptor(ref)
	ledger := newMemoryAttachmentLedger(100 << 20)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := newMemoryBlobStore()
	root := fixedAttachmentRootProvider{root: fixedRootKey()}
	seed, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger,
		source: &testPartSource{payload: []byte("restore candidate"), descriptor: descriptor, completeDigest: true},
		blobs:  store,
		roots:  root,
	})
	if err != nil {
		t.Fatal("construct seed repository")
	}
	startAttachmentRepositoryForTest(t, seed, ref.account)
	if _, err := seed.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("seed available attachment")
	}
	if err := seed.Close(); err != nil {
		t.Fatal("close seed repository")
	}

	ledger.mu.Lock()
	binding := ledger.bindings[ref]
	object := *binding.object
	ledger.mu.Unlock()
	store.mu.Lock()
	tampered := store.objects[object.key]
	tampered.data[len(tampered.data)-1] ^= 1
	store.objects[object.key] = tampered
	store.mu.Unlock()

	source := &testPartSource{payload: []byte("must not fetch"), descriptor: descriptor, completeDigest: true}
	restored, err := newAttachmentRepository(repositoryDependencies{ledger: ledger, source: source, blobs: store, roots: root, startupMode: repositoryStartupRestoreCandidate})
	if err != nil {
		t.Fatal("construct restored repository")
	}
	defer restored.Close()
	if err := restored.StartMaintenance(context.Background(), ref.account); !errors.Is(err, ErrCorrupt) {
		t.Fatal("tampered restore candidate did not stay quarantined")
	}
	ledger.mu.Lock()
	state := ledger.bindings[ref].state
	ledger.mu.Unlock()
	if state != AttachmentAvailable || ledger.usedBytes() == 0 {
		t.Fatal("restore validation mutated candidate binding or quota")
	}
	if source.calls != 0 {
		t.Fatal("restore validation performed provider I/O")
	}
}

func TestAttachmentRestoreCandidateValidationMatrix(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*memoryAttachmentLedger, *memoryBlobStore, AttachmentRef)
	}{
		{name: "missing object", mutate: func(_ *memoryAttachmentLedger, store *memoryBlobStore, ref AttachmentRef) {
			store.mu.Lock()
			for key := range store.objects {
				delete(store.objects, key)
			}
			store.mu.Unlock()
		}},
		{name: "wrong version", mutate: func(_ *memoryAttachmentLedger, store *memoryBlobStore, _ AttachmentRef) {
			store.mu.Lock()
			for key, value := range store.objects {
				value.stored.version = "unexpected-version"
				store.objects[key] = value
			}
			store.mu.Unlock()
		}},
		{name: "extra object", mutate: func(_ *memoryAttachmentLedger, store *memoryBlobStore, _ AttachmentRef) {
			key := testBlobKey(211)
			object, _ := newStoredObject(key, "", 1)
			store.mu.Lock()
			store.objects[key] = memoryObject{stored: object, data: []byte{1}, created: time.Now().UTC()}
			store.mu.Unlock()
		}},
		{name: "reference wrapper", mutate: func(ledger *memoryAttachmentLedger, _ *memoryBlobStore, ref AttachmentRef) {
			ledger.mu.Lock()
			ledger.bindings[ref].publish.reference.ciphertext[0] ^= 1
			ledger.mu.Unlock()
		}},
		{name: "quota", mutate: func(ledger *memoryAttachmentLedger, _ *memoryBlobStore, _ AttachmentRef) {
			ledger.mu.Lock()
			ledger.used++
			ledger.mu.Unlock()
		}},
		{name: "due deletion", mutate: func(ledger *memoryAttachmentLedger, _ *memoryBlobStore, ref AttachmentRef) {
			ledger.mu.Lock()
			binding := ledger.bindings[ref]
			value := *binding.publish
			ledger.deletions[value.blob] = &memoryDeletion{state: "deleting", job: deletionJob{account: ref.account, blob: value.blob, object: *binding.object, plaintextSize: value.envelope.plaintextSize, deleteAfter: time.Now().UTC().Add(-time.Second), hardDeadline: time.Now().UTC().Add(time.Hour)}}
			ledger.mu.Unlock()
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ledger, store, ref, root := seedRestoreCandidate(t)
			test.mutate(ledger, store, ref)
			source := &testPartSource{descriptor: testPartDescriptor(ref), completeDigest: true}
			repository, err := newAttachmentRepository(repositoryDependencies{ledger: ledger, source: source, blobs: store, roots: root, startupMode: repositoryStartupRestoreCandidate})
			if err != nil {
				t.Fatal("construct restore validator")
			}
			defer repository.Close()
			if err := repository.StartMaintenance(context.Background(), ref.account); err == nil {
				t.Fatal("incoherent restore candidate left quarantine")
			}
			if source.calls != 0 {
				t.Fatal("restore validation performed provider I/O")
			}
		})
	}
}

func TestAttachmentRestoreCandidateCoherentPassesBeforeMaintenance(t *testing.T) {
	ledger, store, ref, root := seedRestoreCandidate(t)
	source := &testPartSource{descriptor: testPartDescriptor(ref), completeDigest: true}
	repository, err := newAttachmentRepository(repositoryDependencies{ledger: ledger, source: source, blobs: store, roots: root, startupMode: repositoryStartupRestoreCandidate})
	if err != nil {
		t.Fatal("construct restore validator")
	}
	defer repository.Close()
	if err := repository.StartMaintenance(context.Background(), ref.account); err != nil {
		t.Fatal("coherent restore candidate remained quarantined")
	}
	if err := repository.Ready(context.Background()); err != nil {
		t.Fatal("coherent restore candidate did not become ready")
	}
	if source.calls != 0 {
		t.Fatal("restore validation performed provider I/O")
	}
}

func seedRestoreCandidate(t *testing.T) (*memoryAttachmentLedger, *memoryBlobStore, AttachmentRef, fixedAttachmentRootProvider) {
	t.Helper()
	ref := testAttachmentRef(t, "9.2")
	descriptor := testPartDescriptor(ref)
	ledger := newMemoryAttachmentLedger(100 << 20)
	ledger.addRemote(ref, 1)
	ledger.setSource(ref, testPartRequest(ref), descriptor)
	store := newMemoryBlobStore()
	root := fixedAttachmentRootProvider{root: fixedRootKey()}
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("coherent restore candidate"), descriptor: descriptor, completeDigest: true}, blobs: store, roots: root,
	})
	if err != nil {
		t.Fatal("construct seed repository")
	}
	startAttachmentRepositoryForTest(t, repository, ref.account)
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatal("seed restored attachment")
	}
	if err := repository.Close(); err != nil {
		t.Fatal("close seed repository")
	}
	return ledger, store, ref, root
}
