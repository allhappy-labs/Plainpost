package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// externalErasureManager is the cleanup-only phase owner used after the Node
// database has already been purged. It deliberately exposes no data purge
// capability; only the deletion authority's acknowledgement may advance this
// phase.
type externalErasureManager struct {
	recovery        *secrets.FileErasureRecoveryStore
	externalCopies  *backup.FileExternalCopyObligations
	account         identity.AccountID
	finalizeManaged func(context.Context) error
}

func (manager externalErasureManager) Stop(ctx context.Context) error {
	if ctx == nil {
		return lifecycle.ErrUnavailable
	}
	return ctx.Err()
}

func (manager externalErasureManager) EraseStatus(ctx context.Context) (lifecycle.EraseStatus, error) {
	if ctx == nil || ctx.Err() != nil || manager.externalCopies == nil || manager.account.IsZero() {
		return lifecycle.EraseStatus{RecoveryRequired: true}, lifecycle.ErrUnavailable
	}
	status, err := manager.externalCopies.Status(ctx, manager.account)
	if err != nil {
		return lifecycle.EraseStatus{RecoveryRequired: true}, lifecycle.ErrUnavailable
	}
	blocking := status != backup.ExternalCopyNone
	return lifecycle.EraseStatus{Phase: lifecycle.ErasePhaseReceiptWritten, OperatorActionRequired: blocking, RecoveryRequired: blocking}, nil
}

func (manager externalErasureManager) AcknowledgeCleanup(ctx context.Context, outer [32]byte) error {
	if outer == [32]byte{} {
		return lifecycle.ErrConflict
	}
	status, err := manager.EraseStatus(ctx)
	if err != nil {
		return err
	}
	if status.OperatorActionRequired {
		return lifecycle.ErrErasurePending
	}
	return nil
}

func (manager externalErasureManager) FinalizeAcknowledged(ctx context.Context) error {
	if manager.finalizeManaged != nil {
		if err := manager.finalizeManaged(ctx); err != nil {
			return err
		}
	}
	if manager.recovery == nil {
		return lifecycle.ErrUnavailable
	}
	return manager.recovery.Clear(ctx)
}

func finalizeExternalManagedResources(ctx context.Context, cfg config.Config) error {
	journalPath := filepath.Join(cfg.DataDir, "restore-registry", "state.purge")
	if _, err := os.Lstat(journalPath); errors.Is(err, os.ErrNotExist) {
		// A missing journal is a legacy success only when the authenticated
		// registry is itself absent, or is present and terminal-empty. Never
		// clear the recovery envelope while registered resources remain.
		registryPath := filepath.Join(cfg.DataDir, "restore-registry", "state")
		if _, registryErr := os.Lstat(registryPath); errors.Is(registryErr, os.ErrNotExist) {
			return nil
		} else if registryErr != nil {
			return lifecycle.ErrUnavailable
		}
		stages, stageErr := newProductionRestoreStages(ctx, cfg)
		if stageErr != nil {
			return lifecycle.ErrUnavailable
		}
		defer stages.Close()
		if stages.Registry == nil {
			return lifecycle.ErrUnavailable
		}
		resources, listErr := stages.Registry.List(ctx)
		if listErr != nil || len(resources) != 0 {
			return lifecycle.ErrUnavailable
		}
		return nil
	} else if err != nil {
		return lifecycle.ErrUnavailable
	}
	stages, err := newProductionRestoreStages(ctx, cfg)
	if err != nil {
		return lifecycle.ErrUnavailable
	}
	defer stages.Close()
	if err := stages.FinalizeManagedRestoreResources(ctx); err != nil {
		return err
	}
	return nil
}

// recoverExternalErasureBeforeInitialize is the pre-database recovery seam.
// Once the outer database-purged checkpoint exists, it uses only the
// authenticated external envelope and the Node's own deletion record; normal
// database/bootstrap assembly remains unopened until a later restart.
func recoverExternalErasureBeforeInitialize(ctx context.Context, cfg config.Config) (bool, error) {
	if ctx == nil || !cfg.Production || cfg.DataDir == "" || cfg.BackupKeyFile == "" {
		return false, nil
	}
	checkpointPath := filepath.Join(cfg.DataDir, "cleanup-checkpoint", "state")
	recoveryPath := filepath.Join(cfg.DataDir, "erase-recovery", "active.state")
	checkpointInfo, checkpointErr := os.Lstat(checkpointPath)
	recoveryInfo, recoveryErr := os.Lstat(recoveryPath)
	checkpointExists := checkpointErr == nil
	recoveryExists := recoveryErr == nil
	if checkpointErr != nil && !errors.Is(checkpointErr, os.ErrNotExist) || recoveryErr != nil && !errors.Is(recoveryErr, os.ErrNotExist) {
		return true, errors.New("external erasure authority is unavailable")
	}
	_ = checkpointInfo
	_ = recoveryInfo
	if !checkpointExists && !recoveryExists {
		return false, nil
	}
	key, err := keyForExternalRecovery(cfg.BackupKeyFile)
	if err != nil {
		return true, errors.New("external erasure authority is unavailable")
	}
	defer wipeBytes(key[:])
	checkpoint, err := lifecycle.NewFileCheckpointJournal(checkpointPath, key)
	if err != nil {
		return true, errors.New("external erasure checkpoint is unavailable")
	}
	defer checkpoint.Close()
	value, err := checkpoint.Load()
	if err != nil || value == nil {
		return true, errors.New("external erasure checkpoint is unavailable")
	}
	if value.Phase == lifecycle.PhaseAcknowledged {
		if err := finalizeExternalManagedResources(ctx, cfg); err != nil {
			return true, errors.New("external erasure managed resources are unavailable")
		}
		if recoveryExists {
			recoveryKey, recoveryErr := keyForExternalRecovery(cfg.BackupKeyFile)
			if recoveryErr != nil {
				return true, errors.New("external erasure recovery is unavailable")
			}
			defer wipeBytes(recoveryKey[:])
			recovery, recoveryErr := secrets.NewFileErasureRecoveryStore(recoveryPath, recoveryKey)
			if recoveryErr != nil {
				return true, errors.New("external erasure recovery is unavailable")
			}
			if recoveryErr = recovery.Clear(ctx); recoveryErr != nil {
				_ = recovery.Close()
				return true, errors.New("external erasure recovery is unavailable")
			}
			_ = recovery.Close()
		}
		return true, nil
	}
	if value.Phase != lifecycle.PhasePurged || !recoveryExists {
		return true, errors.New("external erasure recovery is unavailable")
	}
	recoveryKey, err := keyForExternalRecovery(cfg.BackupKeyFile)
	if err != nil {
		return true, errors.New("external erasure recovery is unavailable")
	}
	defer wipeBytes(recoveryKey[:])
	recovery, err := secrets.NewFileErasureRecoveryStore(recoveryPath, recoveryKey)
	if err != nil {
		return true, errors.New("external erasure recovery is unavailable")
	}
	defer recovery.Close()
	recovered, err := recovery.Load(ctx)
	if err != nil || recovered.AccountID.IsZero() || recovered.TargetHandle == [32]byte{} || recovered.Credential == [32]byte{} || recovered.Generation == 0 {
		return true, errors.New("external erasure recovery is unavailable")
	}
	defer func() {
		for index := range recovered.Credential {
			recovered.Credential[index] = 0
		}
	}()
	// The Node recorded its own erase.
	authority, err := openLocalCleanupAuthority(cfg)
	if err != nil {
		return true, errors.New("external erasure deletion authority is unavailable")
	}
	receiptRoot := filepath.Join(cfg.DataDir, "receipts")
	if err := os.MkdirAll(receiptRoot, 0o700); err != nil {
		return true, errors.New("external erasure obligations are unavailable")
	}
	if err := os.Chmod(receiptRoot, 0o700); err != nil {
		return true, errors.New("external erasure obligations are unavailable")
	}
	externalCopies, err := backup.NewFileExternalCopyObligations(filepath.Join(receiptRoot, "external-copies.state"), key)
	if err != nil {
		return true, errors.New("external erasure obligations are unavailable")
	}
	defer externalCopies.Close()
	manager := externalErasureManager{recovery: recovery, externalCopies: externalCopies, account: recovered.AccountID, finalizeManaged: func(ctx context.Context) error {
		return finalizeExternalManagedResources(ctx, cfg)
	}}
	gate, err := lifecycle.NewPostPurgeRestoreGate(checkpoint, manager, authority)
	if err != nil {
		return true, errors.New("external erasure gate is unavailable")
	}
	capability := lifecycle.Capability{TargetHandle: recovered.TargetHandle, Credential: recovered.Credential, Generation: recovered.Generation}
	if err := gate.CheckBeforeReady(ctx, capability); err != nil && !errors.Is(err, lifecycle.ErrErased) {
		return true, err
	}
	return true, nil
}
