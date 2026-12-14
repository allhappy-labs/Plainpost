//go:build linux

package attachment

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestFilesystemPrepareMountedRootOwnership is used only by the release
// image's disposable probe. Keeping preparation in this source-bound test
// binary avoids introducing a mutable helper image into the release gate.
func TestFilesystemPrepareMountedRootOwnership(t *testing.T) {
	root := os.Getenv("TEST_ATTACHMENT_FILESYSTEM_ROOT")
	if root == "" || os.Getenv("PLAINPOST_PREPARE_ATTACHMENT_FILESYSTEM_ROOT") != "65532:65532" {
		t.Skip("attachment probe ownership preparation is not enabled")
	}
	if err := os.Chown(root, 65532, 65532); err != nil {
		t.Fatalf("chown attachment probe root: %v", err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatalf("chmod attachment probe root: %v", err)
	}
}

// TestFilesystemConfiguredFinalRootMount pins the only permitted mount
// transition: an existing final configured root. A nested configuration below
// that mount still has a mount transition in an intermediate component and
// must fail closed.
func TestFilesystemConfiguredFinalRootMount(t *testing.T) {
	root := os.Getenv("TEST_ATTACHMENT_FILESYSTEM_ROOT")
	if root == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_ATTACHMENT_FILESYSTEM") == "1" {
			t.Fatal("TEST_ATTACHMENT_FILESYSTEM_ROOT is required for the Linux attachment filesystem owner")
		}
		t.Skip("TEST_ATTACHMENT_FILESYSTEM_ROOT is not configured")
	}
	store, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("open configured final mounted root")
	}
	if err := store.Close(); err != nil {
		t.Fatal("close configured final tmpfs root")
	}
	nested, err := os.MkdirTemp(root, "mounted-child-")
	if err != nil {
		t.Fatal("create nested configured root")
	}
	t.Cleanup(func() { _ = os.Remove(nested) })
	if _, err := newFilesystemBlobStore(nested); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("nested root below mounted parent = %v, want corrupt", err)
	}
}

func TestFilesystemRelativeRootMountedDataChild(t *testing.T) {
	root := os.Getenv("TEST_ATTACHMENT_FILESYSTEM_ROOT")
	if root == "" {
		t.Skip("TEST_ATTACHMENT_FILESYSTEM_ROOT is not configured")
	}
	relative := "restore-stages/restore-0123456789abcdef0123456789abcdef"
	child := filepath.Join(root, "restore-stages", "restore-0123456789abcdef0123456789abcdef")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal("create restored attachment child")
	}
	store, err := newFilesystemBlobStoreRelative(root, relative)
	if err != nil {
		t.Fatalf("open restored attachment child below mounted data root: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close restored attachment child: %v", err)
	}
}

func TestFilesystemRelativeRootRejectsNestedDeviceCrossing(t *testing.T) {
	root := os.Getenv("TEST_ATTACHMENT_FILESYSTEM_ROOT")
	if root == "" {
		if os.Getenv("PLAINPOST_REQUIRE_PRIVILEGED_FILESYSTEM") == "1" {
			// Task 6 owns the privileged mount capability but intentionally does
			// not provide an external root. A disposable local root keeps this
			// test self-contained while the required flag still makes mount
			// failure a hard error.
			root = testFilesystemRoot(t)
		} else {
			t.Skip("TEST_ATTACHMENT_FILESYSTEM_ROOT is not configured")
		}
	}
	child := filepath.Join(root, "restore-stages")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal("create restored stage parent")
	}
	if err := unix.Mount("tmpfs", child, "tmpfs", 0, "size=1m,mode=0700"); err != nil {
		if os.Getenv("PLAINPOST_REQUIRE_PRIVILEGED_FILESYSTEM") == "1" {
			t.Fatalf("required nested filesystem mount is unavailable: %v", err)
		}
		t.Skip("nested filesystem mount is unavailable")
	}
	t.Cleanup(func() { _ = unix.Unmount(child, unix.MNT_DETACH) })
	if _, err := newFilesystemBlobStoreRelative(root, "restore-stages/restore-0123456789abcdef0123456789abcdef"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("nested device crossing = %v, want corrupt", err)
	}
}

// TestFilesystemAccountPurgeRestartLiveMount is the public account-erasure
// owner on a caller-provided disposable Linux mount. It proves that a mounted
// private attachment root retains descriptor safety while PurgeAccount remains
// exact, restart-safe, and account-bound.
func TestFilesystemAccountPurgeRestartLiveMount(t *testing.T) {
	root := os.Getenv("TEST_ATTACHMENT_FILESYSTEM_ROOT")
	if root == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_ATTACHMENT_FILESYSTEM") == "1" {
			t.Fatal("TEST_ATTACHMENT_FILESYSTEM_ROOT is required for the Linux attachment filesystem owner")
		}
		t.Skip("TEST_ATTACHMENT_FILESYSTEM_ROOT is not configured")
	}
	assertFilesystemAccountPurgeRestartIsAccountBound(t, root)
}

func TestFilesystemRejectsMountOrDeviceCrossing(t *testing.T) {
	required := os.Getenv("PLAINPOST_REQUIRE_PRIVILEGED_FILESYSTEM") == "1"
	root := testFilesystemRoot(t)
	store, err := newFilesystemBlobStore(root)
	if err != nil {
		t.Fatal("construct privileged filesystem store")
	}
	defer store.Close()
	objects := filepath.Join(root, filesystemObjectRootComponents[0])
	if err := unix.Mount("tmpfs", objects, "tmpfs", 0, "size=1m,mode=0700"); err != nil {
		if required {
			t.Fatal("required privileged filesystem mount is unavailable")
		}
		t.Skip("privileged filesystem mount is unavailable")
	}
	t.Cleanup(func() { _ = unix.Unmount(objects, unix.MNT_DETACH) })
	object, err := newStoredObject(testBlobKey(244), "", 1)
	if err != nil {
		t.Fatal("construct mounted-device test object")
	}
	if _, err := store.Check(context.Background(), object); !errors.Is(err, ErrConflict) {
		t.Fatal("filesystem accepted a mounted device crossing")
	}
}

// TestFilesystemBeneathDataRootNestedMounts reproduces the deployed layouts:
// the Node data directory is a bind mount, and the attachment root below it
// is either a plain directory (compose.yml) or its own nested bind mount
// (compose.unraid.yml). An absolute open crosses the data mount in an
// intermediate component and must keep failing closed; the data-root-relative
// open admits only the final configured attachment mount.
func TestFilesystemBeneathDataRootNestedMounts(t *testing.T) {
	required := os.Getenv("PLAINPOST_REQUIRE_PRIVILEGED_FILESYSTEM") == "1"
	data := filepath.Join(testFilesystemRoot(t), "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal("create data mount point")
	}
	mountTmpfs := func(path string) bool {
		if err := unix.Mount("tmpfs", path, "tmpfs", 0, "size=1m,mode=0700"); err != nil {
			if required {
				t.Fatalf("required privileged filesystem mount is unavailable: %v", err)
			}
			return false
		}
		t.Cleanup(func() { _ = unix.Unmount(path, unix.MNT_DETACH) })
		return true
	}
	if !mountTmpfs(data) {
		t.Skip("privileged filesystem mount is unavailable")
	}
	plain := filepath.Join(data, "attachments")
	if err := os.Mkdir(plain, 0o700); err != nil {
		t.Fatal("create plain attachment root")
	}
	mounted := filepath.Join(data, "mounted-attachments")
	if err := os.Mkdir(mounted, 0o700); err != nil || !mountTmpfs(mounted) {
		t.Fatal("create nested attachment mount")
	}

	for _, relative := range []string{"attachments", "mounted-attachments"} {
		if _, err := newFilesystemBlobStore(filepath.Join(data, relative)); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("absolute %s below mounted data root = %v, want corrupt", relative, err)
		}
		store, err := newFilesystemBlobStoreBeneathDataRoot(data, relative)
		if err != nil {
			t.Fatalf("open %s beneath mounted data root: %v", relative, err)
		}
		object := commitManagedCiphertext(t, store, testBlobKey(250))
		if _, err := store.Check(context.Background(), object); err != nil {
			t.Fatalf("check %s object: %v", relative, err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("close %s: %v", relative, err)
		}
	}

	// Only the final configured component may be a mount: an intermediate
	// mount below the data root still fails closed.
	if err := os.MkdirAll(filepath.Join(mounted, "inner"), 0o700); err != nil {
		t.Fatal("create child below nested mount")
	}
	if _, err := newFilesystemBlobStoreBeneathDataRoot(data, "mounted-attachments/inner"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("intermediate mount beneath data root = %v, want corrupt", err)
	}
	// Restored stages keep the strict rule: no mount at any relative component.
	if _, err := newFilesystemBlobStoreRelative(data, "mounted-attachments"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("restored stage on a nested mount = %v, want corrupt", err)
	}
}
