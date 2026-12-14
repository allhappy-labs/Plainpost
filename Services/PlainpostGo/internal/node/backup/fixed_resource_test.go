//go:build darwin || linux

package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPurgeExactAttachmentRootRemovesOnlyItsContents(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "nested", "owned"), []byte("owned"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PurgeExactAttachmentRoot(context.Background(), root); err != nil {
		t.Fatalf("PurgeExactAttachmentRoot() = %v", err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("root removed: %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("root contents = %v/%v", entries, err)
	}
}

func TestPurgeExactAttachmentRootPreservesSecureFilesystemBackendStaging(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, filesystemBackendTransientDirectory), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := PurgeExactAttachmentRoot(context.Background(), root); err != nil {
		t.Fatalf("PurgeExactAttachmentRoot() = %v", err)
	}
	if err := VerifyExactAttachmentRootEmpty(context.Background(), root); err != nil {
		t.Fatalf("VerifyExactAttachmentRootEmpty() = %v", err)
	}
}

func TestPurgeExactAttachmentRootRejectsInsecureFilesystemBackendStaging(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(root, filesystemBackendTransientDirectory)
	if err := os.Mkdir(staging, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := PurgeExactAttachmentRoot(context.Background(), root); err == nil {
		t.Fatal("insecure staging directory accepted")
	}
}

func TestPurgeExactAttachmentRootRejectsStagingReplacementAfterRead(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, filesystemBackendTransientDirectory), 0o700); err != nil {
		t.Fatal(err)
	}
	oldHook := restoreTreeAfterTransientRead
	t.Cleanup(func() { restoreTreeAfterTransientRead = oldHook })
	restoreTreeAfterTransientRead = func(directory int, name string) {
		if err := unix.Renameat(directory, name, directory, name+"-replaced"); err != nil {
			t.Fatalf("replace staging: %v", err)
		}
		if err := unix.Mkdirat(directory, name, 0o700); err != nil {
			t.Fatalf("recreate staging: %v", err)
		}
	}
	if err := PurgeExactAttachmentRoot(context.Background(), root); err == nil {
		t.Fatal("staging replacement accepted")
	}
}

func TestPurgeExactAttachmentRootRejectsSymlink(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(parent, "target"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := PurgeExactAttachmentRoot(context.Background(), root); err == nil {
		t.Fatal("symlinked entry accepted")
	}
}

func TestPurgeExactAttachmentRootResumesAfterRecursiveDeleteFailure(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "two"} {
		if err := os.WriteFile(filepath.Join(root, "nested", name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldUnlink := restoreTreeUnlinkat
	t.Cleanup(func() { restoreTreeUnlinkat = oldUnlink })
	failed := false
	restoreTreeUnlinkat = func(fd int, name string, flags int) error {
		if !failed && name == "two" && flags == 0 {
			failed = true
			return errors.New("simulated recursive purge crash")
		}
		return oldUnlink(fd, name, flags)
	}
	if err := PurgeExactAttachmentRoot(context.Background(), root); err == nil {
		t.Fatal("recursive purge survived injected delete failure")
	}
	restoreTreeUnlinkat = oldUnlink
	if err := PurgeExactAttachmentRoot(context.Background(), root); err != nil {
		t.Fatalf("recursive purge retry = %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("root contents after retry = %v/%v", entries, err)
	}
}
