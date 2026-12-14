package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestRestoreCommitRequiresCoordinatorDigestMatch(t *testing.T) {
	confirmed := sha256.Sum256([]byte("confirmed"))
	prepared := sha256.Sum256([]byte("different"))
	if err := requireRestoreDigest(confirmed, prepared); err == nil {
		t.Fatal("restore accepted coordinator digest different from confirmed digest")
	}
	if err := requireRestoreDigest(confirmed, confirmed); err != nil {
		t.Fatalf("matching coordinator digest rejected: %v", err)
	}
}

func TestBackupAuthorityFollowsDurableRestoredDatabaseReference(t *testing.T) {
	activeURL := "postgres://plainpost_sync_node:active@db.example.test:5432/plainpost_sync_node?sslmode=verify-full"
	got, err := activeDatabaseDumpURL(backup.ActiveReferences{Database: "restore_0123456789abcdef0123456789abcdef"}, activeURL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "plainpost_sync_node") || strings.Contains(got, "plainpost_restore_stage") || !strings.Contains(got, "/restore_0123456789abcdef0123456789abcdef") {
		t.Fatalf("dump authority = %q, want restored database and durable Node authority", got)
	}
}

func TestProductionBackupCoordinatorDependenciesUsePgDumpProductionAuthority(t *testing.T) {
	var account identity.AccountID
	account[0] = 1
	var node identity.DeviceID
	node[0] = 2
	activation := backup.ActivationIdentity{AccountID: account, NodeID: node, TrustEpoch: 1, TrustCommitDigest: [32]byte{3}, NodeSchemaVersion: 1}
	const databaseURL = "postgres://node@example.test/plainpost"
	installation := tenant.ID{9}
	limits, err := backup.LimitsForQuota(1 << 30)
	if err != nil {
		t.Fatal(err)
	}
	dependencies := productionBackupCoordinatorDependencies(databaseURL, installation, productionBackupQuiescer{}, productionBackupAttachments{}, activation, productionBackupKey{}, limits)
	if dependencies.Limits != limits {
		t.Fatalf("production backup limits = %+v, want the quota's %+v", dependencies.Limits, limits)
	}
	dump, ok := dependencies.Dump.(backup.PostgresDump)
	if !ok || dump.Binary != "/usr/bin/pg_dump" || dump.URL != databaseURL || dump.Tenant != installation {
		t.Fatalf("production dump dependency = %#v, want pg_dump at %s", dependencies.Dump, databaseURL)
	}
	// Execute the assembled coordinator with a controlled dump source while
	// retaining the real production dependency graph and manifest authority.
	dependencies.Dump = productionBackupDump(func(_ context.Context, writer io.Writer) error { _, err := io.WriteString(writer, "db"); return err })
	coordinator, err := backup.NewCoordinator(dependencies)
	if err != nil {
		t.Fatalf("backup construction = %v", err)
	}
	path := filepath.Join(t.TempDir(), "backup.ppb")
	if _, err := coordinator.Backup(context.Background(), backup.PathDestination(path)); err != nil {
		t.Fatalf("Backup() = %v", err)
	}
	reader, manifest, err := backup.Open(path, [32]byte{9})
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	defer reader.Close()
	if manifest.PostgreSQLMajor != 18 {
		t.Fatalf("captured PostgreSQL major = %d, want 18", manifest.PostgreSQLMajor)
	}
}

func TestLocalBackupRestoreGatePreservesCancellationIdentity(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			_, err := localBackupRestoreGate(context.Background(), nodeResources{}, config.Config{}, func(context.Context, nodeResources, config.Config) (restoreReadiness, error) {
				return nil, fmt.Errorf("constructor failed: %w", cause)
			})
			if !errors.Is(err, cause) {
				t.Fatalf("local backup restore gate error = %v, want errors.Is(_, %v)", err, cause)
			}
		})
	}
	_, err := localBackupRestoreGate(context.Background(), nodeResources{}, config.Config{}, func(context.Context, nodeResources, config.Config) (restoreReadiness, error) {
		return nil, errors.New("ordinary constructor failure")
	})
	if err == nil || err.Error() != "node restore gate is unavailable" {
		t.Fatalf("ordinary local backup restore gate error = %v, want stable vocabulary", err)
	}
}

type productionBackupQuiescer struct{}

func (productionBackupQuiescer) Quiesce(context.Context) (func(), error) { return func() {}, nil }

type productionBackupDump func(context.Context, io.Writer) error

func (dump productionBackupDump) Dump(ctx context.Context, writer io.Writer) error {
	return dump(ctx, writer)
}

type productionBackupAttachments struct{}

func (productionBackupAttachments) WriteTo(context.Context, io.Writer) ([]backup.Entry, error) {
	return nil, nil
}

type productionBackupKey struct{}

func (productionBackupKey) Key(context.Context) ([32]byte, error) { return [32]byte{9}, nil }

func TestRestoredDatabaseURLRetainsNodeRoleAndChangesOnlyDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node-database-url")
	if err := os.WriteFile(path, []byte("postgres://plainpost_sync_node:node-secret@db.example.test:5432/plainpost_sync_node?sslmode=verify-full"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := restoredDatabaseURL(config.Config{DatabaseURLFile: path}, "restore_0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(got)
	if err != nil || parsed.User.Username() != "plainpost_sync_node" || parsed.Host != "db.example.test:5432" || parsed.Path != "/restore_0123456789abcdef0123456789abcdef" {
		t.Fatalf("restored node URL = %q", got)
	}
}

func TestRestoreAcceptsOnlyConfiguredBackupRoot(t *testing.T) {
	const root = "/node-data/backups"
	if !restoreBackupPathAllowed("/node-data/backups/capture.ppb", root) {
		t.Fatal("configured backup root path was rejected")
	}
	if restoreBackupPathAllowed("/node-data/backups/account/backup.ppb", root) {
		t.Fatal("nested configured backup path with an intermediate component was accepted")
	}
	for _, path := range []string{
		"/var/lib/plainpost/backups/capture.ppb",
		"/node-data/backups/../secrets/capture.ppb",
		"/node-data/backups",
	} {
		if restoreBackupPathAllowed(path, root) {
			t.Fatalf("restore path outside configured backup root was accepted: %q", path)
		}
	}
}

func TestOperationsCommandRejectsPipedDestructiveInput(t *testing.T) {
	for _, command := range []string{"erase", "restore", "attest-external-copies"} {
		t.Run(command, func(t *testing.T) {
			err := runOperationsCommandWithTerminal(context.Background(), []string{command}, strings.NewReader("anything\n"), &strings.Builder{}, func(io.Reader) bool { return false })
			if err == nil || !strings.Contains(err.Error(), "interactive terminal") {
				t.Fatalf("piped %s error = %v", command, err)
			}
			if command == "restore" && classifyLocalRestoreFailure(err) != localRestoreFailureConfig {
				t.Fatalf("piped restore category = %q, want %q", classifyLocalRestoreFailure(err), localRestoreFailureConfig)
			}
		})
	}
}

func TestExternalCopyAttestationRequiresExactFreshPhrase(t *testing.T) {
	for _, input := range []string{"ATTEST ALL EXTERNAL COPIES DELETED", "wrong\n"} {
		if got, err := readRequiredTerminalLine(bufio.NewReader(strings.NewReader(input))); err == nil && got == externalCopyAttestationConfirmation {
			t.Fatalf("accepted non-exact attestation input %q", input)
		}
	}
	got, err := readRequiredTerminalLine(bufio.NewReader(strings.NewReader(externalCopyAttestationConfirmation + "\n")))
	if err != nil || got != externalCopyAttestationConfirmation {
		t.Fatalf("exact attestation = %q/%v", got, err)
	}
}

func TestExternalCopyAttestationUsesOnlyExternalRecoveryAfterDatabasePurge(t *testing.T) {
	root := t.TempDir()
	_ = os.Chmod(root, 0o700)
	keyPath := filepath.Join(root, "backup.key")
	key := bytes.Repeat([]byte{7}, 32)
	if err := os.WriteFile(keyPath, key, 0o600); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"erase-recovery", "receipts", "cleanup-checkpoint"} {
		if err := os.Mkdir(filepath.Join(dataDir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var account identity.AccountID
	account[0] = 9
	recoveryKey, err := keyForExternalRecovery(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := secrets.NewFileErasureRecoveryStore(filepath.Join(dataDir, "erase-recovery", "active.state"), recoveryKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := recovery.Save(context.Background(), secrets.ErasureRecovery{AccountID: account, TargetHandle: [32]byte{1}, Credential: [32]byte{2}, Generation: 1}); err != nil {
		t.Fatal(err)
	}
	_ = recovery.Close()
	obligationKey, err := keyForExternalRecovery(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	obligations, err := backup.NewFileExternalCopyObligations(filepath.Join(dataDir, "receipts", "external-copies.state"), obligationKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := obligations.RecordBackup(context.Background(), account, backup.Receipt{ContainerDigest: [32]byte{3}, ManifestDigest: [32]byte{4}}); err != nil {
		t.Fatal(err)
	}
	_ = obligations.Close()
	checkKey, err := keyForExternalRecovery(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	latest, err := backup.NewFileExternalCopyObligations(filepath.Join(dataDir, "receipts", "external-copies.state"), checkKey)
	if err != nil {
		t.Fatal(err)
	}
	obligation, err := latest.Latest(context.Background(), account)
	if err != nil {
		_ = latest.Close()
		t.Fatal(err)
	}
	_ = latest.Close()
	checkpointKey, err := keyForExternalRecovery(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err := lifecycle.NewFileCheckpointJournal(filepath.Join(dataDir, "cleanup-checkpoint", "state"), checkpointKey)
	if err != nil {
		t.Fatal(err)
	}
	capability := lifecycle.Capability{TargetHandle: [32]byte{1}, Credential: [32]byte{2}, Generation: 1}
	value := lifecycle.Checkpoint{Version: 1, AccountID: account, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: lifecycle.PhasePurged, ResultDigest: [32]byte{9}, BackupRevision: obligation.Revision, BackupID: obligation.BackupID, BackupReceiptPresent: true, BackupContainerDigest: obligation.ContainerDigest, BackupManifestDigest: obligation.ManifestDigest}
	prepared := lifecycle.Checkpoint{Version: 1, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: lifecycle.PhasePrepared}
	prepared.AuthenticationTag = testCheckpointTag(capability, prepared)
	if err := checkpoint.Save(prepared); err != nil {
		_ = checkpoint.Close()
		t.Fatal(err)
	}
	stopped := lifecycle.Checkpoint{Version: 1, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: lifecycle.PhaseStopped}
	stopped.AuthenticationTag = testCheckpointTag(capability, stopped)
	if err := checkpoint.Save(stopped); err != nil {
		_ = checkpoint.Close()
		t.Fatal(err)
	}
	value.AuthenticationTag = testCheckpointTag(capability, value)
	if err := checkpoint.Save(value); err != nil {
		_ = checkpoint.Close()
		t.Fatal(err)
	}
	_ = checkpoint.Close()
	if err := attestExternalCopiesWithoutNode(context.Background(), config.Config{DataDir: dataDir, BackupKeyFile: keyPath}); err != nil {
		t.Fatalf("standalone attestation = %v", err)
	}
	check, err := backup.NewFileExternalCopyObligations(filepath.Join(dataDir, "receipts", "external-copies.state"), recoveryKey)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	if status, err := check.Status(context.Background(), account); err != nil || status != backup.ExternalCopyNone {
		t.Fatalf("post-attestation status = %q/%v", status, err)
	}
}

func testCheckpointTag(capability lifecycle.Capability, value lifecycle.Checkpoint) [32]byte {
	payload := append([]byte("Plainpost.SyncNodeCleanupCheckpoint.v1"), byte(value.Version))
	payload = append(payload, value.TargetHandle[:]...)
	var generation [8]byte
	binary.BigEndian.PutUint64(generation[:], value.Generation)
	payload = append(payload, generation[:]...)
	payload = append(payload, byte(len(value.Phase)))
	payload = append(payload, []byte(value.Phase)...)
	payload = append(payload, value.ResultDigest[:]...)
	payload = append(payload, value.AccountID[:]...)
	var revision [8]byte
	binary.BigEndian.PutUint64(revision[:], value.BackupRevision)
	payload = append(payload, revision[:]...)
	payload = append(payload, value.BackupID[:]...)
	if value.BackupReceiptPresent {
		payload = append(payload, 1)
	} else {
		payload = append(payload, 0)
	}
	payload = append(payload, value.BackupContainerDigest[:]...)
	payload = append(payload, value.BackupManifestDigest[:]...)
	mac := hmac.New(sha256.New, capability.Credential[:])
	_, _ = mac.Write(payload)
	var result [32]byte
	copy(result[:], mac.Sum(nil))
	return result
}

func TestDigestRestoreContainerUsesExactMountedBytes(t *testing.T) {
	root := t.TempDir()
	path := root + "/backup.ppb"
	content := []byte("encrypted-container")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := digestRestoreContainer(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if want := sha256.Sum256(content); got != want {
		t.Fatalf("container digest = %x, want %x", got, want)
	}
	if _, err := digestRestoreContainer(context.Background(), path+".missing"); err == nil {
		t.Fatal("digest accepted a missing mounted file")
	}
	linkedRoot := t.TempDir() + "/backup-root"
	if err := os.Symlink(root, linkedRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := digestRestoreContainer(context.Background(), linkedRoot+"/backup.ppb"); err == nil {
		t.Fatal("digest followed a symlinked configured backup root")
	}
}

func TestOperationsCommandRejectsEraseConfirmationArg(t *testing.T) {
	err := runOperationsCommandWithTerminal(context.Background(), []string{"erase", "--confirmation", clientapi.EraseConfirmation}, strings.NewReader(""), &strings.Builder{}, func(io.Reader) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "usage: operations erase") {
		t.Fatalf("erase argv bypass error = %v", err)
	}
}

func TestOperationsDispatcherReportsTerminalCloseFailureAfterSuccess(t *testing.T) {
	closeErr := errors.New("terminal close failed")
	for _, command := range []string{"erase", "attest-external-copies"} {
		t.Run(command, func(t *testing.T) {
			terminal := &closeErrorTerminal{Reader: strings.NewReader(""), err: closeErr}
			runners := operationsCommandRunners{
				erase:                func(context.Context, io.Reader, io.Writer) error { return nil },
				attestExternalCopies: func(context.Context, io.Reader, io.Writer) error { return nil },
			}
			err := runOperationsCommandWithTerminalInputAndRunners(context.Background(), []string{command}, strings.NewReader(""), &strings.Builder{}, func(io.Reader) bool { return true }, func() (io.ReadCloser, error) {
				return terminal, nil
			}, runners)
			if !errors.Is(err, closeErr) {
				t.Fatalf("dispatcher error = %v; want terminal close failure", err)
			}
		})
	}
}

func TestOperationsDispatcherPreservesPrimaryAndTerminalCloseFailures(t *testing.T) {
	primaryErr := errors.New("operation failed")
	closeErr := errors.New("terminal close failed")
	for _, command := range []string{"erase", "attest-external-copies"} {
		t.Run(command, func(t *testing.T) {
			terminal := &closeErrorTerminal{Reader: strings.NewReader(""), err: closeErr}
			runners := operationsCommandRunners{
				erase:                func(context.Context, io.Reader, io.Writer) error { return primaryErr },
				attestExternalCopies: func(context.Context, io.Reader, io.Writer) error { return primaryErr },
			}
			err := runOperationsCommandWithTerminalInputAndRunners(context.Background(), []string{command}, strings.NewReader(""), &strings.Builder{}, func(io.Reader) bool { return true }, func() (io.ReadCloser, error) {
				return terminal, nil
			}, runners)
			if !errors.Is(err, primaryErr) || !errors.Is(err, closeErr) {
				t.Fatalf("dispatcher error = %v; want primary and terminal close failures", err)
			}
		})
	}
}

type closeErrorTerminal struct {
	io.Reader
	err error
}

func (terminal *closeErrorTerminal) Close() error { return terminal.err }

func TestEraseConfirmationRequiresFreshTerminalLine(t *testing.T) {
	for _, input := range []string{"anything\n", clientapi.EraseConfirmation} {
		if got, err := readEraseConfirmation(strings.NewReader(input)); err == nil && got == clientapi.EraseConfirmation {
			t.Fatalf("accepted non-fresh or unterminated confirmation %q", input)
		}
	}
	got, err := readEraseConfirmation(strings.NewReader(clientapi.EraseConfirmation + "\n"))
	if err != nil || got != clientapi.EraseConfirmation {
		t.Fatalf("exact fresh confirmation = %q/%v", got, err)
	}
}

func TestLocalOperationsRuntimeStopJoinsDelayedWorker(t *testing.T) {
	runtime := &delayedOperationsRuntime{delay: 30 * time.Millisecond, done: make(chan struct{})}
	attachments := &operationsAttachmentStub{}
	stop, err := startLocalOperationsRuntime(context.Background(), nodeResources{runtime: runtime, attachments: attachments})
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := stop(); err != nil {
		t.Fatalf("stop runtime = %v", err)
	}
	if elapsed := time.Since(started); elapsed < runtime.delay {
		t.Fatalf("runtime stop returned before worker joined: %s", elapsed)
	}
	if !runtime.joined() {
		t.Fatal("runtime stop did not observe worker completion")
	}
}

func TestBackupResultAlwaysJoinsWorkerFailureAndProtectsBorrowedResources(t *testing.T) {
	backupErr := errors.New("backup failed")
	joinErr := errors.New("worker did not stop")
	safe := true
	got := finishLocalBackupOperation(backupErr, localRuntimeLifecycleError{err: joinErr, joined: false}, &safe)
	if !errors.Is(got, backupErr) || !errors.Is(got, joinErr) {
		t.Fatalf("joined operation error = %v; want both causes", got)
	}
	if safe {
		t.Fatal("borrowed resources remained closable after failed worker join")
	}
}

func TestLocalOperationsClientAuthorityPublishesBeforeRuntimeAssembly(t *testing.T) {
	api := newNodeClientAPI(nodeClientAPIDependencies{})
	auth := &deferredClientAuth{}
	expected := &nodeClientAssemblyAuthority{}
	auth.publishConfigured(nil, nil, nil, expected)

	if err := publishLocalOperationsClientAuthority(nodeResources{clientAPI: api}, auth); err != nil {
		t.Fatalf("publish local operations authority = %v", err)
	}
	if got := api.MutationAuthority(); got != expected {
		t.Fatalf("published mutation authority = %p, want %p", got, expected)
	}
}

func TestLocalOperationsClientAuthorityFailsClosedWhenUnavailable(t *testing.T) {
	api := newNodeClientAPI(nodeClientAPIDependencies{})
	if err := publishLocalOperationsClientAuthority(nodeResources{clientAPI: api}, &deferredClientAuth{}); err == nil {
		t.Fatal("local operations authority publication accepted an unavailable authority")
	}
	if api.MutationAuthority() != nil {
		t.Fatal("local operations authority publication changed API on failure")
	}
}

func TestConfigureLocalOperationsClientAuthFailsClosedWithoutSessionDependencies(t *testing.T) {
	api := newNodeClientAPI(nodeClientAPIDependencies{})
	if err := configureLocalOperationsClientAuth(context.Background(), nodeResources{clientAPI: api}, config.Config{}); err == nil {
		t.Fatal("local operations client auth accepted unavailable session dependencies")
	}
	if api.MutationAuthority() != nil {
		t.Fatal("local operations client auth changed API on configuration failure")
	}
}

func TestJoinOperationTeardownErrorsReportsCleanupFailureAfterSuccess(t *testing.T) {
	cleanupErr := errors.New("close failed")
	got := joinOperationTeardownErrors(nil, func() error { return cleanupErr })
	if !errors.Is(got, cleanupErr) {
		t.Fatalf("cleanup failure was discarded: %v", got)
	}
}

func TestJoinOperationTeardownErrorsPreservesPrimaryAndCleanupFailures(t *testing.T) {
	primaryErr := errors.New("operation failed")
	cleanupErr := errors.New("release failed")
	got := joinOperationTeardownErrors(primaryErr, func() error { return cleanupErr })
	if !errors.Is(got, primaryErr) || !errors.Is(got, cleanupErr) {
		t.Fatalf("joined error = %v; want primary and cleanup failures", got)
	}
}

type delayedOperationsRuntime struct {
	delay time.Duration
	done  chan struct{}
}

func (runtime *delayedOperationsRuntime) Run(ctx context.Context) error {
	<-ctx.Done()
	time.Sleep(runtime.delay)
	close(runtime.done)
	return nil
}
func (*delayedOperationsRuntime) Ready(context.Context) error        { return nil }
func (*delayedOperationsRuntime) ServingReady(context.Context) error { return nil }
func (runtime *delayedOperationsRuntime) joined() bool {
	select {
	case <-runtime.done:
		return true
	default:
		return false
	}
}

type operationsAttachmentStub struct{}

func (*operationsAttachmentStub) Ready(context.Context) error { return nil }
func (*operationsAttachmentStub) Start(context.Context, identity.AccountID, attachment.PartSource) (attachment.AttachmentRepository, error) {
	return nil, errors.New("not used")
}
func (*operationsAttachmentStub) Stop() error  { return nil }
func (*operationsAttachmentStub) Close() error { return nil }
