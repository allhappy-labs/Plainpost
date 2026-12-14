package erasefs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestManagedBackupsPurgesOnlyExactAccountManagedEntries(t *testing.T) {
	root := physicalTempDir(t)
	account := identity.AccountID(uuid.MustParse("11111111-1111-1111-1111-111111111111"))
	other := identity.AccountID(uuid.MustParse("22222222-2222-2222-2222-222222222222"))
	accountDir := testAccountDirectory(account)
	if err := os.Mkdir(filepath.Join(root, accountDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, testAccountDirectory(other)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "unrelated"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, accountDir, "backup-one"), []byte("encrypted"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, accountDir, ".staging-one"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, testAccountDirectory(other), "backup-other"), []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	owner, err := NewManagedBackups(BackupConfig{Root: root, UID: uint32(os.Geteuid()), GID: uint32(os.Getegid()), MaxNodes: 32, MaxBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	operator, err := owner.PurgeManaged(context.Background(), account)
	if err != nil || operator {
		t.Fatalf("purge = %v, %v", operator, err)
	}
	if _, err := os.Stat(filepath.Join(root, accountDir)); !os.IsNotExist(err) {
		t.Fatalf("target account root remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, testAccountDirectory(other), "backup-other")); err != nil {
		t.Fatalf("other account changed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "unrelated")); err != nil {
		t.Fatalf("unrelated sibling changed: %v", err)
	}
}

func TestManagedBackupsPurgesRestoreResourcesWhenAccountBackupIsMissing(t *testing.T) {
	root := physicalTempDir(t)
	account := identity.AccountID(uuid.MustParse("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"))
	called := false
	owner, err := NewManagedBackups(BackupConfig{
		Root: root, UID: uint32(os.Geteuid()), GID: uint32(os.Getegid()),
		ManagedResources: func(context.Context, identity.AccountID) error { called = true; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.PurgeManaged(context.Background(), account); err != nil {
		t.Fatalf("purge = %v", err)
	}
	if !called {
		t.Fatal("managed restore resources were not purged when account backups were already absent")
	}
}

func TestManagedBackupsRejectsUnsafeManagedTree(t *testing.T) {
	root := physicalTempDir(t)
	account := identity.AccountID(uuid.MustParse("33333333-3333-3333-3333-333333333333"))
	dir := filepath.Join(root, testAccountDirectory(account))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "outside"), filepath.Join(dir, "backup-link")); err != nil {
		t.Fatal(err)
	}
	owner, err := NewManagedBackups(BackupConfig{Root: root, UID: uint32(os.Geteuid()), GID: uint32(os.Getegid()), MaxNodes: 32, MaxBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.PurgeManaged(context.Background(), account); err == nil {
		t.Fatal("unsafe tree was accepted")
	}
	if _, err := os.Lstat(filepath.Join(dir, "backup-link")); err != nil {
		t.Fatalf("unsafe entry was deleted: %v", err)
	}
}

func TestManagedBackupsRefusesSafeEntryAddedAfterPreflight(t *testing.T) {
	root := physicalTempDir(t)
	account := identity.AccountID(uuid.MustParse("44444444-4444-4444-4444-444444444444"))
	dir := filepath.Join(root, testAccountDirectory(account))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "backup-planned"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	owner, err := NewManagedBackups(BackupConfig{Root: root, UID: uint32(os.Geteuid()), GID: uint32(os.Getegid()), MaxNodes: 32, MaxBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	owner.afterPlan = func() error { return os.WriteFile(filepath.Join(dir, "backup-added"), []byte("x"), 0o600) }
	if _, err := owner.PurgeManaged(context.Background(), account); err == nil {
		t.Fatal("purge accepted an entry added after preflight")
	}
	if _, err := os.Stat(filepath.Join(dir, "backup-added")); err != nil {
		t.Fatalf("unplanned entry was deleted: %v", err)
	}
}

func TestManagedBackupsRepairsDirectoryDurabilityAcrossRetry(t *testing.T) {
	root := physicalTempDir(t)
	account := identity.AccountID(uuid.MustParse("55555555-5555-5555-5555-555555555555"))
	dir := filepath.Join(root, testAccountDirectory(account))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "backup-one"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	owner, err := NewManagedBackups(BackupConfig{Root: root, UID: uint32(os.Geteuid()), GID: uint32(os.Getegid()), MaxNodes: 32, MaxBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	owner.fsync = func(fd int) error {
		calls++
		if calls <= 2 {
			return errors.New("injected fsync failure")
		}
		return nil
	}
	if _, err := owner.PurgeManaged(context.Background(), account); err == nil {
		t.Fatal("first partial purge unexpectedly succeeded")
	}
	if _, err := owner.PurgeManaged(context.Background(), account); err == nil {
		t.Fatal("post-root-unlink retry unexpectedly succeeded")
	}
	if _, err := owner.PurgeManaged(context.Background(), account); err != nil {
		t.Fatalf("durability repair retry: %v", err)
	}
	if calls < 3 {
		t.Fatalf("root durability was not retried: %d fsync calls", calls)
	}
	if _, err := os.Stat(filepath.Join(root, "unrelated")); !os.IsNotExist(err) {
		t.Fatalf("unexpected sibling state: %v", err)
	}
}

func TestManagedBackupsCancellationAfterDurableEntryResumes(t *testing.T) {
	root := physicalTempDir(t)
	account := identity.AccountID(uuid.MustParse("66666666-6666-6666-6666-666666666666"))
	dir := filepath.Join(root, testAccountDirectory(account))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "backup-a"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "backup-b"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	owner, err := NewManagedBackups(BackupConfig{Root: root, UID: uint32(os.Geteuid()), GID: uint32(os.Getegid()), MaxNodes: 32, MaxBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	owner.afterUnlink = cancel
	if _, err := owner.PurgeManaged(ctx, account); err == nil {
		t.Fatal("cancelled purge unexpectedly succeeded")
	}
	owner.afterUnlink = nil
	if _, err := owner.PurgeManaged(context.Background(), account); err != nil {
		t.Fatalf("resume: %v", err)
	}
}

func TestManagedBackupsRefusesMutationAfterVerification(t *testing.T) {
	root := physicalTempDir(t)
	account := identity.AccountID(uuid.MustParse("77777777-7777-7777-7777-777777777777"))
	dir := filepath.Join(root, testAccountDirectory(account))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "backup-planned"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	owner, err := NewManagedBackups(BackupConfig{Root: root, UID: uint32(os.Geteuid()), GID: uint32(os.Getegid()), MaxNodes: 32, MaxBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	owner.afterVerify = func() error { return os.WriteFile(filepath.Join(dir, "backup-unplanned"), []byte("x"), 0o600) }
	if _, err := owner.PurgeManaged(context.Background(), account); err == nil {
		t.Fatal("post-verify mutation was accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, "backup-unplanned")); err != nil {
		t.Fatalf("unplanned data was removed: %v", err)
	}
}

func TestManagedBackupsRefusesBoundsAndUnsafeEntriesBeforeDeletion(t *testing.T) {
	account := identity.AccountID(uuid.MustParse("88888888-8888-8888-8888-888888888888"))
	for _, test := range []struct {
		name   string
		setup  func(dir string) error
		config BackupConfig
	}{
		{"nodes", func(d string) error {
			if err := os.WriteFile(filepath.Join(d, "backup-a"), []byte("x"), 0o600); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(d, "backup-b"), []byte("x"), 0o600)
		}, BackupConfig{MaxNodes: 2, MaxBytes: 64}},
		{"bytes", func(d string) error { return os.WriteFile(filepath.Join(d, "backup-a"), []byte("too large"), 0o600) }, BackupConfig{MaxNodes: 8, MaxBytes: 1}},
		{"hardlink", func(d string) error {
			if err := os.WriteFile(filepath.Join(d, "backup-a"), []byte("x"), 0o600); err != nil {
				return err
			}
			return os.Link(filepath.Join(d, "backup-a"), filepath.Join(d, "backup-b"))
		}, BackupConfig{MaxNodes: 8, MaxBytes: 64}},
		{"world-readable", func(d string) error { return os.WriteFile(filepath.Join(d, "backup-a"), []byte("x"), 0o644) }, BackupConfig{MaxNodes: 8, MaxBytes: 64}},
		{"fifo", func(d string) error { return unix.Mkfifo(filepath.Join(d, "backup-fifo"), 0o600) }, BackupConfig{MaxNodes: 8, MaxBytes: 64}},
		{"depth", func(d string) error {
			current := filepath.Join(d, ".staging-root")
			if err := os.Mkdir(current, 0o700); err != nil {
				return err
			}
			for i := 0; i <= maxDepth; i++ {
				current = filepath.Join(current, "nested")
				if err := os.Mkdir(current, 0o700); err != nil {
					return err
				}
			}
			return nil
		}, BackupConfig{MaxNodes: 128, MaxBytes: 64}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := physicalTempDir(t)
			dir := filepath.Join(root, testAccountDirectory(account))
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := test.setup(dir); err != nil {
				t.Fatal(err)
			}
			test.config.Root = root
			test.config.UID = uint32(os.Geteuid())
			test.config.GID = uint32(os.Getegid())
			owner, err := NewManagedBackups(test.config)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := owner.PurgeManaged(context.Background(), account); err == nil {
				t.Fatal("unsafe tree accepted")
			}
			if _, err := os.Stat(dir); err != nil {
				t.Fatalf("tree changed: %v", err)
			}
		})
	}
}

func TestManagedBackupsRequirePrivateMountRejectsOrdinaryDirectory(t *testing.T) {
	root := physicalTempDir(t)
	if _, err := NewManagedBackups(BackupConfig{Root: root, PrivateMountRoot: root, RequirePrivateMount: true, UID: uint32(os.Geteuid()), GID: uint32(os.Getegid())}); err == nil {
		t.Fatal("ordinary directory accepted as private mount")
	}
}

func TestOpenExactDirectoryAcceptsFilesystemRoot(t *testing.T) {
	fd, identity, err := openExactDirectory("/")
	if err != nil {
		t.Fatalf("open root: %v", err)
	}
	defer unix.Close(fd)
	if identity.mode&unix.S_IFMT != unix.S_IFDIR {
		t.Fatal("root is not a directory")
	}
}

func TestReceiptWriterPublishesStablePrivateBytesAndRejectsReplacement(t *testing.T) {
	parent := physicalTempDir(t)
	writer, err := NewReceiptWriter(ReceiptConfig{Parent: parent, Name: "erase.receipt", UID: uint32(os.Geteuid()), GID: uint32(os.Getegid())})
	if err != nil {
		t.Fatal(err)
	}
	receipt := lifecycle.EraseReceipt{Version: 1, TargetHandle: sha256.Sum256([]byte("target")), Generation: 7, ResultDigest: sha256.Sum256([]byte("result")), OperatorActionRequired: true}
	if err := writer.Write(context.Background(), receipt); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(filepath.Join(parent, "erase.receipt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Write(context.Background(), receipt); err != nil {
		t.Fatalf("idempotent write: %v", err)
	}
	second, err := os.ReadFile(filepath.Join(parent, "erase.receipt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatal("receipt bytes changed on replay")
	}
	if len(first) != receiptSize {
		t.Fatalf("receipt bytes = %d", len(first))
	}
	info, err := os.Stat(filepath.Join(parent, "erase.receipt"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("receipt mode = %o", info.Mode().Perm())
	}
	changed := receipt
	changed.Generation++
	if err := writer.Write(context.Background(), changed); err == nil {
		t.Fatal("different receipt replaced the durable receipt")
	}
}

func TestReceiptWriterReplayCleansDurableTemporary(t *testing.T) {
	parent := physicalTempDir(t)
	writer, err := NewReceiptWriter(ReceiptConfig{Parent: parent, Name: "erase.receipt", UID: uint32(os.Geteuid()), GID: uint32(os.Getegid())})
	if err != nil {
		t.Fatal(err)
	}
	receipt := lifecycle.EraseReceipt{Version: 1, TargetHandle: sha256.Sum256([]byte("target")), Generation: 7, ResultDigest: sha256.Sum256([]byte("result"))}
	if err := writer.Write(context.Background(), receipt); err != nil {
		t.Fatal(err)
	}
	bytes, err := encodeReceipt(receipt)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(bytes)
	temporary := filepath.Join(parent, ".erase.receipt."+hex.EncodeToString(digest[:])+".tmp")
	if err := os.WriteFile(temporary, bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writer.Write(context.Background(), receipt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(temporary); !os.IsNotExist(err) {
		t.Fatalf("replay left temporary: %v", err)
	}
}

func testAccountDirectory(account identity.AccountID) string {
	digest := sha256.Sum256([]byte(account.String()))
	return "account-" + hex.EncodeToString(digest[:16])
}

func physicalTempDir(t *testing.T) string {
	t.Helper()
	value, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(value, 0o700); err != nil {
		t.Fatal(err)
	}
	return value
}
