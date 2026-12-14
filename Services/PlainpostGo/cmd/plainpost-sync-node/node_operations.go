package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/erasefs"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodeenrollment"
)

// productionNodeOperations owns the only concrete maintenance graph. The
// client API receives this object, never the destination, key, journal, or
// erase dependencies. Construction is lazy because the account and cleanup
// capability are created by enrollment and are not available at process boot.
type productionNodeOperations struct {
	repository              nodeRepositoryOperations
	secretStore             *secrets.PostgresSecretStore
	attachments             nodeAttachmentLifecycle
	runtime                 any
	config                  operationsConfig
	installation            installationStateReader
	mu                      sync.Mutex
	byAccount               map[identity.AccountID]*clientapi.CoordinatorOperations
	owned                   map[identity.AccountID]*operationOwnedResources
	externalCopyObligations *backup.FileExternalCopyObligations
	operationCoordinator    *clientapi.OperationCoordinator
	closed                  bool // descriptor phase completed, including terminal failure
	closing                 bool
	closeErr                error
}

type installationStateReader interface {
	Load(context.Context) (enrollment.InstallationState, error)
}

// operationOwnedResources is the lifetime bundle for descriptors opened by a
// lazy account assembly. Keeping these handles beside the cached coordinator
// makes the owner explicit and lets shutdown close every descriptor even when
// a coordinator is never invoked again.
type operationOwnedResources struct {
	externalRecovery *secrets.FileErasureRecoveryStore
	eraseJournal     interface{ Close() error }
	saga             *lifecycle.EraseManagedData
}

type nodeRepositoryOperations interface {
	PurgeAccount(context.Context, identity.AccountID) ([32]byte, error)
	PurgeSecretsAndRoot(context.Context, identity.AccountID) error
	NewCleanupCheckpointJournal(context.Context) (lifecycle.Journal, error)
	// InstallationTenant is the tenant whose rows a backup dumps.
	InstallationTenant(context.Context) (tenant.Record, error)
}

type operationsConfig struct {
	databaseURLFile          string
	eraseJournalRoot         string
	recoveryRoot             string
	references               *backup.FileReferenceStore
	backupRoot               string
	backupKeyFile            string
	attachmentRoot           string
	receiptRoot              string
	managedResources         func(context.Context, identity.AccountID) error
	finalizeManagedResources func(context.Context, identity.AccountID) error
	recoveryStore            *secrets.FileErasureRecoveryStore
	// dataDir holds the cleanup checkpoint and, for a Node account, its own
	// deletion record.
	dataDir string
	// ownerUID and ownerGID own the erase receipts and managed backups: the
	// Node's container user (65532) in production.
	ownerUID, ownerGID uint32
	// contentBackfill is single mode's content backfill: a backup never
	// runs mid-batch. Nil when the Node has none.
	contentBackfill backup.Quiescer
	// backupLimits are the capture, verification and restore caps derived from
	// the attachment quota (nodeBackupLimits).
	backupLimits backup.Limits
}

// nodeBackupLimits derives the backup and restore caps from the Node's
// attachment quota (SEC-1). Startup refuses a quota it cannot derive them for.
func nodeBackupLimits(cfg config.Config) (backup.Limits, error) {
	limits, err := backup.LimitsForQuota(cfg.AttachmentQuotaBytes)
	if err != nil {
		return backup.Limits{}, fmt.Errorf("PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES: %w (at most %d)", err, backup.MaxQuotaForRestorableBackups())
	}
	return limits, nil
}

// backupLimitsOrMinimum is nodeBackupLimits, or the smallest quota's limits
// when the configuration has no usable quota (startup refused that already in
// production), so capture and verification fail closed on a large backup.
func backupLimitsOrMinimum(cfg config.Config) backup.Limits {
	if limits, err := nodeBackupLimits(cfg); err == nil {
		return limits
	}
	limits, _ := backup.LimitsForQuota(100 << 20)
	return limits
}

// buildProductionOperationsConfig is the sole security-sensitive assembly
// list for live and restore-readiness operation owners.
func buildProductionOperationsConfig(cfg config.Config, resources nodeResources, recoveryStore *secrets.FileErasureRecoveryStore) operationsConfig {
	attachmentRoot := cfg.AttachmentDirectory
	if attachmentRoot == "" {
		attachmentRoot = cfg.FixedAttachmentDirectory
	}
	var contentBackfill backup.Quiescer
	if resources.contentBackfill != nil && resources.contentBackfill.backfill != nil {
		contentBackfill = resources.contentBackfill.backfill
	}
	return operationsConfig{
		contentBackfill: contentBackfill,
		databaseURLFile: cfg.DatabaseURLFile, eraseJournalRoot: filepath.Join(cfg.DataDir, "erase-journal"),
		recoveryRoot: filepath.Join(cfg.DataDir, "erase-recovery"), references: resources.references,
		backupRoot: cfg.BackupRoot, backupKeyFile: cfg.BackupKeyFile, attachmentRoot: attachmentRoot,
		receiptRoot: filepath.Join(cfg.DataDir, "receipts"), managedResources: managedRestoreResourcePurger(resources.stages),
		finalizeManagedResources: managedRestoreResourceFinalizer(resources.stages), recoveryStore: recoveryStore, dataDir: cfg.DataDir, ownerUID: 65532, ownerGID: 65532,
		backupLimits: backupLimitsOrMinimum(cfg),
	}
}

func ensurePrivateOperationsDirectory(path string) error {
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return errors.New("private operations directory is invalid")
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return errors.New("private operations directory is not secure")
	}
	return nil
}

// activeDatabaseDumpURL resolves the pg_dump authority from the durable
// database reference. The mounted active URL is used only while the reference
// says active; a restored reference is resolved through the runtime Node
// authority against the exact restored database. This prevents a backup after
// restore from silently dumping the pre-restore database named in configuration.
func activeDatabaseDumpURL(active backup.ActiveReferences, activeURL string) (string, error) {
	if active.Database == "active" {
		if strings.TrimSpace(activeURL) == "" {
			return "", errors.New("active database authority is unavailable")
		}
		return strings.TrimSpace(activeURL), nil
	}
	if active.Database == "" || strings.TrimSpace(activeURL) == "" {
		return "", errors.New("restored database authority is unavailable")
	}
	// The stage credential is revoked as part of activation and is therefore
	// never a backup authority. Derive the selected database from the durable
	// Node URL instead; the runtime role has the exact read privileges needed
	// for pg_dump while remaining subject to the production opener invariants.
	factory := backup.PostgresStageFactory{StageURL: strings.TrimSpace(activeURL)}
	return factory.ConnectionURL(active.Database)
}

// productionBackupCoordinatorDependencies is the concrete capture assembly
// used by the account operation owner. Keep the PostgreSQL client path here so
// the runtime and its behavior-level tests share one production wiring seam.
// installation is the tenant pg_dump reads under row-level security.
func productionBackupCoordinatorDependencies(databaseURL string, installation tenant.ID, quiescer backup.Quiescer, attachments backup.AttachmentSnapshot, activation backup.ActivationIdentity, key backup.KeyCustody, limits backup.Limits) backup.CoordinatorDependencies {
	return backup.CoordinatorDependencies{
		Limits:   limits,
		Quiescer: quiescer,
		Dump: backup.PostgresDump{
			URL:    databaseURL,
			Binary: "/usr/bin/pg_dump",
			Tenant: installation,
		},
		Attachments: attachments,
		Activation:  activation,
		Key:         key,
	}
}

type storedBackupReceipt struct {
	Version     uint8          `json:"version"`
	Path        string         `json:"path"`
	Receipt     backup.Receipt `json:"receipt"`
	CompletedAt time.Time      `json:"completedAt"`
}

func newProductionNodeOperations(repository nodeRepositoryOperations, store *secrets.PostgresSecretStore, attachments nodeAttachmentLifecycle, runtime any, cfg operationsConfig) (*productionNodeOperations, error) {
	if repository == nil || store == nil || attachments == nil || runtime == nil || cfg.databaseURLFile == "" || cfg.backupRoot == "" || cfg.backupKeyFile == "" || cfg.attachmentRoot == "" || cfg.receiptRoot == "" {
		return nil, errors.New("node operations dependencies are unavailable")
	}
	installation, err := enrollment.NewPostgresInstallationStateStore(store)
	if err != nil {
		return nil, errors.New("node operations installation state is unavailable")
	}
	rootKey, err := keyForExternalRecovery(cfg.backupKeyFile)
	if err != nil {
		return nil, errors.New("node external copy obligation key is unavailable")
	}
	defer wipeBytes(rootKey[:])
	if err := ensurePrivateOperationsDirectory(cfg.receiptRoot); err != nil {
		return nil, errors.New("node external copy obligation is unavailable")
	}
	obligations, err := backup.NewFileExternalCopyObligations(filepath.Join(cfg.receiptRoot, "external-copies.state"), rootKey)
	if err != nil {
		return nil, errors.New("node external copy obligation is unavailable")
	}
	return &productionNodeOperations{repository: repository, secretStore: store, attachments: attachments, runtime: runtime, config: cfg, installation: installation, externalCopyObligations: obligations, operationCoordinator: clientapi.NewOperationCoordinator(), byAccount: make(map[identity.AccountID]*clientapi.CoordinatorOperations), owned: make(map[identity.AccountID]*operationOwnedResources)}, nil
}

func (operations *productionNodeOperations) forAccount(ctx context.Context, account identity.AccountID) (*clientapi.CoordinatorOperations, error) {
	if operations == nil || ctx == nil || account.IsZero() {
		return nil, errors.New("node operations unavailable")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	operations.mu.Lock()
	defer operations.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operations.closed || operations.closing {
		return nil, errors.New("node operations unavailable")
	}
	if existing := operations.byAccount[account]; existing != nil {
		return existing, nil
	}
	var owned operationOwnedResources
	committed := false
	defer func() {
		if committed {
			return
		}
		if owned.saga != nil {
			_ = owned.saga.Close(context.Background())
		}
		if owned.eraseJournal != nil {
			_ = owned.eraseJournal.Close()
		}
		// A configured recovery store is shared with the readiness owner and is
		// therefore closed by that owner, not by a failed account assembly.
		if owned.externalRecovery != nil && owned.externalRecovery != operations.config.recoveryStore {
			_ = owned.externalRecovery.Close()
		}
	}()
	state, err := operations.installation.Load(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	// After the mail database has been purged, the external recovery envelope
	// is the only authority left. Do not reject that path merely because the
	// normal installation row is gone or unavailable.
	if err != nil {
		state = enrollment.InstallationState{}
	}
	var capability nodeenrollment.CleanupCapabilityV1
	var recoveryHash [32]byte
	var active *enrollment.ActiveState
	if operations.config.recoveryRoot == "" {
		return nil, errors.New("node operations recovery authority is unavailable")
	}
	if err := os.MkdirAll(operations.config.recoveryRoot, 0o700); err != nil {
		return nil, errors.New("node operations recovery authority is unavailable")
	}
	if err := os.Chmod(operations.config.recoveryRoot, 0o700); err != nil {
		return nil, errors.New("node operations recovery authority is unavailable")
	}
	recoveryKey, err := keyForExternalRecovery(operations.config.backupKeyFile)
	if err != nil {
		return nil, errors.New("node operations recovery authority is unavailable")
	}
	defer wipeBytes(recoveryKey[:])
	// A Sync Node owns one account; a fixed opaque filename also lets startup
	// recover the envelope after the installation database has been purged.
	externalRecovery := operations.config.recoveryStore
	if externalRecovery == nil {
		externalRecovery, err = secrets.NewFileErasureRecoveryStore(filepath.Join(operations.config.recoveryRoot, "active.state"), recoveryKey)
		if err != nil {
			return nil, errors.New("node operations recovery authority is unavailable")
		}
		owned.externalRecovery = externalRecovery
	}
	if state.Active != nil && state.Active.AccountID == account {
		active = state.Active
		capability, err = nodeenrollment.DecodeCleanupCapability(active.CleanupCapabilityWire)
		if err != nil || capability.AccountID != account || capability.NodeDeviceID != active.NodeID || capability.TargetHandle == [32]byte{} || capability.CleanupCredential == [32]byte{} || capability.DeletionGeneration == 0 {
			return nil, errors.New("node operations cleanup authority is unavailable")
		}
		recoveryHash, err = secrets.ErasureRecoveryDigest(secrets.ErasureRecovery{AccountID: capability.AccountID, TargetHandle: capability.TargetHandle, Credential: capability.CleanupCredential, Generation: capability.DeletionGeneration})
		if err != nil {
			return nil, errors.New("node operations recovery authority is unavailable")
		}
	} else {
		recovery, recoveryErr := externalRecovery.Load(ctx)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if recoveryErr != nil || recovery.AccountID != account || recovery.TargetHandle == [32]byte{} || recovery.Credential == [32]byte{} || recovery.Generation == 0 {
			return nil, errors.New("node operations recovery authority is unavailable")
		}
		capability = nodeenrollment.CleanupCapabilityV1{AccountID: recovery.AccountID, TargetHandle: recovery.TargetHandle, CleanupCredential: recovery.Credential, DeletionGeneration: recovery.Generation}
		recoveryHash, err = secrets.ErasureRecoveryDigest(recovery)
		if err != nil {
			return nil, errors.New("node operations recovery authority is unavailable")
		}
	}
	key := fileBackupKey{path: operations.config.backupKeyFile}
	var coordinator *backup.Coordinator
	var activation backup.ActivationIdentity
	if active != nil {
		authority, authorityErr := backup.CurrentNodeSchemaAuthority()
		if authorityErr != nil {
			return nil, errors.New("node operations schema authority is unavailable")
		}
		urlBytes, readErr := os.ReadFile(operations.config.databaseURLFile)
		if readErr != nil {
			return nil, errors.New("node operations database authority is unavailable")
		}
		url := strings.TrimSpace(string(urlBytes))
		for index := range urlBytes {
			urlBytes[index] = 0
		}
		if url == "" {
			return nil, errors.New("node operations database authority is unavailable")
		}
		if operations.config.references != nil {
			current, referenceErr := operations.config.references.Current(ctx)
			if referenceErr != nil {
				return nil, errors.New("node operations database reference is unavailable")
			}
			url, referenceErr = activeDatabaseDumpURL(current, url)
			if referenceErr != nil {
				return nil, errors.New("node operations database authority is unavailable")
			}
		}
		quiescers, quiescerErr := backup.NewQuiescerGroup(operations.backupQuiescers()...)
		if quiescerErr != nil {
			return nil, errors.New("node operations maintenance authority is unavailable")
		}
		installationTenant, tenantErr := operations.repository.InstallationTenant(ctx)
		if tenantErr != nil {
			return nil, errors.New("node operations installation tenant is unavailable")
		}
		activation = backup.ActivationIdentity{AccountID: account, NodeID: active.NodeID, TrustEpoch: active.TrustEpoch, TrustCommitDigest: active.TrustCommitDigest, NodeSchemaVersion: authority.Version}
		coordinator, err = backup.NewCoordinator(productionBackupCoordinatorDependencies(url, installationTenant.ID, quiescers, backup.NewFilesystemBackendSnapshot(operations.config.attachmentRoot, operations.backupLimits().AttachmentBytes), activation, key, operations.backupLimits()))
		if err != nil {
			return nil, errors.New("node backup coordinator is unavailable")
		}
	}
	if err := os.MkdirAll(filepath.Join(operations.config.backupRoot, account.String()), 0o700); err != nil {
		return nil, errors.New("node backup destination is unavailable")
	}
	accountBackupRoot := filepath.Join(operations.config.backupRoot, account.String())
	if err := os.MkdirAll(accountBackupRoot, 0o700); err != nil {
		return nil, errors.New("node backup destination is unavailable")
	}
	receiptPath := filepath.Join(operations.config.receiptRoot, account.String()+".backup.json")
	if err := os.MkdirAll(operations.config.receiptRoot, 0o700); err != nil {
		return nil, errors.New("node backup receipt is unavailable")
	}
	backupDestination := backup.PathDestination(filepath.Join(accountBackupRoot, "managed.ppb"))
	installation, err := enrollment.NewPostgresInstallationStateStore(operations.secretStore)
	if err != nil {
		return nil, errors.New("node erase installation state is unavailable")
	}
	recovery, err := enrollment.NewExternalErasureRecoveryOwner(installation, operations.repository, externalRecovery, account, capability.TargetHandle, capability.DeletionGeneration, recoveryHash)
	if err != nil {
		return nil, errors.New("node erase recovery owner is unavailable")
	}
	if operations.config.eraseJournalRoot == "" {
		return nil, errors.New("node erase journal is unavailable")
	}
	if err := os.MkdirAll(operations.config.eraseJournalRoot, 0o700); err != nil {
		return nil, errors.New("node erase journal is unavailable")
	}
	if err := os.Chmod(operations.config.eraseJournalRoot, 0o700); err != nil {
		return nil, errors.New("node erase journal is unavailable")
	}
	journalKey, err := key.Key(ctx)
	if err != nil {
		return nil, errors.New("node erase journal key is unavailable")
	}
	defer wipeBytes(journalKey[:])
	eraseJournal, err := lifecycle.NewFileEraseJournal(filepath.Join(operations.config.eraseJournalRoot, account.String()+".state"), journalKey)
	if err != nil {
		return nil, errors.New("node erase journal is unavailable")
	}
	owned.eraseJournal = eraseJournal
	receipt, err := erasefs.NewReceiptWriter(erasefs.ReceiptConfig{Parent: operations.config.receiptRoot, Name: account.String() + ".receipt", UID: operations.config.ownerUID, GID: operations.config.ownerGID})
	if err != nil {
		return nil, errors.New("node erase receipt is unavailable")
	}
	backups, err := erasefs.NewManagedBackups(erasefs.BackupConfig{Root: operations.config.backupRoot, UID: operations.config.ownerUID, GID: operations.config.ownerGID, RequirePrivateMount: false, ExternalCopies: operations.externalCopyStatus, ManagedResources: operations.config.managedResources, FinalizeManagedResources: operations.config.finalizeManagedResources})
	if err != nil {
		return nil, errors.New("node managed backup owner is unavailable")
	}
	saga, err := lifecycle.NewEraseManagedData(account, lifecycle.EraseDependencies{Capability: lifecycle.Capability{TargetHandle: capability.TargetHandle, Credential: capability.CleanupCredential, Generation: capability.DeletionGeneration}, Runtime: runtimeStopOwner{runtime: operations.runtime}, Attachments: accountAttachmentPurger{attachments: operations.attachments}, Repository: operations.repository, Secrets: recovery, Backups: backups, Receipt: receipt, Journal: eraseJournal})
	if err != nil {
		return nil, errors.New("node erase saga is unavailable")
	}
	owned.saga = saga
	value := &clientapi.CoordinatorOperations{
		AccountID: account, BackupCoordinator: coordinator, Destination: backupDestination, EraseSaga: saga, EraseAcknowledge: saga, EraseFinalize: saga,
		DestinationFactory: func() (backup.Destination, error) {
			var nonce [16]byte
			if _, err := rand.Read(nonce[:]); err != nil {
				return nil, err
			}
			path := filepath.Join(accountBackupRoot, fmt.Sprintf("backup-%s-%s.ppb", time.Now().UTC().Format("20060102T150405.000000000Z"), hex.EncodeToString(nonce[:])))
			return backup.PathDestination(path), nil
		},
		RecordReceipt: func(destination backup.Destination, receipt backup.Receipt) error {
			return saveBackupReceipt(receiptPath, destination, receipt)
		},
		RecordExternalBackup: func(ctx context.Context, account identity.AccountID, receipt backup.Receipt) error {
			if operations.externalCopyObligations == nil {
				return errors.New("external copy obligation unavailable")
			}
			return operations.externalCopyObligations.RecordBackup(ctx, account, receipt)
		},
		ReserveExternalBackup: func(ctx context.Context, account identity.AccountID) (backup.ExternalCopyReservation, error) {
			if operations.externalCopyObligations == nil {
				return backup.ExternalCopyReservation{}, errors.New("external copy obligation unavailable")
			}
			return operations.externalCopyObligations.ReserveBackup(ctx, account)
		},
		CompleteExternalBackup: func(ctx context.Context, account identity.AccountID, reservation backup.ExternalCopyReservation, receipt backup.Receipt) error {
			if operations.externalCopyObligations == nil {
				return errors.New("external copy obligation unavailable")
			}
			return operations.externalCopyObligations.CompleteBackup(ctx, account, reservation, receipt)
		},
		VerifyReceipt: func(ctx context.Context, destination backup.Destination, receipt backup.Receipt) error {
			return verifyBackupReceipt(ctx, destination, receipt, key, activation, operations.backupLimits())
		},
		LoadReceipt: func() (backup.Destination, backup.Receipt, error) {
			stored, err := loadBackupReceipt(receiptPath)
			if err != nil {
				return nil, backup.Receipt{}, err
			}
			return backup.PathDestination(stored.Path), stored.Receipt, nil
		},
		OperationCoordinator: operations.operationCoordinator,
		ExternalBackupStatus: func(ctx context.Context, account identity.AccountID) (backup.ExternalCopyStatus, error) {
			if operations.externalCopyObligations == nil {
				return backup.ExternalCopyUnknown, errors.New("external copy obligation unavailable")
			}
			return operations.externalCopyObligations.Status(ctx, account)
		},
		MarkExternalBackupUncertain: func(ctx context.Context, account identity.AccountID, reservation backup.ExternalCopyReservation, receipt backup.Receipt) error {
			if operations.externalCopyObligations == nil {
				return errors.New("external copy obligation unavailable")
			}
			return operations.externalCopyObligations.RecordUncertainBackup(ctx, account, reservation, receipt)
		},
		RecoverExternalBackup: func(ctx context.Context, account identity.AccountID, destination backup.Destination, receipt backup.Receipt) error {
			if operations.externalCopyObligations == nil {
				return errors.New("external copy obligation unavailable")
			}
			latest, err := operations.externalCopyObligations.Latest(ctx, account)
			if err != nil || latest.ContainerDigest != receipt.ContainerDigest || latest.ManifestDigest != receipt.ManifestDigest || latest.BackupID == [16]byte{} {
				return errors.New("external backup recovery does not match receipt")
			}
			keyValue := fileBackupKey{path: operations.config.backupKeyFile}
			key, err := keyValue.Key(ctx)
			if err != nil {
				return err
			}
			defer wipeBytes(key[:])
			if err := backup.RecoverPublishedBackup(ctx, destination, key, receipt); err != nil {
				return err
			}
			if !latest.Pending {
				return nil
			}
			return operations.externalCopyObligations.CompleteBackup(ctx, account, backup.ExternalCopyReservation{Revision: latest.Revision, ID: latest.BackupID}, receipt)
		},
		CheckpointBindingFor: func(ctx context.Context, account identity.AccountID) (lifecycle.CheckpointBinding, error) {
			if account != capability.AccountID || operations.externalCopyObligations == nil {
				return lifecycle.CheckpointBinding{}, errors.New("erase checkpoint binding unavailable")
			}
			latest, err := operations.externalCopyObligations.Latest(ctx, account)
			receiptPresent := latest.ContainerDigest != [32]byte{} || latest.ManifestDigest != [32]byte{}
			if err != nil || latest.BackupID == [16]byte{} || latest.Revision == 0 || (receiptPresent && (latest.ContainerDigest == [32]byte{} || latest.ManifestDigest == [32]byte{})) {
				return lifecycle.CheckpointBinding{}, errors.New("erase checkpoint binding unavailable")
			}
			return lifecycle.CheckpointBinding{AccountID: account, TargetHandle: capability.TargetHandle, Generation: capability.DeletionGeneration, BackupRevision: latest.Revision, BackupID: latest.BackupID, BackupReceiptPresent: receiptPresent, BackupContainerDigest: latest.ContainerDigest, BackupManifestDigest: latest.ManifestDigest}, nil
		},
	}
	linkSecrets, linkInstallation := operations.secretStore, operations.installation
	value.BeforePurge = func(ctx context.Context) []byte {
		return deleteCentralLinkBeforePurge(ctx, linkSecrets, linkInstallation)
	}
	// The Node is its own deletion authority: the erase is recorded and
	// acknowledged against its own record.
	local := lifecycle.Capability{TargetHandle: capability.TargetHandle, Credential: capability.CleanupCredential, Generation: capability.DeletionGeneration}
	value.RequestErase = func(ctx context.Context) error {
		authority, err := openLocalCleanupAuthority(config.Config{DataDir: operations.config.dataDir, BackupKeyFile: operations.config.backupKeyFile})
		if err != nil {
			return err
		}
		defer authority.Close()
		return authority.RequestErase(ctx, local)
	}
	value.CompleteErase = func(ctx context.Context) error {
		return completeLocalErase(ctx, operations.config, saga, local)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if existing := operations.byAccount[account]; existing != nil {
		value = existing
	} else {
		operations.byAccount[account] = value
		operations.owned[account] = &owned
		committed = true
	}
	return value, nil
}

func (operations *productionNodeOperations) externalCopyStatus(ctx context.Context, account identity.AccountID) (bool, error) {
	if operations == nil || operations.externalCopyObligations == nil {
		return true, errors.New("external copy obligation unavailable")
	}
	status, err := operations.externalCopyObligations.Status(ctx, account)
	if err != nil {
		return true, err
	}
	return status == backup.ExternalCopyUnknown, nil
}

// Close fences future lazy assembly, then waits for every cached saga to
// finish its current operation before releasing journals and recovery stores.
// It is idempotent so all startup failure and shutdown paths can call it.
func (operations *productionNodeOperations) Close(ctx context.Context) error {
	if operations == nil {
		return nil
	}
	if ctx == nil {
		return errors.New("node operations close context is unavailable")
	}
	operations.mu.Lock()
	if operations.closed {
		err := operations.closeErr
		operations.mu.Unlock()
		return err
	}
	if operations.closing {
		operations.mu.Unlock()
		return errors.New("node operations are closing")
	}
	operations.closing = true
	sharedRecovery := operations.config.recoveryStore
	owned := make([]*operationOwnedResources, 0, len(operations.owned))
	for _, resources := range operations.owned {
		owned = append(owned, resources)
	}
	operations.mu.Unlock()
	var closeErr error
	for _, resources := range owned {
		if resources == nil || resources.saga == nil {
			continue
		}
		if err := resources.saga.Close(ctx); err != nil {
			// Do not close any dependency when a saga did not close. Its
			// journal and recovery owner must remain usable for a retry.
			operations.mu.Lock()
			operations.closing = false
			operations.mu.Unlock()
			return err
		}
	}
	for _, resources := range owned {
		if resources == nil {
			continue
		}
		if resources.eraseJournal != nil {
			if err := resources.eraseJournal.Close(); closeErr == nil && err != nil {
				closeErr = err
			}
		}
		if resources.externalRecovery != nil && resources.externalRecovery != sharedRecovery {
			if err := resources.externalRecovery.Close(); closeErr == nil && err != nil {
				closeErr = err
			}
		}
	}
	if sharedRecovery != nil {
		if err := sharedRecovery.Close(); closeErr == nil && err != nil {
			closeErr = err
		}
	}
	if operations.externalCopyObligations != nil {
		if err := operations.externalCopyObligations.Close(); closeErr == nil && err != nil {
			closeErr = err
		}
	}
	operations.mu.Lock()
	// Descriptor owners can wipe keys and retire their state even when Close
	// reports an error. Their next nil cannot repair that failure. Retain the
	// terminal result and keep operation admission closed; only the earlier
	// saga-drain failure branch is retryable.
	operations.closeErr = closeErr
	operations.closed = true
	operations.closing = false
	operations.mu.Unlock()
	return closeErr
}

func keyForExternalRecovery(path string) ([32]byte, error) {
	value, err := os.ReadFile(path)
	defer wipeBytes(value)
	if err != nil || len(value) != 32 {
		return [32]byte{}, errors.New("external recovery key is unavailable")
	}
	var key [32]byte
	copy(key[:], value)
	return key, nil
}

func saveBackupReceipt(path string, destination backup.Destination, receipt backup.Receipt) error {
	if destination == nil || path == "" || receipt.ContainerDigest == ([32]byte{}) || receipt.ManifestDigest == ([32]byte{}) {
		return errors.New("backup receipt is invalid")
	}
	value, err := json.Marshal(storedBackupReceipt{Version: 1, Path: destination.Path(), Receipt: receipt, CompletedAt: time.Now().UTC().Truncate(time.Second)})
	if err != nil {
		return errors.New("backup receipt is invalid")
	}
	temporary := path + ".tmp"
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return errors.New("backup receipt is unavailable")
	}
	if _, err := file.Write(value); err != nil {
		_ = file.Close()
		_ = os.Remove(temporary)
		return errors.New("backup receipt is unavailable")
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(temporary)
		return errors.New("backup receipt is unavailable")
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(temporary)
		return errors.New("backup receipt is unavailable")
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return errors.New("backup receipt is unavailable")
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return errors.New("backup receipt is unavailable")
	}
	if err := directory.Sync(); err != nil {
		_ = directory.Close()
		return errors.New("backup receipt is unavailable")
	}
	if err := directory.Close(); err != nil {
		return errors.New("backup receipt is unavailable")
	}
	return nil
}

func loadBackupReceipt(path string) (storedBackupReceipt, error) {
	value, err := os.ReadFile(path)
	if err != nil {
		return storedBackupReceipt{}, fmt.Errorf("backup receipt is unavailable: %w", err)
	}
	var receipt storedBackupReceipt
	if err := json.Unmarshal(value, &receipt); err != nil || receipt.Version != 1 || receipt.Path == "" || filepath.Clean(receipt.Path) != receipt.Path || receipt.Receipt.ContainerDigest == ([32]byte{}) || receipt.Receipt.ManifestDigest == ([32]byte{}) {
		return storedBackupReceipt{}, errors.New("backup receipt is invalid")
	}
	return receipt, nil
}

// verifyBackupReceipt marks a receipt verified only when the container
// authenticates, matches the receipt and the activation, and its manifest is one
// this Node's restore accepts under limits (SEC-1).
func verifyBackupReceipt(ctx context.Context, destination backup.Destination, receipt backup.Receipt, keyCustody backup.KeyCustody, activation backup.ActivationIdentity, limits backup.Limits) error {
	if ctx == nil || destination == nil || keyCustody == nil || receipt.ContainerDigest == ([32]byte{}) || receipt.ManifestDigest == ([32]byte{}) {
		return errors.New("backup verification is unavailable")
	}
	key, err := keyCustody.Key(ctx)
	if err != nil {
		return errors.New("backup verification is unavailable")
	}
	defer func() {
		for i := range key {
			key[i] = 0
		}
	}()
	if err := backup.VerifyPublishedBackup(ctx, destination, key, receipt); err != nil {
		return errors.New("backup verification is unavailable")
	}
	reader, manifest, err := backup.Open(destination.Path(), key)
	if err != nil {
		return errors.New("backup verification is unavailable")
	}
	defer reader.Close()
	if reader.Digest() != receipt.ContainerDigest {
		return errors.New("backup verification is unavailable")
	}
	manifestDigest, err := backup.CanonicalManifestDigest(manifest)
	if err != nil || manifestDigest != receipt.ManifestDigest || manifest.AccountID != activation.AccountID || manifest.NodeID != activation.NodeID || manifest.TrustEpoch != activation.TrustEpoch || manifest.TrustCommitDigest != activation.TrustCommitDigest || manifest.NodeSchemaVersion != activation.NodeSchemaVersion || manifest.PostgreSQLMajor != backup.SupportedPostgreSQLMajor {
		return errors.New("backup verification is unavailable")
	}
	if manifest.CreatedAt.IsZero() || manifest.CreatedAt.After(time.Now().UTC().Add(time.Minute)) || time.Since(manifest.CreatedAt) > 90*24*time.Hour {
		return errors.New("backup verification is unavailable")
	}
	if err := backup.CheckRestorable(manifest.Entries, limits); err != nil {
		return errors.New("backup verification is unavailable: the backup exceeds the restore limits")
	}
	return nil
}

// backupLimits is the configured caps, or the smallest quota's when unset.
func (operations *productionNodeOperations) backupLimits() backup.Limits {
	if operations.config.backupLimits != (backup.Limits{}) {
		return operations.config.backupLimits
	}
	limits, _ := backup.LimitsForQuota(100 << 20)
	return limits
}

func (operations *productionNodeOperations) Backup(ctx context.Context, account identity.AccountID) (clientapi.BackupOperationResult, error) {
	value, err := operations.forAccount(ctx, account)
	if err != nil {
		return clientapi.BackupOperationResult{}, err
	}
	return value.Backup(ctx, account)
}
func (operations *productionNodeOperations) Erase(ctx context.Context, account identity.AccountID) (clientapi.EraseOperationResult, error) {
	value, err := operations.forAccount(ctx, account)
	if err != nil {
		return clientapi.EraseOperationResult{}, err
	}
	return value.Erase(ctx, account)
}

type fileBackupKey struct{ path string }

func (key fileBackupKey) Key(_ context.Context) ([32]byte, error) {
	value, err := os.ReadFile(key.path)
	defer wipeBytes(value)
	if err != nil || len(value) != 32 {
		return [32]byte{}, errors.New("backup key is unavailable")
	}
	var result [32]byte
	copy(result[:], value)
	return result, nil
}

// backupQuiescers are the owners a backup quiesces, in order: the runtime,
// the attachments, then the content backfill when the Node has one.
func (operations *productionNodeOperations) backupQuiescers() []backup.Quiescer {
	owners := []backup.Quiescer{runtimeQuiescer{runtime: operations.runtime}, attachmentQuiescerAdapter{attachments: operations.attachments}}
	if operations.config.contentBackfill != nil {
		owners = append(owners, operations.config.contentBackfill)
	}
	return owners
}

type runtimeQuiescer struct{ runtime any }

func (q runtimeQuiescer) Quiesce(ctx context.Context) (func(), error) {
	value, ok := q.runtime.(interface {
		Quiesce(context.Context) (func(), error)
	})
	if !ok {
		return nil, errors.New("runtime quiescer unavailable")
	}
	return value.Quiesce(ctx)
}

type attachmentQuiescerAdapter struct{ attachments nodeAttachmentLifecycle }

func (q attachmentQuiescerAdapter) Quiesce(ctx context.Context) (func(), error) {
	value, ok := q.attachments.(interface {
		Quiesce(context.Context) (func(), error)
	})
	if !ok {
		return nil, errors.New("attachment quiescer unavailable")
	}
	return value.Quiesce(ctx)
}

type runtimeStopOwner struct{ runtime any }

func (owner runtimeStopOwner) StopAndDrain(ctx context.Context) error {
	value, ok := owner.runtime.(interface {
		Quiesce(context.Context) (func(), error)
	})
	if !ok {
		return errors.New("runtime stop owner unavailable")
	}
	release, err := value.Quiesce(ctx)
	if err != nil {
		// Startup recovery runs before Runtime.Run. In that
		// phase there are no admitted writers to drain; treating the runtime's
		// explicit not-running signal as fenced lets the same durable erase saga
		// resume from receipt_written without requiring a live installation.
		if errors.Is(err, nodesync.ErrRuntimeQuiesced) {
			return nil
		}
		return err
	}
	_ = release
	return nil
}

type accountAttachmentPurger struct{ attachments nodeAttachmentLifecycle }

func (owner accountAttachmentPurger) PurgeAccount(ctx context.Context, account identity.AccountID) error {
	value, ok := owner.attachments.(nodeAttachmentPurger)
	if !ok {
		return errors.New("attachment purge owner unavailable")
	}
	return value.PurgeAccount(ctx, account)
}

var _ clientapi.Operations = (*productionNodeOperations)(nil)
var _ backup.KeyCustody = fileBackupKey{}

// completeLocalErase is the Node's cleanup gate: the outer checkpoint and
// acknowledgement steps, run against the Node's own deletion record. It
// returns nil once the erase is acknowledged and finalized.
func completeLocalErase(ctx context.Context, cfg operationsConfig, saga *lifecycle.EraseManagedData, capability lifecycle.Capability) error {
	runtimeConfig := config.Config{DataDir: cfg.dataDir, BackupKeyFile: cfg.backupKeyFile}
	authority, err := openLocalCleanupAuthority(runtimeConfig)
	if err != nil {
		return err
	}
	defer authority.Close()
	key, err := keyForExternalRecovery(cfg.backupKeyFile)
	if err != nil {
		return errors.New("local erase checkpoint key is unavailable")
	}
	defer wipeBytes(key[:])
	checkpointParent := filepath.Join(cfg.dataDir, "cleanup-checkpoint")
	if err := os.MkdirAll(checkpointParent, 0o700); err != nil {
		return errors.New("local erase checkpoint is unavailable")
	}
	journal, err := lifecycle.NewFileCheckpointJournal(filepath.Join(checkpointParent, "state"), key)
	if err != nil {
		return errors.New("local erase checkpoint is unavailable")
	}
	defer journal.Close()
	gate, err := lifecycle.NewRestoreGate(journal, localEraseManaged{saga: saga}, authority)
	if err != nil {
		return err
	}
	if err := gate.CheckBeforeReady(ctx, capability); !errors.Is(err, lifecycle.ErrErased) {
		if err == nil {
			return lifecycle.ErrErasurePending
		}
		return err
	}
	return nil
}

// localEraseManaged hands the cleanup gate the erase saga itself; the
// operation already holds the account's admission lock.
type localEraseManaged struct{ saga *lifecycle.EraseManagedData }

func (managed localEraseManaged) Stop(ctx context.Context) error { return managed.saga.Stop(ctx) }
func (managed localEraseManaged) Purge(ctx context.Context) ([32]byte, error) {
	return managed.saga.Purge(ctx)
}
func (managed localEraseManaged) EraseStatus(ctx context.Context) (lifecycle.EraseStatus, error) {
	return managed.saga.EraseStatus(ctx)
}
func (managed localEraseManaged) AcknowledgeCleanup(ctx context.Context, outer [32]byte) error {
	return managed.saga.AcknowledgeCleanup(ctx, outer)
}
func (managed localEraseManaged) CurrentResult(ctx context.Context) ([32]byte, error) {
	return managed.saga.CurrentResult(ctx)
}
func (managed localEraseManaged) FinalizeAcknowledged(ctx context.Context) error {
	return managed.saga.FinalizeAcknowledged(ctx)
}
