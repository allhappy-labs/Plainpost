package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/changefeed"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/rules"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// tenantSecretStoreFactory opens a tenant's secret store. The process's is
// keyedSecretStoreFactory: the store is sealed under the tenant's data key.
type tenantSecretStoreFactory func(ctx context.Context, id tenant.ID) (*secrets.PostgresSecretStore, error)

// tenantBootstrapSource returns a tenant's bootstrap verifier and false when
// none is available. Single mode reads the mounted file
// (singleModeBootstrapSource, origin checked against cfg.EnrollmentEndpoint);
// multi mode the tenant's stored verifier (repositoryBootstrapSource, origin
// checked against record.Origin).
type tenantBootstrapSource func(ctx context.Context, record tenant.Record) (enrollment.BootstrapDescriptor, bool, error)

// startTenantContentBackfill starts a tenant node's content backfill on
// ctx (the node's runtime context, which carries the tenant) and returns the
// channel closed once it returned. Without a content sealer there is
// nothing to seal. Tests replace it.
var startTenantContentBackfill = func(ctx context.Context, repository *nodepostgres.Repository) <-chan struct{} {
	sealer := repository.ContentSealer()
	if sealer == nil {
		return finishedContentBackfill
	}
	return newContentBackfillJob(repository, sealer).start(ctx)
}

// startTenantConversationKeyBackfill starts a tenant node's conversation key
// backfill on ctx, as startTenantContentBackfill. Tests replace it.
var startTenantConversationKeyBackfill = startConversationKeyBackfill

// repositoryBootstrapSource reads the tenant's stored verifier
// (Repository.BootstrapVerifier) in the tenant's context.
func repositoryBootstrapSource(repository *nodepostgres.Repository) tenantBootstrapSource {
	return func(ctx context.Context, record tenant.Record) (enrollment.BootstrapDescriptor, bool, error) {
		if repository == nil || record.ID.IsZero() {
			return enrollment.BootstrapDescriptor{}, false, errors.New("tenant bootstrap verifier is unavailable")
		}
		wire, found, err := repository.BootstrapVerifier(tenant.WithID(ctx, record.ID))
		if err != nil || !found {
			return enrollment.BootstrapDescriptor{}, false, err
		}
		defer wipeBytes(wire)
		descriptor, err := enrollment.DecodeBootstrapDescriptor(wire)
		if err != nil {
			return enrollment.BootstrapDescriptor{}, false, err
		}
		return descriptor, true, nil
	}
}

type tenantNodeDependencies struct {
	Process *nodeProcess
	Record  tenant.Record
	// Lease is the tenure the leaser's round returned for Record; the
	// runtime's process lock returns it and never releases it.
	Lease nodesync.ProcessLease
	// SecretStore opens the tenant's store; nil uses the process's.
	SecretStore tenantSecretStoreFactory
	// Bootstrap supplies the tenant's verifier; nil uses the process's.
	Bootstrap tenantBootstrapSource
	// Wakes are the tenant's wake channels, which the registry registers
	// with the process's due-work dispatcher.
	Wakes *duework.Wakes
}

// processHostedStatus is the process directory's tenantHostedStatus; nil
// without a directory.
func processHostedStatus(process *nodeProcess, id tenant.ID) func(context.Context) (clientapi.HostedStatus, error) {
	if process == nil || process.directory == nil {
		return nil
	}
	return tenantHostedStatus(process.directory, id)
}

// tenantHostedStatus reads tenant id's lifecycle, scheduled dates and erase
// schedule in force from its directory record, as the process's directory
// caches it: a pause, suspend or resume, and a schedule set or cancelled,
// reaches this process's workers and status as soon as the directory's
// change notice arrives (at once on the process that served the admin call
// or the device's cancel, which forgets the entry; within the short
// directory TTL while notices are not followed). An erasing tenant shows no
// schedule.
func tenantHostedStatus(directory tenant.Directory, id tenant.ID) func(context.Context) (clientapi.HostedStatus, error) {
	return func(ctx context.Context) (clientapi.HostedStatus, error) {
		record, found, err := directory.ByID(ctx, id)
		if err != nil {
			return clientapi.HostedStatus{}, err
		}
		if !found {
			return clientapi.HostedStatus{}, errors.New("tenant is not in the directory")
		}
		status := clientapi.HostedStatus{State: record.Lifecycle, PausesAt: record.PausesAt, ErasesAt: record.ErasesAt}
		if record.EraseScheduledAt != nil && record.Lifecycle != tenant.Erasing {
			status.EraseSchedule = &clientapi.EraseSchedule{At: *record.EraseScheduledAt, Reason: record.EraseScheduleReason}
		}
		return status, nil
	}
}

// eraseScheduleCanceller is the repository side of a device's cancel.
type eraseScheduleCanceller interface {
	CancelTenantEraseSchedule(ctx context.Context, id tenant.ID, by string, now time.Time) (nodepostgres.TenantEraseSchedule, string, error)
}

// directoryForgetter drops a tenant's cached directory entry.
type directoryForgetter interface {
	Forget(id tenant.ID)
}

// processCancelEraseSchedule is tenantCancelEraseSchedule over the
// process's repository and directory; nil without them.
func processCancelEraseSchedule(process *nodeProcess, id tenant.ID) func(context.Context) (string, error) {
	if process == nil || process.repository == nil || process.directory == nil {
		return nil
	}
	return tenantCancelEraseSchedule(process.repository, process.directory, id, time.Now)
}

// tenantCancelEraseSchedule cancels tenant id's erase schedule for a member
// device (erase_schedule.v1) and drops this process's cached directory
// entry, so this device's next status shows no schedule; the other
// processes show it when the directory's change notice reaches them. A consumed schedule (the
// erase began) is clientapi.ErrEraseUnderway.
func tenantCancelEraseSchedule(schedules eraseScheduleCanceller, directory directoryForgetter, id tenant.ID, now func() time.Time) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		_, outcome, err := schedules.CancelTenantEraseSchedule(ctx, id, nodepostgres.EraseScheduleByDevice, now())
		directory.Forget(id)
		if err != nil {
			return "", err
		}
		switch outcome {
		case nodepostgres.EraseScheduleCancelCancelled:
			return clientapi.EraseScheduleCancelled, nil
		case nodepostgres.EraseScheduleCancelNone:
			return clientapi.EraseScheduleNone, nil
		case nodepostgres.EraseScheduleCancelConsumed:
			return "", clientapi.ErrEraseUnderway
		}
		return "", errors.New("unknown erase schedule cancel outcome")
	}
}

// schedulerActive is the scheduler worker's Active gate over a hosted
// status: it claims only while the tenant is active (pre-flight F6: the
// gate sits in the worker, so a paused tenant's due jobs stay pending
// across wakes, lease takeovers and restarts). Nil hosted is nil: always
// active.
func schedulerActive(hosted func(context.Context) (clientapi.HostedStatus, error)) func(context.Context) (bool, error) {
	if hosted == nil {
		return nil
	}
	return func(ctx context.Context) (bool, error) {
		status, err := hosted(ctx)
		if err != nil {
			return false, err
		}
		return status.State == tenant.Active, nil
	}
}

// lifecycleWorkActive is the lifecycle worker's gate over a hosted status:
// false only while the tenant is paused or suspended. An erasing tenant reads
// true, because the erase's own drain handles its snoozes. Nil hosted is nil.
func lifecycleWorkActive(hosted func(context.Context) (clientapi.HostedStatus, error)) func(context.Context) (bool, error) {
	if hosted == nil {
		return nil
	}
	return func(ctx context.Context) (bool, error) {
		status, err := hosted(ctx)
		if err != nil {
			return false, err
		}
		return status.State != tenant.Paused && status.State != tenant.Suspended, nil
	}
}

// tenantRulesActive is the shared rules hook's gate: the tenant in ctx, read
// through the directory, is not paused or suspended. No tenant in ctx, or a
// tenant missing from the directory, is an error, so ingest retries the batch.
func tenantRulesActive(directory tenant.Directory) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		id, ok := tenant.IDFrom(ctx)
		if !ok {
			return false, errors.New("rules hook: no tenant in context")
		}
		status, err := tenantHostedStatus(directory, id)(ctx)
		if err != nil {
			return false, err
		}
		return rules.RunsForLifecycle(status.State), nil
	}
}

// tenantNodeActivationRetry paces Configure retries for a tenant whose
// bootstrap verifier or installation state is not readable yet.
var tenantNodeActivationRetry = activationRetryPolicy{initial: 2 * time.Second, max: time.Minute}

// tenantNode is one tenant's virtual Node: everything nodeResources holds
// per installation, minus the installation-only restore, backup, erase and
// maintenance owners (absent in multi mode). Its lifetime is one lease
// tenure; every context it hands out carries tenant.WithID.
type tenantNode struct {
	record tenant.Record
	// ctx is the node's lifetime (activation loop, watchers); Stop cancels
	// it first.
	ctx    context.Context
	cancel context.CancelFunc
	// runtimeCtx is the runtime's (and client auth's follow loop's) context.
	// It keeps the tenant but not ctx's cancellation, so a planned stop
	// cancels it only after admitted requests and detached runs drained
	// (shutdownNodeServers). The loss path cancels it at once.
	runtimeCtx    context.Context
	cancelRuntime context.CancelFunc
	cfg           config.Config
	resources     nodeResources
	installation  *enrollment.PostgresInstallationStateStore
	handler       http.Handler

	// requests counts admitted handlers so Stop waits for them; closed
	// refuses new ones.
	requestsMu sync.Mutex
	requests   sync.WaitGroup
	closed     bool
	// inFlight are the start times of the admitted requests a stop would wait
	// for (see admit); the rebalancer leaves a tenant with an old one alone.
	inFlight map[*time.Time]struct{}
	// paused refuses new requests like closed, until quiesce gives up. It is the
	// drain of one hand-over attempt: a second quiesce refuses, and so only the
	// attempt that paused the node can resume it.
	paused bool
	// work is what runs beside requests: detached mutation runs and scheduled
	// jobs. Nil has none.
	work tenantNodeWork
	// handOver makes the stop a hand-over's: see retireForHandOver.
	handOver atomic.Bool

	accountMu sync.Mutex
	account   identity.AccountID

	failureMu sync.Mutex
	failure   error
	// keyFailure is the key check's error when that check ended the node.
	keyFailure error
	// onFailure is told once when the runtime ends on its own (the registry
	// then deactivates the tenant); nil does nothing.
	onFailure func()

	// exited is closed once the node's runtime has really ended: its
	// activation loop returned and a runtime it started (if any) stopped.
	// Nil (a node never armed) counts as ended. arm sets watchExit, which
	// closes it; runtimeExited starts that wait on its first call (a failed
	// stop, a lost tenure), so a held tenant parks no goroutine on it.
	exited    chan struct{}
	watchExit func()
	exitOnce  sync.Once
	// stopLossWatch unregisters arm's watch of the lease's end.
	stopLossWatch func() bool

	// shutdown stops everything; Stop runs it once.
	shutdown func(context.Context) error
	stopOnce sync.Once
	stopErr  error
	stopDone chan struct{}
}

func (node *tenantNode) Record() tenant.Record { return node.record }

// Account is the tenant's account once a genesis activated its Node.
func (node *tenantNode) Account() (identity.AccountID, bool) {
	node.accountMu.Lock()
	defer node.accountMu.Unlock()
	return node.account, !node.account.IsZero()
}

// SecretStore holds the tenant's keys: its Node ID and its signing and
// agreement keys through the installation state.
func (node *tenantNode) SecretStore() *secrets.PostgresSecretStore { return node.resources.secretStore }

func (node *tenantNode) Installation() *enrollment.PostgresInstallationStateStore {
	return node.installation
}

// Handler is today's newNodeClientHTTPHandler built for this tenant.
func (node *tenantNode) Handler() http.Handler { return node.handler }

// Context is the tenant node's lifetime context; it carries the tenant.
func (node *tenantNode) Context() context.Context { return node.ctx }

func (node *tenantNode) changes() *changefeed.Feed { return node.resources.changes }

// Stop is the planned stop (process shutdown, or a restart while the tenure
// still holds). It retires the tenant's Node the way runNode's shutdown
// retires an installation: held delta requests answer, admitted requests
// drain, detached runs and scheduled jobs end, and only then is the runtime
// cancelled; its stores close last. The shared repository stays open. It runs
// once; later calls (StopAfterLoss included) return the same result.
func (node *tenantNode) Stop(ctx context.Context) error {
	node.stopOnce.Do(func() {
		if node.shutdown != nil {
			node.stopErr = node.shutdown(ctx)
		}
		if node.stopDone != nil {
			close(node.stopDone)
		}
		if node.stopLossWatch != nil {
			node.stopLossWatch()
		}
	})
	return node.stopErr
}

// StopAfterLoss is the stop after the tenure was lost: another process may
// start the tenant once the lease expires, so the runtime is cancelled at
// once instead of after the drain (the lease's Ended signal has normally
// cancelled it already). A send still in flight is protected by its
// operation-level fencing, not by the drain. The rest is Stop.
func (node *tenantNode) StopAfterLoss(ctx context.Context) error {
	if node.cancelRuntime != nil {
		node.cancelRuntime()
	}
	return node.Stop(ctx)
}

// runtimeExited is closed once the node's runtime has ended (see exited).
func (node *tenantNode) runtimeExited() <-chan struct{} {
	node.exitOnce.Do(func() {
		if node.watchExit != nil {
			go node.watchExit()
		}
	})
	if node.exited == nil {
		return closedSignal()
	}
	return node.exited
}

func closedSignal() <-chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

// stopped is closed once Stop has run.
func (node *tenantNode) stopped() <-chan struct{} {
	if node.stopDone == nil {
		return nil
	}
	return node.stopDone
}

// failed reports a runtime that ended on its own; the registry stops such a
// tenant and lets a later lease round start it again.
func (node *tenantNode) failed() bool {
	node.failureMu.Lock()
	defer node.failureMu.Unlock()
	return node.failure != nil
}

// setOnFailure installs the failure hook; a node that already failed calls
// it at once.
func (node *tenantNode) setOnFailure(notify func()) {
	node.failureMu.Lock()
	node.onFailure = notify
	failed := node.failure != nil
	node.failureMu.Unlock()
	if failed && notify != nil {
		notify()
	}
}

// failKey ends the node because its tenant's key check failed (err).
func (node *tenantNode) failKey(err error) {
	node.failureMu.Lock()
	if node.failure == nil {
		node.keyFailure = err
	}
	node.failureMu.Unlock()
	node.fail(err)
}

// keyDestroyed reports a node the key check ended because the tenant's key
// was destroyed.
func (node *tenantNode) keyDestroyed() bool {
	node.failureMu.Lock()
	defer node.failureMu.Unlock()
	return errors.Is(node.keyFailure, tenantkeys.ErrDestroyed)
}

func (node *tenantNode) fail(err error) {
	node.failureMu.Lock()
	first := node.failure == nil
	if first {
		node.failure = err
	}
	notify := node.onFailure
	node.failureMu.Unlock()
	if first && notify != nil {
		notify()
	}
}

// tenantNodeConfig is the process configuration as one tenant's Node sees it:
// the tenant's origin is its public client URL (the request audience) and its
// enrollment endpoint (the descriptor endpoint list). Everything else is
// cell-wide.
func tenantNodeConfig(cfg config.Config, record tenant.Record) config.Config {
	cfg.ClientPublicURL, cfg.EnrollmentEndpoint = record.Origin, record.Origin
	cfg.BootstrapVerifierFile = ""
	cfg.OperatorAdmission = false
	return cfg
}

// tenantLeaseLock adapts a tenure's lease to the runtime's process lock:
// Acquire returns the lease while it holds and never waits, and the lease's
// Release is a no-op (the registry releases the database lease after Stop).
func tenantLeaseLock(lease nodesync.ProcessLease) nodesync.ProcessLock {
	if held, ok := lease.(*tenantLease); ok {
		return tenantProcessLock{lease: held}
	}
	return heldLeaseLock{lease: lease}
}

// heldLeaseLock is tenantLeaseLock for a lease from another source: Acquire
// proves the lease still holds.
type heldLeaseLock struct{ lease nodesync.ProcessLease }

func (lock heldLeaseLock) Acquire(ctx context.Context) (nodesync.ProcessLease, error) {
	if lock.lease == nil {
		return nil, errTenantNotHeld
	}
	if err := lock.lease.Check(ctx); err != nil {
		return nil, fmt.Errorf("%w: %v", nodesync.ErrProcessLockNotHeld, err)
	}
	return unreleasedLease{lock.lease}, nil
}

// unreleasedLease keeps the runtime's deferred Release from ending a lease
// the registry owns.
type unreleasedLease struct{ nodesync.ProcessLease }

func (unreleasedLease) Release() {}

// newTenantNodeShell creates a node's lifetime and runtime contexts for
// record. The runtime context derives from context.WithoutCancel(lifetime):
// it keeps the tenant, and only the stop sequence cancels it.
func newTenantNodeShell(ctx context.Context, record tenant.Record, cfg config.Config) *tenantNode {
	lifetime, cancel := context.WithCancel(tenant.WithID(context.WithoutCancel(ctx), record.ID))
	runtimeCtx, cancelRuntime := context.WithCancel(context.WithoutCancel(lifetime))
	return &tenantNode{record: record, ctx: lifetime, cancel: cancel, runtimeCtx: runtimeCtx, cancelRuntime: cancelRuntime, cfg: cfg, stopDone: make(chan struct{})}
}

// tenantNodeStopParts are what a node's stop retires, in order.
type tenantNodeStopParts struct {
	// activationDone is closed when the activation loop returned.
	activationDone <-chan struct{}
	// stopActivation answers the activation's waiters (coordinator.Stop).
	stopActivation func()
	// runtimeStopped returns the running runtime's stop signal, if any.
	runtimeStopped func() <-chan struct{}
	// retire drains detached runs and workers, then cancels the runtime and
	// waits for it (shutdownNodeServers); false keeps the stores open.
	retire func(ctx context.Context, cancelRuntime context.CancelFunc, runtimeStopped <-chan struct{}) (bool, error)
	// backfillDone is closed once the tenant's content backfill returned
	// (it runs on the runtime context); nil means none runs.
	backfillDone <-chan struct{}
	// rebuildStopped returns the running search rebuilder's done channel
	// (it runs on the runtime context), if any.
	rebuildStopped func() <-chan struct{}
	// closeStores closes the tenant's own stores.
	closeStores func() error
}

// arm installs the stop sequence and the loss watch: when lease reports its
// tenure ended (tenantLease.AfterEnded, observed without reading Lost), the
// runtime context is cancelled at once and the node is marked failed so
// the registry takes it down. Neither the loss watch nor the exit watch
// holds a goroutine while the tenant is held.
func (node *tenantNode) arm(lease nodesync.ProcessLease, parts tenantNodeStopParts) {
	if ender, ok := lease.(endedLease); ok {
		node.stopLossWatch = ender.AfterEnded(func() {
			select {
			case <-node.stopDone:
				return
			default:
			}
			node.cancelRuntime()
			node.fail(errTenantLeaseLost)
		})
	}
	node.exited = make(chan struct{})
	node.watchExit = func() {
		defer close(node.exited)
		if parts.activationDone != nil {
			<-parts.activationDone
		}
		if parts.runtimeStopped != nil {
			if stopped := parts.runtimeStopped(); stopped != nil {
				<-stopped
			}
		}
		if parts.backfillDone != nil {
			<-parts.backfillDone
		}
		if parts.rebuildStopped != nil {
			if stopped := parts.rebuildStopped(); stopped != nil {
				<-stopped
			}
		}
	}
	node.shutdown = func(stopCtx context.Context) error {
		err := node.stopSequence(stopCtx, parts)
		if err != nil {
			// A stop that failed part-way never leaves the runtime running
			// beside a later node of the tenant.
			node.cancelRuntime()
		}
		return err
	}
}

// stopSequence is the planned stop's steps (arm); an error returns early.
func (node *tenantNode) stopSequence(stopCtx context.Context, parts tenantNodeStopParts) error {
	// The activation loop is the coordinator's only RunNext caller: let
	// an attempt in flight finish (its context ends now) before Stop
	// answers the genesis requests waiting on it. The runtime keeps
	// running: its context does not derive from the lifetime's
	// cancellation.
	node.cancel()
	if parts.activationDone != nil {
		select {
		case <-parts.activationDone:
		case <-stopCtx.Done():
			return errors.New("tenant node activation did not stop")
		}
	}
	if parts.stopActivation != nil {
		parts.stopActivation()
	}
	// Held delta requests answer now, and no new request is admitted.
	node.resources.changes.Close()
	node.requestsMu.Lock()
	node.closed = true
	node.requestsMu.Unlock()
	drained := make(chan struct{})
	go func() {
		node.requests.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-stopCtx.Done():
		return errors.New("tenant node requests did not drain")
	}
	var stopped <-chan struct{}
	if parts.runtimeStopped != nil {
		stopped = parts.runtimeStopped()
	}
	var err error
	if parts.retire != nil {
		var safe bool
		if safe, err = parts.retire(stopCtx, node.cancelRuntime, stopped); !safe {
			return err
		}
	} else {
		node.cancelRuntime()
	}
	// The backfill runs on the runtime context, now cancelled: no batch of
	// it outlives the tenure, and the stores close only after it returned.
	if parts.backfillDone != nil {
		select {
		case <-parts.backfillDone:
		case <-stopCtx.Done():
			return errors.Join(err, errors.New("tenant content backfill did not stop"))
		}
	}
	// So does the search rebuilder, even when the drain's wait for it timed
	// out: no batch of it outlives the tenure.
	if parts.rebuildStopped != nil {
		if stopped := parts.rebuildStopped(); stopped != nil {
			select {
			case <-stopped:
			case <-stopCtx.Done():
				return errors.Join(err, errors.New("tenant search rebuild did not stop"))
			}
		}
	}
	if parts.closeStores != nil {
		err = errors.Join(err, parts.closeStores())
	}
	return err
}

// noTenantRestoreGate is a tenant node's restore gate: multi mode has no
// installation restore, so activation passes straight to client auth.
type noTenantRestoreGate struct{}

func (noTenantRestoreGate) Ready(context.Context) error { return nil }

// newTenantNode builds record's Node for one lease tenure and starts its
// activation loop: it binds the stored bootstrap verifier (retrying until one
// is readable), serves the bootstrap routes, and starts client auth and the
// runtime once the tenant has a genesis. Every context it hands out carries
// tenant.WithID(record.ID).
//
// Stale probe cleanup (the S3 adapter's reconcileStaleProbeEntries) is not
// per tenant: it cleans only the adapter's random non-content probe objects,
// which every tenant's store may delete, so running it from each tenant's
// reconcile is harmless.
func newTenantNode(ctx context.Context, dependencies tenantNodeDependencies) (*tenantNode, error) {
	process, record := dependencies.Process, dependencies.Record
	if ctx == nil || process == nil || process.repository == nil || record.ID.IsZero() || record.Origin == "" || dependencies.Lease == nil {
		return nil, errors.New("tenant node dependencies are unavailable")
	}
	stores, bootstrap := dependencies.SecretStore, dependencies.Bootstrap
	if stores == nil {
		stores = process.secretStores
	}
	if bootstrap == nil {
		bootstrap = process.bootstrap
	}
	if stores == nil || bootstrap == nil {
		return nil, errors.New("tenant node dependencies are unavailable")
	}
	node := newTenantNodeShell(ctx, record, tenantNodeConfig(process.cfg, record))
	lifetime, cancel := node.ctx, node.cancel
	secretStore, err := stores(lifetime, record.ID)
	if err != nil || secretStore == nil {
		cancel()
		if err == nil {
			err = errors.New("tenant secret store is unavailable")
		}
		return nil, err
	}
	// The store lives as long as this activation: its link gate goes with it.
	context.AfterFunc(lifetime, func() { forgetCentralLinkGate(secretStore) })
	installationStore, err := enrollment.NewPostgresInstallationStateStore(secretStore)
	if err != nil {
		secretStore.Close()
		cancel()
		return nil, err
	}
	node.installation = installationStore
	assembled, err := assembleNodeInstallation(nodeInstallationDependencies{
		Config: node.cfg, Repository: process.repository, SecretStore: secretStore,
		Tenant: record.ID, ProcessLock: tenantLeaseLock(dependencies.Lease), Wakes: dependencies.Wakes,
		SharedIngest: true, Hosted: processHostedStatus(process, record.ID), CancelEraseSchedule: processCancelEraseSchedule(process, record.ID),
		TenantLimits: newTenantLimitsCache(process.repository.TenantLimits, record.ID).Limits,
	})
	if err != nil {
		secretStore.Close()
		cancel()
		return nil, err
	}
	node.resources = nodeResources{
		repository: process.repository, secretStore: secretStore, attachments: assembled.attachments,
		runtime: assembled.runtime, clientAPI: assembled.api, notifications: assembled.notifications, changes: assembled.changes,
		wakes: dependencies.Wakes,
	}
	activation := &deferredActivation{bootstrap: bootstrap, record: record, origin: record.Origin}
	coordinator := newActivationCoordinatorWithRetry(tenantNodeActivationRetry)
	clientAuth := &deferredClientAuth{}
	deferredAPI := newDeferredNodeClientAPI()
	baseAdmission := newStartupReadiness()
	startup := newStartupReadiness()
	startup.Set(unavailableCheck{"node activation is pending"})
	runtimeCtx := node.runtimeCtx
	restart := newProcessRestartSignal()
	ready := withTenantReadiness(record.ID, aggregateReadiness(
		labeledReadiness{name: "startup", check: startup},
		labeledReadiness{name: "client-auth", check: clientAuth},
	))
	handler := newNodeClientHTTPHandler(nodeClientHTTPDependencies{
		Ready: ready, AdmissionReady: withTenantReadiness(record.ID, baseAdmission.Ready), API: deferredAPI, Auth: clientAuth,
		NodeBootstrap: publishingNodeBootstrap{NodeBootstrap: activation, publish: coordinator.EnsurePublished},
		// A tenant's Node is the managed tier's.
		Hosted: true,
	})
	node.handler = node.admit(handler)
	node.work = assembled.api

	var runtimeMu sync.Mutex
	var runtimeStopped, runtimeSettled <-chan struct{}
	initializeActive := func(attemptCtx context.Context) (activatedNodeStart, error) {
		started, err := initializeActivatedNode(attemptCtx, activatedNodeDependencies{
			Resources: node.resources, Config: node.cfg,
			RestoreGate:   func(context.Context, nodeResources) restoreReadiness { return noTenantRestoreGate{} },
			ConfigureAuth: true, ClientAuth: clientAuth, DeferredAPI: deferredAPI, BaseAdmission: baseAdmission,
			Startup: startup, RuntimeCtx: runtimeCtx, PrepareClientAuth: prepareClientAuth, RestartRequired: restart,
			RuntimeStopped: node.runtimeStopped,
		})
		if err == nil {
			node.refreshAccount(attemptCtx)
		}
		return started, err
	}
	// The tenant's content backfill runs for the whole tenure, beside the
	// activation and the runtime, on the runtime context: the planned stop
	// cancels it after requests drained, the loss path at once. It is not
	// node.resources.contentBackfill, so the runtime's stop signal
	// (started.runtimeStopped, which runtimeStopped below reports) stays the
	// runtime's own and a runtime exit is seen while the backfill still runs.
	// The conversation key backfill runs the same way, beside it.
	backfillDone := allDone(startTenantContentBackfill(node.runtimeCtx, process.repository),
		startTenantConversationKeyBackfill(node.runtimeCtx, process.repository))
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		node.runActivation(activation, coordinator, initializeActive, func(started activatedNodeStart) {
			runtimeMu.Lock()
			runtimeStopped = started.runtimeStopped
			runtimeMu.Unlock()
		})
	}()

	node.arm(dependencies.Lease, tenantNodeStopParts{
		activationDone: loopDone,
		stopActivation: func() { coordinator.Stop(context.Canceled) },
		// The runtime has stopped once its Run returned and it settled: a
		// shutdown that timed out returns from Run while workers still run,
		// and until they end no stop may succeed, so no lease is released
		// under them (see nodesync.Runtime.Settled). Built on first use, at
		// stop time, so a held tenant parks no goroutine for it.
		runtimeStopped: func() <-chan struct{} {
			runtimeMu.Lock()
			defer runtimeMu.Unlock()
			if runtimeStopped == nil {
				return nil
			}
			if runtimeSettled == nil {
				runtimeSettled = afterRuntimeSettled(runtimeStopped, node.resources.runtime)
			}
			return runtimeSettled
		},
		retire: func(stopCtx context.Context, cancelRuntime context.CancelFunc, stopped <-chan struct{}) (bool, error) {
			return retireForHandOver(stopCtx, node.handOver.Load(), node.resources.clientAPI, func(ctx context.Context) (bool, error) {
				return shutdownNodeServers(ctx, baseAdmission, nil, node.resources.attachments, cancelRuntime, stopped, node.resources.clientAPI)
			})
		},
		backfillDone:   backfillDone,
		rebuildStopped: assembled.platform.searchRebuildStopped,
		closeStores: func() error {
			// The shared repository stays open for the process's other tenants.
			closing := node.resources
			closing.repository = nil
			return closing.Close()
		},
	})
	return node, nil
}

// runActivation is the tenant's half of runNode's main loop: it configures
// activation (retrying while the verifier or installation state is not
// readable), then runs each activation attempt the coordinator schedules,
// serially, until one is published or the node stops. A published
// coordinator schedules nothing more, so the loop then returns instead of
// parking a goroutine for the tenure.
func (node *tenantNode) runActivation(activation *deferredActivation, coordinator *activationCoordinator, initialize func(context.Context) (activatedNodeStart, error), published func(activatedNodeStart)) {
	failures := 0
	for {
		alreadyActive, err := activation.Configure(node.ctx, node.resources, node.cfg)
		if err == nil {
			if alreadyActive {
				node.refreshAccount(node.ctx)
				coordinator.Schedule()
			}
			break
		}
		failures++
		slog.Warn("tenant node activation is not configured; retrying", "attempt", failures)
		select {
		case <-node.ctx.Done():
			return
		case <-time.After(tenantNodeActivationRetry.delay(failures)):
		}
	}
	for {
		select {
		case <-node.ctx.Done():
			return
		case <-coordinator.Work():
			if started, ok := coordinator.RunNext(node.ctx, initialize); ok {
				published(started)
				return
			}
		}
	}
}

// The production runtime reports when it has settled.
var _ interface{ Settled() <-chan struct{} } = (*nodesync.Runtime)(nil)

// afterRuntimeSettled is closed once stopped is and runtime (when it reports
// it) has settled: nothing it started still runs.
func afterRuntimeSettled(stopped <-chan struct{}, runtime any) <-chan struct{} {
	settler, ok := runtime.(interface{ Settled() <-chan struct{} })
	if !ok {
		return stopped
	}
	done := make(chan struct{})
	go func() {
		<-stopped
		<-settler.Settled()
		close(done)
	}()
	return done
}

// runtimeStopped marks the node failed when its runtime ends while the node
// still runs (a lost lease, or a runtime failure). The runtime's own
// goroutine calls it (activatedNodeDependencies.RuntimeStopped).
func (node *tenantNode) runtimeStopped() {
	if node.ctx.Err() == nil {
		node.fail(errors.New("tenant runtime stopped"))
	}
}

// refreshAccount records the tenant's account once its installation state
// is active.
func (node *tenantNode) refreshAccount(ctx context.Context) {
	if node.installation == nil {
		return
	}
	state, err := node.installation.Load(tenant.WithID(ctx, node.record.ID))
	if err != nil || state.Active == nil {
		return
	}
	node.accountMu.Lock()
	node.account = state.Active.AccountID
	node.accountMu.Unlock()
}

// admit counts each request so Stop can wait for it, puts the tenant in its
// context, and answers an empty 503 once the node is stopping.
func (node *tenantNode) admit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		node.requestsMu.Lock()
		if node.closed || node.paused {
			node.requestsMu.Unlock()
			writeTenantUnavailable(writer)
			return
		}
		node.requests.Add(1)
		// A held delta request answers at once when the stop closes the
		// change feed, so it never delays a hand-over; any other can.
		var inFlight *time.Time
		if path := request.URL.Path; path != "/v1/deltas" && path != "/v1/mail/deltas" {
			started := time.Now()
			inFlight = &started
			if node.inFlight == nil {
				node.inFlight = map[*time.Time]struct{}{}
			}
			node.inFlight[inFlight] = struct{}{}
		}
		node.requestsMu.Unlock()
		defer node.requests.Done()
		if inFlight != nil {
			defer func() {
				node.requestsMu.Lock()
				delete(node.inFlight, inFlight)
				node.requestsMu.Unlock()
			}()
		}
		next.ServeHTTP(writer, request.WithContext(tenant.WithID(request.Context(), node.record.ID)))
	})
}

// tenantNodeWork is nodeClientAPI's half of a hand-over's reversible drain.
type tenantNodeWork interface {
	PauseWork()
	ResumeWork()
	WorkInFlight() int
}

// errTenantHandOverAborted: the tenant still had work when the hand-over's drain
// bound ended. Nothing was stopped, and the tenant serves on.
var errTenantHandOverAborted = errors.New("tenant hand-over gave up: work did not drain in time")

// tenantQuiescePoll is how often quiesce looks for the work to have ended.
const tenantQuiescePoll = 25 * time.Millisecond

// quiesce is a hand-over's drain, before anything irreversible. It refuses new
// requests, detached runs and job claims, and waits until ctx ends for the ones
// in flight, except a held delta request, which the stop answers at once. If they
// do not end, it undoes all of it: the runtime never noticed, and a send under
// way finishes as if nothing happened. An optional rebalance must never turn a
// send into "may have been sent", which is what a cut drain does, so a stop only
// follows once nothing can be cut. The refused requests get the usual 503 with
// Retry-After, for at most ctx's bound.
func (node *tenantNode) quiesce(ctx context.Context) error {
	node.requestsMu.Lock()
	if node.closed || node.paused {
		node.requestsMu.Unlock()
		return errTenantNotHandedOver
	}
	node.paused = true
	node.requestsMu.Unlock()
	if node.work != nil {
		node.work.PauseWork()
	}
	poll := time.NewTicker(tenantQuiescePoll)
	defer poll.Stop()
	for {
		_, requests := node.oldestRequest()
		if !requests && (node.work == nil || node.work.WorkInFlight() == 0) {
			return nil
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			node.resume()
			return errTenantHandOverAborted
		}
	}
}

// resume undoes quiesce.
func (node *tenantNode) resume() {
	if node.work != nil {
		node.work.ResumeWork()
	}
	node.requestsMu.Lock()
	node.paused = false
	node.requestsMu.Unlock()
}

// stopForHandOver is Stop after quiesce: a drain that still fails is a failed
// stop (retireForHandOver).
func (node *tenantNode) stopForHandOver(ctx context.Context) error {
	node.handOver.Store(true)
	return node.Stop(ctx)
}

// retireForHandOver runs a stop's retire. shutdownNodeServers logs a failed drain
// and goes on, which suits a process that exits anyway. A hand-over then releases
// the lease to another process, so its drain must have succeeded: a detached run
// may still be alive otherwise, however the runtime fared. quiesce saw no runs, jobs
// or calendar work and its gates are still closed, so none of those can fail this.
// What it did not wait for can: the search rebuilder, which this drain also stops
// and which a stuck batch can outlast. The stop then failed, after the full drain
// bound, the tenure is kept, and the runtime is cancelled by the failed stop: a
// rebuild batch is repeated, not lost, and no send can be in flight.
func retireForHandOver(ctx context.Context, handOver bool, drainer runDrainer, retire func(context.Context) (bool, error)) (bool, error) {
	if handOver && drainer != nil {
		if err := drainer.DrainRunsBeforeRuntimeStop(ctx); err != nil {
			return false, fmt.Errorf("tenant hand-over drain: %w", err)
		}
	}
	return retire(ctx)
}

// oldestRequest is when the oldest request that a stop would wait for began;
// false when there is none.
func (node *tenantNode) oldestRequest() (time.Time, bool) {
	node.requestsMu.Lock()
	defer node.requestsMu.Unlock()
	var oldest time.Time
	for started := range node.inFlight {
		if oldest.IsZero() || started.Before(oldest) {
			oldest = *started
		}
	}
	return oldest, !oldest.IsZero()
}

// withTenantReadiness runs check in id's context.
func withTenantReadiness(id tenant.ID, check func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		return check(tenant.WithID(ctx, id))
	}
}
