//go:build linux

package erasefs

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestManagedBackupsPrivateMountOwner exercises the descriptor-relative owner
// on the actual Linux filesystem selected by the test runner. It deliberately
// does not require a privileged mount namespace, so CI can run it unprivileged.
func TestManagedBackupsPrivateMountOwner(t *testing.T) {
	root := os.Getenv("PLAINPOST_ERASEFS_PRIVATE_MOUNT")
	if root == "" {
		t.Skip("set PLAINPOST_ERASEFS_PRIVATE_MOUNT to a disposable private mount root")
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(root, &fs); err != nil {
		t.Fatal(err)
	}
	account := identity.AccountID(uuid.MustParse("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"))
	dir := filepath.Join(root, accountDirectory(account))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "backup-linux"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	owner, err := NewManagedBackups(BackupConfig{Root: root, PrivateMountRoot: root, RequirePrivateMount: true, UID: uint32(os.Geteuid()), GID: uint32(os.Getegid()), MaxNodes: 8, MaxBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	if operator, err := owner.PurgeManaged(context.Background(), account); err != nil || operator {
		t.Fatalf("purge = %v, %v", operator, err)
	}
}
