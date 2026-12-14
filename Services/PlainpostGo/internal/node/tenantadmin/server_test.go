package tenantadmin

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
)

const testOrigin = "https://abcdefghijklmnop.eu.sync.plainpost.dev:443"

// testPKI is a CA with a server certificate for 127.0.0.1 and a client
// certificate, plus a second CA with its own client certificate.
type testPKI struct {
	dir                       string
	serverCert, serverKey, ca string
	clientCert, foreignClient tls.Certificate
	roots                     *x509.CertPool
}

func newTestCA(t *testing.T, name string) (*x509.Certificate, *ecdsa.PrivateKey) {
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

func issueTestCertificate(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, serial int64, usage x509.ExtKeyUsage) ([]byte, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "leaf"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return der, key
}

func writePEM(t *testing.T, path, kind string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func tlsCertificate(t *testing.T, der []byte, key *ecdsa.PrivateKey) tls.Certificate {
	t.Helper()
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func newTestPKI(t *testing.T) testPKI {
	t.Helper()
	dir := t.TempDir()
	ca, caKey := newTestCA(t, "admin-ca")
	foreign, foreignKey := newTestCA(t, "foreign-ca")
	pki := testPKI{dir: dir, serverCert: filepath.Join(dir, "server.pem"), serverKey: filepath.Join(dir, "server-key.pem"), ca: filepath.Join(dir, "ca.pem"), roots: x509.NewCertPool()}
	pki.roots.AddCert(ca)
	writePEM(t, pki.ca, "CERTIFICATE", ca.Raw)
	serverDER, serverKey := issueTestCertificate(t, ca, caKey, 2, x509.ExtKeyUsageServerAuth)
	writePEM(t, pki.serverCert, "CERTIFICATE", serverDER)
	keyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, pki.serverKey, "PRIVATE KEY", keyDER)
	clientDER, clientKey := issueTestCertificate(t, ca, caKey, 3, x509.ExtKeyUsageClientAuth)
	pki.clientCert = tlsCertificate(t, clientDER, clientKey)
	foreignDER, foreignClientKey := issueTestCertificate(t, foreign, foreignKey, 4, x509.ExtKeyUsageClientAuth)
	pki.foreignClient = tlsCertificate(t, foreignDER, foreignClientKey)
	return pki
}

func (pki testPKI) config() config.TenantAdminConfig {
	return config.TenantAdminConfig{Address: "127.0.0.1:0", CertFile: pki.serverCert, KeyFile: pki.serverKey, ClientCAFile: pki.ca}
}

func (pki testPKI) client(certificates []tls.Certificate, maxVersion uint16) *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pki.roots, Certificates: certificates, MaxVersion: maxVersion}}}
}

func startTestListener(t *testing.T, pki testPKI, handler http.Handler) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	server, err := Listen(ctx, pki.config(), handler)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return server.Addr
}

// countingHandler records whether any request reached it.
type countingHandler struct {
	mu      sync.Mutex
	reached int
	next    http.Handler
}

func (h *countingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.reached++
	h.mu.Unlock()
	h.next.ServeHTTP(w, r)
}

func (h *countingHandler) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reached
}

// §15 isolation: only a client certificate from the configured CA reaches
// the admin API.
func TestAdminListenerRefusesClientsWithoutACertificate(t *testing.T) {
	pki := newTestPKI(t)
	handler := &countingHandler{next: newHandler(&fakeBackend{t: t}, fakeDirectory{}, tenantkeystest.NewEphemeral(), nil, time.Now)}
	address := startTestListener(t, pki, handler)
	target := "https://" + address + "/admin/v1/tenants/" + tenant.NewID().String()
	for name, client := range map[string]*http.Client{
		"no certificate":      pki.client(nil, 0),
		"another CA's client": pki.client([]tls.Certificate{pki.foreignClient}, 0),
	} {
		response, err := client.Get(target)
		if err == nil {
			body, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()
			t.Errorf("%s: got %d %q; want the handshake refused", name, response.StatusCode, body)
		}
	}
	// Plain HTTP on the TLS port: never an admin response.
	connection, err := net.DialTimeout("tcp", address, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(connection, "GET /admin/v1/tenants/"+tenant.NewID().String()+" HTTP/1.1\r\nHost: admin\r\n\r\n")
	reply, _ := io.ReadAll(bufio.NewReader(connection))
	_ = connection.Close()
	if bytes.Contains(reply, []byte("node-admin")) {
		t.Fatalf("plain HTTP got an admin response: %q", reply)
	}
	if handler.count() != 0 {
		t.Fatalf("%d requests reached the handler without a valid client certificate", handler.count())
	}
	response, err := pki.client([]tls.Certificate{pki.clientCert}, 0).Get(target)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNotFound || string(body) != `{"code":"not_found","kind":"node-admin.problem.v1"}` {
		t.Fatalf("authorized GET of an unknown tenant = %d %q", response.StatusCode, body)
	}
	if handler.count() != 1 {
		t.Fatalf("handler reached %d times, want 1", handler.count())
	}
}

func TestAdminListenerRequiresTLS13(t *testing.T) {
	pki := newTestPKI(t)
	handler := &countingHandler{next: http.NotFoundHandler()}
	address := startTestListener(t, pki, handler)
	_, err := pki.client([]tls.Certificate{pki.clientCert}, tls.VersionTLS12).Get("https://" + address + "/admin/v1/tenants")
	if err == nil {
		t.Fatal("a TLS 1.2 client reached the admin listener")
	}
	if handler.count() != 0 {
		t.Fatal("a TLS 1.2 request reached the handler")
	}
}

func TestListenRefusesMissingFiles(t *testing.T) {
	pki := newTestPKI(t)
	for name, cfg := range map[string]config.TenantAdminConfig{
		"no address":  {CertFile: pki.serverCert, KeyFile: pki.serverKey, ClientCAFile: pki.ca},
		"no CA":       {Address: "127.0.0.1:0", CertFile: pki.serverCert, KeyFile: pki.serverKey, ClientCAFile: filepath.Join(pki.dir, "missing.pem")},
		"CA not PEM":  {Address: "127.0.0.1:0", CertFile: pki.serverCert, KeyFile: pki.serverKey, ClientCAFile: pki.serverKey},
		"no key pair": {Address: "127.0.0.1:0", CertFile: pki.ca, KeyFile: pki.serverKey, ClientCAFile: pki.ca},
	} {
		if server, err := Listen(context.Background(), cfg, http.NotFoundHandler()); err == nil {
			_ = server.Close()
			t.Errorf("%s: Listen succeeded", name)
		}
	}
}

// fakeBackend is the tenant store, key and installation side of the
// handler, recording every call in order.
type fakeBackend struct {
	t         *testing.T
	mu        sync.Mutex
	calls     []string
	record    tenant.Record
	records   map[tenant.ID]tenant.Record
	erasures  map[tenant.ID]nodepostgres.TenantErasure
	verifier  []byte
	eraseErrs []error

	createErr, putErr, installErr, loadErr, deleteErr, scheduleErr error
	active                                                         bool
}

func (f *fakeBackend) call(name string) {
	f.mu.Lock()
	f.calls = append(f.calls, name)
	f.mu.Unlock()
}

func (f *fakeBackend) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeBackend) CreateTenant(_ context.Context, origin string) (tenant.Record, error) {
	f.call("create")
	if f.createErr != nil {
		return tenant.Record{}, f.createErr
	}
	f.record = tenant.Record{ID: tenant.NewID(), Origin: origin, Lifecycle: tenant.Active, CreatedAt: time.Date(2026, 10, 27, 12, 0, 0, 123, time.UTC)}
	if f.records == nil {
		f.records = map[tenant.ID]tenant.Record{}
	}
	f.records[f.record.ID] = f.record
	return f.record, nil
}

// SetTenantLifecycle refuses as plainpost_set_tenant_lifecycle does.
func (f *fakeBackend) SetTenantLifecycle(_ context.Context, id tenant.ID, to tenant.Lifecycle) error {
	f.call("lifecycle:" + string(to))
	record, found := f.records[id]
	switch {
	case !found:
		return nodepostgres.ErrTenantNotFound
	case record.Installation:
		return nodepostgres.ErrInstallationTenant
	case record.Lifecycle == tenant.Erasing && to != tenant.Erasing:
		return nodepostgres.ErrTenantErasing
	}
	record.Lifecycle = to
	f.records[id] = record
	return nil
}

// SetTenantLifecycleAndSchedule refuses as the two directory functions do,
// in one transaction: scheduleErr fails it after the lifecycle write, and
// nothing changes.
func (f *fakeBackend) SetTenantLifecycleAndScheduleUnlessSuspended(ctx context.Context, id tenant.ID, to tenant.Lifecycle, pausesAt, erasesAt *time.Time) error {
	if record, found := f.records[id]; found && record.Lifecycle == tenant.Suspended {
		return nil
	}
	return f.SetTenantLifecycleAndSchedule(ctx, id, to, pausesAt, erasesAt)
}

func (f *fakeBackend) SetTenantLifecycleAndSchedule(_ context.Context, id tenant.ID, to tenant.Lifecycle, pausesAt, erasesAt *time.Time) error {
	f.call("lifecycle-and-schedule:" + string(to))
	record, found := f.records[id]
	switch {
	case !found:
		return nodepostgres.ErrTenantNotFound
	case record.Installation:
		return nodepostgres.ErrInstallationTenant
	case record.Lifecycle == tenant.Erasing:
		return nodepostgres.ErrTenantErasing
	case f.scheduleErr != nil:
		return f.scheduleErr
	}
	record.Lifecycle, record.PausesAt, record.ErasesAt = to, pausesAt, erasesAt
	f.records[id] = record
	return nil
}

// RequestTenantErase writes the receipt and the erasing lifecycle as
// plainpost_request_tenant_erase does; eraseErrs fail the first calls.
func (f *fakeBackend) RequestTenantErase(_ context.Context, id tenant.ID, now time.Time) (nodepostgres.TenantErasure, error) {
	f.call("request-erase")
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.eraseErrs) > 0 {
		err := f.eraseErrs[0]
		f.eraseErrs = f.eraseErrs[1:]
		return nodepostgres.TenantErasure{}, err
	}
	record, found := f.records[id]
	if found && record.Installation {
		return nodepostgres.TenantErasure{}, nodepostgres.ErrInstallationTenant
	}
	if erasure, ok := f.erasures[id]; ok {
		return erasure, nil
	}
	if !found {
		return nodepostgres.TenantErasure{}, nodepostgres.ErrTenantNotFound
	}
	record.Lifecycle = tenant.Erasing
	f.records[id] = record
	if f.erasures == nil {
		f.erasures = map[tenant.ID]nodepostgres.TenantErasure{}
	}
	erasure := nodepostgres.TenantErasure{Tenant: id, Phase: nodepostgres.TenantEraseRequested, RequestedAt: now, ProviderDeadline: now.Add(nodepostgres.TenantEraseProviderWindow)}
	f.erasures[id] = erasure
	return erasure, nil
}

func (f *fakeBackend) ConfirmTenantKeyDestroyed(_ context.Context, id tenant.ID, now time.Time) (nodepostgres.TenantErasure, error) {
	f.call("key-destroyed")
	f.mu.Lock()
	defer f.mu.Unlock()
	erasure, ok := f.erasures[id]
	if !ok {
		return nodepostgres.TenantErasure{}, nodepostgres.ErrTenantNotFound
	}
	if erasure.Phase == nodepostgres.TenantEraseRequested || erasure.Phase == nodepostgres.TenantEraseWorkersStopped {
		return nodepostgres.TenantErasure{}, nodepostgres.ErrEraseNotDrained
	}
	if erasure.KeyDestroyConfirmedAt == nil {
		erasure.KeyDestroyConfirmedAt = &now
		f.erasures[id] = erasure
	}
	return erasure, nil
}

func (f *fakeBackend) TenantErasure(_ context.Context, id tenant.ID) (nodepostgres.TenantErasure, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	erasure, ok := f.erasures[id]
	return erasure, ok, nil
}

// TenantErasuresInPhase lists as plainpost_tenant_erasures_in_phase does,
// for receipts that carry a tenant.
func (f *fakeBackend) TenantErasuresInPhase(_ context.Context, phase nodepostgres.TenantErasePhase, limit int) ([]nodepostgres.TenantErasure, error) {
	f.call("erasures-in-phase")
	f.mu.Lock()
	defer f.mu.Unlock()
	var listed []nodepostgres.TenantErasure
	for _, erasure := range f.erasures {
		if erasure.Phase == phase && !erasure.Tenant.IsZero() {
			listed = append(listed, erasure)
		}
	}
	slices.SortFunc(listed, func(a, b nodepostgres.TenantErasure) int {
		if c := a.RequestedAt.Compare(b.RequestedAt); c != 0 {
			return c
		}
		return strings.Compare(a.Tenant.String(), b.Tenant.String())
	})
	if len(listed) > limit {
		listed = listed[:limit]
	}
	return listed, nil
}

func (f *fakeBackend) PutBootstrapVerifier(ctx context.Context, wire []byte) error {
	f.call("verifier")
	if id, ok := tenant.IDFrom(ctx); !ok || id != f.record.ID {
		f.t.Errorf("PutBootstrapVerifier context tenant = %v, %t", id, ok)
	}
	if f.putErr != nil {
		return f.putErr
	}
	f.verifier = append([]byte(nil), wire...)
	return nil
}

func (f *fakeBackend) installation(ctx context.Context, id tenant.ID, initialize bool) (enrollment.InstallationState, error) {
	if got, ok := tenant.IDFrom(ctx); !ok || got != id {
		f.t.Errorf("installation context tenant = %v, %t; want %v", got, ok, id)
	}
	if initialize {
		f.call("installation")
		if f.installErr != nil {
			return enrollment.InstallationState{}, f.installErr
		}
	} else if f.loadErr != nil {
		return enrollment.InstallationState{}, f.loadErr
	}
	identity, err := enrollment.GenerateIdentity(nil)
	if err != nil {
		f.t.Fatal(err)
	}
	state := enrollment.InstallationState{Revision: 1, Identity: identity}
	if f.active {
		state.Active = &enrollment.ActiveState{}
	}
	return state, nil
}

func (f *fakeBackend) ByID(_ context.Context, id tenant.ID) (tenant.Record, bool, error) {
	record, found := f.records[id]
	return record, found, nil
}

// ByHost finds the record whose origin is host, as
// plainpost_tenant_record_by_host does.
func (f *fakeBackend) ByHost(_ context.Context, host string) (tenant.Record, bool, error) {
	f.call("by-host")
	for _, record := range f.records {
		if !record.Installation && record.Origin == host {
			return record, true, nil
		}
	}
	return tenant.Record{}, false, nil
}

// fakeDirectory forgets nothing; directoryCalls records Forget calls.
type fakeDirectory struct{ forgets *[]string }

func (d fakeDirectory) Forget(id tenant.ID) {
	if d.forgets != nil {
		*d.forgets = append(*d.forgets, "forget")
	}
}

func (d fakeDirectory) ForgetHost(origin string) {
	if d.forgets != nil {
		*d.forgets = append(*d.forgets, "forget-host:"+origin)
	}
}

// scriptedKeys fails Create or Destroy on request and records calls.
type scriptedKeys struct {
	tenantkeys.Provider
	backend               *fakeBackend
	createErr, destroyErr error
	destroys              int
}

func (k *scriptedKeys) Create(ctx context.Context, id tenant.ID) error {
	k.backend.call("keys-create")
	if k.createErr != nil {
		return k.createErr
	}
	return k.Provider.Create(ctx, id)
}

func (k *scriptedKeys) Destroy(ctx context.Context, id tenant.ID) error {
	k.backend.call("keys-destroy")
	k.destroys++
	if k.destroyErr != nil {
		return k.destroyErr
	}
	return k.Provider.Destroy(ctx, id)
}

func newFakeHandler(t *testing.T, backend *fakeBackend, keys *scriptedKeys, forgets *[]string) *handler {
	t.Helper()
	backend.t = t
	if keys == nil {
		keys = &scriptedKeys{Provider: tenantkeystest.NewEphemeral()}
	}
	keys.backend = backend
	h := newHandler(backend, fakeDirectory{forgets: forgets}, keys, backend.installation, func() time.Time { return time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC) })
	h.directoryReader = backend
	h.rollbackRetry = time.Millisecond
	h.rollbackBound = 200 * time.Millisecond
	return h
}

func serve(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	return recorder
}

func createBody(origin string) string {
	return `{"kind":"node-admin.tenant-create.v1","origin":"` + origin + `"}`
}

func TestAdminCreateReturnsTheBootstrapAndTenant(t *testing.T) {
	backend := &fakeBackend{}
	var forgets []string
	h := newFakeHandler(t, backend, nil, &forgets)
	var notified []tenant.ID
	h.created = func(id tenant.ID) { notified = append(notified, id) }
	response := serve(h, http.MethodPost, "/admin/v1/tenants", createBody(testOrigin))
	if response.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", response.Code, response.Body)
	}
	// The process is told once, with the new tenant, so it claims it at once.
	if len(notified) != 1 || notified[0] != backend.record.ID {
		t.Fatalf("Created calls = %v, want [%s]", notified, backend.record.ID)
	}
	if got := strings.Join(backend.callList(), ","); got != "create,keys-create,installation,verifier" {
		t.Fatalf("calls = %s", got)
	}
	if len(forgets) == 0 || forgets[0] != "forget-host:"+testOrigin {
		t.Fatalf("directory calls = %v; want ForgetHost(origin) first", forgets)
	}
	if response.Header().Get("Content-Type") != "application/json" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers = %v", response.Header())
	}
	var created struct {
		Bootstrap json.RawMessage `json:"bootstrap"`
		Kind      string          `json:"kind"`
		Tenant    json.RawMessage `json:"tenant"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	wantTenant := `{"createdAt":"2026-10-27T12:00:00Z","genesisComplete":false,"id":"` + backend.record.ID.String() + `","kind":"node-admin.tenant.v1","lifecycle":"active","origin":"` + testOrigin + `"}`
	if created.Kind != "node-admin.tenant-created.v1" || string(created.Tenant) != wantTenant {
		t.Fatalf("created = %s", response.Body)
	}
	// The bootstrap is the v3 profile object, field for field, and the
	// stored verifier is its pair.
	var profile map[string]string
	if err := json.Unmarshal(created.Bootstrap, &profile); err != nil {
		t.Fatal(err)
	}
	if profile["kind"] != "sync-node.bootstrap-profile.v3" || profile["purpose"] != "genesis" || profile["canonicalOrigin"] != testOrigin || len(profile) != 7 {
		t.Fatalf("bootstrap = %s", created.Bootstrap)
	}
	descriptor, err := enrollment.DecodeBootstrapDescriptor(backend.verifier)
	if err != nil || descriptor.CapabilityID.String() != profile["capabilityID"] || descriptor.NodeDeviceID.String() != profile["nodeDeviceID"] {
		t.Fatalf("stored verifier = %+v, %v", descriptor, err)
	}
	// The bootstrap is the Server Setup file's bytes, in the frozen v3 key
	// order the apps' decoder requires (SyncNodeBootstrapProfile.decode);
	// the rest of the body is canonical JSON.
	frozen := `{"capability":"` + profile["capability"] + `","capabilityID":"` + profile["capabilityID"] + `","canonicalOrigin":"` + profile["canonicalOrigin"] + `","kind":"` + profile["kind"] + `","nodeDeviceID":"` + profile["nodeDeviceID"] + `","purpose":"` + profile["purpose"] + `","signingKeyDigest":"` + profile["signingKeyDigest"] + `"}`
	if string(created.Bootstrap) != frozen {
		t.Fatalf("bootstrap = %s; want the v3 file bytes %s", created.Bootstrap, frozen)
	}
	rest := bytes.Replace(response.Body.Bytes(), created.Bootstrap, []byte(`{}`), 1)
	assertCanonicalJSON(t, rest)
	assertCanonicalJSON(t, created.Tenant)
}

func assertCanonicalJSON(t *testing.T, body []byte) {
	t.Helper()
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatal(err)
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(canonical, body) {
		t.Fatalf("body is not canonical JSON:\n got %s\nwant %s", body, canonical)
	}
}

func TestAdminCreateRefusesBadRequests(t *testing.T) {
	for name, body := range map[string]string{
		"empty":             "",
		"not json":          "{",
		"wrong kind":        `{"kind":"node-admin.tenant.v1","origin":"` + testOrigin + `"}`,
		"unknown field":     `{"kind":"node-admin.tenant-create.v1","origin":"` + testOrigin + `","x":1}`,
		"missing origin":    `{"kind":"node-admin.tenant-create.v1"}`,
		"two values":        createBody(testOrigin) + "{}",
		"uppercase origin":  createBody("https://ABCDEFGHIJKLMNOP.eu.sync.plainpost.dev:443"),
		"no port":           createBody("https://abcdefghijklmnop.eu.sync.plainpost.dev"),
		"path":              createBody(testOrigin + "/"),
		"http":              createBody("http://abcdefghijklmnop.eu.sync.plainpost.dev:443"),
		"ip literal":        createBody("https://10.0.0.1:443"),
		"reserved suffix":   createBody("https://node.local:443"),
		"oversized":         `{"kind":"node-admin.tenant-create.v1","origin":"` + strings.Repeat("a", 8192) + `"}`,
		"origin not string": `{"kind":"node-admin.tenant-create.v1","origin":1}`,
		"uppercase name":    `{"KIND":"node-admin.tenant-create.v1","origin":"` + testOrigin + `"}`,
		"mixed-case name":   `{"kind":"node-admin.tenant-create.v1","Origin":"` + testOrigin + `"}`,
		"duplicate kind":    `{"kind":"node-admin.tenant-create.v1","kind":"node-admin.tenant-create.v1","origin":"` + testOrigin + `"}`,
		"duplicate origin":  `{"kind":"node-admin.tenant-create.v1","origin":"https://other.eu.sync.plainpost.dev:443","origin":"` + testOrigin + `"}`,
		"null origin":       `{"kind":"node-admin.tenant-create.v1","origin":null}`,
	} {
		backend := &fakeBackend{}
		response := serve(newFakeHandler(t, backend, nil, nil), http.MethodPost, "/admin/v1/tenants", body)
		if response.Code != http.StatusBadRequest || response.Body.String() != `{"code":"invalid_request","kind":"node-admin.problem.v1"}` {
			t.Errorf("%s: %d %s", name, response.Code, response.Body)
		}
		if calls := backend.callList(); len(calls) != 0 {
			t.Errorf("%s: calls %v", name, calls)
		}
	}
}

func TestAdminCreateSameOriginIs409(t *testing.T) {
	backend := &fakeBackend{createErr: nodepostgres.ErrTenantExists}
	response := serve(newFakeHandler(t, backend, nil, nil), http.MethodPost, "/admin/v1/tenants", createBody(testOrigin))
	if response.Code != http.StatusConflict || response.Body.String() != `{"code":"tenant_exists","kind":"node-admin.problem.v1"}` {
		t.Fatalf("duplicate = %d %s", response.Code, response.Body)
	}
}

// A failed create rolls back through the erase saga: the rollback requests
// the tenant's erase (receipt and erasing together) and never destroys a key
// or deletes a row itself.
func TestAdminCreateRollsBack(t *testing.T) {
	failure := errors.New("injected")
	cases := []struct {
		name      string
		backend   *fakeBackend
		keys      *scriptedKeys
		wantCalls string
	}{
		{"keys fail", &fakeBackend{}, &scriptedKeys{createErr: failure}, "create,keys-create,request-erase"},
		{"installation fails", &fakeBackend{installErr: failure}, &scriptedKeys{}, "create,keys-create,installation,request-erase"},
		{"verifier fails", &fakeBackend{putErr: failure}, &scriptedKeys{}, "create,keys-create,installation,verifier,request-erase"},
		{"the erase request retries", &fakeBackend{putErr: failure, eraseErrs: []error{failure, failure}}, &scriptedKeys{}, "create,keys-create,installation,verifier,request-erase,request-erase,request-erase"},
	}
	for _, tc := range cases {
		tc.keys.Provider = tenantkeystest.NewEphemeral()
		var forgets []string
		h := newFakeHandler(t, tc.backend, tc.keys, &forgets)
		h.created = func(id tenant.ID) { t.Errorf("%s: a rolled-back create reported Created(%s)", tc.name, id) }
		response := serve(h, http.MethodPost, "/admin/v1/tenants", createBody(testOrigin))
		if response.Code != http.StatusServiceUnavailable || response.Body.String() != `{"code":"unavailable","kind":"node-admin.problem.v1"}` {
			t.Errorf("%s: %d %s", tc.name, response.Code, response.Body)
		}
		if got := strings.Join(tc.backend.callList(), ","); got != tc.wantCalls {
			t.Errorf("%s: calls = %s; want %s", tc.name, got, tc.wantCalls)
		}
		record, found := tc.backend.records[tc.backend.record.ID]
		if !found || record.Lifecycle != tenant.Erasing {
			t.Errorf("%s: tenant after the rollback = %+v, %t; want kept erasing for the saga", tc.name, record, found)
		}
		if erasure, ok := tc.backend.erasures[tc.backend.record.ID]; !ok || erasure.Phase != nodepostgres.TenantEraseRequested {
			t.Errorf("%s: receipt = %+v, %t", tc.name, erasure, ok)
		}
		if tc.keys.destroys != 0 {
			t.Errorf("%s: the rollback destroyed the key itself", tc.name)
		}
		if forgets[len(forgets)-1] != "forget-host:"+testOrigin {
			t.Errorf("%s: directory calls %v; want the host forgotten after the rollback", tc.name, forgets)
		}
	}
	// An erase request that never succeeds is retried until the bound and
	// leaves the tenant as it is.
	backend := &fakeBackend{putErr: failure}
	for range 1000 {
		backend.eraseErrs = append(backend.eraseErrs, failure)
	}
	response := serve(newFakeHandler(t, backend, nil, nil), http.MethodPost, "/admin/v1/tenants", createBody(testOrigin))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("erase request failing: %d %s", response.Code, response.Body)
	}
	requests := 0
	for _, call := range backend.callList() {
		if call == "request-erase" {
			requests++
		}
	}
	if requests < 2 {
		t.Fatalf("erase requests = %d; want retries", requests)
	}
}

// An ID that collides with an erased tenant's is never created: no key is
// made, and the answer is 503 (a retry draws another ID).
func TestAdminCreateRefusesAnErasedID(t *testing.T) {
	backend := &fakeBackend{createErr: nodepostgres.ErrTenantErased}
	response := serve(newFakeHandler(t, backend, nil, nil), http.MethodPost, "/admin/v1/tenants", createBody(testOrigin))
	if response.Code != http.StatusServiceUnavailable || response.Body.String() != `{"code":"unavailable","kind":"node-admin.problem.v1"}` {
		t.Fatalf("create of an erased ID = %d %s", response.Code, response.Body)
	}
	if got := strings.Join(backend.callList(), ","); got != "create" {
		t.Fatalf("calls = %s; want no key created", got)
	}
}

// documentedTenantKeys is the tenant wire's closed key set (erase is Task 9's).
var documentedTenantKeys = []string{"createdAt", "erase", "erasesAt", "genesisComplete", "id", "kind", "lifecycle", "origin", "pausesAt"}

func collectKeys(prefix string, value any, keys map[string]bool) {
	if object, ok := value.(map[string]any); ok {
		for key, child := range object {
			keys[prefix+key] = true
			collectKeys(prefix+key+".", child, keys)
		}
	}
}

func TestAdminTenantNeverCarriesContent(t *testing.T) {
	pauses := time.Date(2026, 11, 1, 10, 0, 0, 999, time.FixedZone("x", 3600))
	erases := pauses.Add(30 * 24 * time.Hour)
	id := tenant.NewID()
	backend := &fakeBackend{active: true, records: map[tenant.ID]tenant.Record{id: {ID: id, Origin: testOrigin, Lifecycle: tenant.Paused, CreatedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), PausesAt: &pauses, ErasesAt: &erases}}}
	h := newFakeHandler(t, backend, nil, nil)
	response := serve(h, http.MethodGet, "/admin/v1/tenants/"+id.String(), "")
	if response.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", response.Code, response.Body)
	}
	want := `{"createdAt":"2026-10-01T00:00:00Z","erasesAt":"2026-12-01T09:00:00Z","genesisComplete":true,"id":"` + id.String() + `","kind":"node-admin.tenant.v1","lifecycle":"paused","origin":"` + testOrigin + `","pausesAt":"2026-11-01T09:00:00Z"}`
	if response.Body.String() != want {
		t.Fatalf("GET body:\n got %s\nwant %s", response.Body, want)
	}
	var decoded any
	if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	collectKeys("", decoded, keys)
	allowed := map[string]bool{}
	for _, key := range documentedTenantKeys {
		allowed[key] = true
	}
	for _, key := range []string{"erase.keyDestroyedAt", "erase.phase", "erase.purgedAt", "erase.requestedAt", "erase.report",
		"erase.report.calendarFailed", "erase.report.calendarRevoked", "erase.report.sendsFailed", "erase.report.sendsSaved", "erase.report.snoozesFailed", "erase.report.snoozesReturned"} {
		allowed[key] = true
	}
	var extra []string
	for key := range keys {
		if !allowed[key] {
			extra = append(extra, key)
		}
	}
	sort.Strings(extra)
	if len(extra) != 0 {
		t.Fatalf("tenant wire carries undocumented keys %v", extra)
	}
	assertCanonicalJSON(t, response.Body.Bytes())
}

func TestAdminReadTenant(t *testing.T) {
	id := tenant.NewID()
	backend := &fakeBackend{records: map[tenant.ID]tenant.Record{id: {ID: id, Origin: testOrigin, Lifecycle: tenant.Erasing, CreatedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}}}
	h := newFakeHandler(t, backend, nil, nil)
	// A tenant whose key is gone has no readable installation: not complete.
	backend.loadErr = tenantkeys.ErrDestroyed
	response := serve(h, http.MethodGet, "/admin/v1/tenants/"+id.String(), "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"genesisComplete":false`) || !strings.Contains(response.Body.String(), `"lifecycle":"erasing"`) {
		t.Fatalf("GET erasing = %d %s", response.Code, response.Body)
	}
	// An active tenant whose state cannot be read for another reason: 503.
	record := backend.records[id]
	record.Lifecycle = tenant.Active
	backend.records[id] = record
	backend.loadErr = errors.New("database down")
	if response := serve(h, http.MethodGet, "/admin/v1/tenants/"+id.String(), ""); response.Code != http.StatusServiceUnavailable || response.Body.String() != `{"code":"unavailable","kind":"node-admin.problem.v1"}` {
		t.Fatalf("GET with a failing installation = %d %s", response.Code, response.Body)
	}
	for _, path := range []string{"/admin/v1/tenants/" + tenant.NewID().String(), "/admin/v1/tenants/not-an-id", "/admin/v1/tenants/" + strings.ToUpper(id.String()), "/admin/v1/tenants/" + id.String() + "/x", "/admin/v1/other", "/"} {
		if response := serve(h, http.MethodGet, path, ""); response.Code != http.StatusNotFound || response.Body.String() != `{"code":"not_found","kind":"node-admin.problem.v1"}` {
			t.Errorf("GET %s = %d %s", path, response.Code, response.Body)
		}
	}
	// GET /admin/v1/tenants is the origin lookup: without its one origin
	// parameter it is a bad request.
	if response := serve(h, http.MethodGet, "/admin/v1/tenants", ""); response.Code != http.StatusBadRequest {
		t.Errorf("GET /admin/v1/tenants = %d %s", response.Code, response.Body)
	}
	for _, request := range [][2]string{{http.MethodPost, "/admin/v1/tenants/" + id.String()}, {http.MethodDelete, "/admin/v1/tenants/" + id.String()}, {http.MethodDelete, "/admin/v1/tenants"}} {
		if response := serve(h, request[0], request[1], ""); response.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d %s", request[0], request[1], response.Code, response.Body)
		}
	}
}

// A Serve that fails after the listener started reaches the process.
func TestListenReportsServeFailure(t *testing.T) {
	pki := newTestPKI(t)
	original := serveListener
	t.Cleanup(func() { serveListener = original })
	serveListener = func(*http.Server, net.Listener) error { return errors.New("accept failed") }
	failed := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if _, err := ListenNotify(ctx, pki.config(), http.NotFoundHandler(), func() { close(failed) }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-failed:
	case <-time.After(5 * time.Second):
		t.Fatal("a failed Serve was not reported")
	}
}
