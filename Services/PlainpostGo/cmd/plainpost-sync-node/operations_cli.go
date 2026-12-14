package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// runOperationsCommand is the shipped image entrypoint for one-off operator
// actions. It deliberately constructs the same node graph as the daemon; it
// never accepts an account, key, or destination from the command line.
func runOperationsCommand(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	return runOperationsCommandWithTerminal(ctx, args, stdin, stdout, func(reader io.Reader) bool {
		file, ok := reader.(*os.File)
		if !ok {
			return false
		}
		_, err := unix.IoctlGetWinsize(int(file.Fd()), unix.TIOCGWINSZ)
		return err == nil
	})
}

// operationsMultiTenancyMessage refuses every operations command but
// migrate, tenant-export, tenant-import and tenant-remove-moved in multi
// mode: they open the database as the single-mode installation.
const operationsMultiTenancyMessage = "this operations command is unavailable when PLAINPOST_NODE_TENANCY=multi; only migrate, tenant-export, tenant-import and tenant-remove-moved run in multi mode"

var errOperationsMultiTenancy = errors.New(operationsMultiTenancyMessage)

// singleModeOperations are the operations commands multi mode refuses
// (tenant-export, tenant-import and tenant-remove-moved are multi-mode
// commands: they refuse single mode themselves).
var singleModeOperations = map[string]bool{
	"backup": true, "erase": true, "attest-external-copies": true, "status": true, "unblock-mailbox": true,
	"admit-device": true, "remove-device": true, "restore": true,
}

// operationsTenancyIsMulti reports whether PLAINPOST_NODE_TENANCY selects
// multi mode. An invalid value is left to the command's config.Load, which
// reports it.
func operationsTenancyIsMulti() bool {
	mode, err := tenant.ParseMode(os.Getenv("PLAINPOST_NODE_TENANCY"))
	return err == nil && mode == tenant.Multi
}

// joinOperationTeardownErrors keeps cleanup failures observable at the
// command boundary. A successful operation is not a success if its lease or
// owned resources could not be released, while a primary operation failure is
// retained for recovery and diagnosis.
func joinOperationTeardownErrors(primary error, cleanup ...func() error) error {
	result := primary
	for _, close := range cleanup {
		if close != nil {
			result = errors.Join(result, close())
		}
	}
	return result
}

func runOperationsCommandWithTerminal(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, isTerminal func(io.Reader) bool) error {
	return runOperationsCommandWithTerminalInput(ctx, args, stdin, stdout, isTerminal, openTerminalInput)
}

type operationsCommandRunner func(context.Context, io.Reader, io.Writer) error

type localBackupFailureCategory string

const (
	localBackupFailureAuthConfig        localBackupFailureCategory = "auth-config"
	localBackupFailureRuntimeStart      localBackupFailureCategory = "runtime-start"
	localBackupFailureBackupExecute     localBackupFailureCategory = "backup-execute"
	localBackupFailureRuntimeStopOutput localBackupFailureCategory = "runtime-stop/output"
	localBackupFailureUnknown           localBackupFailureCategory = "unknown"
)

// localBackupStageError retains the original error for callers while giving
// the one-off entrypoint a closed, privacy-safe diagnostic vocabulary.
type localBackupStageError struct {
	category    localBackupFailureCategory
	backupStage backup.FailureStage
	err         error
}

func (err *localBackupStageError) Error() string {
	if err == nil || err.err == nil {
		return string(localBackupFailureUnknown)
	}
	return err.err.Error()
}

func (err *localBackupStageError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.err
}

func wrapLocalBackupFailure(category localBackupFailureCategory, err error) error {
	return wrapLocalBackupFailureWithStage(category, backup.FailureStageUnknown, err)
}

func wrapLocalBackupFailureWithStage(category localBackupFailureCategory, backupStage backup.FailureStage, err error) error {
	if err == nil {
		return nil
	}
	return &localBackupStageError{category: category, backupStage: backupStage, err: err}
}

func localBackupFailureCategoryValid(category localBackupFailureCategory) bool {
	switch category {
	case localBackupFailureAuthConfig, localBackupFailureRuntimeStart, localBackupFailureBackupExecute, localBackupFailureRuntimeStopOutput, localBackupFailureUnknown:
		return true
	default:
		return false
	}
}

func classifyLocalBackupFailure(err error) localBackupFailureCategory {
	var stageErr *localBackupStageError
	if errors.As(err, &stageErr) && localBackupFailureCategoryValid(stageErr.category) {
		return stageErr.category
	}
	return localBackupFailureUnknown
}

func formatLocalBackupFailureDiagnostic(err error) string {
	category := classifyLocalBackupFailure(err)
	diagnostic := "ERROR operations-backup-failure category=" + string(category)
	if category != localBackupFailureBackupExecute {
		return diagnostic
	}
	var stageErr *localBackupStageError
	if !errors.As(err, &stageErr) || stageErr.backupStage == "" || stageErr.backupStage == backup.FailureStageUnknown {
		return diagnostic
	}
	return diagnostic + " stage=" + string(stageErr.backupStage)
}

type localRestoreFailureCategory string

const (
	localRestoreFailureConfig   localRestoreFailureCategory = "config"
	localRestoreFailureLock     localRestoreFailureCategory = "lock"
	localRestoreFailureSource   localRestoreFailureCategory = "source"
	localRestoreFailureAssembly localRestoreFailureCategory = "assembly"
	localRestoreFailurePrepare  localRestoreFailureCategory = "prepare"
	localRestoreFailureDigest   localRestoreFailureCategory = "digest"
	localRestoreFailureCommit   localRestoreFailureCategory = "commit"
	localRestoreFailureTeardown localRestoreFailureCategory = "teardown"
	localRestoreFailureUnknown  localRestoreFailureCategory = "unknown"
)

// localRestoreStageError preserves the normal restore error for callers while
// giving the one-off command a closed, privacy-safe diagnostic vocabulary.
type localRestoreStageError struct {
	category    localRestoreFailureCategory
	prepareStep backup.RestorePrepareStep
	commitStep  backup.RestoreCommitStep
	err         error
}

func (err *localRestoreStageError) Error() string {
	if err == nil || err.err == nil {
		return string(localRestoreFailureUnknown)
	}
	return err.err.Error()
}

func (err *localRestoreStageError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.err
}

func wrapLocalRestoreFailure(category localRestoreFailureCategory, err error) error {
	if err == nil {
		return nil
	}
	return &localRestoreStageError{category: category, err: err}
}

func wrapLocalRestorePrepareFailure(err error) error {
	if err == nil {
		return nil
	}
	var prepareFailure *backup.RestorePrepareFailure
	if !errors.As(err, &prepareFailure) || !backup.RestorePrepareStepValid(prepareFailure.Step) {
		return wrapLocalRestoreFailure(localRestoreFailurePrepare, err)
	}
	return &localRestoreStageError{category: localRestoreFailurePrepare, prepareStep: prepareFailure.Step, err: err}
}

func wrapLocalRestoreCommitFailure(err error) error {
	if err == nil {
		return nil
	}
	var commitFailure *backup.RestoreCommitFailure
	if !errors.As(err, &commitFailure) || !backup.RestoreCommitStepValid(commitFailure.Step) {
		return wrapLocalRestoreFailure(localRestoreFailureCommit, err)
	}
	return &localRestoreStageError{category: localRestoreFailureCommit, commitStep: commitFailure.Step, err: err}
}

func joinLocalRestoreTeardownErrors(primary error, cleanup ...func() error) error {
	result := primary
	for _, close := range cleanup {
		if close == nil {
			continue
		}
		if cleanupErr := close(); cleanupErr != nil {
			result = errors.Join(result, wrapLocalRestoreFailure(localRestoreFailureTeardown, cleanupErr))
		}
	}
	return result
}

func localRestoreFailureCategoryValid(category localRestoreFailureCategory) bool {
	switch category {
	case localRestoreFailureConfig, localRestoreFailureLock, localRestoreFailureSource, localRestoreFailureAssembly, localRestoreFailurePrepare, localRestoreFailureDigest, localRestoreFailureCommit, localRestoreFailureTeardown, localRestoreFailureUnknown:
		return true
	default:
		return false
	}
}

func classifyLocalRestoreFailure(err error) localRestoreFailureCategory {
	var stageErr *localRestoreStageError
	if errors.As(err, &stageErr) && localRestoreFailureCategoryValid(stageErr.category) {
		return stageErr.category
	}
	return localRestoreFailureUnknown
}

func formatLocalRestoreFailureDiagnostic(err error) string {
	category := classifyLocalRestoreFailure(err)
	diagnostic := "ERROR operations-restore-failure category=" + string(category)
	var stageErr *localRestoreStageError
	if !errors.As(err, &stageErr) {
		return diagnostic
	}
	if category == localRestoreFailurePrepare && backup.RestorePrepareStepValid(stageErr.prepareStep) {
		return diagnostic + "\nERROR operations-restore-prepare step=" + string(stageErr.prepareStep)
	}
	if category == localRestoreFailureCommit && backup.RestoreCommitStepValid(stageErr.commitStep) {
		return diagnostic + "\nERROR operations-restore-commit step=" + string(stageErr.commitStep)
	}
	return diagnostic
}

func operationsFailureDiagnostic(args []string, err error) (string, bool) {
	if err == nil || len(args) == 0 {
		return "", false
	}
	if errors.Is(err, errOperationsMultiTenancy) {
		return "ERROR operations-" + args[0] + " " + operationsMultiTenancyMessage, true
	}
	if args[0] == "restore" {
		return formatLocalRestoreFailureDiagnostic(err), true
	}
	if args[0] == "status" || args[0] == "unblock-mailbox" || args[0] == "admit-device" || args[0] == "remove-device" || args[0] == "migrate" || args[0] == "tenant-export" || args[0] == "tenant-import" || args[0] == "tenant-remove-moved" || args[0] == "tenant-key" {
		// These commands return only fixed, name-free messages (migrate maps
		// its failures through operationsMigrateFailure, tenant-export and
		// tenant-import through operationsTenantArchiveFailure,
		// tenant-remove-moved through operationsTenantRemoveFailure).
		return "ERROR operations-" + args[0] + " " + err.Error(), true
	}
	if args[0] != "backup" {
		return "", false
	}
	return formatLocalBackupFailureDiagnostic(err), true
}

type operationsCommandRunners struct {
	erase                operationsCommandRunner
	attestExternalCopies operationsCommandRunner
	status               func(context.Context, io.Writer) error
	unblock              func(context.Context, operationsUnblockTarget, io.Writer) error
	admitDevice          func(context.Context, *account.PersonID, io.Writer) error
	removeDevice         func(context.Context, identity.DeviceID, io.Writer) error
	migrate              func(context.Context, io.Writer) error
	tenantExport         func(context.Context, tenant.ID, string, io.Writer) error
	tenantImport         func(context.Context, string, io.Writer) error
	tenantRemoveMoved    func(context.Context, tenant.ID, string, tenantRemoveConfirmation, io.Writer) error
	tenantKeyRewrap      func(context.Context, *tenant.ID, io.Writer) error
	tenantKeyRotate      func(context.Context, *tenant.ID, io.Writer) error
}

func runOperationsCommandWithTerminalInput(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, isTerminal func(io.Reader) bool, openTerminal func() (io.ReadCloser, error)) error {
	return runOperationsCommandWithTerminalInputAndRunners(ctx, args, stdin, stdout, isTerminal, openTerminal, operationsCommandRunners{
		erase:                runLocalErase,
		attestExternalCopies: runLocalExternalCopyAttestation,
		status:               runLocalMailboxStatus,
		unblock:              runLocalUnblockMailbox,
		admitDevice:          runLocalAdmitDevice,
		removeDevice:         runLocalRemoveDevice,
		migrate:              runLocalMigrate,
		tenantExport:         runLocalTenantExport,
		tenantImport:         runLocalTenantImport,
		tenantRemoveMoved:    runLocalTenantRemoveMoved,
		tenantKeyRewrap:      runLocalTenantKeyRewrap,
		tenantKeyRotate:      runLocalTenantKeyRotate,
	})
}

func runOperationsCommandWithTerminalInputAndRunners(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, isTerminal func(io.Reader) bool, openTerminal func() (io.ReadCloser, error), runners operationsCommandRunners) error {
	if ctx == nil || stdin == nil || stdout == nil || isTerminal == nil || openTerminal == nil || len(args) == 0 {
		return errors.New("operations command is unavailable")
	}
	if singleModeOperations[args[0]] && operationsTenancyIsMulti() {
		return errOperationsMultiTenancy
	}
	switch args[0] {
	case "backup":
		if len(args) != 1 {
			return errors.New("usage: operations backup")
		}
	case "erase":
		if len(args) != 1 {
			return errors.New("usage: operations erase")
		}
		if !isTerminal(stdin) || !isOutputTerminal(stdout) {
			return errors.New("erase requires an interactive terminal")
		}
		terminal, err := openTerminal()
		if err != nil {
			return errors.New("erase requires an interactive terminal")
		}
		operationErr := runners.erase(ctx, terminal, stdout)
		return joinOperationTeardownErrors(operationErr, terminal.Close)
	case "attest-external-copies":
		if len(args) != 1 {
			return errors.New("usage: operations attest-external-copies")
		}
		if !isTerminal(stdin) || !isOutputTerminal(stdout) {
			return errors.New("external copy attestation requires an interactive terminal")
		}
		terminal, err := openTerminal()
		if err != nil {
			return errors.New("external copy attestation requires an interactive terminal")
		}
		operationErr := runners.attestExternalCopies(ctx, terminal, stdout)
		return joinOperationTeardownErrors(operationErr, terminal.Close)
	case "status":
		if len(args) != 1 {
			return errors.New(operationsStatusUsage)
		}
		if runners.status == nil {
			return errors.New("operations command is unavailable")
		}
		return runners.status(ctx, stdout)
	case "unblock-mailbox":
		target, err := parseOperationsUnblockTarget(args[1:])
		if err != nil {
			return err
		}
		if runners.unblock == nil {
			return errors.New("operations command is unavailable")
		}
		return runners.unblock(ctx, target, stdout)
	case "admit-device":
		person, err := parseOperationsPerson(args[1:])
		if err != nil {
			return err
		}
		if runners.admitDevice == nil {
			return errors.New("operations command is unavailable")
		}
		return runners.admitDevice(ctx, person, stdout)
	case "remove-device":
		device, err := parseOperationsDeviceID(args[1:])
		if err != nil {
			return err
		}
		if runners.removeDevice == nil {
			return errors.New("operations command is unavailable")
		}
		return runners.removeDevice(ctx, device, stdout)
	case "migrate":
		if len(args) != 1 {
			return errors.New(operationsMigrateUsage)
		}
		if runners.migrate == nil {
			return errors.New("operations command is unavailable")
		}
		return runners.migrate(ctx, stdout)
	case "tenant-export":
		id, out, err := parseOperationsTenantExport(args[1:])
		if err != nil {
			return err
		}
		if runners.tenantExport == nil {
			return errors.New("operations command is unavailable")
		}
		return runners.tenantExport(ctx, id, out, stdout)
	case "tenant-import":
		in, err := parseOperationsTenantImport(args[1:])
		if err != nil {
			return err
		}
		if runners.tenantImport == nil {
			return errors.New("operations command is unavailable")
		}
		return runners.tenantImport(ctx, in, stdout)
	case "tenant-key":
		action, id, err := parseOperationsTenantKey(args[1:])
		if err != nil {
			return err
		}
		run := runners.tenantKeyRewrap
		if action == "rotate" {
			run = runners.tenantKeyRotate
		}
		if run == nil {
			return errors.New("operations command is unavailable")
		}
		return run(ctx, id, stdout)
	case "tenant-remove-moved":
		id, origin, confirmation, err := parseOperationsTenantRemoveMoved(args[1:])
		if err != nil {
			return err
		}
		if runners.tenantRemoveMoved == nil {
			return errors.New("operations command is unavailable")
		}
		return runners.tenantRemoveMoved(ctx, id, origin, confirmation, stdout)
	case "restore":
		if len(args) != 1 && !(len(args) == 5 && args[1] == "--backup" && args[3] == "--digest") {
			return wrapLocalRestoreFailure(localRestoreFailureConfig, errors.New("usage: operations restore [--backup PATH --digest DIGEST]"))
		}
		if !isTerminal(stdin) || !isOutputTerminal(stdout) {
			return wrapLocalRestoreFailure(localRestoreFailureConfig, errors.New("restore requires an interactive terminal"))
		}
		path, digest := "", ""
		if len(args) == 5 {
			path, digest = args[2], args[4]
		}
		return runLocalRestore(ctx, stdin, stdout, path, digest)
	default:
		return errors.New("unknown operations command")
	}
	return runLocalBackup(ctx, stdout)
}

const externalCopyAttestationConfirmation = "ATTEST ALL EXTERNAL BACKUPS COPIED KEYS AND IMMUTABLE SNAPSHOTS ARE DELETED"

func runLocalExternalCopyAttestation(ctx context.Context, terminal io.Reader, stdout io.Writer) (err error) {
	if ctx == nil || terminal == nil || stdout == nil {
		return errors.New("external copy attestation is unavailable")
	}
	_, _ = fmt.Fprintf(stdout, "Type %s to continue: ", externalCopyAttestationConfirmation)
	confirmation, err := readRequiredTerminalLine(bufio.NewReader(terminal))
	if err != nil || confirmation != externalCopyAttestationConfirmation {
		return errors.New("external copy attestation mismatch")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.DataDir == "" {
		return errors.New("external copy attestation maintenance lock is unavailable")
	}
	lease, err := lifecycle.AcquireMaintenanceLease(ctx, filepath.Join(cfg.DataDir, "maintenance.lock"))
	if err != nil {
		return err
	}
	defer func() { err = joinOperationTeardownErrors(err, lease.Release) }()
	if err := attestExternalCopiesWithoutNode(ctx, cfg); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "state=external_copies_cleared")
	return err
}

// attestExternalCopiesWithoutNode is deliberately independent of
// initializeNode: post-erase attestation runs after the mail database and
// normal Node account runtime have been deleted. The encrypted recovery
// envelope supplies the account binding and the local maintenance lease plus
// exact terminal phrase supply the operator's local authorization.
func attestExternalCopiesWithoutNode(ctx context.Context, cfg config.Config) (err error) {
	if ctx == nil || ctx.Err() != nil || cfg.DataDir == "" || cfg.BackupKeyFile == "" {
		return errors.New("external copy attestation is unavailable")
	}
	root, err := keyForExternalRecovery(cfg.BackupKeyFile)
	if err != nil {
		return errors.New("external recovery authority is unavailable")
	}
	defer wipeBytes(root[:])
	recoveryPath := filepath.Join(cfg.DataDir, "erase-recovery", "active.state")
	recovery, err := secrets.NewFileErasureRecoveryStore(recoveryPath, root)
	if err != nil {
		return errors.New("external recovery authority is unavailable")
	}
	defer func() { err = joinOperationTeardownErrors(err, recovery.Close) }()
	value, err := recovery.Load(ctx)
	if err != nil || value.AccountID.IsZero() || value.TargetHandle == [32]byte{} || value.Credential == [32]byte{} || value.Generation == 0 {
		return errors.New("external recovery authority is unavailable")
	}
	defer func() { value = secrets.ErasureRecovery{} }()
	checkpointKey := root
	checkpoint, err := lifecycle.NewFileCheckpointJournal(filepath.Join(cfg.DataDir, "cleanup-checkpoint", "state"), checkpointKey)
	if err != nil {
		return errors.New("cleanup checkpoint authority is unavailable")
	}
	defer func() { err = joinOperationTeardownErrors(err, checkpoint.Close) }()
	outer, err := checkpoint.Load()
	// Standalone attestation is only valid in the post-purge, pre-acknowledged
	// window. An acknowledged checkpoint has already completed the external
	// obligation protocol and must not be replayed as a fresh attestation.
	if err != nil || outer == nil || outer.Phase != lifecycle.PhasePurged || outer.AccountID != value.AccountID || outer.TargetHandle != value.TargetHandle || outer.Generation != value.Generation || outer.ResultDigest == [32]byte{} {
		return errors.New("cleanup checkpoint authority is unavailable")
	}
	obligationPath := filepath.Join(cfg.DataDir, "receipts", "external-copies.state")
	obligations, err := backup.NewFileExternalCopyObligations(obligationPath, root)
	if err != nil {
		return errors.New("external copy obligation is unavailable")
	}
	defer func() { err = joinOperationTeardownErrors(err, obligations.Close) }()
	latest, err := obligations.Latest(ctx, value.AccountID)
	if err != nil || latest.BackupID == [16]byte{} || (latest.ContainerDigest == [32]byte{}) != (latest.ManifestDigest == [32]byte{}) {
		return errors.New("external copy obligation is unavailable")
	}
	if latest.ContainerDigest == [32]byte{} && latest.ManifestDigest == [32]byte{} {
		if outer.BackupReceiptPresent {
			return errors.New("external copy attestation is unavailable")
		}
		if outer.BackupRevision != latest.Revision || outer.BackupID != latest.BackupID {
			return errors.New("external copy attestation is unavailable")
		}
		if err := obligations.AttestReservationDeletedAt(ctx, value.AccountID, backup.ExternalCopyReservation{Revision: latest.Revision, ID: latest.BackupID}, time.Now().UTC()); err != nil {
			return errors.New("external copy attestation is unavailable")
		}
	} else {
		if !outer.BackupReceiptPresent {
			return errors.New("external copy attestation is unavailable")
		}
		receipt := backup.Receipt{ContainerDigest: latest.ContainerDigest, ManifestDigest: latest.ManifestDigest}
		if outer.BackupRevision != latest.Revision || outer.BackupID != latest.BackupID || outer.BackupContainerDigest != receipt.ContainerDigest || outer.BackupManifestDigest != receipt.ManifestDigest {
			return errors.New("external copy attestation is unavailable")
		}
		if err := obligations.AttestDeleted(ctx, value.AccountID, receipt, latest.Revision); err != nil {
			return errors.New("external copy attestation is unavailable")
		}
	}
	return nil
}

func readRequiredTerminalLine(reader *bufio.Reader) (string, error) {
	if reader == nil {
		return "", errors.New("terminal input is unavailable")
	}
	line, err := reader.ReadString('\n')
	if err != nil || !strings.HasSuffix(line, "\n") {
		return "", errors.New("terminal input is unavailable")
	}
	return strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), nil
}

func runLocalBackup(ctx context.Context, stdout io.Writer) (err error) {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	resources, err := initializeNode(ctx, cfg)
	if err != nil {
		return err
	}
	resourcesSafeToClose := true
	defer func() {
		if resourcesSafeToClose {
			err = joinOperationTeardownErrors(err, resources.Close)
		}
	}()
	if resources.operations == nil || resources.repository == nil {
		return errors.New("node operations are unavailable")
	}
	account, err := resources.repository.LoadRuntimeAccount(ctx)
	if err != nil {
		return errors.New("node account is unavailable")
	}
	gate, err := localBackupRestoreGate(ctx, resources, cfg, newProductionRestoreReadiness)
	if err != nil {
		return err
	}
	defer func() {
		if !resourcesSafeToClose {
			return
		}
		if closer, ok := gate.(interface{ Close() error }); ok {
			err = joinOperationTeardownErrors(err, closer.Close)
		}
	}()
	if err := gate.Ready(ctx); err != nil {
		return wrapLocalBackupFailure(localBackupFailureRuntimeStart, err)
	}
	if err := configureLocalOperationsClientAuth(ctx, resources, cfg); err != nil {
		return wrapLocalBackupFailure(localBackupFailureAuthConfig, err)
	}
	stopRuntime, err := startLocalOperationsRuntime(ctx, resources)
	if err != nil {
		var lifecycleErr localRuntimeLifecycleError
		if errors.As(err, &lifecycleErr) && !lifecycleErr.joined {
			// The worker ignored cancellation. Borrowed repository/attachment
			// owners must remain live until that worker unwinds; leaking this
			// process-local graph is safer than closing it underneath the worker.
			resourcesSafeToClose = false
		}
		return wrapLocalBackupFailure(localBackupFailureRuntimeStart, err)
	}
	result, err := resources.operations.Backup(ctx, account)
	stopErr := stopRuntime()
	if operationErr := finishLocalBackupOperation(err, stopErr, &resourcesSafeToClose); operationErr != nil {
		category := localBackupFailureBackupExecute
		if stopErr != nil {
			category = localBackupFailureRuntimeStopOutput
		}
		return wrapLocalBackupFailureWithStage(category, backup.ClassifyBackupFailure(operationErr), operationErr)
	}
	_, err = fmt.Fprintf(stdout, "state=%s completed_at=%s\n", result.State, result.CompletedAt)
	return wrapLocalBackupFailure(localBackupFailureRuntimeStopOutput, err)
}

func localBackupRestoreGate(ctx context.Context, resources nodeResources, cfg config.Config, constructor func(context.Context, nodeResources, config.Config) (restoreReadiness, error)) (restoreReadiness, error) {
	gate, err := constructor(ctx, resources, cfg)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("node restore gate is unavailable: %w", err)
		}
		return nil, errors.New("node restore gate is unavailable")
	}
	return gate, nil
}

func configureLocalOperationsClientAuth(ctx context.Context, resources nodeResources, cfg config.Config) error {
	clientAuth := &deferredClientAuth{}
	if err := clientAuth.Configure(ctx, resources, cfg); err != nil {
		return err
	}
	return publishLocalOperationsClientAuthority(resources, clientAuth)
}

func publishLocalOperationsClientAuthority(resources nodeResources, clientAuth *deferredClientAuth) error {
	if resources.clientAPI == nil || clientAuth == nil {
		return errors.New("node client API assembly is unavailable")
	}
	if clientAuth.MutationAuthority() == nil {
		return errors.New("node mutation authority is unavailable")
	}
	resources.clientAPI.SetMutationAuthority(clientAuth.MutationAuthority())
	return nil
}

const localRuntimeJoinTimeout = 5 * time.Second

// localRuntimeLifecycleError distinguishes a bounded failed join from a
// normal runtime error. Callers must not close borrowed dependencies when the
// worker is still unwinding.
type localRuntimeLifecycleError struct {
	err    error
	joined bool
}

func (err localRuntimeLifecycleError) Error() string { return err.err.Error() }
func (err localRuntimeLifecycleError) Unwrap() error { return err.err }

func joinLocalRuntime(done <-chan error) (error, bool) {
	if done == nil {
		return localRuntimeLifecycleError{err: errors.New("node operations runtime is unavailable"), joined: false}, false
	}
	timer := time.NewTimer(localRuntimeJoinTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			return localRuntimeLifecycleError{err: err, joined: true}, true
		}
		return nil, true
	case <-timer.C:
		return localRuntimeLifecycleError{err: errors.New("node operations runtime did not stop"), joined: false}, false
	}
}

// finishLocalBackupOperation inspects both outcomes before deciding whether
// borrowed dependencies may close. A backup failure never permits us to skip
// a failed worker join or discard either cause.
func finishLocalBackupOperation(backupErr, stopErr error, resourcesSafeToClose *bool) error {
	if stopErr != nil && resourcesSafeToClose != nil {
		var lifecycleErr localRuntimeLifecycleError
		if errors.As(stopErr, &lifecycleErr) && !lifecycleErr.joined {
			*resourcesSafeToClose = false
		}
	}
	if backupErr != nil || stopErr != nil {
		return errors.Join(backupErr, stopErr)
	}
	return nil
}

// startLocalOperationsRuntime brings up the same runtime/attachment owners as
// the daemon, but deliberately opens no HTTP listeners. Backup's coordinator
// therefore receives a real quiesce lease rather than the not-running runtime
// sentinel used by offline erase recovery.
func startLocalOperationsRuntime(ctx context.Context, resources nodeResources) (func() error, error) {
	if ctx == nil || resources.runtime == nil || resources.attachments == nil {
		return nil, errors.New("node operations runtime is unavailable")
	}
	// The 30-second bound applies only to becoming ready. Once ready, the
	// runtime context remains owned by the backup operation until its caller
	// explicitly releases it; a large dump must never be canceled at 30s.
	runtimeCtx, cancel := context.WithCancel(ctx)
	readinessCtx, cancelReadiness := context.WithTimeout(ctx, 30*time.Second)
	defer cancelReadiness()
	done := startNodeRuntime(runtimeCtx, resources.runtime)
	wait := time.NewTicker(25 * time.Millisecond)
	defer wait.Stop()
	for {
		if err := resources.runtime.Ready(readinessCtx); err == nil {
			if err := resources.attachments.Ready(readinessCtx); err == nil {
				return func() error {
					cancel()
					runtimeErr, joined := joinLocalRuntime(done)
					if !joined {
						return localRuntimeLifecycleError{err: runtimeErr, joined: false}
					}
					return runtimeErr
				}, nil
			}
		}
		select {
		case err := <-done:
			cancel()
			if err != nil && !errors.Is(err, context.Canceled) {
				return nil, errors.New("node operations runtime is unavailable")
			}
			return nil, errors.New("node operations runtime is unavailable")
		case <-readinessCtx.Done():
			cancel()
			runtimeErr, joined := joinLocalRuntime(done)
			if !joined {
				return nil, localRuntimeLifecycleError{err: runtimeErr, joined: false}
			}
			return nil, errors.New("node operations runtime is unavailable")
		case <-wait.C:
		}
	}
}

func isOutputTerminal(writer io.Writer) bool {
	file, ok := writer.(*os.File)
	if !ok {
		// Deterministic callers may provide an in-memory writer; the production
		// entrypoint always passes os.Stdout and is checked by ioctl below.
		return true
	}
	_, err := unix.IoctlGetWinsize(int(file.Fd()), unix.TIOCGWINSZ)
	return err == nil
}

func runLocalErase(ctx context.Context, terminal io.Reader, stdout io.Writer) (err error) {
	// The daemon owns the authenticated saga. This local command only reaches
	// it through the same production operation graph after an exact phrase read
	// from the controlling terminal. No argv or piped value can authorize it.
	_, _ = fmt.Fprintf(stdout, "Type %s to continue: ", clientapi.EraseConfirmation)
	confirmation, err := readEraseConfirmation(terminal)
	if err != nil || confirmation != clientapi.EraseConfirmation {
		return errors.New("erase confirmation mismatch")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	resources, err := initializeNode(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { err = joinOperationTeardownErrors(err, resources.Close) }()
	if resources.operations == nil || resources.repository == nil {
		return errors.New("node operations are unavailable")
	}
	account, err := resources.repository.LoadRuntimeAccount(ctx)
	if err != nil {
		return errors.New("node account is unavailable")
	}
	result, err := resources.operations.Erase(ctx, account)
	if len(result.CentralLinkDeletionOrder) > 0 {
		_, _ = fmt.Fprint(stdout, centralLinkDeletionInstruction(result.CentralLinkDeletionOrder))
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "state=%s\n", result.State)
	return err
}

func openTerminalInput() (io.ReadCloser, error) {
	return os.OpenFile("/dev/tty", os.O_RDWR, 0)
}

func readEraseConfirmation(reader io.Reader) (string, error) {
	if reader == nil {
		return "", errors.New("erase confirmation is unavailable")
	}
	line, err := bufio.NewReader(reader).ReadString('\n')
	if err != nil || !strings.HasSuffix(line, "\n") {
		return "", errors.New("erase confirmation is unavailable")
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if line != clientapi.EraseConfirmation {
		return "", errors.New("erase confirmation mismatch")
	}
	return line, nil
}

func runLocalRestore(ctx context.Context, stdin io.Reader, stdout io.Writer, suppliedPath string, suppliedDigest string) (err error) {
	if ctx == nil {
		return wrapLocalRestoreFailure(localRestoreFailureConfig, errors.New("restore context is unavailable"))
	}
	if ctx.Err() != nil {
		return wrapLocalRestoreFailure(localRestoreFailureUnknown, ctx.Err())
	}
	cfg, err := config.Load()
	if err != nil {
		return wrapLocalRestoreFailure(localRestoreFailureConfig, err)
	}
	if cfg.DataDir == "" {
		return wrapLocalRestoreFailure(localRestoreFailureLock, errors.New("restore maintenance lock is unavailable"))
	}
	maintenanceLease, err := lifecycle.AcquireMaintenanceLease(ctx, filepath.Join(cfg.DataDir, "maintenance.lock"))
	if err != nil {
		return wrapLocalRestoreFailure(localRestoreFailureLock, err)
	}
	defer func() { err = joinLocalRestoreTeardownErrors(err, maintenanceLease.Release) }()
	path, digest := suppliedPath, suppliedDigest
	reader := bufio.NewReader(stdin)
	if path == "" {
		_, _ = fmt.Fprint(stdout, "Backup path: ")
		path, err = readExactLine(reader)
		if err != nil {
			return wrapLocalRestoreFailure(localRestoreFailureSource, errors.New("restore backup path is unavailable"))
		}
	}
	if digest == "" {
		_, _ = fmt.Fprint(stdout, "Backup SHA-256: ")
		digest, err = readExactLine(reader)
		if err != nil {
			return wrapLocalRestoreFailure(localRestoreFailureDigest, errors.New("restore digest is unavailable"))
		}
	}
	_, _ = fmt.Fprint(stdout, "Type the exact backup digest to restore: ")
	confirmation, err := readExactLine(reader)
	if err != nil || confirmation != digest {
		return wrapLocalRestoreFailure(localRestoreFailureDigest, errors.New("restore digest confirmation mismatch"))
	}
	if !restoreBackupPathAllowed(path, cfg.BackupRoot) {
		return wrapLocalRestoreFailure(localRestoreFailureSource, errors.New("restore backup path is invalid"))
	}
	if len(digest) != sha256.Size*2 {
		return wrapLocalRestoreFailure(localRestoreFailureDigest, errors.New("restore digest is invalid"))
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return wrapLocalRestoreFailure(localRestoreFailureDigest, errors.New("restore digest is invalid"))
	}
	source, actualDigest, err := openImmutableRestoreSource(ctx, path, cfg.BackupRoot)
	if err != nil {
		return wrapLocalRestoreFailure(localRestoreFailureSource, errors.New("restore container is unavailable"))
	}
	defer func() { err = joinLocalRestoreTeardownErrors(err, source.File.Close) }()
	if hex.EncodeToString(actualDigest[:]) != strings.ToLower(digest) {
		return wrapLocalRestoreFailure(localRestoreFailureDigest, errors.New("restore digest mismatch"))
	}
	assembly, err := newOfflineRestoreAssembly(ctx, cfg)
	if err != nil {
		return wrapLocalRestoreFailure(localRestoreFailureAssembly, err)
	}
	defer func() { err = joinLocalRestoreTeardownErrors(err, assembly.Close) }()
	prepared, err := assembly.coordinator.Prepare(ctx, backup.FileDescriptorSource{File: source.File})
	if err != nil {
		return wrapLocalRestorePrepareFailure(fmt.Errorf("offline restore rejected: %w", err))
	}
	if err := requireRestoreDigest(actualDigest, prepared.ContainerDigest()); err != nil {
		return wrapLocalRestoreFailure(localRestoreFailureDigest, joinLocalRestoreTeardownErrors(err, func() error { return prepared.Abort(ctx) }))
	}
	if err := prepared.Commit(ctx); err != nil {
		return wrapLocalRestoreCommitFailure(err)
	}
	_, err = fmt.Fprintln(stdout, "state=restored")
	return wrapLocalRestoreFailure(localRestoreFailureTeardown, err)
}

func restoreBackupPathAllowed(path, root string) bool {
	if path == "" || root == "" || !filepath.IsAbs(path) || !filepath.IsAbs(root) || filepath.Clean(path) != path || filepath.Clean(root) != root || filepath.Base(path) == "" || filepath.Base(path) == "." || filepath.Base(path) == ".." {
		return false
	}
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != "." && relative != ".." && !strings.Contains(relative, string(filepath.Separator)) && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func requireRestoreDigest(confirmed, authenticated [32]byte) error {
	if confirmed == [32]byte{} || authenticated == [32]byte{} || confirmed != authenticated {
		return errors.New("restore digest changed during authentication")
	}
	return nil
}

// digestRestoreContainer hashes the exact mounted ciphertext bytes selected by
// the operator before any stage or database is opened. The coordinator then
// independently authenticates the same container and manifest, so a copied,
// truncated, or substituted path cannot be accepted by digest alone.
func digestRestoreContainer(ctx context.Context, path string) ([32]byte, error) {
	source, digest, err := openImmutableRestoreSource(ctx, path, filepath.Dir(path))
	if source.File != nil {
		_ = source.File.Close()
	}
	return digest, err
}

type immutableRestoreSource struct{ File *os.File }

func openImmutableRestoreSource(ctx context.Context, path, root string) (immutableRestoreSource, [32]byte, error) {
	var digest [32]byte
	if ctx == nil || ctx.Err() != nil {
		return immutableRestoreSource{}, digest, context.Canceled
	}
	if !filepath.IsAbs(path) || !filepath.IsAbs(root) || filepath.Clean(path) != path || filepath.Clean(root) != root || filepath.Dir(path) != root {
		return immutableRestoreSource{}, digest, errors.New("restore container is unavailable")
	}
	parentFD, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return immutableRestoreSource{}, digest, errors.New("restore container is unavailable")
	}
	defer unix.Close(parentFD)
	fd, err := unix.Openat(parentFD, filepath.Base(path), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return immutableRestoreSource{}, digest, errors.New("restore container is unavailable")
	}
	file := os.NewFile(uintptr(fd), "plainpost-restore-source")
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&0o777 != 0o600 || stat.Nlink != 1 || stat.Size <= 0 || stat.Size > 512<<20 {
		_ = file.Close()
		return immutableRestoreSource{}, digest, errors.New("restore container is unavailable")
	}
	hash := sha256.New()
	if _, err := io.CopyBuffer(hash, file, make([]byte, 32<<10)); err != nil {
		_ = file.Close()
		return immutableRestoreSource{}, digest, errors.New("restore container is unavailable")
	}
	copy(digest[:], hash.Sum(nil))
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return immutableRestoreSource{}, [32]byte{}, errors.New("restore container is unavailable")
	}
	return immutableRestoreSource{File: file}, digest, nil
}

type offlineRestoreAssembly struct {
	coordinator *backup.RestoreCoordinator
	repository  *postgres.Repository
	secrets     *secrets.PostgresSecretStore
	journal     *backup.FileRestoreJournal
	references  *backup.FileReferenceStore
	stages      *backup.FilesystemRestoreStages
	evidence    *backup.FileOfflineDeletionEvidence
}

func newProductionOfflineRestoreCoordinator(dependencies backup.OfflineRestoreCoordinatorDependencies) (*backup.RestoreCoordinator, error) {
	dependencies.PostgreSQLMajor = backup.SupportedPostgreSQLMajor
	return backup.NewOfflineRestoreCoordinator(dependencies)
}

func (assembly *offlineRestoreAssembly) Close() (err error) {
	if assembly == nil {
		return nil
	}
	if assembly.stages != nil {
		err = joinOperationTeardownErrors(err, assembly.stages.Close)
	}
	if assembly.references != nil {
		err = joinOperationTeardownErrors(err, assembly.references.Close)
	}
	if assembly.journal != nil {
		err = joinOperationTeardownErrors(err, assembly.journal.Close)
	}
	if assembly.evidence != nil {
		err = joinOperationTeardownErrors(err, assembly.evidence.Close)
	}
	if assembly.secrets != nil {
		assembly.secrets.Close()
	}
	if assembly.repository != nil {
		assembly.repository.Close()
	}
	return err
}

// newOfflineRestoreAssembly is the one production restore construction path.
// It opens only local PostgreSQL and mounted secret files; no Runtime, client
// API, provider session, or network-backed client is started by this command.
func newOfflineRestoreAssembly(ctx context.Context, cfg config.Config) (*offlineRestoreAssembly, error) {
	if !cfg.Production || cfg.RestoreAdminDatabaseURLFile == "" || cfg.RestoreStageDatabaseURLFile == "" || cfg.BackupKeyFile == "" {
		return nil, errors.New("offline restore authority is unavailable")
	}
	// Resolve the durable active references before opening PostgreSQL or
	// loading activation/gates. A second restore must never trust the mounted
	// URL until the reference authority has selected the current resource pair.
	active, err := resolveOfflineRestoreReferences(ctx, cfg)
	if err != nil {
		return nil, err
	}
	databaseURL := ""
	if active.Database != "active" {
		databaseURL, err = restoredDatabaseURL(cfg, active.Database)
	} else {
		databaseURLBytes, readErr := os.ReadFile(cfg.DatabaseURLFile)
		err = readErr
		if err == nil {
			databaseURL = strings.TrimSpace(string(databaseURLBytes))
			for i := range databaseURLBytes {
				databaseURLBytes[i] = 0
			}
		}
	}
	if err != nil || databaseURL == "" {
		return nil, errors.New("offline restore database authority is unavailable")
	}
	repository, err := postgres.OpenProduction(ctx, databaseURL)
	if err != nil {
		return nil, errors.New("offline restore database authority is unavailable")
	}
	source, release, err := installationMasterKeys(ctx, cfg, repository)
	if err != nil {
		repository.Close()
		return nil, errors.New("offline restore key authority is unavailable")
	}
	// The store copies the keys when it opens; the provider's copy goes now.
	store, err := repository.NewSecretStore(ctx, source, secrets.StoreOptions{})
	release()
	if err != nil {
		repository.Close()
		return nil, errors.New("offline restore key authority is unavailable")
	}
	installation, err := enrollment.NewPostgresInstallationStateStore(store)
	if err != nil {
		store.Close()
		repository.Close()
		return nil, errors.New("offline restore installation authority is unavailable")
	}
	state, err := installation.LoadOrInitialize(ctx)
	if err != nil || state.Active == nil {
		store.Close()
		repository.Close()
		return nil, errors.New("offline restore activation authority is unavailable")
	}
	keyBytes, err := os.ReadFile(cfg.BackupKeyFile)
	defer func() {
		for i := range keyBytes {
			keyBytes[i] = 0
		}
	}()
	if err != nil || len(keyBytes) != 32 {
		store.Close()
		repository.Close()
		return nil, errors.New("offline restore backup key is unavailable")
	}
	var key [32]byte
	copy(key[:], keyBytes)
	defer func() {
		for i := range key {
			key[i] = 0
		}
	}()
	authority, err := backup.CurrentNodeSchemaAuthority()
	if err != nil {
		store.Close()
		repository.Close()
		return nil, errors.New("offline restore schema authority is unavailable")
	}
	stages, err := newProductionRestoreStages(ctx, cfg)
	if err != nil {
		store.Close()
		repository.Close()
		return nil, errors.New("offline restore attachment authority is unavailable")
	}
	refsDir := filepath.Join(cfg.DataDir, "restore-references")
	if err := os.MkdirAll(refsDir, 0o700); err != nil {
		stages.Close()
		store.Close()
		repository.Close()
		return nil, errors.New("offline restore reference authority is unavailable")
	}
	databaseRef, attachmentRef := filepath.Join(refsDir, "database"), filepath.Join(refsDir, "attachments")
	for _, reference := range []string{databaseRef, attachmentRef} {
		info, statErr := os.Stat(reference)
		if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			stages.Close()
			store.Close()
			repository.Close()
			return nil, errors.New("offline restore reference authority is unavailable")
		}
	}
	references, err := backup.NewFileReferenceStore(databaseRef, attachmentRef)
	if err != nil {
		stages.Close()
		store.Close()
		repository.Close()
		return nil, errors.New("offline restore reference authority is unavailable")
	}
	journalParent := filepath.Join(cfg.DataDir, "restore-journal")
	if err := os.MkdirAll(journalParent, 0o700); err != nil {
		references.Close()
		stages.Close()
		store.Close()
		repository.Close()
		return nil, errors.New("offline restore journal authority is unavailable")
	}
	journal, err := backup.NewFileRestoreJournal(filepath.Join(journalParent, "state"), key)
	if err != nil {
		references.Close()
		stages.Close()
		store.Close()
		repository.Close()
		return nil, errors.New("offline restore journal authority is unavailable")
	}
	activation := backup.ActivationIdentity{AccountID: state.Active.AccountID, NodeID: state.Active.NodeID, TrustEpoch: state.Active.TrustEpoch, TrustCommitDigest: state.Active.TrustCommitDigest, NodeSchemaVersion: authority.Version}
	evidence, evidenceErr := backup.NewFileOfflineDeletionEvidence(filepath.Join(cfg.DataDir, "deletion-attestation", "state"), key)
	if evidenceErr != nil {
		journal.Close()
		references.Close()
		stages.Close()
		store.Close()
		repository.Close()
		return nil, errors.New("offline restore deletion evidence is unavailable")
	}
	coordinator, err := newProductionOfflineRestoreCoordinator(backup.OfflineRestoreCoordinatorDependencies{Key: fileBackupKey{path: cfg.BackupKeyFile}, Activation: activation, MaxPayloadBytes: backupLimitsOrMinimum(cfg).PayloadBytes, Authority: authority, Reader: backup.NewFileRestoreReader(), Stages: stages, References: references, Journal: journal, DeletionEvidence: evidence})
	if err != nil {
		evidence.Close()
		journal.Close()
		references.Close()
		stages.Close()
		store.Close()
		repository.Close()
		return nil, errors.New("offline restore coordinator is unavailable")
	}
	return &offlineRestoreAssembly{coordinator: coordinator, repository: repository, secrets: store, journal: journal, references: references, stages: stages, evidence: evidence}, nil
}

func resolveOfflineRestoreReferences(ctx context.Context, cfg config.Config) (backup.ActiveReferences, error) {
	if ctx == nil || ctx.Err() != nil || cfg.DataDir == "" {
		return backup.ActiveReferences{}, errors.New("offline restore reference authority is unavailable")
	}
	refsDir := filepath.Join(cfg.DataDir, "restore-references")
	store, err := backup.NewFileReferenceStore(filepath.Join(refsDir, "database"), filepath.Join(refsDir, "attachments"))
	if err != nil {
		return backup.ActiveReferences{}, errors.New("offline restore reference authority is unavailable")
	}
	defer store.Close()
	active, err := store.Current(ctx)
	if err != nil {
		return backup.ActiveReferences{}, errors.New("offline restore reference authority is unavailable")
	}
	return active, nil
}

type deletionGateAdapter struct {
	central    lifecycle.DeletionAuthority
	capability lifecycle.Capability
}

func (gate deletionGateAdapter) Check(ctx context.Context) (bool, error) {
	if gate.central == nil {
		return false, errors.New("offline restore deletion authority is unavailable")
	}
	directive, found, err := gate.central.Check(ctx, gate.capability)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	return directive.Status == lifecycle.StatusPending || directive.Status == lifecycle.StatusErased, nil
}

func readExactLine(reader *bufio.Reader) (string, error) {
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), nil
}
