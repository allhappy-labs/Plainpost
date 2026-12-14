package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/httpserver"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenanterase"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// multiTenantDirectoryTTL is how long the process caches a Host's tenant
// while it does not follow the directory's change notices (before the
// schema is ready, or while the listen connection is lost).
const multiTenantDirectoryTTL = 2 * time.Second

// multiTenantDirectoryFollowTTL is about how long (±25%, drawn per entry) it
// caches one while it follows them: every committed change drops the entry
// at once, so this only bounds how long a record lives without one.
const multiTenantDirectoryFollowTTL = 5 * time.Minute

// multiTenantStartupRetry paces startup checks while the schema is not
// ready (multi mode never migrates; `operations migrate` does).
const multiTenantStartupRetry = 2 * time.Second

// nodeProcess is one multi-mode Node process: the shared repository and
// tenant directory, the tenant registry, the runtime lease holder, the
// due-work dispatcher and the listeners. Each tenant it holds runs as a
// tenantNode.
type nodeProcess struct {
	cfg        config.Config
	repository *nodepostgres.Repository
	directory  *nodepostgres.TenantDirectory
	registry   *tenantRegistry
	leaser     *tenantLeaser
	rebalancer *tenantRebalancer
	dispatcher *duework.Dispatcher
	servers    []*http.Server
	// holder names this process in the lease table; random per process.
	holder string

	// keys provides each tenant's data key: its secret store's master key
	// and its content sealing root.
	keys tenantkeys.Provider
	// secretStores and bootstrap are the tenant nodes' defaults.
	secretStores tenantSecretStoreFactory
	bootstrap    tenantBootstrapSource

	// wrapClient, when set (tests), wraps the client listener's handler.
	wrapClient   func(http.Handler) http.Handler
	startupRetry time.Duration
	// checked is set once Ready accepted the schema and CheckTenancy passed.
	checked atomic.Bool
	// adminFailed is set when the tenant admin listener's Serve failed after
	// start: /readyz fails from then on.
	adminFailed atomic.Bool
	// eraser runs the tenant erases this process claims (nil: none here;
	// eraserErr says why).
	eraser    *tenanterase.Saga
	eraserErr error
}

// newTenantRuntimeHolder names one process's lease tenure set.
func newTenantRuntimeHolder() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return "node-" + hex.EncodeToString(raw[:])
}

// newNodeProcess assembles the multi-mode process over repository, with
// keys as every tenant's key provider: the process's one content sealer
// (set once, before any tenant starts) and each tenant node's secret store
// both use it. Nil keys leaves content and secret stores refused.
func newNodeProcess(cfg config.Config, repository *nodepostgres.Repository, keys tenantkeys.Provider) *nodeProcess {
	process := &nodeProcess{cfg: cfg, repository: repository, keys: keys, holder: newTenantRuntimeHolder(), startupRetry: multiTenantStartupRetry}
	var directory tenant.Directory = unavailableTenantDirectory{}
	if repository != nil {
		process.directory = repository.TenantDirectory(multiTenantDirectoryTTL)
		directory = process.directory
		// The one content sealer every tenant's statements use, set on the
		// shared repository before any tenant starts (never per tenant).
		if keys != nil {
			repository.SetContentSealer(contentseal.New(keys, repository.TenantOf))
		}
		// The cell's body index default, for every tenant with no stored
		// choice; set before any tenant starts.
		repository.SetSearchBodyIndexDefault(cfg.SearchBodyIndexDefault)
		// Every tenant's provider account cap, set before any tenant starts.
		repository.SetMailboxesPerTenant(cfg.SendingLimits.MailboxesPerTenant)
		// The one ingest hook registry every tenant's commits run, installed
		// before any tenant starts; tenant platforms never replace it.
		newSharedIngestPlatform(repository, directory)
	}
	process.secretStores = keyedSecretStoreFactory(repository, keys)
	process.bootstrap = repositoryBootstrapSource(repository)
	process.eraser, process.eraserErr = newTenantEraseSaga(process)
	holder := process.holder
	process.leaser = newTenantLeaser(repository, holder, cfg.CellAdvertiseURL, nil)
	process.registry = newTenantRegistry(tenantRegistryConfig{
		Process:   process,
		Directory: directory,
		HolderOf: func(ctx context.Context, id tenant.ID) (string, bool, error) {
			if repository == nil {
				return "", false, errors.New("tenant runtime holder is unavailable")
			}
			return repository.TenantRuntimeHolder(ctx, id)
		},
		Release: func(ctx context.Context, _ tenant.ID, lease nodesync.ProcessLease) error {
			tenure, ok := lease.(interface {
				Claim() nodepostgres.TenantRuntimeClaim
			})
			if !ok {
				return nil
			}
			if repository == nil {
				return errors.New("tenant runtime release is unavailable")
			}
			return repository.ReleaseTenantRuntime(ctx, holder, tenure.Claim())
		},
		Forfeit: func(_ tenant.ID, lease nodesync.ProcessLease, released bool) {
			if tenure, ok := lease.(interface {
				Claim() nodepostgres.TenantRuntimeClaim
			}); ok {
				process.leaser.Forfeit(tenure.Claim(), released)
			}
		},
		// Shutdown releases the stopped tenants' tenures in batches.
		ReleaseStopped: process.leaser.Release,
		LeaseOf:        process.leaser.Lease,
		Shed:           process.leaser.Shed,
		Unshed:         process.leaser.Unshed,
		Want:           process.leaser.Want,
		// A runtime still alive 1 s before its lease expires stops the
		// process (exit 70).
		ExpiryOf: process.leaser.Expiry,
		NewNode:  newTenantNode,
		Self:     cfg.CellAdvertiseURL,
		// A round the activation backlog held back claims again once
		// activations finished.
		Activated: process.leaser.Activated,
	})
	if keys != nil {
		process.registry.cfg.Forget = keys.Forget
		process.registry.cfg.KeyCheck = func(ctx context.Context, id tenant.ID) error {
			return checkTenantKey(ctx, keys, id)
		}
	}
	// Tenant runtimes are built only from the held set each round hands
	// the registry; the leaser releases a tenant's database lease on its
	// return only after the registry stopped that tenant (bounded).
	process.leaser.apply = process.registry.apply
	process.leaser.stopTenant = process.registry.leaserStop
	process.leaser.canReceive = process.canReceive
	process.leaser.backlog = process.registry.activationBacklog
	process.rebalancer = newTenantRebalancer(process.leaser, process.registry, func(ctx context.Context, now time.Time) ([]tenant.ID, error) {
		if repository == nil {
			return nil, errors.New("due job tenants are unavailable")
		}
		return repository.DueJobTenants(ctx, holder, now, maxRebalanceDueTenants)
	})
	process.leaser.rebalance = process.rebalancer.round
	process.dispatcher = &duework.Dispatcher{
		Tenants: func(ctx context.Context, now time.Time, after tenant.ID, limit int) ([]duework.Due, error) {
			if repository == nil {
				return nil, errors.New("due work tenants are unavailable")
			}
			return repository.DueWorkTenants(ctx, holder, now, after, limit)
		},
		Wake: process.registry.wake,
		// A process whose dispatch keeps failing claims no job at all, and its
		// other workers pass only at their safety interval: say so, with the
		// fixed code only.
		Log: func(code string) { slog.Warn("node due work dispatch", "code", code) },
	}
	return process
}

// unavailableTenantDirectory answers every lookup as a directory failure.
type unavailableTenantDirectory struct{}

func (unavailableTenantDirectory) ByHost(context.Context, string) (tenant.Record, bool, error) {
	return tenant.Record{}, false, errors.New("tenant directory is unavailable")
}

func (unavailableTenantDirectory) ByID(context.Context, tenant.ID) (tenant.Record, bool, error) {
	return tenant.Record{}, false, errors.New("tenant directory is unavailable")
}

// openMultiTenantRepository opens the runtime role's repository in multi
// mode. It never migrates.
func openMultiTenantRepository(ctx context.Context, cfg config.Config) (*nodepostgres.Repository, error) {
	value, err := os.ReadFile(cfg.DatabaseURLFile)
	if err != nil {
		return nil, errors.New("node database configuration is unavailable")
	}
	databaseURL := strings.TrimSpace(string(value))
	wipeBytes(value)
	var repository *nodepostgres.Repository
	if cfg.Production {
		repository, err = nodepostgres.OpenProductionTenancy(ctx, databaseURL, tenant.Multi)
	} else {
		repository, err = nodepostgres.OpenTenancy(ctx, databaseURL, tenant.Multi)
	}
	if err != nil {
		return nil, errors.New("open node database: node database is unavailable")
	}
	return repository, nil
}

// runMultiTenantNode is the multi-mode process (PLAINPOST_NODE_TENANCY=multi):
// it serves every tenant this process holds a runtime lease on, proxies the
// others' requests to their holders, and never migrates.
func runMultiTenantNode(ctx context.Context, cfg config.Config) error {
	repository, err := openMultiTenantRepository(ctx, cfg)
	if err != nil {
		return err
	}
	defer repository.Close()
	keys, err := newKeyProvider(ctx, cfg, repository)
	if err != nil {
		logStartupDiagnostic("key-provider", err)
		return err
	}
	process := newNodeProcess(cfg, repository, keys)
	// The database-state gauges, summed over the cell's tenants (OPS-6).
	operationalMetrics.observeCell(ctx, repository)
	if process.eraserErr != nil {
		logStartupDiagnostic("tenant-erase", process.eraserErr)
		return process.eraserErr
	}
	admin, err := startTenantAdmin(ctx, process)
	if err != nil {
		logStartupDiagnostic("tenant-admin", err)
		return err
	}
	defer stopTenantAdmin(ctx, admin)
	return process.run(ctx, serveNodeServer)
}

// metrics are the process's lines for /metrics: the held-tenant gauge, the
// erase saga's overdue gauge and the abuse-cap counters.
func (process *nodeProcess) metrics() []byte {
	var lines []byte
	if process.leaser != nil {
		lines = append(lines, process.leaser.Metrics()...)
	}
	lines = append(lines, process.eraseMetrics()...)
	return append(lines, clientapi.CapMetrics()...)
}

// eraseMetrics is the erase saga's overdue gauge for /metrics.
func (process *nodeProcess) eraseMetrics() []byte {
	if process.eraser == nil {
		return nil
	}
	return process.eraser.Metrics()
}

// receiverProbeBound bounds canReceive's call to the key service, which a
// lease round waits for.
const receiverProbeBound = time.Second

// canReceive reports whether this process could activate a tenant handed to
// it: its activations work, and the key service answers. A process holding
// nothing has no cached key to hide an outage, and a cached key on a process
// holding tenants would hide one, so it asks the key service itself by reading a
// Transit key no tenant has (the zero ID). That shows the address answers and that
// the token and policy are not refused. It proves less than an activation: a
// disabled mount, or something other than OpenBao answering 404, passes too. Such a
// process receives a tenant, fails to activate it, and stops counting within a round
// (activationHealthy), so at worst a few tenants find that out. A provider with no
// key service (the fixture's) always can.
func (process *nodeProcess) canReceive(ctx context.Context) bool {
	if !process.registry.activationHealthy() {
		return false
	}
	checker, remote := process.keys.(transitKeyChecker)
	if !remote {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, receiverProbeBound)
	defer cancel()
	_, err := checker.TransitKeyExists(ctx, tenant.ID{})
	return err == nil
}

// Ready is the process's /readyz: the schema is one this binary accepts
// (Ready), the session role cannot escape row-level security
// (CheckTenancy), and the leaser has completed a round.
func (process *nodeProcess) Ready(ctx context.Context) error {
	if process.adminFailed.Load() {
		return errors.New("tenant admin listener has stopped")
	}
	if !process.checked.Load() {
		return errors.New("multi-tenant node startup is pending")
	}
	if !process.registry.leasesApplied() {
		return errors.New("tenant runtime leases are pending")
	}
	return process.repository.Ready(ctx)
}

// isTenancyRefusal reports the CheckTenancy failures that only an operator
// can fix: the process exits with them.
func isTenancyRefusal(err error) bool {
	return errors.Is(err, nodepostgres.ErrUnsafeRuntimeRole) || errors.Is(err, nodepostgres.ErrUnsafeDefinerOwner) || errors.Is(err, nodepostgres.ErrInstallationDatabase)
}

// prepare waits until Ready accepts the schema and CheckTenancy passes. A
// refusal ends startup; any other failure is retried.
func (process *nodeProcess) prepare(ctx context.Context) error {
	for {
		err := process.repository.Ready(ctx)
		if err == nil {
			err = process.repository.CheckTenancy(ctx)
			if isTenancyRefusal(err) {
				logStartupDiagnostic("multi-tenant-check", err)
				return err
			}
		}
		if err == nil {
			process.checked.Store(true)
			return nil
		}
		logStartupDiagnostic("multi-tenant-ready", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(process.startupRetry):
		}
	}
}

// run serves until ctx ends or a listener fails. The probe listeners start
// first; tenant leases, the registry and the dispatcher start once prepare
// passed. Shutdown answers held delta requests, drains the listeners, stops
// every tenant node (in parallel, bounded), and only then lets the leaser
// release the leases.
func (process *nodeProcess) run(ctx context.Context, listen nodeListener) error {
	// Config requires the cell listener in production; the client listener's
	// legacy hop path below exists for development only, so a device there
	// can never mark its request as already proxied.
	if process.cfg.Production && process.cfg.CellListener.Address == "" {
		return errors.New("multi-tenant node in production requires the cell listener")
	}
	if process.repository == nil || listen == nil {
		return errors.New("multi-tenant node dependencies are unavailable")
	}
	cfg := process.cfg
	// One callback for the process: route each commit to the tenant's own
	// change feed, so a commit in one tenant never wakes another's waiters.
	process.repository.OnProjectionCommitted(func(id tenant.ID, account identity.AccountID) {
		if node, local := process.registry.Local(id); local {
			node.changes().Notify(account)
		}
	})
	defer process.repository.OnProjectionCommitted(nil)
	// A page that left an ingest hook retry wakes that tenant's retry worker:
	// the due-work dispatcher does not report the kind (NS-6).
	process.repository.OnIngestHookRetry(func(id tenant.ID, _ identity.AccountID) {
		process.registry.wake(id, duework.IngestHookRetries)
	})
	defer process.repository.OnIngestHookRetry(nil)
	// With the cell listener, proxied requests travel over mutual TLS to the
	// holder's cell listener (CellAdvertiseURL names it) and carry the
	// device's IP. Without it (development only; production requires it),
	// they go over the default transport to the holder's client listener,
	// which then still honours the hop header but never the client address.
	cellOn := cfg.CellListener.Address != ""
	var cellServer *http.Server
	var cellListener net.Listener
	if cellOn {
		transport, err := newCellTransport(cfg.CellListener)
		if err != nil {
			logStartupDiagnostic("cell-listener", err)
			return err
		}
		if process.registry.cfg.Transport == nil {
			process.registry.cfg.Transport = transport
		}
		cellServer, cellListener, err = newCellServer(cfg, httpserver.WithTrustedEdge(nil, cellHandler(process.registry)))
		if err != nil {
			logStartupDiagnostic("cell-listener", err)
			return err
		}
	}
	client := httpserver.WithTrustedEdge(cfg.TrustedEdgeCIDRs, clientCellHeaders(process.registry, !cellOn))
	if process.wrapClient != nil {
		client = process.wrapClient(client)
	}
	process.servers = []*http.Server{
		newServer(cfg.ClientAddress, client, cfg),
		newServer(cfg.AdminAddress, httpserver.NewAdmin(httpserver.Dependencies{Ready: process.Ready}), cfg),
		newServer(cfg.MetricsAddress, httpserver.NewMetrics(httpserver.MetricsOptions{Extra: nodeMetrics(process.metrics), Pprof: cfg.Pprof}), cfg),
	}
	if cellServer != nil {
		process.servers = append(process.servers, cellServer)
	}
	errs := make(chan error, len(process.servers))
	for index, server := range process.servers {
		if server == cellServer {
			go func() { errs <- server.Serve(cellListener) }()
			continue
		}
		go func() { errs <- listen(server, cfg, index == 0) }()
	}
	// One non-identifying startup line, so the process's log is never empty
	// (the staging log scan proves it read this container's output).
	slog.Info("sync node serving", "mode", "multi", "client_addr", cfg.ClientAddress, "admin_addr", cfg.AdminAddress, "metrics_addr", cfg.MetricsAddress, "cell_listener", cellServer != nil)
	workCtx, cancelWork := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelWork()
	prepared := make(chan error, 1)
	go func() { prepared <- process.prepare(ctx) }()
	var terminal error
	var workers []chan struct{}
	// Each process-wide loop restarts after a panic, with a backoff, instead
	// of ending the process: in a cell, a crash would move this process's
	// tenants to the next one, which would crash too (OPS-2).
	start := func(worker string, work func(context.Context)) {
		done := make(chan struct{})
		workers = append(workers, done)
		go func() {
			defer close(done)
			safego.Restart(workCtx, worker, work)
		}()
	}
	registryCtx, cancelRegistry := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRegistry()
	registryDone := make(chan struct{})
	registryStarted := false
	for running := true; running; {
		select {
		case err := <-errs:
			if !errors.Is(err, http.ErrServerClosed) {
				logStartupDiagnostic("listener", err)
				terminal = err
			}
			running = false
		case <-ctx.Done():
			running = false
		case err := <-prepared:
			prepared = nil
			if err != nil {
				terminal = err
				running = false
				break
			}
			if ctx.Err() != nil {
				running = false
				break
			}
			registryStarted = true
			go func() {
				defer close(registryDone)
				safego.Restart(registryCtx, safego.Registry, process.registry.run)
			}()
			start(safego.Leaser, func(ctx context.Context) { _ = process.leaser.Run(ctx) })
			start(safego.Dispatcher, func(ctx context.Context) { _ = process.dispatcher.Run(ctx) })
			// Ready passed, so the schema carries 0095's and 0100's notices.
			start(safego.Follow, func(ctx context.Context) {
				process.repository.FollowTenantDirectory(ctx, process.directory, multiTenantDirectoryFollowTTL)
			})
			start(safego.Follow, process.repository.FollowSecretNotices)
			if process.eraser != nil {
				start(safego.TenantErase, func(ctx context.Context) { _ = process.eraser.Run(ctx) })
			}
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nodeShutdownTimeout)
	defer cancel()
	// From here on lease rounds only renew: no tenant is claimed, and none
	// released below is taken back, while the tenants stop.
	if registryStarted {
		process.leaser.Drain()
	}
	// Held delta requests answer now, so they never outlast the drain.
	process.registry.closeFeeds()
	var shutdownErr error
	for _, server := range process.servers {
		if err := server.Shutdown(shutdownCtx); err != nil {
			shutdownErr = errors.Join(shutdownErr, err)
		}
	}
	if err := process.registry.stopAll(shutdownCtx); err != nil {
		shutdownErr = errors.Join(shutdownErr, err)
	}
	cancelRegistry()
	if registryStarted {
		select {
		case <-registryDone:
		case <-shutdownCtx.Done():
		}
	}
	// The leaser now finds no running tenant: it releases, in one batch, every
	// lease stopAll did not.
	cancelWork()
	for _, done := range workers {
		select {
		case <-done:
		case <-shutdownCtx.Done():
		}
	}
	if shutdownErr != nil {
		logStartupDiagnostic("shutdown", shutdownErr)
		if terminal == nil {
			terminal = shutdownErr
		}
	}
	return terminal
}
