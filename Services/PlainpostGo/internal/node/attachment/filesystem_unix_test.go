//go:build darwin || linux

package attachment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment/attachmenttest"
	"golang.org/x/sys/unix"
)

// TestFilesystemBlobStoreContract runs the complete opaque BlobStore contract
// against a real local filesystem. It is kept here rather than testing
// implementation paths so a backend cannot pass by accidentally exposing a
// path-shaped API or only implementing the happy lifecycle.
func TestFilesystemBlobStoreContract(t *testing.T) {
	store, err := newFilesystemBlobStore(testFilesystemRoot(t))
	if err != nil {
		t.Fatal("construct filesystem blob store")
	}
	t.Cleanup(func() { _ = store.Close() })
	runBlobStoreFullContract(t, store)
}

func TestFilesystemRelativeRootOpensRestoredChildBelowMountedRoot(t *testing.T) {
	base := testFilesystemRoot(t)
	child := filepath.Join(base, "restore-stages", "restore-0123456789abcdef0123456789abcdef")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal("create restored attachment child")
	}
	store, err := newFilesystemBlobStoreRelative(base, "restore-stages/restore-0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("open restored attachment child: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close restored attachment child: %v", err)
	}
}

func TestFilesystemRelativeRootRejectsTraversalAndSymlinks(t *testing.T) {
	base := testFilesystemRoot(t)
	child := filepath.Join(base, "restore-stages", "restore-0123456789abcdef0123456789abcdef")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal("create restored attachment child")
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal("create outside directory")
	}
	if err := os.Symlink(outside, filepath.Join(base, "restore-stages", "link")); err != nil {
		t.Fatal("create child symlink")
	}
	for _, relative := range []string{"", "/restore-stages/restore-0123456789abcdef0123456789abcdef", "../outside", "restore-stages/../outside", "restore-stages/link"} {
		t.Run(relative, func(t *testing.T) {
			if _, err := newFilesystemBlobStoreRelative(base, relative); !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrCorrupt) {
				t.Fatalf("relative root %q error = %v, want invalid/corrupt", relative, err)
			}
		})
	}
}

func TestFilesystemRelativeRootFailureClosesIntermediateDescriptors(t *testing.T) {
	base := testFilesystemRoot(t)
	if err := os.Mkdir(filepath.Join(base, "restore-stages"), 0o700); err != nil {
		t.Fatal("create restored stage parent")
	}
	countDescriptors := func() int {
		for _, directory := range []string{"/proc/self/fd", "/dev/fd"} {
			entries, err := os.ReadDir(directory)
			if err == nil {
				return len(entries)
			}
		}
		t.Skip("descriptor enumeration is unavailable")
		return 0
	}
	before := countDescriptors()
	for attempt := 0; attempt < 128; attempt++ {
		if _, err := newFilesystemBlobStoreRelative(base, "restore-stages/missing"); err == nil {
			t.Fatal("missing restored child unexpectedly opened")
		}
	}
	after := countDescriptors()
	if after > before+2 {
		t.Fatalf("descriptor count grew from %d to %d after failed relative opens", before, after)
	}
}

func TestFilesystemFailureDiagnosticsUseFixedStageAndErrnoVocabulary(t *testing.T) {
	for _, test := range []struct {
		name  string
		err   error
		stage string
		class string
	}{
		{name: "permission", err: unix.EACCES, stage: "root-open", class: "permission"},
		{name: "identity-race", err: unix.EAGAIN, stage: "root-identity", class: "identity-race"},
		{name: "mount-boundary", err: unix.EXDEV, stage: "staging-open/create", class: "mount-boundary"},
		{name: "missing", err: unix.ENOENT, stage: "objects-open/create", class: "missing"},
		{name: "other", err: unix.EIO, stage: "root-policy", class: "other"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := filesystemFailure(test.stage, test.err)
			stage, class := filesystemFailureDiagnostics(err)
			if stage != test.stage || class != test.class {
				t.Fatalf("filesystem diagnostics = (%q, %q), want (%q, %q)", stage, class, test.stage, test.class)
			}
			switch test.class {
			case "mount-boundary":
				if !errors.Is(err, ErrCorrupt) {
					t.Fatalf("filesystem diagnostic error = %v, want corrupt category", err)
				}
			case "missing":
				if !errors.Is(err, ErrNotFound) {
					t.Fatalf("filesystem diagnostic error = %v, want not-found category", err)
				}
			default:
				if !errors.Is(err, ErrUnavailable) {
					t.Fatalf("filesystem diagnostic error = %v, want unavailable category", err)
				}
			}
		})
	}
	if stage, class := filesystemFailureDiagnostics(filesystemFailure("operator-controlled-stage", unix.EIO)); stage != "unknown" || class != "other" {
		t.Fatalf("unrecognized filesystem diagnostic = (%q, %q), want (unknown, other)", stage, class)
	}
}

func TestFilesystemConstructorDiagnosticsIdentifyRootPolicy(t *testing.T) {
	_, err := newFilesystemBlobStore("relative-root")
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("filesystem constructor error = %v, want invalid category", err)
	}
	stage, class := filesystemFailureDiagnostics(err)
	if stage != "root-policy" || class != "other" {
		t.Fatalf("filesystem constructor diagnostics = (%q, %q), want (root-policy, other)", stage, class)
	}
}

// TestFilesystemVisitManagedIncludesExactCommittedObjects ensures the
// repository can apply the 24-hour orphan policy to final filesystem objects,
// not only to local ciphertext stages.
func TestFilesystemVisitManagedIncludesExactCommittedObjects(t *testing.T) {
	store, err := newFilesystemBlobStore(testFilesystemRoot(t))
	if err != nil {
		t.Fatal("construct filesystem blob store")
	}
	t.Cleanup(func() { _ = store.Close() })
	object := commitManagedCiphertext(t, store, testBlobKey(42))
	var found ManagedEntry
	if err := store.VisitManaged(context.Background(), func(entry ManagedEntry) error {
		if entry.kind == managedObject && sameStoredObject(entry.obj, object) {
			found = entry
		}
		return nil
	}); err != nil {
		t.Fatal("visit managed filesystem objects")
	}
	if found == (ManagedEntry{}) || found.createdAt.IsZero() {
		t.Fatal("filesystem VisitManaged omitted exact committed object age evidence")
	}
}

// TestFilesystemAccountPurgeRestartIsAccountBound exercises the public erase
// seam against descriptor-pinned local storage. The target's exact object and
// uncommitted sealed stage must be absent after purge and restart, while a
// separately owned account object in the same managed root must survive.
func TestFilesystemAccountPurgeRestartIsAccountBound(t *testing.T) {
	assertFilesystemAccountPurgeRestartIsAccountBound(t, testFilesystemRoot(t))
}

func assertFilesystemAccountPurgeRestartIsAccountBound(t *testing.T, root string) {
	t.Helper()
	store, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("construct filesystem erase store")
	}
	ledger := &crossAccountManagedLedger{memoryAttachmentLedger: newMemoryAttachmentLedger(100 << 20)}
	target := testAttachmentRef(t, "8.920")
	ledger.addRemote(target, 1)
	ledger.setSource(target, testPartRequest(target), testPartDescriptor(target))
	foreignObject := commitManagedCiphertext(t, store, testBlobKey(254))
	ledger.retained = foreignObject
	targetRepository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{payload: []byte("filesystem target erase"), descriptor: testPartDescriptor(target), completeDigest: true}, blobs: store, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("construct target filesystem repository")
	}
	if err := targetRepository.StartMaintenance(context.Background(), target.account); err != nil {
		t.Fatalf("start target filesystem repository: %v", err)
	}
	t.Cleanup(func() { _ = targetRepository.Close() })
	if _, err := targetRepository.Hydrate(context.Background(), target); err != nil {
		t.Fatal("hydrate target filesystem object")
	}
	targetObject := filesystemLedgerObject(t, ledger, target)
	stageRef := testAttachmentRef(t, "8.922")
	ledger.addRemote(stageRef, 1)
	ledger.setSource(stageRef, testPartRequest(stageRef), testPartDescriptor(stageRef))
	claim, err := ledger.claim(context.Background(), stageRef, time.Now().UTC())
	if err != nil {
		t.Fatal("claim target filesystem stage")
	}
	stage, err := store.Begin(context.Background(), mustStageLimit())
	if err != nil {
		t.Fatal("begin target filesystem stage")
	}
	if _, err := stage.Write([]byte("target filesystem sealed stage")); err != nil {
		t.Fatal("write target filesystem stage")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("seal target filesystem stage")
	}
	if err := ledger.attachStage(stageRef, claim.token, stage.ID()); err != nil {
		t.Fatal("record target filesystem stage")
	}
	if err := targetRepository.PurgeAccount(context.Background(), target.account); err != nil {
		t.Fatalf("filesystem account purge = %v", err)
	}
	if _, err := store.Check(context.Background(), targetObject); !errors.Is(err, ErrNotFound) {
		t.Fatal("filesystem target object remains after public purge")
	}
	if _, err := store.Resume(context.Background(), stage.ID()); !errors.Is(err, ErrNotFound) {
		t.Fatal("filesystem target sealed stage remains after public purge")
	}
	if _, err := store.Check(context.Background(), foreignObject); err != nil {
		t.Fatal("filesystem public purge removed wrong-account object")
	}
	if err := targetRepository.Close(); err != nil {
		t.Fatal("close target filesystem repository")
	}
	if err := store.Close(); err != nil {
		t.Fatal("close filesystem adapter before restart")
	}
	restartedStore, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("restart filesystem erase store")
	}
	t.Cleanup(func() { _ = restartedStore.Close() })
	restarted, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: &testPartSource{descriptor: testPartDescriptor(target), completeDigest: true}, blobs: restartedStore, roots: fixedAttachmentRootProvider{root: fixedRootKey()},
	})
	if err != nil {
		t.Fatal("construct restarted filesystem repository")
	}
	startAttachmentRepositoryForTest(t, restarted, target.account)
	if err := restarted.PurgeAccount(context.Background(), target.account); err != nil {
		t.Fatalf("idempotent filesystem account purge after restart = %v", err)
	}
	if _, err := restartedStore.Check(context.Background(), targetObject); !errors.Is(err, ErrNotFound) {
		t.Fatal("restart revived target filesystem object")
	}
	if _, err := restartedStore.Check(context.Background(), foreignObject); err != nil {
		t.Fatal("restart target purge removed wrong-account filesystem object")
	}
}

func filesystemLedgerObject(t *testing.T, ledger *crossAccountManagedLedger, ref AttachmentRef) StoredObject {
	t.Helper()
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	binding := ledger.bindings[ref]
	if binding == nil || binding.object == nil {
		t.Fatal("filesystem erase fixture has no exact object receipt")
	}
	return *binding.object
}

// TestFilesystemManagedPagerContinuesAndWraps keeps the reconciler-only
// continuation contract independent from BlobStore.VisitManaged. The page
// cursor is opaque and survives a caller restart; EOF returns an empty cursor
// so the next sweep wraps deliberately rather than retaining stale state.
func TestFilesystemManagedPagerContinuesAndWraps(t *testing.T) {
	store, err := newFilesystemBlobStore(testFilesystemRoot(t))
	if err != nil {
		t.Fatal("open filesystem store")
	}
	t.Cleanup(func() { _ = store.Close() })
	limit, err := NewStageLimit(128)
	if err != nil {
		t.Fatal("stage limit")
	}
	for range 2 {
		if _, err := store.Begin(context.Background(), limit); err != nil {
			t.Fatal("begin managed stage")
		}
	}
	page := func(after []byte) ([]ManagedEntry, []byte) {
		var entries []ManagedEntry
		next, pageErr := store.visitManagedPage(context.Background(), after, 1, func(entry ManagedEntry) error {
			entries = append(entries, entry)
			return nil
		})
		if pageErr != nil {
			t.Fatal("visit managed filesystem page")
		}
		return entries, next
	}
	first, cursor := page(nil)
	if len(first) != 1 || len(cursor) == 0 {
		t.Fatal("first filesystem managed page lacks its durable continuation")
	}
	firstCursor, err := managedEntryCursor(first[0])
	if err != nil || !constantTimeEqual(firstCursor, cursor) {
		t.Fatalf("filesystem pager returned a cursor unrelated to its selected entry: cursor_ok=%t", err == nil)
	}
	second, eof := page(cursor)
	if len(second) != 1 || len(eof) != 0 || second[0].id == first[0].id {
		var exhaustive uint64
		if err := store.VisitManaged(context.Background(), func(ManagedEntry) error { exhaustive++; return nil }); err != nil {
			t.Fatal("exhaustive visit after failed continuation")
		}
		t.Fatalf("filesystem managed pager did not continue to EOF exactly once: entries=%d eof=%t repeated=%t exhaustive=%d", len(second), len(eof) == 0, len(second) == 1 && second[0].id == first[0].id, exhaustive)
	}
	wrapped, wrapCursor := page(eof)
	if len(wrapped) != 1 || len(wrapCursor) == 0 || wrapped[0].id != first[0].id {
		t.Fatal("filesystem managed pager did not wrap after an explicit EOF")
	}
}

func TestFilesystemConcurrentSameKeyFirstWriterWins(t *testing.T) {
	store, err := newFilesystemBlobStore(testFilesystemRoot(t))
	if err != nil {
		t.Fatal("test operation failed")
	}
	t.Cleanup(func() { _ = store.Close() })
	limit, _ := NewStageLimit(128)
	key := testBlobKey(41)
	stages := make([]BlobStage, 2)
	for index, payload := range [][]byte{[]byte("first ciphertext"), []byte("second ciphertext")} {
		stage, beginErr := store.Begin(context.Background(), limit)
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		if _, writeErr := stage.Write(payload); writeErr != nil {
			t.Fatal(writeErr)
		}
		if _, sealErr := stage.Seal(context.Background()); sealErr != nil {
			t.Fatal(sealErr)
		}
		stages[index] = stage
	}
	var group sync.WaitGroup
	results := make([]StoredObject, len(stages))
	errs := make([]error, len(stages))
	for index, stage := range stages {
		group.Add(1)
		go func(index int, stage BlobStage) {
			defer group.Done()
			results[index], errs[index] = stage.Commit(context.Background(), key)
		}(index, stage)
	}
	group.Wait()
	var winner StoredObject
	wins := 0
	for index, commitErr := range errs {
		if commitErr == nil {
			winner = results[index]
			wins++
			continue
		}
		if !errors.Is(commitErr, ErrConflict) {
			t.Fatal("test assertion failed")
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent create-only commits had %d winners", wins)
	}
	reader, err := store.Open(context.Background(), winner)
	if err != nil {
		t.Fatal("test operation failed")
	}
	got, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || (!bytes.Equal(got, []byte("first ciphertext")) && !bytes.Equal(got, []byte("second ciphertext"))) {
		t.Fatalf("concurrent winner mismatch: read_ok=%t size=%d", err == nil, len(got))
	}
}

// TestFilesystemCommitFsyncRenameOrder pins the durability boundary: a
// successful Commit may only be reported after the sealed file has been
// fsynced, each rename has been create-only, and both destination/staging
// directories have been fsynced. The hooks are test-only seam points around
// the exact kernel calls, not a second storage implementation.
func TestFilesystemCommitFsyncRenameOrder(t *testing.T) {
	root := testFilesystemRoot(t)
	store, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("open store")
	}
	defer store.Close()

	var operations []string
	restore := installFilesystemDurabilityHooksForTest(t,
		func(fd int) error {
			operations = append(operations, "fsync")
			return unix.Fsync(fd)
		},
		func(oldDirFD int, oldName string, newDirFD int, newName string) error {
			operations = append(operations, "rename-no-replace")
			return filesystemRenameNoReplace(oldDirFD, oldName, newDirFD, newName)
		},
	)
	defer restore()

	limit, err := NewStageLimit(128)
	if err != nil {
		t.Fatal("stage limit")
	}
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("begin")
	}
	if _, err := stage.Write([]byte("durable ciphertext")); err != nil {
		t.Fatal("write")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("seal")
	}
	stageID := stage.ID()
	if err := store.Close(); err != nil {
		t.Fatal("close sealed stage store")
	}
	store, err = newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("reopen sealed stage store")
	}
	stage, err = store.Resume(context.Background(), stageID)
	if err != nil {
		t.Fatal("resume durable sealed stage")
	}
	object, err := stage.Commit(context.Background(), testBlobKey(92))
	if err != nil {
		t.Fatal("commit")
	}
	if err := store.Close(); err != nil {
		t.Fatal("close committed store")
	}
	store, err = newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("reopen committed store")
	}
	if _, err := store.Check(context.Background(), object); err != nil {
		t.Fatal("check durable final")
	}

	want := []string{"fsync", "rename-no-replace", "fsync", "rename-no-replace", "fsync", "fsync"}
	if !equalStringSlices(operations, want) {
		t.Fatal("test assertion failed")
	}
}

// TestFilesystemRestartReconcilesEveryFailpoint treats each syscall failure as
// a process crash, then proves the reopened backend has exactly one truthful
// outcome: an available final object, a sealed resumable stage, or a managed
// ciphertext stage that can be discarded back to remote. It never accepts an
// unaccounted temporary file or plaintext bytes as a recovery outcome.
func TestFilesystemRestartReconcilesEveryFailpoint(t *testing.T) {
	for _, failAt := range []int{1, 2, 3, 4} { // seal fsync, rename, destination fsync, staging fsync
		t.Run("durability boundary", func(t *testing.T) {
			root := testFilesystemRoot(t)
			store, err := newFilesystemBlobStore(root)
			if err != nil {
				t.Fatal("open filesystem failpoint store")
			}
			calls := 0
			restore := installFilesystemDurabilityHooksForTest(t, func(fd int) error {
				calls++
				if calls == failAt {
					return unix.EIO
				}
				return unix.Fsync(fd)
			}, func(oldDirFD int, oldName string, newDirFD int, newName string) error {
				calls++
				if calls == failAt {
					return unix.EIO
				}
				return filesystemRenameNoReplace(oldDirFD, oldName, newDirFD, newName)
			})
			limit, _ := NewStageLimit(128)
			plaintext := []byte("attachment plaintext must not reach filesystem staging")
			cipherDigest := sha256.Sum256(plaintext)
			ciphertext := cipherDigest[:]
			stage, err := store.Begin(context.Background(), limit)
			if err != nil {
				t.Fatal("begin failpoint stage")
			}
			if _, err := stage.Write(ciphertext); err != nil {
				t.Fatal("write failpoint stage")
			}
			_, sealErr := stage.Seal(context.Background())
			var commitErr error
			if sealErr == nil {
				_, commitErr = stage.Commit(context.Background(), testBlobKey(byte(180+failAt)))
			}
			restore()
			if sealErr == nil && commitErr == nil {
				t.Fatal("durability failpoint did not reach a filesystem boundary")
			}
			crashFilesystemBlobStoreForTest(store)
			restarted, err := newFilesystemBlobStore(root)
			if err != nil {
				t.Fatal("restart filesystem store")
			}
			defer restarted.Close()
			key := testBlobKey(byte(180 + failAt))
			object := StoredObject{key: key, ciphertextSize: uint64(len(ciphertext))}
			_, checkErr := restarted.Check(context.Background(), object)
			_, resumeErr := restarted.Resume(context.Background(), stage.ID())
			if checkErr == nil && resumeErr == nil {
				t.Fatal("restart exposed both final object and resumable stage after failed durability boundary")
			}
			if checkErr == nil {
				assertFilesystemTreeHasNoPlaintext(t, root, plaintext)
				return
			}
			if resumeErr == nil {
				assertFilesystemTreeHasNoPlaintext(t, root, plaintext)
				return
			}
			var stale ManagedEntry
			if err := restarted.VisitManaged(context.Background(), func(entry ManagedEntry) error {
				if entry.kind == managedStage && entry.id == stage.ID() {
					stale = entry
				}
				return nil
			}); err != nil || stale == (ManagedEntry{}) {
				t.Fatal("restart lost the only recoverable managed stage")
			}
			if err := restarted.Discard(context.Background(), stale); err != nil {
				t.Fatal("restart could not discard the exact unowned ciphertext stage")
			}
			if _, err := restarted.Resume(context.Background(), stage.ID()); !errors.Is(err, ErrNotFound) {
				t.Fatal("discarded recoverable stage remained resumable")
			}
			if err := restarted.VisitManaged(context.Background(), func(ManagedEntry) error {
				return errors.New("temporary ciphertext survived recovery")
			}); err != nil {
				t.Fatal("restart left a temporary managed entry after recovering remote state")
			}
			assertFilesystemTreeHasNoPlaintext(t, root, plaintext)
		})
	}
}

// crashFilesystemBlobStoreForTest closes only the process descriptors. Unlike
// Close it deliberately does not abort in-flight stages, which is necessary
// to model an actual power loss rather than graceful process shutdown.
func crashFilesystemBlobStoreForTest(store *filesystemBlobStore) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.closed {
		return
	}
	store.closed = true
	_ = unix.Close(store.stagingFD)
	_ = unix.Close(store.objectsFD)
	if store.hasParent {
		_ = unix.Close(store.parentFD)
		store.hasParent = false
	}
	_ = unix.Close(store.rootFD)
}

func assertFilesystemTreeHasNoPlaintext(t *testing.T, root string, plaintext []byte) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		value, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(value, plaintext) {
			return errors.New("plaintext reached filesystem artifact")
		}
		return nil
	})
	if err != nil {
		t.Fatal("filesystem restart leaked plaintext")
	}
}

func TestFilesystemRejectsRootAndIntermediateSymlinks(t *testing.T) {
	root := testFilesystemRoot(t)
	store, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("test operation failed")
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := os.Remove(filepath.Join(root, ".staging")); err != nil {
		t.Fatal("test operation failed")
	}
	if err := os.Symlink(testFilesystemRoot(t), filepath.Join(root, ".staging")); err != nil {
		t.Fatal("test operation failed")
	}
	limit, _ := NewStageLimit(128)
	if _, err := store.Begin(context.Background(), limit); !errors.Is(err, ErrCorrupt) {
		t.Fatal("test assertion failed")
	}
}

// TestFilesystemRejectsConfiguredRootParentSymlink proves construction never
// follows a configured parent component before pinning the attachment root.
// This is distinct from a post-construction staging swap: the configured root
// itself must be resolved descriptor-by-descriptor from the trusted slash root.
func TestFilesystemRejectsConfiguredRootParentSymlink(t *testing.T) {
	base := testFilesystemRoot(t)
	realParent := filepath.Join(base, "real")
	if err := os.Mkdir(realParent, 0o700); err != nil {
		t.Fatal("create real parent")
	}
	realRoot := filepath.Join(realParent, "attachments")
	if err := os.Mkdir(realRoot, 0o700); err != nil {
		t.Fatal("create attachment root")
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(realParent, alias); err != nil {
		t.Fatal("create parent symlink")
	}
	if _, err := newFilesystemBlobStore(filepath.Join(alias, "attachments")); !errors.Is(err, ErrCorrupt) {
		t.Fatal("test assertion failed")
	}
}

// TestFilesystemRejectsPreexistingStagingSymlink ensures a deployment cannot
// smuggle a path traversal in before the constructor pins its managed child.
func TestFilesystemRejectsPreexistingStagingSymlink(t *testing.T) {
	root := testFilesystemRoot(t)
	if err := os.Symlink(testFilesystemRoot(t), filepath.Join(root, filesystemStagingDirectory)); err != nil {
		t.Fatal("create staging symlink")
	}
	if _, err := newFilesystemBlobStore(root); !errors.Is(err, ErrCorrupt) {
		t.Fatal("test assertion failed")
	}
}

func TestFilesystemPermissionsAndIdentityAreStrict(t *testing.T) {
	root := testFilesystemRoot(t)
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := newFilesystemBlobStore(root); !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrCorrupt) {
		t.Fatal("test assertion failed")
	}
}

// TestFilesystemRejectsFinalHardlinkAndSpecialNode exercises final-object
// checks without relying on privileged mounts. A hard-linked final must not
// be readable, and a FIFO cannot turn a create-only Commit into a blocking
// operation or an overwrite.
func TestFilesystemRejectsFinalHardlinkAndSpecialNode(t *testing.T) {
	t.Run("hardlink", func(t *testing.T) {
		root := testFilesystemRoot(t)
		store, err := newFilesystemBlobStore(root)
		if err != nil {
			t.Fatal("open store")
		}
		defer store.Close()
		object := commitManagedCiphertext(t, store, testBlobKey(102))
		path := filesystemTestObjectPath(root, object.key)
		if err := os.Link(path, filepath.Join(filepath.Dir(path), "adjacent-hardlink")); err != nil {
			t.Fatal("create final hardlink")
		}
		if _, err := store.Open(context.Background(), object); !errors.Is(err, ErrCorrupt) {
			t.Fatal("test assertion failed")
		}
	})

	t.Run("special-node", func(t *testing.T) {
		root := testFilesystemRoot(t)
		store, err := newFilesystemBlobStore(root)
		if err != nil {
			t.Fatal("open store")
		}
		defer store.Close()
		limit, err := NewStageLimit(128)
		if err != nil {
			t.Fatal("stage limit")
		}
		stage, err := store.Begin(context.Background(), limit)
		if err != nil {
			t.Fatal("begin")
		}
		if _, err := stage.Write([]byte("final special")); err != nil {
			t.Fatal("write")
		}
		if _, err := stage.Seal(context.Background()); err != nil {
			t.Fatal("seal")
		}
		key := testBlobKey(103)
		path := filesystemTestObjectPath(root, key)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal("create final shard")
		}
		if err := unix.Mkfifo(path, 0o600); err != nil {
			t.Fatal("create final FIFO")
		}
		if _, err := stage.Commit(context.Background(), key); !errors.Is(err, ErrConflict) {
			t.Fatal("test assertion failed")
		}
	})
}

// TestFilesystemRejectsTempSpecialNode proves a replacement of a live stage
// cannot make Write open a FIFO/device-like path after the descriptor checks.
func TestFilesystemRejectsTempSpecialNode(t *testing.T) {
	root := testFilesystemRoot(t)
	store, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("open store")
	}
	defer store.Close()
	limit, _ := NewStageLimit(128)
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("begin")
	}
	internal, ok := stage.(*filesystemStage)
	if !ok {
		t.Fatal("filesystem stage lost private type")
	}
	path := filepath.Join(root, filesystemStagingDirectory, internal.writing)
	if err := os.Rename(path, path+"-moved"); err != nil {
		t.Fatal("move stage")
	}
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal("replace stage with FIFO")
	}
	if _, err := stage.Write([]byte("must not block")); !errors.Is(err, ErrCorrupt) {
		t.Fatal("test assertion failed")
	}
}

// TestFilesystemDeleteExactObjectRejectsSameSizeSwap proves a known final
// inode cannot be replaced with a regular same-size sibling before deletion.
// The adjacent managed object remains untouched.
func TestFilesystemDeleteExactObjectRejectsSameSizeSwap(t *testing.T) {
	root := testFilesystemRoot(t)
	store, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("open store")
	}
	defer store.Close()
	first := commitManagedCiphertext(t, store, testBlobKey(104))
	second := commitManagedCiphertext(t, store, testBlobKey(105))
	path := filesystemTestObjectPath(root, first.key)
	if err := os.Rename(path, path+"-replaced"); err != nil {
		t.Fatal("move known final")
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte{'x'}, int(first.ciphertextSize)), 0o600); err != nil {
		t.Fatal("write same-size replacement")
	}
	if _, err := store.Check(context.Background(), first); !errors.Is(err, ErrConflict) {
		t.Fatal("test assertion failed")
	}
	if err := store.Delete(context.Background(), first); !errors.Is(err, ErrConflict) {
		t.Fatal("test assertion failed")
	}
	if _, err := store.Check(context.Background(), second); err != nil {
		t.Fatal("test assertion failed")
	}
}

// TestFilesystemDeleteExactObjectAndFsyncParent catches deletion reporting
// success before the final object's parent directory has been durably synced.
// It also proves a repeated exact delete is harmless and a neighbour survives.
func TestFilesystemDeleteExactObjectAndFsyncParent(t *testing.T) {
	root := testFilesystemRoot(t)
	store, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("open filesystem store")
	}
	defer store.Close()
	first := commitManagedCiphertext(t, store, testBlobKey(107))
	neighbour := commitManagedCiphertext(t, store, testBlobKey(108))
	fsyncs := 0
	restore := installFilesystemDurabilityHooksForTest(t, func(fd int) error {
		fsyncs++
		return unix.Fsync(fd)
	}, filesystemRenameNoReplace)
	defer restore()
	if err := store.Delete(context.Background(), first); err != nil {
		t.Fatal("delete exact filesystem object")
	}
	if fsyncs != 1 {
		t.Fatal("filesystem delete returned before syncing its exact parent directory")
	}
	if err := store.Delete(context.Background(), first); err != nil {
		t.Fatal("repeat absence delete was not idempotent")
	}
	if _, err := store.Check(context.Background(), neighbour); err != nil {
		t.Fatal("exact object deletion changed an adjacent object")
	}
}

// TestFilesystemRejectsPinnedObjectsDirectorySwap ensures a post-construction
// descriptor swap cannot redirect a later object operation into the new tree.
func TestFilesystemRejectsPinnedObjectsDirectorySwap(t *testing.T) {
	root := testFilesystemRoot(t)
	store, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("open store")
	}
	defer store.Close()
	object := commitManagedCiphertext(t, store, testBlobKey(106))
	objects := filepath.Join(root, filesystemObjectRootComponents[0])
	if err := os.Rename(objects, objects+"-moved"); err != nil {
		t.Fatal("move pinned objects directory")
	}
	if err := os.Mkdir(objects, 0o700); err != nil {
		t.Fatal("replace objects directory")
	}
	if _, err := store.Check(context.Background(), object); !errors.Is(err, ErrConflict) {
		t.Fatal("test assertion failed")
	}
}

// TestFilesystemDescriptorRaceDoesNotEscapeRoot catches a directory swap
// between construction and a later object lookup. The store must reject the
// substituted namespace before it can open a same-named attacker file outside
// its pinned root descriptor.
func TestFilesystemDescriptorRaceDoesNotEscapeRoot(t *testing.T) {
	root := testFilesystemRoot(t)
	store, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("open pinned filesystem store")
	}
	defer store.Close()
	object := commitManagedCiphertext(t, store, testBlobKey(109))
	objects := filepath.Join(root, filesystemObjectRootComponents[0])
	escape := testFilesystemRoot(t)
	if err := os.Rename(objects, objects+"-pinned"); err != nil {
		t.Fatal("swap pinned object directory")
	}
	if err := os.Symlink(escape, objects); err != nil {
		t.Fatal("install attacker replacement directory")
	}
	if _, err := store.Open(context.Background(), object); !errors.Is(err, ErrCorrupt) {
		t.Fatal("descriptor-raced lookup escaped the pinned filesystem root")
	}
	if _, err := os.Stat(filepath.Join(escape, "attachments")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("descriptor-raced lookup created or traversed an attacker directory")
	}
}

// TestFilesystemValidationRejectsDeviceCrossing is the non-privileged proof
// for the same device check used by the platform-specific openat/openat2
// paths. The privileged bind-mount lane exercises a real crossing separately.
func TestFilesystemValidationRejectsDeviceCrossing(t *testing.T) {
	root := testFilesystemRoot(t)
	store, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("open store")
	}
	defer store.Close()
	identity := store.root
	identity.dev++
	if err := validateFilesystemDirectory(identity, store.device, store.uid, store.gid); !errors.Is(err, ErrCorrupt) {
		t.Fatal("test assertion failed")
	}
}

func TestFilesystemReaderChecksContextBeforeEachReadAndCloseIsIdempotent(t *testing.T) {
	store, err := newFilesystemBlobStore(testFilesystemRoot(t))
	if err != nil {
		t.Fatal("test operation failed")
	}
	defer func() { _ = store.Close() }()
	limit, _ := NewStageLimit(128)
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := stage.Write([]byte("left")); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := stage.Write([]byte("right")); err != nil {
		t.Fatal("test operation failed")
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal("test operation failed")
	}
	object, err := stage.Commit(context.Background(), testBlobKey(91))
	if err != nil {
		t.Fatal("test operation failed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	reader, err := store.Open(ctx, object)
	if err != nil {
		t.Fatal("test operation failed")
	}
	buffer := make([]byte, 1)
	if _, err := reader.Read(buffer); err != nil {
		t.Fatal("test operation failed")
	}
	seeker, ok := reader.(io.Seeker)
	if !ok {
		t.Fatal("descriptor-pinned filesystem reader is not seekable")
	}
	if offset, err := seeker.Seek(0, io.SeekStart); err != nil || offset != 0 {
		t.Fatalf("seek descriptor-pinned filesystem reader: offset=%d err=%v", offset, err)
	}
	if n, err := reader.Read(buffer); err != nil || n != 1 || buffer[0] != 'l' {
		t.Fatal("seek did not rewind descriptor-pinned filesystem reader")
	}
	cancel()
	if _, err := reader.Read(buffer); !errors.Is(err, context.Canceled) {
		t.Fatal("test assertion failed")
	}
	if _, err := seeker.Seek(0, io.SeekStart); !errors.Is(err, context.Canceled) {
		t.Fatal("seek ignored reader context cancellation")
	}
	if err := reader.Close(); err != nil {
		t.Fatal("test assertion failed")
	}
	if err := reader.Close(); err != nil {
		t.Fatal("test assertion failed")
	}
	if _, err := reader.Read(buffer); !errors.Is(err, ErrClosed) {
		t.Fatal("test assertion failed")
	}
	if _, err := seeker.Seek(0, io.SeekStart); !errors.Is(err, ErrClosed) {
		t.Fatal("seek accepted a closed reader")
	}
}

func TestFilesystemReaderSeekAndCloseSerialize(t *testing.T) {
	store, err := newFilesystemBlobStore(testFilesystemRoot(t))
	if err != nil {
		t.Fatal("open filesystem store")
	}
	defer func() { _ = store.Close() }()
	object := commitManagedCiphertext(t, store, testBlobKey(92))
	reader, err := store.Open(context.Background(), object)
	if err != nil {
		t.Fatal("open filesystem object")
	}
	seeker := reader.(io.Seeker)
	started := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		close(started)
		for index := 0; index < 64; index++ {
			if _, err := seeker.Seek(0, io.SeekStart); err != nil {
				finished <- err
				return
			}
		}
		finished <- nil
	}()
	<-started
	if err := reader.Close(); err != nil {
		t.Fatal("close concurrent filesystem reader")
	}
	if err := <-finished; err != nil && !errors.Is(err, ErrClosed) {
		t.Fatalf("concurrent seek error = %v", err)
	}
}

func TestFilesystemStoreCloseClosesPinnedDescriptorsOnce(t *testing.T) {
	store, err := newFilesystemBlobStore(testFilesystemRoot(t))
	if err != nil {
		t.Fatal("test operation failed")
	}
	limit, _ := NewStageLimit(128)
	stage, err := store.Begin(context.Background(), limit)
	if err != nil {
		t.Fatal("test operation failed")
	}
	if err := store.Close(); err != nil {
		t.Fatal("test assertion failed")
	}
	if err := store.Close(); err != nil {
		t.Fatal("test assertion failed")
	}
	if _, err := store.Begin(context.Background(), limit); !errors.Is(err, ErrClosed) {
		t.Fatal("test assertion failed")
	}
	if _, err := stage.Write([]byte("ciphertext")); !errors.Is(err, ErrClosed) {
		t.Fatal("test assertion failed")
	}
}

func testFilesystemRoot(t *testing.T) string {
	t.Helper()
	return attachmenttest.Root(t)
}

func installFilesystemDurabilityHooksForTest(t *testing.T, fsync func(int) error, rename func(int, string, int, string) error) func() {
	t.Helper()
	previousFsync := filesystemFsyncCall
	previousRename := filesystemRenameNoReplaceCall
	filesystemFsyncCall = fsync
	filesystemRenameNoReplaceCall = rename
	return func() {
		filesystemFsyncCall = previousFsync
		filesystemRenameNoReplaceCall = previousRename
	}
}

func equalStringSlices(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}

func filesystemTestObjectPath(root string, key BlobKey) string {
	shard, name, ok := attachmentObjectStorageComponents(key)
	if !ok {
		panic("invalid fixed BlobKey test fixture")
	}
	return filepath.Join(root, filesystemObjectRootComponents[0], filesystemObjectRootComponents[1], filesystemObjectRootComponents[2], shard, name)
}

// A pinned directory lists the same names every time: a dup'd descriptor
// shares the pinned one's offset, so on Linux a second listing used to see
// none, and DeleteNamespace left the object shards and failed on the
// non-empty objects directory.
func TestFilesystemDirectoryNamesListsAPinnedDirectoryEveryTime(t *testing.T) {
	root := testFilesystemRoot(t)
	for _, name := range []string{"aa", "bb"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	for listing := range 3 {
		names, err := filesystemDirectoryNames(fd, "test")
		if err != nil || len(names) != 2 {
			t.Fatalf("listing %d = %v, %v; want both names", listing, names, err)
		}
		var visited int
		if err := filesystemVisitDirectoryNames(fd, "test", func(string) error { visited++; return nil }); err != nil || visited != 2 {
			t.Fatalf("visit %d saw %d names, %v; want both", listing, visited, err)
		}
	}
}
