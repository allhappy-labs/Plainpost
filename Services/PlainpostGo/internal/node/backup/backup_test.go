package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"golang.org/x/sys/unix"
)

func TestCoordinatorBackupWritesDatabaseBeforeOpaqueAttachments(t *testing.T) {
	key := testKey()
	quiescer := &recordingQuiescer{}
	coordinator, err := NewCoordinator(CoordinatorDependencies{
		Quiescer: quiescer,
		Dump: dumpFunc(func(_ context.Context, writer io.Writer) error {
			_, err := io.WriteString(writer, "database")
			return err
		}),
		Attachments: snapshotFunc(func(_ context.Context, writer io.Writer) ([]Entry, error) {
			if _, err := io.WriteString(writer, "first"); err != nil {
				return nil, err
			}
			if _, err := io.WriteString(writer, "second"); err != nil {
				return nil, err
			}
			return []Entry{entryFor("attachments/a", "first"), entryFor("attachments/b", "second")}, nil
		}),
		Activation: testActivation(t),
		Key:        keyFunc(func(context.Context) ([32]byte, error) { return key, nil }),
		Clock:      func() time.Time { return time.Unix(1_700_000_000, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("NewCoordinator: %v", err)
	}
	path := filepath.Join(t.TempDir(), "backup.ppb")
	receipt, err := coordinator.Backup(context.Background(), PathDestination(path))
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if quiescer.releases() != 1 {
		t.Fatalf("lease releases = %d, want 1", quiescer.releases())
	}
	bytesOnDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := receipt.ContainerDigest, sha256.Sum256(bytesOnDisk); got != want {
		t.Fatalf("receipt digest = %x, want %x", got, want)
	}
	reader, manifest, err := Open(path, key)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer reader.Close()
	if got, want := manifest.Entries, []Entry{entryFor("attachments/a", "first"), entryFor("attachments/b", "second"), entryFor("postgres.dump", "database")}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("manifest entries = %#v, want %#v", got, want)
	}
	if got, want := receipt.ManifestDigest, mustManifestDigest(t, manifest); got != want {
		t.Fatalf("receipt manifest digest = %x, want %x", got, want)
	}
	payload, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(payload, []byte("databasefirstsecond")) {
		t.Fatalf("payload = %q, %v", payload, err)
	}
	if bytes.Contains(bytesOnDisk, payload) {
		t.Fatal("encrypted container contains plaintext payload")
	}
}

func TestCoordinatorBackupAbortsAndReleasesOnDumpFailure(t *testing.T) {
	quiescer := &recordingQuiescer{}
	coordinator, err := NewCoordinator(CoordinatorDependencies{
		Quiescer: quiescer, Dump: dumpFunc(func(context.Context, io.Writer) error { return errors.New("pg_dump failed") }),
		Attachments: snapshotFunc(func(context.Context, io.Writer) ([]Entry, error) {
			t.Fatal("attachment snapshot called after dump failure")
			return nil, nil
		}),
		Activation: testActivation(t), Key: keyFunc(func(context.Context) ([32]byte, error) { return testKey(), nil }),
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "failed.ppb")
	if _, err := coordinator.Backup(context.Background(), PathDestination(path)); err == nil {
		t.Fatal("Backup succeeded after dump failure")
	}
	if quiescer.releases() != 1 {
		t.Fatalf("lease releases = %d, want 1", quiescer.releases())
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published destination after failure: %v", err)
	}
}

func TestCoordinatorBackupReservesExternalCopiesBeforeAnyCapture(t *testing.T) {
	reservation := &failingExternalReservationStore{}
	dumpCalled, attachmentsCalled := false, false
	coordinator, err := NewCoordinator(CoordinatorDependencies{
		Quiescer:    &recordingQuiescer{},
		Dump:        dumpFunc(func(context.Context, io.Writer) error { dumpCalled = true; return nil }),
		Attachments: snapshotFunc(func(context.Context, io.Writer) ([]Entry, error) { attachmentsCalled = true; return nil, nil }),
		Activation:  testActivation(t), Key: keyFunc(func(context.Context) ([32]byte, error) { return testKey(), nil }),
		ExternalCopies: reservation,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.Backup(context.Background(), PathDestination(filepath.Join(t.TempDir(), "backup.ppb"))); err == nil {
		t.Fatal("backup succeeded after reservation failure")
	}
	if dumpCalled || attachmentsCalled || reservation.completeCalled {
		t.Fatalf("capture after reservation failure dump=%v attachments=%v complete=%v", dumpCalled, attachmentsCalled, reservation.completeCalled)
	}
}

func TestCoordinatorBackupReleasesLeaseOnCancellation(t *testing.T) {
	quiescer := &recordingQuiescer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	coordinator, err := NewCoordinator(CoordinatorDependencies{Quiescer: quiescer, Dump: dumpFunc(func(ctx context.Context, _ io.Writer) error { cancel(); <-ctx.Done(); return ctx.Err() }), Attachments: snapshotFunc(func(context.Context, io.Writer) ([]Entry, error) { return nil, nil }), Activation: testActivation(t), Key: keyFunc(func(context.Context) ([32]byte, error) { return testKey(), nil })})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "cancelled.ppb")
	if _, err := coordinator.Backup(ctx, PathDestination(path)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Backup cancellation = %v, want context.Canceled", err)
	}
	if got := quiescer.releases(); got != 1 {
		t.Fatalf("lease releases = %d, want 1", got)
	}
	assertNoBackupArtifacts(t, path)
}

func TestCoordinatorBackupRejectsZeroMountedKeyBeforeCapture(t *testing.T) {
	quiescer := &recordingQuiescer{}
	coordinator, err := NewCoordinator(CoordinatorDependencies{Quiescer: quiescer, Dump: dumpFunc(func(context.Context, io.Writer) error { t.Fatal("dump called with zero key"); return nil }), Attachments: snapshotFunc(func(context.Context, io.Writer) ([]Entry, error) { return nil, nil }), Activation: testActivation(t), Key: keyFunc(func(context.Context) ([32]byte, error) { return [32]byte{}, nil })})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.Backup(context.Background(), PathDestination(filepath.Join(t.TempDir(), "backup.ppb"))); err == nil {
		t.Fatal("zero key accepted")
	}
	if got := quiescer.releases(); got != 1 {
		t.Fatalf("lease releases = %d, want 1", got)
	}
}

func TestCoordinatorBackupRejectsRelativeDestination(t *testing.T) {
	coordinator, err := NewCoordinator(CoordinatorDependencies{Quiescer: &recordingQuiescer{}, Dump: dumpFunc(func(context.Context, io.Writer) error { return nil }), Attachments: snapshotFunc(func(context.Context, io.Writer) ([]Entry, error) { return nil, nil }), Activation: testActivation(t), Key: keyFunc(func(context.Context) ([32]byte, error) { return testKey(), nil })})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.Backup(context.Background(), PathDestination("backup.ppb")); err == nil {
		t.Fatal("relative destination accepted")
	}
}

func TestCoordinatorBackupRemovesOnlyExactAbandonedStaging(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup.ppb")
	abandoned := filepath.Join(filepath.Dir(path), ".backup.ppb.plainpost-backup-0123456789abcdef0123456789abcdef")
	if err := os.WriteFile(abandoned, []byte("ciphertext only"), 0o600); err != nil {
		t.Fatal(err)
	}
	nearby := filepath.Join(filepath.Dir(path), ".backup.ppb.plainpost-backup-not-a-private-stage")
	if err := os.WriteFile(nearby, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	key := testKey()
	coordinator, err := NewCoordinator(CoordinatorDependencies{Quiescer: &recordingQuiescer{}, Dump: dumpFunc(func(_ context.Context, writer io.Writer) error {
		_, err := io.WriteString(writer, "database")
		return err
	}), Attachments: snapshotFunc(func(context.Context, io.Writer) ([]Entry, error) { return nil, nil }), Activation: testActivation(t), Key: keyFunc(func(context.Context) ([32]byte, error) { return key, nil })})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.Backup(context.Background(), PathDestination(path)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abandoned); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned stage remains: %v", err)
	}
	if _, err := os.Stat(nearby); err != nil {
		t.Fatalf("nearby visible file was removed: %v", err)
	}
}

func TestCleanupAbandonedStagingValidatesAllCandidatesBeforeUnlink(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "backup.ppb")
	valid := filepath.Join(filepath.Dir(destination), ".backup.ppb.plainpost-backup-0123456789abcdef0123456789abcdef")
	invalid := filepath.Join(filepath.Dir(destination), ".backup.ppb.plainpost-backup-fedcba98765432100123456789abcdef")
	if err := os.WriteFile(valid, []byte("ciphertext"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(invalid, []byte("ciphertext"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cleanupAbandonedStaging(context.Background(), destination); err == nil {
		t.Fatal("invalid candidate accepted")
	}
	if _, err := os.Stat(valid); err != nil {
		t.Fatalf("valid candidate was removed before complete validation: %v", err)
	}
}

func TestFilesystemSnapshotRejectsLinksAndReplacement(t *testing.T) {
	root := snapshotTestRoot(t)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "opaque-a")
	if err := os.WriteFile(file, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(file, filepath.Join(root, "opaque-hardlink")); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := (FilesystemSnapshot{Root: root, MaxBytes: 1 << 20}).WriteTo(context.Background(), &out); err == nil {
		t.Fatal("hardlink accepted")
	}
	if err := os.Remove(filepath.Join(root, "opaque-hardlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, filepath.Join(root, "opaque-link")); err != nil {
		t.Fatal(err)
	}
	if _, err := (FilesystemSnapshot{Root: root, MaxBytes: 1 << 20}).WriteTo(context.Background(), &out); err == nil {
		t.Fatal("symlink accepted")
	}
	if err := os.Remove(filepath.Join(root, "opaque-link")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, "opaque-fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (FilesystemSnapshot{Root: root, MaxBytes: 1 << 20}).WriteTo(context.Background(), &out); err == nil {
		t.Fatal("FIFO accepted")
	}
	if err := os.Remove(filepath.Join(root, "opaque-fifo")); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(root, "opaque-socket"))
	if err == nil {
		defer listener.Close()
		if _, err := (FilesystemSnapshot{Root: root, MaxBytes: 1 << 20}).WriteTo(context.Background(), &out); err == nil {
			t.Fatal("socket accepted")
		}
	} else {
		t.Logf("Unix socket owner unavailable in this test environment: %v", err)
	}
}

func TestFilesystemSnapshotExcludesEmptyFilesystemBackendStagingDirectory(t *testing.T) {
	root := snapshotTestRoot(t)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(root, ".staging")
	if err := os.Mkdir(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	objects := filepath.Join(root, "plainpost", "attachments", "v1", "ab")
	if err := os.MkdirAll(objects, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{filepath.Join(root, "plainpost"), filepath.Join(root, "plainpost", "attachments"), filepath.Join(root, "plainpost", "attachments", "v1"), objects} {
		if err := os.Chmod(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	objectName := strings.Repeat("ab", 32) + ".blob"
	payload := filepath.Join(objects, objectName)
	if err := os.WriteFile(payload, []byte("ciphertext"), 0o600); err != nil {
		t.Fatal(err)
	}

	entries, err := NewFilesystemBackendSnapshot(root, 1<<20).WriteTo(context.Background(), io.Discard)
	if err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries = %#v, want one committed object", entries)
	}
	if got, want := []string{entries[0].Name}, []string{"attachments/plainpost/attachments/v1/ab/" + objectName}; !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
	if !validRestoreEntry(entries[0]) {
		t.Fatalf("filesystem backend entry %q is not accepted by restore validation", entries[0].Name)
	}
	if _, err := (FilesystemSnapshot{Root: root, MaxBytes: 1 << 20}).WriteTo(context.Background(), io.Discard); err == nil {
		t.Fatal("generic snapshot accepted backend staging directory")
	}
	if err := os.WriteFile(filepath.Join(objects, "invalid.blob"), []byte("unexpected"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFilesystemBackendSnapshot(root, 1<<20).WriteTo(context.Background(), io.Discard); err == nil {
		t.Fatal("backend snapshot accepted an unrecognized object filename")
	}
}

func TestFilesystemBackendSnapshotRejectsNonemptyOrSymlinkedStagingDirectory(t *testing.T) {
	t.Run("nonempty", func(t *testing.T) {
		root := snapshotTestRoot(t)
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		staging := filepath.Join(root, ".staging")
		if err := os.Mkdir(staging, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(staging, "sealed-object"), []byte("unexpected"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewFilesystemBackendSnapshot(root, 1<<20).WriteTo(context.Background(), io.Discard); err == nil {
			t.Fatal("nonempty staging directory accepted")
		}
	})

	t.Run("symlink", func(t *testing.T) {
		root := snapshotTestRoot(t)
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "target"), filepath.Join(root, ".staging")); err != nil {
			t.Fatal(err)
		}
		if _, err := NewFilesystemBackendSnapshot(root, 1<<20).WriteTo(context.Background(), io.Discard); err == nil {
			t.Fatal("staging symlink accepted")
		}
	})

	t.Run("changes-after-preflight", func(t *testing.T) {
		root := snapshotTestRoot(t)
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		staging := filepath.Join(root, ".staging")
		if err := os.Mkdir(staging, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "opaque-object"), []byte("ciphertext"), 0o600); err != nil {
			t.Fatal(err)
		}
		writer := &replaceOnFirstWrite{replace: func() error {
			return os.WriteFile(filepath.Join(staging, "late-object"), []byte("unexpected"), 0o600)
		}}
		if _, err := NewFilesystemBackendSnapshot(root, 1<<20).WriteTo(context.Background(), writer); err == nil {
			t.Fatal("staging mutation after preflight accepted")
		}
	})
}

func TestFilesystemBackendSnapshotRequiresExactObjectLayout(t *testing.T) {
	objectName := strings.Repeat("ab", 32) + ".blob"
	newRoot := func(t *testing.T) (string, string) {
		t.Helper()
		root := snapshotTestRoot(t)
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(root, ".staging"), 0o700); err != nil {
			t.Fatal(err)
		}
		objects := filepath.Join(root, "plainpost", "attachments", "v1", "ab")
		if err := os.MkdirAll(objects, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, directory := range []string{filepath.Join(root, "plainpost"), filepath.Join(root, "plainpost", "attachments"), filepath.Join(root, "plainpost", "attachments", "v1"), objects} {
			if err := os.Chmod(directory, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return root, filepath.Join(objects, objectName)
	}

	t.Run("shard must match object prefix", func(t *testing.T) {
		root, _ := newRoot(t)
		wrong := filepath.Join(root, "plainpost", "attachments", "v1", "cd")
		if err := os.Mkdir(wrong, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(wrong, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wrong, objectName), []byte("ciphertext"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewFilesystemBackendSnapshot(root, 1<<20).WriteTo(context.Background(), io.Discard); err == nil {
			t.Fatal("object in wrong shard accepted")
		}
	})

	t.Run("object name must be a regular file", func(t *testing.T) {
		root, payload := newRoot(t)
		if err := os.Mkdir(payload, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := NewFilesystemBackendSnapshot(root, 1<<20).WriteTo(context.Background(), io.Discard); err == nil {
			t.Fatal("object-name directory accepted")
		}
	})
}

func TestFilesystemBackendSnapshotRequiresStagingDirectory(t *testing.T) {
	root := snapshotTestRoot(t)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "opaque-object"), []byte("ciphertext"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFilesystemBackendSnapshot(root, 1<<20).WriteTo(context.Background(), io.Discard); err == nil {
		t.Fatal("backend snapshot accepted a root without its required staging directory")
	}
}

func TestFilesystemBackendSnapshotRejectsStagingDisappearanceDuringCapture(t *testing.T) {
	root := snapshotTestRoot(t)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(root, ".staging")
	if err := os.Mkdir(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "opaque-object"), []byte("ciphertext"), 0o600); err != nil {
		t.Fatal(err)
	}
	writer := &replaceOnFirstWrite{replace: func() error { return os.Remove(staging) }}
	if _, err := NewFilesystemBackendSnapshot(root, 1<<20).WriteTo(context.Background(), writer); err == nil {
		t.Fatal("backend snapshot accepted staging directory disappearance")
	}
}

func TestFilesystemSnapshotRejectsReplacementDuringRead(t *testing.T) {
	root := snapshotTestRoot(t)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "opaque-a")
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), 64*1024), 0o600); err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(root, "replacement")
	if err := os.WriteFile(replacement, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	writer := &replaceOnFirstWrite{replace: func() error { return os.Rename(replacement, path) }}
	if _, err := (FilesystemSnapshot{Root: root, MaxBytes: 1 << 20}).WriteTo(context.Background(), writer); err == nil {
		t.Fatal("replacement during read accepted")
	}
}

func TestFilesystemSnapshotWalksNestedOpaqueDirectoriesInOrder(t *testing.T) {
	root := snapshotTestRoot(t)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "opaque-dir")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "opaque-b"), []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "opaque-a"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	var payload bytes.Buffer
	entries, err := (FilesystemSnapshot{Root: root, MaxBytes: 1 << 20}).WriteTo(context.Background(), &payload)
	if err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if got, want := payload.String(), "ab"; got != want {
		t.Fatalf("payload = %q, want %q", got, want)
	}
	if got, want := []string{entries[0].Name, entries[1].Name}, []string{"attachments/opaque-a", "attachments/opaque-dir/opaque-b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
}

func TestFilesystemSnapshotAllowsZeroByteRegularAttachment(t *testing.T) {
	root := snapshotTestRoot(t)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "opaque-empty"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := (FilesystemSnapshot{Root: root, MaxBytes: 1}).WriteTo(context.Background(), io.Discard)
	if err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if len(entries) != 1 || entries[0].Size != 0 || entries[0].SHA256 == ([32]byte{}) {
		t.Fatalf("zero-byte entry = %#v", entries)
	}
}

func TestFilesystemSnapshotRequiresBoundAndPreflightsBeforeWriting(t *testing.T) {
	root := snapshotTestRoot(t)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "opaque-a"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (FilesystemSnapshot{Root: root}).WriteTo(context.Background(), io.Discard); err == nil {
		t.Fatal("snapshot accepted no maximum byte bound")
	}
	if _, err := (FilesystemSnapshot{Root: root, MaxBytes: 0}).WriteTo(context.Background(), io.Discard); err == nil {
		t.Fatal("snapshot accepted zero maximum byte bound")
	}
	writer := &countingWriter{}
	if _, err := (FilesystemSnapshot{Root: root, MaxBytes: 0}).WriteTo(context.Background(), writer); err == nil || writer.writes != 0 {
		t.Fatalf("unbounded snapshot wrote payload: err=%v writes=%d", err, writer.writes)
	}
}

func TestFilesystemSnapshotRejectsOverLimitDirectoryBeforePayloadWrite(t *testing.T) {
	withManifestEntryLimit(t, testManifestEntryLimit)
	root := snapshotTestRoot(t)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < maxManifestEntries; index++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("%04d", index)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writer := &countingWriter{}
	if _, err := (FilesystemSnapshot{Root: root, MaxBytes: uint64(maxManifestEntries)}).WriteTo(context.Background(), writer); err == nil || writer.writes != 0 {
		t.Fatalf("over-limit directory wrote payload: err=%v writes=%d", err, writer.writes)
	}
}

func TestFilesystemSnapshotRejectsMaxBytesBeforePayloadWrite(t *testing.T) {
	root := snapshotTestRoot(t)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "opaque-a"), []byte("xx"), 0o600); err != nil {
		t.Fatal(err)
	}
	writer := &countingWriter{}
	if _, err := (FilesystemSnapshot{Root: root, MaxBytes: 1}).WriteTo(context.Background(), writer); err == nil || writer.writes != 0 {
		t.Fatalf("max byte failure wrote payload: err=%v writes=%d", err, writer.writes)
	}
}

func TestFilesystemSnapshotWritesGloballyLexicalAttachmentNames(t *testing.T) {
	root := snapshotTestRoot(t)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "z"), []byte("nested"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a-z"), []byte("sibling"), 0o600); err != nil {
		t.Fatal(err)
	}
	var payload bytes.Buffer
	entries, err := (FilesystemSnapshot{Root: root, MaxBytes: 64}).WriteTo(context.Background(), &payload)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := []string{entries[0].Name, entries[1].Name}, []string{"attachments/a-z", "attachments/a/z"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("entry order = %v, want %v", got, want)
	}
	if got, want := payload.String(), "siblingnested"; got != want {
		t.Fatalf("payload = %q, want %q", got, want)
	}
}

func TestFilesystemSnapshotRejectsDirectoryMutationAfterPreflight(t *testing.T) {
	root := snapshotTestRoot(t)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "opaque-a"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	writer := &replaceOnFirstWrite{replace: func() error { return os.WriteFile(filepath.Join(root, "opaque-b"), []byte("b"), 0o600) }}
	if _, err := (FilesystemSnapshot{Root: root, MaxBytes: 16}).WriteTo(context.Background(), writer); err == nil {
		t.Fatal("snapshot accepted directory mutation after preflight")
	}
}

func TestFilesystemSnapshotRejectsNestedDirectoryMutationAfterPreflight(t *testing.T) {
	root := snapshotTestRoot(t)
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "opaque-a"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	writer := &replaceOnFirstWrite{replace: func() error { return os.WriteFile(filepath.Join(nested, "opaque-b"), []byte("b"), 0o600) }}
	if _, err := (FilesystemSnapshot{Root: root, MaxBytes: 16}).WriteTo(context.Background(), writer); err == nil {
		t.Fatal("snapshot accepted nested directory mutation")
	}
}

func TestFilesystemSnapshotRejectsDepthAndFullPayloadNameBeforeWrite(t *testing.T) {
	t.Run("depth", func(t *testing.T) {
		root := snapshotTestRoot(t)
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		current := root
		for index := 0; index <= maxSnapshotDepth; index++ {
			current = filepath.Join(current, "a")
			if err := os.Mkdir(current, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		writer := &countingWriter{}
		if _, err := (FilesystemSnapshot{Root: root, MaxBytes: 1}).WriteTo(context.Background(), writer); err == nil || writer.writes != 0 {
			t.Fatalf("depth err=%v writes=%d", err, writer.writes)
		}
	})
	t.Run("name", func(t *testing.T) {
		root := snapshotTestRoot(t)
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		current := root
		component := strings.Repeat("a", 240)
		for index := 0; index < 5; index++ {
			current = filepath.Join(current, component)
			if err := os.Mkdir(current, 0o700); err != nil {
				if errors.Is(err, syscall.ENAMETOOLONG) {
					t.Skip("host path ceiling prevents full-name boundary fixture")
				}
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(current, "x"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		writer := &countingWriter{}
		if _, err := (FilesystemSnapshot{Root: root, MaxBytes: 2}).WriteTo(context.Background(), writer); err == nil || writer.writes != 0 {
			t.Fatalf("name err=%v writes=%d", err, writer.writes)
		}
	})
}

func TestCoordinatorReturnsReceiptWhenPublicationIsUncertain(t *testing.T) {
	key := testKey()
	coordinator, err := NewCoordinator(CoordinatorDependencies{
		Quiescer: &recordingQuiescer{}, Dump: dumpFunc(func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, "database"); return err }),
		Attachments: snapshotFunc(func(context.Context, io.Writer) ([]Entry, error) { return nil, nil }), Activation: testActivation(t), Key: keyFunc(func(context.Context) ([32]byte, error) { return key, nil }),
		containerFactory: func(string, [32]byte, Manifest) (containerWriter, error) { return &uncertainContainer{}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := coordinator.Backup(context.Background(), PathDestination(filepath.Join(t.TempDir(), "backup.ppb")))
	if !errors.Is(err, ErrPublicationUncertain) {
		t.Fatalf("Backup error = %v", err)
	}
	if receipt.ContainerDigest == ([32]byte{}) || receipt.ManifestDigest == ([32]byte{}) {
		t.Fatalf("uncertain publication receipt = %#v", receipt)
	}
}

func TestCoordinatorRoundTripsZeroByteAttachment(t *testing.T) {
	key := testKey()
	coordinator, err := NewCoordinator(CoordinatorDependencies{Quiescer: &recordingQuiescer{}, Dump: dumpFunc(func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, "database"); return err }), Attachments: snapshotFunc(func(context.Context, io.Writer) ([]Entry, error) {
		return []Entry{entryFor("attachments/empty", "")}, nil
	}), Activation: testActivation(t), Key: keyFunc(func(context.Context) ([32]byte, error) { return key, nil })})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "backup.ppb")
	if _, err := coordinator.Backup(context.Background(), PathDestination(path)); err != nil {
		t.Fatal(err)
	}
	reader, manifest, err := Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if len(manifest.Entries) != 2 || manifest.Entries[0].Name != "attachments/empty" || manifest.Entries[0].Size != 0 {
		t.Fatalf("manifest = %#v", manifest.Entries)
	}
	if payload, err := io.ReadAll(reader); err != nil || string(payload) != "database" {
		t.Fatalf("payload = %q, %v", payload, err)
	}
}

func TestCoordinatorKeyFailureReleasesWithoutCaptureOrArtifact(t *testing.T) {
	quiescer := &recordingQuiescer{}
	dumpCalled := false
	coordinator, err := NewCoordinator(CoordinatorDependencies{Quiescer: quiescer, Dump: dumpFunc(func(context.Context, io.Writer) error { dumpCalled = true; return nil }), Attachments: snapshotFunc(func(context.Context, io.Writer) ([]Entry, error) { return nil, nil }), Activation: testActivation(t), Key: keyFunc(func(context.Context) ([32]byte, error) { return [32]byte{}, errors.New("key unavailable") })})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "backup.ppb")
	if _, err := coordinator.Backup(context.Background(), PathDestination(path)); err == nil || dumpCalled || quiescer.releases() != 1 {
		t.Fatalf("key failure result err=%v dump=%t releases=%d", err, dumpCalled, quiescer.releases())
	}
	assertNoBackupArtifacts(t, path)
}

func TestCoordinatorAttachmentPartialWriteAbortsWithoutArtifact(t *testing.T) {
	key := testKey()
	quiescer := &recordingQuiescer{}
	coordinator, err := NewCoordinator(CoordinatorDependencies{Quiescer: quiescer, Dump: dumpFunc(func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, "database"); return err }), Attachments: snapshotFunc(func(_ context.Context, w io.Writer) ([]Entry, error) {
		_, _ = io.WriteString(w, "attachment-plaintext")
		return nil, errors.New("attachment failed")
	}), Activation: testActivation(t), Key: keyFunc(func(context.Context) ([32]byte, error) { return key, nil })})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "backup.ppb")
	if _, err := coordinator.Backup(context.Background(), PathDestination(path)); err == nil || quiescer.releases() != 1 {
		t.Fatalf("attachment result err=%v releases=%d", err, quiescer.releases())
	}
	assertNoBackupArtifacts(t, path)
}

func TestCoordinatorEncryptedSinkENOSPCAbortsWithoutArtifact(t *testing.T) {
	key := testKey()
	quiescer := &recordingQuiescer{}
	coordinator, err := NewCoordinator(CoordinatorDependencies{Quiescer: quiescer, Dump: dumpFunc(func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, "database"); return err }), Attachments: snapshotFunc(func(context.Context, io.Writer) ([]Entry, error) { return nil, nil }), Activation: testActivation(t), Key: keyFunc(func(context.Context) ([32]byte, error) { return key, nil }), containerFactory: func(path string, key [32]byte, manifest Manifest) (containerWriter, error) {
		writer, err := NewWriter(path, key, manifest)
		if err != nil {
			return nil, err
		}
		return &enospcContainer{containerWriter: writer}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "backup.ppb")
	if _, err := coordinator.Backup(context.Background(), PathDestination(path)); !errors.Is(err, syscall.ENOSPC) || quiescer.releases() != 1 {
		t.Fatalf("ENOSPC result err=%v releases=%d", err, quiescer.releases())
	}
	assertNoBackupArtifacts(t, path)
}

func TestEntryWriterRejectsPartialDestinationWrite(t *testing.T) {
	entry := newEntryWriter(partialDestinationWriter{})
	if _, err := entry.Write([]byte("database")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("partial write error = %v, want io.ErrShortWrite", err)
	}
}

func entryFor(name, payload string) Entry {
	return Entry{Name: name, Size: uint64(len(payload)), Mode: 0o600, SHA256: sha256.Sum256([]byte(payload))}
}

func snapshotTestRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if strings.HasPrefix(root, "/var/") {
		// Darwin commonly presents /var as a symlink to /private/var. The live
		// owner correctly refuses that alias, so tests use its physical path.
		root = "/private" + root
	}
	return root
}

func testActivation(t *testing.T) ActivationIdentity {
	t.Helper()
	manifest := testManifest(t)
	return ActivationIdentity{AccountID: manifest.AccountID, NodeID: manifest.NodeID, TrustEpoch: manifest.TrustEpoch, TrustCommitDigest: manifest.TrustCommitDigest, NodeSchemaVersion: manifest.NodeSchemaVersion}
}

func mustManifestDigest(t *testing.T, manifest Manifest) [32]byte {
	t.Helper()
	digest, err := CanonicalManifestDigest(manifest)
	if err != nil {
		t.Fatalf("CanonicalManifestDigest: %v", err)
	}
	return digest
}

type recordingQuiescer struct {
	mu           sync.Mutex
	releaseCount int
}

type failingExternalReservationStore struct{ completeCalled bool }

func (*failingExternalReservationStore) ReserveBackup(context.Context, identity.AccountID) (ExternalCopyReservation, error) {
	return ExternalCopyReservation{}, errors.New("reservation failed")
}
func (store *failingExternalReservationStore) CompleteBackup(context.Context, identity.AccountID, ExternalCopyReservation, Receipt) error {
	store.completeCalled = true
	return nil
}

func (q *recordingQuiescer) Quiesce(context.Context) (func(), error) {
	return func() { q.mu.Lock(); defer q.mu.Unlock(); q.releaseCount++ }, nil
}
func (q *recordingQuiescer) releases() int { q.mu.Lock(); defer q.mu.Unlock(); return q.releaseCount }

type dumpFunc func(context.Context, io.Writer) error

func (f dumpFunc) Dump(ctx context.Context, writer io.Writer) error { return f(ctx, writer) }

type snapshotFunc func(context.Context, io.Writer) ([]Entry, error)

func (f snapshotFunc) WriteTo(ctx context.Context, writer io.Writer) ([]Entry, error) {
	return f(ctx, writer)
}

type keyFunc func(context.Context) ([32]byte, error)

func (f keyFunc) Key(ctx context.Context) ([32]byte, error) { return f(ctx) }

type partialDestinationWriter struct{}

func (partialDestinationWriter) Write(value []byte) (int, error) { return len(value) - 1, nil }

type countingWriter struct{ writes int }

func (writer *countingWriter) Write(value []byte) (int, error) {
	writer.writes++
	return len(value), nil
}

type uncertainContainer struct{ bytes.Buffer }

func (*uncertainContainer) Finalize([]Entry) error { return nil }
func (*uncertainContainer) Close() error           { return ErrPublicationUncertain }
func (*uncertainContainer) Abort()                 {}
func (*uncertainContainer) Digest() [32]byte       { return [32]byte{1} }

type enospcContainer struct{ containerWriter }

func (container *enospcContainer) Write([]byte) (int, error) { return 0, syscall.ENOSPC }

func assertNoBackupArtifacts(t *testing.T, destination string) {
	t.Helper()
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published artifact = %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(destination))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".plainpost-backup-") {
			t.Fatalf("staging artifact remains: %s", entry.Name())
		}
	}
}

type replaceOnFirstWrite struct {
	once    sync.Once
	replace func() error
}

func (writer *replaceOnFirstWrite) Write(value []byte) (int, error) {
	var err error
	writer.once.Do(func() { err = writer.replace() })
	return len(value), err
}
