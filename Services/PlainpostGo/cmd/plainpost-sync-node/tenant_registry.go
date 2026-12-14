package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/httpserver"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// cellHopHeader marks a request one process of the cell proxied to the
// tenant's holder. A process that does not run the tenant answers such a
// request itself (empty 503) instead of proxying it again. It is honoured
// only on the cell listener (cellHandler), and on the client listener only
// while no cell listener is configured (clientCellHeaders).
const cellHopHeader = "Plainpost-Cell-Hop"

// tenantHolderCacheTTL is how long a HolderOf answer is reused for a tenant.
const tenantHolderCacheTTL = time.Second

// tenantHolderCacheMax caps the cached holder answers, like the directory's
// miss cache: past it expired entries are swept, and while it is still full
// a new answer is not cached.
const tenantHolderCacheMax = 4096

// tenantActivationBackoffMax caps the wait before retrying a tenant whose
// node could not be built; the wait starts at tenantRestartDelay and
// doubles per consecutive failure.
const tenantActivationBackoffMax = 2 * time.Minute

// tenantStopBound bounds one tenant node's stop when the registry stops it
// for the leaser (the leaser's stopTenant hook does not bound itself).
const tenantStopBound = nodeShutdownTimeout

var errTenantRegistryClosed = errors.New("tenant registry is closed")

type tenantRegistryConfig struct {
	Process   *nodeProcess
	Directory tenant.Directory
	// HolderOf returns the cell address of the tenant's live lease holder
	// (Repository.TenantRuntimeHolder). Its answers are cached per tenant
	// for tenantHolderCacheTTL; errors are not.
	HolderOf func(ctx context.Context, id tenant.ID) (address string, found bool, err error)
	// Release ends the stopped node's own tenure, lease, in the database
	// (Repository.ReleaseTenantRuntime for the process's holder at that
	// tenure's fence), never a later tenure of the same tenant.
	Release func(ctx context.Context, id tenant.ID, lease nodesync.ProcessLease) error
	// ReleaseStopped ends many stopped tenures at once (tenantLeaser.Release,
	// one batched statement): stopAll hands it the tenures of the tenants it
	// stopped, as they stop. Nil: stopAll releases each tenure with Release.
	ReleaseStopped func(ctx context.Context, claims []nodepostgres.TenantRuntimeClaim) error
	// LeaseOf returns the leaser's current tenure of the tenant
	// (tenantLeaser.Lease). The registry never reads its Lost channel: the
	// tenant's runtime is that channel's only consumer.
	LeaseOf func(id tenant.ID) (nodesync.ProcessLease, bool)
	// NewNode builds a tenant node (newTenantNode).
	NewNode func(ctx context.Context, dependencies tenantNodeDependencies) (*tenantNode, error)
	// Self is this process's own cell address; the holder lookup never
	// proxies to it.
	Self string
	// Transport carries proxied requests (newCellTransport when the cell
	// listener is configured); nil is http.DefaultTransport.
	Transport http.RoundTripper
	// Now is the registry's clock for restart and activation back-off and
	// the holder cache; nil is time.Now.
	Now func() time.Time
	// StopBound bounds the leaser's stop hook; zero is tenantStopBound.
	StopBound time.Duration
	// Shed and Unshed (tenantLeaser.Shed/Unshed) make the leaser give a
	// tenant up, and take it back; nil does nothing.
	Shed, Unshed func(id tenant.ID)
	// Forfeit (tenantLeaser.Forfeit) ends a handed-over tenure in the
	// leaser; finishDeactivate calls it for stopHandOver before the tenant
	// stops counting as stopping. released says the release succeeded. With
	// Forfeit nil, handOver refuses: no tenant may be handed over.
	Forfeit func(id tenant.ID, lease nodesync.ProcessLease, released bool)
	// HandOverDrainBound bounds a hand-over's reversible drain; zero is
	// tenantHandOverDrainBound.
	HandOverDrainBound time.Duration
	// Want (tenantLeaser.Want) asks for an early lease round that claims
	// the tenant: route calls it when a device asked for a tenant no process
	// holds. Nil does nothing.
	Want func(id tenant.ID)
	// WedgeAfter is how long a node whose stop failed may take to end its
	// runtime before its tenant is shed; zero is tenantWedgeAfter.
	WedgeAfter time.Duration
	// Forget wipes the tenant's cached data key (tenantkeys.Provider.Forget).
	// finishDeactivate calls it after a lost or planned stop, and after a
	// key check found the key destroyed; never after another restart, so a
	// runtime restart during an OpenBao outage still finds its cached key.
	// Activate calls it when building the node failed (except with the key
	// unavailable; the failure backs the next attempt off, so this happens
	// once per attempt, not once per round), and reconcile when a tenant
	// whose key was kept leaves the held set with no local node. Nil does
	// nothing.
	Forget func(id tenant.ID)
	// KeyCheck asks for the tenant's data key (tenantkeys.Provider.DataKey).
	// reconcileOnce runs it for every local tenant after each round, off the
	// round, a few at a time and each bounded by tenantKeyCheckBound; a node whose key is
	// unavailable, destroyed, not provisioned or corrupt restarts on its
	// tenure (and waits for its key there). Nil checks nothing.
	KeyCheck func(ctx context.Context, id tenant.ID) error
	// ExpiryOf returns when the tenant's lease ends in the database
	// (tenantLeaser.Expiry). The overrun guard fires tenantOverrunGuard
	// before it; nil arms no guard.
	ExpiryOf func(id tenant.ID) (time.Time, bool)
	// Overrun stops the process when a tenant runtime outlived its lease;
	// nil: exitProcess(tenantOverrunExitCode).
	Overrun func()
	// AfterFunc schedules the overrun guard and returns its Stop; nil is
	// time.AfterFunc. Tests set a manual clock.
	AfterFunc func(time.Duration, func()) func() bool
	// Activations bounds the activations that run at once; zero is
	// tenantActivationConcurrency.
	Activations int
	// Activated (tenantLeaser.Activated) is called after a reconcile that
	// activated tenants, successful or not: the backlog shrank, so a lease
	// round that held back for it may claim again. Nil does nothing.
	Activated func()
}

// tenantActivationConcurrency bounds the tenant activations a process runs at
// once. Each unwraps the tenant's data key (one OpenBao Transit call on a cold
// cache) and opens its stores (a few PostgreSQL round trips), and its runtime
// then starts a sync pass of every mailbox. Serial, this paced a restart; at 8
// the key service and the pool (16 connections by default) see a bounded burst,
// and the lease round claims no faster than activation keeps up (see
// tenantLeaser.backlog).
const tenantActivationConcurrency = 8

// tenantOverrunGuard: the watchdog fires this long before Expiry.
const tenantOverrunGuard = time.Second

// tenantOverrunExitCode is the process's exit status when a tenant runtime
// outlived its lease (EX_SOFTWARE); the supervisor restarts the process.
const tenantOverrunExitCode = 70

// exitProcess ends the process; tests never reach it (they set Overrun).
var exitProcess = os.Exit

// tenantKeyCheckBound bounds one tenant's key check.
const tenantKeyCheckBound = 5 * time.Second

// tenantWedgeAfter: a runtime still running this long after its node's stop
// failed is wedged, and the process sheds the tenant so its lease lapses and
// another process takes it over.
const tenantWedgeAfter = 30 * time.Second

// failedStop is one tenant's failed stop: the tenure it belonged to and the
// error. It stays until that node's runtime has really ended.
type failedStop struct {
	lease nodesync.ProcessLease
	err   error
}

// tenantStop is one tenant node's stop in progress.
type tenantStop struct {
	done chan struct{}
	err  error
}

// tenantRegistry runs this process's tenant nodes (multi mode). The leaser
// hands it each round's held set (apply); a reconcile loop then starts a
// node for each newly held tenant, with that round's tenure, and stops the
// nodes whose tenure ended or whose runtime failed. It routes each client
// request by Host: to the local tenant node, or once to the holder's
// process.
type tenantRegistry struct {
	cfg     tenantRegistryConfig
	handler http.Handler
	kick    chan struct{}

	mu         sync.Mutex
	nodes      map[tenant.ID]*tenantNode
	leases     map[tenant.ID]nodesync.ProcessLease
	wakes      map[tenant.ID]*duework.Wakes
	activating map[tenant.ID]bool
	// activatingSince is when each activation in progress began; one that
	// outlasts tenantReceiverActivationLimit says this process cannot
	// activate now (canReceive).
	activatingSince map[tenant.ID]time.Time
	// lastActivationTrouble is the last failed activation or key check.
	lastActivationTrouble time.Time
	stopping              map[tenant.ID]*tenantStop
	held                  map[tenant.ID]bool
	applied               bool
	closed                bool
	// failedStops remembers tenants whose last stop failed: the leaser's
	// stop hook reports them (so their lease lapses instead of being
	// released), and they are not started again until the failed node's
	// runtime has ended (the entry is then cleared and the tenant restarts on
	// its tenure). A runtime that does not end within WedgeAfter gets its
	// tenant shed.
	failedStops map[tenant.ID]*failedStop
	// restarts and restartAt pace restarts of a tenant whose runtime failed
	// while its tenure still holds; startedAt resets the pace after a
	// healthy run.
	restarts  map[tenant.ID]int
	restartAt map[tenant.ID]time.Time
	startedAt map[tenant.ID]time.Time
	// keyChecking marks the tenants whose key check is still running; a
	// round starts no second one.
	keyChecking map[tenant.ID]bool
	// keyKept marks the tenants whose data key may still be cached with no
	// local node: an activation that failed with the key unavailable, or a
	// stop to restart on the tenure. Reconcile forgets the key once such a
	// tenant leaves the held set with no node running, activating or
	// stopping.
	keyKept map[tenant.ID]bool
	// activationFailures counts a held tenant's consecutive failed
	// activations; each sets restartAt (exponential, up to
	// tenantActivationBackoffMax). A success clears it.
	activationFailures map[tenant.ID]int

	// overrunOnce stops the process at most once, however many guards fire.
	overrunOnce sync.Once

	holdersMu sync.Mutex
	holders   map[tenant.ID]holderEntry
}

// holderEntry is one cached HolderOf answer.
type holderEntry struct {
	address string
	found   bool
	expires time.Time
}

// tenantStopReason selects how a node stops and whether its tenure is
// released.
type tenantStopReason int

const (
	// stopPlanned: process shutdown or an explicit Deactivate. The node
	// drains before its runtime stops; its tenure is then released so
	// another process can take the tenant at once.
	stopPlanned tenantStopReason = iota
	// stopRestart: the runtime failed while the tenure still holds. The node
	// stops gracefully and a new one starts on the same tenure; the lease
	// is NOT released (the leaser keeps renewing it), so no other process
	// can claim the tenant meanwhile.
	stopRestart
	// stopLost: the tenure ended. The runtime is cancelled at once
	// (StopAfterLoss); the release is skipped whenever the leaser holds the
	// same tenure again (it re-adopted the fence after a missed deadline).
	stopLost
	// stopHandOver: the process gives the tenant to another (rebalancing).
	// It is stopPlanned (drain, then release), and then the tenure is
	// forfeited in the leaser (Forfeit) before the tenant stops counting as
	// stopping, whether or not the release succeeded. A failed stop releases
	// and forfeits nothing: the runtime may still run, so the tenure stays
	// renewed and the failed-stop path takes over, as for any planned stop.
	stopHandOver
	// stopShutdown: the planned stop of process shutdown (stopAll, and the
	// leaser's stop hook). The node drains and stops as for stopPlanned, but
	// finishDeactivate releases nothing: the caller releases the tenures of
	// the tenants that stopped, in batches. A failed stop is a failed stop; a
	// release that fails after a stop that succeeded is not.
	stopShutdown
)

// tenantRestartDelay is the first wait before restarting a failed tenant on
// its tenure; it doubles per consecutive failure up to tenantRestartMaxDelay.
var (
	tenantRestartDelay    = time.Second
	tenantRestartMaxDelay = time.Minute
)

func newTenantRegistry(cfg tenantRegistryConfig) *tenantRegistry {
	if cfg.StopBound <= 0 {
		cfg.StopBound = tenantStopBound
	}
	if cfg.HandOverDrainBound <= 0 {
		cfg.HandOverDrainBound = tenantHandOverDrainBound
	}
	if cfg.WedgeAfter <= 0 {
		cfg.WedgeAfter = tenantWedgeAfter
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Activations <= 0 {
		cfg.Activations = tenantActivationConcurrency
	}
	registry := &tenantRegistry{
		cfg: cfg, kick: make(chan struct{}, 1),
		nodes: map[tenant.ID]*tenantNode{}, leases: map[tenant.ID]nodesync.ProcessLease{}, wakes: map[tenant.ID]*duework.Wakes{},
		activating: map[tenant.ID]bool{}, activatingSince: map[tenant.ID]time.Time{}, stopping: map[tenant.ID]*tenantStop{}, held: map[tenant.ID]bool{},
		failedStops: map[tenant.ID]*failedStop{}, restarts: map[tenant.ID]int{}, restartAt: map[tenant.ID]time.Time{}, startedAt: map[tenant.ID]time.Time{},
		keyChecking: map[tenant.ID]bool{}, keyKept: map[tenant.ID]bool{}, activationFailures: map[tenant.ID]int{},
		holders: map[tenant.ID]holderEntry{},
	}
	registry.handler = tenant.Middleware(cfg.Directory, http.HandlerFunc(registry.route))
	return registry
}

// Local returns the tenant node this process runs for id.
func (registry *tenantRegistry) Local(id tenant.ID) (*tenantNode, bool) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	node, local := registry.nodes[id]
	return node, local
}

// Activate builds and registers record's node for the tenure lease. It
// creates the tenant's wake channels (duework.Wakes), which the node's
// workers wait on and the due-work dispatcher wakes.
func (registry *tenantRegistry) Activate(ctx context.Context, record tenant.Record, lease nodesync.ProcessLease) (*tenantNode, error) {
	id := record.ID
	if ctx == nil || id.IsZero() || lease == nil || registry.cfg.NewNode == nil {
		return nil, errors.New("tenant node activation is unavailable")
	}
	registry.mu.Lock()
	if registry.closed {
		registry.mu.Unlock()
		return nil, errTenantRegistryClosed
	}
	if _, local := registry.nodes[id]; local || registry.activating[id] || registry.stopping[id] != nil {
		registry.mu.Unlock()
		return nil, errors.New("tenant node is already running")
	}
	registry.activating[id] = true
	registry.activatingSince[id] = registry.cfg.Now()
	registry.mu.Unlock()
	wake := duework.NewWakes()
	node, err := registry.cfg.NewNode(ctx, tenantNodeDependencies{Process: registry.cfg.Process, Record: record, Lease: lease, Wakes: wake})
	registry.mu.Lock()
	delete(registry.activating, id)
	delete(registry.activatingSince, id)
	if err == nil && (node == nil || registry.closed) {
		registry.mu.Unlock()
		if node != nil {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registry.cfg.StopBound)
			_ = node.Stop(stopCtx)
			cancel()
			if registry.cfg.Forget != nil {
				registry.cfg.Forget(id)
			}
		}
		return nil, errTenantRegistryClosed
	}
	if err != nil {
		// The secret store factory may have cached the key before the
		// assembly failed. An unavailable failure keeps it, so the retry
		// during an outage still finds it, until the tenant leaves the held
		// set; any other failure forgets it now.
		keep := errors.Is(err, tenantkeys.ErrUnavailable)
		if keep {
			registry.keyKept[id] = true
		}
		// The next attempt waits, like a failed runtime's restart, so a
		// persistent failure does not rebuild (and unwrap the key) every
		// round.
		registry.activationFailures[id]++
		registry.lastActivationTrouble = registry.cfg.Now()
		retryIn := backoffDelay(registry.activationFailures[id], tenantActivationBackoffMax)
		registry.restartAt[id] = registry.cfg.Now().Add(retryIn)
		registry.mu.Unlock()
		if !keep && registry.cfg.Forget != nil {
			registry.cfg.Forget(id)
		}
		time.AfterFunc(retryIn, registry.kickReconcile)
		return nil, err
	}
	delete(registry.activationFailures, id)
	delete(registry.keyKept, id)
	registry.nodes[id], registry.leases[id], registry.wakes[id] = node, lease, wake
	delete(registry.failedStops, id)
	registry.startedAt[id] = registry.cfg.Now()
	registry.mu.Unlock()
	node.setOnFailure(registry.kickReconcile)
	// From now on, however the node stops (a loss, a drain still running
	// when the lease ends, a failed stop, a shed tenant), a runtime alive at
	// Expiry − tenantOverrunGuard stops the process.
	registry.guardOverrun(id, node, lease)
	return node, nil
}

// Deactivate is a planned stop of id's node (the process is shutting down,
// or the tenant must restart while its tenure still holds): it unregisters
// the node (no request or wake reaches it any more), stops it gracefully
// (admitted requests and detached runs drain before the runtime stops), then
// releases that node's own tenure. A failed stop keeps the lease, which
// lapses at its expiry. A stop already in progress is awaited.
//
// A tenant with no local node whose last stop failed reports that failure,
// so the leaser lets its lease lapse instead of releasing it.
func (registry *tenantRegistry) Deactivate(ctx context.Context, id tenant.ID) error {
	return registry.deactivate(ctx, id, stopPlanned)
}

func (registry *tenantRegistry) deactivate(ctx context.Context, id tenant.ID, reason tenantStopReason) error {
	node, lease, stop, waiting := registry.beginDeactivate(id)
	if waiting {
		select {
		case <-stop.done:
			return stop.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if node == nil {
		registry.mu.Lock()
		defer registry.mu.Unlock()
		if failed := registry.failedStops[id]; failed != nil {
			return failed.err
		}
		return nil
	}
	return registry.finishDeactivate(ctx, id, node, lease, stop, reason)
}

// beginDeactivate removes id's node from routing and the dispatcher. It
// returns the stop to wait for when one is already in progress.
func (registry *tenantRegistry) beginDeactivate(id tenant.ID) (*tenantNode, nodesync.ProcessLease, *tenantStop, bool) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	node, local := registry.nodes[id]
	if !local {
		if stop := registry.stopping[id]; stop != nil {
			return nil, nil, stop, true
		}
		return nil, nil, nil, false
	}
	lease := registry.leases[id]
	delete(registry.nodes, id)
	delete(registry.leases, id)
	// The wake channel is dropped, never closed: the worker ends through
	// its context when the node stops.
	delete(registry.wakes, id)
	stop := &tenantStop{done: make(chan struct{})}
	registry.stopping[id] = stop
	return node, lease, stop, false
}

func (registry *tenantRegistry) finishDeactivate(ctx context.Context, id tenant.ID, node *tenantNode, lease nodesync.ProcessLease, stop *tenantStop, reason tenantStopReason) error {
	var err error
	// The overrun guard Activate armed covers this stop however long it
	// takes.
	if reason == stopLost {
		err = node.StopAfterLoss(ctx)
	} else if reason == stopHandOver {
		err = node.stopForHandOver(ctx)
	} else {
		err = node.Stop(ctx)
	}
	release := reason == stopPlanned || reason == stopHandOver || (reason == stopLost && !registry.holdsTenure(id, lease))
	stopped := err == nil
	if err == nil && release && registry.cfg.Release != nil && lease != nil {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tenantLeaseReleaseBound)
		err = registry.cfg.Release(releaseCtx, id, lease)
		cancel()
	}
	if reason == stopHandOver && stopped && registry.cfg.Forfeit != nil && lease != nil {
		// The runtime has stopped. Forfeit even when the release failed: the
		// release may have committed before its error, so the tenure may
		// already be free for another process, and restarting a runtime on
		// it here could overlap the next holder. A release that really
		// failed leaves the lease to lapse at its expiry instead, which the
		// hold (excluded from every round) guarantees. Forfeit runs while
		// the tenant is still stopping, so no reconcile can start it on the
		// old tenure first (see tenantLeaser.Forfeit).
		registry.cfg.Forfeit(id, lease, err == nil)
		if err != nil {
			slog.Warn("tenant hand-over release failed; its lease lapses at its expiry", "error_class", classifyStartupError(err))
			err = nil
		}
	}
	if err != nil {
		slog.Warn("tenant node stop failed; it is not restarted on this tenure, whose lease lapses unless renewed", "error_class", classifyStartupError(err))
	}
	// The node's stores are closed: wipe the cached key too, unless the
	// tenant restarts on its tenure with a key that is still valid.
	forget := reason != stopRestart || node.keyDestroyed()
	if registry.cfg.Forget != nil && forget {
		registry.cfg.Forget(id)
	}
	var restartIn time.Duration
	registry.mu.Lock()
	if forget {
		delete(registry.keyKept, id)
	} else {
		registry.keyKept[id] = true
	}
	stop.err = err
	delete(registry.stopping, id)
	var failed *failedStop
	if err != nil {
		failed = &failedStop{lease: lease, err: err}
		registry.failedStops[id] = failed
	}
	if reason == stopRestart {
		// A node that ran longer than the longest backoff was healthy: its
		// failure starts the pace over.
		if started, ok := registry.startedAt[id]; ok && registry.cfg.Now().Sub(started) > tenantRestartMaxDelay {
			registry.restarts[id] = 0
		}
		registry.restarts[id]++
		restartIn = backoffDelay(registry.restarts[id], tenantRestartMaxDelay)
		registry.restartAt[id] = registry.cfg.Now().Add(restartIn)
	} else {
		delete(registry.restarts, id)
		delete(registry.restartAt, id)
	}
	registry.mu.Unlock()
	close(stop.done)
	if failed != nil {
		go registry.awaitFailedStop(id, node, failed)
	}
	registry.kickReconcile()
	if restartIn > 0 {
		time.AfterFunc(restartIn, registry.kickReconcile)
	}
	return err
}

// backoffDelay is the wait before attempt failures+1: tenantRestartDelay,
// doubling per consecutive failure, capped at limit.
func backoffDelay(failures int, limit time.Duration) time.Duration {
	return min(tenantRestartDelay<<min(max(failures-1, 0), 16), limit)
}

// awaitFailedStop waits for the runtime of a node whose stop failed (the
// failed stop already cancelled it), then clears the failure so reconcile
// restarts the tenant on its tenure. A runtime still running after
// WedgeAfter is wedged: the tenant is shed, so its lease lapses at expiry
// and another process can take it over, and taken back once the runtime
// finally ends. The shed round ends the lease, which arms the overrun guard
// Activate set up for the node: the process stops before that expiry if the
// runtime is still alive.
func (registry *tenantRegistry) awaitFailedStop(id tenant.ID, node *tenantNode, failed *failedStop) {
	exited := node.runtimeExited()
	wedged := time.NewTimer(registry.cfg.WedgeAfter)
	defer wedged.Stop()
	shed := false
	select {
	case <-exited:
	case <-wedged.C:
		shed = true
		slog.Warn("tenant runtime did not stop; the tenant is shed so its lease lapses")
		if registry.cfg.Shed != nil {
			registry.cfg.Shed(id)
		}
		<-exited
	}
	registry.mu.Lock()
	if registry.failedStops[id] == failed {
		delete(registry.failedStops, id)
	}
	registry.mu.Unlock()
	if shed && registry.cfg.Unshed != nil {
		registry.cfg.Unshed(id)
	}
	registry.kickReconcile()
}

// guardOverrun arms the overrun watchdog for node (Activate, for every
// node, before any stop can begin): once lease reports its tenure ended
// while the node's runtime has not exited, a timer fires at
// ExpiryOf(id) − tenantOverrunGuard. A runtime still alive then outlived its
// lease, and the process stops (overrun); a runtime that exits first stops
// the timer. A lease that cannot report its end (not the leaser's) never
// arms it. Until the tenure ends the guard is only a callback on the lease:
// a held tenant's guard costs no goroutine.
func (registry *tenantRegistry) guardOverrun(id tenant.ID, node *tenantNode, lease nodesync.ProcessLease) {
	if registry.cfg.ExpiryOf == nil || node == nil {
		return
	}
	ender, ok := lease.(endedLease)
	if !ok {
		return
	}
	guard := &overrunGuard{registry: registry, id: id, node: node, fired: make(chan struct{})}
	ender.AfterEnded(guard.ended)
}

// overrunGuard is one runtime's lease-overrun watchdog.
type overrunGuard struct {
	registry *tenantRegistry
	id       tenant.ID
	node     *tenantNode
	// exited is the node's runtimeExited, read once the tenure ended.
	exited <-chan struct{}
	// fired is closed once the guard stopped the process.
	fired chan struct{}

	mu   sync.Mutex
	stop func() bool
}

// ended runs once the tenure ended (the lease's AfterEnded, in its own
// goroutine): unless the runtime already exited, it arms the timer and waits
// for the runtime's exit, which stops it, or for the guard to fire.
func (guard *overrunGuard) ended() {
	guard.exited = guard.node.runtimeExited()
	select {
	case <-guard.exited:
		return
	default:
	}
	guard.arm()
	select {
	case <-guard.exited:
		guard.mu.Lock()
		guard.stop()
		guard.mu.Unlock()
	case <-guard.fired:
	}
}

// arm schedules fire at Expiry − tenantOverrunGuard. An unknown Expiry
// (the leaser never returned the tenant, which no built node should see)
// fails closed: fire runs at once.
func (guard *overrunGuard) arm() {
	var delay time.Duration
	if expiry, known := guard.registry.cfg.ExpiryOf(guard.id); known {
		delay = expiry.Add(-tenantOverrunGuard).Sub(guard.registry.cfg.Now())
	} else {
		slog.Error("a tenant runtime's lease expiry is unknown; the overrun guard fires at once", "code", "tenant_runtime_expiry_unknown", "tenant", tenantLogLabel(guard.id))
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	guard.stop = guard.registry.afterFunc(delay, guard.fire)
}

// fire stops the process unless the runtime has exited. A later Expiry (a
// round returned the tenant again, so this process still holds it in the
// database) re-arms the guard instead.
func (guard *overrunGuard) fire() {
	select {
	case <-guard.exited:
		return
	default:
	}
	if expiry, known := guard.registry.cfg.ExpiryOf(guard.id); known && guard.registry.cfg.Now().Before(expiry.Add(-tenantOverrunGuard)) {
		guard.arm()
		return
	}
	close(guard.fired)
	guard.registry.overrun(guard.id)
}

func (registry *tenantRegistry) afterFunc(delay time.Duration, fire func()) func() bool {
	if registry.cfg.AfterFunc != nil {
		return registry.cfg.AfterFunc(delay, fire)
	}
	return time.AfterFunc(delay, fire).Stop
}

// tenantLogLabel is a log label for tenant id: a fixed prefix and a
// truncated SHA-256 of the ID, never the ID itself.
func tenantLogLabel(id tenant.ID) string {
	digest := sha256.Sum256([]byte(id.String()))
	return "t_" + hex.EncodeToString(digest[:6])
}

// overrun stops the process, once: a tenant runtime outlived its lease, and
// Go cannot stop a goroutine, so only the process's exit ends it before
// another process may start the tenant.
func (registry *tenantRegistry) overrun(id tenant.ID) {
	registry.overrunOnce.Do(func() {
		slog.Error("a tenant runtime outlived its lease; the process stops so no two runtimes overlap", "code", "tenant_runtime_overrun", "tenant", tenantLogLabel(id))
		if registry.cfg.Overrun != nil {
			registry.cfg.Overrun()
			return
		}
		exitProcess(tenantOverrunExitCode)
	})
}

// holdsTenure reports whether the leaser's current tenure of id is lease's
// own (the same lease, or the same fence re-adopted after a missed deadline).
func (registry *tenantRegistry) holdsTenure(id tenant.ID, lease nodesync.ProcessLease) bool {
	current, holds := registry.leaseOf(id)
	if !holds || current == nil || lease == nil {
		return false
	}
	if current == lease {
		return true
	}
	type tenure interface {
		Claim() nodepostgres.TenantRuntimeClaim
	}
	now, nowOK := current.(tenure)
	was, wasOK := lease.(tenure)
	return nowOK && wasOK && now.Claim() == was.Claim()
}

const (
	// tenantReceiverCooldown is how long after a failed activation or key
	// check this process does not count as a receiver.
	tenantReceiverCooldown = time.Minute
	// tenantReceiverActivationLimit is how long one activation may run before
	// this process stops counting as a receiver (it may be waiting for a key).
	tenantReceiverActivationLimit = 30 * time.Second
)

// activationHealthy reports whether this process's own activations work: none
// failing now, none recently, none stuck. One tenant that cannot activate (a
// corrupt key) keeps its process from receiving more while it stays held. That
// costs balance, never availability: the process still claims free tenants and
// the others keep what they hold.
func (registry *tenantRegistry) activationHealthy() bool {
	now := registry.cfg.Now()
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if len(registry.activationFailures) > 0 {
		return false
	}
	if !registry.lastActivationTrouble.IsZero() && now.Sub(registry.lastActivationTrouble) < tenantReceiverCooldown {
		return false
	}
	for _, since := range registry.activatingSince {
		if now.Sub(since) >= tenantReceiverActivationLimit {
			return false
		}
	}
	return true
}

// errTenantNotHandedOver: the tenant had no local node to hand over, or the
// registry cannot hand one over.
var errTenantNotHandedOver = errors.New("tenant was not handed over")

// handOver gives id to another process (rebalancing). First the node's
// reversible drain (quiesce), bounded by HandOverDrainBound, while it stays
// registered on its tenure: if work is still running then, the hand-over gives up
// and the tenant serves on, with nothing cancelled. Only then the planned stop,
// with the full StopBound since nothing should be left to wait for, its release,
// and the forfeit of its tenure (stopHandOver). A stop that fails hands nothing
// over, and the failed-stop path takes the tenant.
func (registry *tenantRegistry) handOver(ctx context.Context, id tenant.ID) error {
	registry.mu.Lock()
	closed := registry.closed
	node, local := registry.nodes[id]
	registry.mu.Unlock()
	if closed || registry.cfg.Forfeit == nil || !local {
		return errTenantNotHandedOver
	}
	drainCtx, cancelDrain := context.WithTimeout(ctx, registry.cfg.HandOverDrainBound)
	err := node.quiesce(drainCtx)
	cancelDrain()
	if err != nil {
		return err
	}
	// Only the node that drained: one that replaced it meanwhile may be busy.
	registry.mu.Lock()
	if current := registry.nodes[id]; current != node {
		registry.mu.Unlock()
		return errTenantNotHandedOver
	}
	lease := registry.leases[id]
	delete(registry.nodes, id)
	delete(registry.leases, id)
	delete(registry.wakes, id)
	stop := &tenantStop{done: make(chan struct{})}
	registry.stopping[id] = stop
	registry.mu.Unlock()
	stopCtx, cancelStop := context.WithTimeout(ctx, registry.cfg.StopBound)
	defer cancelStop()
	return registry.finishDeactivate(stopCtx, id, node, lease, stop, stopHandOver)
}

// shedCandidates are the tenants this process could hand over now, with when
// each node started and when its oldest request a stop would wait for began: a
// running node on the leaser's current tenure whose
// runtime has not failed, and which no failed stop, restart back-off or
// activation back-off concerns. A stopping or activating tenant has no node
// here. An erasing tenant is skipped too: no round holds one, and the erase
// saga needs nothing from its runtime lease, but a node still running on a
// record that says erasing is on its way out anyway.
func (registry *tenantRegistry) shedCandidates() []shedCandidate {
	now := registry.cfg.Now()
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.closed {
		return nil
	}
	candidates := make([]shedCandidate, 0, len(registry.nodes))
	for id, node := range registry.nodes {
		lease := registry.leases[id]
		current, holds := registry.leaseOf(id)
		if !holds || current != lease || leaseEnded(lease) || !registry.held[id] {
			continue
		}
		// A send under way must not meet a hand-over; quiesce would wait for it
		// and give up, refusing the tenant's requests for nothing meanwhile.
		if node.work != nil && node.work.WorkInFlight() > 0 {
			continue
		}
		if node.failed() || node.Record().Lifecycle == tenant.Erasing || registry.failedStops[id] != nil || now.Before(registry.restartAt[id]) {
			continue
		}
		candidate := shedCandidate{id: id, startedAt: registry.startedAt[id]}
		candidate.oldestRequest, _ = node.oldestRequest()
		candidates = append(candidates, candidate)
	}
	return candidates
}

// leaserStop is the leaser's stopTenant hook: it stops id's node, bounded
// by StopBound however the stop behaves, so a hanging tenant never blocks
// the leaser's return. The leaser releases the lease only after it returns
// nil.
func (registry *tenantRegistry) leaserStop(ctx context.Context, id tenant.ID) error {
	ctx, cancel := context.WithTimeout(ctx, registry.cfg.StopBound)
	defer cancel()
	result := make(chan error, 1)
	// The leaser releases the tenure itself, batched, once this returned nil.
	go func() { result <- registry.deactivate(ctx, id, stopShutdown) }()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return fmt.Errorf("tenant node stop timed out: %w", ctx.Err())
	}
}

// wake is the dispatcher's Wake: a non-blocking send on id's wake channels
// of the kinds in work. It reports false when this process runs no node for id.
func (registry *tenantRegistry) wake(id tenant.ID, work duework.Work) bool {
	registry.mu.Lock()
	wakes := registry.wakes[id]
	registry.mu.Unlock()
	if wakes == nil {
		return false
	}
	// A wake already pending coalesces: the worker claims everything due.
	wakes.Wake(work)
	return true
}

// apply is the leaser's apply hook: it records the round's held set and
// wakes the reconcile loop. It never blocks the round.
func (registry *tenantRegistry) apply(_ context.Context, held []nodepostgres.TenantRuntimeClaim) {
	set := make(map[tenant.ID]bool, len(held))
	for _, claim := range held {
		set[claim.Tenant] = true
	}
	registry.mu.Lock()
	changed := len(set) != len(registry.held)
	for id := range set {
		changed = changed || !registry.held[id]
	}
	registry.held = set
	registry.applied = true
	registry.mu.Unlock()
	// Tenants moved to or from this process: holder answers may be stale.
	if changed {
		registry.forgetHolders()
	}
	registry.kickReconcile()
}

// leasesApplied reports whether the leaser completed one round.
func (registry *tenantRegistry) leasesApplied() bool {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	return registry.applied
}

func (registry *tenantRegistry) kickReconcile() {
	select {
	case registry.kick <- struct{}{}:
	default:
	}
}

// run reconciles after every round and every finished stop until ctx ends.
func (registry *tenantRegistry) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-registry.kick:
			registry.reconcileOnce(ctx)
		}
	}
}

// reconcileOnce stops the nodes whose tenure ended (omitted from the held
// set, or replaced by a new tenure) or whose runtime failed, and starts a
// node for each held tenant without one, with the leaser's current tenure.
// Stops run in the background; a tenant still stopping starts at a later
// reconcile.
func (registry *tenantRegistry) reconcileOnce(ctx context.Context) {
	registry.mu.Lock()
	if registry.closed {
		registry.mu.Unlock()
		return
	}
	held := make(map[tenant.ID]bool, len(registry.held))
	for id := range registry.held {
		held[id] = true
	}
	// A node whose tenure ended (the round omitted it, or the leaser holds
	// a newer tenure) takes the loss path; a node whose runtime failed while
	// its tenure still holds restarts on that tenure (stopRestart).
	ended := map[tenant.ID]tenantStopReason{}
	for id, node := range registry.nodes {
		current, holds := registry.leaseOf(id)
		switch {
		case !held[id] || !holds || current != registry.leases[id] || leaseEnded(registry.leases[id]):
			ended[id] = stopLost
		case node.failed():
			ended[id] = stopRestart
		}
	}
	for id := range registry.restarts {
		if !held[id] {
			delete(registry.restarts, id)
			delete(registry.restartAt, id)
		}
	}
	for id := range registry.activationFailures {
		if !held[id] {
			delete(registry.activationFailures, id)
			delete(registry.restartAt, id)
		}
	}
	// A tenant that left the held set with no node keeps no cached key.
	var forget []tenant.ID
	for id := range registry.keyKept {
		_, local := registry.nodes[id]
		if !held[id] && !local && !registry.activating[id] && registry.stopping[id] == nil {
			delete(registry.keyKept, id)
			forget = append(forget, id)
		}
	}
	registry.mu.Unlock()
	if registry.cfg.Forget != nil {
		for _, id := range forget {
			registry.cfg.Forget(id)
		}
	}
	for id, reason := range ended {
		node, lease, stop, waiting := registry.beginDeactivate(id)
		if waiting || node == nil {
			continue
		}
		go func() {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registry.cfg.StopBound)
			defer cancel()
			_ = registry.finishDeactivate(stopCtx, id, node, lease, stop, reason)
		}()
	}
	var start []tenant.ID
	for id := range held {
		registry.mu.Lock()
		_, local := registry.nodes[id]
		busy := local || registry.activating[id] || registry.stopping[id] != nil || registry.closed
		// A failed stop may have left a runtime winding down on this tenure;
		// a restart waits out its backoff.
		_, stopFailed := registry.failedStops[id]
		waiting := registry.cfg.Now().Before(registry.restartAt[id])
		registry.mu.Unlock()
		if !stopFailed && !waiting && !busy {
			start = append(start, id)
		}
	}
	registry.activateAll(ctx, start)
	registry.checkKeys(ctx)
}

// activateAll activates each of ids on the leaser's current tenure, at most
// cfg.Activations at once, and returns when all have finished. Serial, a
// restart's thousands of activations were paced by one key unwrap and store
// open after another.
func (registry *tenantRegistry) activateAll(ctx context.Context, ids []tenant.ID) {
	if len(ids) == 0 {
		return
	}
	work := make(chan tenant.ID)
	var workers sync.WaitGroup
	for range min(registry.cfg.Activations, len(ids)) {
		workers.Go(func() {
			for id := range work {
				registry.activateHeld(ctx, id)
			}
		})
	}
	for _, id := range ids {
		work <- id
	}
	close(work)
	workers.Wait()
	if registry.cfg.Activated != nil {
		registry.cfg.Activated()
	}
}

// activateHeld activates id on the leaser's current tenure, if it still holds
// one.
func (registry *tenantRegistry) activateHeld(ctx context.Context, id tenant.ID) {
	lease, holds := registry.leaseOf(id)
	if !holds {
		return
	}
	record, found, err := registry.cfg.Directory.ByID(ctx, id)
	if err != nil || !found {
		if err != nil {
			slog.Warn("tenant node activation skipped; directory unavailable", "error_class", classifyStartupError(err))
		}
		return
	}
	if _, err := registry.Activate(ctx, record, lease); err != nil && !errors.Is(err, errTenantRegistryClosed) {
		slog.Warn("tenant node activation failed; retrying after a back-off", "error_class", classifyStartupError(err))
	}
}

// activationBacklog is how many held tenants wait for an activation that can
// start now: no node, no stop in progress, no failed stop and no back-off. The
// leaser claims no more new tenants than activation keeps up with
// (tenantLeaser.backlog); a tenant backing off is not work about to run.
func (registry *tenantRegistry) activationBacklog() int {
	now := registry.cfg.Now()
	registry.mu.Lock()
	defer registry.mu.Unlock()
	backlog := 0
	for id := range registry.held {
		if _, local := registry.nodes[id]; local || registry.stopping[id] != nil || registry.failedStops[id] != nil || now.Before(registry.restartAt[id]) {
			continue
		}
		backlog++
	}
	return backlog
}

// tenantKeyChecksAtOnce bounds the key checks one round runs together. Most
// are cache hits; about one tenant in six per round is due its destroyed-state
// read (tenantkeys.DestroyedRecheck, a minute), so at 10,000 tenants a round
// owes ~1,700 database reads. Started all at once they took every pool
// connection for ~100 ms each round and queued sync passes and requests
// behind them; a few at a time they trickle through a fraction of the pool.
const tenantKeyChecksAtOnce = 4

// checkKeys runs KeyCheck for every local tenant, at most
// tenantKeyChecksAtOnce at a time, each bounded by tenantKeyCheckBound, off
// the round, so it never blocks the round. A node whose
// key cannot be had any more (its cached copy expired with OpenBao
// unreachable, or the key was destroyed, is gone or no longer opens) is
// failed: the next reconcile stops it with stopRestart, which keeps its
// tenure, backs its restart off and closes its stores (wiping the secret
// store's copy), and the restart's activation waits at DataKey until the key
// is back. A tenant whose check is still queued or running from an earlier
// round is skipped.
func (registry *tenantRegistry) checkKeys(ctx context.Context) {
	if registry.cfg.KeyCheck == nil {
		return
	}
	registry.mu.Lock()
	if registry.closed {
		registry.mu.Unlock()
		return
	}
	var nodes []*tenantNode
	for id, node := range registry.nodes {
		if registry.keyChecking[id] || node.failed() {
			continue
		}
		registry.keyChecking[id] = true
		nodes = append(nodes, node)
	}
	registry.mu.Unlock()
	if len(nodes) == 0 {
		return
	}
	queue := make(chan *tenantNode, len(nodes))
	for _, node := range nodes {
		queue <- node
	}
	close(queue)
	for range min(tenantKeyChecksAtOnce, len(nodes)) {
		go func() {
			for node := range queue {
				registry.checkKey(ctx, node)
			}
		}()
	}
}

// checkKey is one tenant's key check (checkKeys).
func (registry *tenantRegistry) checkKey(ctx context.Context, node *tenantNode) {
	id := node.Record().ID
	defer func() {
		registry.mu.Lock()
		delete(registry.keyChecking, id)
		registry.mu.Unlock()
	}()
	checkCtx, cancel := context.WithTimeout(tenant.WithID(ctx, id), tenantKeyCheckBound)
	err := registry.cfg.KeyCheck(checkCtx, id)
	cancel()
	registry.forgetAfterKeyCheck(id)
	if ctx.Err() != nil || !keyEndsMultiTenant(err) {
		return
	}
	if errors.Is(err, errTenantKeyRotated) {
		// Not trouble: the tenant restarts to open its secret store under
		// the rotated key (operations tenant-key rotate).
		slog.Info("tenant data key was rotated; the tenant restarts on its tenure to load it", "code", "key_rotated")
		node.failKey(err)
		return
	}
	registry.mu.Lock()
	registry.lastActivationTrouble = registry.cfg.Now()
	registry.mu.Unlock()
	slog.Warn("tenant data key is unavailable; the tenant restarts on its tenure once the key is back", "error_class", classifyStartupError(err))
	node.failKey(err)
}

// forgetAfterKeyCheck wipes a key a check cached after the tenant left: the
// provider's Forget drops an unwrap in flight, but a check that reached the
// provider after that Forget starts a new one, and nothing would forget its
// key for the cache's whole ttl. A tenant with a node, an activation or a stop
// in progress needs or still forgets its key, and a kept key (keyKept) is for a
// restart on the same tenure.
func (registry *tenantRegistry) forgetAfterKeyCheck(id tenant.ID) {
	registry.mu.Lock()
	_, local := registry.nodes[id]
	gone := !local && !registry.activating[id] && registry.stopping[id] == nil && !registry.keyKept[id]
	registry.mu.Unlock()
	if gone && registry.cfg.Forget != nil {
		registry.cfg.Forget(id)
	}
}

// leaseEnded reports a tenure whose loss the leaser already signalled
// (tenantLease.Ended), without reading its Lost channel.
func leaseEnded(lease nodesync.ProcessLease) bool {
	ender, ok := lease.(endedLease)
	if !ok {
		return false
	}
	select {
	case <-ender.Ended():
		return true
	default:
		return false
	}
}

func (registry *tenantRegistry) leaseOf(id tenant.ID) (nodesync.ProcessLease, bool) {
	if registry.cfg.LeaseOf == nil {
		return nil, false
	}
	return registry.cfg.LeaseOf(id)
}

// closeFeeds answers every local tenant's held delta requests, before the
// process's listeners drain.
func (registry *tenantRegistry) closeFeeds() {
	registry.mu.Lock()
	nodes := make([]*tenantNode, 0, len(registry.nodes))
	for _, node := range registry.nodes {
		nodes = append(nodes, node)
	}
	registry.mu.Unlock()
	for _, node := range nodes {
		node.changes().Close()
	}
}

// stopAll closes the registry (no further activation) and stops every
// local tenant node in parallel, waiting for stops already in progress. The
// tenure of each node it stops is released as soon as that node has stopped,
// batched with the others that stopped meanwhile (shutdownReleases), so a
// peer can claim the tenant at once. A node whose stop failed is not released;
// a release that fails leaves the tenure held, for the leaser's return to
// release, and is no failed stop. It returns once every stop ended and the
// releases were sent, or ctx ends.
func (registry *tenantRegistry) stopAll(ctx context.Context) error {
	registry.mu.Lock()
	registry.closed = true
	ids := make([]tenant.ID, 0, len(registry.nodes)+len(registry.stopping))
	for id := range registry.nodes {
		ids = append(ids, id)
	}
	for id := range registry.stopping {
		ids = append(ids, id)
	}
	registry.mu.Unlock()
	releases := newShutdownReleases(registry.cfg.ReleaseStopped)
	releasesDone := make(chan struct{})
	go func() {
		defer close(releasesDone)
		releases.run(ctx)
	}()
	var wg sync.WaitGroup
	var errsMu sync.Mutex
	var errs []error
	for _, id := range ids {
		wg.Go(func() {
			if err := registry.stopForShutdown(ctx, id, releases); err != nil {
				errsMu.Lock()
				errs = append(errs, err)
				errsMu.Unlock()
			}
		})
	}
	wg.Wait()
	releases.close()
	select {
	case <-releasesDone:
	case <-ctx.Done():
	}
	return errors.Join(errs...)
}

// stopForShutdown stops id's node for stopAll and, once it stopped, hands its
// tenure to releases (or, without a batch release, releases it with Release).
// A stop already in progress is awaited; whoever began it releases its tenure.
func (registry *tenantRegistry) stopForShutdown(ctx context.Context, id tenant.ID, releases *shutdownReleases) error {
	node, lease, stop, waiting := registry.beginDeactivate(id)
	if waiting {
		select {
		case <-stop.done:
			return stop.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if node == nil {
		return nil
	}
	if !releases.batched() {
		return registry.finishDeactivate(ctx, id, node, lease, stop, stopPlanned)
	}
	if err := registry.finishDeactivate(ctx, id, node, lease, stop, stopShutdown); err != nil {
		return err
	}
	releases.add(lease)
	return nil
}

// shutdownReleases batches the tenures stopAll releases: each is added once
// its runtime has stopped, and run sends whatever has gathered in one
// ReleaseStopped call, again and again, so a tenure waits at most for the
// batch in flight. No per-tenure timeout competes with the stops still
// running: one call takes one database connection for the lot.
type shutdownReleases struct {
	release func(ctx context.Context, claims []nodepostgres.TenantRuntimeClaim) error
	kick    chan struct{}

	mu      sync.Mutex
	pending []nodepostgres.TenantRuntimeClaim
	closed  bool
	// sent and failed count the tenures released and those whose release
	// failed; logged by run.
	sent, failed int
}

func newShutdownReleases(release func(ctx context.Context, claims []nodepostgres.TenantRuntimeClaim) error) *shutdownReleases {
	return &shutdownReleases{release: release, kick: make(chan struct{}, 1)}
}

// batched reports whether the tenures are released here (ReleaseStopped set).
func (releases *shutdownReleases) batched() bool { return releases.release != nil }

// add queues lease's tenure; a lease that names no tenure is skipped.
func (releases *shutdownReleases) add(lease nodesync.ProcessLease) {
	tenure, ok := lease.(interface {
		Claim() nodepostgres.TenantRuntimeClaim
	})
	if !ok {
		return
	}
	releases.mu.Lock()
	releases.pending = append(releases.pending, tenure.Claim())
	releases.mu.Unlock()
	releases.wake()
}

// close says no tenure is added any more: run sends the rest and returns.
func (releases *shutdownReleases) close() {
	releases.mu.Lock()
	releases.closed = true
	releases.mu.Unlock()
	releases.wake()
}

func (releases *shutdownReleases) wake() {
	select {
	case releases.kick <- struct{}{}:
	default:
	}
}

// run sends the gathered tenures until close and every batch is sent, or ctx
// ends. A failed batch is not retried here: the leaser's return releases what
// is still held.
func (releases *shutdownReleases) run(ctx context.Context) {
	defer func() {
		releases.mu.Lock()
		sent, failed := releases.sent, releases.failed
		releases.mu.Unlock()
		if failed > 0 {
			slog.Warn("tenant runtime batch release failed; the leaser releases those leases on its return", "count", failed, "released", sent)
		}
	}()
	if !releases.batched() {
		return
	}
	for {
		select {
		case <-releases.kick:
		case <-ctx.Done():
			return
		}
		for {
			releases.mu.Lock()
			batch, closed := releases.pending, releases.closed
			releases.pending = nil
			releases.mu.Unlock()
			if len(batch) == 0 {
				if closed {
					return
				}
				break
			}
			err := releases.release(ctx, batch)
			releases.mu.Lock()
			if err != nil {
				releases.failed += len(batch)
			} else {
				releases.sent += len(batch)
			}
			releases.mu.Unlock()
		}
	}
}

// waitStopped waits for a stop of id in progress.
func (registry *tenantRegistry) waitStopped(id tenant.ID) {
	registry.mu.Lock()
	stop := registry.stopping[id]
	registry.mu.Unlock()
	if stop != nil {
		<-stop.done
	}
}

// ServeHTTP resolves the tenant from Host (tenant.Middleware over the
// directory: unknown Host 404, directory failure 503, both empty) and routes
// the request.
func (registry *tenantRegistry) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	registry.handler.ServeHTTP(writer, request)
}

// route serves a local tenant with its node's handler. Any other tenant's
// request is proxied once to its live holder, keeping Host, setting the hop
// header and the device's IP (Plainpost-Cell-Client); a request that already
// hopped (cellHopped), or one with no reachable holder, gets an empty 503
// with Retry-After 1. A failed proxy call drops the cached holder. A tenant
// no process holds, unless erasing, is wanted (cfg.Want), so this process
// claims it before the device's retry instead of a round interval later.
func (registry *tenantRegistry) route(writer http.ResponseWriter, request *http.Request) {
	id, ok := tenant.IDFrom(request.Context())
	if !ok {
		writeTenantUnavailable(writer)
		return
	}
	if node, local := registry.Local(id); local {
		node.Handler().ServeHTTP(writer, request)
		return
	}
	if cellHopped(request.Context()) || registry.cfg.HolderOf == nil {
		writeTenantUnavailable(writer)
		return
	}
	address, found, err := registry.holderOf(request.Context(), id)
	if err == nil && !found && registry.cfg.Want != nil {
		// No claim takes an erasing tenant: wanting one would only run
		// empty early rounds on every retry.
		if lifecycle, _ := tenant.LifecycleFrom(request.Context()); lifecycle != tenant.Erasing {
			registry.cfg.Want(id)
		}
	}
	if err != nil || !found || address == "" || address == registry.cfg.Self {
		writeTenantUnavailable(writer)
		return
	}
	target, err := url.Parse(address)
	if err != nil || (target.Scheme != "https" && target.Scheme != "http") || target.Host == "" {
		writeTenantUnavailable(writer)
		return
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(proxied *httputil.ProxyRequest) {
			proxied.SetURL(target)
			proxied.Out.Host = proxied.In.Host
			takeCellHeaders(proxied.Out.Header)
			proxied.Out.Header.Set(cellHopHeader, "1")
			if client, ok := httpserver.ClientAddress(proxied.In); ok {
				proxied.Out.Header.Set(cellClientHeader, client.String())
			}
		},
		Transport: registry.cfg.Transport,
		ErrorHandler: func(writer http.ResponseWriter, _ *http.Request, _ error) {
			registry.forgetHolder(id)
			writeTenantUnavailable(writer)
		},
	}
	proxy.ServeHTTP(writer, request)
}

// holderOf is HolderOf through the holder cache.
func (registry *tenantRegistry) holderOf(ctx context.Context, id tenant.ID) (string, bool, error) {
	if address, found, ok := registry.cachedHolder(id); ok {
		return address, found, nil
	}
	address, found, err := registry.cfg.HolderOf(ctx, id)
	if err != nil {
		return "", false, err
	}
	registry.storeHolder(id, address, found)
	return address, found, nil
}

// cachedHolder returns id's fresh cached holder answer.
func (registry *tenantRegistry) cachedHolder(id tenant.ID) (string, bool, bool) {
	registry.holdersMu.Lock()
	defer registry.holdersMu.Unlock()
	entry, ok := registry.holders[id]
	if !ok || !registry.cfg.Now().Before(entry.expires) {
		return "", false, false
	}
	return entry.address, entry.found, true
}

// storeHolder caches id's holder answer for tenantHolderCacheTTL. At the cap
// it first sweeps the expired entries; still full, it caches nothing.
func (registry *tenantRegistry) storeHolder(id tenant.ID, address string, found bool) {
	now := registry.cfg.Now()
	registry.holdersMu.Lock()
	defer registry.holdersMu.Unlock()
	if _, present := registry.holders[id]; !present && len(registry.holders) >= tenantHolderCacheMax {
		for key, entry := range registry.holders {
			if !now.Before(entry.expires) {
				delete(registry.holders, key)
			}
		}
		if len(registry.holders) >= tenantHolderCacheMax {
			return
		}
	}
	registry.holders[id] = holderEntry{address: address, found: found, expires: now.Add(tenantHolderCacheTTL)}
}

// forgetHolder drops id's cached holder.
func (registry *tenantRegistry) forgetHolder(id tenant.ID) {
	registry.holdersMu.Lock()
	delete(registry.holders, id)
	registry.holdersMu.Unlock()
}

// forgetHolders drops every cached holder.
func (registry *tenantRegistry) forgetHolders() {
	registry.holdersMu.Lock()
	clear(registry.holders)
	registry.holdersMu.Unlock()
}

// writeTenantUnavailable is the empty 503 a client retries after one second.
func writeTenantUnavailable(writer http.ResponseWriter) {
	writer.Header().Set("Retry-After", "1")
	writer.WriteHeader(http.StatusServiceUnavailable)
}
