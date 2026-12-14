package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// armedTestNode is a tenant node shell whose stop sequence records when the
// runtime was cancelled relative to the drain.
func armedTestNode(t *testing.T, lease nodesync.ProcessLease) (*tenantNode, chan struct{}, *bool) {
	t.Helper()
	node := newTenantNodeShell(context.Background(), tenant.Record{ID: tenant.NewID(), Origin: "https://a.tail0000.ts.net:443"}, config.Config{})
	block := make(chan struct{})
	node.handler = node.admit(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	runtimeAliveAtRetire := false
	node.arm(lease, tenantNodeStopParts{
		retire: func(_ context.Context, cancelRuntime context.CancelFunc, _ <-chan struct{}) (bool, error) {
			runtimeAliveAtRetire = node.runtimeCtx.Err() == nil
			cancelRuntime()
			return true, nil
		},
	})
	return node, block, &runtimeAliveAtRetire
}

// A planned stop keeps the runtime context alive (and the tenant in it)
// while an admitted request is still running, and cancels it only in the
// retire step, after the drain.
func TestTenantNodePlannedStopDrainsBeforeTheRuntimeStops(t *testing.T) {
	node, block, aliveAtRetire := armedTestNode(t, newRegistryTestLease())
	if got, ok := tenant.IDFrom(node.runtimeCtx); !ok || got != node.record.ID {
		t.Fatal("runtime context lost the tenant")
	}
	served := make(chan struct{})
	go func() {
		node.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
		close(served)
	}()
	waitForTenant(t, 5*time.Second, "the request to be admitted", func() bool {
		node.requestsMu.Lock()
		defer node.requestsMu.Unlock()
		return !node.closed && node.ctx.Err() == nil
	})
	time.Sleep(20 * time.Millisecond)
	stopped := make(chan error, 1)
	go func() { stopped <- node.Stop(context.Background()) }()
	waitForTenant(t, 5*time.Second, "the lifetime to end", func() bool { return node.ctx.Err() != nil })
	time.Sleep(100 * time.Millisecond)
	if node.runtimeCtx.Err() != nil {
		t.Fatal("a planned stop cancelled the runtime before the request drained")
	}
	close(block)
	<-served
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if !*aliveAtRetire || node.runtimeCtx.Err() == nil {
		t.Fatalf("runtime alive at retire = %t, cancelled after = %t; want alive until retire", *aliveAtRetire, node.runtimeCtx.Err() != nil)
	}
	// A request after the stop is refused.
	response := httptest.NewRecorder()
	node.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("request after stop = %d, want 503", response.Code)
	}
}

// When the tenure is lost the runtime context is cancelled at once (well
// within the lease margin), before any stop runs and while a request is
// still in flight, and the node reports failure so the registry takes it
// down. The lease's Lost value stays for the runtime.
func TestTenantNodeLeaseLossCancelsTheRuntimeAtOnce(t *testing.T) {
	leaser := newTenantLeaserWithStore(nil, "holder", "https://cell:8443", nil)
	lease := newTenantLease(leaser, nodepostgres.TenantRuntimeClaim{Tenant: tenant.NewID(), Fence: 1})
	node, block, _ := armedTestNode(t, lease)
	defer close(block)
	go node.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	lost := time.Now()
	lease.lose(errTenantLeaseLost)
	select {
	case <-node.runtimeCtx.Done():
	case <-time.After(maxTenantLeaseMargin):
		t.Fatal("the runtime context outlived the lease margin after the loss")
	}
	if elapsed := time.Since(lost); elapsed > time.Second {
		t.Fatalf("runtime cancelled %v after the loss", elapsed)
	}
	waitForTenant(t, 5*time.Second, "the node to report failure", node.failed)
	if len(lease.Lost()) != 1 {
		t.Fatal("the tenant node consumed the lease's Lost signal")
	}
	// StopAfterLoss cancels the runtime first even without that signal.
	other, otherBlock, aliveAtRetire := armedTestNode(t, newRegistryTestLease())
	close(otherBlock)
	if err := other.StopAfterLoss(context.Background()); err != nil {
		t.Fatal(err)
	}
	if *aliveAtRetire {
		t.Fatal("StopAfterLoss left the runtime running through the drain")
	}
}

// Provider import's discovery sessions use the same tenant guard as the
// runtime's and Google setup's (multi mode); single mode keeps the shared
// opener.
func TestNodeRuntimeAssemblyGuardsProviderImportSessions(t *testing.T) {
	opener := &provider.Opener{}
	var got provider.ProviderImportDependencies
	factories := nodeRuntimeAssemblyFactories{
		NewOpener: func(_, _ provider.GoogleOAuthRuntimeConfig) (*provider.Opener, error) { return opener, nil },
		NewRuntime: func(nodesync.RuntimeDependencies) (nodeClientAPIRuntime, error) {
			return &nodeClientAssemblyRuntime{}, nil
		},
		NewProviderImport: func(dependencies provider.ProviderImportDependencies) (clientapi.ProviderImporter, error) {
			got = dependencies
			return provider.NewProviderImport(dependencies)
		},
	}
	id := tenant.NewID()
	if _, err := newNodeRuntimeAssembly(nodeRuntimeAssemblyDependencies{Repository: &nodepostgres.Repository{}, SecretStore: nodeAssemblySecretStore{}, Reconfigurer: nodeAssemblyReconfigurer{}, Factories: factories, Tenant: id}); err != nil {
		t.Fatal(err)
	}
	// The guard's refusals themselves: TestTenantSessionFactoryRefusesAnotherTenant.
	guarded, ok := got.Opener.(tenantSessionFactory)
	if !ok || guarded.tenant != id || guarded.opener != nodesync.ProviderSessionFactory(opener) {
		t.Fatalf("provider import opener = %T; want the tenant guard around the shared opener", got.Opener)
	}
	if _, err := newNodeRuntimeAssembly(nodeRuntimeAssemblyDependencies{Repository: &nodepostgres.Repository{}, SecretStore: nodeAssemblySecretStore{}, Reconfigurer: nodeAssemblyReconfigurer{}, Factories: factories}); err != nil {
		t.Fatal(err)
	}
	if got.Opener != opener {
		t.Fatalf("single-mode provider import opener = %T; want the shared opener", got.Opener)
	}
}

// A planned stop that fails part-way (requests that never drain, or a
// retire step that reports the teardown unsafe) still cancels the runtime,
// so it never keeps running beside a later node of the tenant.
func TestTenantNodeFailedStopCancelsTheRuntime(t *testing.T) {
	node, block, _ := armedTestNode(t, newRegistryTestLease())
	defer close(block)
	go node.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	waitForTenant(t, 5*time.Second, "the request to be admitted", func() bool {
		node.requestsMu.Lock()
		defer node.requestsMu.Unlock()
		return true
	})
	time.Sleep(20 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := node.Stop(ctx); err == nil {
		t.Fatal("a stop whose requests never drained reported success")
	}
	if node.runtimeCtx.Err() == nil {
		t.Fatal("a failed stop left the runtime running")
	}

	unsafe := newTenantNodeShell(context.Background(), tenant.Record{ID: tenant.NewID(), Origin: "https://b.tail0000.ts.net:443"}, config.Config{})
	unsafe.arm(newRegistryTestLease(), tenantNodeStopParts{retire: func(context.Context, context.CancelFunc, <-chan struct{}) (bool, error) {
		return false, context.DeadlineExceeded
	}})
	if err := unsafe.Stop(context.Background()); err == nil {
		t.Fatal("an unsafe teardown reported success")
	}
	if unsafe.runtimeCtx.Err() == nil {
		t.Fatal("an unsafe teardown left the runtime running")
	}
}

// A tenant node reads its hosted state from the directory record (cached for
// the directory TTL); the scheduler worker is active only while it is
// active.
func TestTenantHostedStatusReadsTheDirectoryRecord(t *testing.T) {
	erases := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	record := tenant.Record{ID: tenant.NewID(), Origin: "https://a.eu.sync.plainpost.dev:443", Lifecycle: tenant.Paused, ErasesAt: &erases}
	directory := registryTestDirectory{record.Origin: record}
	status, err := tenantHostedStatus(directory, record.ID)(context.Background())
	if err != nil || status.State != tenant.Paused || status.ErasesAt == nil || !status.ErasesAt.Equal(erases) || status.PausesAt != nil {
		t.Fatalf("hosted status = %#v, %v", status, err)
	}
	if _, err := tenantHostedStatus(directory, tenant.NewID())(context.Background()); err == nil {
		t.Fatal("a tenant missing from the directory has no hosted status")
	}
	for lifecycle, want := range map[tenant.Lifecycle]bool{tenant.Active: true, tenant.Paused: false, tenant.Suspended: false, tenant.Erasing: false} {
		record.Lifecycle = lifecycle
		active, err := schedulerActive(tenantHostedStatus(registryTestDirectory{record.Origin: record}, record.ID))(context.Background())
		if err != nil || active != want {
			t.Fatalf("worker active while %s = %t, %v; want %t", lifecycle, active, err, want)
		}
	}
	if schedulerActive(nil) != nil {
		t.Fatal("single mode (no hosted status) keeps the worker always active")
	}
}

// The erase schedule in force rides on the directory record; an erasing
// tenant shows none (it can no longer be cancelled).
func TestTenantHostedStatusCarriesTheEraseSchedule(t *testing.T) {
	due := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	record := tenant.Record{ID: tenant.NewID(), Origin: "https://s.eu.sync.plainpost.dev:443", Lifecycle: tenant.Active, EraseScheduledAt: &due, EraseScheduleReason: "start_over"}
	status, err := tenantHostedStatus(registryTestDirectory{record.Origin: record}, record.ID)(context.Background())
	if err != nil || status.EraseSchedule == nil || !status.EraseSchedule.At.Equal(due) || status.EraseSchedule.Reason != "start_over" || status.ErasesAt != nil {
		t.Fatalf("hosted status = %#v, %v", status, err)
	}
	record.Lifecycle = tenant.Erasing
	if status, err := tenantHostedStatus(registryTestDirectory{record.Origin: record}, record.ID)(context.Background()); err != nil || status.EraseSchedule != nil {
		t.Fatalf("erasing hosted status = %#v, %v; want no schedule", status, err)
	}
}

type cancelSpy struct {
	outcome string
	err     error
	by      string
	forgot  []tenant.ID
}

func (s *cancelSpy) CancelTenantEraseSchedule(_ context.Context, _ tenant.ID, by string, _ time.Time) (nodepostgres.TenantEraseSchedule, string, error) {
	s.by = by
	return nodepostgres.TenantEraseSchedule{}, s.outcome, s.err
}

func (s *cancelSpy) Forget(id tenant.ID) { s.forgot = append(s.forgot, id) }

// A device's cancel is by "device", maps the repository's outcome to the
// route's, and always forgets this process's directory entry.
func TestTenantCancelEraseScheduleMapsOutcomesAndForgets(t *testing.T) {
	id := tenant.NewID()
	for outcome, want := range map[string]struct {
		state string
		err   error
	}{
		nodepostgres.EraseScheduleCancelCancelled: {state: clientapi.EraseScheduleCancelled},
		nodepostgres.EraseScheduleCancelNone:      {state: clientapi.EraseScheduleNone},
		nodepostgres.EraseScheduleCancelConsumed:  {err: clientapi.ErrEraseUnderway},
	} {
		spy := &cancelSpy{outcome: outcome}
		state, err := tenantCancelEraseSchedule(spy, spy, id, time.Now)(context.Background())
		if state != want.state || !errors.Is(err, want.err) || (want.err == nil && err != nil) {
			t.Fatalf("%s: cancel = %q, %v; want %q, %v", outcome, state, err, want.state, want.err)
		}
		if spy.by != nodepostgres.EraseScheduleByDevice || len(spy.forgot) != 1 || spy.forgot[0] != id {
			t.Fatalf("%s: by %q, forgot %v", outcome, spy.by, spy.forgot)
		}
	}
	failing := &cancelSpy{err: errors.New("database down")}
	if _, err := tenantCancelEraseSchedule(failing, failing, id, time.Now)(context.Background()); err == nil || errors.Is(err, clientapi.ErrEraseUnderway) || len(failing.forgot) != 1 {
		t.Fatalf("failing cancel = %v, forgot %v", err, failing.forgot)
	}
}

// The search rebuilder is part of a tenant's stop (P0-6 Task 2 M1): Stop and
// the node's exit wait for it to return, whatever the drain's wait did.
func TestTenantNodeSearchRebuildIsPartOfTheStop(t *testing.T) {
	node := newTenantNodeShell(context.Background(), tenant.Record{ID: tenant.NewID(), Origin: "https://r.tail0000.ts.net:443"}, config.Config{})
	rebuilding := make(chan struct{})
	var returned atomic.Bool
	go func() {
		defer close(rebuilding)
		<-node.runtimeCtx.Done()
		time.Sleep(200 * time.Millisecond)
		returned.Store(true)
	}()
	node.arm(newRegistryTestLease(), tenantNodeStopParts{rebuildStopped: func() <-chan struct{} { return rebuilding }})
	if err := node.Stop(context.Background()); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	if !returned.Load() {
		t.Fatal("Stop returned before the search rebuilder did")
	}
	<-node.runtimeExited()

	stuck := newTenantNodeShell(context.Background(), tenant.Record{ID: tenant.NewID(), Origin: "https://s.tail0000.ts.net:443"}, config.Config{})
	never := make(chan struct{})
	defer close(never)
	stuck.arm(newRegistryTestLease(), tenantNodeStopParts{rebuildStopped: func() <-chan struct{} { return never }})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := stuck.Stop(ctx); err == nil {
		t.Fatal("a stop whose search rebuilder never returned reported success")
	}
}

func TestLifecycleWorkActiveIsFalseOnlyWhilePausedOrSuspended(t *testing.T) {
	if lifecycleWorkActive(nil) != nil {
		t.Fatal("single mode has no lifecycle worker")
	}
	for state, want := range map[tenant.Lifecycle]bool{tenant.Active: true, tenant.Paused: false, tenant.Suspended: false, tenant.Erasing: true} {
		active, err := lifecycleWorkActive(func(context.Context) (clientapi.HostedStatus, error) {
			return clientapi.HostedStatus{State: state}, nil
		})(context.Background())
		if err != nil || active != want {
			t.Fatalf("%s = %t, %v", state, active, err)
		}
	}
}
