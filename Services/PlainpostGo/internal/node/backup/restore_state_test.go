package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRestoreStateTempCleanupOwnsOnlyExactRandomName(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	exact := filepath.Join(directory, ".restore-state-0123456789abcdef0123456789abcdef")
	unrelated := filepath.Join(directory, ".restore-state-unrelated")
	for _, path := range []string{exact, unrelated} {
		if err := os.WriteFile(path, []byte("state"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldSync := restoreStateParentSync
	t.Cleanup(func() { restoreStateParentSync = oldSync })
	syncs := 0
	restoreStateParentSync = func(fd int) error { syncs++; return oldSync(fd) }
	journal, err := NewFileRestoreJournal(filepath.Join(directory, "restore.journal"), [32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	if _, err := os.Stat(exact); !os.IsNotExist(err) {
		t.Fatalf("exact stale temporary remained: %v", err)
	}
	if syncs == 0 {
		t.Fatal("removing exact stale temporary did not fsync parent")
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated temporary prefix was removed: %v", err)
	}
}

func TestRestoreStateTempCleanupRejectsMalformedOwnedLookingNameWithoutDeletingIt(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, ".restore-state-"+strings.Repeat("a", 31))
	if err := os.WriteFile(path, []byte("state"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileRestoreJournal(filepath.Join(directory, "restore.journal"), [32]byte{1}); err == nil {
		t.Fatal("malformed temporary was accepted")
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("cleanup deleted rejected malformed temporary: %v", err)
	}
}

func TestRestoreStateTempCleanupRejectsExactLookingSymlinkWithoutDeletingIt(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, ".restore-state-0123456789abcdef0123456789abcdef")
	if err := os.Symlink("target", path); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileRestoreJournal(filepath.Join(directory, "restore.journal"), [32]byte{1}); err == nil {
		t.Fatal("symlink temporary was accepted")
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("cleanup deleted rejected symlink: %v", err)
	}
}

func TestRestoreStateOperationsSerializeWithClose(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	journal, err := NewFileRestoreJournal(filepath.Join(directory, "restore.journal"), [32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewFileReferenceStore(filepath.Join(directory, "database"), filepath.Join(directory, "attachments"))
	if err != nil {
		t.Fatal(err)
	}
	assertBlockedClose := func(name string, operation func() error, closeOwner func() error) {
		t.Helper()
		oldSync := restoreStateParentSync
		entered, release := make(chan struct{}, 1), make(chan struct{})
		restoreStateParentSync = func(fd int) error {
			entered <- struct{}{}
			<-release
			return oldSync(fd)
		}
		defer func() { restoreStateParentSync = oldSync }()
		operationResult := make(chan error, 1)
		go func() { operationResult <- operation() }()
		<-entered
		closeResult := make(chan error, 1)
		go func() { closeResult <- closeOwner() }()
		select {
		case err := <-closeResult:
			t.Fatalf("%s Close returned while operation held lock: %v", name, err)
		case <-time.After(25 * time.Millisecond):
		}
		close(release)
		if err := <-operationResult; err != nil {
			t.Fatalf("%s operation = %v", name, err)
		}
		if err := <-closeResult; err != nil {
			t.Fatalf("%s Close = %v", name, err)
		}
	}
	assertBlockedClose("journal", func() error { return journal.Save(context.Background(), validRestoreStateRecord()) }, journal.Close)
	assertBlockedClose("references", func() error { return store.SwitchDatabase(context.Background(), fmt.Sprintf("db-%d", 1)) }, store.Close)
	if _, err := journal.Load(context.Background()); err == nil {
		t.Fatal("journal operation succeeded after Close")
	}
	if _, err := store.Current(context.Background()); err == nil {
		t.Fatal("reference operation succeeded after Close")
	}
}

func TestFileReferenceStoreRejectsDotSwitchesAndNilOwners(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := NewFileReferenceStore(filepath.Join(directory, "database"), filepath.Join(directory, "attachments"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, value := range []string{".", ".."} {
		if err := store.SwitchDatabase(context.Background(), value); err == nil {
			t.Fatalf("SwitchDatabase(%q) succeeded", value)
		}
		if err := store.SwitchAttachments(context.Background(), value); err == nil {
			t.Fatalf("SwitchAttachments(%q) succeeded", value)
		}
	}
	var journal *FileRestoreJournal
	var nilStore *FileReferenceStore
	if err := journal.Save(context.Background(), validRestoreStateRecord()); err == nil {
		t.Fatal("nil journal Save succeeded")
	}
	if _, err := nilStore.Current(context.Background()); err == nil {
		t.Fatal("nil reference Current succeeded")
	}
}

func validRestoreStateRecord() RestoreRecord {
	return RestoreRecord{Version: 1, ContainerDigest: [32]byte{1}, ManifestDigest: [32]byte{2}, AttachmentTreeDigest: [32]byte{3}, DatabaseStage: "restore-0123456789abcdef0123456789abcdef", AttachmentStage: "restore-abcdef0123456789abcdef0123456789", Old: ActiveReferences{Database: "old-db", Attachments: "old-files"}, Phase: RestorePhaseIntent}
}

func TestFileRestoreJournalRejectsTamperedRecord(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := directory + "/restore.journal"
	journal, err := NewFileRestoreJournal(path, [32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	record := RestoreRecord{Version: 1, ContainerDigest: [32]byte{1}, ManifestDigest: [32]byte{2}, AttachmentTreeDigest: [32]byte{3}, DatabaseStage: "restore-0123456789abcdef0123456789abcdef", AttachmentStage: "restore-abcdef0123456789abcdef0123456789", Old: ActiveReferences{Database: "old-db", Attachments: "old-files"}, Phase: RestorePhaseIntent}
	if err := journal.Save(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Load(context.Background()); err == nil {
		t.Fatal("tampered journal loaded")
	}
}

func TestFileRestoreJournalRejectsUnsafeStateEntries(t *testing.T) {
	for _, test := range []struct {
		name   string
		create func(string) error
	}{
		{"fifo", func(path string) error { return unix.Mkfifo(path, 0o600) }},
		{"hardlink", func(path string) error {
			seed := path + "-seed"
			if err := os.WriteFile(seed, []byte("x"), 0o600); err != nil {
				return err
			}
			return os.Link(seed, path)
		}},
		{"mode", func(path string) error { return os.WriteFile(path, []byte("x"), 0o644) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			if err := os.Chmod(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			path := directory + "/restore.journal"
			if err := test.create(path); err != nil {
				t.Fatal(err)
			}
			if _, err := NewFileRestoreJournal(path, [32]byte{1}); err == nil {
				t.Fatal("unsafe state entry accepted")
			}
		})
	}
}

func TestFileRestoreJournalRejectsForeignOwnerWhenChownIsAvailable(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "restore.journal")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(path, os.Geteuid()+1, -1); err != nil {
		t.Skipf("changing owner is unavailable in this test environment: %v", err)
	}
	if _, err := NewFileRestoreJournal(path, [32]byte{1}); err == nil {
		t.Fatal("foreign-owned state entry accepted")
	}
}

func TestFileRestoreJournalRejectsOversizeAndTrailingJSON(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := directory + "/restore.journal"
	journal, err := NewFileRestoreJournal(path, [32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, maxRestoreStateBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Load(context.Background()); err == nil {
		t.Fatal("oversize journal loaded")
	}
	if err := os.WriteFile(path, []byte(`{} {}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Load(context.Background()); err == nil {
		t.Fatal("trailing journal JSON loaded")
	}
	if err := os.WriteFile(path, []byte(`{"unknown":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Load(context.Background()); err == nil {
		t.Fatal("unknown journal JSON loaded")
	}
}

func TestFileRestoreJournalRejectsSymlinkAndOversizeState(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := directory + "/restore.journal"
	if err := os.Symlink("/dev/null", path); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileRestoreJournal(path, [32]byte{1}); err == nil {
		t.Fatal("symlink journal configuration accepted")
	}
}

func TestFileRestoreJournalPinsParentAcrossPathSwap(t *testing.T) {
	base := t.TempDir()
	original := filepath.Join(base, "state")
	if err := os.Mkdir(original, 0o700); err != nil {
		t.Fatal(err)
	}
	journal, err := NewFileRestoreJournal(filepath.Join(original, "restore.journal"), [32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	moved := filepath.Join(base, "state-moved")
	other := filepath.Join(base, "other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(original, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", original); err != nil {
		t.Fatal(err)
	}
	record := RestoreRecord{Version: 1, ContainerDigest: [32]byte{1}, ManifestDigest: [32]byte{2}, AttachmentTreeDigest: [32]byte{3}, DatabaseStage: "restore-0123456789abcdef0123456789abcdef", AttachmentStage: "restore-abcdef0123456789abcdef0123456789", Old: ActiveReferences{Database: "old-db", Attachments: "old-files"}, Phase: RestorePhaseIntent}
	if err := journal.Save(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(moved, "restore.journal")); err != nil {
		t.Fatalf("pinned parent did not receive journal: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(original, "restore.journal")); err == nil {
		t.Fatal("journal followed swapped parent path")
	}
}

func TestFileReferenceStoreRequiresDistinctPrivateFiles(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "reference")
	if _, err := NewFileReferenceStore(path, path); err == nil {
		t.Fatal("colliding reference paths accepted")
	}
	if err := os.Chmod(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileReferenceStore(filepath.Join(directory, "database"), filepath.Join(directory, "attachments")); err == nil {
		t.Fatal("non-private reference parent accepted")
	}
}

func TestFileRestoreJournalReportsUncertainPostRenameFsyncWithReadableRecord(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	journal, err := NewFileRestoreJournal(filepath.Join(directory, "restore.journal"), [32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	record := RestoreRecord{Version: 1, ContainerDigest: [32]byte{1}, ManifestDigest: [32]byte{2}, AttachmentTreeDigest: [32]byte{3}, DatabaseStage: "restore-0123456789abcdef0123456789abcdef", AttachmentStage: "restore-abcdef0123456789abcdef0123456789", Old: ActiveReferences{Database: "old-db", Attachments: "old-files"}, Phase: RestorePhaseIntent}
	if err := journal.Save(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	oldSync := restoreStateParentSync
	restoreStateParentSync = func(int) error { return os.ErrPermission }
	t.Cleanup(func() { restoreStateParentSync = oldSync })
	record.Phase = RestorePhasePrepared
	if err := journal.Save(context.Background(), record); !errors.Is(err, ErrRestoreStateUncertain) {
		t.Fatalf("Save() = %v, want uncertain replacement", err)
	}
	restoreStateParentSync = oldSync
	loaded, err := journal.Load(context.Background())
	if err != nil || loaded == nil || loaded.Phase != RestorePhasePrepared {
		t.Fatalf("Load() = %#v, %v; replacement is not recoverable", loaded, err)
	}
}
