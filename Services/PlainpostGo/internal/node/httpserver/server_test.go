package httpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
)

func TestBootstrapPresentationWrongCredentialMatchesUnavailableStates(t *testing.T) {
	local, descriptor, credential := bootstrapHTTPIdentity(t)
	cases := map[string]struct {
		mutateState      func(*enrollment.InstallationState)
		mutateDescriptor func(*enrollment.BootstrapDescriptor)
		mutateCredential func(*enrollment.BootstrapCredential)
		includeHeader    bool
	}{
		"missing credential": {includeHeader: false},
		"wrong credential": {includeHeader: true, mutateCredential: func(value *enrollment.BootstrapCredential) {
			value.Capability[0] ^= 1
		}},
		"unbound": {includeHeader: true, mutateState: func(state *enrollment.InstallationState) {
			state.Bootstrap = nil
		}},
		"identity mismatch": {includeHeader: true, mutateDescriptor: func(value *enrollment.BootstrapDescriptor) {
			other, err := enrollment.GenerateIdentity(bytes.NewReader(bytes.Repeat([]byte{33}, 256)))
			if err != nil {
				t.Fatal(err)
			}
			value.NodeDeviceID = other.NodeID
			value.SigningKeyDigest = sha256.Sum256(other.Public().SigningPublic)
		}},
		"active": {includeHeader: true, mutateState: func(state *enrollment.InstallationState) {
			state.Active = &enrollment.ActiveState{NodeID: local.NodeID}
			state.Bootstrap.Consumed = true
		}},
		"consumed": {includeHeader: true, mutateState: func(state *enrollment.InstallationState) {
			state.Bootstrap.Consumed = true
		}},
	}
	var firstCode int
	var firstBody []byte
	var firstHeaders http.Header
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			state := enrollment.InstallationState{Revision: 7, Identity: local, Bootstrap: bootstrapHTTPBinding(descriptor)}
			candidateDescriptor, candidateCredential := descriptor, credential
			if testCase.mutateState != nil {
				testCase.mutateState(&state)
			}
			if testCase.mutateDescriptor != nil {
				testCase.mutateDescriptor(&candidateDescriptor)
			}
			if testCase.mutateCredential != nil {
				testCase.mutateCredential(&candidateCredential)
			}
			service, err := enrollment.NewEnrollmentService(&bootstrapHTTPStore{state: state}, descriptor.CanonicalOrigin)
			if err != nil {
				t.Fatal(err)
			}
			handler := NewClient(Dependencies{NodeBootstrap: bootstrapHTTPServicePresenter{service: service, descriptor: candidateDescriptor}})
			request := httptest.NewRequest(http.MethodPost, bootstrapPresentationPath, nil)
			request.RemoteAddr = "192.0.2.10:4000"
			if testCase.includeHeader {
				request.Header.Set("Authorization", bootstrapHTTPAuthorization(candidateCredential))
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusNotFound {
				t.Fatalf("unavailable status=%d", response.Code)
			}
			if firstBody == nil {
				firstCode, firstBody, firstHeaders = response.Code, append([]byte(nil), response.Body.Bytes()...), response.Header().Clone()
			} else if response.Code != firstCode || !bytes.Equal(response.Body.Bytes(), firstBody) || !reflect.DeepEqual(response.Header(), firstHeaders) {
				t.Fatal("bootstrap unavailable state produced a distinguishable response")
			}
		})
	}
}

func TestBootstrapPresentationSuccessIsTheNodePresentation(t *testing.T) {
	local, descriptor, credential := bootstrapHTTPIdentity(t)
	service, err := enrollment.NewEnrollmentService(&bootstrapHTTPStore{state: enrollment.InstallationState{Revision: 1, Identity: local, Bootstrap: bootstrapHTTPBinding(descriptor)}}, descriptor.CanonicalOrigin)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewClient(Dependencies{NodeBootstrap: bootstrapHTTPServicePresenter{service: service, descriptor: descriptor}})
	for attempt := 0; attempt < 2; attempt++ {
		request := httptest.NewRequest(http.MethodPost, bootstrapPresentationPath, nil)
		request.RemoteAddr = "192.0.2.20:4000"
		request.Header.Set("Authorization", bootstrapHTTPAuthorization(credential))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("presentation status=%d headers=%v", response.Code, response.Header())
		}
		var document map[string]string
		if json.Unmarshal(response.Body.Bytes(), &document) != nil || document["kind"] != enrollment.NodePresentationKind || document["purpose"] != enrollment.BootstrapPurposeGenesis {
			t.Fatalf("presentation body = %s", response.Body)
		}
		for _, secret := range [][]byte{credential.Capability[:]} {
			if bytes.Contains(response.Body.Bytes(), []byte(base64.RawURLEncoding.EncodeToString(secret))) {
				t.Fatal("presentation reflected the capability")
			}
		}
	}
}

func TestBootstrapPresentationValidCredentialDownstreamFailureIsGeneric503(t *testing.T) {
	_, _, credential := bootstrapHTTPIdentity(t)
	handler := NewClient(Dependencies{NodeBootstrap: &fakeNodeBootstrap{presentErr: errors.New("store unavailable")}})
	request := httptest.NewRequest(http.MethodPost, bootstrapPresentationPath, nil)
	request.Header.Set("Authorization", bootstrapHTTPAuthorization(credential))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	wantBody := "{\"type\":\"about:blank\",\"status\":503}\n"
	if response.Code != http.StatusServiceUnavailable || response.Body.String() != wantBody || response.Header().Get("Cache-Control") != "" {
		t.Fatalf("downstream failure status=%d body=%q", response.Code, response.Body.String())
	}
}

func TestBootstrapPresentationRejectsNonemptyBodyAndNoncanonicalAuthorization(t *testing.T) {
	_, _, credential := bootstrapHTTPIdentity(t)
	valid := bootstrapHTTPAuthorization(credential)
	for name, mutate := range map[string]func(*http.Request){
		"wrong scheme": func(request *http.Request) {
			request.Header.Set("Authorization", "Bearer "+strings.TrimPrefix(valid, bootstrapAuthorizationScheme+" "))
		},
		"padded capability": func(request *http.Request) { request.Header.Set("Authorization", valid+"=") },
		"multiple values":   func(request *http.Request) { request.Header.Add("Authorization", valid) },
		"oversized header": func(request *http.Request) {
			request.Header.Set("Authorization", strings.Repeat("x", maxBootstrapAuthorizationBytes+1))
		},
		"nonempty body": func(request *http.Request) {
			request.Body = http.NoBody
			request.ContentLength = 1
		},
		"unknown body length": func(request *http.Request) { request.ContentLength = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			node := &fakeNodeBootstrap{}
			handler := NewClient(Dependencies{NodeBootstrap: node})
			request := httptest.NewRequest(http.MethodPost, bootstrapPresentationPath, nil)
			request.Header.Set("Authorization", valid)
			mutate(request)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusNotFound || node.presents != 0 || response.Header().Get("Cache-Control") != "" {
				t.Fatalf("invalid bootstrap request status=%d calls=%d", response.Code, node.presents)
			}
		})
	}
	handler := NewClient(Dependencies{NodeBootstrap: &fakeNodeBootstrap{}})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, bootstrapPresentationPath, nil))
	if response.Code != http.StatusMethodNotAllowed || response.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("wrong bootstrap method status=%d allow=%q", response.Code, response.Header().Get("Allow"))
	}
}

func TestBootstrapPresentationFailedSourceLimiterIsBoundedAndIndistinguishable(t *testing.T) {
	_, _, credential := bootstrapHTTPIdentity(t)
	valid := bootstrapHTTPAuthorization(credential)
	wrong := credential
	wrong.Capability[0] ^= 1
	node := &fakeNodeBootstrap{presentErr: enrollment.ErrBootstrapUnavailable}
	handler := NewClient(Dependencies{NodeBootstrap: node})
	var body []byte
	for attempt := 0; attempt < bootstrapFailuresPerWindow+1; attempt++ {
		request := httptest.NewRequest(http.MethodPost, bootstrapPresentationPath, nil)
		request.RemoteAddr = "192.0.2.30:5000"
		request.Header.Set("Authorization", bootstrapHTTPAuthorization(wrong))
		if attempt == bootstrapFailuresPerWindow {
			request.Header.Set("Authorization", valid)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Fatalf("limited response %d status=%d", attempt, response.Code)
		}
		if body == nil {
			body = append([]byte(nil), response.Body.Bytes()...)
		} else if !bytes.Equal(body, response.Body.Bytes()) {
			t.Fatal("limiter made bootstrap unavailable response distinguishable")
		}
	}
	if node.presents != bootstrapFailuresPerWindow {
		t.Fatalf("presenter calls after source limit = %d, want %d", node.presents, bootstrapFailuresPerWindow)
	}
}

func TestTheCentralActivationRouteIsGone(t *testing.T) {
	handler := NewClient(Dependencies{Ready: func(context.Context) error { return nil }})
	assertStatus(t, handler, http.MethodPost, "/v1/activate", "", http.StatusNotFound)
}

func TestHealthIsProcessLivenessAndReadinessUsesAggregate(t *testing.T) {
	h := NewClient(Dependencies{Ready: func(context.Context) error { return errors.New("not enrolled") }})
	assertStatus(t, h, http.MethodGet, "/healthz", "", http.StatusOK)
	assertStatus(t, h, http.MethodGet, "/readyz", "", http.StatusServiceUnavailable)
}

func TestClientAPIRunsOnlyAfterReadinessAndAuthentication(t *testing.T) {
	called := false
	authenticated := false
	handler := NewClient(Dependencies{
		Ready: func(context.Context) error { return nil },
		ClientAPI: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			called = true
			writer.WriteHeader(http.StatusNoContent)
		}),
		Authenticate: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				authenticated = true
				next.ServeHTTP(writer, request)
			})
		},
	})
	request := httptest.NewRequest(http.MethodGet, "/v1/messages", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || !called || !authenticated {
		t.Fatalf("status=%d called=%t authenticated=%t", response.Code, called, authenticated)
	}
}

func TestClientAPIDoesNotEnterAuthenticationBeforeRestoreReadiness(t *testing.T) {
	authenticated, dispatched := false, false
	handler := NewClient(Dependencies{
		Ready:     func(context.Context) error { return errors.New("restore gate unavailable") },
		ClientAPI: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { dispatched = true }),
		Authenticate: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				authenticated = true
				next.ServeHTTP(writer, request)
			})
		},
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("unverified-body")))
	if response.Code != http.StatusServiceUnavailable || authenticated || dispatched {
		t.Fatalf("status=%d authenticated=%t dispatched=%t", response.Code, authenticated, dispatched)
	}
}

func TestClientUsesBaseAdmissionGateWhilePublishedAuthorityReadinessRecovers(t *testing.T) {
	called := false
	handler := NewClient(Dependencies{
		Ready:          func(context.Context) error { return errors.New("authority has not completed a fresh check") },
		AdmissionReady: func(context.Context) error { return nil },
		ClientAPI: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			called = true
			writer.WriteHeader(http.StatusNoContent)
		}),
		Authenticate: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { next.ServeHTTP(writer, request) })
		},
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/private", nil))
	if response.Code != http.StatusNoContent || !called {
		t.Fatalf("first authority recovery request = %d/%t, want authenticated dispatch despite false published readiness", response.Code, called)
	}
	assertStatus(t, handler, http.MethodGet, "/readyz", "", http.StatusServiceUnavailable)
}

func TestSurfacesAreIsolatedAndHaveNoDebugRoutes(t *testing.T) {
	client := NewClient(Dependencies{Ready: func(context.Context) error { return nil }})
	admin := NewAdmin(Dependencies{Ready: func(context.Context) error { return nil }})
	metrics := NewMetrics(MetricsOptions{})
	assertStatus(t, client, http.MethodGet, "/metrics", "", http.StatusNotFound)
	assertStatus(t, admin, http.MethodGet, "/debug/pprof", "", http.StatusNotFound)
	assertStatus(t, metrics, http.MethodGet, "/healthz", "", http.StatusNotFound)
	assertStatus(t, metrics, http.MethodGet, "/metrics", "", http.StatusOK)
}

func TestProbeRoutesRejectWrongMethodsAndOversizedBodies(t *testing.T) {
	h := NewClient(Dependencies{Ready: func(context.Context) error { return nil }})
	assertStatus(t, h, http.MethodPost, "/healthz", "", http.StatusMethodNotAllowed)
	assertStatus(t, h, http.MethodGet, "/unknown", "", http.StatusNotFound)
	assertStatus(t, h, http.MethodGet, "/healthz", strings.Repeat("x", MaxBodyBytes+1), http.StatusRequestEntityTooLarge)
}

func TestReadinessIsTimeBound(t *testing.T) {
	h := NewClient(Dependencies{
		ReadinessTimeout: 10 * time.Millisecond,
		Ready: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
	})
	start := time.Now()
	assertStatus(t, h, http.MethodGet, "/readyz", "", http.StatusServiceUnavailable)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("readiness took %s", elapsed)
	}
}

func assertStatus(t *testing.T, handler http.Handler, method, path, body string, want int) {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != want {
		t.Fatalf("%s %s status = %d, want %d: %s", method, path, response.Code, want, response.Body.String())
	}
}

// bootstrapHTTPServicePresenter presents through the real enrollment service.
type bootstrapHTTPServicePresenter struct {
	service    *enrollment.EnrollmentService
	descriptor enrollment.BootstrapDescriptor
}

func (presenter bootstrapHTTPServicePresenter) PresentNode(ctx context.Context, credential enrollment.BootstrapCredential) ([]byte, error) {
	return presenter.service.PresentNode(ctx, presenter.descriptor, credential)
}

func (presenter bootstrapHTTPServicePresenter) Genesis(context.Context, enrollment.BootstrapCredential, []byte) ([]byte, error) {
	return nil, enrollment.ErrBootstrapUnavailable
}

type bootstrapHTTPStore struct {
	mu    sync.Mutex
	state enrollment.InstallationState
}

func (store *bootstrapHTTPStore) Load(context.Context) (enrollment.InstallationState, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	result := store.state
	if store.state.Bootstrap != nil {
		binding := *store.state.Bootstrap
		result.Bootstrap = &binding
	}
	if store.state.Active != nil {
		active := *store.state.Active
		result.Active = &active
	}
	return result, nil
}

func (store *bootstrapHTTPStore) LoadOrInitialize(context.Context) (enrollment.InstallationState, error) {
	return store.Load(context.Background())
}

func (store *bootstrapHTTPStore) BindBootstrap(context.Context, uint64, enrollment.BootstrapState) (enrollment.InstallationState, error) {
	return enrollment.InstallationState{}, enrollment.ErrConflict
}

func bootstrapHTTPIdentity(t *testing.T) (enrollment.Identity, enrollment.BootstrapDescriptor, enrollment.BootstrapCredential) {
	t.Helper()
	local, err := enrollment.GenerateIdentity(bytes.NewReader(bytes.Repeat([]byte{31}, 256)))
	if err != nil {
		t.Fatal(err)
	}
	id := enrollment.BootstrapCapabilityID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	var credential enrollment.BootstrapCredential
	copy(credential.CapabilityID[:], id[:])
	for index := range credential.Capability {
		credential.Capability[index] = 0xa5
	}
	verifier, err := enrollment.BootstrapCapabilityVerifier(id, credential.Capability[:])
	if err != nil {
		t.Fatal(err)
	}
	descriptor := enrollment.BootstrapDescriptor{CanonicalOrigin: "https://node.tailnet.ts.net:18443", NodeDeviceID: local.NodeID, SigningKeyDigest: sha256.Sum256(local.Public().SigningPublic), CapabilityID: id, CapabilityVerifier: verifier, Purpose: enrollment.BootstrapPurposeGenesis}
	return local, descriptor, credential
}

func bootstrapHTTPBinding(descriptor enrollment.BootstrapDescriptor) *enrollment.BootstrapState {
	value := descriptor.Binding()
	return &value
}

func bootstrapHTTPAuthorization(credential enrollment.BootstrapCredential) string {
	return bootstrapAuthorizationScheme + " " + base64.RawURLEncoding.EncodeToString(credential.CapabilityID[:]) + "." + base64.RawURLEncoding.EncodeToString(credential.Capability[:])
}

// NewMetrics writes the process line, the runtime's metrics, then the extra
// lines.
func TestMetricsWritesRuntimeThenExtraLines(t *testing.T) {
	metrics := NewMetrics(MetricsOptions{Extra: func() []byte { return []byte("plainpost_node_tenant_erase_overdue{stage=\"key\"} 2\n") }})
	recorder := httptest.NewRecorder()
	metrics.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK || !strings.HasPrefix(body, "plainpost_sync_node_process_up 1\n# HELP go_goroutines ") || !strings.HasSuffix(body, "\nplainpost_node_tenant_erase_overdue{stage=\"key\"} 2\n") {
		t.Fatalf("metrics = %d %q", recorder.Code, body)
	}
	for _, line := range []string{"go_goroutines ", "go_heap_objects_bytes ", "go_gc_cycles_total ", "go_gc_pause_seconds_bucket{le=\"+Inf\"} ", "go_gc_pause_seconds_count ", "go_sched_latency_seconds_sum "} {
		if !strings.Contains(body, "\n"+line) {
			t.Fatalf("metrics lack %q:\n%s", line, body)
		}
	}
}

// pprof is served only when enabled, only on the metrics listener.
func TestMetricsServesPprofOnlyWhenEnabled(t *testing.T) {
	off := NewMetrics(MetricsOptions{})
	on := NewMetrics(MetricsOptions{Pprof: true})
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/heap", "/debug/pprof/goroutine", "/debug/pprof/cmdline", "/debug/pprof/symbol"} {
		assertStatus(t, off, http.MethodGet, path, "", http.StatusNotFound)
		assertStatus(t, on, http.MethodGet, path, "", http.StatusOK)
	}
	assertStatus(t, on, http.MethodGet, "/metrics", "", http.StatusOK)
	assertStatus(t, on, http.MethodPost, "/metrics", "", http.StatusMethodNotAllowed)
	assertStatus(t, on, http.MethodGet, "/healthz", "", http.StatusNotFound)
	assertStatus(t, on, http.MethodGet, "/metrics/extra", "", http.StatusNotFound)
	client := NewClient(Dependencies{Ready: func(context.Context) error { return nil }})
	admin := NewAdmin(Dependencies{Ready: func(context.Context) error { return nil }})
	for _, handler := range []http.Handler{client, admin} {
		assertStatus(t, handler, http.MethodGet, "/debug/pprof/", "", http.StatusNotFound)
	}
}

// distinctBucketAddresses returns three addresses the limiters count apart.
func distinctBucketAddresses(*testing.T) (netip.Addr, netip.Addr, netip.Addr) {
	return netip.MustParseAddr("198.51.100.1"), netip.MustParseAddr("198.51.100.2"), netip.MustParseAddr("198.51.100.3")
}

// The bootstrap presentation and genesis limiters key on the cell client
// address when the cell listener set one (a proxied device), else on
// RemoteAddr: devices behind one proxying process are not lumped together,
// and a device's own failures count against it however it arrived.
func TestBootstrapLimitersKeyOnTheCellClientAddress(t *testing.T) {
	device, other, proxyAddr := distinctBucketAddresses(t)
	proxy := netip.AddrPortFrom(proxyAddr, 40000).String()
	cases := []struct {
		name  string
		path  string
		body  []byte
		calls func(*fakeNodeBootstrap) int
	}{
		{"presentation", bootstrapPresentationPath, nil, func(node *fakeNodeBootstrap) int { return node.presents }},
		{"genesis", bootstrapGenesisPath, []byte(`{"kind":"node.genesis-request.v2"}`), func(node *fakeNodeBootstrap) int { return node.geneses }},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			node := &fakeNodeBootstrap{presentErr: enrollment.ErrBootstrapUnavailable, genesisErr: enrollment.ErrBootstrapUnavailable}
			handler := NewClient(Dependencies{NodeBootstrap: node})
			send := func(remote string, cell netip.Addr) {
				var body io.Reader
				if testCase.body != nil {
					body = bytes.NewReader(testCase.body)
				}
				request := httptest.NewRequest(http.MethodPost, "https://node.example"+testCase.path, body)
				request.Header.Set("Authorization", nodeBootstrapAuthorization())
				if testCase.body != nil {
					request.Header.Set("Content-Type", "application/json")
				}
				request.RemoteAddr = remote
				if cell.IsValid() {
					request = request.WithContext(WithCellClientAddress(request.Context(), cell))
				}
				handler.ServeHTTP(httptest.NewRecorder(), request)
			}
			for range bootstrapFailuresPerWindow {
				send(proxy, device)
			}
			if got := testCase.calls(node); got != bootstrapFailuresPerWindow {
				t.Fatalf("calls = %d, want %d", got, bootstrapFailuresPerWindow)
			}
			// The device is limited, through the proxy or directly.
			send(proxy, device)
			send(netip.AddrPortFrom(device, 5000).String(), netip.Addr{})
			if got := testCase.calls(node); got != bootstrapFailuresPerWindow {
				t.Fatalf("calls after the device's limit = %d, want %d", got, bootstrapFailuresPerWindow)
			}
			// Another device behind the same proxy is not, nor is the proxy itself.
			send(proxy, other)
			send(proxy, netip.Addr{})
			if got := testCase.calls(node); got != bootstrapFailuresPerWindow+2 {
				t.Fatalf("calls for another device and the proxy = %d, want %d", got, bootstrapFailuresPerWindow+2)
			}
		})
	}
}

// A Node still starting checked no credential, so its answers don't spend the
// source's failure budget: once it has started, the same source is served.
func TestBootstrapNotStartedDoesNotSpendTheFailureBudget(t *testing.T) {
	node := &fakeNodeBootstrap{presentErr: enrollment.ErrBootstrapNotStarted}
	handler := NewClient(Dependencies{NodeBootstrap: node})
	present := func() *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, bootstrapPresentationPath, nil)
		request.RemoteAddr = "192.0.2.31:5000"
		request.Header.Set("Authorization", nodeBootstrapAuthorization())
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	for attempt := 0; attempt < 4*bootstrapFailuresPerWindow; attempt++ {
		if response := present(); response.Code != http.StatusNotFound {
			t.Fatalf("starting response %d status=%d, want 404", attempt, response.Code)
		}
	}
	node.presentErr = nil
	if response := present(); response.Code != http.StatusOK {
		t.Fatalf("started response status=%d, want 200: the source was locked out", response.Code)
	}
	if node.presents != 4*bootstrapFailuresPerWindow+1 {
		t.Fatalf("presenter calls = %d, want every request to reach it", node.presents)
	}
}
