package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type obligationManaged struct{ recoveryManagedData }

func (*obligationManaged) EraseStatus(context.Context) (lifecycle.EraseStatus, error) {
	return lifecycle.EraseStatus{Phase: lifecycle.ErasePhaseReceiptWritten, OperatorActionRequired: true, RecoveryRequired: true}, nil
}

// A Node account's interrupted erase finishes at the next start from the
// Node's own deletion record, after its database is gone.
func TestExternalErasureRecoveryOfANodeAccountUsesItsOwnDeletionRecord(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	for _, name := range []string{"cleanup-checkpoint", "erase-recovery", "receipts"} {
		if err := os.Mkdir(filepath.Join(dataDir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	keyPath := filepath.Join(dataDir, "backup-key")
	if err := os.WriteFile(keyPath, bytes.Repeat([]byte{5}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Production: true, DataDir: dataDir, BackupKeyFile: keyPath}
	capability := lifecycle.Capability{TargetHandle: [32]byte{8}, Credential: [32]byte{9}, Generation: 1}
	local, err := openLocalCleanupAuthority(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.RequestErase(ctx, capability); err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	copy(key[:], bytes.Repeat([]byte{5}, 32))
	checkpoint, err := lifecycle.NewFileCheckpointJournal(filepath.Join(dataDir, "cleanup-checkpoint", "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	// The erase purged local data, then stopped on an external backup copy.
	gate, err := lifecycle.NewRestoreGate(checkpoint, &obligationManaged{recoveryManagedData{digest: [32]byte{6}}}, local)
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.CheckBeforeReady(ctx, capability); !errors.Is(err, lifecycle.ErrErasurePending) {
		t.Fatalf("seed = %v", err)
	}
	_ = checkpoint.Close()
	recoveryKey, err := keyForExternalRecovery(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := secrets.NewFileErasureRecoveryStore(filepath.Join(dataDir, "erase-recovery", "active.state"), key)
	if err != nil {
		t.Fatal(err)
	}
	account := identity.AccountID([16]byte{3})
	if err := recovery.Save(ctx, secrets.ErasureRecovery{AccountID: account, TargetHandle: capability.TargetHandle, Credential: capability.Credential, Generation: capability.Generation}); err != nil {
		t.Fatal(err)
	}
	_ = recovery.Close()
	obligations, err := backup.NewFileExternalCopyObligations(filepath.Join(dataDir, "receipts", "external-copies.state"), recoveryKey)
	if err != nil {
		t.Fatal(err)
	}
	receipt := backup.Receipt{ContainerDigest: [32]byte{10}, ManifestDigest: [32]byte{11}}
	if err := obligations.RecordBackup(ctx, account, receipt); err != nil {
		t.Fatal(err)
	}
	if err := obligations.AttestDeleted(ctx, account, receipt, 1); err != nil {
		t.Fatal(err)
	}
	_ = obligations.Close()

	handled, err := recoverExternalErasureBeforeInitialize(ctx, cfg)
	if !handled || err != nil {
		t.Fatalf("recovery = %t, %v", handled, err)
	}
	directive, found, err := local.Check(ctx, capability)
	if err != nil || !found || directive.Status != lifecycle.StatusErased {
		t.Fatalf("local directive = %+v %t %v", directive, found, err)
	}
}
