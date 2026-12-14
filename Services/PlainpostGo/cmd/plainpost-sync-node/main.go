// plainpost-sync-node is the portable, single-account Sync Node process.
package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/centrallink"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/eraseauth"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/changefeed"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/httpserver"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodeenrollment"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		if err := runNodeHealthcheck(context.Background(), nil); err != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == readyzCommand {
		if err := runNodeReadyzCommand(context.Background(), os.Stdout); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "operations" {
		if err := runOperationsCommand(context.Background(), os.Args[2:], os.Stdin, os.Stdout); err != nil {
			if diagnostic, ok := operationsFailureDiagnostic(os.Args[2:], err); ok {
				_, _ = fmt.Fprintln(os.Stderr, diagnostic)
			}
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		slog.Error("sync node stopped", "error", err)
		os.Exit(nodeExitCode(err))
	}
}

func run() error {
	configureLogger()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	nodepostgres.SetPoolSize(cfg.DatabasePool)
	nodepostgres.SetDatabaseTimeouts(cfg.DatabaseTimeouts)
	// A quota whose backups this Node could not restore is refused before
	// anything starts (SEC-1).
	if _, err := nodeBackupLimits(cfg); err != nil {
		return err
	}
	if len(os.Args) == 2 && os.Args[1] == installationIdentityCommand {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return runInstallationIdentity(ctx, cfg, os.Stdout)
	}
	if len(os.Args) != 1 {
		return errors.New("unknown sync node command")
	}
	ctx, stop := notifyShutdownContext(context.Background())
	defer stop()
	return runNodeMode(ctx, cfg, func(ctx context.Context, cfg config.Config) error {
		return runNode(ctx, cfg, initializeNodeAfterDatabase(initializeNode, probeConfiguredNodeDatabase, defaultStartupDatabaseWait), serveNodeServer)
	}, runMultiTenantNode)
}

// notifyShutdownContext is cancelled by the first SIGINT or SIGTERM. That signal
// starts the graceful shutdown (up to nodeShutdownTimeout); the handlers are then
// removed, so a second signal gets the default disposition and ends the process at
// once, for an operator running the Node in a foreground terminal.
func notifyShutdownContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	var once sync.Once
	go func() {
		select {
		case <-ctx.Done():
			stop()
			select {
			case <-done:
				return // the process is ending, not signalled
			default:
			}
			slog.Info("sync node shutting down; send the signal again to force an immediate exit", "event", "node_shutdown_started", "timeout", nodeShutdownTimeout.String())
		case <-done:
		}
	}()
	return ctx, func() {
		once.Do(func() { close(done) })
		stop()
	}
}

// nodeModeRunner runs the serving process in one tenancy mode.
type nodeModeRunner func(context.Context, config.Config) error

// runNodeMode starts the process in cfg's tenancy mode. Single, the default
// (also the zero value), is today's Node: one installation through runNode,
// unchanged. Only multi builds the tenant registry, lease holder, scheduler
// dispatcher and request proxy (runMultiTenantNode).
func runNodeMode(ctx context.Context, cfg config.Config, single, multi nodeModeRunner) error {
	if cfg.Tenancy == tenant.Multi {
		return multi(ctx, cfg)
	}
	return single(ctx, cfg)
}

type nodeInitializer func(context.Context, config.Config) (nodeResources, error)
type nodeListener func(*http.Server, config.Config, bool) error

// newNodeRuntimeContext keeps Runtime alive while parent cancellation starts
// the HTTP-drain path. Runtime is canceled explicitly only after that path has
// fenced admission and drained active client handlers.
func newNodeRuntimeContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithCancel(context.WithoutCancel(parent))
}

// restoreReadiness is the narrow Task 7 seam consumed by Task 5 startup. The
// production factory remains unavailable until enrollment exists, which keeps
// the node fail-closed; tests can prove that a successful gate is the only
// path that starts the account runtime.
type restoreReadiness interface{ Ready(context.Context) error }

type restoreReadinessFactory func(context.Context, nodeResources) restoreReadiness

// runNode starts the configured probes before opening storage. Keeping these
// seams injectable lets startup tests exercise real initialization failures
// through the same listeners production uses.
func runNode(ctx context.Context, cfg config.Config, initialize nodeInitializer, listen nodeListener) error {
	return runNodeWithRestoreGateAndAuth(ctx, cfg, initialize, listen, func(ctx context.Context, resources nodeResources) restoreReadiness {
		gate, err := newProductionRestoreReadiness(ctx, resources, cfg)
		if err != nil && gate == nil {
			return startupFailure{err: err}
		}
		return gate
	}, cfg.Production && cfg.ClientPublicURL != "")
}

func runNodeWithRestoreGate(ctx context.Context, cfg config.Config, initialize nodeInitializer, listen nodeListener, restoreGate restoreReadinessFactory) error {
	return runNodeWithRestoreGateAndAuth(ctx, cfg, initialize, listen, restoreGate, false)
}

func runNodeWithRestoreGateAndAuth(ctx context.Context, cfg config.Config, initialize nodeInitializer, listen nodeListener, restoreGate restoreReadinessFactory, configureAuth bool) error {
	return runNodeWithActivationLifecycle(ctx, cfg, initialize, listen, restoreGate, configureAuth, &deferredActivation{}, prepareClientAuth)
}

type nodeActivationLifecycle interface {
	httpserver.NodeBootstrap
	Configure(context.Context, nodeResources, config.Config) (bool, error)
}

func runNodeWithActivationLifecycle(ctx context.Context, cfg config.Config, initialize nodeInitializer, listen nodeListener, restoreGate restoreReadinessFactory, configureAuth bool, activation nodeActivationLifecycle, prepare func(context.Context, nodeResources, config.Config) (preparedClientAuth, error)) error {
	startupCtx, cancelStartup := context.WithCancel(ctx)
	defer cancelStartup()
	if initialize == nil || listen == nil || activation == nil {
		return errors.New("node startup dependency is unavailable")
	}
	// Startup may fail after configuration is readable. Keep the probe listener
	// alive in that case: /healthz is process liveness, while /readyz stays
	// fail-closed until migrations and the concrete secret store are usable.
	startup := newStartupReadiness()
	status := newNodeStartupStatus(time.Now, startupLivenessThreshold)
	startup.status = status
	baseAdmission := newStartupReadiness()
	clientAuth := &deferredClientAuth{}
	coordinator := newActivationCoordinator()
	coordinatedActivation := cfg.Production || cfg.EnrollmentEndpoint != ""
	deferredAPI := newDeferredNodeClientAPI()
	publishedReadiness := aggregateReadiness(
		labeledReadiness{name: "startup", check: startup},
		labeledReadiness{name: "client-auth", check: clientAuth},
	)
	nodeBootstrap := publishingNodeBootstrap{NodeBootstrap: activation}
	if coordinatedActivation {
		nodeBootstrap.publish = coordinator.EnsurePublished
	}
	client := newServer(cfg.ClientAddress, httpserver.WithTrustedEdge(cfg.TrustedEdgeCIDRs, newNodeClientHTTPHandler(nodeClientHTTPDependencies{Ready: publishedReadiness, Live: status.Live, AdmissionReady: baseAdmission.Ready, API: deferredAPI, Auth: clientAuth, NodeBootstrap: nodeBootstrap, Hosted: cfg.Tenancy == tenant.Multi})), cfg)
	admin := newServer(cfg.AdminAddress, httpserver.NewAdmin(httpserver.Dependencies{Ready: publishedReadiness, Live: status.Live, ReadyDetail: status.ReadyDetail}), cfg)
	metrics := newServer(cfg.MetricsAddress, httpserver.NewMetrics(httpserver.MetricsOptions{Extra: nodeMetrics(clientapi.CapMetrics), Pprof: cfg.Pprof}), cfg)
	servers := []*http.Server{client, admin, metrics}
	errs := make(chan error, len(servers))
	// restart receives failures only a new process can repair (see
	// requiresProcessRestart); the main loop then stops and returns it.
	restart := newProcessRestartSignal()
	// The watchdog turns a startup that stays failed into a process exit;
	// Docker restarts a container only when its process exits.
	go status.watch(startupCtx, restart, startupLivenessCheckInterval)
	if cfg.Production {
		// Warnings only; it never blocks or fails startup.
		go runStartupDoctor(startupCtx, cfg, status)
	}
	runtimeCtx, cancelRuntime := newNodeRuntimeContext(ctx)
	var runtimeStopped <-chan struct{}
	go func() {
		err := listen(client, cfg, true)
		cancelStartup()
		errs <- err
	}()
	for _, server := range []*http.Server{admin, metrics} {
		go func(server *http.Server) {
			err := listen(server, cfg, false)
			cancelStartup()
			errs <- err
		}(server)
	}
	var resources nodeResources
	var readinessToClose restoreReadiness
	var failedReadiness restoreReadiness
	var initializeActive func(context.Context) (activatedNodeStart, error)
	var err error
	externalErasure, externalErr := false, error(nil)
	if cfg.Production && startupCtx.Err() == nil {
		externalErasure, externalErr = recoverExternalErasureBeforeInitialize(startupCtx, cfg)
	}
	if externalErasure {
		// An outer cleanup checkpoint is authoritative even when the mail
		// database is gone. Keep every database/bootstrap owner unopened; the
		// next process restart retries this branch.
		resources = nodeResources{}
		err = externalErr
		if err == nil {
			err = lifecycle.ErrErased
		}
	} else if err = startupCtx.Err(); err == nil {
		resources, err = initialize(startupCtx, cfg)
		if err == nil && resources.repository != nil {
			status.observeMailboxes(resources.repository.MailboxSyncSummary)
			operationalMetrics.observe(startupCtx, resources.repository)
			status.observeDownloadBudget(cfg.IMAPDailyDownloadBudget)
		}
		if err == nil && cfg.KeyProvider == config.KeyProviderOpenBao && resources.keys != nil {
			// An installation key that expires (OpenBao unreachable past the
			// cache bound) or is destroyed stops the process: exit 75.
			go watchInstallationKey(startupCtx, resources.keys, resources.keyTenant, installationKeyCheckInterval, restart.report)
		}
	}
	if err != nil {
		logStartupDiagnostic("initialize", err)
		startup.Set(startupFailure{err: err})
		restart.report(err)
	} else if err := startupCtx.Err(); err != nil {
		startup.Set(startupFailure{err: err})
	} else {
		// Restore recovery is the first production data-plane gate. It consumes
		// the durable reference store and resolves any intent/partial-switch
		// journal before activation, attachments, or Runtime can publish Ready.
		restoreReady := true
		if resources.restore != nil {
			if err := resources.restore.RecoverBeforeReady(startupCtx); err != nil {
				logStartupDiagnostic("restore-recovery", err)
				startup.Set(startupFailure{err: err})
				restoreReady = false
			}
		}
		// Activation is intentionally available before normal session readiness:
		// a first enrollment is what supplies the state required by that gate.
		activationConfigured := startupCtx.Err() == nil
		alreadyActive := false
		// Unit/runtime-only assemblies have no Node enrollment authority. They
		// intentionally leave the bootstrap handler unavailable; a configured
		// production/private endpoint, however, must fail closed if activation
		// cannot be constructed.
		if activationConfigured && coordinatedActivation {
			if alreadyActive, err = activation.Configure(startupCtx, resources, cfg); err != nil {
				logStartupDiagnostic("activation-configure", err)
				// Activation is a startup dependency, not an optional route.  Keep
				// probes alive but never allow later runtime readiness to overwrite a
				// failed activation configuration.
				startup.Set(startupFailure{err: err})
				activationConfigured = false
			}
		}
		initializeActive = func(attemptCtx context.Context) (activatedNodeStart, error) {
			// A failed attempt still owns its dependencies until cleanup succeeds.
			// Keep a single handle and never replace that live owner with a new one.
			if failedReadiness != nil {
				if err := closeRestoreReadiness(attemptCtx, failedReadiness); err != nil {
					return activatedNodeStart{}, activationStageError{stage: "restore-gate-close", err: err}
				}
				failedReadiness = nil
			}
			started, err := initializeActivatedNode(attemptCtx, activatedNodeDependencies{
				Resources: resources, Config: cfg, RestoreGate: restoreGate, ConfigureAuth: configureAuth,
				ClientAuth: clientAuth, DeferredAPI: deferredAPI, BaseAdmission: baseAdmission,
				Startup: startup, RuntimeCtx: runtimeCtx, PrepareClientAuth: prepare,
				RestartRequired: restart,
			})
			if err != nil {
				failedReadiness = started.readinessToClose
				status.fail("activation", err)
			} else {
				status.observeRuntime(resources.runtime)
			}
			return started, err
		}
		// Task 7 owns enrollment/restore capability construction. Until it is
		// present, keep readiness false and do not start an activation attempt;
		// this preserves the restore gate rather than letting a provider worker
		// touch restored secrets before the gate runs.
		if err := startupCtx.Err(); err != nil {
			startup.Set(startupFailure{err: err})
		} else if !restoreReady {
			// Keep every data-plane owner stopped after an incomplete cutover.
			// Probe listeners remain available so operators can observe the
			// fail-closed state and restart after repairing the journal.
		} else if !activationConfigured {
			// Preserve the activation failure set above.  In particular, do not
			// run readiness/auth construction after an unavailable authority.
		} else if restoreGate == nil {
			startup.Set(startupFailure{err: errors.New("restore gate is unavailable")})
		} else if coordinatedActivation {
			startup.Set(unavailableCheck{"node activation is pending"})
			if alreadyActive {
				coordinator.Schedule()
			}
		} else {
			// Without an activation endpoint the Node is active from boot. Run
			// the attempt through the coordinator so a failure is retried with
			// backoff rather than leaving the Node unready until a restart.
			coordinator.Schedule()
		}
	}

	var terminalErr error
	var activationWork <-chan struct{}
	runActivation := initializeActive
	if initializeActive != nil {
		activationWork = coordinator.Work()
		if !coordinatedActivation {
			runActivation = func(attemptCtx context.Context) (activatedNodeStart, error) {
				started, err := initializeActive(attemptCtx)
				if err != nil {
					startup.Set(startupFailure{err: err})
				}
				return started, err
			}
		}
	}
	terminated := false
	for !terminated {
		select {
		case err := <-errs:
			if !errors.Is(err, http.ErrServerClosed) {
				logStartupDiagnostic("listener", err)
				terminalErr = err
			}
			terminated = true
		case <-ctx.Done():
			terminated = true
		case err := <-restart:
			// Shut down exactly as for a signal, but return the failure so the
			// process exits non-zero and its restart policy starts a new one.
			terminalErr = err
			terminated = true
		case <-activationWork:
			started, published := coordinator.RunNext(startupCtx, runActivation)
			if published {
				readinessToClose, runtimeStopped = started.readinessToClose, started.runtimeStopped
			}
		}
	}
	coordinator.Stop(startupCtx.Err())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), nodeShutdownTimeout)
	defer cancel()
	// Held delta requests answer now, so they never outlast the drain.
	resources.changes.Close()
	teardownSafe, shutdownErr := shutdownNodeServers(shutdownCtx, baseAdmission, servers, resources.attachments, cancelRuntime, runtimeStopped, resources.clientAPI)
	if teardownSafe {
		for _, gate := range []restoreReadiness{failedReadiness, readinessToClose} {
			if err := closeRestoreReadiness(shutdownCtx, gate); err != nil {
				teardownSafe = false
				shutdownErr = errors.Join(shutdownErr, err)
			}
		}
	}
	if shutdownErr != nil && terminalErr == nil {
		terminalErr = shutdownErr
	}
	// A pre-initialize external cleanup attempt is itself the joinable recovery
	// runner. Surface its failure after listeners have drained so callers can
	// distinguish an outage from an ordinary probe/readiness failure.
	if teardownSafe && externalErasure && externalErr != nil && terminalErr == nil {
		terminalErr = externalErr
	}
	if teardownSafe {
		closeResources := resources.Close
		if requiresProcessRestart(terminalErr) {
			// The process exits after this; see closeNodeResourcesForRestart.
			closeResources = func() error { return closeNodeResourcesForRestart(resources.Close, restartTeardownBound) }
		}
		if err := closeResources(); shutdownErr == nil && err != nil {
			shutdownErr = err
		}
	}
	if shutdownErr != nil {
		logStartupDiagnostic("shutdown", shutdownErr)
		if terminalErr == nil {
			terminalErr = shutdownErr
		}
	}
	return terminalErr
}

// shutdownNodeServers permanently closes outer client admission, drains every
// listener's active handlers, then retires attachment policy and runtime
// owners. A handler admitted before the first step may still stream from the
// live capability repository or finish a durable mutation; a later request
// cannot pass the base gate even if a keep-alive connection races shutdown.
// calendarWorkerLifecycle stops durable calendar workers and waits until every
// admitted phase transition has been recorded.
type calendarWorkerLifecycle interface {
	StopCalendarWorkers(context.Context) error
}

var _ calendarWorkerLifecycle = (*clientapi.Service)(nil)

// runDrainer is the client API's half of shutdown: detached mutation runs and scheduled
// jobs end before the runtime does.
type runDrainer interface {
	DrainRunsBeforeRuntimeStop(context.Context) error
}

// nodeShutdownTimeout bounds the whole shutdown: the HTTP drain, then up to
// runDrainTimeout for running sends and jobs, then the runtime. The container's stop
// grace period (Deploy/sync-node compose files) must outlast it.
const nodeShutdownTimeout = 90 * time.Second

// runDrainTimeout bounds how long shutdown waits for detached mutation runs and scheduled
// jobs: long enough for an ordinary send; a much larger one is reconciled after restart.
const runDrainTimeout = 60 * time.Second

// nodeHTTPDrainTimeout is the HTTP drain's share of nodeShutdownTimeout. A slow
// client (the client WriteTimeout is 5 min) cannot spend the whole budget: what
// is left goes to the job drain and the runtime stop. Ordinary handlers answer
// within mutationAnswerWait, and held delta requests are closed before the drain.
// A variable so tests can shorten it.
var nodeHTTPDrainTimeout = 20 * time.Second

// jobClaimStopper is the client API's first shutdown step: the scheduler claims
// no job from here on, so nothing due during the HTTP drain starts a send that
// shutdown would then have to cut or wait for. The jobs running go on.
type jobClaimStopper interface {
	StopJobClaims()
}

func shutdownNodeServers(ctx context.Context, baseAdmission *startupReadiness, servers []*http.Server, attachments nodeAttachmentLifecycle, cancelRuntime context.CancelFunc, runtimeStopped <-chan struct{}, calendarWorkers ...calendarWorkerLifecycle) (bool, error) {
	if baseAdmission != nil {
		baseAdmission.Set(unavailableCheck{"node shutdown is in progress"})
	}
	for _, worker := range calendarWorkers {
		if stopper, ok := worker.(jobClaimStopper); ok {
			stopper.StopJobClaims()
		}
	}
	httpCtx, cancelHTTP := context.WithTimeout(ctx, nodeHTTPDrainTimeout)
	var httpErr error
	for _, server := range servers {
		if server == nil {
			continue
		}
		if err := server.Shutdown(httpCtx); err != nil && httpErr == nil {
			httpErr = err
		}
	}
	cancelHTTP()
	// A mutation running detached from its request, or a scheduled job, may be mid
	// submission: stop admitting them and let them end (bounded) before the runtime's
	// sessions go. One cut there would be "may have been sent". This runs even when
	// the HTTP drain timed out: the process exits after a failed drain, and a send
	// cut by that exit is worse than one given its grace.
	for _, worker := range calendarWorkers {
		if drainer, ok := worker.(runDrainer); ok {
			if err := drainer.DrainRunsBeforeRuntimeStop(ctx); err != nil {
				logStartupDiagnostic("shutdown_drain", err)
			}
		}
	}
	// Calendar workers use Runtime-owned mail sessions: stop them and await their
	// in-progress phase transitions before tearing those sessions down.
	for _, worker := range calendarWorkers {
		if worker != nil {
			if err := worker.StopCalendarWorkers(ctx); err != nil {
				return false, errors.Join(httpErr, err)
			}
		}
	}
	if httpErr == nil && attachments != nil {
		// A failed HTTP drain means at least one admitted handler may still be
		// using attachment capability: its policy and every backend store stay
		// alive for process exit rather than being torn down underneath it.
		_ = attachments.Stop()
	}
	if cancelRuntime != nil {
		cancelRuntime()
	}
	if runtimeStopped != nil {
		select {
		case <-runtimeStopped:
		case <-ctx.Done():
			return false, errors.Join(httpErr, errors.New("sync runtime shutdown timed out"))
		}
	}
	if httpErr != nil {
		return false, httpErr
	}
	return true, nil
}

// deferredActivation publishes the bootstrap routes only after the Node's
// PostgreSQL-backed installation store is available. It never borrows the
// session-authenticator lifecycle.
type deferredActivation struct {
	// bootstrap and origin are where Configure reads the bootstrap verifier
	// and the origin it must be pinned to. Nil (single mode) selects the
	// mounted file (cfg.LoadBootstrapVerifier) and cfg.EnrollmentEndpoint; a
	// tenant node sets its tenant's stored verifier and record.Origin.
	bootstrap tenantBootstrapSource
	record    tenant.Record
	origin    string

	mu          sync.RWMutex
	service     *enrollment.EnrollmentService
	descriptor  *enrollment.BootstrapDescriptor
	secretStore *secrets.PostgresSecretStore
}

// singleModeBootstrapSource is the installation's bootstrap source: the
// verifier file the operator mounts (PLAINPOST_NODE_BOOTSTRAP_VERIFIER_FILE).
func singleModeBootstrapSource(cfg config.Config) tenantBootstrapSource {
	return func(context.Context, tenant.Record) (enrollment.BootstrapDescriptor, bool, error) {
		loaded, err := cfg.LoadBootstrapVerifier()
		if err != nil {
			return enrollment.BootstrapDescriptor{}, false, err
		}
		return loaded, true, nil
	}
}

// loadBindableBootstrapVerifier loads record's verifier from bootstrap and
// returns it only when it is pinned to origin. Only its result may be bound.
func loadBindableBootstrapVerifier(ctx context.Context, bootstrap tenantBootstrapSource, record tenant.Record, origin string) (enrollment.BootstrapDescriptor, error) {
	if bootstrap == nil {
		logStartupDiagnostic("activation-bootstrap-verifier", errors.New("bootstrap verifier source is unavailable"))
		return enrollment.BootstrapDescriptor{}, errors.New("node bootstrap verifier is unavailable")
	}
	loaded, found, err := bootstrap(ctx, record)
	if err == nil && !found {
		err = errors.New("bootstrap verifier is not stored")
	}
	if err != nil {
		logStartupDiagnostic("activation-bootstrap-verifier", err)
		return enrollment.BootstrapDescriptor{}, errors.New("node bootstrap verifier is unavailable")
	}
	if loaded.CanonicalOrigin != origin {
		originErr := errors.New("bootstrap verifier canonical origin does not match the configured enrollment endpoint")
		logStartupDiagnostic("activation-bootstrap-verifier", originErr)
		return enrollment.BootstrapDescriptor{}, errors.New("node bootstrap verifier is unavailable")
	}
	return loaded, nil
}

func (activation *deferredActivation) Configure(ctx context.Context, resources nodeResources, cfg config.Config) (bool, error) {
	bootstrap, origin := activation.bootstrap, activation.origin
	if bootstrap == nil {
		bootstrap, origin = singleModeBootstrapSource(cfg), cfg.EnrollmentEndpoint
	}
	if resources.secretStore == nil {
		return false, errors.New("node activation state is unavailable")
	}
	store, err := enrollment.NewPostgresInstallationStateStore(resources.secretStore)
	if err != nil {
		logStartupDiagnostic("activation-store", err)
		return false, errors.New("node activation state is unavailable")
	}
	state, err := store.LoadOrInitialize(ctx)
	if err != nil {
		if err := refusePreCleanupInstallation(err); err != nil {
			return false, err
		}
		logStartupDiagnostic("activation-load-state", err)
		return false, errors.New("node activation state is unavailable")
	}
	var descriptor *enrollment.BootstrapDescriptor
	if state.Active == nil {
		loaded, descriptorErr := loadBindableBootstrapVerifier(ctx, bootstrap, activation.record, origin)
		if descriptorErr != nil {
			return false, descriptorErr
		}
		state, err = store.BindBootstrap(ctx, state.Revision, loaded.Binding())
		if err != nil {
			logStartupDiagnostic("activation-bootstrap-bind", err)
			return false, errors.New("node bootstrap binding is unavailable")
		}
		descriptor = &loaded
	}
	service, err := enrollment.NewEnrollmentService(store, origin)
	if err == nil && activation.record != (tenant.Record{}) {
		// A hosted tenant: its chain always refuses server-added devices.
		service.RequireNoOperatorAdmission()
	}
	if err != nil {
		logStartupDiagnostic("activation-service", err)
		return false, errors.New("node activation is unavailable")
	}
	activation.mu.Lock()
	activation.service, activation.descriptor, activation.secretStore = service, descriptor, resources.secretStore
	activation.mu.Unlock()
	return state.Active != nil, nil
}

// refusePreCleanupInstallation turns a database an earlier version wrote (a
// Node set up through Plainpost Central) into the operator's instruction,
// logged in full, and refuses to start. It returns nil for any other error.
func refusePreCleanupInstallation(err error) error {
	if !errors.Is(err, enrollment.ErrPreCleanupInstallation) {
		return nil
	}
	slog.Error("sync node refuses to start", "reason", enrollment.ErrPreCleanupInstallation.Error())
	return enrollment.ErrPreCleanupInstallation
}

// PresentNode presents this Node to the holder of its Server Setup file.
func (activation *deferredActivation) PresentNode(ctx context.Context, credential enrollment.BootstrapCredential) ([]byte, error) {
	activation.mu.RLock()
	service, descriptor := activation.service, activation.descriptor
	activation.mu.RUnlock()
	if service == nil || descriptor == nil {
		return nil, enrollment.ErrBootstrapNotStarted
	}
	return service.PresentNode(ctx, *descriptor, credential)
}

// Genesis is activation v4: the owner's genesis makes this Node the account.
// The trust head is seeded first, then the capability is consumed.
func (activation *deferredActivation) Genesis(ctx context.Context, credential enrollment.BootstrapCredential, body []byte) ([]byte, error) {
	activation.mu.RLock()
	service, descriptor, secretStore := activation.service, activation.descriptor, activation.secretStore
	activation.mu.RUnlock()
	if service == nil || descriptor == nil || secretStore == nil {
		return nil, enrollment.ErrBootstrapNotStarted
	}
	// The capability is checked before the body is even decoded, so a caller
	// without it is answered (and rate-limited) as unavailable.
	if descriptor.Purpose != enrollment.BootstrapPurposeGenesis || !descriptor.Authorizes(credential) {
		return nil, enrollment.ErrBootstrapUnavailable
	}
	request, err := enrollment.DecodeGenesisRequest(body)
	if err != nil {
		return nil, enrollment.ErrRejected
	}
	nodeID := descriptor.NodeDeviceID
	err = service.ActivateGenesis(ctx, *descriptor, credential, request, func(ctx context.Context, accountID identity.AccountID, request enrollment.GenesisRequest) error {
		store, err := accounttrust.NewPostgresStore(secretStore, accountID, nodeID)
		if err != nil {
			return errors.New("node trust store is unavailable")
		}
		_, err = accounttrust.SeedGenesis(ctx, store, request.Genesis, request.Label)
		if errors.Is(err, accounttrust.ErrRefused) {
			// Another genesis was seeded but never activated: ActivateGenesis
			// calls this only while the Node has no account and its capability
			// is unconsumed, so that head is what an interrupted genesis left.
			// The capability holder starts over.
			slog.Warn("sync node discards the trust head of an interrupted genesis")
			if err = store.DiscardUnactivated(ctx); err == nil {
				_, err = accounttrust.SeedGenesis(ctx, store, request.Genesis, request.Label)
			}
		}
		if err != nil {
			if errors.Is(err, accounttrust.ErrRefused) {
				return enrollment.ErrConflict
			}
			return errors.New("node trust head is unavailable")
		}
		return nil
	})
	if err != nil {
		logStartupDiagnostic("activation-genesis", err)
		return nil, err
	}
	head := request.Genesis.State
	digest := account.TrustCommitV2Digest(head)
	return json.Marshal(struct {
		AccountID string `json:"accountID"`
		Head      struct {
			CommitDigest string `json:"commitDigest"`
			Epoch        string `json:"epoch"`
			Revision     string `json:"revision"`
		} `json:"head"`
		Kind   string `json:"kind"`
		NodeID string `json:"nodeID"`
	}{AccountID: head.AccountID.String(), Head: struct {
		CommitDigest string `json:"commitDigest"`
		Epoch        string `json:"epoch"`
		Revision     string `json:"revision"`
	}{base64.RawURLEncoding.EncodeToString(digest[:]), strconv.FormatUint(head.Epoch.Uint64(), 10), strconv.FormatUint(head.Revision, 10)}, Kind: "node.genesis-result.v1", NodeID: nodeID.String()})
}

// publishingNodeBootstrap publishes the activated Node in this process once
// a genesis commits.
type publishingNodeBootstrap struct {
	httpserver.NodeBootstrap
	publish func(context.Context) error
}

func (bootstrap publishingNodeBootstrap) Genesis(ctx context.Context, credential enrollment.BootstrapCredential, body []byte) ([]byte, error) {
	result, err := bootstrap.NodeBootstrap.Genesis(ctx, credential, body)
	if err != nil {
		return nil, err
	}
	if bootstrap.publish != nil {
		if err := bootstrap.publish(ctx); err != nil {
			return nil, err
		}
	}
	return result, nil
}

type deferredClientAuth struct {
	// followMu guards cancelFollow, the stop of the running upkeep loop.
	followMu     sync.Mutex
	cancelFollow context.CancelFunc

	mu                sync.RWMutex
	verifier          sessionauth.RequestVerifier
	sequences         sessionauth.SequenceRepository
	authority         readinessCheck
	mutationAuthority clientapi.MutationAuthority
	trustRoutes       http.Handler
	joinRoutes        http.Handler
	linkRoutes        http.Handler
	// eraseRoutes serves erase_authorization.v1 (POST
	// /v1/account/erase-authorization), signed by this Node's identity.
	eraseRoutes http.Handler
	removed     sessionauth.RemovalResponder
}

// runFollow starts follow (the trust head watch and the Central link's
// upkeep) under ctx and stops the one it started before.
func (auth *deferredClientAuth) runFollow(ctx context.Context, follow func(context.Context)) {
	if auth == nil || ctx == nil {
		return
	}
	auth.followMu.Lock()
	defer auth.followMu.Unlock()
	if auth.cancelFollow != nil {
		auth.cancelFollow()
		auth.cancelFollow = nil
	}
	if follow == nil {
		return
	}
	followCtx, cancel := context.WithCancel(ctx)
	auth.cancelFollow = cancel
	follow(followCtx)
}

func (auth *deferredClientAuth) publishTrust(authority *accounttrust.LocalAuthority, removed sessionauth.RemovalResponder) {
	if auth == nil || authority == nil {
		return
	}
	auth.mu.Lock()
	auth.trustRoutes, auth.joinRoutes, auth.removed = accounttrust.NewHTTPHandler(authority), accounttrust.NewJoinHTTPHandler(authority), removed
	auth.mu.Unlock()
}

func (auth *deferredClientAuth) publishEraseAuthorization(routes http.Handler) {
	if auth == nil {
		return
	}
	auth.mu.Lock()
	auth.eraseRoutes = routes
	auth.mu.Unlock()
}

func (auth *deferredClientAuth) publishLink(manager *centrallink.Manager) {
	if auth == nil {
		return
	}
	var routes http.Handler
	if manager != nil {
		routes = centrallink.NewHTTPHandler(manager)
	}
	auth.mu.Lock()
	auth.linkRoutes = routes
	auth.mu.Unlock()
}

// TrustRoutes routes the authenticated trust, Central link and erase
// authorization routes to their published handlers and everything else to
// next. Before publication such a route reaches next, which answers it as an
// unknown route. A published route answers the version handshake first
// (handshake, as next's client routes answer their own; nil serves them as
// they are), then passes the client API's policy point
// (clientapi.AuthorizeHTTP), as next's own routes do inside it.
func (auth *deferredClientAuth) TrustRoutes(next http.Handler, handshake func(http.Handler) http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if routes := auth.publishedRoutes(request.URL.Path); routes != nil {
			var authorized http.Handler = http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if clientapi.AuthorizeHTTP(writer, request) {
					routes.ServeHTTP(writer, request)
				}
			})
			if handshake != nil {
				authorized = handshake(authorized)
			}
			authorized.ServeHTTP(writer, request)
			return
		}
		next.ServeHTTP(writer, request)
	})
}

// publishedRoutes is the published handler that serves path, or nil.
func (auth *deferredClientAuth) publishedRoutes(path string) http.Handler {
	if auth == nil {
		return nil
	}
	auth.mu.RLock()
	defer auth.mu.RUnlock()
	switch {
	case accounttrust.IsTrustRoute(path):
		if auth.trustRoutes != nil {
			return auth.trustRoutes
		}
	case centrallink.IsRoute(path):
		if auth.linkRoutes != nil {
			return auth.linkRoutes
		}
	case eraseauth.IsRoute(path):
		if auth.eraseRoutes != nil {
			return auth.eraseRoutes
		}
	}
	return nil
}

// JoinRoutes serves the unauthenticated join routes once a Node that is the
// account published them; until then they are unavailable.
func (auth *deferredClientAuth) JoinRoutes() http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var routes http.Handler
		if auth != nil {
			auth.mu.RLock()
			routes = auth.joinRoutes
			auth.mu.RUnlock()
		}
		if routes == nil {
			writeClientProblem(writer, http.StatusNotFound)
			return
		}
		routes.ServeHTTP(writer, request)
	})
}

type preparedClientAuth struct {
	verifier          sessionauth.RequestVerifier
	sequences         sessionauth.SequenceRepository
	authority         readinessCheck
	mutationAuthority clientapi.MutationAuthority
	trustHead         accounttrust.HeadReader
	// follow starts watching for trust changes the setup tool makes from
	// another process and keeping the Central link up, until its context
	// ends. It returns at once: both run on duework tasks, so a held tenant
	// parks no goroutine on them.
	follow func(context.Context)
	// trust serves the trust and join routes and orders the changes.
	trust *accounttrust.LocalAuthority
	// removed answers a removed device's request with the chain.
	removed sessionauth.RemovalResponder
	// features are listed in /v1/capabilities.
	features []string
	// link serves the Central link routes and keeps the link up (Batch 7);
	// nil when it couldn't be assembled (the Node then serves without it).
	link *centrallink.Manager
	// eraseAuthorization serves erase_authorization.v1 with the Node's own
	// signing key (each tenant node's own in multi mode).
	eraseAuthorization http.Handler
}

func (prepared preparedClientAuth) valid() bool {
	return prepared.verifier != nil && prepared.sequences != nil && prepared.authority != nil && prepared.mutationAuthority != nil && prepared.trustHead != nil
}

func (prepared preparedClientAuth) Publish(auth *deferredClientAuth, api *nodeClientAPI) {
	logClientAuthStage("publish-begin")
	api.SetCurrentAuthority(prepared.trustHead)
	api.SetTrustFeatures(prepared.features)
	if prepared.trust != nil {
		api.SetTrustHead(trustHeadSource(prepared.trust))
	}
	auth.publishTrust(prepared.trust, prepared.removed)
	auth.publishEraseAuthorization(prepared.eraseAuthorization)
	auth.publishLink(prepared.link)
	api.SetCentralLink(prepared.link)
	auth.publishConfigured(prepared.verifier, prepared.sequences, prepared.authority, prepared.mutationAuthority)
	logClientAuthStage("publish-end")
}

func (auth *deferredClientAuth) Ready(ctx context.Context) error {
	if auth == nil {
		return errors.New("node current authority is unavailable")
	}
	auth.mu.RLock()
	authority := auth.authority
	auth.mu.RUnlock()
	if authority == nil {
		return nil
	}
	if err := authority.Ready(ctx); err != nil {
		logStartupDiagnostic("client-auth-ready", err)
		return err
	}
	return nil
}

func (auth *deferredClientAuth) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		auth.mu.RLock()
		verifier, sequences, removed := auth.verifier, auth.sequences, auth.removed
		auth.mu.RUnlock()
		if verifier == nil || sequences == nil {
			writeClientProblem(writer, http.StatusUnauthorized)
			return
		}
		sessionauth.MiddlewareWithRemoval(verifier, sequences, removed)(next).ServeHTTP(writer, request)
	})
}

func (auth *deferredClientAuth) publishConfigured(verifier sessionauth.RequestVerifier, sequences sessionauth.SequenceRepository, authority readinessCheck, mutationAuthority clientapi.MutationAuthority) {
	if auth == nil {
		return
	}
	auth.mu.Lock()
	auth.verifier = verifier
	auth.sequences = sequences
	auth.authority = authority
	auth.mutationAuthority = mutationAuthority
	auth.mu.Unlock()
}

// MutationAuthority exposes only the verification capability of the exact
// Fence configured for the authenticated transport. It deliberately cannot
// expose authority material or manufacture a second verifier.
func (auth *deferredClientAuth) MutationAuthority() clientapi.MutationAuthority {
	if auth == nil {
		return nil
	}
	auth.mu.RLock()
	authority := auth.mutationAuthority
	auth.mu.RUnlock()
	return authority
}

func (auth *deferredClientAuth) Configure(ctx context.Context, resources nodeResources, cfg config.Config) error {
	prepared, err := prepareClientAuth(ctx, resources, cfg)
	if err != nil {
		return err
	}
	if resources.clientAPI == nil || !prepared.valid() {
		return errors.New("node client API assembly is unavailable")
	}
	prepared.Publish(auth, resources.clientAPI)
	return nil
}

func prepareClientAuth(ctx context.Context, resources nodeResources, cfg config.Config) (preparedClientAuth, error) {
	logClientAuthStage("dependencies-begin")
	if ctx == nil || resources.repository == nil || resources.secretStore == nil {
		return preparedClientAuth{}, errors.New("node session dependencies are unavailable")
	}
	logClientAuthStage("dependencies-end")
	logClientAuthStage("installation-store-begin")
	store, err := enrollment.NewPostgresInstallationStateStore(resources.secretStore)
	if err != nil {
		return preparedClientAuth{}, errors.New("node activation state is unavailable")
	}
	logClientAuthStage("installation-store-end")
	logClientAuthStage("installation-load-begin")
	state, err := store.LoadOrInitialize(ctx)
	logClientAuthStage("installation-load-end")
	logInstallationStateDiagnostic("client-auth-state", state)
	if err != nil {
		if refused := refusePreCleanupInstallation(err); refused != nil {
			return preparedClientAuth{}, refused
		}
		return preparedClientAuth{}, errors.New("node activation is unavailable")
	}
	if state.Active == nil || state.Active.ActivationVersion != enrollment.ActivationVersionNodeAccount {
		return preparedClientAuth{}, errors.New("node activation is unavailable")
	}
	return prepareNodeAccountAuth(ctx, resources, cfg, state)
}

// prepareNodeAccountAuth configures the Node, which is the account
// (activation v4): requests are authorized against its own head, it orders
// the account's trust changes, and nothing on the request or trust path
// needs Central.
func prepareNodeAccountAuth(ctx context.Context, resources nodeResources, cfg config.Config, state enrollment.InstallationState) (preparedClientAuth, error) {
	active := state.Active
	if err := seedActivatedRuntimeAccount(ctx, resources.repository, active.AccountID.String()); err != nil {
		return preparedClientAuth{}, errors.New("node runtime account is unavailable")
	}
	requestAudience, err := nodeRequestAudience(cfg.ClientPublicURL)
	if err != nil {
		return preparedClientAuth{}, errors.New("node client audience is unavailable")
	}
	trustStore, err := accounttrust.NewPostgresStore(resources.secretStore, active.AccountID, active.NodeID)
	if err != nil {
		return preparedClientAuth{}, errors.New("node trust store is unavailable")
	}
	head, err := trustStore.Load(ctx)
	if err != nil {
		return preparedClientAuth{}, errors.New("node trust head is unavailable")
	}
	logTrustHead(head)
	identityPublic := state.Identity.Public()
	authorizer, err := accounttrust.NewAuthorizer(accounttrust.AuthorizerConfig{Store: trustStore, Account: active.AccountID, NodeID: active.NodeID, Audience: requestAudience, NodeSigningPublic: identityPublic.SigningPublic, NodeAgreementPublic: identityPublic.AgreementPublic})
	if err != nil {
		return preparedClientAuth{}, errors.New("node trust authorizer is unavailable")
	}
	verifier, err := sessionauth.NewLocalVerifier(sessionauth.LocalVerifierConfig{AccountID: active.AccountID, NodeID: active.NodeID, Audience: requestAudience, Authority: authorizer})
	if err != nil {
		return preparedClientAuth{}, errors.New("node activation is unavailable")
	}
	api := resources.clientAPI
	trustStore.SetRecoveryNotifier(recoveryNotifier(resources.repository, active.AccountID))
	trustStore.SetPersonEffects(personEffects(resources.repository, active.AccountID))
	authority, err := accounttrust.NewLocalAuthority(accounttrust.LocalAuthorityConfig{Store: trustStore, Account: active.AccountID, Keys: nodeKeys(state.Identity), Endpoints: nodeEndpoints(cfg), RecoveryAudience: requestAudience, OperatorAdmission: cfg.OperatorAdmission, OnRemoved: api.CloseDeviceWaits, OnChanged: api.NotifyTrustHeadChanged})
	if err != nil {
		return preparedClientAuth{}, errors.New("node trust authority is unavailable")
	}
	// The watch reports changes the setup tool makes from another process.
	// Multi mode has no setup tool (its trust commands are refused there) and
	// a tenant's head is written only by the process holding it, so the watch
	// is a slow safety net; the process's own writes nudge it at once, and the
	// dispatcher wakes it for a join offer due to be pruned.
	watchEvery := trustWatchInterval
	var pruneDue *duework.Signal
	if cfg.Tenancy == tenant.Multi {
		watchEvery, pruneDue = trustWatchMultiInterval, resources.wakes.Signal(duework.Trust)
	}
	follow := func(ctx context.Context) { authority.StartWatch(ctx, watchEvery, pruneDue) }
	features := []string{accounttrust.RecoveryCapability, accounttrust.TrustCapability}
	link := newCentralLinkManager(resources, cfg, state, trustStore)
	if link != nil {
		features = append(features, linkwire.Capability)
	}
	// A head this process writes moves the recipient generation the link
	// syncs to Central (members): the link passes at once instead of at its
	// next tick.
	trustStore.SetWriteNotifier(func() {
		authority.Nudge()
		if link != nil {
			link.Wake()
		}
	})
	return preparedClientAuth{verifier: verifier, sequences: resources.repository, authority: authorizer, mutationAuthority: authorizer, trustHead: trustStore, trust: authority, removed: accounttrust.RemovalResponder(authority), features: features, follow: withCentralLink(follow, link), link: link, eraseAuthorization: eraseauth.NewHTTPHandler(nodeKeys(state.Identity), time.Now)}, nil
}

// trustWatchInterval is how often the trust watch looks for head changes made
// by another process (the setup tool) in single mode; trustWatchMultiInterval
// is its safety interval in multi mode (jittered), where no other process
// writes a held tenant's head and the dispatcher wakes it for a join offer
// to prune.
const (
	trustWatchInterval      = 5 * time.Second
	trustWatchMultiInterval = 30 * time.Minute
)

// trustHeadSource reports authority's head in the /v1/status wire form.
func trustHeadSource(authority *accounttrust.LocalAuthority) func(context.Context) (clientapi.TrustHeadCheckpoint, error) {
	return func(ctx context.Context) (clientapi.TrustHeadCheckpoint, error) {
		head, err := authority.Head(ctx)
		if err != nil {
			return clientapi.TrustHeadCheckpoint{}, errors.New("node trust head is unavailable")
		}
		return clientapi.TrustHeadCheckpoint{Epoch: strconv.FormatUint(head.Epoch.Uint64(), 10), Revision: strconv.FormatUint(head.Revision, 10), CommitDigest: base64.RawURLEncoding.EncodeToString(head.CommitDigest[:])}, nil
	}
}

func nodeKeys(value enrollment.Identity) accounttrust.NodeKeys {
	return accounttrust.NodeKeys{NodeID: value.NodeID, SigningScalar: value.SigningScalar, AgreementScalar: value.AgreementScalar}
}

// nodeEndpoints is the Node's descriptor endpoint list: the canonical origin
// devices were given (the Server Setup file's), else the public client URL.
func nodeEndpoints(cfg config.Config) []string {
	for _, candidate := range []string{cfg.EnrollmentEndpoint, cfg.ClientPublicURL} {
		if canonical, err := enrollment.CanonicalEndpoint(candidate); err == nil && canonical != "" {
			return []string{canonical}
		}
	}
	return nil
}

// logTrustHead records where the Node's trust head stands at start, with
// coordinates only.
func logTrustHead(head accounttrust.Head) {
	slog.Info("sync node trust head", "epoch", head.Checkpoint.Epoch.Uint64(), "revision", head.Checkpoint.Revision, "base_revision", head.Base.Revision, "from_genesis", head.FromGenesis)
}

func nodeRequestAudience(raw string) (string, error) {
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.Port() == "" || endpoint.User != nil || endpoint.Path != "" || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return "", errors.New("node client endpoint is invalid")
	}
	return endpoint.Host, nil
}

type runtimeAccountSeeder interface {
	EnsureAccount(context.Context, identity.AccountID) error
}

func seedActivatedRuntimeAccount(ctx context.Context, repository runtimeAccountSeeder, rawAccountID string) error {
	if ctx == nil || repository == nil {
		return errors.New("node runtime account dependency is unavailable")
	}
	accountID, err := identity.ParseAccountID(rawAccountID)
	if err != nil {
		return errors.New("node runtime account is invalid")
	}
	if err := repository.EnsureAccount(ctx, accountID); err != nil {
		return errors.New("seed node runtime account")
	}
	return nil
}

func writeClientProblem(writer http.ResponseWriter, status int) {
	writer.Header().Set("Content-Type", "application/problem+json")
	writer.WriteHeader(status)
	_, _ = writer.Write([]byte(`{"type":"urn:plainpost:node-auth-rejected","status":` + fmt.Sprint(status) + "}\n"))
}

type nodeResources struct {
	repository       *nodepostgres.Repository
	secretStore      *secrets.PostgresSecretStore
	attachments      nodeAttachmentLifecycle
	runtime          nodeRuntime
	clientAPI        *nodeClientAPI
	operations       clientapi.Operations
	restore          *backup.RestoreCoordinator
	references       *backup.FileReferenceStore
	stages           *backup.FilesystemRestoreStages
	journal          *backup.FileRestoreJournal
	maintenanceLease *lifecycle.MaintenanceLease
	// notifications is the Node's push publisher; the Central link installs
	// its relay refusal hook on it.
	notifications *nodeNotificationPublisher
	// changes wakes held mail delta requests after each projection commit;
	// shutdown closes it before the servers drain.
	changes *changefeed.Feed
	// contentBackfill is single mode's content backfill; activation starts
	// it and the backup quiescer group holds it. Nil in multi mode.
	contentBackfill *contentBackfillJob
	// keys is single mode's key provider and keyTenant the installation
	// tenant whose data key seals the secret store and the content.
	keys      tenantkeys.Provider
	keyTenant tenant.ID
	// wakes are a tenant node's wake signals from the process's due-work
	// dispatcher; nil in single mode.
	wakes *duework.Wakes
}

type nodeRuntime interface {
	// Run runs the runtime until ctx ends or it fails (nodesync.Runtime.Run).
	Run(context.Context) error
	// Ready is provider coherence: every mailbox baselined and unblocked.
	Ready(context.Context) error
	// ServingReady is the Node's readiness: running and admitting client API
	// requests, whatever one mailbox's state.
	ServingReady(context.Context) error
}

// startNodeRuntime runs runtime on a goroutine of its own and returns its
// result's channel.
func startNodeRuntime(ctx context.Context, runtime nodeRuntime) <-chan error {
	done := make(chan error, 1)
	go func() { done <- runtime.Run(ctx) }()
	return done
}

// deferredNodeOperations publishes the single production coordinator after
// runtime bootstrap has supplied its quiescer. The stable client API can be
// assembled before that point, but remains fail-closed until publication.
type deferredNodeOperations struct {
	mu    sync.RWMutex
	value clientapi.Operations
}

func (operations *deferredNodeOperations) Set(value clientapi.Operations) {
	operations.mu.Lock()
	operations.value = value
	operations.mu.Unlock()
}
func (operations *deferredNodeOperations) Backup(ctx context.Context, account identity.AccountID) (clientapi.BackupOperationResult, error) {
	operations.mu.RLock()
	value := operations.value
	operations.mu.RUnlock()
	if value == nil {
		return clientapi.BackupOperationResult{}, errors.New("node operations are unavailable")
	}
	return value.Backup(ctx, account)
}
func (operations *deferredNodeOperations) Erase(ctx context.Context, account identity.AccountID) (clientapi.EraseOperationResult, error) {
	operations.mu.RLock()
	value := operations.value
	operations.mu.RUnlock()
	if value == nil {
		return clientapi.EraseOperationResult{}, errors.New("node operations are unavailable")
	}
	return value.Erase(ctx, account)
}

// Diagnostics remains available through the same deferred coordinator as the
// mutating operations. Before publication, the honest projection is unknown;
// it must never be synthesized as ready from a missing coordinator.
func (operations *deferredNodeOperations) Diagnostics(ctx context.Context, account identity.AccountID) (clientapi.StatusDiagnostics, error) {
	operations.mu.RLock()
	value := operations.value
	operations.mu.RUnlock()
	if value == nil {
		return clientapi.StatusDiagnostics{Backup: "unknown", UpdateStatus: "unknown"}, errors.New("node operations are unavailable")
	}
	diagnostics, ok := value.(clientapi.OperationalDiagnostics)
	if !ok {
		return clientapi.StatusDiagnostics{Backup: "unknown", UpdateStatus: "unknown"}, errors.New("node operation diagnostics are unavailable")
	}
	return diagnostics.Diagnostics(ctx, account)
}

func (resources nodeResources) Close() error {
	// runNode first stops the attachment policy, waits for Runtime.Run (and its
	// provider SessionOwners), then reaches this final backend/secret/SQL close.
	if closer, ok := resources.operations.(interface{ Close(context.Context) error }); ok {
		if err := closer.Close(context.Background()); err != nil {
			// The operation owner deliberately remains retryable after a saga
			// failure. Do not close any dependent storage or release the
			// daemon lease underneath that still-live owner.
			return err
		}
	}
	var closeErr error
	if resources.attachments != nil {
		if err := resources.attachments.Close(); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	if resources.stages != nil {
		if err := resources.stages.Close(); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	if resources.references != nil {
		if err := resources.references.Close(); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	if resources.journal != nil {
		if err := resources.journal.Close(); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	if resources.secretStore != nil {
		resources.secretStore.Close()
	}
	if resources.repository != nil {
		resources.repository.Close()
	}
	if closeErr != nil {
		return closeErr
	}
	if resources.maintenanceLease != nil {
		return resources.maintenanceLease.Release()
	}
	return nil
}

func initializeNode(ctx context.Context, cfg config.Config) (nodeResources, error) {
	var maintenanceLease *lifecycle.MaintenanceLease
	if cfg.DataDir != "" {
		var leaseErr error
		maintenanceLease, leaseErr = acquireStartupMaintenanceLease(ctx, filepath.Join(cfg.DataDir, "maintenance.lock"), defaultMaintenanceLeaseWait)
		if leaseErr != nil {
			return nodeResources{}, leaseErr
		}
	}
	keepMaintenanceLease := false
	defer func() {
		if !keepMaintenanceLease && maintenanceLease != nil {
			_ = maintenanceLease.Release()
		}
	}()
	var databaseURL []byte
	var err error
	databaseURLValue := ""
	var references *backup.FileReferenceStore
	var restoreBootstrap *productionRestoreBootstrap
	var active backup.ActiveReferences
	if cfg.Production && cfg.DataDir != "" {
		references, active, err = openProductionRestoreReferences(cfg)
		if err != nil {
			logStartupDiagnostic("restore-open-references", err)
			return nodeResources{}, err
		}
		restoreBootstrap, err = newProductionRestoreBootstrap(ctx, cfg, references)
		if err != nil {
			logStartupDiagnostic("restore-create-bootstrap", err)
			_ = references.Close()
			return nodeResources{}, err
		}
		if err := recoverProductionRestoreBootstrap(ctx, cfg, restoreBootstrap); err != nil {
			logStartupDiagnostic("restore-recover-bootstrap", err)
			restoreBootstrap.Close()
			return nodeResources{}, errors.New("production restore recovery is unavailable")
		}
		active, err = references.Current(ctx)
		if err != nil {
			logStartupDiagnostic("restore-read-active-references", err)
			restoreBootstrap.Close()
			return nodeResources{}, errors.New("production restore references are unavailable")
		}
		if active.Database != "active" {
			databaseURLValue, err = restoredDatabaseURL(cfg, active.Database)
			if err != nil {
				restoreBootstrap.Close()
				return nodeResources{}, err
			}
		}
		if active.Attachments != "active" {
			cfg.AttachmentDirectory = filepath.Join(cfg.DataDir, "restore-stages", active.Attachments)
			cfg.AttachmentDirectoryRelative = filepath.Join("restore-stages", active.Attachments)
		}
	}
	if databaseURLValue == "" {
		databaseURL, err = os.ReadFile(cfg.DatabaseURLFile)
		if err != nil {
			if restoreBootstrap != nil {
				restoreBootstrap.Close()
			}
			return nodeResources{}, errors.New("node database configuration is unavailable")
		}
		databaseURLValue = strings.TrimSpace(string(databaseURL))
	}
	defer func() {
		for index := range databaseURL {
			databaseURL[index] = 0
		}
	}()
	var repository *nodepostgres.Repository
	if cfg.Production && active.Database != "" && active.Database != "active" {
		repository, err = nodepostgres.OpenProductionRestored(ctx, databaseURLValue)
	} else if cfg.Production {
		repository, err = nodepostgres.OpenProduction(ctx, databaseURLValue)
	} else {
		repository, err = nodepostgres.Open(ctx, databaseURLValue)
	}
	if err != nil {
		if restoreBootstrap != nil {
			restoreBootstrap.Close()
		} else if references != nil {
			_ = references.Close()
		}
		return nodeResources{}, fmt.Errorf("open node database: %w", err)
	}
	resources := nodeResources{repository: repository, references: references}
	if restoreBootstrap != nil {
		resources.stages, resources.journal = restoreBootstrap.stages, restoreBootstrap.journal
	}
	if err := repository.Migrate(ctx); err != nil {
		resources.Close()
		return nodeResources{}, err
	}
	keys, keyTenant, source, err := openInstallationKeys(ctx, cfg, repository)
	if err != nil {
		resources.Close()
		return nodeResources{}, err
	}
	resources.keys, resources.keyTenant = keys, keyTenant
	secretStore, err := repository.NewSecretStore(ctx, source, secrets.StoreOptions{})
	if err != nil {
		resources.Close()
		return nodeResources{}, err
	}
	resources.secretStore = secretStore
	// The process's one content sealer, set before any feature or tenant
	// uses the repository.
	sealer := contentseal.New(keys, repository.TenantOf)
	repository.SetContentSealer(sealer)
	// The cell's body index default, in force for an account with no stored
	// choice; set before any commit.
	repository.SetSearchBodyIndexDefault(cfg.SearchBodyIndexDefault)
	// The tenant's provider account cap (zero: none); set before any import.
	repository.SetMailboxesPerTenant(cfg.SendingLimits.MailboxesPerTenant)
	resources.contentBackfill = newContentBackfillJob(repository, sealer)
	installation, err := assembleNodeInstallation(nodeInstallationDependencies{Config: cfg, Repository: repository, SecretStore: secretStore})
	if err != nil {
		resources.Close()
		return nodeResources{}, err
	}
	// Every projection commit runs in this process (the runtime lock), so an
	// in-process feed wakes held delta requests; no LISTEN/NOTIFY is needed.
	repository.OnProjectionCommitted(func(_ tenant.ID, a identity.AccountID) { installation.changes.Notify(a) })
	resources.changes = installation.changes
	resources.notifications = installation.notifications
	attachments, runtime, operationProxy := installation.attachments, installation.runtime, installation.operations
	resources.attachments = attachments
	resources.runtime = runtime
	resources.clientAPI = installation.api
	if restoreBootstrap != nil {
		coordinator, err := configureProductionRestoreCoordinator(ctx, cfg, repository, secretStore, restoreBootstrap)
		if err != nil {
			resources.Close()
			return nodeResources{}, err
		}
		resources.restore = coordinator
		restoreBootstrap = nil
	}
	if cfg.Production {
		operationConfig := buildProductionOperationsConfig(cfg, nodeResources{references: references, stages: resources.stages, maintenanceLease: maintenanceLease, contentBackfill: resources.contentBackfill}, nil)
		operations, err := newProductionNodeOperations(repository, secretStore, attachments, runtime, operationConfig)
		if err != nil {
			resources.Close()
			return nodeResources{}, err
		}
		resources.operations = operations
		operationProxy.Set(operations)
	}
	resources.maintenanceLease = maintenanceLease
	keepMaintenanceLease = true
	return resources, nil
}

// nodeInstallationDependencies select one installation's Node. Single mode
// passes the installation's repository and secret store and leaves the rest
// zero; a tenant node (multi mode) passes its tenant's.
type nodeInstallationDependencies struct {
	Config      config.Config
	Repository  *nodepostgres.Repository
	SecretStore *secrets.PostgresSecretStore
	// Tenant is zero in single mode. A tenant binds the attachment lifecycle
	// to attachment.TenantNamespace(Tenant) and to contexts of that tenant,
	// and makes the runtime open provider sessions only for its contexts.
	Tenant tenant.ID
	// ProcessLock is the runtime's ownership lock; nil keeps single mode's
	// session advisory lock.
	ProcessLock nodesync.ProcessLock
	// Wakes are the tenant's wake channels from the process's due-work
	// dispatcher; nil (single mode) keeps every worker's own ticker.
	Wakes *duework.Wakes
	// SharedIngest is set by a tenant node: the process already installed
	// the one ingest hook registry on Repository, so the platform leaves it.
	SharedIngest bool
	// Hosted reads a tenant's hosted state from its directory record
	// (tenantHostedStatus); nil in single mode.
	Hosted func(context.Context) (clientapi.HostedStatus, error)
	// CancelEraseSchedule cancels the tenant's erase schedule for a member
	// device (tenantCancelEraseSchedule); nil in single mode.
	CancelEraseSchedule func(context.Context) (string, error)
	// TenantLimits reads the tenant's own limits (tenantLimitsCache), which
	// lower the cell's caps where they set one; nil in single mode, which
	// runs on the configured caps.
	TenantLimits func(context.Context) tenant.Limits
}

// nodeInstallation is the per-installation part of a Node: attachments,
// platform, client API, change feed and sync runtime. Opening the database,
// migrating, restore and backup stay with the single-mode caller.
type nodeInstallation struct {
	attachments   *nodeAttachments
	platform      *nodePlatform
	api           *nodeClientAPI
	changes       *changefeed.Feed
	runtime       nodeClientAPIRuntime
	operations    *deferredNodeOperations
	notifications *nodeNotificationPublisher
}

// assembleNodeInstallation builds one installation's Node; initializeNode
// calls it for single mode and newTenantNode for each tenant. The change
// feed is returned unwired: the caller routes projection commits to it.
func assembleNodeInstallation(dependencies nodeInstallationDependencies) (nodeInstallation, error) {
	cfg, repository, secretStore := dependencies.Config, dependencies.Repository, dependencies.SecretStore
	attachments := newNodeAttachments(repository, secretStore, cfg)
	if !dependencies.Tenant.IsZero() {
		attachments.bindTenant(dependencies.Tenant)
	}
	attachments.dueWake = dependencies.Wakes.Signal(duework.Attachments)
	platform := newNodePlatformFor(repository, !dependencies.SharedIngest, nodeSendingLimits(cfg, dependencies.TenantLimits))
	platform.recordRetention = cfg.FinishedRecordRetention
	platform.nodeIdentity = func(ctx context.Context, account identity.AccountID) identity.DeviceID {
		return activeNodeID(ctx, secretStore, account)
	}
	api := newNodeClientAPI(nodeClientAPIDependencies{})
	api.stopJobs = platform.StopJobs
	api.jobs = platform
	changes := changefeed.New()
	var runtime nodeClientAPIRuntime
	var google clientapi.GoogleSetup
	var providerImport clientapi.ProviderImporter
	operationProxy := &deferredNodeOperations{}
	notificationPublisher := newNodeNotificationPublisher(repository, secretStore)
	installation := nodeInstallation{attachments: attachments, platform: platform, api: api, changes: changes, operations: operationProxy}
	if concrete, ok := notificationPublisher.(*nodeNotificationPublisher); ok {
		installation.notifications = concrete
	}
	afterBootstrap := func(runtimeCtx context.Context, account identity.AccountID) error {
		if runtime == nil {
			return errors.New("node runtime API assembly is unavailable")
		}
		callback := newNodeClientAfterBootstrap(nodeClientAfterBootstrapDependencies{
			API:         api,
			Attachments: attachments,
			Source:      runtime.AttachmentPartSource(),
			Assembly: nodeClientAPIAssemblyDependencies{
				CalendarOAuth:      clientapi.CalendarOAuthConfig{ClientID: cfg.GoogleCalendarOAuthClientID, ClientSecret: cfg.LoadGoogleCalendarOAuthClientSecret, RefuseGmailScopes: !cfg.GmailOAuth},
				Hosted:             clientapi.HostedPolicy{RefuseGmailOAuth: !cfg.GmailOAuth, Lifecycle: dependencies.Hosted, Multi: cfg.Tenancy == tenant.Multi, CancelEraseSchedule: dependencies.CancelEraseSchedule},
				Tenancy:            cfg.Tenancy,
				API:                api,
				Repository:         repository,
				SecretStore:        secretStore,
				Runtime:            runtime,
				Google:             google,
				ProviderImport:     providerImport,
				Operations:         operationProxy,
				Platform:           platform,
				NotificationEvents: eventDrainer(notificationPublisher),
				NodeIdentity: func(ctx context.Context) identity.DeviceID {
					return activeNodeID(ctx, secretStore, account)
				},
				Changes: changes,
				Wakes:   dependencies.Wakes,
				// Read by GET /v1/search/settings; the repository's
				// projection commit has the same value.
				SearchBodyIndexDefault: cfg.SearchBodyIndexDefault,
			},
			Builders: productionNodeClientAPIAssemblyBuilders(),
		})
		return callback(runtimeCtx, account)
	}
	assembly, err := newNodeRuntimeAssembly(nodeRuntimeAssemblyDependencies{
		Config:         cfg,
		Repository:     repository,
		SecretStore:    secretStore,
		Publisher:      notificationPublisher,
		Reconfigurer:   api,
		AfterBootstrap: afterBootstrap,
		Factories:      productionNodeRuntimeAssemblyFactories(),
		Tenant:         dependencies.Tenant,
		ProcessLock:    dependencies.ProcessLock,
		TenantLimits:   dependencies.TenantLimits,
	})
	if err != nil {
		return nodeInstallation{}, err
	}
	runtime, google, providerImport = assembly.Runtime, assembly.Google, assembly.ProviderImport
	installation.runtime = runtime
	return installation, nil
}

// recoverProductionRestoreBootstrap obtains the current account-bound
// deletion gate before any restore reference can be switched. It
// opens only the configured active PostgreSQL authority to read encrypted
// activation state; provider/runtime resources are still unopened. The
// selected restore database is opened later, after this recovery completes.
func recoverProductionRestoreBootstrap(ctx context.Context, cfg config.Config, bootstrap *productionRestoreBootstrap) error {
	if ctx == nil || bootstrap == nil || bootstrap.coordinator == nil || cfg.DatabaseURLFile == "" {
		return errors.New("production restore recovery authority is unavailable")
	}
	// Recovery of a clean journal, including a fresh installation, must happen
	// before opening PostgreSQL or its secret store. The active database has not
	// been migrated yet on first boot, so opening the secret store here would
	// incorrectly turn a clean bootstrap into a restore failure. A non-clean
	// journal returns ErrRestoreRecoveryRequired until the account-bound gate is
	// configured below.
	if err := bootstrap.coordinator.RecoverBeforeReady(ctx); err == nil {
		return nil
	} else if !errors.Is(err, backup.ErrRestoreRecoveryRequired) {
		logStartupDiagnostic("restore-recovery-only", err)
		return errors.New("production restore recovery is unavailable")
	}
	value, err := os.ReadFile(cfg.DatabaseURLFile)
	if err != nil {
		logStartupDiagnostic("restore-read-database-authority", err)
		return errors.New("production restore recovery database is unavailable")
	}
	urlValue := strings.TrimSpace(string(value))
	wipeBytes(value)
	active, referenceErr := bootstrap.references.Current(ctx)
	if referenceErr != nil {
		logStartupDiagnostic("restore-recovery-read-references", referenceErr)
		return errors.New("production restore recovery references are unavailable")
	}
	if active.Database != "active" {
		urlValue, referenceErr = restoredDatabaseURL(cfg, active.Database)
		if referenceErr != nil {
			logStartupDiagnostic("restore-recovery-restored-database-authority", referenceErr)
			return errors.New("production restore recovery database is unavailable")
		}
	}
	var repository *nodepostgres.Repository
	if active.Database == "active" {
		repository, err = nodepostgres.OpenProduction(ctx, urlValue)
	} else {
		repository, err = nodepostgres.OpenProductionRestored(ctx, urlValue)
	}
	if err != nil {
		logStartupDiagnostic("restore-recovery-open-database", err)
		return errors.New("production restore recovery database is unavailable")
	}
	defer repository.Close()
	source, release, err := installationMasterKeys(ctx, cfg, repository)
	if err != nil {
		logStartupDiagnostic("restore-recovery-open-keys", err)
		return errors.New("production restore recovery authority is unavailable")
	}
	// Recovery's provider is a throwaway inside the long-lived Node
	// process: the store copies the keys when it opens, and the provider's
	// unwrapped copy is forgotten at once (initializeNode builds its own).
	store, err := repository.NewSecretStore(ctx, source, secrets.StoreOptions{})
	release()
	if err != nil {
		logStartupDiagnostic("restore-recovery-open-secret-store", err)
		return errors.New("production restore recovery authority is unavailable")
	}
	defer store.Close()
	coordinator, err := configureProductionRestoreCoordinator(ctx, cfg, repository, store, bootstrap)
	if err != nil {
		logStartupDiagnostic("restore-recovery-configure-coordinator", err)
		return err
	}
	if coordinator == nil {
		// A new installation has no account capability yet. A clean journal is
		// safe to recover without a gate; any journal that could switch refs is
		// rejected by RestoreCoordinator's fail-closed nil-gate check.
		err := bootstrap.coordinator.RecoverBeforeReady(ctx)
		if err != nil {
			logStartupDiagnostic("restore-recovery-bootstrap-coordinator", err)
		}
		return err
	}
	err = coordinator.RecoverBeforeReady(ctx)
	if err != nil {
		logStartupDiagnostic("restore-recovery-configured-coordinator", err)
	}
	return err
}

// openProductionRestoreReferences is the durable storage authority. A fresh
// installation is explicitly initialized to the configured active resources;
// thereafter startup never infers active storage from environment alone.
func openProductionRestoreReferences(cfg config.Config) (*backup.FileReferenceStore, backup.ActiveReferences, error) {
	if cfg.DataDir == "" || !filepath.IsAbs(cfg.DataDir) || filepath.Clean(cfg.DataDir) != cfg.DataDir {
		return nil, backup.ActiveReferences{}, errors.New("production restore references are unavailable")
	}
	parent := filepath.Join(cfg.DataDir, "restore-references")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, backup.ActiveReferences{}, errors.New("production restore references are unavailable")
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		return nil, backup.ActiveReferences{}, errors.New("production restore references are unavailable")
	}
	databasePath, attachmentPath := filepath.Join(parent, "database"), filepath.Join(parent, "attachments")
	databaseExists, databaseErr := referenceExists(databasePath)
	attachmentExists, attachmentErr := referenceExists(attachmentPath)
	if databaseErr != nil || attachmentErr != nil || databaseExists != attachmentExists {
		return nil, backup.ActiveReferences{}, errors.New("production restore references are unavailable")
	}
	if !databaseExists {
		if err := ensureProductionReference(databasePath, "active\n"); err != nil {
			return nil, backup.ActiveReferences{}, errors.New("production restore references are unavailable")
		}
		if err := ensureProductionReference(attachmentPath, "active\n"); err != nil {
			return nil, backup.ActiveReferences{}, errors.New("production restore references are unavailable")
		}
	} else {
		if err := ensureProductionReference(databasePath, ""); err != nil || ensureProductionReference(attachmentPath, "") != nil {
			return nil, backup.ActiveReferences{}, errors.New("production restore references are unavailable")
		}
	}
	store, err := backup.NewFileReferenceStore(databasePath, attachmentPath)
	if err != nil {
		return nil, backup.ActiveReferences{}, errors.New("production restore references are unavailable")
	}
	active, err := store.Current(context.Background())
	if err != nil {
		_ = store.Close()
		return nil, backup.ActiveReferences{}, errors.New("production restore references are unavailable")
	}
	return store, active, nil
}

func referenceExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func ensureProductionReference(path, initial string) error {
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("production restore reference is not private")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(file, initial); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return nil
}

func restoredDatabaseURL(cfg config.Config, reference string) (string, error) {
	if reference == "" || reference == "active" || cfg.DatabaseURLFile == "" {
		return "", errors.New("restored database authority is unavailable")
	}
	value, err := os.ReadFile(cfg.DatabaseURLFile)
	if err != nil {
		return "", errors.New("restored database authority is unavailable")
	}
	defer func() {
		for i := range value {
			value[i] = 0
		}
	}()
	databaseURL, err := url.Parse(strings.TrimSpace(string(value)))
	if err != nil || (databaseURL.Scheme != "postgres" && databaseURL.Scheme != "postgresql") || databaseURL.Host == "" {
		return "", errors.New("restored database authority is unavailable")
	}
	// The stage URL is restricted to restore-admin/restore-stage operations.
	// Runtime access must use the node role, so derive the restored database
	// name from the mounted node URL after recovery has selected the final ref.
	databaseURL.Path = "/" + reference
	databaseURL.RawPath = ""
	databaseURL.Fragment = ""
	return databaseURL.String(), nil
}

type productionRestoreBootstrap struct {
	coordinator *backup.RestoreCoordinator
	references  *backup.FileReferenceStore
	stages      *backup.FilesystemRestoreStages
	journal     *backup.FileRestoreJournal
}

// Production restore constructors own the PostgreSQL-major policy at the
// application boundary. Keeping the assignment here makes every daemon path
// derive the same authority before entering the backup package.
func newProductionRecoveryCoordinator(dependencies backup.RestoreCoordinatorDependencies) (*backup.RestoreCoordinator, error) {
	dependencies.PostgreSQLMajor = backup.SupportedPostgreSQLMajor
	return backup.NewRecoveryCoordinator(dependencies)
}

func newProductionRestoreCoordinatorForNode(dependencies backup.RestoreCoordinatorDependencies) (*backup.RestoreCoordinator, error) {
	dependencies.PostgreSQLMajor = backup.SupportedPostgreSQLMajor
	return backup.NewRestoreCoordinator(dependencies)
}

func managedRestoreResourcePurger(stages *backup.FilesystemRestoreStages) func(context.Context, identity.AccountID) error {
	if stages == nil {
		return nil
	}
	return func(ctx context.Context, _ identity.AccountID) error {
		return stages.PurgeManagedRestoreResources(ctx)
	}
}

func managedRestoreResourceFinalizer(stages *backup.FilesystemRestoreStages) func(context.Context, identity.AccountID) error {
	if stages == nil {
		return nil
	}
	return func(ctx context.Context, _ identity.AccountID) error {
		return stages.FinalizeManagedRestoreResources(ctx)
	}
}

func (bootstrap *productionRestoreBootstrap) Close() {
	if bootstrap == nil {
		return
	}
	if bootstrap.stages != nil {
		_ = bootstrap.stages.Close()
	}
	if bootstrap.journal != nil {
		_ = bootstrap.journal.Close()
	}
	if bootstrap.references != nil {
		_ = bootstrap.references.Close()
	}
}

// newProductionRestoreStages is the single production stage assembly used by
// both daemon recovery and the offline operator command. It keeps the
// maintenance roles and pg_restore policy identical across those paths.
func newProductionRestoreStages(ctx context.Context, cfg config.Config) (*backup.FilesystemRestoreStages, error) {
	if ctx == nil || cfg.DataDir == "" || cfg.RestoreAdminDatabaseURLFile == "" || cfg.RestoreStageDatabaseURLFile == "" {
		return nil, errors.New("production restore stage authority is unavailable")
	}
	adminBytes, err := os.ReadFile(cfg.RestoreAdminDatabaseURLFile)
	if err != nil {
		return nil, errors.New("production restore administration authority is unavailable")
	}
	stageBytes, err := os.ReadFile(cfg.RestoreStageDatabaseURLFile)
	if err != nil {
		wipeBytes(adminBytes)
		return nil, errors.New("production restore stage authority is unavailable")
	}
	adminURL, stageURL := strings.TrimSpace(string(adminBytes)), strings.TrimSpace(string(stageBytes))
	wipeBytes(adminBytes)
	wipeBytes(stageBytes)
	stageFactory := backup.PostgresStageFactory{AdminURL: adminURL, StageURL: stageURL, NodeRole: nodepostgres.ProductionNodeRole, Binary: "/usr/bin/pg_restore"}
	if nodeBytes, nodeErr := os.ReadFile(cfg.DatabaseURLFile); nodeErr == nil {
		stageFactory.NodeURL = strings.TrimSpace(string(nodeBytes))
		wipeBytes(nodeBytes)
	}
	if stageFactory.NodeURL == "" {
		return nil, errors.New("production restore node authority is unavailable")
	}
	stageParent := filepath.Join(cfg.DataDir, "restore-stages")
	if err := os.MkdirAll(stageParent, 0o700); err != nil {
		return nil, errors.New("production restore stages are unavailable")
	}
	if err := os.Chmod(stageParent, 0o700); err != nil {
		return nil, errors.New("production restore stages are unavailable")
	}
	stages, err := backup.OpenFilesystemRestoreStages(backup.FilesystemRestoreStages{Parent: stageParent, MaxBytes: backupLimitsOrMinimum(cfg).AttachmentBytes})
	if err != nil {
		return nil, errors.New("production restore stages are unavailable")
	}
	stages.PurgeFixedResources = func(ctx context.Context, resources []backup.ActiveReferences) error {
		for _, resource := range resources {
			if err := backup.PurgeExactAttachmentRoot(ctx, resource.Attachments); err != nil {
				return errors.New("fixed production attachment root could not be purged")
			}
		}
		return nil
	}
	stages.VerifyFixedResources = func(ctx context.Context, resources []backup.ActiveReferences) error {
		for _, resource := range resources {
			if err := backup.VerifyExactAttachmentRoot(ctx, resource.Attachments); err != nil {
				return errors.New("fixed production attachment root could not be verified")
			}
		}
		return nil
	}
	stages.VerifyFixedPurgePostcondition = func(ctx context.Context, resources []backup.ActiveReferences) error {
		for _, resource := range resources {
			if err := backup.VerifyExactAttachmentRootEmpty(ctx, resource.Attachments); err != nil {
				return errors.New("fixed production attachment root purge is incomplete")
			}
		}
		return nil
	}
	stages.PurgeFixedDatabase = func(ctx context.Context, database string) error {
		return stageFactory.PurgeDatabase(ctx, database)
	}
	stages.PurgeAndVerifyFixedDatabase = func(ctx context.Context, database string) error {
		return stageFactory.PurgeAndVerifyFixedDatabase(ctx, database)
	}
	stages.VerifyFixedDatabase = func(ctx context.Context, database string) error {
		return stageFactory.VerifyFixedDatabase(ctx, database)
	}
	registryParent := filepath.Join(cfg.DataDir, "restore-registry")
	if err := os.MkdirAll(registryParent, 0o700); err != nil {
		_ = stages.Close()
		return nil, errors.New("production restore resource registry is unavailable")
	}
	keyBytes, err := os.ReadFile(cfg.BackupKeyFile)
	if err != nil || len(keyBytes) != 32 {
		_ = stages.Close()
		wipeBytes(keyBytes)
		return nil, errors.New("production restore resource registry key is unavailable")
	}
	var registryKey [32]byte
	copy(registryKey[:], keyBytes)
	defer wipeBytes(registryKey[:])
	wipeBytes(keyBytes)
	registry, err := backup.NewFileResourceRegistry(filepath.Join(registryParent, "state"), registryKey)
	if err != nil {
		_ = stages.Close()
		return nil, errors.New("production restore resource registry is unavailable")
	}
	stages.Registry = registry
	stages.PurgePlanJournal = registry.PurgePlanJournal()
	stages.DatabaseFactory = func(ctx context.Context, id string) (backup.DatabaseStage, error) {
		return stageFactory.Create(ctx, id)
	}
	stages.ActivateDatabase = func(ctx context.Context, id string) error {
		return stageFactory.Activate(ctx, id)
	}
	stages.VerifyDatabase = func(ctx context.Context, id string, authority backup.SchemaAuthority) error {
		return stageFactory.Verify(ctx, id, authority)
	}
	stages.VerifyActiveDatabase = func(ctx context.Context, id string, authority backup.SchemaAuthority) error {
		return stageFactory.VerifyActive(ctx, id, authority)
	}
	stages.CleanupDatabase = func(ctx context.Context, id string) error { return stageFactory.Cleanup(ctx, id) }
	stages.ListDatabaseStages = func(ctx context.Context) ([]string, error) { return stageFactory.List(ctx) }
	return stages, nil
}

// newProductionRestoreBootstrap intentionally performs only reference,
// journal, schema, and staged-resource setup. It is safe to call before the
// active database, master-key store, attachments, or provider runtime exists.
func newProductionRestoreBootstrap(ctx context.Context, cfg config.Config, references *backup.FileReferenceStore) (*productionRestoreBootstrap, error) {
	if ctx == nil || references == nil || cfg.DataDir == "" || cfg.RestoreAdminDatabaseURLFile == "" || cfg.RestoreStageDatabaseURLFile == "" || cfg.BackupKeyFile == "" {
		return nil, errors.New("production restore bootstrap is unavailable")
	}
	authority, err := backup.CurrentNodeSchemaAuthority()
	if err != nil {
		return nil, errors.New("production restore schema authority is unavailable")
	}
	stages, err := newProductionRestoreStages(ctx, cfg)
	if err != nil {
		return nil, errors.New("production restore stages are unavailable")
	}
	// Seed the durable registry with the fixed installation resources before
	// any restore can be planned. Erase therefore owns both the original
	// active pair and every generated pair created by this process.
	fixedRefs, err := fixedProductionReferences(cfg)
	if err != nil || stages.Registry == nil {
		_ = stages.Close()
		return nil, errors.New("production restore resource registry is unavailable")
	}
	if fixed, ok := stages.Registry.(interface {
		RegisterFixed(context.Context, backup.ActiveReferences) error
	}); ok {
		if err := fixed.RegisterFixed(ctx, fixedRefs); err != nil {
			_ = stages.Close()
			return nil, errors.New("production restore resource registry is unavailable")
		}
	} else if err := stages.Registry.Register(ctx, fixedRefs); err != nil {
		_ = stages.Close()
		return nil, errors.New("production restore resource registry is unavailable")
	}
	journalParent := filepath.Join(cfg.DataDir, "restore-journal")
	if err := os.MkdirAll(journalParent, 0o700); err != nil {
		_ = stages.Close()
		return nil, errors.New("production restore journal is unavailable")
	}
	keyBytes, err := os.ReadFile(cfg.BackupKeyFile)
	if err != nil || len(keyBytes) != 32 {
		_ = stages.Close()
		wipeBytes(keyBytes)
		return nil, errors.New("production restore journal key is unavailable")
	}
	var journalKey [32]byte
	copy(journalKey[:], keyBytes)
	defer wipeBytes(journalKey[:])
	wipeBytes(keyBytes)
	journal, err := backup.NewFileRestoreJournal(filepath.Join(journalParent, "state"), journalKey)
	if err != nil {
		_ = stages.Close()
		return nil, errors.New("production restore journal is unavailable")
	}
	coordinator, err := newProductionRecoveryCoordinator(backup.RestoreCoordinatorDependencies{MaxPayloadBytes: backupLimitsOrMinimum(cfg).PayloadBytes, Authority: authority, Stages: stages, References: references, Journal: journal})
	if err != nil {
		_ = journal.Close()
		_ = stages.Close()
		return nil, errors.New("production restore recovery authority is unavailable")
	}
	return &productionRestoreBootstrap{coordinator: coordinator, references: references, stages: stages, journal: journal}, nil
}

// fixedProductionReferences captures the original installation resources once
// from trusted configuration. These exact identities are retained in the
// authenticated registry so a later restore/configuration drift cannot make
// erasure silently follow the "active" aliases.
func fixedProductionReferences(cfg config.Config) (backup.ActiveReferences, error) {
	if cfg.DatabaseURLFile == "" {
		return backup.ActiveReferences{}, errors.New("fixed production resources are unavailable")
	}
	attachmentDirectory := cfg.FixedAttachmentDirectory
	if attachmentDirectory == "" {
		attachmentDirectory = cfg.AttachmentDirectory
	}
	if attachmentDirectory == "" {
		return backup.ActiveReferences{}, errors.New("fixed production resources are unavailable")
	}
	value, err := os.ReadFile(cfg.DatabaseURLFile)
	if err != nil {
		return backup.ActiveReferences{}, errors.New("fixed production database identity is unavailable")
	}
	raw := strings.TrimSpace(string(value))
	wipeBytes(value)
	databaseURL, err := url.Parse(raw)
	if err != nil || databaseURL.User == nil || databaseURL.Host == "" || (databaseURL.Scheme != "postgres" && databaseURL.Scheme != "postgresql") {
		return backup.ActiveReferences{}, errors.New("fixed production database identity is unavailable")
	}
	databaseName := strings.TrimPrefix(databaseURL.EscapedPath(), "/")
	if databaseName == "" || strings.Contains(databaseName, "/") || !validProductionDatabaseIdentity(databaseName) {
		return backup.ActiveReferences{}, errors.New("fixed production database identity is unavailable")
	}
	attachmentRoot, err := filepath.EvalSymlinks(attachmentDirectory)
	if err != nil || !filepath.IsAbs(attachmentRoot) || filepath.Clean(attachmentRoot) != attachmentRoot || attachmentRoot == "/" {
		return backup.ActiveReferences{}, errors.New("fixed production attachment root is unavailable")
	}
	return backup.ActiveReferences{Database: databaseName, Attachments: attachmentRoot, Fixed: true}, nil
}

func validProductionDatabaseIdentity(value string) bool {
	if len(value) == 0 || len(value) > 63 {
		return false
	}
	for index, character := range value {
		if !((character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') || (index > 0 && character >= '0' && character <= '9') || (index > 0 && character == '_')) {
			return false
		}
	}
	return true
}

func configureProductionRestoreCoordinator(ctx context.Context, cfg config.Config, repository *nodepostgres.Repository, store *secrets.PostgresSecretStore, bootstrap *productionRestoreBootstrap) (*backup.RestoreCoordinator, error) {
	if ctx == nil || repository == nil || store == nil || bootstrap == nil || bootstrap.coordinator == nil {
		return nil, errors.New("production restore coordinator is unavailable")
	}
	installation, err := enrollment.NewPostgresInstallationStateStore(store)
	if err != nil {
		return nil, errors.New("production restore installation authority is unavailable")
	}
	state, err := installation.LoadOrInitialize(ctx)
	if err != nil {
		return nil, errors.New("production restore activation authority is unavailable")
	}
	if state.Active == nil {
		// Enrollment owns the first activation. Recovery has already completed
		// without opening provider resources, so leave the coordinator in
		// bootstrap-only mode for this fresh installation.
		return nil, nil
	}
	deletion, err := restoreDeletionGate(cfg, state)
	if err != nil {
		return nil, errors.New("production restore deletion authority is unavailable")
	}
	authority, err := backup.CurrentNodeSchemaAuthority()
	if err != nil {
		return nil, errors.New("production restore schema authority is unavailable")
	}
	if err := bootstrap.coordinator.ConfigureActivation(backup.ActivationIdentity{AccountID: state.Active.AccountID, NodeID: state.Active.NodeID, TrustEpoch: state.Active.TrustEpoch, TrustCommitDigest: state.Active.TrustCommitDigest, NodeSchemaVersion: authority.Version}, deletion, fileBackupKey{path: cfg.BackupKeyFile}, backup.NewFileRestoreReader()); err != nil {
		return nil, errors.New("production restore coordinator is unavailable")
	}
	return bootstrap.coordinator, nil
}

func serveClient(server *http.Server, cfg config.Config) error {
	if cfg.ClientPublicURL != "" {
		// The key pair is reloaded when its files change: a renewed
		// certificate is served without a restart.
		certificates, err := newCertificateReloader(cfg.ClientTLSCertFile, cfg.ClientTLSKeyFile)
		if err != nil {
			return err
		}
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13}
		if server.TLSConfig != nil {
			tlsConfig = server.TLSConfig.Clone()
		}
		tlsConfig.Certificates = nil
		tlsConfig.GetCertificate = certificates.GetCertificate
		server.TLSConfig = tlsConfig
		return server.ListenAndServeTLS("", "")
	}
	return server.ListenAndServe()
}

func serveNodeServer(server *http.Server, cfg config.Config, client bool) error {
	if client {
		return serveClient(server, cfg)
	}
	return server.ListenAndServe()
}

func configureLogger() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level:       slog.LevelInfo,
		ReplaceAttr: redactLogAttribute,
	})))
}

const startupDiagnosticsEnvironment = "PLAINPOST_NODE_STARTUP_DIAGNOSTICS"

func startupDiagnosticsEnabled() bool {
	return os.Getenv(startupDiagnosticsEnvironment) == "enabled"
}

// logStartupDiagnostic records a failed startup stage. It always logs, at
// Error, with the stage and a closed error class; the error text itself can
// carry host names and addresses and is added only behind the acceptance
// diagnostics setting. Identical failures are logged at most once per
// startupStageLogInterval so probe-driven checks cannot flood the log.
func logStartupDiagnostic(stage string, err error) {
	if err == nil {
		return
	}
	class := classifyStartupError(err)
	recordStartupDiagnostic(stage, err)
	if !startupStageLogs.admit(stage, class, time.Now()) {
		return
	}
	attributes := []any{"stage", stage, "error_class", class}
	if startupDiagnosticsEnabled() {
		attributes = append(attributes, "error", err)
	}
	slog.Error("startup stage failed", attributes...)
}

var startupDiagnosticStages sync.Map

// logStartupDiagnosticOnce reports a readiness dependency that is not ready
// yet, once per stage. It is Info: during a slow first sync this is expected.
func logStartupDiagnosticOnce(stage string, err error) {
	if err == nil {
		return
	}
	if _, loaded := startupDiagnosticStages.LoadOrStore(stage, struct{}{}); loaded {
		return
	}
	attributes := []any{"stage", stage, "error_class", classifyStartupError(err)}
	if startupDiagnosticsEnabled() {
		attributes = append(attributes, "error", err)
	}
	slog.Info("startup readiness dependency is not ready", attributes...)
}

const startupStageLogInterval = time.Minute

// startupStageLogLimiter admits one log line per stage and class per interval.
type startupStageLogLimiter struct {
	mu   sync.Mutex
	last map[string]time.Time
}

var startupStageLogs = &startupStageLogLimiter{}

func (limiter *startupStageLogLimiter) admit(stage, class string, now time.Time) bool {
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if limiter.last == nil {
		limiter.last = make(map[string]time.Time)
	}
	key := stage + "\x00" + class
	if last, ok := limiter.last[key]; ok && now.Sub(last) < startupStageLogInterval {
		return false
	}
	limiter.last[key] = now
	return true
}

func (limiter *startupStageLogLimiter) reset() {
	limiter.mu.Lock()
	limiter.last = nil
	limiter.mu.Unlock()
}

// The startup traces below are acceptance diagnostics: Info, and only behind
// PLAINPOST_NODE_STARTUP_DIAGNOSTICS. Their "[DEBUG-sync-node-startup]"
// message is the marker the acceptance log summaries select on.
func logInstallationStateDiagnostic(stage string, state enrollment.InstallationState) {
	if !startupDiagnosticsEnabled() {
		return
	}
	activeVersion := uint16(0)
	if state.Active != nil {
		activeVersion = state.Active.ActivationVersion
	}
	slog.Info("[DEBUG-sync-node-startup] installation state", "stage", stage, "revision", state.Revision, "has_active", state.Active != nil, "active_version", activeVersion, "has_bootstrap", state.Bootstrap != nil)
}

// logRequestDiagnostic traces a client request that reached an owner which
// is not published yet. That is expected before activation, so it is not a
// startup stage failure.
func logRequestDiagnostic(stage string, err error) {
	if !startupDiagnosticsEnabled() || err == nil {
		return
	}
	slog.Info("[DEBUG-sync-node-startup] request reached an unpublished owner", "stage", stage, "error", err)
}

func logClientAuthStage(stage string) {
	if startupDiagnosticsEnabled() {
		slog.Info("[DEBUG-sync-node-startup] client auth configure stage", "stage", stage)
	}
}

func logStartupReadinessLifecycle(stage string, next readinessCheck) {
	if !startupDiagnosticsEnabled() {
		return
	}
	slog.Info("[DEBUG-sync-node-startup] startup readiness lifecycle", "stage", stage, "pid", os.Getpid(), "replacement", fmt.Sprintf("%T", next))
}

func logInstallationStateFailure(stage string, err error, state enrollment.InstallationState) {
	logStartupDiagnostic(stage, err)
	if !startupDiagnosticsEnabled() {
		return
	}
	activeVersion := uint16(0)
	if state.Active != nil {
		activeVersion = state.Active.ActivationVersion
	}
	slog.Info("[DEBUG-sync-node-startup] installation state failure", "stage", stage, "error", err, "revision", state.Revision, "has_active", state.Active != nil, "active_version", activeVersion, "has_bootstrap", state.Bootstrap != nil)
}

func redactLogAttribute(_ []string, attribute slog.Attr) slog.Attr {
	key := strings.ToLower(attribute.Key)
	for _, sensitive := range []string{"secret", "credential", "password", "token", "key", "authorization", "database_url"} {
		if strings.Contains(key, sensitive) {
			return slog.String(attribute.Key, "[REDACTED]")
		}
	}
	return attribute
}

// nodeMetrics is the metrics listener's extra lines: the database pools'
// state, the operational lines, extra's lines, then the workers' recovered
// panics.
func nodeMetrics(extra func() []byte) func() []byte {
	return func() []byte {
		return append(append(append(nodepostgres.PoolMetrics(), operationalMetricLines()...), extra()...), safego.Metrics()...)
	}
}

func newServer(address string, handler http.Handler, cfg config.Config) *http.Server {
	server := &http.Server{
		Addr: address, Handler: countRequests(listenerName(address, cfg), handler), ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout: cfg.ReadTimeout, WriteTimeout: cfg.WriteTimeout,
		IdleTimeout: cfg.IdleTimeout, MaxHeaderBytes: cfg.MaxHeaderBytes,
	}
	if address == cfg.ClientAddress && cfg.ClientPublicURL != "" {
		server.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS13}
	}
	closeUnusedConnectionsOnShutdown(server)
	return server
}

type readinessCheck interface{ Ready(context.Context) error }

type readinessFunc func(context.Context) error

func (check readinessFunc) Ready(ctx context.Context) error { return check(ctx) }

type labeledReadiness struct {
	name  string
	check readinessCheck
}

func (check labeledReadiness) Ready(ctx context.Context) error {
	if check.check == nil {
		err := errors.New("readiness dependency is unavailable")
		logStartupDiagnosticOnce("runtime-readiness-"+check.name, err)
		return err
	}
	if err := check.check.Ready(ctx); err != nil {
		logStartupDiagnosticOnce("runtime-readiness-"+check.name, err)
		return err
	}
	return nil
}

type startupReadiness struct {
	mu    sync.RWMutex
	check readinessCheck
	// status, when set, records a published startupFailure and clears it
	// when a published check replaces it; see nodeStartupStatus.
	status *nodeStartupStatus
}

func newStartupReadiness() *startupReadiness {
	return &startupReadiness{check: unavailableCheck{"node startup is unavailable"}}
}

func (check *startupReadiness) Set(next readinessCheck) {
	check.mu.Lock()
	defer check.mu.Unlock()
	check.check = next
	switch next := next.(type) {
	case startupFailure:
		check.status.fail("startup", next.err)
	case unavailableCheck:
		// Pending or not yet started: neither a failure nor a recovery.
	default:
		check.status.clear()
	}
	logStartupReadinessLifecycle("startup-readiness-set", next)
	// A pre-bootstrap probe may have recorded the default unavailable cause.
	// Allow the next probe to report the newly published dependency rather than
	// hiding its concrete acceptance-gated cause behind that stale diagnostic.
	startupDiagnosticStages.Delete("runtime-readiness-startup")
}

func (check *startupReadiness) Ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	check.mu.RLock()
	next := check.check
	check.mu.RUnlock()
	if next == nil {
		return errors.New("readiness dependency is unavailable")
	}
	return next.Ready(ctx)
}

type startupFailure struct{ err error }

func (failure startupFailure) Ready(context.Context) error { return failure.err }

func aggregateReadiness(checks ...readinessCheck) func(context.Context) error {
	return func(ctx context.Context) error {
		for _, check := range checks {
			if check == nil {
				return errors.New("readiness dependency is unavailable")
			}
			if err := check.Ready(ctx); err != nil {
				return err
			}
		}
		return nil
	}
}

type unavailableCheck struct{ reason string }

func (check unavailableCheck) Ready(context.Context) error { return errors.New(check.reason) }

// providerCoherence considers an enrolled node with zero configured mailboxes
// coherent; once workers exist, every worker must be coherent before ready.
type providerCoherence struct {
	Enrolled bool
	Workers  []readinessCheck
}

func (check providerCoherence) Ready(ctx context.Context) error {
	if !check.Enrolled {
		return errors.New("node enrollment is unavailable")
	}
	for _, worker := range check.Workers {
		if worker == nil {
			return errors.New("provider worker is unavailable")
		}
		if err := worker.Ready(ctx); err != nil {
			return fmt.Errorf("provider worker is unavailable: %w", err)
		}
	}
	return nil
}

// productionRestoreReadiness assembles the fail-closed restore path after
// PostgreSQL migration and key validation but before the provider runtime is
// allowed to acquire any session or attachment state.
type productionRestoreReadiness struct {
	installation      installationStateLoader
	recovery          any
	journal           lifecycle.Journal
	managed           lifecycle.ManagedData
	deletion          lifecycle.DeletionAuthority
	evidence          *backup.FileOfflineDeletionEvidence
	ownedOperations   *productionNodeOperations
	ownedRecovery     interface{ Close() error }
	initializationErr error

	mu              sync.Mutex
	closing         bool // permanently fences new Ready admission
	activeReady     int
	readyDrained    chan struct{}
	flight          *restoreReadinessCloseFlight
	ownerDone       bool
	descriptorsDone bool
	closeErr        error
}

type installationStateLoader interface {
	LoadOrInitialize(context.Context) (enrollment.InstallationState, error)
}

func newProductionRestoreReadiness(ctx context.Context, resources nodeResources, cfg config.Config) (restoreReadiness, error) {
	if ctx == nil || resources.repository == nil || resources.secretStore == nil {
		return nil, errors.New("production restore dependencies are unavailable")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	installation, err := enrollment.NewPostgresInstallationStateStore(resources.secretStore)
	if err != nil {
		return nil, errors.New("production installation state is unavailable")
	}
	if cfg.DataDir == "" || cfg.BackupKeyFile == "" {
		return nil, errors.New("production cleanup checkpoint is unavailable")
	}
	checkpointKeyBytes, err := os.ReadFile(cfg.BackupKeyFile)
	if err != nil || len(checkpointKeyBytes) != 32 {
		wipeBytes(checkpointKeyBytes)
		return nil, errors.New("production cleanup checkpoint key is unavailable")
	}
	var checkpointKey [32]byte
	copy(checkpointKey[:], checkpointKeyBytes)
	defer wipeBytes(checkpointKey[:])
	wipeBytes(checkpointKeyBytes)
	checkpointParent := filepath.Join(cfg.DataDir, "cleanup-checkpoint")
	if err := os.MkdirAll(checkpointParent, 0o700); err != nil {
		return nil, errors.New("production cleanup checkpoint is unavailable")
	}
	if err := os.Chmod(checkpointParent, 0o700); err != nil {
		return nil, errors.New("production cleanup checkpoint is unavailable")
	}
	journal, err := lifecycle.NewFileCheckpointJournal(filepath.Join(checkpointParent, "state"), checkpointKey)
	if err != nil {
		return nil, errors.New("production cleanup checkpoint is unavailable")
	}
	keepOwnedResources := false
	defer func() {
		if keepOwnedResources {
			return
		}
		_ = journal.Close()
	}()
	// The deletion authority is the Node's own record (§4.5).
	deletion, err := openLocalCleanupAuthority(cfg)
	if err != nil {
		return nil, errors.New("production cleanup authority is unavailable")
	}
	managed, err := lifecycle.NewManagedData(func(context.Context) error {
		if resources.attachments != nil {
			return resources.attachments.Stop()
		}
		return nil
	}, func(context.Context) ([32]byte, error) {
		// Until an account-bound saga is assembled, no destructive capability
		// exists. Returning the phase-specific pending result keeps readiness
		// fail-closed without pretending that Stop is a purge owner.
		return [32]byte{}, lifecycle.ErrErasurePending
	})
	if err != nil {
		return nil, errors.New("production managed data is unavailable")
	}
	recoveryKey, recoveryErr := keyForExternalRecovery(cfg.BackupKeyFile)
	if recoveryErr != nil {
		return nil, errors.New("production erasure recovery authority is unavailable")
	}
	// The derived key must not remain live while filesystem setup or any later
	// constructor/error path runs. Concrete stores copy the key into their own
	// locked owner before this function continues.
	defer wipeBytes(recoveryKey[:])
	recoveryParent := filepath.Join(cfg.DataDir, "erase-recovery")
	if err := os.MkdirAll(recoveryParent, 0o700); err != nil {
		return nil, errors.New("production erasure recovery authority is unavailable")
	}
	if err := os.Chmod(recoveryParent, 0o700); err != nil {
		return nil, errors.New("production erasure recovery authority is unavailable")
	}
	var operations *productionNodeOperations
	var externalRecovery *secrets.FileErasureRecoveryStore
	managerOwnsRecovery := false
	if existing, ok := resources.operations.(*productionNodeOperations); ok {
		operations = existing
		expected := buildProductionOperationsConfig(cfg, resources, nil)
		operations.mu.Lock()
		// The manager's first adopted store is the authority across failed
		// readiness attempts. Never replace it or borrow a retiring owner.
		if operations.closed || operations.closing || operations.repository != resources.repository || operations.secretStore != resources.secretStore ||
			operations.runtime != resources.runtime || operations.attachments != resources.attachments ||
			operations.config.recoveryRoot != expected.recoveryRoot || operations.config.backupKeyFile != expected.backupKeyFile ||
			operations.config.databaseURLFile != expected.databaseURLFile || operations.config.backupRoot != expected.backupRoot ||
			operations.config.eraseJournalRoot != expected.eraseJournalRoot || operations.config.receiptRoot != expected.receiptRoot ||
			operations.config.attachmentRoot != expected.attachmentRoot || operations.config.references != expected.references ||
			operations.config.contentBackfill != expected.contentBackfill {
			operations.mu.Unlock()
			return nil, errors.New("production recovery owner is unavailable")
		}
		externalRecovery = operations.config.recoveryStore
		if externalRecovery == nil {
			externalRecovery, recoveryErr = secrets.NewFileErasureRecoveryStore(filepath.Join(recoveryParent, "active.state"), recoveryKey)
			if recoveryErr == nil {
				operations.config.recoveryStore = externalRecovery
			}
		}
		managerOwnsRecovery = recoveryErr == nil
		operations.mu.Unlock()
	} else {
		externalRecovery, recoveryErr = secrets.NewFileErasureRecoveryStore(filepath.Join(recoveryParent, "active.state"), recoveryKey)
	}
	defer func() {
		if !keepOwnedResources && !managerOwnsRecovery && externalRecovery != nil {
			_ = externalRecovery.Close()
		}
	}()
	evidenceKey := recoveryKey
	defer wipeBytes(evidenceKey[:])
	if recoveryErr != nil {
		return nil, errors.New("production erasure recovery authority is unavailable")
	}
	evidenceParent := filepath.Join(cfg.DataDir, "deletion-attestation")
	if err := os.MkdirAll(evidenceParent, 0o700); err != nil {
		return nil, errors.New("production deletion evidence is unavailable")
	}
	if err := os.Chmod(evidenceParent, 0o700); err != nil {
		return nil, errors.New("production deletion evidence is unavailable")
	}
	evidence, evidenceErr := backup.NewFileOfflineDeletionEvidence(filepath.Join(evidenceParent, "state"), evidenceKey)
	if evidenceErr != nil {
		return nil, errors.New("production deletion evidence is unavailable")
	}
	var ownedOperations *productionNodeOperations
	// Erasure recovery must use the same account-bound saga as the native
	// operation route. The operation owner receives this already-open store so
	// readiness and lazy client assembly never create two descriptor sets for
	// the same envelope.
	if operations == nil && resources.runtime != nil && resources.attachments != nil && cfg.BackupRoot != "" && cfg.BackupKeyFile != "" {
		operations, err = newProductionNodeOperations(resources.repository, resources.secretStore, resources.attachments, resources.runtime, buildProductionOperationsConfig(cfg, resources, externalRecovery))
		ownedOperations = operations
	}
	if err == nil && operations != nil {
		state, stateErr := installation.LoadOrInitialize(ctx)
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		var account identity.AccountID
		if err == nil && stateErr == nil && state.Active != nil {
			account = state.Active.AccountID
		}
		if err == nil && account.IsZero() {
			if recovery, recoveryErr := externalRecovery.Load(ctx); recoveryErr == nil {
				account = recovery.AccountID
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			}
		}
		if err == nil && !account.IsZero() {
			saga, sagaErr := operations.forAccount(ctx, account)
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			} else if sagaErr != nil {
				err = sagaErr
			} else {
				managed = saga
			}
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	readiness := &productionRestoreReadiness{installation: installation, recovery: externalRecovery, journal: journal, managed: managed, deletion: deletion, evidence: evidence, ownedOperations: ownedOperations}
	if operations == nil {
		readiness.ownedRecovery = externalRecovery
	}
	if err != nil {
		failure := errors.New("production erasure recovery authority is unavailable")
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			failure = fmt.Errorf("production erasure recovery authority is unavailable: %w", err)
		}
		readiness.initializationErr = failure
		keepOwnedResources = true // the readiness owner now owns every local descriptor
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if closeErr := readiness.CloseContext(cleanupCtx); closeErr != nil {
			return readiness, errors.Join(failure, closeErr)
		}
		return nil, failure
	}
	keepOwnedResources = true
	return readiness, nil
}

type restoreReadinessCloseFlight struct {
	done chan struct{}
	err  error
}

// restoreDeletionGate is the deletion gate both restore coordinators use:
// the activation's cleanup capability against the Node's own deletion record.
func restoreDeletionGate(cfg config.Config, state enrollment.InstallationState) (deletionGateAdapter, error) {
	if state.Active == nil {
		return deletionGateAdapter{}, errors.New("production restore deletion authority is unavailable")
	}
	capability, err := nodeenrollment.DecodeCleanupCapability(state.Active.CleanupCapabilityWire)
	if err != nil || capability.AccountID != state.Active.AccountID {
		return deletionGateAdapter{}, errors.New("production restore deletion authority is unavailable")
	}
	authority, err := openLocalCleanupAuthority(cfg)
	if err != nil {
		return deletionGateAdapter{}, err
	}
	return deletionGateAdapter{central: authority, capability: lifecycle.Capability{TargetHandle: capability.TargetHandle, Credential: capability.CleanupCredential, Generation: capability.DeletionGeneration}}, nil
}

func openLocalCleanupAuthority(cfg config.Config) (*lifecycle.LocalCleanupAuthority, error) {
	if cfg.DataDir == "" || cfg.BackupKeyFile == "" {
		return nil, errors.New("local cleanup authority is unavailable")
	}
	keyBytes, err := os.ReadFile(cfg.BackupKeyFile)
	defer wipeBytes(keyBytes)
	if err != nil || len(keyBytes) != 32 {
		return nil, errors.New("local cleanup authority key is unavailable")
	}
	var key [32]byte
	copy(key[:], keyBytes)
	defer wipeBytes(key[:])
	return lifecycle.NewLocalCleanupAuthority(lifecycle.LocalCleanupAuthorityPath(cfg.DataDir), key)
}

func closeRestoreReadiness(ctx context.Context, gate restoreReadiness) error {
	if closer, ok := gate.(interface{ CloseContext(context.Context) error }); ok {
		return closer.CloseContext(ctx)
	}
	if closer, ok := gate.(interface{ Close() error }); ok {
		return closer.Close()
	}
	return nil
}

func (readiness *productionRestoreReadiness) Close() error {
	return readiness.CloseContext(context.Background())
}

func (readiness *productionRestoreReadiness) CloseContext(ctx context.Context) error {
	if readiness == nil {
		return nil
	}
	if ctx == nil {
		return errors.New("readiness close context is unavailable")
	}
	readiness.mu.Lock()
	if readiness.descriptorsDone {
		err := readiness.closeErr
		readiness.mu.Unlock()
		return err
	}
	readiness.closing = true
	if flight := readiness.flight; flight != nil {
		readiness.mu.Unlock()
		select {
		case <-flight.done:
			return flight.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	flight := &restoreReadinessCloseFlight{done: make(chan struct{})}
	readiness.flight = flight
	drained := readiness.readyDrained
	readiness.mu.Unlock()

	// The leader's context owns this synchronous attempt; joiner cancellation
	// only retires that joiner's wait. No dependency work occurs under mu.
	err := ctx.Err()
	if err == nil && drained != nil {
		select {
		case <-drained:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if err == nil && !readiness.ownerDone {
		if readiness.ownedOperations != nil {
			err = readiness.ownedOperations.Close(ctx)
		}
		if err == nil {
			readiness.ownerDone = true
		}
	}
	if err == nil {
		// File owners wipe keys/retire descriptors even when Close reports an
		// error. Retain that terminal result: a second nil cannot repair it.
		if closer, ok := readiness.journal.(interface{ Close() error }); ok {
			err = errors.Join(err, closer.Close())
		}
		if readiness.evidence != nil {
			err = errors.Join(err, readiness.evidence.Close())
		}
		if readiness.ownedRecovery != nil {
			err = errors.Join(err, readiness.ownedRecovery.Close())
		}
		readiness.mu.Lock()
		readiness.descriptorsDone = true
		readiness.closeErr = err
		readiness.mu.Unlock()
	}
	readiness.mu.Lock()
	flight.err = err
	readiness.flight = nil
	close(flight.done)
	readiness.mu.Unlock()
	return err
}

func (readiness *productionRestoreReadiness) Ready(ctx context.Context) error {
	if readiness == nil || ctx == nil {
		return lifecycle.ErrUnavailable
	}
	readiness.mu.Lock()
	if readiness.closing || readiness.initializationErr != nil {
		err := readiness.initializationErr
		readiness.mu.Unlock()
		if err != nil {
			return err
		}
		return lifecycle.ErrUnavailable
	}
	if readiness.activeReady == 0 {
		readiness.readyDrained = make(chan struct{})
	}
	readiness.activeReady++
	readiness.mu.Unlock()
	defer func() {
		readiness.mu.Lock()
		readiness.activeReady--
		if readiness.activeReady == 0 {
			close(readiness.readyDrained)
			readiness.readyDrained = nil
		}
		readiness.mu.Unlock()
	}()

	state, err := readiness.installation.LoadOrInitialize(ctx)
	logInstallationStateDiagnostic("restore-readiness-state", state)
	if err != nil {
		logStartupDiagnostic("restore-readiness-installation", err)
		return lifecycle.ErrUnavailable
	}
	var capability nodeenrollment.CleanupCapabilityV1
	if state.Active != nil {
		capability, err = nodeenrollment.DecodeCleanupCapability(state.Active.CleanupCapabilityWire)
		if err != nil || capability.AccountID != state.Active.AccountID || capability.NodeDeviceID != state.Active.NodeID {
			logStartupDiagnostic("restore-readiness-capability", err)
			return lifecycle.ErrUnavailable
		}
	} else {
		// Once the outer erase saga has transformed installation state, the
		// active enrollment is intentionally gone. Startup must still load the
		// encrypted recovery envelope and run the same authenticated gate; an
		// absent active state is not permission to skip cleanup or publish Ready.
		if readiness.recovery == nil {
			logInstallationStateFailure("restore-readiness-recovery", errors.New("recovery owner is unavailable"), state)
			return lifecycle.ErrUnavailable
		}
		var recovered secrets.ErasureRecovery
		var recoveryErr error
		switch source := readiness.recovery.(type) {
		case interface {
			Load(context.Context) (secrets.ErasureRecovery, error)
		}:
			recovered, recoveryErr = source.Load(ctx)
		case interface {
			LoadErasureRecovery(context.Context) (secrets.ErasureRecovery, error)
		}:
			recovered, recoveryErr = source.LoadErasureRecovery(ctx)
		default:
			recoveryErr = errors.New("production erasure recovery authority is unavailable")
		}
		if recoveryErr != nil || recovered.AccountID.IsZero() || recovered.TargetHandle == [32]byte{} || recovered.Credential == [32]byte{} || recovered.Generation == 0 {
			logInstallationStateFailure("restore-readiness-recovery", recoveryErr, state)
			return lifecycle.ErrUnavailable
		}
		capability = nodeenrollment.CleanupCapabilityV1{AccountID: recovered.AccountID, TargetHandle: recovered.TargetHandle, CleanupCredential: recovered.Credential, DeletionGeneration: recovered.Generation}
	}
	gate, err := lifecycle.NewRestoreGate(readiness.journal, readiness.managed, readiness.deletion)
	if err != nil {
		logStartupDiagnostic("restore-readiness-gate", err)
		return lifecycle.ErrUnavailable
	}
	if err := gate.CheckBeforeReady(ctx, lifecycle.Capability{TargetHandle: capability.TargetHandle, Credential: capability.CleanupCredential, Generation: capability.DeletionGeneration}); err != nil {
		logStartupDiagnostic("restore-readiness-deletion-check", err)
		return err
	}
	// A successful online gate is the only point at which local offline restore
	// may receive deletion evidence. The receipt is outside the mail database,
	// account/node-bound, authenticated with the mounted key, and short-lived.
	if readiness.evidence != nil && state.Active != nil {
		if err := readiness.evidence.SaveClean(ctx, backup.ActivationIdentity{AccountID: state.Active.AccountID, NodeID: state.Active.NodeID, TrustEpoch: state.Active.TrustEpoch, TrustCommitDigest: state.Active.TrustCommitDigest, NodeSchemaVersion: 0}, 12*time.Hour); err != nil {
			logStartupDiagnostic("restore-readiness-evidence", err)
			return lifecycle.ErrUnavailable
		}
	}
	return nil
}

// Recorded mutations run only for a signer still in the current trust head: the mutation
// authority can say.
var _ clientapi.RecordedSignerAuthority = (*accounttrust.Authorizer)(nil)

// nodeSendingLimits are one installation's per-tenant caps, with its own
// provider-operation bucket: each tenant node (one per lease in multi mode)
// builds its own, so the bucket goes when the tenant's node does. Off unless
// PLAINPOST_NODE_SENDING_LIMITS=on set the numbers. With own set (a tenant
// node), each cap is read when it is applied and the tenant's own limit
// lowers the configured one.
func nodeSendingLimits(cfg config.Config, own func(context.Context) tenant.Limits) clientapi.SendingLimits {
	limits := cfg.SendingLimits
	return clientapi.SendingLimits{
		ScheduledSendsPerDay: tenantCap(own, func(l tenant.Limits) int { return l.ScheduledSendsPerDay }, limits.ScheduledSendsPerDay),
		RecipientsPerMessage: tenantCap(own, func(l tenant.Limits) int { return l.RecipientsPerMessage }, limits.RecipientsPerMessage),
		Operations:           provider.NewOperationLimiter(provider.OperationLimit{PerMinute: limits.ProviderOpsPerMinute, Burst: limits.ProviderOpsBurst, Wait: limits.ProviderOpsWait}),
	}
}
