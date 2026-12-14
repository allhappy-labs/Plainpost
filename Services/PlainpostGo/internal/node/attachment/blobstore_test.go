package attachment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
)

// TestBlobStoreStageLifecycleContract catches callers receiving a mutable
// plaintext-like writer or a backend object before its ciphertext stage is
// sealed, addressed, and committed.
func TestBlobStoreStageLifecycleContract(t *testing.T) {
	runBlobStoreContract(t, newMemoryBlobStore())
}

// runBlobStoreFullContract is deliberately shared by the deterministic and
// filesystem adapters.  Keeping each assertion behind the BlobStore seam
// prevents the fake from silently becoming a broader contract than disk.
func runBlobStoreFullContract(t *testing.T, store BlobStore) {
	t.Helper()
	runBlobStoreContract(t, store)
	runBlobStoreStageLimitAndShortWriteContract(t, store)
	runBlobStoreCreateOnlyContract(t, store)
	runBlobStoreSameStageIdempotencyContract(t, store)
	runBlobStoreCancellationContract(t, store)
	runBlobStoreManagedVisitContract(t, store)
	runBlobStoreExactDiscardContract(t, store)
}

// runBlobStoreContract is deliberately adapter-agnostic.  The filesystem and
// S3 lanes call this exact sequence too, so a convenience behavior added to
// the fake cannot become an accidental alternate contract.
func runBlobStoreContract(t *testing.T, store BlobStore) {
	t.Helper()
	limit, err := NewStageLimit(128)
	if err != nil {
		t.Fatal("test stage limit must be valid")
	}
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("Begin() failed for a valid ciphertext stage")
	}
	if _, err := stage.Write([]byte("ciphertext-only")); err != nil {
		t.Fatal("stage write failed")
	}
	info, err := stage.Seal(context.Background())
	if err != nil {
		t.Fatal("Seal() failed")
	}
	if info.CiphertextSize() != uint64(len("ciphertext-only")) {
		t.Fatal("sealed stage reported the wrong ciphertext size")
	}
	resumed, err := store.Resume(context.Background(), stage.ID())
	if err != nil {
		t.Fatal("Resume() rejected a sealed intact stage")
	}
	if _, err := resumed.Write([]byte("must fail")); !errors.Is(err, ErrConflict) {
		t.Fatal("sealed stage accepted a further write")
	}
	key := testBlobKey(1)
	object, err := resumed.Commit(context.Background(), key)
	if err != nil {
		t.Fatal("Commit() failed for a sealed stage")
	}
	checked, err := store.Check(context.Background(), object)
	if err != nil || checked.CiphertextSize() != info.CiphertextSize() {
		t.Fatal("Check() did not report the committed exact object")
	}
	reader, err := store.Open(context.Background(), object)
	if err != nil {
		t.Fatal("Open() failed for a committed exact object")
	}
	got, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || !bytes.Equal(got, []byte("ciphertext-only")) {
		t.Fatal("opened object did not preserve sealed ciphertext")
	}
	if err := store.Delete(context.Background(), object); err != nil {
		t.Fatal("Delete() failed for an exact object")
	}
	if _, err := store.Check(context.Background(), object); !errors.Is(err, ErrNotFound) {
		t.Fatal("deleted exact object remained present")
	}
}

// TestBlobStoreEnforcesStageLimitAndShortWrites catches stage overflow and a
// zero-progress backend write falsely advancing an encrypted stream.
func TestBlobStoreEnforcesStageLimitAndShortWrites(t *testing.T) {
	runBlobStoreStageLimitAndShortWriteContract(t, newMemoryBlobStore())
}

func runBlobStoreStageLimitAndShortWriteContract(t *testing.T, store BlobStore) {
	t.Helper()
	limit, err := NewStageLimit(3)
	if err != nil {
		t.Fatal("test stage limit must be valid")
	}
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("Begin() failed")
	}
	if _, err := stage.Write([]byte("abc")); err != nil {
		t.Fatal("exact stage limit write failed")
	}
	if _, err := stage.Write([]byte("d")); !errors.Is(err, ErrInvalid) {
		t.Fatal("stage accepted one byte beyond its ciphertext cap")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("sealed exact-limit stage failed")
	}

	// The repository encryptor is the only caller that can observe a
	// short/zero-progress stage writer. Exercise that real io.Writer contract
	// here rather than merely proving that the in-memory stage enforces its
	// capacity before a write starts.
	for _, tc := range []struct {
		name   string
		write  func([]byte) (int, error)
		cancel bool
		want   error
	}{
		{
			name: "short progress is retried until the complete ciphertext record is staged",
			write: func(value []byte) (int, error) {
				if len(value) < 2 {
					return len(value), nil
				}
				return len(value) / 2, nil
			},
		},
		{
			name:  "zero progress rejects the encrypted stream without committing an object",
			write: func([]byte) (int, error) { return 0, nil },
			want:  ErrUnavailable,
		},
		{
			name:   "canceled writer does not call the stage or advance ciphertext accounting",
			write:  func(value []byte) (int, error) { return len(value), nil },
			cancel: true,
			want:   context.Canceled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var staged bytes.Buffer
			writer := ciphertextWriter{
				destination: stageWriteFunc(func(value []byte) (int, error) {
					count, err := tc.write(value)
					if count > 0 {
						_, _ = staged.Write(value[:count])
					}
					return count, err
				}),
				digest: sha256.New(), maximum: 64,
			}
			ctx := context.Background()
			if tc.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			err := writer.write(ctx, []byte("ciphertext"))
			if tc.want != nil {
				if !errors.Is(err, tc.want) || staged.Len() != 0 || writer.count != 0 {
					t.Fatal("failed writer advanced or accepted a ciphertext record")
				}
				return
			}
			if err != nil || !bytes.Equal(staged.Bytes(), []byte("ciphertext")) || writer.count != uint64(len("ciphertext")) {
				t.Fatal("short writer did not finish one exact ciphertext record")
			}
		})
	}
}

// TestBlobStoreCommitIsCreateOnly catches the backend replacing ciphertext
// under a stable account-keyed BlobKey when two publishers race.
func TestBlobStoreCommitIsCreateOnly(t *testing.T) {
	runBlobStoreCreateOnlyContract(t, newMemoryBlobStore())
}

func runBlobStoreCreateOnlyContract(t *testing.T, store BlobStore) {
	t.Helper()
	limit, _ := NewStageLimit(128)
	first, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("first stage begin failed")
	}
	_, _ = first.Write([]byte("first ciphertext"))
	_, _ = first.Seal(context.Background())
	key := testBlobKey(2)
	firstObject, err := first.Commit(context.Background(), key)
	if err != nil {
		t.Fatal("first commit failed")
	}
	second, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("second stage begin failed")
	}
	_, _ = second.Write([]byte("second ciphertext"))
	_, _ = second.Seal(context.Background())
	if _, err := second.Commit(context.Background(), key); !errors.Is(err, ErrConflict) {
		t.Fatal("second commit overwrote an existing BlobKey")
	}
	reader, err := store.Open(context.Background(), firstObject)
	if err != nil {
		t.Fatal("first object vanished after conflicting commit")
	}
	got, _ := io.ReadAll(reader)
	_ = reader.Close()
	if !bytes.Equal(got, []byte("first ciphertext")) {
		t.Fatal("conflicting commit changed first-writer ciphertext")
	}
}

func TestBlobStoreCommitIsIdempotentForSameStage(t *testing.T) {
	runBlobStoreSameStageIdempotencyContract(t, newMemoryBlobStore())
}

func runBlobStoreSameStageIdempotencyContract(t *testing.T, store BlobStore) {
	t.Helper()
	limit, _ := NewStageLimit(128)
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("begin idempotent stage")
	}
	_, _ = stage.Write([]byte("idempotent ciphertext"))
	_, _ = stage.Seal(context.Background())
	key := testBlobKey(3)
	first, err := stage.Commit(context.Background(), key)
	if err != nil {
		t.Fatal("first idempotent commit")
	}
	replayed, err := stage.Commit(context.Background(), key)
	if err != nil || !sameStoredObject(first, replayed) {
		t.Fatal("same sealed stage did not return its exact committed receipt")
	}
}

func TestBlobStoreCancellationMatrix(t *testing.T) {
	runBlobStoreCancellationContract(t, newMemoryBlobStore())
}

func runBlobStoreCancellationContract(t *testing.T, store BlobStore) {
	t.Helper()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	limit, _ := NewStageLimit(128)
	if _, err := store.Begin(canceled, limit); !errors.Is(err, context.Canceled) {
		t.Fatal("Begin did not preserve cancellation")
	}
	if err := store.VisitManaged(canceled, func(ManagedEntry) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal("VisitManaged did not preserve cancellation")
	}
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("begin cancellation fixture")
	}
	if _, err := stage.Write([]byte("cancellation fixture")); err != nil {
		t.Fatal("write cancellation fixture")
	}
	if _, err := stage.Seal(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal("Seal did not preserve cancellation")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("canceled seal changed the stage")
	}
	if _, err := store.Resume(canceled, stage.ID()); !errors.Is(err, context.Canceled) {
		t.Fatal("Resume did not preserve cancellation")
	}
	if err := stage.Abort(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal("Abort did not preserve cancellation")
	}
	if _, err := store.Resume(context.Background(), stage.ID()); err != nil {
		t.Fatal("canceled Abort changed the sealed stage")
	}
	key := testBlobKey(41)
	if _, err := stage.Commit(canceled, key); !errors.Is(err, context.Canceled) {
		t.Fatal("Commit did not preserve cancellation")
	}
	object, err := stage.Commit(context.Background(), key)
	if err != nil {
		t.Fatal("canceled commit changed the sealed stage")
	}
	if _, err := store.Open(canceled, object); !errors.Is(err, context.Canceled) {
		t.Fatal("Open did not preserve cancellation")
	}
	if _, err := store.Check(canceled, object); !errors.Is(err, context.Canceled) {
		t.Fatal("Check did not preserve cancellation")
	}
	if err := store.Delete(canceled, object); !errors.Is(err, context.Canceled) {
		t.Fatal("Delete did not preserve cancellation")
	}
	if _, err := store.Check(context.Background(), object); err != nil {
		t.Fatal("canceled delete removed the object")
	}
	loose, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("begin discard fixture")
	}
	var entry ManagedEntry
	if err := store.VisitManaged(context.Background(), func(value ManagedEntry) error {
		if value.id == loose.ID() {
			entry = value
		}
		return nil
	}); err != nil || entry == (ManagedEntry{}) {
		t.Fatal("visit cancellation fixture")
	}
	if err := store.Discard(canceled, entry); !errors.Is(err, context.Canceled) {
		t.Fatal("Discard did not preserve cancellation")
	}
	if _, err := store.Resume(context.Background(), loose.ID()); !errors.Is(err, ErrConflict) {
		t.Fatal("canceled discard changed an unsealed stage")
	}
	if err := loose.Abort(context.Background()); err != nil {
		t.Fatal("Abort failed for an unsealed stage")
	}
	if _, err := store.Resume(context.Background(), loose.ID()); !errors.Is(err, ErrNotFound) {
		t.Fatal("successful Abort left an unsealed stage resumable")
	}
}

func TestBlobStoreVisitManagedIsBoundedAndCancelable(t *testing.T) {
	runBlobStoreManagedVisitContract(t, newMemoryBlobStore())
}

func runBlobStoreManagedVisitContract(t *testing.T, store BlobStore) {
	t.Helper()
	limit, _ := NewStageLimit(128)
	for index := uint64(0); index <= attachmentReconcileBatch; index++ {
		stage, err := store.Begin(context.Background(), limit)
		if err != nil {
			t.Fatal("begin managed visit fixture")
		}
		_, _ = stage.Write([]byte{byte(index)})
	}
	visited := 0
	want := errors.New("stop managed visit")
	if err := store.VisitManaged(context.Background(), func(ManagedEntry) error {
		visited++
		return want
	}); !errors.Is(err, want) || visited != 1 {
		t.Fatal("VisitManaged did not stop at the callback boundary")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	visited = 0
	if err := store.VisitManaged(ctx, func(ManagedEntry) error {
		visited++
		if visited == 2 {
			cancel()
		}
		return nil
	}); !errors.Is(err, context.Canceled) || visited != 2 {
		t.Fatal("VisitManaged did not honor cancellation between managed entries")
	}
}

// TestMemoryBlobStoreManagedPagerIsMultipage catches the deterministic test
// adapter skipping managed entries beyond one bounded reconciliation page.
// The cursor remains private to the adapter/reconciler seam; callers exercise
// only opaque ManagedEntry values.
func TestMemoryBlobStoreManagedPagerIsMultipage(t *testing.T) {
	store := newMemoryBlobStore()
	limit, _ := NewStageLimit(128)
	for index := uint64(0); index <= attachmentReconcileBatch; index++ {
		if _, err := store.Begin(context.Background(), limit); err != nil {
			t.Fatal("begin multipage fixture")
		}
	}
	var cursor []byte
	visited := 0
	for page := 0; ; page++ {
		next, err := store.visitManagedPage(context.Background(), cursor, attachmentReconcileBatch, func(ManagedEntry) error {
			visited++
			return nil
		})
		if err != nil {
			t.Fatal("visit bounded managed page")
		}
		if len(next) == 0 {
			break
		}
		if page > 1 || bytes.Equal(next, cursor) {
			t.Fatal("managed page did not advance to a bounded terminal page")
		}
		cursor = next
	}
	if visited != int(attachmentReconcileBatch+1) {
		t.Fatal("bounded managed pages skipped an entry")
	}
}

// TestBlobStoreManagedDiscardRequiresExactEntry catches a repository or caller
// manufacturing a stage/MPU cleanup token or using Discard to remove an object.
func TestBlobStoreManagedDiscardRequiresExactEntry(t *testing.T) {
	runBlobStoreExactDiscardContract(t, newMemoryBlobStore())
}

func runBlobStoreExactDiscardContract(t *testing.T, store BlobStore) {
	t.Helper()
	limit, _ := NewStageLimit(128)
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("stage begin failed")
	}
	object := commitManagedCiphertext(t, store, testBlobKey(85))
	var managed, objectEntry ManagedEntry
	if err := store.VisitManaged(context.Background(), func(entry ManagedEntry) error {
		if entry.kind == managedStage && entry.id == stage.ID() {
			managed = entry
		}
		if entry.kind == managedObject && sameStoredObject(entry.obj, object) {
			objectEntry = entry
		}
		return nil
	}); err != nil || managed == (ManagedEntry{}) || objectEntry == (ManagedEntry{}) {
		t.Fatal("VisitManaged() failed")
	}
	if err := store.Discard(context.Background(), ManagedEntry{}); !errors.Is(err, ErrInvalid) {
		t.Fatal("Discard accepted a forged managed entry")
	}
	if err := store.Discard(context.Background(), objectEntry); !errors.Is(err, ErrInvalid) {
		t.Fatal("Discard accepted a managed object instead of an exact stale-stage receipt")
	}
	stale := managed
	stale.receipt[0] ^= 0xff
	if err := store.Discard(context.Background(), stale); !errors.Is(err, ErrInvalid) {
		t.Fatal("Discard accepted a stale managed-stage receipt")
	}
	if err := store.Discard(context.Background(), managed); err != nil {
		t.Fatalf("Discard rejected its exact visited stage entry: %v", err)
	}
	if _, err := store.Resume(context.Background(), stage.ID()); !errors.Is(err, ErrNotFound) {
		t.Fatal("discarded stage remained resumable")
	}
	if _, err := store.Check(context.Background(), object); err != nil {
		t.Fatal("Discard changed an adjacent managed object")
	}
}

type stageWriteFunc func([]byte) (int, error)

func (f stageWriteFunc) Write(value []byte) (int, error) { return f(value) }

func testBlobKey(seed byte) (key BlobKey) {
	for index := range key.bytes {
		key.bytes[index] = seed + byte(index)
	}
	return key
}
