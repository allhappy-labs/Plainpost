package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/httpserver"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// cellTestPKI is a cell CA with one process certificate (server and client
// use, for 127.0.0.1) in files, and a certificate from another CA.
type cellTestPKI struct {
	cfg     config.CellListenerConfig
	cell    tls.Certificate
	foreign tls.Certificate
	roots   *x509.CertPool
}

func newCellTestCA(t *testing.T, name string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certificate, key
}

func issueCellTestCertificate(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, serial int64) ([]byte, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "cell-process"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return der, key
}

func writeCellTestPEM(t *testing.T, path, kind string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newCellTestPKI(t *testing.T) cellTestPKI {
	t.Helper()
	dir := t.TempDir()
	ca, caKey := newCellTestCA(t, "cell-ca")
	foreignCA, foreignKey := newCellTestCA(t, "foreign-ca")
	pki := cellTestPKI{
		cfg:   config.CellListenerConfig{Address: "127.0.0.1:0", CertFile: filepath.Join(dir, "cell.pem"), KeyFile: filepath.Join(dir, "cell-key.pem"), ClientCAFile: filepath.Join(dir, "cell-ca.pem")},
		roots: x509.NewCertPool(),
	}
	pki.roots.AddCert(ca)
	writeCellTestPEM(t, pki.cfg.ClientCAFile, "CERTIFICATE", ca.Raw)
	der, key := issueCellTestCertificate(t, ca, caKey, 2)
	writeCellTestPEM(t, pki.cfg.CertFile, "CERTIFICATE", der)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	writeCellTestPEM(t, pki.cfg.KeyFile, "PRIVATE KEY", keyDER)
	pki.cell = tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	foreignDER, foreignLeafKey := issueCellTestCertificate(t, foreignCA, foreignKey, 3)
	pki.foreign = tls.Certificate{Certificate: [][]byte{foreignDER}, PrivateKey: foreignLeafKey}
	return pki
}

// startCellListenerForTest serves handler on the cell listener and returns
// its https URL.
func startCellListenerForTest(t *testing.T, cell config.CellListenerConfig, handler http.Handler) string {
	t.Helper()
	server, listener, err := newCellServer(config.Config{CellListener: cell}, handler)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return "https://" + server.Addr
}

// A client without a certificate, with one from another CA, or offering
// only TLS 1.2 never gets a response from the cell listener; a process with
// a cell certificate is served.
func TestCellListenerRefusesClientsWithoutACellCertificate(t *testing.T) {
	pki := newCellTestPKI(t)
	reached := 0
	var reachedMu sync.Mutex
	address := startCellListenerForTest(t, pki.cfg, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		reachedMu.Lock()
		reached++
		reachedMu.Unlock()
		writer.WriteHeader(http.StatusNoContent)
	}))
	refused := map[string]*tls.Config{
		"no certificate": {RootCAs: pki.roots},
		"another CA":     {RootCAs: pki.roots, Certificates: []tls.Certificate{pki.foreign}},
		"TLS 1.2":        {RootCAs: pki.roots, Certificates: []tls.Certificate{pki.cell}, MaxVersion: tls.VersionTLS12},
	}
	for name, tlsConfig := range refused {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsConfig}}
			response, err := client.Get(address + "/v1/status")
			if err == nil {
				_ = response.Body.Close()
				t.Fatalf("%s got a response %d", name, response.StatusCode)
			}
		})
	}
	reachedMu.Lock()
	if reached != 0 {
		t.Fatalf("handler reached %d times by refused clients", reached)
	}
	reachedMu.Unlock()
	transport, err := newCellTransport(pki.cfg)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: transport}
	response, err := client.Get(address + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent || response.TLS == nil || response.TLS.Version != tls.VersionTLS13 {
		t.Fatalf("cell process = %d %+v; want 204 over TLS 1.3", response.StatusCode, response.TLS)
	}
}

// The cell transport ignores environment proxies, trusts only the cell CA
// (never the system roots) and speaks TLS 1.3 only.
func TestCellTransportTrustsOnlyTheCellCA(t *testing.T) {
	pki := newCellTestPKI(t)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	roundTripper, err := newCellTransport(pki.cfg)
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := roundTripper.(*http.Transport)
	if !ok {
		t.Fatalf("cell transport is %T, want *http.Transport", roundTripper)
	}
	if transport.Proxy != nil {
		t.Fatal("the cell transport honours environment proxies")
	}
	tlsConfig := transport.TLSClientConfig
	if tlsConfig == nil || tlsConfig.RootCAs == nil || tlsConfig.MinVersion != tls.VersionTLS13 || tlsConfig.InsecureSkipVerify || tlsConfig.GetClientCertificate == nil {
		t.Fatalf("cell TLS = %+v; want TLS 1.3, the cell CA as roots and the process certificate", tlsConfig)
	}
	// The process certificate is presented through its reloader.
	if presented, err := tlsConfig.GetClientCertificate(&tls.CertificateRequestInfo{}); err != nil || !bytes.Equal(presented.Certificate[0], pki.cell.Certificate[0]) {
		t.Fatalf("presented certificate = %v; want the process certificate", err)
	}
	// A server whose certificate does not chain to the cell CA is refused.
	other := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) }))
	defer other.Close()
	client := &http.Client{Timeout: 5 * time.Second, Transport: transport}
	if response, err := client.Get(other.URL); err == nil {
		_ = response.Body.Close()
		t.Fatal("the cell transport accepted a server outside the cell CA")
	}
	for name, broken := range map[string]config.CellListenerConfig{
		"missing key pair": {CertFile: filepath.Join(t.TempDir(), "missing"), KeyFile: pki.cfg.KeyFile, ClientCAFile: pki.cfg.ClientCAFile},
		"CA without PEM":   {CertFile: pki.cfg.CertFile, KeyFile: pki.cfg.KeyFile, ClientCAFile: pki.cfg.KeyFile},
	} {
		if _, err := newCellTransport(broken); err == nil {
			t.Fatalf("%s: newCellTransport accepted it", name)
		}
	}
}

// cellBootstrapProbe is a tenant node's bootstrap that always refuses the
// credential (each refusal counts against the source), and counts calls.
type cellBootstrapProbe struct {
	mu       sync.Mutex
	presents int
}

func (probe *cellBootstrapProbe) PresentNode(context.Context, enrollment.BootstrapCredential) ([]byte, error) {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	probe.presents++
	return nil, enrollment.ErrBootstrapUnavailable
}

func (probe *cellBootstrapProbe) Genesis(context.Context, enrollment.BootstrapCredential, []byte) ([]byte, error) {
	return nil, enrollment.ErrBootstrapUnavailable
}

func (probe *cellBootstrapProbe) count() int {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	return probe.presents
}

func cellBootstrapAuthorization() string {
	return "Plainpost-Bootstrap-v1 " + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 16)) + "." + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
}

// cellSeen records what a tenant node's handler saw.
type cellSeen struct {
	mu      sync.Mutex
	headers []http.Header
	clients []netip.Addr
}

func (seen *cellSeen) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		address, _ := httpserver.CellClientAddress(request.Context())
		seen.mu.Lock()
		seen.headers = append(seen.headers, request.Header.Clone())
		seen.clients = append(seen.clients, address)
		seen.mu.Unlock()
		next.ServeHTTP(writer, request)
	})
}

func (seen *cellSeen) last() (http.Header, netip.Addr) {
	seen.mu.Lock()
	defer seen.mu.Unlock()
	if len(seen.headers) == 0 {
		return nil, netip.Addr{}
	}
	return seen.headers[len(seen.headers)-1], seen.clients[len(seen.clients)-1]
}

// newLocalTenantRegistry is a registry that runs record locally, its node
// serving the real client surface over probe (bootstrap and its limiters).
func newLocalTenantRegistry(t *testing.T, record tenant.Record, probe *cellBootstrapProbe, seen *cellSeen) *tenantRegistry {
	t.Helper()
	lease := newRegistryTestLease()
	registry := newRegistryForTest(t, registryTestDirectory{record.Origin: record}, &registryTestNodes{}, func(settings *tenantRegistryConfig) {
		settings.LeaseOf = func(tenant.ID) (nodesync.ProcessLease, bool) { return lease, true }
		settings.NewNode = func(_ context.Context, dependencies tenantNodeDependencies) (*tenantNode, error) {
			node := newTenantNodeShell(context.Background(), dependencies.Record, config.Config{})
			node.handler = seen.wrap(httpserver.NewClient(httpserver.Dependencies{NodeBootstrap: probe}))
			node.shutdown = func(context.Context) error { return nil }
			return node, nil
		}
	})
	ctx := context.Background()
	registry.apply(ctx, []nodepostgres.TenantRuntimeClaim{{Tenant: record.ID, Fence: 1}})
	registry.reconcileOnce(ctx)
	if _, local := registry.Local(record.ID); !local {
		t.Fatal("the tenant is not local")
	}
	return registry
}

func presentFrom(handler http.Handler, host, remote string, headers http.Header) int {
	request := httptest.NewRequest(http.MethodPost, "/v1/bootstrap/enrollment-presentation", nil)
	request.Host = host
	request.RemoteAddr = remote
	for key, values := range headers {
		request.Header[key] = append([]string(nil), values...)
	}
	request.Header.Set("Authorization", cellBootstrapAuthorization())
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, handshaken(request))
	return response.Code
}

// Two processes: the device reaches process A's client listener, A proxies
// to the holder B over the cell listener, and B's bootstrap limiter counts
// the device's own address, not A's. Another device behind A is not limited
// by the first one's failures.
func TestProxiedRequestCarriesTheClientAddress(t *testing.T) {
	pki := newCellTestPKI(t)
	record := registryTestRecord(t, "a-1.tail0000.ts.net")
	probe := &cellBootstrapProbe{}
	seen := &cellSeen{}
	holder := newLocalTenantRegistry(t, record, probe, seen)
	holderURL := startCellListenerForTest(t, pki.cfg, cellHandler(holder))
	transport, err := newCellTransport(pki.cfg)
	if err != nil {
		t.Fatal(err)
	}
	proxying := newRegistryForTest(t, registryTestDirectory{record.Origin: record}, &registryTestNodes{}, func(settings *tenantRegistryConfig) {
		settings.HolderOf = func(context.Context, tenant.ID) (string, bool, error) { return holderURL, true, nil }
		settings.Transport = transport
		settings.Self = "https://127.0.0.1:1"
	})
	client := clientCellHeaders(proxying, false)
	const failures = 8
	for range failures {
		if code := presentFrom(client, "a-1.tail0000.ts.net", "198.51.100.7:5000", nil); code != http.StatusNotFound {
			t.Fatalf("proxied presentation = %d, want 404", code)
		}
	}
	headers, address := seen.last()
	if address != netip.MustParseAddr("198.51.100.7") {
		t.Fatalf("holder saw cell client address %v, want the device's 198.51.100.7", address)
	}
	if len(headers.Values(cellHopHeader)) != 0 || len(headers.Values(cellClientHeader)) != 0 {
		t.Fatalf("the tenant handler saw cell headers %v", headers)
	}
	if got := probe.count(); got != failures {
		t.Fatalf("presentations = %d, want %d", got, failures)
	}
	// The device is now limited on the holder; another device behind the
	// same proxy is not.
	presentFrom(client, "a-1.tail0000.ts.net", "198.51.100.7:5001", nil)
	if got := probe.count(); got != failures {
		t.Fatalf("presentations after the device's limit = %d, want %d", got, failures)
	}
	presentFrom(client, "a-1.tail0000.ts.net", "203.0.113.20:6000", nil)
	if got := probe.count(); got != failures+1 {
		t.Fatalf("presentations for another device = %d, want %d (lumped under the proxy)", got, failures+1)
	}
}

// A device that sends the cell headers to the client listener gains
// nothing: the headers are stripped, whatever their case and however often
// repeated, the request is routed as any other (a local tenant serves it, a
// remote one is proxied with the device's real address) and the limiter
// keys on RemoteAddr.
func TestClientListenerIgnoresSpoofedCellHeaders(t *testing.T) {
	record := registryTestRecord(t, "a-1.tail0000.ts.net")
	spoofed := http.Header{
		cellHopHeader:           {"1", "1"},
		"plainpost-cell-hop":    {"1"},
		cellClientHeader:        {"203.0.113.50"},
		"PLAINPOST-CELL-CLIENT": {"203.0.113.51", "203.0.113.52"},
	}
	t.Run("local tenant", func(t *testing.T) {
		probe := &cellBootstrapProbe{}
		seen := &cellSeen{}
		registry := newLocalTenantRegistry(t, record, probe, seen)
		client := clientCellHeaders(registry, false)
		for attempt := range 8 {
			headers := spoofed.Clone()
			headers.Set(cellClientHeader, netip.AddrFrom4([4]byte{203, 0, 113, byte(100 + attempt)}).String())
			presentFrom(client, "a-1.tail0000.ts.net", "198.51.100.7:5000", headers)
		}
		headers, address := seen.last()
		if address.IsValid() {
			t.Fatalf("a client listener request set the cell client address %v", address)
		}
		for key := range headers {
			if http.CanonicalHeaderKey(key) == cellHopHeader || http.CanonicalHeaderKey(key) == cellClientHeader {
				t.Fatalf("the tenant handler saw %s", key)
			}
		}
		presentFrom(client, "a-1.tail0000.ts.net", "198.51.100.7:5000", spoofed)
		if got := probe.count(); got != 8 {
			t.Fatalf("presentations = %d; the spoofed addresses escaped the RemoteAddr limit", got)
		}
	})
	t.Run("remote tenant", func(t *testing.T) {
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
		client := clientCellHeaders(registry, false)
		if code := presentFrom(client, "a-1.tail0000.ts.net", "198.51.100.7:5000", spoofed); code != http.StatusTeapot {
			t.Fatalf("a device request with a spoofed hop = %d; want it proxied (418)", code)
		}
		mu.Lock()
		defer mu.Unlock()
		if hop, client := got.Values(cellHopHeader), got.Values(cellClientHeader); len(hop) != 1 || hop[0] != "1" || len(client) != 1 || client[0] != "198.51.100.7" {
			t.Fatalf("holder saw hop %q and client %q; want one hop and the device's RemoteAddr", hop, client)
		}
	})
}

// On the cell listener a hop's Plainpost-Cell-Client is the client address
// only when it is exactly one IP address (a 4in6 address is unmapped); a
// missing, repeated or malformed one falls back to RemoteAddr (the
// proxying process), so the request is still served and still limited. No
// request that reached the cell listener is proxied again.
func TestCellListenerFallsBackOnAMalformedClientAddress(t *testing.T) {
	var got []netip.Addr
	var hopped []bool
	handler := cellHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		address, _ := httpserver.CellClientAddress(request.Context())
		got = append(got, address)
		hopped = append(hopped, cellHopped(request.Context()))
		if len(request.Header.Values(cellClientHeader)) != 0 || len(request.Header.Values(cellHopHeader)) != 0 {
			t.Errorf("cell headers reached the registry: %v", request.Header)
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	cases := []struct {
		name   string
		header http.Header
		want   netip.Addr
	}{
		{"ipv4", http.Header{cellHopHeader: {"1"}, cellClientHeader: {"198.51.100.7"}}, netip.MustParseAddr("198.51.100.7")},
		{"ipv6", http.Header{cellHopHeader: {"1"}, cellClientHeader: {"2001:db8::7"}}, netip.MustParseAddr("2001:db8::7")},
		{"4in6", http.Header{cellHopHeader: {"1"}, cellClientHeader: {"::ffff:198.51.100.7"}}, netip.MustParseAddr("198.51.100.7")},
		{"lower-case keys", http.Header{"plainpost-cell-hop": {"1"}, "plainpost-cell-client": {"198.51.100.7"}}, netip.MustParseAddr("198.51.100.7")},
		{"no hop", http.Header{cellClientHeader: {"198.51.100.7"}}, netip.Addr{}},
		{"missing", http.Header{cellHopHeader: {"1"}}, netip.Addr{}},
		{"empty", http.Header{cellHopHeader: {"1"}, cellClientHeader: {""}}, netip.Addr{}},
		{"not an address", http.Header{cellHopHeader: {"1"}, cellClientHeader: {"device"}}, netip.Addr{}},
		{"with a port", http.Header{cellHopHeader: {"1"}, cellClientHeader: {"198.51.100.7:80"}}, netip.Addr{}},
		{"a list", http.Header{cellHopHeader: {"1"}, cellClientHeader: {"198.51.100.7, 198.51.100.8"}}, netip.Addr{}},
		{"repeated", http.Header{cellHopHeader: {"1"}, cellClientHeader: {"198.51.100.7", "198.51.100.8"}}, netip.Addr{}},
		{"repeated across case", http.Header{cellHopHeader: {"1"}, cellClientHeader: {"198.51.100.7"}, "plainpost-cell-client": {"198.51.100.8"}}, netip.Addr{}},
		{"zoned", http.Header{cellHopHeader: {"1"}, cellClientHeader: {"fe80::1%eth0"}}, netip.Addr{}},
		{"padded", http.Header{cellHopHeader: {"1"}, cellClientHeader: {" 198.51.100.7"}}, netip.Addr{}},
	}
	for _, testCase := range cases {
		got, hopped = nil, nil
		request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
		request.RemoteAddr = "10.0.0.1:40000"
		for key, values := range testCase.header {
			request.Header[key] = values
		}
		handler.ServeHTTP(httptest.NewRecorder(), request)
		if len(got) != 1 || got[0] != testCase.want || !hopped[0] {
			t.Fatalf("%s: cell client %v hopped %v; want %v and a hop", testCase.name, got, hopped, testCase.want)
		}
	}
}

// Without the cell listener (transitional, until Task 12 requires it) the
// client listener is still the cell path: a hop arriving there is not
// proxied again, but its Plainpost-Cell-Client is never trusted.
func TestClientListenerWithoutACellListenerKeepsTheHop(t *testing.T) {
	var hopped bool
	var address netip.Addr
	handler := clientCellHeaders(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		hopped = cellHopped(request.Context())
		address, _ = httpserver.CellClientAddress(request.Context())
		writer.WriteHeader(http.StatusNoContent)
	}), true)
	request := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	request.Header["plainpost-cell-hop"] = []string{"1"}
	request.Header.Set(cellClientHeader, "198.51.100.7")
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if !hopped || address.IsValid() {
		t.Fatalf("legacy hop: hopped %v, client %v; want a hop and no client address", hopped, address)
	}
}

// The cell listener needs its whole configuration; a key pair or CA that
// cannot be read is a startup error, never a listener without client
// certificates.
func TestCellServerRefusesAnIncompleteConfiguration(t *testing.T) {
	pki := newCellTestPKI(t)
	for name, cell := range map[string]config.CellListenerConfig{
		"no address":       {CertFile: pki.cfg.CertFile, KeyFile: pki.cfg.KeyFile, ClientCAFile: pki.cfg.ClientCAFile},
		"missing CA":       {Address: "127.0.0.1:0", CertFile: pki.cfg.CertFile, KeyFile: pki.cfg.KeyFile, ClientCAFile: filepath.Join(t.TempDir(), "missing")},
		"missing key pair": {Address: "127.0.0.1:0", CertFile: pki.cfg.KeyFile, KeyFile: pki.cfg.KeyFile, ClientCAFile: pki.cfg.ClientCAFile},
	} {
		if server, _, err := newCellServer(config.Config{CellListener: cell}, http.NotFoundHandler()); err == nil {
			_ = server.Close()
			t.Fatalf("%s: newCellServer accepted it", name)
		}
	}
	if _, _, err := newCellServer(config.Config{CellListener: pki.cfg}, nil); err == nil {
		t.Fatal("newCellServer accepted a nil handler")
	}
}
