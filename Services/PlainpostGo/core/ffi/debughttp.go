package ffi

import (
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// The DebugStartHTTPFixture server (debugHooks only): a scripted plaintext HTTP server inside the core on
// 127.0.0.1, and this core's provider HTTP client pointed at it, so the bridge tests can script OAuth token
// refreshes and Graph answers on macOS and the iOS simulator. A debug core's provider client always goes
// through fixtureTransport; with no fixture running it is the real transport.

type httpFixture struct {
	id       int64
	listener net.Listener
	server   *http.Server

	mu       sync.Mutex
	routes   map[string][]api.DebugHTTPFixtureAnswer // host+path → answers still to give (the last repeats)
	requests []api.DebugHTTPFixtureRequest
}

type httpFixtures struct {
	mu     sync.Mutex
	nextID int64
	byID   map[int64]*httpFixture
	active atomic.Pointer[httpFixture]
	// trusted is the provider transport with the test certificates' roots (DebugTrustCertificate), used
	// instead of the real one when it is set.
	trusted atomic.Pointer[http.Transport]
}

// fixtureTransport sends a request to the active fixture, rewritten to http://127.0.0.1:<port>/<host><path>,
// or through base (trusted, once a test certificate was added) when none runs.
type fixtureTransport struct {
	base    http.RoundTripper
	fixture *atomic.Pointer[httpFixture]
	trusted *atomic.Pointer[http.Transport]
}

func (t fixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	fixture := t.fixture.Load()
	if fixture == nil {
		if trusted := t.trusted.Load(); trusted != nil {
			return trusted.RoundTrip(request)
		}
		return t.base.RoundTrip(request)
	}
	rewritten := request.Clone(request.Context())
	rewritten.URL = &url.URL{Scheme: "http", Host: fixture.listener.Addr().String(), Path: "/" + request.URL.Host + request.URL.Path, RawQuery: request.URL.RawQuery}
	rewritten.Host = ""
	return t.base.RoundTrip(rewritten)
}

// install routes a debug core's provider client through the fixtures, trusting the test certificates added before
// this core opened.
func (f *httpFixtures) install(deps *providerDeps) {
	deps.http = &http.Client{Transport: fixtureTransport{base: deps.transport, fixture: &f.active, trusted: &f.trusted}}
	f.trustProviderRoots(deps.transport)
}

// trustProviderRoots makes the provider client use a copy of base trusting the provider connections' roots (the
// system's and every test certificate, provider.TLSConfig), or leaves it as it is when no test added one.
func (f *httpFixtures) trustProviderRoots(base *http.Transport) {
	roots := provider.TLSConfig("").RootCAs
	if roots == nil || base == nil {
		return
	}
	trusted := base.Clone()
	trusted.TLSClientConfig.RootCAs = roots
	f.mu.Lock()
	previous := f.trusted.Swap(trusted)
	f.mu.Unlock()
	if previous != nil {
		previous.CloseIdleConnections()
	}
}

func (c *core) startHTTPFixture(request api.DebugStartHTTPFixture) api.ResponseEnvelope {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return errorResponse(api.CoreErrorCodeInternal, "fixture listen: "+err.Error())
	}
	fixture := &httpFixture{listener: listener, routes: map[string][]api.DebugHTTPFixtureAnswer{}}
	for _, route := range request.Routes {
		fixture.routes[route.Host+route.Path] = append([]api.DebugHTTPFixtureAnswer(nil), route.Answers...)
	}
	fixture.server = &http.Server{Handler: http.HandlerFunc(fixture.serve)}
	c.http.mu.Lock()
	if c.http.byID == nil {
		c.http.byID = map[int64]*httpFixture{}
	}
	c.http.nextID++
	fixture.id = c.http.nextID
	c.http.byID[fixture.id] = fixture
	c.http.mu.Unlock()
	go func() { _ = fixture.server.Serve(listener) }()
	c.http.active.Store(fixture)
	return okResponse(api.Result{DebugHTTPFixtureStarted: &api.DebugHTTPFixtureStarted{FixtureID: fixture.id}})
}

func (f *httpFixture) serve(w http.ResponseWriter, request *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
	host, path, _ := strings.Cut(strings.TrimPrefix(request.URL.Path, "/"), "/")
	path = "/" + path
	record := api.DebugHTTPFixtureRequest{Host: host, Path: path}
	if bearer, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer "); ok {
		record.Bearer = &bearer
	}
	if form, err := url.ParseQuery(string(body)); err == nil && form.Get("refresh_token") != "" {
		refresh := form.Get("refresh_token")
		record.RefreshToken = &refresh
	}
	f.mu.Lock()
	f.requests = append(f.requests, record)
	answers := f.routes[host+path]
	var answer *api.DebugHTTPFixtureAnswer
	if len(answers) > 0 {
		first := answers[0]
		answer = &first
		if len(answers) > 1 {
			f.routes[host+path] = answers[1:]
		}
	}
	f.mu.Unlock()
	if answer == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	contentType := "application/json"
	if answer.ContentType != nil {
		contentType = *answer.ContentType
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(int(answer.Status))
	if answer.Body != nil {
		_, _ = io.WriteString(w, *answer.Body)
	}
}

func (c *core) reportHTTPFixture(request api.DebugHTTPFixtureReport) api.ResponseEnvelope {
	c.http.mu.Lock()
	fixture := c.http.byID[request.FixtureID]
	if fixture != nil && request.Stop != nil && *request.Stop {
		delete(c.http.byID, request.FixtureID)
	}
	c.http.mu.Unlock()
	if fixture == nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "no running HTTP fixture has this fixtureID")
	}
	fixture.mu.Lock()
	requests := append([]api.DebugHTTPFixtureRequest{}, fixture.requests...)
	fixture.mu.Unlock()
	if request.Stop != nil && *request.Stop {
		c.http.active.CompareAndSwap(fixture, nil)
		_ = fixture.server.Close()
	}
	return okResponse(api.Result{DebugHTTPFixtureReportResult: &api.DebugHTTPFixtureReportResult{Requests: requests}})
}

func (f *httpFixtures) stopAll() {
	f.mu.Lock()
	fixtures := f.byID
	f.byID = nil
	f.mu.Unlock()
	f.active.Store(nil)
	for _, fixture := range fixtures {
		_ = fixture.server.Close()
	}
	if trusted := f.trusted.Load(); trusted != nil {
		trusted.CloseIdleConnections()
	}
}
