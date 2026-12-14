//go:build linux

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"golang.org/x/sys/unix"
)

// TestOpenNodeAttachmentBackendNestedUnraidMounts is the compose.unraid.yml
// layout: the data directory is a bind mount and the attachment directory is
// a second bind mount inside it. The Node must start its attachment backend.
func TestOpenNodeAttachmentBackendNestedUnraidMounts(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("resolve test root")
	}
	dataDir := filepath.Join(base, "plainpost")
	attachments := filepath.Join(dataDir, "attachments")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal("create data mount point")
	}
	for _, path := range []string{dataDir, attachments} {
		if path == attachments {
			if err := os.Mkdir(attachments, 0o700); err != nil {
				t.Fatal("create attachment mount point")
			}
		}
		if err := unix.Mount("tmpfs", path, "tmpfs", 0, "size=1m,mode=0700"); err != nil {
			if os.Getenv("PLAINPOST_REQUIRE_PRIVILEGED_FILESYSTEM") == "1" {
				t.Fatalf("required privileged filesystem mount is unavailable: %v", err)
			}
			t.Skip("privileged filesystem mount is unavailable")
		}
		mounted := path
		t.Cleanup(func() { _ = unix.Unmount(mounted, unix.MNT_DETACH) })
	}
	backend, err := openNodeAttachmentBackend(context.Background(), config.Config{
		AttachmentStorage:   "filesystem",
		AttachmentDirectory: attachments,
		DataDir:             dataDir,
	}, attachment.InstallationNamespace)
	if err != nil {
		t.Fatalf("open attachment backend on nested mounts: %v", err)
	}
	if err := backend.close.Close(); err != nil {
		t.Fatalf("close attachment backend: %v", err)
	}
}
