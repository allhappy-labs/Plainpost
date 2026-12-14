package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment/attachmenttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/httpserver"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// registryTestDirectory is a fixed tenant directory.
type registryTestDirectory map[string]tenant.Record

func (directory registryTestDirectory) ByHost(_ context.Context, host string) (tenant.Record, bool, error) {
	record, found := directory[host]
	return record, found, nil
}

func (directory registryTestDirectory) ByID(_ context.Context, id tenant.ID) (tenant.Record, bool, error) {
	for _, record := range directory {
		if record.ID == id {
			return record, true, nil
		}
	}
	return tenant.Record{}, false, nil
}

// registryTestLease is a tenure whose Lost channel the test fills.
type registryTestLease struct{ lost chan error }

func newRegistryTestLease() *registryTestLease { return &registryTestLease{lost: make(chan error, 1)} }

func (lease *registryTestLease) Release()                    {}
func (lease *registryTestLease) Lost() <-chan error          { return lease.lost }
func (lease *registryTestLease) Check(context.Context) error { return nil }

func registryTestRecord(t *testing.T, host string) tenant.Record {
	t.Helper()
	origin, err := tenant.CanonicalOrigin(host)
	if err != nil {
		t.Fatal(err)
	}
	return tenant.Record{ID: tenant.NewID(), Origin: origin, Lifecycle: tenant.Active}
}

// registryTestNodes records every tenant node the registry built and stops
// each through stop (nil: stops at once).
type registryTestNodes struct {
	mu      sync.Mutex
	built   []tenantNodeDependencies
	stopped []tenant.ID
	// lost records, per stop, whether the runtime was already cancelled
	// when the stop began (the loss path).
	lost   []bool
	stop   func(context.Context, tenant.ID) error
	events *[]string
	// running, when set, is every built node's runtime: open while the
	// runtime runs.
	running chan struct{}
}

func (nodes *registryTestNodes) newNode(_ context.Context, dependencies tenantNodeDependencies) (*tenantNode, error) {
	nodes.mu.Lock()
	nodes.built = append(nodes.built, dependencies)
	nodes.mu.Unlock()
	id := dependencies.Record.ID
	node := newTenantNodeShell(context.Background(), dependencies.Record, config.Config{})
	nodes.mu.Lock()
	node.exited = nodes.running
	nodes.mu.Unlock()
	node.handler = http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Plainpost-Test-Tenant", id.String())
		writer.WriteHeader(http.StatusNoContent)
	})
	node.shutdown = func(ctx context.Context) error {
		nodes.mu.Lock()
		nodes.stopped = append(nodes.stopped, id)
		nodes.lost = append(nodes.lost, node.runtimeCtx.Err() != nil)
		if nodes.events != nil {
			*nodes.events = append(*nodes.events, "stop")
		}
		stop := nodes.stop
		nodes.mu.Unlock()
		if stop != nil {
			return stop(ctx, id)
		}
		return nil
	}
	return node, nil
}

func (nodes *registryTestNodes) lossStops() []bool {
	nodes.mu.Lock()
	defer nodes.mu.Unlock()
	return append([]bool(nil), nodes.lost...)
}

func (nodes *registryTestNodes) builds() []tenantNodeDependencies {
	nodes.mu.Lock()
	defer nodes.mu.Unlock()
	return append([]tenantNodeDependencies(nil), nodes.built...)
}

func newRegistryForTest(t *testing.T, directory tenant.Directory, nodes *registryTestNodes, configure func(*tenantRegistryConfig)) *tenantRegistry {
	t.Helper()
	settings := tenantRegistryConfig{
		Directory: directory,
		HolderOf: func(context.Context, tenant.ID) (string, bool, error) {
			return "", false, nil
		},
		Release:   func(context.Context, tenant.ID, nodesync.ProcessLease) error { return nil },
		LeaseOf:   func(tenant.ID) (nodesync.ProcessLease, bool) { return nil, false },
		NewNode:   nodes.newNode,
		StopBound: 5 * time.Second,
	}
	if configure != nil {
		configure(&settings)
	}
	registry := newTenantRegistry(settings)
	t.Cleanup(func() { registry.closeForTest() })
	return registry
}

func serveRegistry(registry *tenantRegistry, host string, hop bool) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	request.Host = host
	if hop {
		request = request.WithContext(withCellHop(request.Context()))
	}
	response := httptest.NewRecorder()
	registry.ServeHTTP(response, request)
	return response
}

// A request that already crossed one process, for a tenant this process does
// not run, is answered here with an empty 503 and Retry-After 1: it is never
// proxied a second time, and the holder is not even looked up.
func TestRequestWithHopHeaderIsNotProxiedTwice(t *testing.T) {
	record := registryTestRecord(t, "a-1.tail0000.ts.net")
	looked := 0
	registry := newRegistryForTest(t, registryTestDirectory{record.Origin: record}, &registryTestNodes{}, func(settings *tenantRegistryConfig) {
		settings.HolderOf = func(context.Context, tenant.ID) (string, bool, error) {
			looked++
			return "http://127.0.0.1:1", true, nil
		}
	})
	response := serveRegistry(registry, "a-1.tail0000.ts.net", true)
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "1" || response.Body.Len() != 0 {
		t.Fatalf("hop request for a non-local tenant = %d, Retry-After %q, body %q; want 503, 1, empty", response.Code, response.Header().Get("Retry-After"), response.Body.String())
	}
	if looked != 0 {
		t.Fatalf("hop request looked the holder up %d times", looked)
	}
	// No live holder: the same empty 503.
	registry = newRegistryForTest(t, registryTestDirectory{record.Origin: record}, &registryTestNodes{}, nil)
	response = serveRegistry(registry, "a-1.tail0000.ts.net", false)
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "1" || response.Body.Len() != 0 {
		t.Fatalf("request with no live holder = %d, Retry-After %q, body %q; want 503, 1, empty", response.Code, response.Header().Get("Retry-After"), response.Body.String())
	}
	// An unknown Host is the middleware's empty 404.
	response = serveRegistry(registry, "unknown.tail0000.ts.net", false)
	if response.Code != http.StatusNotFound || response.Body.Len() != 0 {
		t.Fatalf("unknown host = %d %q, want an empty 404", response.Code, response.Body.String())
	}
}

// A request for a tenant no process holds wants it from the leaser (an early
// round that claims it), and still gets the empty 503 the device retries. A
// tenant held elsewhere, a failed lookup, a hopped request or an erasing
// tenant (no claim ever takes one) wants nothing.
func TestTenantRegistryWantsATenantNoProcessHolds(t *testing.T) {
	noHolder := func(context.Context, tenant.ID) (string, bool, error) { return "", false, nil }
	cases := []struct {
		name      string
		holder    func(context.Context, tenant.ID) (string, bool, error)
		hop       bool
		lifecycle tenant.Lifecycle
		want      bool
	}{
		{"no holder", noHolder, false, tenant.Active, true},
		{"no holder, paused", noHolder, false, tenant.Paused, true},
		{"held elsewhere", func(context.Context, tenant.ID) (string, bool, error) { return "http://127.0.0.1:1", true, nil }, false, tenant.Active, false},
		{"lookup failed", func(context.Context, tenant.ID) (string, bool, error) { return "", false, errors.New("database down") }, false, tenant.Active, false},
		{"hopped", noHolder, true, tenant.Active, false},
		{"erasing", noHolder, false, tenant.Erasing, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record := registryTestRecord(t, "a-1.tail0000.ts.net")
			record.Lifecycle = tc.lifecycle
			var wanted []tenant.ID
			registry := newRegistryForTest(t, registryTestDirectory{record.Origin: record}, &registryTestNodes{}, func(settings *tenantRegistryConfig) {
				settings.HolderOf = tc.holder
				settings.Want = func(id tenant.ID) { wanted = append(wanted, id) }
			})
			response := serveRegistry(registry, "a-1.tail0000.ts.net", tc.hop)
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("response = %d, want 503", response.Code)
			}
			if got := len(wanted) == 1 && wanted[0] == record.ID; got != tc.want || (!tc.want && len(wanted) != 0) {
				t.Fatalf("wanted %v; want the tenant: %t", wanted, tc.want)
			}
		})
	}
}

// A request for a tenant another process holds is proxied once to the
// holder's cell address, keeping Host and marking the hop; a holder that
// cannot be reached yields the empty 503.
func TestTenantRegistryProxiesOnceKeepingHost(t *testing.T) {
	record := registryTestRecord(t, "a-1.tail0000.ts.net")
	var gotHost, gotHop string
	holder := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		gotHost, gotHop = request.Host, request.Header.Get(cellHopHeader)
		writer.Header().Set("Plainpost-Test-Process", "holder")
		writer.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(writer, "from the holder")
	}))
	defer holder.Close()
	address := holder.URL
	registry := newRegistryForTest(t, registryTestDirectory{record.Origin: record}, &registryTestNodes{}, func(settings *tenantRegistryConfig) {
		settings.HolderOf = func(_ context.Context, id tenant.ID) (string, bool, error) {
			if id != record.ID {
				t.Errorf("holder lookup for %v, want %v", id, record.ID)
			}
			return address, true, nil
		}
	})
	response := serveRegistry(registry, "a-1.tail0000.ts.net", false)
	if response.Code != http.StatusTeapot || response.Header().Get("Plainpost-Test-Process") != "holder" || response.Body.String() != "from the holder" {
		t.Fatalf("proxied response = %d %q %q", response.Code, response.Header().Get("Plainpost-Test-Process"), response.Body.String())
	}
	if gotHost != "a-1.tail0000.ts.net" || gotHop != "1" {
		t.Fatalf("holder saw Host %q and hop %q; want the original Host and hop 1", gotHost, gotHop)
	}
	holder.Close()
	response = serveRegistry(registry, "a-1.tail0000.ts.net", false)
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "1" || response.Body.Len() != 0 {
		t.Fatalf("unreachable holder = %d, Retry-After %q, body %q; want the empty 503", response.Code, response.Header().Get("Retry-After"), response.Body.String())
	}
}

// Tenant runtimes are built only from the leaser's held set, each with the
// lease of its current tenure; a new tenure replaces the runtime, and a
// tenant the round omitted is stopped. A local tenant is served locally.
func TestTenantRegistryActivatesOnlyHeldTenantsWithTheirCurrentLease(t *testing.T) {
	a, b := registryTestRecord(t, "a-1.tail0000.ts.net"), registryTestRecord(t, "b-1.tail0000.ts.net")
	leases := map[tenant.ID]nodesync.ProcessLease{a.ID: newRegistryTestLease()}
	var leasesMu sync.Mutex
	nodes := &registryTestNodes{}
	var releasedMu sync.Mutex
	released := []nodesync.ProcessLease{}
	first := leases[a.ID]
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a, b.Origin: b}, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(id tenant.ID) (nodesync.ProcessLease, bool) {
			leasesMu.Lock()
			defer leasesMu.Unlock()
			lease, held := leases[id]
			return lease, held
		}
		settings.Release = func(_ context.Context, _ tenant.ID, lease nodesync.ProcessLease) error {
			releasedMu.Lock()
			released = append(released, lease)
			releasedMu.Unlock()
			return nil
		}
	})
	ctx := context.Background()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 1}})
	registry.reconcileOnce(ctx)
	builds := nodes.builds()
	if len(builds) != 1 || builds[0].Record.ID != a.ID || builds[0].Lease != leases[a.ID] {
		t.Fatalf("builds after the first round = %+v; want A with its held lease", builds)
	}
	if _, local := registry.Local(b.ID); local {
		t.Fatal("B is local without a lease")
	}
	if response := serveRegistry(registry, "a-1.tail0000.ts.net", true); response.Code != http.StatusNoContent || response.Header().Get("Plainpost-Test-Tenant") != a.ID.String() {
		t.Fatalf("local tenant request = %d %q; want A's own handler", response.Code, response.Header().Get("Plainpost-Test-Tenant"))
	}
	// A new tenure of A (the leaser lost and re-claimed it).
	second := newRegistryTestLease()
	leasesMu.Lock()
	leases[a.ID] = second
	leasesMu.Unlock()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 2}})
	registry.reconcileOnce(ctx)
	registry.waitStopped(a.ID)
	registry.reconcileOnce(ctx)
	builds = nodes.builds()
	if len(builds) != 2 || builds[1].Lease != second {
		t.Fatalf("builds after a new tenure = %d; want a second runtime on the new lease", len(builds))
	}
	// The replaced node released its own, old tenure, never the new one,
	// and stopped on the loss path (runtime cancelled before the stop).
	releasedMu.Lock()
	if len(released) != 1 || released[0] != first {
		t.Fatalf("releases after a new tenure = %v; want only the old tenure", released)
	}
	releasedMu.Unlock()
	if lost := nodes.lossStops(); len(lost) != 1 || !lost[0] {
		t.Fatalf("stop paths after a new tenure = %v; want the loss path", lost)
	}
	// The round omits A (the leaser drops the lease): it stops, then its
	// own tenure is released.
	leasesMu.Lock()
	delete(leases, a.ID)
	leasesMu.Unlock()
	registry.apply(ctx, nil)
	registry.reconcileOnce(ctx)
	registry.waitStopped(a.ID)
	if _, local := registry.Local(a.ID); local {
		t.Fatal("A is still local after the round omitted it")
	}
	releasedMu.Lock()
	defer releasedMu.Unlock()
	if len(released) != 2 || released[1] != second {
		t.Fatalf("releases = %v; want each stopped tenure's own lease", released)
	}
}

// The registry never reads a lease's Lost channel: the runtime is its only
// consumer.
func TestTenantRegistryDoesNotConsumeLost(t *testing.T) {
	a := registryTestRecord(t, "a-1.tail0000.ts.net")
	lease := newRegistryTestLease()
	lease.lost <- errors.New("lost")
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a}, &registryTestNodes{}, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) { return lease, true }
	})
	ctx := context.Background()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 1}})
	registry.reconcileOnce(ctx)
	if err := registry.Deactivate(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if len(lease.lost) != 1 {
		t.Fatal("the registry consumed the lease's Lost signal")
	}
}

// Each tenant's wake channels hold one wake each and are woken without
// blocking, per kind; deactivation unregisters them and never closes them (the
// workers stop through their context).
func TestTenantRegistryWakeIsBufferedAndNeverClosed(t *testing.T) {
	a := registryTestRecord(t, "a-1.tail0000.ts.net")
	nodes := &registryTestNodes{}
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, nil)
	ctx := context.Background()
	if registry.wake(a.ID, duework.All) {
		t.Fatal("woke a tenant that is not local")
	}
	if _, err := registry.Activate(ctx, a, newRegistryTestLease()); err != nil {
		t.Fatal(err)
	}
	var jobs, events atomic.Int32
	defer nodes.builds()[0].Wakes.Signal(duework.Jobs).Listen(func() { jobs.Add(1) })()
	defer nodes.builds()[0].Wakes.Signal(duework.Events).Listen(func() { events.Add(1) })()
	done := make(chan bool)
	go func() {
		done <- registry.wake(a.ID, duework.Jobs) && registry.wake(a.ID, duework.Jobs) && registry.wake(a.ID, duework.Jobs)
	}()
	select {
	case woke := <-done:
		if !woke {
			t.Fatal("wake of a local tenant reported false")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wake blocked")
	}
	if got := jobs.Load(); got != 3 {
		t.Fatalf("jobs wakes = %d, want 3", got)
	}
	if events.Load() != 0 {
		t.Fatal("a jobs wake woke the event drain")
	}
	if err := registry.Deactivate(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if registry.wake(a.ID, duework.All) {
		t.Fatal("woke a deactivated tenant")
	}
	if got := jobs.Load(); got != 3 {
		t.Fatalf("jobs wakes after deactivation = %d, want 3", got)
	}
}

// Deactivate unregisters the tenant (no more requests or wakes), stops its
// node, and only then releases its database lease. A failed stop keeps the
// lease, which lapses at its expiry.
func TestTenantRegistryDeactivateStopsThenReleases(t *testing.T) {
	a := registryTestRecord(t, "a-1.tail0000.ts.net")
	var events []string
	nodes := &registryTestNodes{events: &events}
	var registry *tenantRegistry
	registry = newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, func(settings *tenantRegistryConfig) {
		settings.Release = func(context.Context, tenant.ID, nodesync.ProcessLease) error {
			events = append(events, "release")
			return nil
		}
	})
	nodes.stop = func(context.Context, tenant.ID) error {
		if _, local := registry.Local(a.ID); local {
			events = append(events, "still-local")
		}
		if registry.wake(a.ID, duework.All) {
			events = append(events, "still-wakeable")
		}
		return nil
	}
	ctx := context.Background()
	if _, err := registry.Activate(ctx, a, newRegistryTestLease()); err != nil {
		t.Fatal(err)
	}
	if err := registry.Deactivate(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if strings.Join(events, ",") != "stop,release" {
		t.Fatalf("deactivation order = %v, want stop then release", events)
	}
	events = nil
	nodes.stop = func(context.Context, tenant.ID) error { return errors.New("stuck") }
	if _, err := registry.Activate(ctx, a, newRegistryTestLease()); err != nil {
		t.Fatal(err)
	}
	if err := registry.Deactivate(ctx, a.ID); err == nil {
		t.Fatal("a failed stop reported success")
	}
	if strings.Join(events, ",") != "stop" {
		t.Fatalf("events after a failed stop = %v; the lease must not be released", events)
	}
}

// The leaser's stop hook bounds itself: a tenant whose stop hangs does not
// block the leaser's return, and its lease is not released.
func TestTenantRegistryLeaserStopIsBounded(t *testing.T) {
	a := registryTestRecord(t, "a-1.tail0000.ts.net")
	nodes := &registryTestNodes{stop: func(ctx context.Context, _ tenant.ID) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	released := 0
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, func(settings *tenantRegistryConfig) {
		settings.StopBound = 50 * time.Millisecond
		settings.Release = func(context.Context, tenant.ID, nodesync.ProcessLease) error {
			released++
			return nil
		}
	})
	if _, err := registry.Activate(context.Background(), a, newRegistryTestLease()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err := registry.leaserStop(context.Background(), a.ID)
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("leaser stop of a hanging tenant = %v after %v; want a bounded failure", err, time.Since(start))
	}
	if released != 0 {
		t.Fatal("a tenant whose stop timed out had its lease released")
	}
	// A tenant that is not local stops at once.
	if err := registry.leaserStop(context.Background(), tenant.NewID()); err != nil {
		t.Fatalf("leaser stop of an absent tenant = %v", err)
	}
}

// cfg.Tenancy single (or unset) runs runNode exactly as before: the multi
// runner, and with it every leaser, dispatcher and proxy, is never built.
func TestSingleModeStartupUnchanged(t *testing.T) {
	for _, mode := range []tenant.Mode{"", tenant.Single} {
		single, multi := 0, 0
		err := runNodeMode(context.Background(), config.Config{Tenancy: mode},
			func(context.Context, config.Config) error { single++; return nil },
			func(context.Context, config.Config) error { multi++; return nil })
		if err != nil || single != 1 || multi != 0 {
			t.Fatalf("mode %q: err %v, single %d, multi %d; want only runNode", mode, err, single, multi)
		}
	}
	single, multi := 0, 0
	_ = runNodeMode(context.Background(), config.Config{Tenancy: tenant.Multi},
		func(context.Context, config.Config) error { single++; return nil },
		func(context.Context, config.Config) error { multi++; return nil })
	if single != 0 || multi != 1 {
		t.Fatalf("multi mode: single %d, multi %d; want only runMultiTenantNode", single, multi)
	}
	// run's production wiring takes runNode for single mode.
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(source), "return runNodeMode(ctx, cfg, func(ctx context.Context, cfg config.Config) error {\n\t\treturn runNode(ctx, cfg, initializeNodeAfterDatabase(initializeNode, probeConfiguredNodeDatabase, defaultStartupDatabaseWait), serveNodeServer)\n\t}, runMultiTenantNode)") {
		t.Fatal("run no longer hands single mode to the unchanged runNode call")
	}
}

// The multi-mode process wires the dispatcher's failure log (else a failing
// dispatch would stop every tenant's scheduling silently) and its tenant
// query, and the registry's stop hook into the leaser.
func TestMultiTenantProcessWiresDispatcherAndLeaser(t *testing.T) {
	process := newNodeProcess(config.Config{Tenancy: tenant.Multi, CellAdvertiseURL: "https://cell-1.internal:8443"}, nil, nil)
	if process.dispatcher == nil || process.dispatcher.Log == nil || process.dispatcher.Tenants == nil || process.dispatcher.Wake == nil {
		t.Fatalf("dispatcher = %+v; want Tenants, Wake and Log set", process.dispatcher)
	}
	if process.leaser == nil || process.leaser.stopTenant == nil || process.leaser.apply == nil || process.leaser.address != "https://cell-1.internal:8443" || process.leaser.holder == "" {
		t.Fatal("leaser is not wired to the registry and the cell address")
	}
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	process.dispatcher.Log("dispatch_failed")
	if !strings.Contains(logs.String(), "dispatch_failed") {
		t.Fatalf("dispatcher log = %q", logs.String())
	}
}

// A multi-mode runtime opens provider sessions only for a context of its own
// tenant: none or another tenant's is refused before the opener runs.
func TestTenantSessionFactoryRefusesAnotherTenant(t *testing.T) {
	own, other := tenant.NewID(), tenant.NewID()
	opened := 0
	factory := tenantSessionFactory{tenant: own, opener: nodesync.ProviderSessionOpener(func(context.Context, provider.SessionConfig, host.SecretStore) (provider.ProviderSession, error) {
		opened++
		return nil, errors.New("opened")
	})}
	for _, ctx := range []context.Context{context.Background(), tenant.WithID(context.Background(), other)} {
		if _, err := factory.Open(ctx, provider.SessionConfig{}, nil); err == nil || opened != 0 {
			t.Fatalf("Open without the own tenant = %v (opened %d); want a refusal", err, opened)
		}
	}
	if _, err := factory.Open(tenant.WithID(context.Background(), own), provider.SessionConfig{}, nil); err == nil || opened != 1 {
		t.Fatalf("Open with the own tenant = %v (opened %d); want the opener called", err, opened)
	}
}

// A multi-mode attachment lifecycle opens its backend inside
// attachment.TenantNamespace(id), and Start and PurgeAccount refuse a
// context without that tenant, so the ledger never takes another base.
func TestNodeAttachmentsBoundToTheTenantNamespace(t *testing.T) {
	root := attachmenttest.Root(t)
	id := tenant.NewID()
	cfg := config.Config{AttachmentStorage: "filesystem", AttachmentDirectory: root}
	lifecycle := newNodeAttachments(nil, nil, cfg)
	lifecycle.bindTenant(id)
	backend, err := lifecycle.backendFactory(tenant.WithID(context.Background(), id), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.close.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "plainpost", "tenants", id.String(), "attachments", "v1")); err != nil {
		t.Fatalf("tenant namespace directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "plainpost", "attachments")); !os.IsNotExist(err) {
		t.Fatalf("tenant lifecycle touched the installation layout: %v", err)
	}
	account, _ := identity.ParseAccountID("80000000-0000-4000-8000-000000000001")
	for _, ctx := range []context.Context{context.Background(), tenant.WithID(context.Background(), tenant.NewID())} {
		if _, err := lifecycle.Start(ctx, account, maintenancePartSource{}); !errors.Is(err, tenant.ErrTenantMismatch) {
			t.Fatalf("Start from a context of another tenant = %v, want ErrTenantMismatch", err)
		}
		if err := lifecycle.PurgeAccount(ctx, account); !errors.Is(err, tenant.ErrTenantMismatch) {
			t.Fatalf("PurgeAccount from a context of another tenant = %v, want ErrTenantMismatch", err)
		}
	}
	// Single mode keeps the installation namespace and accepts its
	// untenanted contexts.
	single := newNodeAttachments(nil, nil, cfg)
	if err := single.requireTenant(context.Background()); err != nil {
		t.Fatalf("single-mode lifecycle refused an untenanted context: %v", err)
	}
	_ = attachment.InstallationNamespace
}

// A mutation replacement keeps the tenant the API was configured for: its
// driver starts from the configured context, and a caller of another tenant
// is refused before anything is torn down.
func TestReplaceMutationKeepsTheConfiguredTenant(t *testing.T) {
	id := tenant.NewID()
	configured := tenant.WithID(context.Background(), id)
	probe := &recordedDriverProbe{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}}
	api := newNodeClientAPI(nodeClientAPIDependencies{Context: configured, Reads: probe, Controls: probe, Mutation: probe})
	reloaded := 0
	reload := func(context.Context) error { reloaded++; return nil }
	other := &recordedDriverProbe{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}}
	for _, caller := range []context.Context{context.Background(), tenant.WithID(context.Background(), tenant.NewID())} {
		err := api.ReplaceMutation(caller, reload, func(context.Context) (clientapi.HTTPService, error) { return other, nil })
		if !errors.Is(err, tenant.ErrTenantMismatch) || reloaded != 0 || len(other.started) != 0 {
			t.Fatalf("replacement from another tenant = %v (reloaded %d, started %d); want ErrTenantMismatch before the reload", err, reloaded, len(other.started))
		}
	}
	// The request context of the same tenant: the driver starts from the
	// configured context, not the request's.
	request, cancel := context.WithCancel(tenant.WithID(context.WithValue(context.Background(), recordedDriverRequestKey{}, "request"), id))
	defer cancel()
	replacement := &recordedDriverProbe{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}}
	if err := api.ReplaceMutation(request, reload, func(context.Context) (clientapi.HTTPService, error) { return replacement, nil }); err != nil {
		t.Fatal(err)
	}
	if len(replacement.started) != 1 {
		t.Fatalf("replacement driver starts = %d, want 1", len(replacement.started))
	}
	if got, ok := tenant.IDFrom(replacement.started[0]); !ok || got != id || replacement.started[0].Value(recordedDriverRequestKey{}) != nil {
		t.Fatal("replacement driver did not start from the configured context")
	}
}

type recordedDriverRequestKey struct{}

func (registry *tenantRegistry) closeForTest() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = registry.stopAll(ctx)
}

// A generation published without a context cannot start its driver: that is
// logged, not silently skipped.
func TestStartRecordedDriverWithoutContextIsLogged(t *testing.T) {
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	probe := &recordedDriverProbe{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}}
	startRecordedDriver(nil, probe)
	if len(probe.started) != 0 || !strings.Contains(logs.String(), "recorded mutation driver") {
		t.Fatalf("driver starts %d, logs %q; want no start and a warning", len(probe.started), logs.String())
	}
}

func shortenTenantRestart(t *testing.T) {
	t.Helper()
	delay := tenantRestartDelay
	tenantRestartDelay = 10 * time.Millisecond
	t.Cleanup(func() { tenantRestartDelay = delay })
}

// A node whose runtime failed while its tenure still holds restarts on that
// same tenure: it stops gracefully, its lease is not released (another
// process could otherwise claim the tenant while this one runs it), and the
// new node gets the same lease after the restart backoff.
func TestTenantRegistryRestartsAFailedNodeOnItsTenure(t *testing.T) {
	shortenTenantRestart(t)
	a := registryTestRecord(t, "a-1.tail0000.ts.net")
	lease := newRegistryTestLease()
	nodes := &registryTestNodes{}
	var releasedMu sync.Mutex
	released := 0
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) { return lease, true }
		settings.Release = func(context.Context, tenant.ID, nodesync.ProcessLease) error {
			releasedMu.Lock()
			released++
			releasedMu.Unlock()
			return nil
		}
	})
	ctx := context.Background()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 1}})
	registry.reconcileOnce(ctx)
	first, local := registry.Local(a.ID)
	if !local {
		t.Fatal("A is not local")
	}
	first.fail(errors.New("runtime failed"))
	registry.reconcileOnce(ctx)
	registry.waitStopped(a.ID)
	if lost := nodes.lossStops(); len(lost) != 1 || lost[0] {
		t.Fatalf("stop paths = %v; want one graceful stop", lost)
	}
	// Within the backoff nothing starts; after it the same tenure runs again.
	registry.reconcileOnce(ctx)
	waitForTenant(t, 5*time.Second, "the restart", func() bool {
		registry.reconcileOnce(ctx)
		_, local := registry.Local(a.ID)
		return local
	})
	builds := nodes.builds()
	if len(builds) != 2 || builds[1].Lease != lease {
		t.Fatalf("builds = %d; want a restart on the same lease", len(builds))
	}
	releasedMu.Lock()
	defer releasedMu.Unlock()
	if released != 0 {
		t.Fatalf("releases = %d; a restart on a held tenure must not release it", released)
	}
}

// A tenant whose stop failed during shutdown keeps reporting that failure
// to the leaser's stop hook, so the leaser lets its lease lapse instead of
// releasing it while the runtime may still be winding down; it is not
// started again on the same tenure.
func TestTenantRegistryLeaserStopReportsAFailedStop(t *testing.T) {
	a := registryTestRecord(t, "a-1.tail0000.ts.net")
	lease := newRegistryTestLease()
	// The failed node's runtime is still winding down.
	nodes := &registryTestNodes{running: make(chan struct{}), stop: func(context.Context, tenant.ID) error { return errors.New("stuck") }}
	released := 0
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) { return lease, true }
		settings.Release = func(context.Context, tenant.ID, nodesync.ProcessLease) error {
			released++
			return nil
		}
	})
	ctx := context.Background()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 1}})
	registry.reconcileOnce(ctx)
	if err := registry.stopAll(ctx); err == nil {
		t.Fatal("stopAll with a failing stop reported success")
	}
	if err := registry.leaserStop(ctx, a.ID); err == nil {
		t.Fatal("the leaser's stop hook reported success for a tenant whose stop failed")
	}
	if released != 0 {
		t.Fatalf("releases = %d; a failed stop must leave the lease to lapse", released)
	}
}

// A restart stop that fails leaves the tenant down only while the failed
// node's runtime still runs (the failed stop cancelled it); once it ends the
// failure is cleared and the tenant restarts on the same tenure. A runtime
// that never ends gets its tenant shed after WedgeAfter, and taken back once
// it finally ends.
func TestTenantRegistryRestartsAfterAFailedStopOnceTheRuntimeEnds(t *testing.T) {
	shortenTenantRestart(t)
	a := registryTestRecord(t, "a-1.tail0000.ts.net")
	lease := newRegistryTestLease()
	running := make(chan struct{})
	failing := true
	var mu sync.Mutex
	nodes := &registryTestNodes{running: running, stop: func(context.Context, tenant.ID) error {
		mu.Lock()
		defer mu.Unlock()
		if failing {
			return errors.New("stuck")
		}
		return nil
	}}
	var shedMu sync.Mutex
	var shedEvents []string
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) { return lease, true }
		settings.WedgeAfter = 50 * time.Millisecond
		settings.Shed = func(tenant.ID) { shedMu.Lock(); shedEvents = append(shedEvents, "shed"); shedMu.Unlock() }
		settings.Unshed = func(tenant.ID) { shedMu.Lock(); shedEvents = append(shedEvents, "unshed"); shedMu.Unlock() }
	})
	ctx := context.Background()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 1}})
	registry.reconcileOnce(ctx)
	node, _ := registry.Local(a.ID)
	node.fail(errors.New("runtime failed"))
	registry.reconcileOnce(ctx)
	registry.waitStopped(a.ID)
	// The runtime still runs: no restart, the hook reports the failure, and
	// after WedgeAfter the tenant is shed.
	time.Sleep(30 * time.Millisecond)
	registry.reconcileOnce(ctx)
	if _, local := registry.Local(a.ID); local {
		t.Fatal("restarted while the failed node's runtime still runs")
	}
	if err := registry.leaserStop(ctx, a.ID); err == nil {
		t.Fatal("the stop hook forgot the failed stop")
	}
	waitForTenant(t, 5*time.Second, "the wedged tenant to be shed", func() bool {
		shedMu.Lock()
		defer shedMu.Unlock()
		return len(shedEvents) == 1
	})
	// The runtime ends: the failure clears, the tenant is taken back and
	// restarts on the same tenure.
	mu.Lock()
	failing = false
	mu.Unlock()
	close(running)
	waitForTenant(t, 5*time.Second, "the restart on the same tenure", func() bool {
		registry.reconcileOnce(ctx)
		_, local := registry.Local(a.ID)
		return local
	})
	if builds := nodes.builds(); len(builds) != 2 || builds[1].Lease != lease {
		t.Fatalf("builds = %d; want a restart on the same lease", len(builds))
	}
	if err := registry.leaserStop(ctx, a.ID); err != nil {
		t.Fatalf("stop hook after the restart = %v", err)
	}
	shedMu.Lock()
	defer shedMu.Unlock()
	if !slices.Equal(shedEvents, []string{"shed", "unshed"}) {
		t.Fatalf("shed events = %v, want shed then unshed", shedEvents)
	}
}

// The restart backoff starts over after a healthy run longer than its
// maximum delay, instead of staying at the maximum.
func TestTenantRegistryRestartBackoffResetsAfterAHealthyRun(t *testing.T) {
	shortenTenantRestart(t)
	maxDelay := tenantRestartMaxDelay
	tenantRestartMaxDelay = 100 * time.Millisecond
	t.Cleanup(func() { tenantRestartMaxDelay = maxDelay })
	a := registryTestRecord(t, "a-1.tail0000.ts.net")
	lease := newRegistryTestLease()
	nodes := &registryTestNodes{}
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a}, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) { return lease, true }
	})
	ctx := context.Background()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 1}})
	waitLocal := func() *tenantNode {
		t.Helper()
		var node *tenantNode
		waitForTenant(t, 5*time.Second, "a local node", func() bool {
			registry.reconcileOnce(ctx)
			var local bool
			node, local = registry.Local(a.ID)
			return local
		})
		return node
	}
	failNow := func(node *tenantNode) {
		t.Helper()
		node.fail(errors.New("runtime failed"))
		registry.reconcileOnce(ctx)
		registry.waitStopped(a.ID)
	}
	restarts := func() int {
		registry.mu.Lock()
		defer registry.mu.Unlock()
		return registry.restarts[a.ID]
	}
	failNow(waitLocal())
	failNow(waitLocal())
	if got := restarts(); got != 2 {
		t.Fatalf("restarts after two quick failures = %d, want 2", got)
	}
	node := waitLocal()
	time.Sleep(150 * time.Millisecond) // a healthy run longer than the maximum delay
	failNow(node)
	if got := restarts(); got != 1 {
		t.Fatalf("restarts after a healthy run = %d, want the pace to start over at 1", got)
	}
}

// registryTestClock is a settable clock for the registry.
type registryTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func newRegistryTestClock() *registryTestClock {
	return &registryTestClock{now: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)}
}

func (clock *registryTestClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *registryTestClock) advance(by time.Duration) {
	clock.mu.Lock()
	clock.now = clock.now.Add(by)
	clock.mu.Unlock()
}

// HolderOf answers are cached per tenant for tenantHolderCacheTTL: ten
// proxied requests within it look the holder up once. The entry is dropped
// when a proxy call to the holder fails, and when a round changes this
// process's held set; a round that leaves it as it was keeps the entry.
func TestHolderLookupsAreCachedAndDroppedOnFailure(t *testing.T) {
	record := registryTestRecord(t, "a-1.tail0000.ts.net")
	other := registryTestRecord(t, "b-1.tail0000.ts.net")
	holder := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusTeapot)
	}))
	defer holder.Close()
	clock := newRegistryTestClock()
	var lookupsMu sync.Mutex
	lookups := 0
	address := holder.URL
	registry := newRegistryForTest(t, registryTestDirectory{record.Origin: record, other.Origin: other}, &registryTestNodes{}, func(settings *tenantRegistryConfig) {
		settings.Now = clock.Now
		settings.HolderOf = func(context.Context, tenant.ID) (string, bool, error) {
			lookupsMu.Lock()
			defer lookupsMu.Unlock()
			lookups++
			return address, true, nil
		}
	})
	looked := func() int {
		lookupsMu.Lock()
		defer lookupsMu.Unlock()
		return lookups
	}
	for range 10 {
		if response := serveRegistry(registry, "a-1.tail0000.ts.net", false); response.Code != http.StatusTeapot {
			t.Fatalf("proxied = %d", response.Code)
		}
		clock.advance(tenantHolderCacheTTL / 20)
	}
	if got := looked(); got != 1 {
		t.Fatalf("lookups for 10 requests within the TTL = %d, want 1", got)
	}
	clock.advance(tenantHolderCacheTTL)
	serveRegistry(registry, "a-1.tail0000.ts.net", false)
	if got := looked(); got != 2 {
		t.Fatalf("lookups after the TTL = %d, want 2", got)
	}
	// A round that does not change the held set keeps the entry; one that
	// does drops it.
	ctx := context.Background()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: other.ID, Fence: 1}})
	serveRegistry(registry, "a-1.tail0000.ts.net", false)
	if got := looked(); got != 3 {
		t.Fatalf("lookups after the held set changed = %d, want 3", got)
	}
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: other.ID, Fence: 2}})
	serveRegistry(registry, "a-1.tail0000.ts.net", false)
	if got := looked(); got != 3 {
		t.Fatalf("lookups after an unchanged round = %d, want 3", got)
	}
	// The holder goes away: the request using the cached entry fails and
	// drops it, so the next request (within the TTL) looks up again.
	holder.Close()
	if response := serveRegistry(registry, "a-1.tail0000.ts.net", false); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("unreachable holder = %d, want 503", response.Code)
	}
	if got := looked(); got != 3 {
		t.Fatalf("lookups for the failing request = %d, want 3 (it used the cached entry)", got)
	}
	serveRegistry(registry, "a-1.tail0000.ts.net", false)
	serveRegistry(registry, "a-1.tail0000.ts.net", false)
	if got := looked(); got != 5 {
		t.Fatalf("lookups after failed proxies = %d, want 5 (each failure drops the entry)", got)
	}
}

// The holder cache is bounded like the directory's miss cache: at the cap
// expired entries are swept, and while it is still full a new answer is not
// cached.
func TestHolderCacheIsBounded(t *testing.T) {
	clock := newRegistryTestClock()
	registry := newRegistryForTest(t, registryTestDirectory{}, &registryTestNodes{}, func(settings *tenantRegistryConfig) {
		settings.Now = clock.Now
	})
	for range tenantHolderCacheMax + 10 {
		registry.storeHolder(tenant.NewID(), "https://cell-b.internal:8443", true)
	}
	if size := registry.holderCacheSize(); size != tenantHolderCacheMax {
		t.Fatalf("cache holds %d, want the cap %d", size, tenantHolderCacheMax)
	}
	clock.advance(2 * tenantHolderCacheTTL)
	id := tenant.NewID()
	registry.storeHolder(id, "https://cell-b.internal:8443", true)
	if size := registry.holderCacheSize(); size != 1 {
		t.Fatalf("cache holds %d after the sweep, want 1", size)
	}
	if address, found, ok := registry.cachedHolder(id); !ok || !found || address != "https://cell-b.internal:8443" {
		t.Fatalf("cached holder = %q %v %v", address, found, ok)
	}
}

// A tenant whose node cannot be built (a non-key failure every time) is
// retried with exponential back-off from 1 s to tenantActivationBackoffMax,
// not at every round, so its key is forgotten (and unwrapped again) once per
// attempt. A key-unavailable failure backs off too and keeps its key. A
// success resets the pace.
func TestFailedActivationBacksOff(t *testing.T) {
	a := registryTestRecord(t, "a-backoff.tail0000.ts.net")
	b := registryTestRecord(t, "b-backoff.tail0000.ts.net")
	lease := newRegistryTestLease()
	nodes := &registryTestNodes{}
	keys := newScriptedKeys()
	clock := newRegistryTestClock()
	var mu sync.Mutex
	attempts := map[tenant.ID]int{}
	failing := map[tenant.ID]error{
		a.ID: errors.New("installation state store failed"),
		b.ID: fmt.Errorf("assemble: %w", tenantkeys.ErrUnavailable),
	}
	registry := newRegistryForTest(t, registryTestDirectory{a.Origin: a, b.Origin: b}, nodes, func(settings *tenantRegistryConfig) {
		settings.Now = clock.Now
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) { return lease, true }
		settings.Forget = keys.Forget
		settings.NewNode = func(ctx context.Context, dependencies tenantNodeDependencies) (*tenantNode, error) {
			id := dependencies.Record.ID
			mu.Lock()
			attempts[id]++
			err := failing[id]
			mu.Unlock()
			if err != nil {
				return nil, err
			}
			return nodes.newNode(ctx, dependencies)
		}
	})
	attemptsOf := func(id tenant.ID) int {
		mu.Lock()
		defer mu.Unlock()
		return attempts[id]
	}
	ctx := context.Background()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: a.ID, Fence: 1}, {Tenant: b.ID, Fence: 1}})
	registry.reconcileOnce(ctx)
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, 64 * time.Second, tenantActivationBackoffMax, tenantActivationBackoffMax}
	for index, delay := range want {
		// Rounds within the wait start nothing.
		clock.advance(delay - time.Millisecond)
		registry.reconcileOnce(ctx)
		registry.reconcileOnce(ctx)
		if got := attemptsOf(a.ID); got != index+1 {
			t.Fatalf("attempts %v into wait %d = %d, want %d", delay-time.Millisecond, index, got, index+1)
		}
		clock.advance(time.Millisecond)
		registry.reconcileOnce(ctx)
		if got := attemptsOf(a.ID); got != index+2 {
			t.Fatalf("attempts after wait %d (%v) = %d, want %d", index, delay, got, index+2)
		}
		if got := attemptsOf(b.ID); got != index+2 {
			t.Fatalf("key-unavailable attempts after wait %d = %d, want %d", index, got, index+2)
		}
		if got := keys.forgotten(a.ID); got != index+2 {
			t.Fatalf("A forgotten %d times after %d attempts; want once per attempt", got, index+2)
		}
	}
	if got := keys.forgotten(b.ID); got != 0 {
		t.Fatalf("B forgotten %d times; a key-unavailable failure keeps its key", got)
	}
	// A success resets the pace: the next failure waits 1 s again.
	mu.Lock()
	delete(failing, a.ID)
	mu.Unlock()
	clock.advance(tenantActivationBackoffMax)
	registry.reconcileOnce(ctx)
	if _, local := registry.Local(a.ID); !local {
		t.Fatal("A is not local after its activation succeeded")
	}
	mu.Lock()
	failing[a.ID] = errors.New("installation state store failed")
	mu.Unlock()
	if err := registry.Deactivate(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	before := attemptsOf(a.ID)
	registry.reconcileOnce(ctx)
	if got := attemptsOf(a.ID); got != before+1 {
		t.Fatalf("attempts after the planned stop = %d, want %d", got, before+1)
	}
	clock.advance(time.Second)
	registry.reconcileOnce(ctx)
	if got := attemptsOf(a.ID); got != before+2 {
		t.Fatalf("attempts 1 s after a failure following a success = %d, want %d (the pace starts over)", got, before+2)
	}
}

func (registry *tenantRegistry) holderCacheSize() int {
	registry.holdersMu.Lock()
	defer registry.holdersMu.Unlock()
	return len(registry.holders)
}

// activeTimerAt reports a pending AfterFunc timer due at exactly at.
func (clock *fakeLeaserClock) activeTimerAt(at time.Time) bool {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	for _, timer := range clock.timers {
		if timer.fire != nil && !timer.stopped && timer.at.Equal(at) {
			return true
		}
	}
	return false
}

// overrunTest is a registry driven by a real leaser on a manual clock, with
// one tenant A whose runtime runs until running is closed.
type overrunTest struct {
	clock    *fakeLeaserClock
	store    *fakeLeaseStore
	leaser   *tenantLeaser
	registry *tenantRegistry
	nodes    *registryTestNodes
	a        tenant.Record
	t0       time.Time
	mu       sync.Mutex
	overruns int
}

const overrunTestTTL = 30 * time.Second

func newOverrunTest(t *testing.T, nodes *registryTestNodes, configure func(*tenantRegistryConfig)) *overrunTest {
	t.Helper()
	test := &overrunTest{clock: newFakeLeaserClock(), nodes: nodes, a: registryTestRecord(t, "a-1.tail0000.ts.net")}
	test.store = newFakeLeaseStore(test.clock, test.a.ID)
	test.leaser, _ = newTestTenantLeaser(test.store, test.clock, "h1", overrunTestTTL)
	test.registry = newRegistryForTest(t, registryTestDirectory{test.a.Origin: test.a}, nodes, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = test.leaser.Lease
		settings.ExpiryOf = test.leaser.Expiry
		settings.Shed, settings.Unshed = test.leaser.Shed, test.leaser.Unshed
		settings.Now = test.clock.Now
		settings.AfterFunc = test.clock.AfterFunc
		settings.StopBound = time.Second
		settings.Overrun = func() {
			test.mu.Lock()
			test.overruns++
			test.mu.Unlock()
		}
		if configure != nil {
			configure(settings)
		}
	})
	test.leaser.apply = test.registry.apply
	test.t0 = test.clock.Now()
	ctx := context.Background()
	if err := test.leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	test.registry.reconcileOnce(ctx)
	if _, local := test.registry.Local(test.a.ID); !local {
		t.Fatal("A is not local after the first round")
	}
	return test
}

func (test *overrunTest) overrunCount() int {
	test.mu.Lock()
	defer test.mu.Unlock()
	return test.overruns
}

// loseA makes the next round, 10 s after t0, omit A: its lease ends.
func (test *overrunTest) loseA(t *testing.T) {
	t.Helper()
	test.clock.Advance(10 * time.Second)
	test.store.drop(test.a.ID)
	test.store.tenants = nil
	if err := test.leaser.runRound(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// advanceTo moves the manual clock to at.
func (test *overrunTest) advanceTo(at time.Time) {
	test.clock.Advance(at.Sub(test.clock.Now()))
}

// A runtime that is still alive one second before its lease expires in the
// database is the overlap P0 ruling 51 forbids: the process stops, once,
// exactly at Expiry − 1 s and not before, with a log line that names no
// tenant.
func TestRuntimeStillAliveAtLeaseExpiryStopsTheProcess(t *testing.T) {
	logs := &syncLogBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	// The runtime never ends, and its stop fails.
	nodes := &registryTestNodes{running: make(chan struct{}), stop: func(ctx context.Context, _ tenant.ID) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	test := newOverrunTest(t, nodes, nil)
	test.loseA(t)
	test.registry.reconcileOnce(context.Background())
	fireAt := test.t0.Add(overrunTestTTL - tenantOverrunGuard)
	waitForTenant(t, 5*time.Second, "the overrun guard to be armed", func() bool { return test.clock.activeTimerAt(fireAt) })
	test.advanceTo(fireAt.Add(-time.Millisecond))
	if got := test.overrunCount(); got != 0 {
		t.Fatalf("overruns 1 ms before Expiry − 1 s = %d, want 0", got)
	}
	test.advanceTo(fireAt)
	if got := test.overrunCount(); got != 1 {
		t.Fatalf("overruns at Expiry − 1 s = %d, want 1", got)
	}
	test.advanceTo(test.t0.Add(2 * overrunTestTTL))
	if got := test.overrunCount(); got != 1 {
		t.Fatalf("overruns after the expiry = %d, want still 1", got)
	}
	line := logs.String()
	if !strings.Contains(line, "a tenant runtime outlived its lease; the process stops so no two runtimes overlap") ||
		!strings.Contains(line, "code=tenant_runtime_overrun") || !strings.Contains(line, "level=ERROR") {
		t.Fatalf("logs = %q; want the overrun error", line)
	}
	if strings.Contains(line, test.a.ID.String()) {
		t.Fatalf("logs = %q; the overrun line names the tenant", line)
	}
	if want := "tenant=" + tenantLogLabel(test.a.ID); !strings.Contains(line, want) {
		t.Fatalf("logs = %q; want the hashed tenant label %s", line, want)
	}
}

// A runtime that ends before Expiry − 1 s stops the guard: the process never
// stops.
func TestRuntimeThatStopsInTimeDoesNotStopTheProcess(t *testing.T) {
	running := make(chan struct{})
	nodes := &registryTestNodes{running: running, stop: func(ctx context.Context, _ tenant.ID) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	test := newOverrunTest(t, nodes, nil)
	test.loseA(t)
	test.registry.reconcileOnce(context.Background())
	fireAt := test.t0.Add(overrunTestTTL - tenantOverrunGuard)
	waitForTenant(t, 5*time.Second, "the overrun guard to be armed", func() bool { return test.clock.activeTimerAt(fireAt) })
	test.advanceTo(test.t0.Add(overrunTestTTL - 2*time.Second))
	close(running)
	waitForTenant(t, 5*time.Second, "the overrun guard to be stopped", func() bool { return !test.clock.activeTimerAt(fireAt) })
	test.advanceTo(test.t0.Add(2 * overrunTestTTL))
	if got := test.overrunCount(); got != 0 {
		t.Fatalf("overruns = %d; a runtime that stopped in time must not stop the process", got)
	}
}

// A runtime wedged after a failed stop keeps its renewed lease (no guard);
// once the tenant is shed the next round omits it, its lease ends, and the
// guard is armed at the last round's Expiry − 1 s.
func TestShedTenantArmsTheOverrunGuard(t *testing.T) {
	shortenTenantRestart(t)
	nodes := &registryTestNodes{running: make(chan struct{}), stop: func(context.Context, tenant.ID) error {
		return errors.New("stuck")
	}}
	test := newOverrunTest(t, nodes, func(settings *tenantRegistryConfig) { settings.WedgeAfter = 20 * time.Millisecond })
	ctx := context.Background()
	node, _ := test.registry.Local(test.a.ID)
	node.fail(errors.New("runtime failed"))
	test.registry.reconcileOnce(ctx)
	test.registry.waitStopped(test.a.ID)
	waitForTenant(t, 5*time.Second, "the wedged tenant to be shed", func() bool {
		return slices.Contains(test.leaser.excludedTenants(), test.a.ID)
	})
	// Still renewed until the shed round: nothing is armed yet.
	firstFireAt := test.t0.Add(overrunTestTTL - tenantOverrunGuard)
	if test.clock.activeTimerAt(firstFireAt) {
		t.Fatal("the guard was armed while the lease still holds")
	}
	shedRound := test.t0.Add(10 * time.Second)
	test.advanceTo(shedRound)
	if err := test.leaser.runRound(ctx); err != nil {
		t.Fatal(err)
	}
	waitForTenant(t, 5*time.Second, "the overrun guard to be armed at the last Expiry", func() bool { return test.clock.activeTimerAt(firstFireAt) })
	test.advanceTo(firstFireAt.Add(-time.Millisecond))
	if got := test.overrunCount(); got != 0 {
		t.Fatalf("overruns before Expiry − 1 s = %d, want 0", got)
	}
	test.advanceTo(firstFireAt)
	if got := test.overrunCount(); got != 1 {
		t.Fatalf("overruns at Expiry − 1 s = %d, want 1", got)
	}
}

// A restart stop still draining when the lease ends never reaches the loss
// path (the node already left the registry), and its stop may outlast the
// lease by far (StopBound 90 s, ttl 30 s): the guard Activate armed still
// fires at Expiry − 1 s, not after the stop gives up.
func TestLeaseEndingDuringADrainStillStopsTheProcess(t *testing.T) {
	unblock := make(chan struct{})
	nodes := &registryTestNodes{running: make(chan struct{}), stop: func(ctx context.Context, _ tenant.ID) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-unblock:
			return errors.New("stuck")
		}
	}}
	test := newOverrunTest(t, nodes, func(settings *tenantRegistryConfig) { settings.StopBound = 90 * time.Second })
	t.Cleanup(func() { close(unblock) })
	ctx := context.Background()
	node, _ := test.registry.Local(test.a.ID)
	node.fail(errors.New("runtime failed"))
	test.registry.reconcileOnce(ctx)
	waitForTenant(t, 5*time.Second, "the restart stop to begin draining", func() bool {
		return len(nodes.lossStops()) == 1
	})
	test.loseA(t)
	test.registry.reconcileOnce(ctx)
	fireAt := test.t0.Add(overrunTestTTL - tenantOverrunGuard)
	waitForTenant(t, 5*time.Second, "the overrun guard to be armed during the drain", func() bool { return test.clock.activeTimerAt(fireAt) })
	test.advanceTo(fireAt.Add(-time.Millisecond))
	if got := test.overrunCount(); got != 0 {
		t.Fatalf("overruns before Expiry − 1 s = %d, want 0", got)
	}
	test.advanceTo(fireAt)
	if got := test.overrunCount(); got != 1 {
		t.Fatalf("overruns at Expiry − 1 s while the drain still runs = %d, want 1", got)
	}
}

// A normal shutdown (every runtime ends when stopped, then the leaser
// releases) never trips the guard, even past the old expiry.
func TestNormalShutdownDoesNotTripTheOverrunGuard(t *testing.T) {
	running := make(chan struct{})
	var once sync.Once
	nodes := &registryTestNodes{running: running, stop: func(context.Context, tenant.ID) error {
		once.Do(func() { close(running) })
		return nil
	}}
	test := newOverrunTest(t, nodes, nil)
	test.leaser.stopTenant = test.registry.leaserStop
	test.leaser.releaseAll(context.Background())
	if released := test.store.releasedTenants(); len(released) != 1 {
		t.Fatalf("released = %v; want A released after its stop", released)
	}
	test.advanceTo(test.t0.Add(2 * overrunTestTTL))
	if got := test.overrunCount(); got != 0 {
		t.Fatalf("overruns after a normal shutdown = %d, want 0", got)
	}
}

// Behind a trusted edge every device arrives from the edge's address; the
// proxied hop carries the edge client (Plainpost-Edge-Client), not the edge
// IP, and never forwards the edge header itself.
func TestCellHopCarriesTheEdgeClient(t *testing.T) {
	record := registryTestRecord(t, "a-1.tail0000.ts.net")
	var mu sync.Mutex
	var got http.Header
	holder := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		got = request.Header.Clone()
		mu.Unlock()
		writer.WriteHeader(http.StatusTeapot)
	}))
	defer holder.Close()
	registry := newRegistryForTest(t, registryTestDirectory{record.Origin: record}, &registryTestNodes{}, func(settings *tenantRegistryConfig) {
		settings.HolderOf = func(context.Context, tenant.ID) (string, bool, error) { return holder.URL, true, nil }
	})
	client := httpserver.WithTrustedEdge([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, clientCellHeaders(registry, false))
	headers := http.Header{httpserver.EdgeClientHeader: {"198.51.100.7"}}
	if code := presentFrom(client, "a-1.tail0000.ts.net", "10.1.2.3:5000", headers); code != http.StatusTeapot {
		t.Fatalf("proxied request = %d, want 418", code)
	}
	mu.Lock()
	defer mu.Unlock()
	if values := got.Values(cellClientHeader); len(values) != 1 || values[0] != "198.51.100.7" {
		t.Fatalf("holder saw cell client %q, want the edge client", values)
	}
	if len(got.Values(httpserver.EdgeClientHeader)) != 0 {
		t.Fatal("the edge header was forwarded to the holder")
	}
}

// A reconcile activates the held tenants in parallel, never more than
// Activations at once, and returns once every one has a node. The backlog
// counts the held tenants still waiting, and Activated follows the pass.
func TestTenantRegistryActivatesInParallelWithinTheBound(t *testing.T) {
	const tenants, bound = 20, 4
	directory := registryTestDirectory{}
	leases := map[tenant.ID]nodesync.ProcessLease{}
	var claims []nodepostgres.TenantRuntimeClaim
	for index := range tenants {
		record := registryTestRecord(t, fmt.Sprintf("p-%d.tail0000.ts.net", index))
		directory[record.Origin] = record
		leases[record.ID] = newRegistryTestLease()
		claims = append(claims, nodepostgres.TenantRuntimeClaim{Tenant: record.ID, Fence: 1})
	}
	nodes := &registryTestNodes{}
	var running, peak atomic.Int64
	release := make(chan struct{})
	var activated atomic.Int64
	var registry *tenantRegistry
	registry = newRegistryForTest(t, directory, nodes, func(settings *tenantRegistryConfig) {
		settings.Activations = bound
		settings.LeaseOf = func(id tenant.ID) (nodesync.ProcessLease, bool) {
			lease, held := leases[id]
			return lease, held
		}
		settings.Activated = func() { activated.Add(1) }
		settings.NewNode = func(ctx context.Context, dependencies tenantNodeDependencies) (*tenantNode, error) {
			now := running.Add(1)
			for {
				seen := peak.Load()
				if now <= seen || peak.CompareAndSwap(seen, now) {
					break
				}
			}
			<-release
			running.Add(-1)
			return nodes.newNode(ctx, dependencies)
		}
	})
	ctx := context.Background()
	registry.apply(ctx, claims)
	if backlog := registry.activationBacklog(); backlog != tenants {
		t.Fatalf("backlog before the reconcile = %d, want %d", backlog, tenants)
	}
	done := make(chan struct{})
	go func() {
		registry.reconcileOnce(ctx)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for running.Load() < bound {
		if time.Now().After(deadline) {
			t.Fatalf("%d activations running, want %d at once", running.Load(), bound)
		}
		time.Sleep(time.Millisecond)
	}
	if backlog := registry.activationBacklog(); backlog != tenants {
		t.Fatalf("backlog while activating = %d, want %d (no node yet)", backlog, tenants)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reconcile did not return")
	}
	if got := peak.Load(); got != bound {
		t.Fatalf("peak concurrent activations = %d, want %d", got, bound)
	}
	if built := len(nodes.builds()); built != tenants {
		t.Fatalf("built %d nodes, want %d", built, tenants)
	}
	for _, claim := range claims {
		if _, local := registry.Local(claim.Tenant); !local {
			t.Fatalf("tenant %s has no node after the reconcile", claim.Tenant)
		}
	}
	if backlog := registry.activationBacklog(); backlog != 0 {
		t.Fatalf("backlog after the reconcile = %d, want 0", backlog)
	}
	if got := activated.Load(); got != 1 {
		t.Fatalf("Activated called %d times, want once after the pass", got)
	}
	// A reconcile with nothing to activate does not call it.
	registry.reconcileOnce(ctx)
	if got := activated.Load(); got != 1 {
		t.Fatalf("Activated called %d times after an idle reconcile, want 1", got)
	}
}
