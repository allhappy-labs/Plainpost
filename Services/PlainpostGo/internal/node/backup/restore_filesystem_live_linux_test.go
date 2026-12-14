//go:build linux

package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
)

// TestFilesystemRestoreLiveMount is a conditional owner for a real mounted
// Linux filesystem. Set TEST_RESTORE_FILESYSTEM_ROOT to an existing 0700,
// current-user directory on a disposable tmpfs/mount. Set
// PLAINPOST_REQUIRE_LIVE_RESTORE_FILESYSTEM=1 to turn an absent root into a
// precise failure; otherwise this owner skips cleanly.
func TestFilesystemRestoreLiveMount(t *testing.T) {
	root := os.Getenv("TEST_RESTORE_FILESYSTEM_ROOT")
	if root == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_RESTORE_FILESYSTEM") == "1" {
			t.Fatal("TEST_RESTORE_FILESYSTEM_ROOT is required for the Linux restore filesystem owner")
		}
		t.Skip("TEST_RESTORE_FILESYSTEM_ROOT is not configured")
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: root, MaxBytes: 1 << 20, VerifyDatabase: func(context.Context, string, SchemaAuthority) error { return nil }, CleanupDatabase: func(context.Context, string) error { return nil }})
	if err != nil {
		t.Fatalf("open mounted restore parent: %v", err)
	}
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("mounted restore payload")
	entry := Entry{Name: "attachments/mounted/payload", Size: uint64(len(value)), Mode: 0o600, SHA256: sha256.Sum256(value)}
	if err := stage.Write(context.Background(), entry, bytes.NewReader(value)); err != nil {
		t.Fatal(err)
	}
	digest, err := stage.Seal(context.Background())
	if err != nil || digest == [32]byte{} {
		t.Fatalf("seal mounted stage: %x, %v", digest, err)
	}
	record := RestoreRecord{Version: 1, ContainerDigest: [32]byte{1}, ManifestDigest: [32]byte{2}, AttachmentTreeDigest: digest, DatabaseStage: "restore_0123456789abcdef0123456789abcdef", AttachmentStage: plan.Attachments, Old: ActiveReferences{Database: "old-db", Attachments: "old-files"}, Phase: RestorePhasePrepared}
	if err := stages.Verify(context.Background(), record, restoreFilesystemAuthority()); err != nil {
		t.Fatal(err)
	}
	if err := stages.Cleanup(context.Background(), record); err != nil {
		t.Fatalf("filesystem cleanup = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, plan.Attachments)); !os.IsNotExist(err) {
		t.Fatalf("filesystem cleanup retained mounted stage: %v", err)
	}
	if err := stages.Close(); err != nil {
		t.Fatalf("close mounted stages = %v", err)
	}
}
