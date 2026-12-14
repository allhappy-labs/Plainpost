package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

func TestActivationCoordinatorConcurrentCallersJoinOneFlight(t *testing.T) {
	coordinator := newActivationCoordinator()
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- coordinator.EnsurePublished(context.Background()) }()
	}

	awaitActivationWork(t, coordinator)
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls int
	var mu sync.Mutex
	completed := make(chan bool, 1)
	go func() {
		_, started := coordinator.RunNext(context.Background(), func(context.Context) (activatedNodeStart, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			close(entered)
			<-release
			return activatedNodeStart{}, nil
		})
		completed <- started
	}()
	<-entered
	close(release)
	if started := <-completed; !started {
		t.Fatal("successful activation flight was not published")
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatalf("joined activation = %v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("initialization calls = %d, want 1", calls)
	}
}

func TestActivationCoordinatorCanceledWaiterDoesNotCancelProcessFlight(t *testing.T) {
	coordinator := newActivationCoordinator()
	waitCtx, cancelWait := context.WithCancel(context.Background())
	canceled := make(chan error, 1)
	succeeded := make(chan error, 1)
	go func() { canceled <- coordinator.EnsurePublished(waitCtx) }()
	awaitActivationWork(t, coordinator)
	go func() { succeeded <- coordinator.EnsurePublished(context.Background()) }()

	cancelWait()
	if err := <-canceled; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter = %v, want canceled", err)
	}
	if _, started := coordinator.RunNext(context.Background(), func(ctx context.Context) (activatedNodeStart, error) {
		if err := ctx.Err(); err != nil {
			t.Fatalf("waiter cancellation reached process flight: %v", err)
		}
		return activatedNodeStart{}, nil
	}); !started {
		t.Fatal("process flight did not publish after one waiter canceled")
	}
	if err := <-succeeded; err != nil {
		t.Fatalf("joined waiter = %v", err)
	}
}

func TestActivationCoordinatorFailureAllowsExactReplayRetry(t *testing.T) {
	coordinator := newActivationCoordinator()
	wantErr := errors.New("initialization unavailable")
	first := make(chan error, 1)
	go func() { first <- coordinator.EnsurePublished(context.Background()) }()
	awaitActivationWork(t, coordinator)
	if _, started := coordinator.RunNext(context.Background(), func(context.Context) (activatedNodeStart, error) {
		return activatedNodeStart{}, wantErr
	}); started {
		t.Fatal("failed flight reported published")
	}
	if err := <-first; !errors.Is(err, wantErr) {
		t.Fatalf("first activation = %v, want %v", err, wantErr)
	}

	replay := make(chan error, 1)
	go func() { replay <- coordinator.EnsurePublished(context.Background()) }()
	awaitActivationWork(t, coordinator)
	if _, started := coordinator.RunNext(context.Background(), func(context.Context) (activatedNodeStart, error) {
		return activatedNodeStart{}, nil
	}); !started {
		t.Fatal("exact replay did not publish a new flight")
	}
	if err := <-replay; err != nil {
		t.Fatalf("exact replay activation = %v", err)
	}
}

func TestActivationCoordinatorPublicationIsTerminalDespiteTransientStrictReadiness(t *testing.T) {
	coordinator := newActivationCoordinator()
	waiter := make(chan error, 1)
	go func() { waiter <- coordinator.EnsurePublished(context.Background()) }()
	awaitActivationWork(t, coordinator)
	if _, started := coordinator.RunNext(context.Background(), func(context.Context) (activatedNodeStart, error) {
		return activatedNodeStart{}, nil
	}); !started {
		t.Fatal("successful flight was not published")
	}
	if err := <-waiter; err != nil {
		t.Fatal(err)
	}

	if err := coordinator.EnsurePublished(context.Background()); err != nil {
		t.Fatalf("published coordinator re-entered initialization: %v", err)
	}
	coordinator.Schedule()
	select {
	case <-coordinator.Work():
		t.Fatal("terminal publication scheduled another flight")
	default:
	}
}

func TestActivationCoordinatorStopReleasesQueuedWaiterBeforeHTTPDrain(t *testing.T) {
	coordinator := newActivationCoordinator()
	waiter := make(chan error, 1)
	go func() { waiter <- coordinator.EnsurePublished(context.Background()) }()
	awaitActivationWork(t, coordinator)
	wantErr := errors.New("node shutdown")
	coordinator.Stop(wantErr)
	select {
	case err := <-waiter:
		if !errors.Is(err, wantErr) {
			t.Fatalf("stopped waiter = %v, want %v", err, wantErr)
		}
	case <-time.After(time.Second):
		t.Fatal("Stop did not release queued activation waiter")
	}
	coordinator.Schedule()
	if err := coordinator.EnsurePublished(context.Background()); !errors.Is(err, wantErr) {
		t.Fatalf("post-stop activation = %v, want %v", err, wantErr)
	}
}

func TestActivationCoordinatorStopAfterPublicationRejectsLateActivation(t *testing.T) {
	coordinator := newActivationCoordinator()
	waiter := make(chan error, 1)
	go func() { waiter <- coordinator.EnsurePublished(context.Background()) }()
	awaitActivationWork(t, coordinator)
	if _, started := coordinator.RunNext(context.Background(), func(context.Context) (activatedNodeStart, error) {
		return activatedNodeStart{}, nil
	}); !started {
		t.Fatal("activation did not publish")
	}
	if err := <-waiter; err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("node stopped after publication")
	coordinator.Stop(wantErr)
	if err := coordinator.EnsurePublished(context.Background()); !errors.Is(err, wantErr) {
		t.Fatalf("late activation after Stop = %v, want %v", err, wantErr)
	}
}

func TestInitializeActivatedNodeClosesOnlyFailedAttemptGate(t *testing.T) {
	failedGate := &activationTestGate{}
	failed, err := initializeActivatedNode(context.Background(), activatedNodeDependencies{
		Resources:   nodeResources{},
		RestoreGate: func(context.Context, nodeResources) restoreReadiness { return failedGate },
		RuntimeCtx:  context.Background(),
		Startup:     newStartupReadiness(),
	})
	if err == nil || failed.readinessToClose != nil || failedGate.closeCount() != 1 {
		t.Fatalf("failed attempt = result=%#v err=%v gate closes=%d", failed, err, failedGate.closeCount())
	}

	successGate := &activationTestGate{}
	runtimeCtx, cancelRuntime := context.WithCancel(context.Background())
	runtime := &recordingRuntime{}
	started, err := initializeActivatedNode(context.Background(), activatedNodeDependencies{
		Resources:   nodeResources{runtime: runtime},
		RestoreGate: func(context.Context, nodeResources) restoreReadiness { return successGate },
		RuntimeCtx:  runtimeCtx,
		Startup:     newStartupReadiness(),
	})
	// The runtime runs on the activation's goroutine, so it starts just after.
	deadline := time.Now().Add(2 * time.Second)
	for err == nil && !runtime.started() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err != nil || started.readinessToClose != successGate || successGate.closeCount() != 0 || !runtime.started() {
		t.Fatalf("successful attempt = result=%#v err=%v gate closes=%d runtime started=%t", started, err, successGate.closeCount(), runtime.started())
	}
	cancelRuntime()
	select {
	case <-started.runtimeStopped:
	case <-time.After(time.Second):
		t.Fatal("successful attempt runtime did not stop")
	}
}

func TestPrepareClientAuthDoesNotPublishOnLaterInitializationFailure(t *testing.T) {
	auth := &deferredClientAuth{}
	deferredAPI := newDeferredNodeClientAPI()
	prepared := preparedClientAuth{
		verifier:          &nodeClientHTTPVerifier{},
		sequences:         sessionauth.NewSequenceWindow(),
		authority:         alwaysReady{},
		mutationAuthority: &nodeClientAssemblyAuthority{},
		trustHead:         staticTrustHead{},
	}
	gate := &activationTestGate{}
	_, err := initializeActivatedNode(context.Background(), activatedNodeDependencies{
		Resources:         nodeResources{runtime: &recordingRuntime{}},
		RestoreGate:       func(context.Context, nodeResources) restoreReadiness { return gate },
		ConfigureAuth:     true,
		ClientAuth:        auth,
		DeferredAPI:       deferredAPI,
		RuntimeCtx:        context.Background(),
		Startup:           newStartupReadiness(),
		PrepareClientAuth: func(context.Context, nodeResources, config.Config) (preparedClientAuth, error) { return prepared, nil },
	})
	if err == nil {
		t.Fatal("initialization accepted missing concrete client API")
	}
	auth.mu.RLock()
	verifier, sequences, authority := auth.verifier, auth.sequences, auth.authority
	auth.mu.RUnlock()
	deferredAPI.mu.RLock()
	publishedAPI := deferredAPI.api
	deferredAPI.mu.RUnlock()
	if verifier != nil || sequences != nil || authority != nil || publishedAPI != nil {
		t.Fatalf("failed initialization published auth/API: verifier=%T sequences=%T authority=%T api=%T", verifier, sequences, authority, publishedAPI)
	}
	if gate.closeCount() != 1 {
		t.Fatalf("failed auth attempt gate closes = %d, want 1", gate.closeCount())
	}
}

func TestRunNodeFreshActivationBecomesReadyWithoutRestartAndReplayStartsRuntimeOnce(t *testing.T) {
	cfg, pool := preparedStartupNode(t)
	defer pool.Close()
	cfg.EnrollmentEndpoint = "https://node.test:8443"
	runtime := &hotActivationRuntime{}
	activation := &hotActivationOwner{}
	principal := nodeClientHTTPPrincipal(t)
	service := &nodeClientAPIServiceStub{snapshot: clientapi.SnapshotPage{Messages: []clientapi.Message{}, Revision: "81"}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithActivationLifecycle(ctx, cfg, func(ctx context.Context, cfg config.Config) (nodeResources, error) {
			resources, err := initializeNode(ctx, cfg)
			if err == nil {
				resources.runtime = runtime
				resources.contentBackfill = nil // Stub runtime only: a real backfill's cancelled query stalls pgxpool.Close past the 2s stop limit.
				resources.attachments = readyAttachmentLifecycle{}
				resources.clientAPI = newNodeClientAPI(nodeClientAPIDependencies{Reads: service, Controls: service, Mutation: service, ClientAPIReady: runtime.Ready, MutationReady: runtime.Ready})
			}
			return resources, err
		}, serveNodeServer, func(context.Context, nodeResources) restoreReadiness { return &activationTestGate{} }, true, activation,
			func(context.Context, nodeResources, config.Config) (preparedClientAuth, error) {
				return hotPreparedClientAuth(principal), nil
			})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("hot activation node did not stop")
		}
	})
	assertProbeStatus(t, cfg.ClientAddress, "/readyz", http.StatusServiceUnavailable)
	body := hotActivationBody(t, "result")
	if status := postHotActivation(t, cfg.ClientAddress, body); status != http.StatusOK {
		t.Fatalf("fresh activation status = %d, want 200", status)
	}
	assertEventuallyProbeStatus(t, cfg.ClientAddress, "/readyz", http.StatusOK)
	request := nodeClientHTTPRequest(http.MethodPost, "/v1/snapshot", mustNodeClientSnapshot(t), true)
	request.URL.Scheme = "http"
	request.URL.Host = cfg.ClientAddress
	request.RequestURI = ""
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK || service.snapshotCalls != 1 {
		t.Fatalf("same-process signed read = %d calls=%d, want 200/1", response.StatusCode, service.snapshotCalls)
	}
	if status := postHotActivation(t, cfg.ClientAddress, body); status != http.StatusOK {
		t.Fatalf("exact replay status = %d, want 200", status)
	}
	if got := awaitStartCount(runtime, 1); got != 1 {
		t.Fatalf("runtime starts after replay = %d, want 1", got)
	}
	if status := postHotActivation(t, cfg.ClientAddress, hotActivationBody(t, "different")); status != http.StatusConflict {
		t.Fatalf("different genesis status = %d, want 409", status)
	}
}

func TestRunNodeExactReplayAfterFailedInitializationRetriesThenStartsOnce(t *testing.T) {
	cfg, pool := preparedStartupNode(t)
	defer pool.Close()
	cfg.EnrollmentEndpoint = "https://node.test:8443"
	runtime := &hotActivationRuntime{}
	activation := &hotActivationOwner{}
	principal := nodeClientHTTPPrincipal(t)
	var prepareMu sync.Mutex
	prepareCalls := 0
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithActivationLifecycle(ctx, cfg, func(ctx context.Context, cfg config.Config) (nodeResources, error) {
			resources, err := initializeNode(ctx, cfg)
			if err == nil {
				resources.runtime = runtime
				resources.contentBackfill = nil // Stub runtime only: a real backfill's cancelled query stalls pgxpool.Close past the 2s stop limit.
				resources.attachments = readyAttachmentLifecycle{}
				service := &nodeClientAPIServiceStub{snapshot: clientapi.SnapshotPage{Messages: []clientapi.Message{}, Revision: "82"}}
				resources.clientAPI = newNodeClientAPI(nodeClientAPIDependencies{Reads: service, Controls: service, Mutation: service, ClientAPIReady: runtime.Ready, MutationReady: runtime.Ready})
			}
			return resources, err
		}, serveNodeServer, func(context.Context, nodeResources) restoreReadiness { return &activationTestGate{} }, true, activation,
			func(context.Context, nodeResources, config.Config) (preparedClientAuth, error) {
				prepareMu.Lock()
				defer prepareMu.Unlock()
				prepareCalls++
				if prepareCalls == 1 {
					return preparedClientAuth{}, errors.New("injected auth preparation failure")
				}
				return hotPreparedClientAuth(principal), nil
			})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("retry node did not stop")
		}
	})
	assertProbeStatus(t, cfg.ClientAddress, "/healthz", http.StatusOK)
	body := hotActivationBody(t, "retry-result")
	if status := postHotActivation(t, cfg.ClientAddress, body); status != http.StatusServiceUnavailable {
		t.Fatalf("failed initialization status = %d, want 503", status)
	}
	if status := postHotActivation(t, cfg.ClientAddress, body); status != http.StatusOK {
		t.Fatalf("exact replay retry status = %d, want 200", status)
	}
	if got := awaitStartCount(runtime, 1); got != 1 {
		t.Fatalf("runtime starts after retry = %d, want 1", got)
	}
}

func TestRunNodeHotBootActiveSchedulesRuntimeOnce(t *testing.T) {
	activation := &hotActivationOwner{alreadyActive: true}
	runtime := &hotActivationRuntime{}
	listenersReady := make(chan struct{}, 3)
	stopListeners := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithActivationLifecycle(context.Background(), config.Config{EnrollmentEndpoint: "https://node.test:8443", ClientAddress: "client", AdminAddress: "admin", MetricsAddress: "metrics"},
			func(context.Context, config.Config) (nodeResources, error) {
				return nodeResources{runtime: runtime}, nil
			},
			func(*http.Server, config.Config, bool) error {
				listenersReady <- struct{}{}
				<-stopListeners
				return http.ErrServerClosed
			}, func(context.Context, nodeResources) restoreReadiness { return &activationTestGate{} }, false, activation, nil)
	}()
	for range 3 {
		select {
		case <-listenersReady:
		case <-time.After(time.Second):
			t.Fatal("node listeners did not start")
		}
	}
	deadline := time.Now().Add(time.Second)
	for runtime.startCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := runtime.startCount(); got != 1 {
		t.Fatalf("boot-active runtime starts = %d, want 1", got)
	}
	close(stopListeners)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("boot-active node did not stop")
	}
}

func TestRunNodeListenerFailureCancelsHotInitializationBeforeRuntimeStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	activation := &hotActivationOwner{alreadyActive: true}
	runtime := &hotActivationRuntime{}
	gateEntered := make(chan struct{})
	listenerFailure := errors.New("listener failed during hot initialization")
	done := make(chan error, 1)
	runnerFinished := make(chan struct{})
	listenerFinished := make(chan struct{}, 3)
	go func() {
		defer close(runnerFinished)
		done <- runNodeWithActivationLifecycle(ctx, config.Config{EnrollmentEndpoint: "https://node.test:8443", ClientAddress: "client", AdminAddress: "admin", MetricsAddress: "metrics"},
			func(context.Context, config.Config) (nodeResources, error) {
				return nodeResources{runtime: runtime}, nil
			},
			func(_ *http.Server, _ config.Config, client bool) error {
				defer func() { listenerFinished <- struct{}{} }()
				if client {
					select {
					case <-gateEntered:
						return listenerFailure
					case <-ctx.Done():
						return http.ErrServerClosed
					}
				}
				<-ctx.Done()
				return http.ErrServerClosed
			}, func(context.Context, nodeResources) restoreReadiness {
				return readinessFunc(func(ctx context.Context) error {
					close(gateEntered)
					<-ctx.Done()
					return ctx.Err()
				})
			}, false, activation, nil)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runnerFinished:
		case <-time.After(time.Second):
			t.Error("listener failure runner cleanup did not terminate")
		}
		for range 3 {
			select {
			case <-listenerFinished:
			case <-time.After(time.Second):
				t.Error("listener failure cleanup did not join every listener")
			}
		}
	})
	select {
	case err := <-done:
		if !errors.Is(err, listenerFailure) {
			t.Fatalf("node error = %v, want listener failure", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("listener failure did not cancel hot initialization")
	}
	if got := runtime.startCount(); got != 0 {
		t.Fatalf("runtime starts after listener failure = %d, want 0", got)
	}
}

func TestRunNodeActivationDuringShutdownCannotResurrectRuntime(t *testing.T) {
	activationEntered := make(chan struct{})
	releaseActivation := make(chan struct{})
	activation := &hotActivationOwner{activationEntered: activationEntered, releaseActivation: releaseActivation}
	runtime := &hotActivationRuntime{}
	servers := make(chan *http.Server, 3)
	stopListeners := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithActivationLifecycle(context.Background(), config.Config{EnrollmentEndpoint: "https://node.test:8443", ClientAddress: "client", AdminAddress: "admin", MetricsAddress: "metrics"},
			func(context.Context, config.Config) (nodeResources, error) {
				return nodeResources{runtime: runtime}, nil
			},
			func(server *http.Server, _ config.Config, _ bool) error {
				servers <- server
				<-stopListeners
				return http.ErrServerClosed
			}, func(context.Context, nodeResources) restoreReadiness { return &activationTestGate{} }, false, activation, nil)
	}()
	var client *http.Server
	for range 3 {
		select {
		case server := <-servers:
			if server.Addr == "client" {
				client = server
			}
		case <-time.After(time.Second):
			t.Fatal("node listeners did not publish handlers")
		}
	}
	if client == nil {
		t.Fatal("client handler was not published")
	}
	response := make(chan int, 1)
	go func() {
		recorder := httptest.NewRecorder()
		client.Handler.ServeHTTP(recorder, hotGenesisRequest(hotActivationBody(t, "shutdown")))
		response <- recorder.Code
	}()
	<-activationEntered
	close(stopListeners)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("node did not enter shutdown")
	}
	close(releaseActivation)
	select {
	case status := <-response:
		if status != http.StatusServiceUnavailable {
			t.Fatalf("activation during shutdown = %d, want 503", status)
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown did not release activation handler")
	}
	if got := runtime.startCount(); got != 0 {
		t.Fatalf("runtime resurrected during shutdown: starts=%d", got)
	}
}

func hotPreparedClientAuth(principal sessionauth.Principal) preparedClientAuth {
	authority := &nodeClientAssemblyAuthority{}
	return preparedClientAuth{
		verifier:          &nodeClientHTTPVerifier{principal: principal},
		sequences:         sessionauth.NewSequenceWindow(),
		authority:         alwaysReady{},
		mutationAuthority: authority,
		trustHead:         staticTrustHead{},
	}
}

// hotActivationBody is a genesis request body; the fake owner compares bytes.
func hotActivationBody(t *testing.T, result string) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]string{"kind": "node.genesis-request.v2", "label": result})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

const hotBootstrapAuthorization = "Plainpost-Bootstrap-v1 AQEBAQEBAQEBAQEBAQEBAQ.AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI"

func hotGenesisRequest(body []byte) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/v1/bootstrap/genesis", bytes.NewReader(body))
	request.Header.Set("Authorization", hotBootstrapAuthorization)
	request.Header.Set("Content-Type", "application/json")
	// The bootstrap routes answer the version handshake first.
	return handshaken(request)
}

func postHotActivation(t *testing.T, address string, body []byte) int {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, "http://"+address+"/v1/bootstrap/genesis", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", hotBootstrapAuthorization)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(handshaken(request))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	return response.StatusCode
}

// hotActivationOwner is a fake genesis owner: the first body activates, the
// same body converges, any other is a conflict.
type hotActivationOwner struct {
	mu                sync.Mutex
	request           []byte
	accepted          bool
	alreadyActive     bool
	activationEntered chan<- struct{}
	releaseActivation <-chan struct{}
}

func (owner *hotActivationOwner) Configure(context.Context, nodeResources, config.Config) (bool, error) {
	return owner.alreadyActive, nil
}

func (owner *hotActivationOwner) Genesis(_ context.Context, _ enrollment.BootstrapCredential, body []byte) ([]byte, error) {
	if owner.activationEntered != nil {
		owner.activationEntered <- struct{}{}
	}
	if owner.releaseActivation != nil {
		<-owner.releaseActivation
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if !owner.accepted {
		owner.request = append([]byte(nil), body...)
		owner.accepted = true
		return []byte(`{"kind":"node.genesis-result.v1"}`), nil
	}
	if !bytes.Equal(owner.request, body) {
		return nil, enrollment.ErrConflict
	}
	return []byte(`{"kind":"node.genesis-result.v1"}`), nil
}

func (*hotActivationOwner) PresentNode(context.Context, enrollment.BootstrapCredential) ([]byte, error) {
	return nil, enrollment.ErrBootstrapUnavailable
}

type hotActivationRuntime struct {
	mu     sync.Mutex
	starts int
}

func (runtime *hotActivationRuntime) Run(ctx context.Context) error {
	runtime.mu.Lock()
	runtime.starts++
	runtime.mu.Unlock()
	<-ctx.Done()
	return nil
}

func (*hotActivationRuntime) Ready(context.Context) error        { return nil }
func (*hotActivationRuntime) ServingReady(context.Context) error { return nil }

// awaitStartCount waits up to 2 s for want starts: an activation's runtime
// starts on its own goroutine, just after the activation published.
func awaitStartCount(runtime *hotActivationRuntime, want int) int {
	deadline := time.Now().Add(2 * time.Second)
	for runtime.startCount() < want && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	return runtime.startCount()
}

func (runtime *hotActivationRuntime) startCount() int {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	return runtime.starts
}

type activationTestGate struct {
	mu     sync.Mutex
	closes int
}

func (*activationTestGate) Ready(context.Context) error { return nil }

func (gate *activationTestGate) Close() error {
	gate.mu.Lock()
	gate.closes++
	gate.mu.Unlock()
	return nil
}

func (gate *activationTestGate) closeCount() int {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.closes
}

func awaitActivationWork(t *testing.T, coordinator *activationCoordinator) {
	t.Helper()
	select {
	case <-coordinator.Work():
	case <-time.After(time.Second):
		t.Fatal("activation work was not scheduled")
	}
}

type failedCleanupGate struct {
	mu                 sync.Mutex
	calls              int
	readyErr, closeErr error
	cleanupContextLive bool
}

func (gate *failedCleanupGate) Ready(context.Context) error { return gate.readyErr }
func (gate *failedCleanupGate) CloseContext(ctx context.Context) error {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	gate.calls++
	_, bounded := ctx.Deadline()
	gate.cleanupContextLive = ctx.Err() == nil && bounded
	return gate.closeErr
}
func (gate *failedCleanupGate) Close() error { return gate.CloseContext(context.Background()) }

func TestInitializeActivatedNodeCloseFailureReturnsCleanupOwner(t *testing.T) {
	readyErr, closeErr := errors.New("initialization failed"), errors.New("cleanup owner active")
	gate := &failedCleanupGate{readyErr: readyErr, closeErr: closeErr}
	ctx, cancel := context.WithCancel(context.Background())
	started, err := initializeActivatedNode(ctx, activatedNodeDependencies{
		Startup: newStartupReadiness(), RuntimeCtx: context.Background(),
		RestoreGate: func(context.Context, nodeResources) restoreReadiness { cancel(); return gate },
	})
	if !errors.Is(err, context.Canceled) || !errors.Is(err, closeErr) {
		t.Fatalf("primary and cleanup errors not retained: %v", err)
	}
	if started.readinessToClose != gate || started.runtimeStopped != nil {
		t.Fatal("failed attempt lost owner or published runtime")
	}
	if gate.calls != 1 || !gate.cleanupContextLive {
		t.Fatal("cleanup did not use live bounded detached context")
	}
	gate.closeErr = nil
	if err := gate.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestArchitectureProbeFailedCloseGatesReplacementActivation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gate := &failedCleanupGate{readyErr: errors.New("readiness unavailable"), closeErr: errors.New("owner active")}
	runtime := &hotActivationRuntime{}
	activation := &hotActivationOwner{}
	servers := make(chan *http.Server, 3)
	done := make(chan error, 1)
	var factoryMu sync.Mutex
	factoryCalls := 0
	go func() {
		done <- runNodeWithActivationLifecycle(ctx, config.Config{EnrollmentEndpoint: "https://node.test:8443", ClientAddress: "client", AdminAddress: "admin", MetricsAddress: "metrics"},
			func(context.Context, config.Config) (nodeResources, error) {
				return nodeResources{runtime: runtime}, nil
			},
			func(server *http.Server, _ config.Config, _ bool) error {
				servers <- server
				<-ctx.Done()
				return http.ErrServerClosed
			},
			func(context.Context, nodeResources) restoreReadiness {
				factoryMu.Lock()
				defer factoryMu.Unlock()
				factoryCalls++
				if factoryCalls == 1 {
					return gate
				}
				return &activationTestGate{}
			}, false, activation, nil)
	}()
	var client *http.Server
	for range 3 {
		server := <-servers
		if server.Addr == "client" {
			client = server
		}
	}
	post := func() int {
		recorder := httptest.NewRecorder()
		client.Handler.ServeHTTP(recorder, hotGenesisRequest(hotActivationBody(t, "cleanup-retry")))
		return recorder.Code
	}
	if got := post(); got != http.StatusServiceUnavailable {
		t.Fatalf("first failed activation=%d", got)
	}
	if got := post(); got != http.StatusServiceUnavailable {
		t.Fatalf("live cleanup admitted replacement=%d", got)
	}
	factoryMu.Lock()
	calls := factoryCalls
	factoryMu.Unlock()
	if calls != 1 || runtime.startCount() != 0 {
		t.Fatal("replacement created while failed owner remained live")
	}
	gate.mu.Lock()
	gate.closeErr = nil
	gate.mu.Unlock()
	if got := post(); got != http.StatusOK {
		t.Fatalf("cleaned retry activation=%d", got)
	}
	factoryMu.Lock()
	calls = factoryCalls
	factoryMu.Unlock()
	if calls != 2 || awaitStartCount(runtime, 1) != 1 {
		t.Fatal("clean retry did not publish exactly once")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestArchitectureProbeTerminalManagerCloseGatesActivationAndBackends(t *testing.T) {
	gate, resources, journal, _, _ := terminalDescriptorReadiness(t)
	// Pin the existing constructor-error handoff: Ready cannot publish, so the
	// real activation cleanup is the first caller into manager descriptor close.
	gate.initializationErr = errors.New("injected failed initialization")
	attachments := &closeProbeAttachments{}
	runtime := &hotActivationRuntime{}
	resources.attachments = attachments
	resources.runtime = runtime
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	servers := make(chan *http.Server, 3)
	done := make(chan error, 1)
	var factoryMu sync.Mutex
	factoryCalls := 0
	go func() {
		done <- runNodeWithActivationLifecycle(ctx, config.Config{EnrollmentEndpoint: "https://node.test:8443", ClientAddress: "client", AdminAddress: "admin", MetricsAddress: "metrics"},
			func(context.Context, config.Config) (nodeResources, error) { return resources, nil },
			func(server *http.Server, _ config.Config, _ bool) error {
				servers <- server
				<-ctx.Done()
				return http.ErrServerClosed
			},
			func(context.Context, nodeResources) restoreReadiness {
				factoryMu.Lock()
				defer factoryMu.Unlock()
				factoryCalls++
				if factoryCalls == 1 {
					return gate
				}
				return &activationTestGate{}
			}, false, &hotActivationOwner{}, nil)
	}()
	var client *http.Server
	for range 3 {
		server := <-servers
		if server.Addr == "client" {
			client = server
		}
	}
	for attempt := 0; attempt < 3; attempt++ {
		recorder := httptest.NewRecorder()
		client.Handler.ServeHTTP(recorder, hotGenesisRequest(hotActivationBody(t, "terminal-cleanup")))
		if recorder.Code != http.StatusServiceUnavailable {
			t.Errorf("attempt %d replaced terminal cleanup owner: status=%d", attempt, recorder.Code)
		}
	}
	factoryMu.Lock()
	calls := factoryCalls
	factoryMu.Unlock()
	if calls != 1 || runtime.startCount() != 0 {
		t.Errorf("terminal cleanup admitted replacement: factories=%d runtime=%d", calls, runtime.startCount())
	}
	cancel()
	if err := <-done; !errors.Is(err, journal.failure) {
		t.Errorf("shutdown erased terminal manager error: %v", err)
	}
	if attachments.count() != 0 {
		t.Error("terminal manager failure permitted backend Close")
	}
	if err := resources.repository.Ready(context.Background()); err != nil {
		t.Error("terminal manager failure closed real repository")
	}
	if journal.count() != 1 {
		t.Errorf("activation/shutdown repeated descriptor teardown %d times", journal.count())
	}
}

// The upkeep loop (trust head watch, Central link) runs for the life of the
// runtime context, started only once client auth is published.
func TestInitializeActivatedNodeStartsTheUpkeepLoopWithTheRuntimeContext(t *testing.T) {
	auth := &deferredClientAuth{}
	deferredAPI := newDeferredNodeClientAPI()
	runtimeCtx, cancelRuntime := context.WithCancel(context.Background())
	defer cancelRuntime()
	following := make(chan context.Context, 1)
	prepared := preparedClientAuth{
		verifier:          &nodeClientHTTPVerifier{},
		sequences:         sessionauth.NewSequenceWindow(),
		authority:         alwaysReady{},
		mutationAuthority: &nodeClientAssemblyAuthority{},
		trustHead:         staticTrustHead{},
		follow: func(ctx context.Context) {
			auth.mu.RLock()
			published, _ := auth.verifier.(*nodeClientHTTPVerifier)
			auth.mu.RUnlock()
			if published == nil {
				t.Error("upkeep loop started before client auth was published")
			}
			following <- ctx
		},
	}
	runtime := &recordingRuntime{}
	started, err := initializeActivatedNode(context.Background(), activatedNodeDependencies{
		Resources:         nodeResources{runtime: runtime, clientAPI: newNodeClientAPI(nodeClientAPIDependencies{}), repository: &nodepostgres.Repository{}, secretStore: &secrets.PostgresSecretStore{}},
		RestoreGate:       func(context.Context, nodeResources) restoreReadiness { return &activationTestGate{} },
		ConfigureAuth:     true,
		ClientAuth:        auth,
		DeferredAPI:       deferredAPI,
		BaseAdmission:     newStartupReadiness(),
		RuntimeCtx:        runtimeCtx,
		Startup:           newStartupReadiness(),
		PrepareClientAuth: func(context.Context, nodeResources, config.Config) (preparedClientAuth, error) { return prepared, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case ctx := <-following:
		cancelRuntime()
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("upkeep loop context did not end with the runtime")
		}
	case <-time.After(time.Second):
		t.Fatal("upkeep loop was not started")
	}
	select {
	case <-started.runtimeStopped:
	case <-time.After(time.Second):
		t.Fatal("runtime did not stop")
	}
}
