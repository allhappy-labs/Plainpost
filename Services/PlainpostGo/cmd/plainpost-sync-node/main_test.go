package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment/attachmenttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/httpserver"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodeenrollment"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestArchitectureProbeListenerFailureCancelsInitializer(t *testing.T) {
	listenerFailure := errors.New("architecture probe listener failure")
	for _, test := range []struct {
		name string
		role string
		err  error
		want error
	}{
		{name: "client", role: "client", err: listenerFailure, want: listenerFailure},
		{name: "admin", role: "admin", err: listenerFailure, want: listenerFailure},
		{name: "metrics", role: "metrics", err: listenerFailure, want: listenerFailure},
		{name: "nil", role: "client"},
		{name: "server-closed", role: "client", err: http.ErrServerClosed},
	} {
		t.Run(test.name, func(t *testing.T) {
			started := make(chan struct{})
			initializerCanceled := make(chan struct{})
			done, _ := architectureProbeNode(t, test.role, test.err,
				func(initCtx context.Context, _ config.Config) (nodeResources, error) {
					close(started)
					<-initCtx.Done()
					close(initializerCanceled)
					return nodeResources{}, initCtx.Err()
				}, nil, started)
			select {
			case <-initializerCanceled:
			case <-time.After(time.Second):
				t.Fatal("listener failed, but initializer context was not canceled")
			}
			select {
			case err := <-done:
				if !errors.Is(err, test.want) {
					t.Fatalf("node error = %v, want %v", err, test.want)
				}
			case <-time.After(time.Second):
				t.Fatal("node did not finish after initializer cancellation")
			}
		})
	}
}

// Returning success after observing cancellation models work that completed
// concurrently with listener exit. Startup must still fence the next phase.
func TestArchitectureProbeListenerExitStopsLaterStartupPhases(t *testing.T) {
	for _, phase := range []string{"initialize", "restore-ready"} {
		t.Run(phase, func(t *testing.T) {
			started := make(chan struct{})
			phaseCanceled := make(chan struct{})
			runtime := &recordingRuntime{}
			resources := nodeResources{runtime: runtime}
			gateEntered := false
			block := func(ctx context.Context) {
				close(started)
				<-ctx.Done()
				close(phaseCanceled)
			}
			listenerFailure := errors.New("listener failed during " + phase)
			done, servers := architectureProbeNode(t, "client", listenerFailure,
				func(ctx context.Context, _ config.Config) (nodeResources, error) {
					if phase == "initialize" {
						block(ctx)
					}
					return resources, nil
				}, func(context.Context, nodeResources) restoreReadiness {
					gateEntered = true
					return readinessFunc(func(ctx context.Context) error {
						if phase == "restore-ready" {
							block(ctx)
						}
						return nil
					})
				}, started)
			select {
			case <-phaseCanceled:
			case <-time.After(time.Second):
				t.Fatalf("listener exit did not cancel %s context", phase)
			}
			select {
			case err := <-done:
				if !errors.Is(err, listenerFailure) {
					t.Fatalf("node error = %v, want listener failure", err)
				}
			case <-time.After(time.Second):
				t.Fatal("node did not finish after startup phase cancellation")
			}
			if phase == "initialize" && gateEntered {
				t.Fatal("restore gate entered after initialization was canceled")
			}
			if runtime.started() {
				t.Fatal("runtime started after startup was canceled")
			}
			for i := 0; i < 3; i++ {
				select {
				case server := <-servers:
					if server.Addr == "metrics" {
						continue
					}
					for _, probe := range []struct {
						path string
						want int
					}{{"/healthz", http.StatusOK}, {"/readyz", http.StatusServiceUnavailable}} {
						response := httptest.NewRecorder()
						server.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, probe.path, nil))
						if response.Code != probe.want {
							t.Fatalf("%s %s = %d, want %d", server.Addr, probe.path, response.Code, probe.want)
						}
					}
				case <-time.After(time.Second):
					t.Fatal("listener did not publish its server")
				}
			}
		})
	}
}

// Injected servers have distinct identities without binding ports. Every
// listener and the node runner is joined even when a regression times out.
func architectureProbeNode(t *testing.T, failedRole string, listenerErr error, initialize nodeInitializer, gate restoreReadinessFactory, started <-chan struct{}) (<-chan error, <-chan *http.Server) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	runnerFinished := make(chan struct{})
	listenerFinished := make(chan struct{}, 3)
	servers := make(chan *http.Server, 3)
	go func() {
		defer close(runnerFinished)
		done <- runNodeWithRestoreGate(ctx, config.Config{ClientAddress: "client", AdminAddress: "admin", MetricsAddress: "metrics"}, initialize,
			func(server *http.Server, _ config.Config, _ bool) error {
				defer func() { listenerFinished <- struct{}{} }()
				servers <- server
				if server.Addr == failedRole {
					select {
					case <-started:
						return listenerErr
					case <-ctx.Done():
						return http.ErrServerClosed
					}
				}
				<-ctx.Done()
				return http.ErrServerClosed
			}, gate)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runnerFinished:
		case <-time.After(time.Second):
			t.Error("probe cleanup did not terminate")
		}
		for i := 0; i < 3; i++ {
			select {
			case <-listenerFinished:
			case <-time.After(time.Second):
				t.Error("probe listener cleanup did not terminate")
			}
		}
	})
	return done, servers
}

func TestAggregateReadinessRequiresEveryDependency(t *testing.T) {
	blocked := errors.New("restore gate blocked")
	ready := aggregateReadiness(alwaysReady{}, failingCheck{err: blocked}, alwaysReady{})
	if err := ready(context.Background()); !errors.Is(err, blocked) {
		t.Fatal("readiness did not preserve restore-gate failure category")
	}
}

// resetStartupDiagnosticStages clears the process-wide once-per-stage
// diagnostic dedupe so a test observes its own first report on every run.
func resetStartupDiagnosticStages(t *testing.T) {
	t.Helper()
	startupDiagnosticStages.Clear()
	t.Cleanup(startupDiagnosticStages.Clear)
}

// lockedLogBuffer is a slog sink safe for concurrent writers and readers.
type lockedLogBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func (b *lockedLogBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Len()
}

func TestLabeledReadinessReportsNotReadyOnceWithErrorTextOnlyForAcceptance(t *testing.T) {
	resetStartupDiagnosticStages(t)
	blocked := errors.New("runtime checkpoint is unavailable")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "")
	if err := (labeledReadiness{name: "runtime", check: failingCheck{err: blocked}}).Ready(context.Background()); !errors.Is(err, blocked) {
		t.Fatalf("labeled readiness error = %v, want dependency error", err)
	}
	if !strings.Contains(logs.String(), "level=INFO") || !strings.Contains(logs.String(), "stage=runtime-readiness-runtime") || !strings.Contains(logs.String(), "error_class=unavailable") {
		t.Fatalf("readiness diagnostic = %q, want an Info line with stage and class", logs.String())
	}
	if strings.Contains(logs.String(), "runtime checkpoint is unavailable") {
		t.Fatalf("readiness diagnostic = %q, logged error text without acceptance diagnostics", logs.String())
	}
	if err := (labeledReadiness{name: "runtime", check: failingCheck{err: blocked}}).Ready(context.Background()); !errors.Is(err, blocked) {
		t.Fatalf("repeated labeled readiness error = %v, want dependency error", err)
	}
	if got := strings.Count(logs.String(), "stage=runtime-readiness-runtime"); got != 1 {
		t.Fatalf("repeated readiness diagnostic count = %d, want one", got)
	}
	resetStartupDiagnosticStages(t)
	logs.Reset()
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
	if err := (labeledReadiness{name: "runtime", check: failingCheck{err: blocked}}).Ready(context.Background()); !errors.Is(err, blocked) {
		t.Fatalf("acceptance labeled readiness error = %v, want dependency error", err)
	}
	if !strings.Contains(logs.String(), "runtime checkpoint is unavailable") {
		t.Fatalf("acceptance diagnostic = %q, want labeled dependency failure text", logs.String())
	}
}

func TestStartupReadinessReplacementReportsNewAcceptanceCause(t *testing.T) {
	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
	resetStartupDiagnosticStages(t)
	startup := newStartupReadiness()
	labeled := labeledReadiness{name: "startup", check: startup}
	if err := labeled.Ready(context.Background()); err == nil {
		t.Fatal("initial startup readiness unexpectedly succeeded")
	}
	blocked := errors.New("runtime checkpoint is unavailable")
	startup.Set(failingCheck{err: blocked})
	if err := labeled.Ready(context.Background()); !errors.Is(err, blocked) {
		t.Fatalf("replaced startup readiness error = %v, want dependency error", err)
	}
	if !strings.Contains(logs.String(), "runtime checkpoint is unavailable") {
		t.Fatalf("replacement diagnostic = %q, want new dependency cause", logs.String())
	}
}

func TestStartupReadinessLifecycleDiagnosticIdentifiesReplacementProcessWithoutHostName(t *testing.T) {
	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
	t.Setenv("PLAINPOST_TAILSCALE_HOSTNAME", "node-one.private-beta.ts.net")
	resetStartupDiagnosticStages(t)
	startup := newStartupReadiness()
	startup.Set(failingCheck{err: errors.New("runtime checkpoint is unavailable")})
	if !strings.Contains(logs.String(), "stage=startup-readiness-set") {
		t.Fatalf("startup lifecycle diagnostic = %q, want Set event", logs.String())
	}
	if strings.Contains(logs.String(), "node-one.private-beta.ts.net") || !strings.Contains(logs.String(), "pid=") {
		t.Fatalf("startup lifecycle diagnostic = %q, want the process ID and no host name", logs.String())
	}
	if !strings.Contains(logs.String(), "replacement=main.failingCheck") {
		t.Fatalf("startup lifecycle diagnostic = %q, want replacement type", logs.String())
	}
}

func TestClientAuthConfigureStageDiagnosticsAreAcceptanceGated(t *testing.T) {
	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "")
	logClientAuthStage("secret-store-begin")
	if logs.Len() != 0 {
		t.Fatalf("disabled client-auth diagnostics = %q", logs.String())
	}
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
	logClientAuthStage("secret-store-begin")
	if !strings.Contains(logs.String(), "stage=secret-store-begin") {
		t.Fatalf("enabled client-auth diagnostics = %q", logs.String())
	}
}

func TestDeferredClientAuthReadyReportsStageFailure(t *testing.T) {
	resetStartupStageLogLimiter(t)
	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	auth := &deferredClientAuth{authority: failingCheck{err: errors.New("durable authority unavailable")}}
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "")
	if err := auth.Ready(context.Background()); err == nil {
		t.Fatal("deferred auth reported ready for a failed authority")
	}
	if !strings.Contains(logs.String(), "stage=client-auth-ready") || strings.Contains(logs.String(), "durable authority unavailable") {
		t.Fatalf("client-auth readiness failure = %q, want stage without error text", logs.String())
	}
	resetStartupStageLogLimiter(t)
	logs.Reset()
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
	if err := auth.Ready(context.Background()); err == nil {
		t.Fatal("deferred auth reported ready for a failed authority")
	}
	if !strings.Contains(logs.String(), "stage=client-auth-ready") || !strings.Contains(logs.String(), "durable authority unavailable") {
		t.Fatalf("client-auth readiness diagnostic = %q", logs.String())
	}
}

func TestFilesystemAttachmentErrorCategoryClassifiesSafeBackendFailures(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{name: "invalid", err: attachment.ErrInvalid, want: "invalid"},
		{name: "corrupt", err: attachment.ErrCorrupt, want: "corrupt"},
		{name: "unavailable", err: attachment.ErrUnavailable, want: "unavailable"},
		{name: "other", err: errors.New("unexpected"), want: "other"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := filesystemAttachmentErrorCategory(test.err); got != test.want {
				t.Fatalf("filesystem error category = %q, want %q", got, test.want)
			}
		})
	}
}

func TestStartupDiagnosticsAreAcceptanceGated(t *testing.T) {
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "")
	if startupDiagnosticsEnabled() {
		t.Fatal("startup diagnostics enabled without explicit acceptance setting")
	}
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
	if !startupDiagnosticsEnabled() {
		t.Fatal("startup diagnostics not enabled by explicit acceptance setting")
	}
}

func TestRecoverProductionRestoreBootstrapSkipsFreshDatabaseForCleanJournal(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "node-data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"restore-references", "restore-stages", "restore-journal"} {
		if err := os.Mkdir(filepath.Join(dataDir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	references, err := backup.NewFileReferenceStore(
		filepath.Join(dataDir, "restore-references", "database"),
		filepath.Join(dataDir, "restore-references", "attachments"),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer references.Close()
	for _, path := range []string{
		filepath.Join(dataDir, "restore-references", "database"),
		filepath.Join(dataDir, "restore-references", "attachments"),
	} {
		if err := os.WriteFile(path, []byte("active\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stages, err := backup.OpenFilesystemRestoreStages(backup.FilesystemRestoreStages{Parent: filepath.Join(dataDir, "restore-stages"), MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	journal, err := backup.NewFileRestoreJournal(filepath.Join(dataDir, "restore-journal", "state"), [32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	authority, err := backup.CurrentNodeSchemaAuthority()
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := newProductionRecoveryCoordinator(backup.RestoreCoordinatorDependencies{
		Authority: authority, Stages: stages, References: references, Journal: journal,
	})
	if err != nil {
		t.Fatal(err)
	}
	if coordinator.PostgreSQLMajor != backup.SupportedPostgreSQLMajor {
		t.Fatalf("recovery coordinator PostgreSQL major = %d, want %d", coordinator.PostgreSQLMajor, backup.SupportedPostgreSQLMajor)
	}
	bootstrap := &productionRestoreBootstrap{coordinator: coordinator, references: references, stages: stages, journal: journal}
	if err := recoverProductionRestoreBootstrap(context.Background(), config.Config{
		DatabaseURLFile: filepath.Join(dataDir, "database-url-not-created"),
	}, bootstrap); err != nil {
		t.Fatalf("clean fresh-database recovery = %v, want nil without opening a database", err)
	}
}

func TestProductionRestoreConstructorSeamsUseSupportedPostgreSQLMajor(t *testing.T) {
	root := t.TempDir()
	refsDir := filepath.Join(root, "refs")
	if err := os.Mkdir(refsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	references, err := backup.NewFileReferenceStore(filepath.Join(refsDir, "database"), filepath.Join(refsDir, "attachments"))
	if err != nil {
		t.Fatal(err)
	}
	defer references.Close()
	stageDir := filepath.Join(root, "stages")
	if err := os.Mkdir(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := backup.OpenFilesystemRestoreStages(backup.FilesystemRestoreStages{Parent: stageDir, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	keyPath := filepath.Join(root, "backup.key")
	if err := os.WriteFile(keyPath, bytes.Repeat([]byte{7}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	journalDir := filepath.Join(root, "journal")
	if err := os.Mkdir(journalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	journal, err := backup.NewFileRestoreJournal(filepath.Join(journalDir, "state"), [32]byte{8})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	authority := backup.SchemaAuthority{Version: 1, Entries: []backup.Migration{{Version: 1, Name: "test", Checksum: [32]byte{1}}}}
	activation := backup.ActivationIdentity{AccountID: identity.AccountID{1}, NodeID: identity.DeviceID{2}, TrustEpoch: 7, TrustCommitDigest: [32]byte{3}, NodeSchemaVersion: 1}
	base := backup.RestoreCoordinatorDependencies{MaxPayloadBytes: 1 << 20, Authority: authority, Stages: stages, References: references, Journal: journal}
	recovery, err := newProductionRecoveryCoordinator(base)
	if err != nil {
		t.Fatalf("recovery construction = %v", err)
	}
	onlineDeps := base
	onlineDeps.Key = fileBackupKey{path: keyPath}
	onlineDeps.Activation = activation
	onlineDeps.Reader = backup.NewFileRestoreReader()
	onlineDeps.Deletion = productionTestDeletionGate{}
	online, err := newProductionRestoreCoordinatorForNode(onlineDeps)
	if err != nil {
		t.Fatalf("online construction = %v", err)
	}
	offline, err := newProductionOfflineRestoreCoordinator(backup.OfflineRestoreCoordinatorDependencies{Key: onlineDeps.Key, Activation: activation, MaxPayloadBytes: base.MaxPayloadBytes, Authority: authority, Reader: onlineDeps.Reader, Stages: stages, References: references, Journal: journal})
	if err != nil {
		t.Fatalf("offline construction = %v", err)
	}
	for name, coordinator := range map[string]*backup.RestoreCoordinator{"recovery": recovery, "online": online, "offline": offline} {
		if coordinator.PostgreSQLMajor != backup.SupportedPostgreSQLMajor {
			t.Errorf("%s coordinator PostgreSQL major = %d, want %d", name, coordinator.PostgreSQLMajor, backup.SupportedPostgreSQLMajor)
		}
	}
}

type productionTestDeletionGate struct{}

func (productionTestDeletionGate) Check(context.Context) (bool, error) { return false, nil }

func TestAggregateReadinessUsesSecretStoreState(t *testing.T) {
	ready := aggregateReadiness(alwaysReady{}, failingCheck{err: secrets.ErrKeyUnavailable})
	if err := ready(context.Background()); !errors.Is(err, secrets.ErrKeyUnavailable) {
		t.Fatal("readiness did not preserve secret-store failure category")
	}
}

func TestDeferredClientAuthPublishesCurrentAuthorityDependencyState(t *testing.T) {
	auth := &deferredClientAuth{authority: failingCheck{err: errors.New("trust head unavailable")}}
	if err := auth.Ready(context.Background()); err == nil {
		t.Fatal("deferred auth reported ready without a readable trust head")
	}
	auth.mu.Lock()
	auth.authority = alwaysReady{}
	auth.mu.Unlock()
	if err := auth.Ready(context.Background()); err != nil {
		t.Fatalf("deferred auth did not publish recovered authority readiness: %v", err)
	}
}

func TestProductionRestoreReadinessRejectsIncompleteNodeResources(t *testing.T) {
	if _, err := newProductionRestoreReadiness(context.Background(), nodeResources{}, config.Config{}); err == nil {
		t.Fatal("production restore readiness accepted incomplete resources")
	}
}

// Config.Load validates mounted production URLs, but the leaf can be replaced
// after that check. Startup must reread and reject a different authority
// before it gets as far as Node migration or any other secret source.
func TestInitializeNodeProductionRejectsReplacedDatabaseAuthorityBeforeMigration(t *testing.T) {
	databaseURLFile := filepath.Join(t.TempDir(), "database-url")
	if err := os.WriteFile(databaseURLFile, []byte("postgres://plainpost_central:replacement@127.0.0.1:1/plainpost_central?sslmode=verify-full"), 0o600); err != nil {
		t.Fatal(err)
	}
	resources, err := initializeNode(context.Background(), config.Config{Production: true, DatabaseURLFile: databaseURLFile})
	if resources.repository != nil {
		resources.Close()
		t.Fatal("production startup opened a replaced Central database authority")
	}
	if err == nil {
		t.Fatal("production startup accepted a replaced Central database authority")
	}
}

func TestRunNodeProductionGateKeepsRuntimeStoppedWithoutProductionState(t *testing.T) {
	cfg := config.Config{ClientAddress: startupAddress(t), AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t)}
	runtime := &recordingRuntime{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runNode(ctx, cfg, func(context.Context, config.Config) (nodeResources, error) {
			return nodeResources{runtime: runtime}, nil
		}, serveNodeServer)
	}()
	assertProbeStatus(t, cfg.ClientAddress, "/healthz", http.StatusOK)
	assertProbeStatus(t, cfg.ClientAddress, "/readyz", http.StatusServiceUnavailable)
	if runtime.started() {
		t.Fatal("production runtime started without a V3 restore readiness state")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal("node shutdown after unavailable production restore gate")
	}
}

func TestFixedProductionReferencesUseExactDatabaseAndCanonicalAttachmentRoot(t *testing.T) {
	root := t.TempDir()
	attachmentRoot := filepath.Join(root, "attachments")
	if err := os.Mkdir(attachmentRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	databaseURL := filepath.Join(root, "database-url")
	if err := os.WriteFile(databaseURL, []byte("postgres://plainpost_sync_node:secret@postgres:5432/plainpost_sync_node?sslmode=verify-full\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refs, err := fixedProductionReferences(config.Config{DatabaseURLFile: databaseURL, AttachmentDirectory: attachmentRoot})
	if err != nil {
		t.Fatalf("fixedProductionReferences() = %v", err)
	}
	canonicalRoot, _ := filepath.EvalSymlinks(attachmentRoot)
	if !refs.Fixed || refs.Database != "plainpost_sync_node" || refs.Attachments != canonicalRoot {
		t.Fatalf("fixed references = %#v", refs)
	}
}

func TestFixedProductionReferencesUseFixedAttachmentIdentityWhenS3IsActive(t *testing.T) {
	root := t.TempDir()
	fixedRoot := filepath.Join(root, "fixed-attachments")
	if err := os.Mkdir(fixedRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	databaseURL := filepath.Join(root, "database-url")
	if err := os.WriteFile(databaseURL, []byte("postgres://plainpost_sync_node:secret@postgres:5432/plainpost_sync_node?sslmode=verify-full\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refs, err := fixedProductionReferences(config.Config{
		DatabaseURLFile:          databaseURL,
		AttachmentStorage:        "s3",
		FixedAttachmentDirectory: fixedRoot,
	})
	if err != nil {
		t.Fatalf("fixedProductionReferences() for S3 = %v", err)
	}
	canonicalRoot, _ := filepath.EvalSymlinks(fixedRoot)
	if !refs.Fixed || refs.Attachments != canonicalRoot {
		t.Fatalf("S3 fixed references = %#v", refs)
	}
}

func TestProductionOperationsUseFixedAttachmentIdentityWhenS3IsActive(t *testing.T) {
	fixedRoot := filepath.Join(t.TempDir(), "attachments")
	if err := os.Mkdir(fixedRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	got := buildProductionOperationsConfig(config.Config{
		AttachmentStorage:        "s3",
		FixedAttachmentDirectory: fixedRoot,
	}, nodeResources{}, nil)
	if got.attachmentRoot != fixedRoot {
		t.Fatalf("S3 production operations attachment root = %q, want %q", got.attachmentRoot, fixedRoot)
	}
}

func TestOpenNodeAttachmentBackendUsesRelativeRestoredRoot(t *testing.T) {
	dataDir := attachmenttest.Root(t)
	dataDir, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		t.Fatal("resolve data directory")
	}
	relative := filepath.Join("restore-stages", "restore-0123456789abcdef0123456789abcdef")
	if err := os.MkdirAll(filepath.Join(dataDir, relative), 0o700); err != nil {
		t.Fatal("create restored attachment root")
	}
	backend, err := openNodeAttachmentBackend(context.Background(), config.Config{
		AttachmentStorage:           "filesystem",
		AttachmentDirectory:         filepath.Join(dataDir, "missing", "active"),
		AttachmentDirectoryRelative: relative,
		DataDir:                     dataDir,
	}, attachment.InstallationNamespace)
	if err != nil {
		t.Fatalf("open restored attachment backend: %v", err)
	}
	if backend.close == nil || backend.store == nil {
		t.Fatal("restored attachment backend did not retain closeable store")
	}
	if err := backend.close.Close(); err != nil {
		t.Fatalf("close restored attachment backend: %v", err)
	}
}

func TestProductionOperationsReceiptRootIsCreatedPrivate(t *testing.T) {
	receiptRoot := filepath.Join(t.TempDir(), "nested", "receipts")
	if err := ensurePrivateOperationsDirectory(receiptRoot); err != nil {
		t.Fatalf("ensurePrivateOperationsDirectory() = %v", err)
	}
	info, err := os.Stat(receiptRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("receipt root mode/type = %v/%t, want 0700 directory", info.Mode().Perm(), info.IsDir())
	}
	if err := os.WriteFile(filepath.Join(receiptRoot, "not-a-directory"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateOperationsDirectory(filepath.Join(receiptRoot, "not-a-directory")); err == nil {
		t.Fatal("ensurePrivateOperationsDirectory accepted a regular file")
	}
}

func TestProductionRestoreReadinessAllowsOnlyCleanV3Activation(t *testing.T) {
	active := productionActiveState(t)
	readiness := productionRestoreReadiness{
		installation: productionStateLoader{state: enrollment.InstallationState{Active: &active}},
		journal:      &productionJournal{},
		managed:      unavailableManagedData{},
		deletion:     &productionCentral{clean: true},
	}
	if err := readiness.Ready(context.Background()); err != nil {
		t.Fatalf("Ready(clean V3) = %v", err)
	}

	legacy := active
	legacy.ActivationVersion = 0
	legacy.CleanupCapabilityWire = nil
	if err := (&productionRestoreReadiness{installation: productionStateLoader{state: enrollment.InstallationState{Active: &legacy}}, journal: &productionJournal{}, managed: unavailableManagedData{}, deletion: &productionCentral{clean: true}}).Ready(context.Background()); !errors.Is(err, lifecycle.ErrUnavailable) {
		t.Fatalf("Ready(legacy) = %v, want unavailable", err)
	}
}

func TestProductionRestoreReadinessNeverAcknowledgesWhilePurgeIsUnavailable(t *testing.T) {
	active := productionActiveState(t)
	central := &productionCentral{found: true, directive: lifecycle.Directive{Generation: 4, Status: lifecycle.StatusPending}}
	readiness := productionRestoreReadiness{
		installation: productionStateLoader{state: enrollment.InstallationState{Active: &active}},
		journal:      &productionJournal{},
		managed:      unavailableManagedData{},
		deletion:     central,
	}
	if err := readiness.Ready(context.Background()); !errors.Is(err, lifecycle.ErrErasurePending) {
		t.Fatalf("Ready(pending unavailable purge) = %v, want pending", err)
	}
	if central.acks != 0 {
		t.Fatalf("acknowledgements = %d, want zero before durable purge", central.acks)
	}
}

func TestExternalErasureManagerFinalizesManagedResourcesBeforeRecoveryEnvelope(t *testing.T) {
	called := false
	manager := externalErasureManager{
		finalizeManaged: func(context.Context) error {
			called = true
			return nil
		},
	}
	if err := manager.FinalizeAcknowledged(context.Background()); err == nil {
		t.Fatal("finalization succeeded without recovery owner")
	}
	if !called {
		t.Fatal("managed resource finalizer was not called")
	}
}

func TestProductionRestoreReadinessResumesRecoveryOnlyEraseBeforeReady(t *testing.T) {
	active := productionActiveState(t)
	capability, err := nodeenrollment.DecodeCleanupCapability(active.CleanupCapabilityWire)
	if err != nil {
		t.Fatal(err)
	}
	recovery := &productionRecoveryLoader{value: secrets.ErasureRecovery{AccountID: capability.AccountID, TargetHandle: capability.TargetHandle, Credential: capability.CleanupCredential, Generation: capability.DeletionGeneration}}
	managed := &recoveryManagedData{digest: [32]byte{9}}
	central := &productionCentral{found: true, directive: lifecycle.Directive{Generation: capability.DeletionGeneration, Status: lifecycle.StatusPending}}
	readiness := productionRestoreReadiness{
		installation: productionStateLoader{}, recovery: recovery,
		journal: &productionJournal{}, managed: managed, deletion: central,
	}
	if err := readiness.Ready(context.Background()); !errors.Is(err, lifecycle.ErrErased) {
		t.Fatalf("recovery-only Ready = %v, want erased", err)
	}
	if managed.stopCalls != 1 || managed.purgeCalls != 1 {
		t.Fatalf("recovery cleanup calls stop=%d purge=%d, want 1/1", managed.stopCalls, managed.purgeCalls)
	}
	if central.acks != 1 {
		t.Fatalf("recovery cleanup acknowledgements = %d, want 1", central.acks)
	}
}

func TestRunNodeProductionRestoreAssemblyRejectsLegacyEncryptedStateBeforeRuntime(t *testing.T) {
	cfg, pool := preparedStartupNode(t)
	defer pool.Close()
	cfg.CentralAPIURL = "https://central.tailnet.ts.net:18081"
	runtime := &recordingRuntime{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runNode(ctx, cfg, func(ctx context.Context, cfg config.Config) (nodeResources, error) {
			initialized, initErr := initializeNode(ctx, cfg)
			if initErr == nil {
				initialized.runtime = runtime
				initialized.attachments = readyAttachmentLifecycle{}
			}
			return initialized, initErr
		}, serveNodeServer)
	}()
	assertProbeStatus(t, cfg.ClientAddress, "/readyz", http.StatusServiceUnavailable)
	if runtime.started() {
		t.Fatal("legacy encrypted installation state started runtime before production restore readiness")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type readyAttachmentLifecycle struct{}

func (readyAttachmentLifecycle) Ready(context.Context) error { return nil }
func (readyAttachmentLifecycle) Start(context.Context, identity.AccountID, attachment.PartSource) (attachment.AttachmentRepository, error) {
	return nil, errors.New("attachment start is unavailable in restore assembly test")
}
func (readyAttachmentLifecycle) Stop() error  { return nil }
func (readyAttachmentLifecycle) Close() error { return nil }

// probeStatusWait bounds assertEventuallyProbeStatus. The wait covers the Node's boot, initializeNode against
// the live database included, which took over 2 s on a saturated machine; a passing test returns at once.
const probeStatusWait = 30 * time.Second

func assertEventuallyProbeStatus(t *testing.T, address, path string, want int) {
	t.Helper()
	deadline := time.Now().Add(probeStatusWait)
	for time.Now().Before(deadline) {
		response, err := http.Get("http://" + address + path)
		if err == nil {
			got := response.StatusCode
			_ = response.Body.Close()
			if got == want {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("configured listener did not serve %s with %d", path, want)
}

func productionActiveState(t *testing.T) enrollment.ActiveState {
	t.Helper()
	account, err := identity.ParseAccountID("11111111-1111-4111-8111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	claim, err := identity.ParseClaimID("22222222-2222-4222-8222-222222222222")
	if err != nil {
		t.Fatal(err)
	}
	node, err := identity.ParseDeviceID("33333333-3333-4333-8333-333333333333")
	if err != nil {
		t.Fatal(err)
	}
	capability := nodeenrollment.CleanupCapabilityV1{AccountID: account, ClaimID: claim, NodeDeviceID: node, TargetHandle: [32]byte{1}, CleanupCredential: [32]byte{2}, DeletionGeneration: 4, IssuedAt: time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC)}
	wire, err := nodeenrollment.EncodeCleanupCapability(capability)
	if err != nil {
		t.Fatal(err)
	}
	return enrollment.ActiveState{AccountID: account, NodeID: node, ActivationVersion: 3, CleanupCapabilityWire: wire}
}

type productionStateLoader struct{ state enrollment.InstallationState }

func (loader productionStateLoader) LoadOrInitialize(context.Context) (enrollment.InstallationState, error) {
	return loader.state, nil
}

type productionRecoveryLoader struct{ value secrets.ErasureRecovery }

func (loader *productionRecoveryLoader) LoadErasureRecovery(context.Context) (secrets.ErasureRecovery, error) {
	return loader.value, nil
}

type productionJournal struct{ checkpoint *lifecycle.Checkpoint }

func (journal *productionJournal) Load() (*lifecycle.Checkpoint, error) {
	if journal.checkpoint == nil {
		return nil, nil
	}
	value := *journal.checkpoint
	return &value, nil
}
func (journal *productionJournal) Save(value lifecycle.Checkpoint) error {
	journal.checkpoint = &value
	return nil
}

type unavailableManagedData struct{}

func (unavailableManagedData) Stop(context.Context) error { return nil }
func (unavailableManagedData) Purge(context.Context) ([32]byte, error) {
	return [32]byte{}, lifecycle.ErrUnavailable
}

type recoveryManagedData struct {
	digest     [32]byte
	stopCalls  int
	purgeCalls int
}

func (managed *recoveryManagedData) Stop(context.Context) error {
	managed.stopCalls++
	return nil
}
func (managed *recoveryManagedData) Purge(context.Context) ([32]byte, error) {
	managed.purgeCalls++
	return managed.digest, nil
}

type productionCentral struct {
	clean     bool
	found     bool
	directive lifecycle.Directive
	acks      int
}

func (central *productionCentral) Check(context.Context, lifecycle.Capability) (lifecycle.Directive, bool, error) {
	return central.directive, central.found, nil
}
func (central *productionCentral) Acknowledge(context.Context, lifecycle.Capability, [32]byte) error {
	central.acks++
	return nil
}

func TestNodeS3StageRootRequiresPrecreatedDirectory(t *testing.T) {
	dataDir := t.TempDir()
	if err := os.Chmod(dataDir, 0o700); err != nil {
		t.Fatal("secure data directory")
	}
	if _, err := nodeS3StageRoot(dataDir); err == nil {
		t.Fatal("nodeS3StageRoot silently created an untrusted staging root")
	}

	want := filepath.Join(dataDir, "attachment-staging")
	if err := os.Mkdir(want, 0o700); err != nil {
		t.Fatal("create trusted staging root")
	}
	got, err := nodeS3StageRoot(dataDir)
	if err != nil || got != want {
		t.Fatal("nodeS3StageRoot rejected a precreated staging root")
	}
}

func TestNodeS3StageRootUsesConfiguredDirectRoot(t *testing.T) {
	dataDir := t.TempDir()
	configuredRoot := filepath.Join(t.TempDir(), "node-attachment-staging")
	if err := os.Mkdir(configuredRoot, 0o700); err != nil {
		t.Fatal("create configured direct staging root")
	}
	got, err := nodeS3StageRoot(dataDir, configuredRoot)
	if err != nil || got != configuredRoot {
		t.Fatalf("nodeS3StageRoot() = %q, %v; want %q", got, err, configuredRoot)
	}
}

func TestNodeS3StageRootRejectsSymlink(t *testing.T) {
	dataDir := t.TempDir()
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(dataDir, "attachment-staging")); err != nil {
		t.Fatal("create staging symlink")
	}
	if _, err := nodeS3StageRoot(dataDir); err == nil {
		t.Fatal("nodeS3StageRoot accepted a staging symlink")
	}
}

func TestStartupFailuresKeepHealthLiveAndReadinessUnavailable(t *testing.T) {
	// This fails if startup returns before the probe handler is installed, or if
	// a concrete migration/key/store failure is treated as liveness failure.
	startup := newStartupReadiness()
	handler := httpserver.NewClient(httpserver.Dependencies{Ready: aggregateReadiness(startup)})
	for name, err := range map[string]error{
		"migration": errors.New("node migration history is unavailable"),
		"key":       secrets.ErrKeyUnavailable,
		"store":     secrets.ErrCorrupt,
	} {
		t.Run(name, func(t *testing.T) {
			startup.Set(failingCheck{err: err})
			for _, probe := range []struct {
				path string
				want int
			}{
				{path: "/healthz", want: http.StatusOK},
				{path: "/readyz", want: http.StatusServiceUnavailable},
			} {
				req := httptest.NewRequest(http.MethodGet, probe.path, nil)
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, req)
				if got := recorder.Code; got != probe.want {
					t.Fatalf("%s status = %d, want %d", probe.path, got, probe.want)
				}
			}
		})
	}
}

// Task 5 must preserve Task 7's anti-resurrection ordering.  A failed restore
// check makes readiness unavailable and, critically, never starts the runtime
// (which would otherwise acquire the process lock and open provider secrets).
func TestRunNodeDoesNotStartRuntimeBeforeRestoreGateSucceeds(t *testing.T) {
	cfg := config.Config{ClientAddress: startupAddress(t), AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resources := nodeResources{runtime: &recordingRuntime{}}
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithRestoreGate(ctx, cfg, func(context.Context, config.Config) (nodeResources, error) { return resources, nil }, serveNodeServer, func(context.Context, nodeResources) restoreReadiness {
			return failingCheck{err: lifecycle.ErrErasurePending}
		})
	}()
	assertProbeStatus(t, cfg.ClientAddress, "/healthz", http.StatusOK)
	assertProbeStatus(t, cfg.ClientAddress, "/readyz", http.StatusServiceUnavailable)
	if resources.runtime.(*recordingRuntime).started() {
		t.Fatal("runtime started before restore gate succeeded")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal("node shutdown after failed restore gate")
	}
}

// The explicit restore seam also proves the success path: no invisible main
// placeholder owns lifecycle behavior once Task 7 supplies a real gate.
func TestRunNodeStartsRuntimeOnlyAfterRestoreGateSucceeds(t *testing.T) {
	cfg := config.Config{ClientAddress: startupAddress(t), AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime := &recordingRuntime{}
	resources := nodeResources{runtime: runtime}
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithRestoreGate(ctx, cfg, func(context.Context, config.Config) (nodeResources, error) { return resources, nil }, serveNodeServer, func(context.Context, nodeResources) restoreReadiness {
			return alwaysReady{}
		})
	}()
	assertProbeStatus(t, cfg.ClientAddress, "/healthz", http.StatusOK)
	deadline := time.Now().Add(2 * time.Second)
	for !runtime.started() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !runtime.started() {
		t.Fatal("runtime did not start after restore gate succeeded")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal("node shutdown after successful restore gate")
	}
}

// A production-shaped authentication assembly failure must be a terminal
// readiness failure. Otherwise a live listener can advertise readiness and
// reach the client surface despite having neither a verifier nor a dispatch
// owner for authenticated work.
func TestRunNodeAuthConfigurationFailureKeepsClientUnavailable(t *testing.T) {
	cfg := config.Config{ClientAddress: startupAddress(t), AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t)}
	runtime := &recordingRuntime{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithRestoreGateAndAuth(ctx, cfg, func(context.Context, config.Config) (nodeResources, error) {
			// Missing durable session dependencies make Configure fail through the
			// same production deferred-auth seam, after the restore gate passed.
			return nodeResources{runtime: runtime}, nil
		}, serveNodeServer, func(context.Context, nodeResources) restoreReadiness {
			return alwaysReady{}
		}, true)
	}()
	assertProbeStatus(t, cfg.ClientAddress, "/healthz", http.StatusOK)
	assertProbeStatus(t, cfg.ClientAddress, "/readyz", http.StatusServiceUnavailable)
	assertNodeStatus(t, cfg.ClientAddress, http.MethodPost, "/v1/messages", http.StatusServiceUnavailable)
	if runtime.started() {
		t.Fatal("runtime started after authentication configuration failed")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunNodeActivationConfigurationFailureCannotBeOverwrittenByRuntimeReadiness(t *testing.T) {
	cfg := config.Config{Production: true, EnrollmentEndpoint: "https://node.tail1234.ts.net:8443", ClientAddress: startupAddress(t), AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t)}
	runtime := &recordingRuntime{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithRestoreGate(ctx, cfg, func(context.Context, config.Config) (nodeResources, error) {
			// Missing activation state/authority makes Configure fail while the
			// restore gate and runtime are otherwise ready.
			return nodeResources{runtime: runtime}, nil
		}, serveNodeServer, func(context.Context, nodeResources) restoreReadiness { return alwaysReady{} })
	}()
	assertProbeStatus(t, cfg.ClientAddress, "/healthz", http.StatusOK)
	assertProbeStatus(t, cfg.ClientAddress, "/readyz", http.StatusServiceUnavailable)
	// A genesis finds no activation owner: the generic unavailable answer.
	if status := postHotActivation(t, cfg.ClientAddress, hotActivationBody(t, "unconfigured")); status != http.StatusNotFound {
		t.Fatalf("genesis status=%d, want 404", status)
	}
	if runtime.started() {
		t.Fatal("runtime started after activation configuration failed")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunKeepsConfiguredListenersLiveForConcreteSecretStartupFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *config.Config, *pgxpool.Pool)
		want   error
	}{
		{name: "wrong mounted key", mutate: func(t *testing.T, cfg *config.Config, _ *pgxpool.Pool) {
			writeStartupKey(t, cfg.MasterKeyFile, startupKey(2))
		}, want: secrets.ErrKeyUnavailable},
		{name: "missing mounted key", mutate: func(t *testing.T, cfg *config.Config, _ *pgxpool.Pool) {
			cfg.MasterKeyFile = filepath.Join(t.TempDir(), "missing")
		}, want: secrets.ErrKeyUnavailable},
		{name: "bad persisted key check", mutate: func(t *testing.T, _ *config.Config, pool *pgxpool.Pool) {
			if _, err := pool.Exec(context.Background(), "UPDATE node_secret_key_state SET active_check_ciphertext=set_byte(active_check_ciphertext,0,get_byte(active_check_ciphertext,0)#1)"); err != nil {
				t.Fatal("mutate persisted key check")
			}
		}, want: secrets.ErrKeyUnavailable},
		{name: "unresumable rewrapping", mutate: func(t *testing.T, _ *config.Config, pool *pgxpool.Pool) {
			if _, err := pool.Exec(context.Background(), "UPDATE node_secret_key_state SET state='rewrapping',target_version=2,target_check_nonce=active_check_nonce,target_check_ciphertext=active_check_ciphertext"); err != nil {
				t.Fatal("mutate rewrapping state")
			}
		}, want: secrets.ErrKeyUnavailable},
		{name: "migration history mismatch", mutate: func(t *testing.T, _ *config.Config, pool *pgxpool.Pool) {
			if _, err := pool.Exec(context.Background(), "UPDATE node_schema_migrations SET checksum=decode(repeat('ff',32),'hex') WHERE version=8"); err != nil {
				t.Fatal("mutate migration checksum")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, pool := preparedStartupNode(t)
			tc.mutate(t, &cfg, pool)
			if resources, err := initializeNode(context.Background(), cfg); err == nil {
				resources.Close()
				t.Fatal("concrete initializeNode unexpectedly succeeded")
			} else if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatal("initializeNode returned the wrong stable failure category")
			}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- runNode(ctx, cfg, initializeNode, serveNodeServer) }()
			assertProbeStatus(t, cfg.ClientAddress, "/healthz", http.StatusOK)
			assertProbeStatus(t, cfg.ClientAddress, "/readyz", http.StatusServiceUnavailable)
			assertProbeStatus(t, cfg.AdminAddress, "/healthz", http.StatusOK)
			assertProbeStatus(t, cfg.AdminAddress, "/readyz", http.StatusServiceUnavailable)
			assertProbeStatus(t, cfg.MetricsAddress, "/metrics", http.StatusOK)
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal("runNode shutdown failed")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("runNode did not close configured listeners")
			}
		})
	}
}

func TestProductionClientServerRequiresTLS13(t *testing.T) {
	cfg := config.Config{ClientAddress: "node.private-beta.ts.net:8443", ClientPublicURL: "https://node.private-beta.ts.net:8443"}
	server := newServer(cfg.ClientAddress, http.NotFoundHandler(), cfg)
	if server.TLSConfig == nil || server.TLSConfig.MinVersion != tls.VersionTLS13 {
		t.Fatalf("production client TLS minimum = %#v", server.TLSConfig)
	}
	admin := newServer("127.0.0.1:8081", http.NotFoundHandler(), cfg)
	if admin.TLSConfig != nil {
		t.Fatal("private admin listener inherited public client TLS configuration")
	}
}

func TestConcreteRuntimeInitializesAttachmentLifecycleBeforeReadiness(t *testing.T) {
	cfg, pool := preparedStartupNode(t)
	defer pool.Close()
	if _, err := pool.Exec(context.Background(), "INSERT INTO node_accounts(id) VALUES($1)", "10000000-0000-4000-8000-000000000099"); err != nil {
		t.Fatal("test operation failed")
	}
	resources, err := initializeNode(context.Background(), cfg)
	if err != nil {
		t.Fatal("test assertion failed")
	}
	defer resources.Close()
	if resources.clientAPI == nil {
		t.Fatal("concrete runtime did not assemble a deferred client API coordinator")
	}
	resources.clientAPI.SetMutationAuthority(&nodeClientAssemblyAuthority{})
	if err := resources.attachments.Ready(context.Background()); err == nil {
		t.Fatal("attachment lifecycle became ready before runtime lock/bootstrap")
	}
	ctx, cancel := context.WithCancel(context.Background())
	runtimeDone := startNodeRuntime(ctx, resources.runtime)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := resources.attachments.Ready(context.Background()); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := resources.attachments.Ready(context.Background()); err != nil {
		cancel()
		if runtimeErr := <-runtimeDone; runtimeErr != nil {
			t.Fatalf("runtime attachment bootstrap = %v", runtimeErr)
		}
		t.Fatal("attachment lifecycle did not become ready")
	}
	var rootCount int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM node_secrets WHERE secret_kind IN ('attachment_blob_locator_key','attachment_blob_wrap_root')").Scan(&rootCount); err != nil || rootCount != 2 {
		cancel()
		<-runtimeDone
		t.Fatal("test assertion failed")
	}
	cancel()
	if err := <-runtimeDone; err != nil {
		t.Fatalf("runtime after attachment startup = %v", err)
	}
}

func preparedStartupNode(t *testing.T) (config.Config, *pgxpool.Pool) {
	t.Helper()
	baseURL := os.Getenv("TEST_POSTGRES_URL")
	if baseURL == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for concrete Sync Node startup probes")
	}
	base, err := pgxpool.New(context.Background(), baseURL)
	if err != nil {
		t.Fatal("test operation failed")
	}
	schema := fmt.Sprintf("node_startup_%d", time.Now().UnixNano())
	if _, err := base.Exec(context.Background(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		base.Close()
		t.Fatal("test operation failed")
	}
	startupURL := schemaURL(t, baseURL, schema)
	pool, err := pgxpool.New(context.Background(), startupURL)
	if err != nil {
		base.Close()
		t.Fatal("test operation failed")
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = base.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		base.Close()
	})
	directory := attachmenttest.Root(t)
	attachmentDirectory := filepath.Join(directory, "attachments")
	if err := os.Mkdir(attachmentDirectory, 0o700); err != nil {
		t.Fatal("test operation failed")
	}
	attachmentDirectory, err = filepath.EvalSymlinks(attachmentDirectory)
	if err != nil {
		t.Fatal("test operation failed")
	}
	databaseURLFile := filepath.Join(directory, "database-url")
	if err := os.WriteFile(databaseURLFile, []byte(startupURL), 0o600); err != nil {
		t.Fatal("test operation failed")
	}
	keyPath := filepath.Join(directory, "master-key")
	writeStartupKey(t, keyPath, startupKey(1))
	dataDir := filepath.Join(directory, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal("test operation failed")
	}
	backupKeyPath := filepath.Join(directory, "backup-key")
	writeStartupKey(t, backupKeyPath, startupKey(2))
	accountManifest, accountRoot := startupAccountAuthority(t, directory)
	cfg := config.Config{
		DatabaseURLFile: databaseURLFile, MasterKeyFile: keyPath, MasterKeyVersion: 1,
		DataDir: dataDir, BackupKeyFile: backupKeyPath,
		AttachmentStorage: "filesystem", AttachmentDirectory: attachmentDirectory, AttachmentQuotaBytes: 100 << 20,
		ClientAddress: startupAddress(t), AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t),
		AccountBootstrapManifestFile: accountManifest, AccountOfflineRootKeyID: "startup-account-root", AccountOfflineRootPublicKeyFile: accountRoot,
	}
	resources, err := initializeNode(context.Background(), cfg)
	if err != nil {
		t.Fatal("test assertion failed")
	}
	resources.Close()
	return cfg, pool
}

// startupAccountAuthority supplies a real, separately pinned public
// pagination authority. Startup assembly exercises Configure after a V3
// activation, so a placeholder document would only move the failure from the
// missing-mount boundary into manifest verification.
func startupAccountAuthority(t *testing.T, directory string) (string, string) {
	t.Helper()
	root, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pagination, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	manifest := account.SignedManifest{RootKeyID: "startup-account-root", Version: 1, NotBefore: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour), Keys: []account.ManifestKey{{ID: "startup-pagination", Purpose: account.PurposeTrustPagination, PublicKey: elliptic.Marshal(elliptic.P256(), pagination.X, pagination.Y), NotBefore: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour), Status: account.KeyActive}}}
	manifest.RootSignature = startupLowSSignature(t, root, account.ManifestTranscript(manifest))
	service, err := account.NewManifestService(account.ManifestConfig{Roots: testRootSet(manifest.RootKeyID, elliptic.Marshal(elliptic.P256(), root.X, root.Y)), Manifests: []account.SignedManifest{manifest}, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	manifestWire, _, _, err := service.BootstrapResponse(now)
	if err != nil {
		t.Fatal(err)
	}
	manifestPath, rootPath := filepath.Join(directory, "account-bootstrap-manifest.json"), filepath.Join(directory, "account-offline-root-public")
	if err := os.WriteFile(manifestPath, manifestWire, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootPath, []byte(base64.RawURLEncoding.EncodeToString(elliptic.Marshal(elliptic.P256(), root.X, root.Y))), 0o644); err != nil {
		t.Fatal(err)
	}
	return manifestPath, rootPath
}

func startupLowSSignature(t *testing.T, key *ecdsa.PrivateKey, transcript []byte) []byte {
	t.Helper()
	digest := sha256.Sum256(transcript)
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if s.Cmp(new(big.Int).Rsh(elliptic.P256().Params().N, 1)) > 0 {
		s.Sub(elliptic.P256().Params().N, s)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signature
}

func schemaURL(t *testing.T, rawURL, schema string) string {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal("test operation failed")
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func startupKey(seed byte) (key [32]byte) {
	for index := range key {
		key[index] = seed + byte(index)
	}
	return key
}

func writeStartupKey(t *testing.T, path string, key [32]byte) {
	t.Helper()
	if err := os.WriteFile(path, key[:], 0o600); err != nil {
		t.Fatal("test operation failed")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal("test operation failed")
	}
}

func startupAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("test operation failed")
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal("test operation failed")
	}
	return address
}

func assertProbeStatus(t *testing.T, address, path string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		response, err := http.Get("http://" + address + path)
		if err == nil {
			got := response.StatusCode
			_ = response.Body.Close()
			if got != want {
				t.Fatalf("%s status = %d, want %d", path, got, want)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("configured listener did not serve %s", path)
}

func assertNodeStatus(t *testing.T, address, method, path string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		request, err := http.NewRequest(method, "http://"+address+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := http.DefaultClient.Do(request)
		if err == nil {
			got := response.StatusCode
			_ = response.Body.Close()
			if got != want {
				t.Fatalf("%s %s status = %d, want %d", method, path, got, want)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("configured listener did not serve %s %s", method, path)
}

func TestProviderCoherenceAllowsNoMailboxesButRejectsUnenrolled(t *testing.T) {
	if err := (providerCoherence{Enrolled: true}).Ready(context.Background()); err != nil {
		t.Fatal("test assertion failed")
	}
	if err := (providerCoherence{}).Ready(context.Background()); err == nil {
		t.Fatal("unenrolled node was coherent")
	}
}

func TestServeClientUsesTLSForPublicEndpoint(t *testing.T) {
	server := &http.Server{Addr: "127.0.0.1:0"}
	err := serveClient(server, config.Config{
		ClientPublicURL:   "https://node.example.test",
		ClientTLSCertFile: "/missing/client.crt",
		ClientTLSKeyFile:  "/missing/client.key",
	})
	if err == nil {
		t.Fatal("serveClient() accepted missing TLS credentials for public endpoint")
	}
}

func TestNewServerPreservesProviderMutationWriteBudget(t *testing.T) {
	cfg := config.Config{
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      config.ProviderMutationWriteTimeout,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 * 1024,
	}
	server := newServer("127.0.0.1:0", http.NotFoundHandler(), cfg)
	if server.WriteTimeout != config.ProviderMutationWriteTimeout {
		t.Fatalf("client server write timeout = %s, want %s", server.WriteTimeout, config.ProviderMutationWriteTimeout)
	}
	if server.ReadTimeout != 15*time.Second || server.ReadHeaderTimeout != 5*time.Second {
		t.Fatalf("client server read timeouts changed: header=%s read=%s", server.ReadHeaderTimeout, server.ReadTimeout)
	}
}

// Shutdown must fence new client admission before listener shutdown, then let
// Server.Shutdown drain the request that was already admitted. Attachment
// policy and runtime owners remain live for that request; stopping either
// first could race an in-flight attachment stream or durable mutation.
func TestShutdownNodeServersDrainsAdmittedClientBeforeStoppingLifecycle(t *testing.T) {
	baseAdmission := newStartupReadiness()
	baseAdmission.Set(alwaysReady{})
	entered, release, completed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	dispatches := 0
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if err := baseAdmission.Ready(request.Context()); err != nil {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		mu.Lock()
		dispatches++
		mu.Unlock()
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		close(completed)
		writer.WriteHeader(http.StatusOK)
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		select {
		case <-serverDone:
		default:
		}
	})
	responseDone := make(chan error, 1)
	go func() {
		response, requestErr := http.Get("http://" + listener.Addr().String())
		if response != nil {
			_ = response.Body.Close()
		}
		responseDone <- requestErr
	}()
	<-entered

	attachments := &shutdownAttachmentLifecycle{completed: completed}
	runtimeStopped := make(chan struct{})
	cancelRuntime := func() {
		attachments.recordRuntimeCancel()
		close(runtimeStopped)
	}
	shutdownDone := make(chan struct {
		safe bool
		err  error
	}, 1)
	go func() {
		safe, err := shutdownNodeServers(context.Background(), baseAdmission, []*http.Server{server}, attachments, cancelRuntime, runtimeStopped)
		shutdownDone <- struct {
			safe bool
			err  error
		}{safe: safe, err: err}
	}()
	deadline := time.Now().Add(time.Second)
	for baseAdmission.Ready(context.Background()) == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err := baseAdmission.Ready(context.Background()); err == nil {
		t.Fatal("shutdown left base client admission open")
	}
	postShutdown := httptest.NewRecorder()
	handler.ServeHTTP(postShutdown, httptest.NewRequest(http.MethodGet, "http://node.test/v1/snapshot", nil))
	mu.Lock()
	gotDispatches := dispatches
	mu.Unlock()
	if postShutdown.Code != http.StatusServiceUnavailable || gotDispatches != 1 {
		t.Fatalf("post-shutdown admission = %d dispatches=%d, want 503 and only the inflight dispatch", postShutdown.Code, gotDispatches)
	}
	if attachments.stopped() || attachments.runtimeCanceled() {
		t.Fatal("lifecycle stopped before the admitted client request drained")
	}
	close(release)
	if err := <-responseDone; err != nil {
		t.Fatalf("inflight client request = %v", err)
	}
	if result := <-shutdownDone; result.err != nil || !result.safe {
		t.Fatalf("ordered shutdown = safe=%t err=%v", result.safe, result.err)
	}
	if !attachments.stoppedAfterCompletion() || !attachments.runtimeCanceledAfterCompletion() {
		t.Fatal("attachment/runtime teardown preceded admitted client completion")
	}
	if err := <-serverDone; !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("client server exit = %v", err)
	}
}

// A deadline while Server.Shutdown is still waiting for an admitted request is
// not teardown-safe. Closing attachment or SQL resources at that point would
// reintroduce the exact in-flight handler race; the runtime still gets its ordered
// cancel, since the process exits after a failed drain (OPS-3).
func TestShutdownNodeServersKeepsLifecycleLiveWhenClientDrainDeadlineExpires(t *testing.T) {
	baseAdmission := newStartupReadiness()
	baseAdmission.Set(alwaysReady{})
	entered, release := make(chan struct{}), make(chan struct{})
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if err := baseAdmission.Ready(request.Context()); err != nil {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		writer.WriteHeader(http.StatusOK)
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		unblock()
		_ = server.Close()
		select {
		case <-serverDone:
		default:
		}
	})
	requestDone := make(chan error, 1)
	go func() {
		response, requestErr := http.Get("http://" + listener.Addr().String())
		if response != nil {
			_ = response.Body.Close()
		}
		requestDone <- requestErr
	}()
	<-entered

	attachments := &shutdownAttachmentLifecycle{}
	runtimeStopped := make(chan struct{})
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	safe, err := shutdownNodeServers(shutdownCtx, baseAdmission, []*http.Server{server}, attachments, attachments.recordRuntimeCancel, runtimeStopped)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown deadline error = %v, want deadline exceeded", err)
	}
	if safe {
		t.Fatal("deadline-expired shutdown reported teardown safe")
	}
	if attachments.stopped() {
		t.Fatal("deadline-expired shutdown tore down attachment lifecycle before client handler drained")
	}
	unblock()
	if err := <-requestDone; err != nil {
		t.Fatalf("inflight request after shutdown deadline = %v", err)
	}
}

// runNode deliberately separates its parent cancellation from Runtime's
// context. Parent cancellation begins the listener-drain sequence; only that
// sequence may cancel runtime after admitted client work has completed.
func TestRunNodeRuntimeContextWaitsForExplicitOrderedTeardown(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	runtimeCtx, cancelRuntime := newNodeRuntimeContext(parent)
	cancelParent()
	if err := runtimeCtx.Err(); err != nil {
		t.Fatalf("parent cancellation reached runtime before ordered teardown: %v", err)
	}
	cancelRuntime()
	if !errors.Is(runtimeCtx.Err(), context.Canceled) {
		t.Fatalf("explicit runtime cancellation = %v, want canceled", runtimeCtx.Err())
	}
}

type shutdownAttachmentLifecycle struct {
	completed                                  <-chan struct{}
	mu                                         sync.Mutex
	stopCalled, cancelCalled                   bool
	stopAfterCompletion, cancelAfterCompletion bool
}

func (lifecycle *shutdownAttachmentLifecycle) Ready(context.Context) error { return nil }
func (lifecycle *shutdownAttachmentLifecycle) Start(context.Context, identity.AccountID, attachment.PartSource) (attachment.AttachmentRepository, error) {
	return nil, errors.New("not used")
}
func (lifecycle *shutdownAttachmentLifecycle) Stop() error {
	lifecycle.mu.Lock()
	lifecycle.stopCalled = true
	select {
	case <-lifecycle.completed:
		lifecycle.stopAfterCompletion = true
	default:
	}
	lifecycle.mu.Unlock()
	return nil
}
func (*shutdownAttachmentLifecycle) Close() error { return nil }
func (lifecycle *shutdownAttachmentLifecycle) recordRuntimeCancel() {
	lifecycle.mu.Lock()
	lifecycle.cancelCalled = true
	select {
	case <-lifecycle.completed:
		lifecycle.cancelAfterCompletion = true
	default:
	}
	lifecycle.mu.Unlock()
}
func (lifecycle *shutdownAttachmentLifecycle) stopped() bool {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	return lifecycle.stopCalled
}
func (lifecycle *shutdownAttachmentLifecycle) runtimeCanceled() bool {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	return lifecycle.cancelCalled
}
func (lifecycle *shutdownAttachmentLifecycle) stoppedAfterCompletion() bool {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	return lifecycle.stopCalled && lifecycle.stopAfterCompletion
}
func (lifecycle *shutdownAttachmentLifecycle) runtimeCanceledAfterCompletion() bool {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	return lifecycle.cancelCalled && lifecycle.cancelAfterCompletion
}

func TestRedactsSensitiveLogAttributes(t *testing.T) {
	redacted := redactLogAttribute(nil, slog.String("master_key", "super-secret"))
	if got := redacted.Value.String(); got != "[REDACTED]" {
		t.Fatalf("redacted value = %q", got)
	}
	plain := redactLogAttribute(nil, slog.String("component", "sync-node"))
	if got := plain.Value.String(); got != "sync-node" {
		t.Fatalf("plain value = %q", got)
	}
}

type alwaysReady struct{}

func (alwaysReady) Ready(context.Context) error { return nil }

type failingCheck struct{ err error }

func (check failingCheck) Ready(context.Context) error { return check.err }

type recordingRuntime struct {
	mu           sync.Mutex
	startedValue bool
}

func (runtime *recordingRuntime) Run(ctx context.Context) error {
	runtime.mu.Lock()
	runtime.startedValue = true
	runtime.mu.Unlock()
	<-ctx.Done()
	return nil
}

func (runtime *recordingRuntime) Ready(context.Context) error        { return nil }
func (runtime *recordingRuntime) ServingReady(context.Context) error { return nil }

func (runtime *recordingRuntime) started() bool {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	return runtime.startedValue
}

func TestDeferredActivationBindsOnlyTheValidatedBootstrapVerifier(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	start := bytes.Index(source, []byte("func (activation *deferredActivation) Configure"))
	if start < 0 {
		t.Fatal("deferred activation Configure seam is absent")
	}
	remainder := source[start:]
	end := bytes.Index(remainder[1:], []byte("\nfunc "))
	if end < 0 {
		t.Fatal("deferred activation Configure seam is unbounded")
	}
	configure := remainder[:end+1]
	load := bytes.Index(configure, []byte("loaded, descriptorErr := loadBindableBootstrapVerifier(ctx, bootstrap, activation.record, origin)"))
	bind := bytes.Index(configure, []byte("store.BindBootstrap(ctx, state.Revision, loaded.Binding())"))
	if load < 0 || bind < 0 || load > bind || bytes.Count(configure, []byte("store.BindBootstrap(")) != 1 {
		t.Fatal("the bootstrap binding must consume only the validated verifier")
	}
	if bytes.Contains(configure, []byte("cfg.LoadBootstrapVerifier()")) {
		t.Fatal("Configure must not load an unvalidated verifier")
	}
}

const bindableVerifierForTest = `{"capabilityID":"AQIDBAUGBwgJCgsMDQ4PEA","capabilityVerifier":"6zNRjGPk4JoRGNU83lTPvEivR9aiOX2Hkbqrr8rNvps","canonicalOrigin":"https://node.tailnet.ts.net:18443","kind":"sync-node.bootstrap-verifier.v3","nodeDeviceID":"11111111-1111-4111-8111-111111111111","purpose":"genesis","signingKeyDigest":"ERERERERERERERERERERERERERERERERERERERERERE"}`

const bindableVerifierV2ForTest = `{"capabilityID":"AQIDBAUGBwgJCgsMDQ4PEA","capabilityVerifier":"6zNRjGPk4JoRGNU83lTPvEivR9aiOX2Hkbqrr8rNvps","canonicalOrigin":"https://node.tailnet.ts.net:18443","centralAudience":"plainpost-central-private-beta","kind":"sync-node.bootstrap-verifier.v2","nodeDeviceID":"11111111-1111-4111-8111-111111111111","signingKeyDigest":"ERERERERERERERERERERERERERERERERERERERERERE"}`

func TestLoadBindableBootstrapVerifierRequiresAPinnedOriginAndV3(t *testing.T) {
	for _, test := range []struct {
		name, document, endpoint, stage string
	}{
		{name: "matching v3", document: bindableVerifierForTest, endpoint: "https://node.tailnet.ts.net:18443"},
		{name: "a v2 Central verifier", document: bindableVerifierV2ForTest, endpoint: "https://node.tailnet.ts.net:18443", stage: "activation-bootstrap-verifier"},
		{name: "origin mismatch", document: bindableVerifierForTest, endpoint: "https://other.tailnet.ts.net:18443", stage: "activation-bootstrap-verifier"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(previous) })
			t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
			path := filepath.Join(t.TempDir(), "node-bootstrap-verifier.json")
			if err := os.WriteFile(path, []byte(test.document), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := config.Config{BootstrapVerifierFile: path, EnrollmentEndpoint: test.endpoint}
			loaded, err := loadBindableBootstrapVerifier(context.Background(), singleModeBootstrapSource(cfg), tenant.Record{}, cfg.EnrollmentEndpoint)
			if test.stage == "" {
				if err != nil {
					t.Fatalf("loadBindableBootstrapVerifier() = %v, want bindable", err)
				}
				if loaded.CanonicalOrigin != test.endpoint || loaded.CapabilityID.String() != "AQIDBAUGBwgJCgsMDQ4PEA" {
					t.Fatal("bindable verifier lost its public pins")
				}
				if logs.Len() != 0 {
					t.Fatalf("bindable verifier emitted diagnostics: %q", logs.String())
				}
				return
			}
			if err == nil || err.Error() != "node bootstrap verifier is unavailable" {
				t.Fatalf("loadBindableBootstrapVerifier() = %v, want generic unavailability", err)
			}
			if loaded != (enrollment.BootstrapDescriptor{}) {
				t.Fatal("rejected verifier must not be returned for binding")
			}
			if !strings.Contains(logs.String(), "stage="+test.stage) {
				t.Fatalf("diagnostics = %q, want stage %s", logs.String(), test.stage)
			}
			if strings.Contains(logs.String(), "6zNRjGPk4JoRGNU8") || strings.Contains(logs.String(), "plainpost-central-private-beta") || strings.Contains(logs.String(), "api.plainpost.dev") {
				t.Fatal("diagnostics must not echo verifier or audience values")
			}
		})
	}
}

// The alternate constructor owns a real manager and account saga. Holding the
// runtime quiescer keeps Stop's operation token admitted while Close contends.
func TestRestoreReadinessCloseFailurePreservesDependencies(t *testing.T) {
	readiness, _, release, ownerDone, verify := heldAlternateRestoreReadiness(t)
	if err := readiness.Close(); err == nil {
		t.Fatal("expected competing concrete owner close failure")
	}
	verify()
	release()
	if err := <-ownerDone; err != nil {
		t.Fatal("concrete owner cleanup failed")
	}
}

func TestRestoreReadinessCloseCanRetryAfterOwnerFailure(t *testing.T) {
	readiness, _, release, ownerDone, _ := heldAlternateRestoreReadiness(t)
	if err := readiness.Close(); err == nil {
		t.Fatal("expected competing concrete owner close failure")
	}
	release()
	if err := <-ownerDone; err != nil {
		t.Fatal("concrete owner cleanup failed")
	}
	if err := readiness.Close(); err != nil {
		t.Fatal("readiness retained retryable owner failure")
	}
	if _, err := readiness.journal.Load(); err == nil {
		t.Fatal("successful close left checkpoint descriptor live")
	}
}

type heldRestoreRuntime struct {
	nodeRuntime
	entered chan struct{}
	release chan struct{}
}

func (runtime *heldRestoreRuntime) Quiesce(ctx context.Context) (func(), error) {
	close(runtime.entered)
	select {
	case <-runtime.release:
		return func() {}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func heldAlternateRestoreReadiness(t *testing.T) (*productionRestoreReadiness, nodeResources, func(), <-chan error, func()) {
	return heldAlternateRestoreReadinessMode(t, true)
}

func heldAlternateRestoreReadinessMode(t *testing.T, competingClose bool) (*productionRestoreReadiness, nodeResources, func(), <-chan error, func()) {
	t.Helper()
	cfg, _ := preparedStartupNode(t)
	cfg.EnrollmentEndpoint = nodeAccountTestOrigin
	resources, err := initializeNode(context.Background(), cfg)
	if err != nil {
		t.Fatal("concrete resources unavailable")
	}
	t.Cleanup(func() { _ = resources.Close() })
	active := installNodeAccountState(t, cfg, resources)
	cfg.BackupRoot = t.TempDir()
	// Preserve the shared manager's own cleanup owner; only the constructor's
	// local copy omits it, selecting the real alternate production branch.
	alternate := resources
	alternate.operations = nil
	runtime := &heldRestoreRuntime{nodeRuntime: resources.runtime, entered: make(chan struct{}), release: make(chan struct{})}
	alternate.runtime = runtime
	gate, err := newProductionRestoreReadiness(context.Background(), alternate, cfg)
	if err != nil {
		t.Fatal("alternate constructor failed")
	}
	readiness := gate.(*productionRestoreReadiness)
	if readiness.ownedOperations == nil {
		t.Fatal("alternate manager was not constructed")
	}
	t.Cleanup(func() { _ = readiness.Close() })
	checkpoint := lifecycle.Checkpoint{Version: 1, TargetHandle: [32]byte{1}, Generation: 1, Phase: lifecycle.PhasePrepared, AuthenticationTag: [32]byte{2}}
	if err := readiness.journal.Save(checkpoint); err != nil {
		t.Fatal("checkpoint setup failed")
	}
	activation := backup.ActivationIdentity{AccountID: active.AccountID, NodeID: active.NodeID}
	if err := readiness.evidence.SaveClean(context.Background(), activation, time.Hour); err != nil {
		t.Fatal("evidence setup failed")
	}
	recovery := readiness.recovery.(*secrets.FileErasureRecoveryStore)
	_, beforeRecoveryErr := recovery.Load(context.Background())
	operations := readiness.ownedOperations
	operations.mu.Lock()
	owned := operations.owned[active.AccountID]
	adopted := operations.config.recoveryStore == recovery
	operations.mu.Unlock()
	if owned == nil || owned.saga == nil || !adopted {
		t.Fatal("actual account saga/recovery ownership missing")
	}
	stopDone := make(chan error, 1)
	go func() { stopDone <- owned.saga.Stop(context.Background()) }()
	select {
	case <-runtime.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("actual saga never entered runtime drain")
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			close(runtime.release)
			if err := <-stopDone; err != nil {
				t.Error("actual saga stop failed")
			}
		})
	}
	t.Cleanup(release)
	ownerDone := make(chan error, 1)
	if competingClose {
		go func() { ownerDone <- operations.Close(context.Background()) }()
		deadline := time.Now().Add(5 * time.Second)
		for {
			operations.mu.Lock()
			closing := operations.closing
			operations.mu.Unlock()
			if closing {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("concrete close never admitted")
			}
			time.Sleep(time.Millisecond)
		}
	}

	verify := func() {
		if got, err := readiness.journal.Load(); err != nil || got == nil || *got != checkpoint {
			t.Error("owner failure destroyed usable checkpoint")
		}
		if err := readiness.journal.Save(checkpoint); err != nil {
			t.Error("owner failure prevented checkpoint write")
		}
		if err := readiness.evidence.Verify(context.Background(), activation); err != nil {
			t.Error("owner failure destroyed usable deletion evidence")
		}
		if err := readiness.evidence.SaveClean(context.Background(), activation, time.Hour); err != nil {
			t.Error("owner failure prevented evidence write")
		}
		if _, err := recovery.Load(context.Background()); !errors.Is(err, beforeRecoveryErr) {
			t.Error("owner failure closed external recovery")
		}
		if err := resources.repository.Ready(context.Background()); err != nil {
			t.Error("owner failure closed shared backend")
		}
	}
	return readiness, resources, release, ownerDone, verify
}

type closeProbeRestoreGate struct {
	mu       sync.Mutex
	closes   int
	closeErr error
}

func (*closeProbeRestoreGate) Ready(context.Context) error { return nil }
func (gate *closeProbeRestoreGate) Close() error {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	gate.closes++
	return gate.closeErr
}
func (gate *closeProbeRestoreGate) count() int {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.closes
}

type closeProbeAttachments struct {
	readyAttachmentLifecycle
	mu     sync.Mutex
	closes int
}

func (a *closeProbeAttachments) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closes++
	return nil
}
func (a *closeProbeAttachments) count() int { a.mu.Lock(); defer a.mu.Unlock(); return a.closes }

func TestArchitectureProbeReadinessCloseFailureKeepsBackendsAlive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gate := &closeProbeRestoreGate{closeErr: errors.New("owned lifecycle still active")}
	attachments := &closeProbeAttachments{}
	runtime := &recordingRuntime{}
	listen := func(server *http.Server, _ config.Config, _ bool) error { <-ctx.Done(); return http.ErrServerClosed }
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithRestoreGate(ctx, config.Config{}, func(context.Context, config.Config) (nodeResources, error) {
			return nodeResources{runtime: runtime, attachments: attachments}, nil
		}, listen, func(context.Context, nodeResources) restoreReadiness { return gate })
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !runtime.started() {
		if time.Now().After(deadline) {
			t.Fatal("runtime not started")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, gate.closeErr) {
		t.Fatalf("close error not surfaced: %v", err)
	}
	if gate.count() != 1 || attachments.count() != 0 {
		t.Fatalf("readiness closes=%d backend closes=%d", gate.count(), attachments.count())
	}
}

func TestArchitectureProbeUnsafeHTTPDrainKeepsReadinessAlive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gate := &closeProbeRestoreGate{}
	runtime := &heldShutdownRuntime{started: make(chan struct{}), done: make(chan error)}
	defer close(runtime.done)
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	address := make(chan string, 1)
	listen := func(server *http.Server, _ config.Config, client bool) error {
		if !client {
			<-ctx.Done()
			return http.ErrServerClosed
		}
		server.Handler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(entered); <-release })
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		address <- listener.Addr().String()
		return server.Serve(listener)
	}
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithRestoreGate(ctx, config.Config{}, func(context.Context, config.Config) (nodeResources, error) {
			return nodeResources{runtime: runtime}, nil
		}, listen, func(context.Context, nodeResources) restoreReadiness { return gate })
	}()
	url := "http://" + <-address
	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		response, _ := http.Get(url)
		if response != nil {
			_ = response.Body.Close()
		}
	}()
	<-entered
	<-runtime.started
	cancel()
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unsafe drain result: %v", err)
	}
	if gate.count() != 0 {
		t.Fatal("unsafe HTTP drain closed readiness dependencies")
	}
	releaseOnce.Do(func() { close(release) })
	<-requestDone
}

func readinessContextCloser(t *testing.T, gate restoreReadiness) interface{ CloseContext(context.Context) error } {
	t.Helper()
	closer, ok := gate.(interface{ CloseContext(context.Context) error })
	if !ok {
		t.Fatal("production readiness lacks context-aware close")
	}
	return closer
}

func TestRestoreReadinessCloseCancellationUsesActualAlternateOwner(t *testing.T) {
	readiness, _, release, _, verify := heldAlternateRestoreReadinessMode(t, false)
	closer := readinessContextCloser(t, readiness)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- closer.CloseContext(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		readiness.ownedOperations.mu.Lock()
		admitted := readiness.ownedOperations.closing
		readiness.ownedOperations.mu.Unlock()
		if admitted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("close not admitted into concrete manager")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("owner cancellation: %v", err)
	}
	verify()
	release()
	if err := closer.CloseContext(context.Background()); err != nil {
		t.Fatalf("owner retry: %v", err)
	}
}

type heldReadinessInstallation struct{ entered, release chan struct{} }

func (loader *heldReadinessInstallation) LoadOrInitialize(context.Context) (enrollment.InstallationState, error) {
	close(loader.entered)
	<-loader.release
	return enrollment.InstallationState{Revision: 1}, nil
}

type closeCountJournal struct {
	productionJournal
	mu               sync.Mutex
	closes           int
	err              error
	entered, release chan struct{}
}

func (journal *closeCountJournal) Close() error {
	journal.mu.Lock()
	journal.closes++
	journal.mu.Unlock()
	if journal.entered != nil {
		close(journal.entered)
		<-journal.release
	}
	return journal.err
}
func (journal *closeCountJournal) count() int {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	return journal.closes
}

func TestRestoreReadinessCloseJoinsReadyAndKeepsCanceledJoinerIndependent(t *testing.T) {
	loader := &heldReadinessInstallation{entered: make(chan struct{}), release: make(chan struct{})}
	journal := &closeCountJournal{}
	gate := &productionRestoreReadiness{installation: loader, journal: journal}
	closer := readinessContextCloser(t, gate)
	readyDone := make(chan error, 1)
	go func() { readyDone <- gate.Ready(context.Background()) }()
	<-loader.entered
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	defer cancelLeader()
	admittedContext := &observedReadinessCloseContext{Context: leaderCtx, entered: make(chan struct{})}
	leaderDone := make(chan error, 1)
	go func() { leaderDone <- closer.CloseContext(admittedContext) }()
	select {
	case <-admittedContext.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("close admission missing")
	}

	if err := gate.Ready(context.Background()); err == nil {
		t.Fatal("Ready admitted after close")
	}
	joinCtx, cancelJoin := context.WithCancel(context.Background())
	cancelJoin()
	if err := closer.CloseContext(joinCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("join cancellation: %v", err)
	}
	select {
	case err := <-leaderDone:
		t.Fatalf("joiner ended leader: %v", err)
	default:
	}
	if journal.count() != 0 {
		t.Fatal("active Ready lost dependencies")
	}
	cancelLeader()
	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader cancellation: %v", err)
	}
	if journal.count() != 0 {
		t.Fatal("canceled close retired active Ready dependencies")
	}
	close(loader.release)
	// The held Ready finishes (a fresh installation has nothing to gate yet,
	// so its own answer is unavailable); only its completion matters here.
	<-readyDone
	if err := closer.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := gate.Ready(context.Background()); err == nil {
		t.Fatal("retry reopened Ready")
	}
	if err := closer.CloseContext(context.Background()); err != nil || journal.count() != 1 {
		t.Fatal("successful close repeated dependencies")
	}
}

func TestRestoreReadinessCloseRetainsTerminalDescriptorFailure(t *testing.T) {
	failure := errors.New("descriptor close failed")
	journal := &closeCountJournal{err: failure, entered: make(chan struct{}), release: make(chan struct{})}
	gate := &productionRestoreReadiness{journal: journal}
	closer := readinessContextCloser(t, gate)
	done := make(chan error, 1)
	go func() { done <- closer.CloseContext(context.Background()) }()
	<-journal.entered
	joinCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := closer.CloseContext(joinCtx); !errors.Is(err, context.Canceled) {
		t.Fatal("blocked descriptor join did not cancel independently")
	}
	joined := make(chan error, 2)
	for range 2 {
		join := &observedReadinessJoinContext{Context: context.Background(), entered: make(chan struct{})}
		go func() { joined <- closer.CloseContext(join) }()
		select {
		case <-join.entered:
		case <-time.After(time.Second):
			t.Fatal("joiner was not admitted")
		}
	}
	close(journal.release)
	if err := <-done; !errors.Is(err, failure) {
		t.Fatal("descriptor failure lost")
	}
	for range 2 {
		if err := <-joined; !errors.Is(err, failure) {
			t.Fatal("joined caller lost flight result")
		}
	}
	if err := closer.CloseContext(context.Background()); !errors.Is(err, failure) || journal.count() != 1 {
		t.Fatal("terminal descriptor error was retried or hidden")
	}
}

func TestRestoreReadinessCloseOwnsRecoveryOnlyWithoutManager(t *testing.T) {
	cfg, _ := preparedStartupNode(t)
	cfg.CentralAPIURL = "https://central.tailnet.ts.net:18081"
	resources, err := initializeNode(context.Background(), cfg)
	if err != nil {
		t.Fatal("resource assembly failed")
	}
	defer resources.Close()
	alternate := resources
	alternate.operations = nil
	alternate.runtime = nil
	gate, err := newProductionRestoreReadiness(context.Background(), alternate, cfg)
	if err != nil {
		t.Fatal("no-manager readiness failed")
	}
	readiness := gate.(*productionRestoreReadiness)
	recovery := readiness.recovery.(*secrets.FileErasureRecoveryStore)
	if _, err := recovery.Load(context.Background()); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatal("recovery was not live")
	}
	if err := readiness.Close(); err != nil {
		t.Fatal("no-manager close failed")
	}
	if _, err := recovery.Load(context.Background()); errors.Is(err, secrets.ErrNotFound) {
		t.Fatal("no-manager recovery descriptor leaked")
	}
}

func TestRestoreReadinessCloseBorrowsSharedManager(t *testing.T) {
	cfg, _ := preparedStartupNode(t)
	cfg.CentralAPIURL = "https://central.tailnet.ts.net:18081"
	cfg.BackupRoot = t.TempDir()
	resources, err := initializeNode(context.Background(), cfg)
	if err != nil {
		t.Fatal("resource assembly failed")
	}
	manager, err := newProductionNodeOperations(resources.repository, resources.secretStore, resources.attachments, resources.runtime, buildProductionOperationsConfig(cfg, resources, nil))
	if err != nil {
		t.Fatal("shared manager assembly failed")
	}
	resources.operations = manager
	defer resources.Close()
	gate, err := newProductionRestoreReadiness(context.Background(), resources, cfg)
	if err != nil {
		t.Fatal("shared readiness failed")
	}
	readiness := gate.(*productionRestoreReadiness)

	if readiness.ownedOperations != nil {
		t.Fatal("shared manager taken as private owner")
	}
	if err := readiness.Close(); err != nil {
		t.Fatal("shared readiness close failed")
	}
	manager.mu.Lock()
	closed := manager.closed
	recovery := manager.config.recoveryStore
	manager.mu.Unlock()
	if closed || recovery != readiness.recovery {
		t.Fatal("readiness changed shared owner")
	}
	if _, err := recovery.Load(context.Background()); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatal("shared recovery was closed by readiness")
	}
	second, err := newProductionRestoreReadiness(context.Background(), resources, cfg)
	if err != nil {
		t.Fatal("second shared readiness failed")
	}
	defer second.(*productionRestoreReadiness).Close()
	if second.(*productionRestoreReadiness).recovery != recovery {
		t.Error("second constructor replaced the shared recovery owner")
	}
	if err := manager.Close(context.Background()); err != nil {
		t.Fatal("shared owner close failed")
	}
	if failed, err := newProductionRestoreReadiness(context.Background(), resources, cfg); err == nil {
		if failed != nil {
			_ = failed.(*productionRestoreReadiness).Close()
		}
		t.Error("closed shared manager admitted readiness")
	}

}

type heldShutdownRuntime struct {
	started chan struct{}
	done    chan error
	ctx     context.Context
}

func (runtime *heldShutdownRuntime) Run(ctx context.Context) error {
	runtime.ctx = ctx
	close(runtime.started)
	return <-runtime.done
}
func (*heldShutdownRuntime) Ready(context.Context) error        { return nil }
func (*heldShutdownRuntime) ServingReady(context.Context) error { return nil }

type failingCalendarReads struct {
	nodeClientAPIServiceStub
	calendarShutdownProbe
}

func TestArchitectureProbeUnsafeRuntimeAndCalendarDrainKeepReadinessAlive(t *testing.T) {
	for _, calendar := range []bool{false, true} {
		t.Run(fmt.Sprintf("calendar=%t", calendar), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runtime := &heldShutdownRuntime{started: make(chan struct{}), done: make(chan error)}
			defer close(runtime.done)
			gate := &closeProbeRestoreGate{}
			attachments := &closeProbeAttachments{}
			resources := nodeResources{runtime: runtime, attachments: attachments}
			calendarErr := errors.New("calendar owner still active")
			if calendar {
				resources.clientAPI = &nodeClientAPI{reads: &failingCalendarReads{calendarShutdownProbe: calendarShutdownProbe{err: calendarErr}}}
			}
			done := make(chan error, 1)
			go func() {
				done <- runNodeWithRestoreGate(ctx, config.Config{}, func(context.Context, config.Config) (nodeResources, error) { return resources, nil }, func(*http.Server, config.Config, bool) error { <-ctx.Done(); return http.ErrServerClosed }, func(context.Context, nodeResources) restoreReadiness { return gate })
			}()
			<-runtime.started
			cancel()
			err := <-done
			if calendar {
				if !errors.Is(err, calendarErr) || runtime.ctx.Err() != nil {
					t.Fatal("calendar failure did not preserve runtime")
				}
			} else if err == nil || err.Error() != "sync runtime shutdown timed out" {
				t.Fatalf("runtime drain timeout not surfaced: %v", err)
			}
			if gate.count() != 0 || attachments.count() != 0 {
				t.Fatal("unsafe owner drain closed readiness or backends")
			}
		})
	}
}

type observedReadinessCloseContext struct {
	context.Context
	once    sync.Once
	entered chan struct{}
}

func (ctx *observedReadinessCloseContext) Err() error {
	ctx.once.Do(func() { close(ctx.entered) })
	return ctx.Context.Err()
}

type observedReadinessJoinContext struct {
	context.Context
	once    sync.Once
	entered chan struct{}
}

func (ctx *observedReadinessJoinContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.entered) })
	return ctx.Context.Done()
}

// Retire the real owned journal, then report one descriptor error. A subsequent
// call delegates to that retired journal and returns nil, just like a durable
// owner whose first unix.Close failed after its key/descriptor state retired.
// The manager's actual phase algorithm is exercised; no FD is tampered with.
type retiringManagerJournal struct {
	delegate interface{ Close() error }
	failure  error
	mu       sync.Mutex
	calls    int
}

func (journal *retiringManagerJournal) Close() error {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	journal.calls++
	if err := journal.delegate.Close(); err != nil {
		return err
	}
	if journal.calls == 1 {
		return journal.failure
	}
	return nil
}
func (journal *retiringManagerJournal) count() int {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	return journal.calls
}

func terminalDescriptorReadiness(t *testing.T) (*productionRestoreReadiness, nodeResources, *retiringManagerJournal, identity.AccountID, *lifecycle.EraseManagedData) {
	t.Helper()
	gate, resources, release, _, _ := heldAlternateRestoreReadinessMode(t, false)
	release() // The actual saga Stop completed its real runtime drain.
	manager := gate.ownedOperations
	manager.mu.Lock()
	if len(manager.owned) != 1 {
		manager.mu.Unlock()
		t.Fatal("expected one actual account owner")
	}
	var account identity.AccountID
	var saga *lifecycle.EraseManagedData
	var journal *retiringManagerJournal
	for id, owned := range manager.owned {
		account = id
		saga = owned.saga
		journal = &retiringManagerJournal{delegate: owned.eraseJournal, failure: errors.New("injected retired journal close failure")}
		owned.eraseJournal = journal
	}
	manager.mu.Unlock()
	// Production deliberately preserves these dependencies after terminal
	// owner failure. Only this disposable test's owner releases them at exit.
	t.Cleanup(func() {
		if closer, ok := gate.journal.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
		_ = gate.evidence.Close()
	})
	return gate, resources, journal, account, saga
}

func TestRestoreReadinessCloseRetainsActualManagerDescriptorFailure(t *testing.T) {
	gate, resources, journal, account, saga := terminalDescriptorReadiness(t)
	state, err := gate.installation.LoadOrInitialize(context.Background())
	if err != nil || state.Active == nil {
		t.Fatal("active installation unavailable")
	}
	activation := backup.ActivationIdentity{AccountID: state.Active.AccountID, NodeID: state.Active.NodeID}
	for attempt := 0; attempt < 3; attempt++ {
		if err := gate.CloseContext(context.Background()); !errors.Is(err, journal.failure) {
			t.Errorf("readiness attempt %d erased terminal descriptor error: %v", attempt, err)
		}
		if err := gate.ownedOperations.Close(context.Background()); !errors.Is(err, journal.failure) {
			t.Errorf("manager attempt %d erased terminal descriptor error: %v", attempt, err)
		}
		if _, err := gate.ownedOperations.forAccount(context.Background(), account); err == nil {
			t.Error("terminal manager reopened operation admission")
		}
		if err := gate.Ready(context.Background()); err == nil {
			t.Error("terminal readiness reopened admission")
		}
		if got, err := gate.journal.Load(); err != nil || got == nil {
			t.Error("terminal owner failure closed readiness checkpoint")
		}
		if err := gate.evidence.Verify(context.Background(), activation); err != nil {
			t.Error("terminal owner failure closed readiness evidence")
		}
		if err := resources.repository.Ready(context.Background()); err != nil {
			t.Error("terminal owner failure closed shared backend")
		}
	}
	if journal.count() != 1 {
		t.Errorf("descriptor teardown repeated %d times", journal.count())
	}
	if err := saga.Stop(context.Background()); err == nil {
		t.Error("descriptor phase preceded successful saga close")
	}
}

func TestAttachmentDirectoryBeneathDataDir(t *testing.T) {
	for _, test := range []struct {
		dataDir, attachments, relative string
		beneath                        bool
	}{
		{"/var/lib/plainpost", "/var/lib/plainpost/attachments", "attachments", true},
		{"/var/lib/plainpost", "/var/lib/plainpost/a/b", "a/b", true},
		{"/var/lib/plainpost", "/var/lib/plainpost-attachments", "", false},
		{"/var/lib/plainpost", "/var/lib/plainpost", "", false},
		{"/var/lib/plainpost", "/srv/attachments", "", false},
		{"/var/lib/plainpost", "/var/lib/plainpost/../x", "", false},
		{"/var/lib/plainpost/", "/var/lib/plainpost/attachments", "", false},
		{"", "/var/lib/plainpost/attachments", "", false},
		{"relative", "relative/attachments", "", false},
	} {
		relative, beneath := attachmentDirectoryBeneathDataDir(test.dataDir, test.attachments)
		if relative != test.relative || beneath != test.beneath {
			t.Fatalf("attachmentDirectoryBeneathDataDir(%q, %q) = %q, %t; want %q, %t", test.dataDir, test.attachments, relative, beneath, test.relative, test.beneath)
		}
	}
}

// shutdownJobsProbe is the client API's job half of shutdown, recording when the
// scheduler stopped claiming and when the job drain ran.
type shutdownJobsProbe struct {
	mu                  sync.Mutex
	events              []string
	drainCtxAlive       bool
	calendarWorkersDone bool
}

func (probe *shutdownJobsProbe) record(event string) {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	probe.events = append(probe.events, event)
}
func (probe *shutdownJobsProbe) StopJobClaims() { probe.record("stop-claims") }
func (probe *shutdownJobsProbe) DrainRunsBeforeRuntimeStop(ctx context.Context) error {
	probe.mu.Lock()
	probe.drainCtxAlive = ctx.Err() == nil
	probe.mu.Unlock()
	probe.record("drain-jobs")
	return nil
}
func (probe *shutdownJobsProbe) StopCalendarWorkers(context.Context) error {
	probe.record("stop-calendar")
	return nil
}
func (probe *shutdownJobsProbe) snapshot() ([]string, bool) {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	return append([]string(nil), probe.events...), probe.drainCtxAlive
}

// OPS-3: the scheduler stops claiming before the HTTP drain starts, the HTTP
// drain has its own sub-budget, and a drain that times out still drains the
// running jobs (with budget left) and stops the runtime before returning its error.
func TestShutdownNodeServersStopsClaimsFirstAndDrainsJobsAfterHTTPTimeout(t *testing.T) {
	previous := nodeHTTPDrainTimeout
	nodeHTTPDrainTimeout = 50 * time.Millisecond
	t.Cleanup(func() { nodeHTTPDrainTimeout = previous })

	probe := &shutdownJobsProbe{}
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		writer.WriteHeader(http.StatusOK)
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		unblock()
		_ = server.Close()
	})
	requestDone := make(chan error, 1)
	go func() {
		response, requestErr := http.Get("http://" + listener.Addr().String())
		if response != nil {
			_ = response.Body.Close()
		}
		requestDone <- requestErr
	}()
	<-entered

	attachments := &shutdownAttachmentLifecycle{}
	runtimeStopped := make(chan struct{})
	cancelRuntime := func() {
		probe.record("cancel-runtime")
		attachments.recordRuntimeCancel()
		close(runtimeStopped)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	started := time.Now()
	safe, err := shutdownNodeServers(shutdownCtx, newStartupReadiness(), []*http.Server{server}, attachments, cancelRuntime, runtimeStopped, probe)
	elapsed := time.Since(started)
	if !errors.Is(err, context.DeadlineExceeded) || safe {
		t.Fatalf("shutdown with a stuck client = safe=%t err=%v, want unsafe and the HTTP drain deadline", safe, err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("shutdown took %s: the HTTP drain spent the whole budget instead of its sub-budget", elapsed)
	}
	events, drainCtxAlive := probe.snapshot()
	want := []string{"stop-claims", "drain-jobs", "stop-calendar", "cancel-runtime"}
	if fmt.Sprint(events) != fmt.Sprint(want) {
		t.Fatalf("shutdown steps = %v, want %v", events, want)
	}
	if !drainCtxAlive {
		t.Fatal("the job drain ran with no budget left after the HTTP drain timed out")
	}
	if attachments.stopped() {
		t.Fatal("attachment lifecycle torn down under a handler that is still running")
	}
	unblock()
	if err := <-requestDone; err != nil {
		t.Fatalf("inflight request = %v", err)
	}
}

func testRootSet(keyID string, publicKey []byte) account.RootSet {
	roots, err := account.SingleRoot(keyID, publicKey)
	if err != nil {
		panic(err)
	}
	return roots
}
