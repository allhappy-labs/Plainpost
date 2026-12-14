package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment/attachmenttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const multiTenantRuntimePassword = "multi-tenant-runtime"

// multiTenantLive is a multi-mode schema migrated by its owner (the
// superuser TEST_POSTGRES_URL, which bypasses RLS) and served by a LOGIN
// runtime role that owns nothing, as in production.
type multiTenantLive struct {
	base       *pgxpool.Pool
	owner      *nodepostgres.Repository
	runtime    *nodepostgres.Repository
	runtimeURL string
	ownerURL   string
	attachDir  string
	// keys is the fixture's own provider: createTenant provisions each
	// tenant's key with it and opens the tenant's secret store under it, and
	// the runtime repository's sealer uses it. processKeys gives each started
	// process its provider (by default the same ephemeral one, whose keys
	// live only in this test binary's memory).
	keys        tenantkeys.Provider
	processKeys func(repository *nodepostgres.Repository) tenantkeys.Provider
}

// multiTenantTenant is one tenant with its installation identity initialized
// and its bootstrap verifier stored, as the tenant admin flow leaves it.
type multiTenantTenant struct {
	record     tenant.Record
	host       string
	credential enrollment.BootstrapCredential
	identity   enrollment.Identity
}

func newMultiTenantLive(t *testing.T) *multiTenantLive {
	t.Helper()
	ownerURL, _, base := operationsMigrateLiveURL(t)
	ctx := context.Background()
	role := fmt.Sprintf("plainpost_rt_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+multiTenantRuntimePassword+"' NOSUPERUSER NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = base.Exec(context.Background(), "DROP OWNED BY "+role)
		_, _ = base.Exec(context.Background(), "DROP ROLE IF EXISTS "+role)
	})
	owner, err := nodepostgres.OpenTenancy(ctx, ownerURL, tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	if err := owner.Migrate(ctx); err != nil {
		t.Fatalf("multi-mode Migrate: %v", err)
	}
	if err := owner.GrantRuntimeRole(ctx, role); err != nil {
		t.Fatalf("GrantRuntimeRole: %v", err)
	}
	parsed, err := url.Parse(ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	parsed.User = url.UserPassword(role, multiTenantRuntimePassword)
	runtime, err := nodepostgres.OpenTenancy(ctx, parsed.String(), tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.Close)
	directory := attachmenttest.Root(t)
	attachDir := filepath.Join(directory, "attachments")
	if err := os.Mkdir(attachDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if attachDir, err = filepath.EvalSymlinks(attachDir); err != nil {
		t.Fatal(err)
	}
	f := &multiTenantLive{base: base, owner: owner, runtime: runtime, runtimeURL: parsed.String(), ownerURL: ownerURL, attachDir: attachDir}
	keys := tenantkeystest.NewEphemeral()
	f.useKeys(keys, func(*nodepostgres.Repository) tenantkeys.Provider { return keys })
	return f
}

// useKeys makes keys the fixture's provider (and its runtime repository's
// sealer's), and processKeys the source of each started process's provider.
func (f *multiTenantLive) useKeys(keys tenantkeys.Provider, processKeys func(*nodepostgres.Repository) tenantkeys.Provider) {
	f.keys, f.processKeys = keys, processKeys
	f.runtime.SetContentSealer(contentseal.New(keys, f.runtime.TenantOf))
}

// config is one process's configuration: its own listeners, the runtime
// role's URL and its client listener as the cell address.
func (f *multiTenantLive) config(t *testing.T) config.Config {
	t.Helper()
	urlFile := filepath.Join(t.TempDir(), "database-url")
	if err := os.WriteFile(urlFile, []byte(f.runtimeURL), 0o600); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(t.TempDir(), "openbao-token")
	if err := os.WriteFile(tokenFile, []byte("s.unused"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := startupAddress(t)
	// The OpenBao settings make the configuration valid for
	// runMultiTenantNode; startProcess passes the fixture's provider instead,
	// so nothing contacts this address.
	return config.Config{
		Tenancy: tenant.Multi, DatabaseURLFile: urlFile,
		KeyProvider: config.KeyProviderOpenBao, OpenBaoAddr: "http://127.0.0.1:1", OpenBaoTokenFile: tokenFile, OpenBaoTransitMount: config.DefaultOpenBaoTransitMount,
		AttachmentStorage: "filesystem", AttachmentDirectory: f.attachDir, AttachmentQuotaBytes: 100 << 20,
		ClientAddress: client, AdminAddress: startupAddress(t), MetricsAddress: startupAddress(t),
		CellAdvertiseURL: "http://" + client,
	}
}

func (f *multiTenantLive) createTenant(t *testing.T, host string, seed byte) multiTenantTenant {
	t.Helper()
	ctx := context.Background()
	origin, err := tenant.CanonicalOrigin(host)
	if err != nil {
		t.Fatal(err)
	}
	record, err := f.runtime.CreateTenant(ctx, origin)
	if err != nil {
		t.Fatalf("CreateTenant(%s): %v", origin, err)
	}
	// As the tenant admin flow will (P0-5): the key is created right after
	// the tenant, and the tenant's secrets are sealed under it.
	if err := f.keys.Create(ctx, record.ID); err != nil {
		t.Fatalf("keys.Create: %v", err)
	}
	tenantCtx := tenant.WithID(ctx, record.ID)
	source, err := masterKeySourceFor(tenantCtx, f.keys, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	store, err := f.runtime.NewSecretStore(tenantCtx, source, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	installation, err := enrollment.NewPostgresInstallationStateStore(store)
	if err != nil {
		t.Fatal(err)
	}
	state, err := installation.LoadOrInitialize(tenantCtx)
	if err != nil {
		t.Fatal(err)
	}
	credential := enrollment.BootstrapCredential{CapabilityID: [16]byte{seed}, Capability: [32]byte{seed + 1}}
	verifier, _ := enrollment.BootstrapCapabilityVerifier(enrollment.BootstrapCapabilityID(credential.CapabilityID), credential.Capability[:])
	signingDigest := sha256.Sum256(state.Identity.Public().SigningPublic)
	wire, err := json.Marshal(struct {
		CapabilityID       string `json:"capabilityID"`
		CapabilityVerifier string `json:"capabilityVerifier"`
		CanonicalOrigin    string `json:"canonicalOrigin"`
		Kind               string `json:"kind"`
		NodeDeviceID       string `json:"nodeDeviceID"`
		Purpose            string `json:"purpose"`
		SigningKeyDigest   string `json:"signingKeyDigest"`
	}{enrollment.BootstrapCapabilityID(credential.CapabilityID).String(), base64.RawURLEncoding.EncodeToString(verifier[:]), origin, "sync-node.bootstrap-verifier.v3", state.Identity.NodeID.String(), "genesis", base64.RawURLEncoding.EncodeToString(signingDigest[:])})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.PutBootstrapVerifier(tenantCtx, wire); err != nil {
		t.Fatalf("PutBootstrapVerifier: %v", err)
	}
	return multiTenantTenant{record: record, host: host, credential: credential, identity: state.Identity}
}

// multiTenantProcessLive is one running multi-mode process.
type multiTenantProcessLive struct {
	process *nodeProcess
	cfg     config.Config
	cancel  context.CancelFunc
	done    chan error
	// stopOnce makes stop idempotent: a test may stop a process before its
	// cleanup does.
	stopOnce sync.Once
}

// startProcess runs a multi-mode process on cfg with short lease timings;
// configure may adjust it before it runs.
func (f *multiTenantLive) startProcess(t *testing.T, cfg config.Config, configure func(*nodeProcess)) *multiTenantProcessLive {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	repository, err := openMultiTenantRepository(ctx, cfg)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	process := newNodeProcess(cfg, repository, f.processKeys(repository))
	process.leaser.ttl, process.leaser.round = 3*time.Second, 200*time.Millisecond
	process.startupRetry = 100 * time.Millisecond
	if configure != nil {
		configure(process)
	}
	live := &multiTenantProcessLive{process: process, cfg: cfg, cancel: cancel, done: make(chan error, 1)}
	go func() {
		err := process.run(ctx, serveNodeServer)
		repository.Close()
		live.done <- err
	}()
	t.Cleanup(live.stop)
	return live
}

func (live *multiTenantProcessLive) stop() {
	live.stopOnce.Do(func() {
		live.cancel()
		select {
		case <-live.done:
		case <-time.After(120 * time.Second):
		}
	})
}

func waitForTenant(t *testing.T, timeout time.Duration, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (live *multiTenantProcessLive) waitReady(t *testing.T) {
	t.Helper()
	waitForTenant(t, 30*time.Second, "process readiness", func() bool {
		response, err := http.Get("http://" + live.cfg.AdminAddress + "/readyz")
		if err != nil {
			return false
		}
		_ = response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
}

func (live *multiTenantProcessLive) waitLocal(t *testing.T, id tenant.ID) *tenantNode {
	t.Helper()
	var node *tenantNode
	waitForTenant(t, 30*time.Second, "a local tenant node", func() bool {
		var local bool
		node, local = live.process.registry.Local(id)
		return local
	})
	return node
}

func bootstrapAuthorization(credential enrollment.BootstrapCredential) string {
	return "Plainpost-Bootstrap-v1 " + base64.RawURLEncoding.EncodeToString(credential.CapabilityID[:]) + "." + base64.RawURLEncoding.EncodeToString(credential.Capability[:])
}

func (live *multiTenantProcessLive) post(t *testing.T, host, path string, credential enrollment.BootstrapCredential, body []byte) *http.Response {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, "http://"+live.cfg.ClientAddress+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Host = host
	request.Header.Set("Authorization", bootstrapAuthorization(credential))
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	} else {
		request.ContentLength = 0
		request.Body = http.NoBody
	}
	// The bootstrap routes answer the version handshake first.
	response, err := http.DefaultClient.Do(handshaken(request))
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// One process serves two tenants as two Nodes: each presents its own
// installation identity under its own origin, an unknown Host is an empty
// 404, and every context a tenant node hands out carries its tenant.
func TestLiveTwoTenantsInOneProcessAreSeparateNodes(t *testing.T) {
	f := newMultiTenantLive(t)
	a := f.createTenant(t, "a-1.tail0000.ts.net:443", 0x11)
	b := f.createTenant(t, "b-1.tail0000.ts.net:443", 0x21)
	var storeContextsMu sync.Mutex
	storeContexts := map[tenant.ID]int{}
	process := f.startProcess(t, f.config(t), func(process *nodeProcess) {
		defaults := process.secretStores
		process.secretStores = func(ctx context.Context, id tenant.ID) (*secrets.PostgresSecretStore, error) {
			if got, ok := tenant.IDFrom(ctx); !ok || got != id {
				t.Errorf("secret store context tenant = %v, %t; want %v", got, ok, id)
			}
			storeContextsMu.Lock()
			storeContexts[id]++
			storeContextsMu.Unlock()
			return defaults(ctx, id)
		}
	})
	process.waitReady(t)
	for _, tenantCase := range []multiTenantTenant{a, b} {
		node := process.waitLocal(t, tenantCase.record.ID)
		if node.Record().ID != tenantCase.record.ID || node.SecretStore() == nil || node.Installation() == nil || node.Handler() == nil {
			t.Fatal("tenant node accessors are incomplete")
		}
		if _, active := node.Account(); active {
			t.Fatal("tenant node reports an account before genesis")
		}
		if got, ok := tenant.IDFrom(node.Context()); !ok || got != tenantCase.record.ID {
			t.Fatalf("tenant node context tenant = %v, %t", got, ok)
		}
		var response *http.Response
		waitForTenant(t, 30*time.Second, "the bootstrap presentation", func() bool {
			response = process.post(t, tenantCase.host, "/v1/bootstrap/enrollment-presentation", tenantCase.credential, nil)
			if response.StatusCode == http.StatusOK {
				return true
			}
			_ = response.Body.Close()
			return false
		})
		var presentation struct {
			CanonicalOrigin  string `json:"canonicalOrigin"`
			NodeDeviceID     string `json:"nodeDeviceID"`
			SigningPublicKey string `json:"signingPublicKey"`
		}
		if err := json.NewDecoder(response.Body).Decode(&presentation); err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		signing, err := base64.RawURLEncoding.DecodeString(presentation.SigningPublicKey)
		if err != nil {
			t.Fatal(err)
		}
		public := tenantCase.identity.Public()
		if presentation.NodeDeviceID != public.NodeID.String() || sha256.Sum256(signing) != sha256.Sum256(public.SigningPublic) || presentation.CanonicalOrigin != tenantCase.record.Origin {
			t.Fatalf("presentation for %s = %+v; want its own Node identity and origin", tenantCase.host, presentation)
		}
	}
	if a.identity.NodeID == b.identity.NodeID {
		t.Fatal("the two tenants share a Node identity")
	}
	storeContextsMu.Lock()
	if storeContexts[a.record.ID] == 0 || storeContexts[b.record.ID] == 0 {
		t.Fatalf("secret store factory calls = %v", storeContexts)
	}
	storeContextsMu.Unlock()
	// An unknown Host: the empty 404.
	response := process.post(t, "unknown.tail0000.ts.net:443", "/v1/bootstrap/enrollment-presentation", a.credential, nil)
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNotFound || len(body) != 0 {
		t.Fatalf("unknown host = %d %q, want an empty 404", response.StatusCode, body)
	}
	// The dispatcher queries this process's held tenants as the runtime role.
	if _, err := process.process.dispatcher.Tenants(context.Background(), time.Now(), tenant.ID{}, 16); err != nil {
		t.Fatalf("dispatcher tenant query: %v", err)
	}
}

// Two tenants whose owners chose the same account ID: both geneses succeed,
// a projection commit in A wakes only A's held delta requests, and A's
// notification outbox build does not wait on B's (tenant-scoped advisory
// lock).
func TestLiveSameAccountIDInTwoTenants(t *testing.T) {
	f := newMultiTenantLive(t)
	a := f.createTenant(t, "a-2.tail0000.ts.net:443", 0x31)
	b := f.createTenant(t, "b-2.tail0000.ts.net:443", 0x41)
	process := f.startProcess(t, f.config(t), nil)
	process.waitReady(t)
	var account identity.AccountID
	nodes := map[tenant.ID]*tenantNode{}
	for _, tenantCase := range []multiTenantTenant{a, b} {
		nodes[tenantCase.record.ID] = process.waitLocal(t, tenantCase.record.ID)
		body, accountID := nodeAccountGenesisBodyFor(t, tenantCase.identity, tenantCase.credential.CapabilityID, tenantCase.record.Origin)
		account = accountID
		var response *http.Response
		waitForTenant(t, 30*time.Second, "the genesis", func() bool {
			response = process.post(t, tenantCase.host, "/v1/bootstrap/genesis", tenantCase.credential, body)
			if response.StatusCode == http.StatusOK {
				return true
			}
			_ = response.Body.Close()
			return response.StatusCode != http.StatusNotFound
		})
		result, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("genesis for %s = %d %s", tenantCase.host, response.StatusCode, result)
		}
		if got, active := nodes[tenantCase.record.ID].Account(); !active || got != accountID {
			t.Fatalf("tenant node account after genesis = %v, %t; want %v", got, active, accountID)
		}
	}
	// Each tenant's runtime started its attachments inside its own
	// namespace; the installation layout stays untouched.
	for _, tenantCase := range []multiTenantTenant{a, b} {
		waitForTenant(t, 30*time.Second, "the tenant attachment namespace", func() bool {
			_, err := os.Stat(filepath.Join(f.attachDir, "plainpost", "tenants", tenantCase.record.ID.String(), "attachments", "v1"))
			return err == nil
		})
	}
	if _, err := os.Stat(filepath.Join(f.attachDir, "plainpost", "attachments")); !os.IsNotExist(err) {
		t.Fatalf("a tenant runtime used the installation attachment layout: %v", err)
	}
	nodeA, nodeB := nodes[a.record.ID], nodes[b.record.ID]
	changedA, changedB := nodeA.changes().Changed(account), nodeB.changes().Changed(account)
	ctxA := tenant.WithID(context.Background(), a.record.ID)
	repository := process.process.repository
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailbox(ctxA, account, logical, "inbox", 1); err != nil {
		t.Fatalf("EnsureProviderMailbox: %v", err)
	}
	// The page completes the folder's first import: only a commit devices can see wakes them (a page of
	// a folder still on its first import changes nothing in any device's view, NA-9).
	delta := mail.ProviderDelta{
		LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, Revision: 1, Cursor: "cursor-1",
		ObservedUIDValidity: 7, BaselineComplete: true,
		Messages:    []mail.Message{{ID: "message-1", ThreadID: "thread-1", Sender: "sender@example.test", Recipients: []string{"recipient@example.test"}, Subject: "subject", Body: "body", ReceivedAt: time.Now().UTC()}},
		Memberships: []mail.Membership{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "raw-1", MessageID: "message-1"}},
	}
	if err := repository.CommitProviderDelta(ctxA, account, delta); err != nil {
		t.Fatalf("CommitProviderDelta in A: %v", err)
	}
	select {
	case <-changedA:
	case <-time.After(10 * time.Second):
		t.Fatal("A's projection commit did not wake A's held delta request")
	}
	select {
	case <-changedB:
		t.Fatal("A's projection commit woke B's held delta request")
	case <-time.After(200 * time.Millisecond):
	}
	// The notification outbox: B holds the build lock of (account, 1); A's
	// build of the same key runs meanwhile.
	outbox, err := repository.NewNotificationOutbox()
	if err != nil {
		t.Fatal(err)
	}
	key := notification.PublicationKey{Account: account, Revision: 1}
	holding, releaseB := make(chan struct{}), make(chan struct{})
	bDone := make(chan error, 1)
	go func() {
		_, err := outbox.Prepare(tenant.WithID(context.Background(), b.record.ID), key, func() (notification.PreparedBatch, error) {
			close(holding)
			<-releaseB
			return notification.PreparedBatch{}, errors.New("stop B's build")
		})
		bDone <- err
	}()
	<-holding
	aBuilt := make(chan struct{})
	aDone := make(chan error, 1)
	go func() {
		_, err := outbox.Prepare(ctxA, key, func() (notification.PreparedBatch, error) {
			close(aBuilt)
			return notification.PreparedBatch{}, errors.New("stop A's build")
		})
		aDone <- err
	}()
	select {
	case <-aBuilt:
	case <-time.After(5 * time.Second):
		close(releaseB)
		t.Fatal("A's outbox build waited on B's lock")
	}
	close(releaseB)
	<-aDone
	<-bDone
}

// A request for a tenant another process holds is answered by the holder:
// the receiving process proxies it once, marked with the hop header.
func TestLiveRequestForAnotherProcessesTenantIsProxied(t *testing.T) {
	f := newMultiTenantLive(t)
	a := f.createTenant(t, "a-3.tail0000.ts.net:443", 0x51)
	var hopMu sync.Mutex
	var hops []string
	p1 := f.startProcess(t, f.config(t), func(process *nodeProcess) {
		process.wrapClient = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				hopMu.Lock()
				hops = append(hops, request.Header.Get(cellHopHeader))
				hopMu.Unlock()
				writer.Header().Set("Plainpost-Test-Process", "p1")
				next.ServeHTTP(writer, request)
			})
		}
	})
	p1.waitReady(t)
	p1.waitLocal(t, a.record.ID)
	p2 := f.startProcess(t, f.config(t), nil)
	p2.waitReady(t)
	if _, local := p2.process.registry.Local(a.record.ID); local {
		t.Fatal("p2 runs A while p1 holds it")
	}
	request, err := http.NewRequest(http.MethodGet, "http://"+p2.cfg.ClientAddress+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = a.host
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Plainpost-Test-Process") != "p1" {
		t.Fatalf("request to p2 for A = %d from %q; want p1's answer", response.StatusCode, response.Header.Get("Plainpost-Test-Process"))
	}
	hopMu.Lock()
	defer hopMu.Unlock()
	if len(hops) != 1 || hops[0] != "1" {
		t.Fatalf("p1 saw hop headers %q; want one proxied request marked 1", hops)
	}
}

// With the cell listener configured, a request for another process's
// tenant travels over mutual TLS to the holder's cell listener (the address
// the lease advertises), never to its client listener.
func TestLiveProxyTravelsOverTheCellListener(t *testing.T) {
	f := newMultiTenantLive(t)
	a := f.createTenant(t, "a-4.tail0000.ts.net:443", 0x52)
	pki := newCellTestPKI(t)
	cellConfig := func() config.Config {
		cfg := f.config(t)
		cfg.CellListener = pki.cfg
		cfg.CellListener.Address = startupAddress(t)
		cfg.CellAdvertiseURL = "https://" + cfg.CellListener.Address
		return cfg
	}
	var clientMu sync.Mutex
	clientRequests := 0
	p1 := f.startProcess(t, cellConfig(), func(process *nodeProcess) {
		process.wrapClient = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				clientMu.Lock()
				clientRequests++
				clientMu.Unlock()
				next.ServeHTTP(writer, request)
			})
		}
	})
	p1.waitReady(t)
	p1.waitLocal(t, a.record.ID)
	p2 := f.startProcess(t, cellConfig(), nil)
	p2.waitReady(t)
	if _, local := p2.process.registry.Local(a.record.ID); local {
		t.Fatal("p2 runs A while p1 holds it")
	}
	request, err := http.NewRequest(http.MethodGet, "http://"+p2.cfg.ClientAddress+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = a.host
	request.Header.Set(cellClientHeader, "203.0.113.9")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("request to p2 for A = %d; want p1's answer over the cell listener", response.StatusCode)
	}
	clientMu.Lock()
	defer clientMu.Unlock()
	if clientRequests != 0 {
		t.Fatalf("p1's client listener saw %d requests; the proxy must use the cell listener", clientRequests)
	}
}

// Moving p1's lease to p2 in the database stops A on p1 (its running
// runtime included) within the lease ttl, and p2 resumes the activated
// tenant.
func TestLiveLeaseLossStopsTheTenantNode(t *testing.T) {
	f := newMultiTenantLive(t)
	a := f.createTenant(t, "a-4.tail0000.ts.net:443", 0x61)
	p1 := f.startProcess(t, f.config(t), nil)
	p1.waitReady(t)
	first := p1.waitLocal(t, a.record.ID)
	body, account := nodeAccountGenesisBodyFor(t, a.identity, a.credential.CapabilityID, a.record.Origin)
	var response *http.Response
	waitForTenant(t, 30*time.Second, "the genesis", func() bool {
		response = p1.post(t, a.host, "/v1/bootstrap/genesis", a.credential, body)
		_ = response.Body.Close()
		return response.StatusCode != http.StatusNotFound
	})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("genesis on p1 = %d", response.StatusCode)
	}
	p2 := f.startProcess(t, f.config(t), nil)
	p2.waitReady(t)
	if _, err := f.base.Exec(context.Background(), `UPDATE `+schemaOf(t, f.ownerURL)+`.node_tenant_runtime_leases
SET holder = $1, address = $2, fence = fence + 1, expires_at = now() + interval '3 seconds' WHERE tenant_id = $3`, p2.process.holder, p2.cfg.CellAdvertiseURL, a.record.ID.String()); err != nil {
		t.Fatal(err)
	}
	moved := time.Now()
	waitForTenant(t, 3*time.Second, "p1 to deactivate A", func() bool {
		_, local := p1.process.registry.Local(a.record.ID)
		return !local
	})
	second := p2.waitLocal(t, a.record.ID)
	select {
	case <-first.stopped():
	case <-time.After(30 * time.Second):
		t.Fatal("p1's tenant node did not stop")
	}
	if err := first.Stop(context.Background()); err != nil {
		t.Fatalf("p1's tenant node stop = %v", err)
	}
	waitForTenant(t, 30*time.Second, "p2 to resume the activated tenant", func() bool {
		got, active := second.Account()
		return active && got == account
	})
	if elapsed := time.Since(moved); elapsed > 30*time.Second {
		t.Fatalf("takeover took %v", elapsed)
	}
}

// A tenant held for its move to another cell (NL-3) leaves its process: the holder's next round neither renews nor
// returns it, so its node stops and its lease is released, no process takes it while the hold lasts, and its clients
// are answered unavailable. Ending the move brings it back. A suspended tenant, which a move used to rely on, kept
// its runtime and went on syncing and serving.
func TestLiveAHeldTenantStopsAndIsNotTakenUntilItsMoveEnds(t *testing.T) {
	f := newMultiTenantLive(t)
	a := f.createTenant(t, "a-9.tail0000.ts.net:443", 0x69)
	p1 := f.startProcess(t, f.config(t), nil)
	p1.waitReady(t)
	first := p1.waitLocal(t, a.record.ID)
	body, _ := nodeAccountGenesisBodyFor(t, a.identity, a.credential.CapabilityID, a.record.Origin)
	waitForTenant(t, 30*time.Second, "the tenant to answer", func() bool {
		response := p1.post(t, a.host, "/v1/bootstrap/genesis", a.credential, body)
		_ = response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
	ctx := context.Background()
	schema := schemaOf(t, f.ownerURL)
	move := func() (moving, running bool) {
		t.Helper()
		var since *time.Time
		if err := f.base.QueryRow(ctx, `SELECT moving_since, running FROM `+schema+`.plainpost_tenant_move($1)`, a.record.ID.String()).Scan(&since, &running); err != nil {
			t.Fatal(err)
		}
		return since != nil, running
	}
	var answer string
	if err := f.base.QueryRow(ctx, `SELECT `+schema+`.plainpost_begin_tenant_move($1)`, a.record.ID.String()).Scan(&answer); err != nil || answer != "moving" {
		t.Fatalf("begin the move = %q, %v", answer, err)
	}
	waitForTenant(t, 60*time.Second, "p1 to let the held tenant go", func() bool {
		_, local := p1.process.registry.Local(a.record.ID)
		return !local
	})
	select {
	case <-first.stopped():
	case <-time.After(30 * time.Second):
		t.Fatal("the held tenant's node did not stop")
	}
	waitForTenant(t, 60*time.Second, "the held tenant's lease to end", func() bool {
		moving, running := move()
		return moving && !running
	})
	// A second process is no taker either, and the tenant's clients are answered unavailable by both.
	p2 := f.startProcess(t, f.config(t), nil)
	p2.waitReady(t)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		for name, process := range map[string]*multiTenantProcessLive{"p1": p1, "p2": p2} {
			if _, local := process.process.registry.Local(a.record.ID); local {
				t.Fatalf("%s took the held tenant", name)
			}
			response := process.post(t, a.host, "/v1/bootstrap/genesis", a.credential, body)
			_ = response.Body.Close()
			if response.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("a request for the held tenant on %s = %d, want 503", name, response.StatusCode)
			}
		}
		if _, running := move(); running {
			t.Fatal("a runtime holds the held tenant again")
		}
	}
	if err := f.base.QueryRow(ctx, `SELECT `+schema+`.plainpost_end_tenant_move($1)`, a.record.ID.String()).Scan(&answer); err != nil || answer != "ended" {
		t.Fatalf("end the move = %q, %v", answer, err)
	}
	waitForTenant(t, 60*time.Second, "a process to take the tenant once its move ended", func() bool {
		_, one := p1.process.registry.Local(a.record.ID)
		_, two := p2.process.registry.Local(a.record.ID)
		return one || two
	})
}

// Multi-mode startup runs CheckTenancy: a session role that could escape
// row-level security (here the superuser owner) is refused, and the process
// exits with that error.
func TestLiveMultiTenantNodeRefusesUnsafeRuntimeRole(t *testing.T) {
	f := newMultiTenantLive(t)
	cfg := f.config(t)
	if err := os.WriteFile(cfg.DatabaseURLFile, []byte(f.ownerURL), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := runMultiTenantNode(ctx, cfg); !errors.Is(err, nodepostgres.ErrUnsafeRuntimeRole) {
		t.Fatalf("runMultiTenantNode as the owner = %v, want ErrUnsafeRuntimeRole", err)
	}
}

func schemaOf(t *testing.T, rawURL string) string {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Query().Get("search_path")
}

// A tenure that ends while the process keeps the tenant (the row expired
// once, so the next round re-claims it at fence+1) replaces the node once
// and then settles: the old node's release names its own fence and leaves
// the new tenure live, so there is one node, one fence and a live lease.
func TestLiveReclaimedTenantSettles(t *testing.T) {
	f := newMultiTenantLive(t)
	a := f.createTenant(t, "a-5.tail0000.ts.net:443", 0x71)
	var buildsMu sync.Mutex
	builds := 0
	p1 := f.startProcess(t, f.config(t), func(process *nodeProcess) {
		build := process.registry.cfg.NewNode
		process.registry.cfg.NewNode = func(ctx context.Context, dependencies tenantNodeDependencies) (*tenantNode, error) {
			buildsMu.Lock()
			builds++
			buildsMu.Unlock()
			return build(ctx, dependencies)
		}
	})
	p1.waitReady(t)
	first := p1.waitLocal(t, a.record.ID)
	table := schemaOf(t, f.ownerURL) + ".node_tenant_runtime_leases"
	lease := func() (fence int64, live bool) {
		if err := f.base.QueryRow(context.Background(), "SELECT fence, expires_at > now() FROM "+table+" WHERE tenant_id = $1", a.record.ID.String()).Scan(&fence, &live); err != nil {
			t.Fatal(err)
		}
		return fence, live
	}
	before, _ := lease()
	if _, err := f.base.Exec(context.Background(), "UPDATE "+table+" SET expires_at = now() WHERE tenant_id = $1", a.record.ID.String()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first.stopped():
	case <-time.After(30 * time.Second):
		t.Fatal("the replaced tenure's node did not stop")
	}
	p1.waitLocal(t, a.record.ID)
	settled, _ := lease()
	if settled != before+1 {
		t.Fatalf("fence after the re-claim = %d, want %d", settled, before+1)
	}
	// Sample for several lease rounds: the tenure stays, live.
	for sample := 0; sample < 40; sample++ {
		fence, live := lease()
		if fence != settled || !live {
			t.Fatalf("sample %d: fence %d live %t; want fence %d, live", sample, fence, live, settled)
		}
		if _, local := p1.process.registry.Local(a.record.ID); !local {
			t.Fatalf("sample %d: the tenant is not local", sample)
		}
		time.Sleep(50 * time.Millisecond)
	}
	buildsMu.Lock()
	defer buildsMu.Unlock()
	if builds != 2 {
		t.Fatalf("tenant nodes built = %d, want 2 (the first tenure and the re-claim)", builds)
	}
}

// A node whose runtime fails while its tenure holds restarts on that tenure:
// the database lease stays live at the same fence the whole time (no other
// process could claim the tenant), a new node serves it, and nothing
// re-claims it.
func TestLiveFailedRuntimeRestartsOnItsTenure(t *testing.T) {
	shortenTenantRestart(t)
	f := newMultiTenantLive(t)
	a := f.createTenant(t, "a-6.tail0000.ts.net:443", 0x81)
	var buildsMu sync.Mutex
	builds := 0
	p1 := f.startProcess(t, f.config(t), func(process *nodeProcess) {
		build := process.registry.cfg.NewNode
		process.registry.cfg.NewNode = func(ctx context.Context, dependencies tenantNodeDependencies) (*tenantNode, error) {
			buildsMu.Lock()
			builds++
			buildsMu.Unlock()
			return build(ctx, dependencies)
		}
	})
	p1.waitReady(t)
	first := p1.waitLocal(t, a.record.ID)
	table := schemaOf(t, f.ownerURL) + ".node_tenant_runtime_leases"
	lease := func() (fence int64, live bool) {
		if err := f.base.QueryRow(context.Background(), "SELECT fence, expires_at > now() FROM "+table+" WHERE tenant_id = $1", a.record.ID.String()).Scan(&fence, &live); err != nil {
			t.Fatal(err)
		}
		return fence, live
	}
	before, _ := lease()
	first.fail(errors.New("runtime failed"))
	var second *tenantNode
	// Sample through the stop and the restart: the lease never lapses.
	deadline := time.Now().Add(30 * time.Second)
	for sample := 0; ; sample++ {
		fence, live := lease()
		if fence != before || !live {
			t.Fatalf("sample %d: fence %d live %t; want fence %d, live", sample, fence, live, before)
		}
		if node, local := p1.process.registry.Local(a.record.ID); local && node != first {
			second = node
		}
		if second != nil && sample >= 40 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the failed node was not replaced")
		}
		time.Sleep(50 * time.Millisecond)
	}
	select {
	case <-first.stopped():
	default:
		t.Fatal("the failed node was not stopped")
	}
	buildsMu.Lock()
	defer buildsMu.Unlock()
	if builds != 2 {
		t.Fatalf("tenant nodes built = %d, want 2 (the first and the restart)", builds)
	}
}

// tenantProjectionMailbox gives the tenant an account and a baselined Inbox
// mailbox, so later commits there run the ingest hooks.
func tenantProjectionMailbox(t *testing.T, repository *nodepostgres.Repository, id tenant.ID, account identity.AccountID, seed byte) identity.LogicalMailboxID {
	t.Helper()
	ctx := tenant.WithID(context.Background(), id)
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{seed}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAccount(ctx, account); err != nil {
		t.Fatalf("EnsureAccount: %v", err)
	}
	if err := repository.EnsureProviderMailbox(ctx, account, logical, "inbox", 1); err != nil {
		t.Fatalf("EnsureProviderMailbox: %v", err)
	}
	baseline := tenantProjectionDelta(logical, 0)
	baseline.BaselineComplete = true
	if _, err := repository.CommitProjectionDelta(ctx, account, baseline); err != nil {
		t.Fatalf("baseline CommitProjectionDelta: %v", err)
	}
	return logical
}

// tenantProjectionDelta is the page after revision expected: one new Inbox message.
func tenantProjectionDelta(logical identity.LogicalMailboxID, expected uint64) mail.ProviderDelta {
	cursor := func(revision uint64) string {
		if revision == 0 {
			return ""
		}
		return fmt.Sprintf("cursor-%d", revision)
	}
	id := fmt.Sprintf("message-%d", expected)
	return mail.ProviderDelta{
		LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		ExpectedRevision: expected, Revision: expected + 1, ExpectedCursor: cursor(expected), Cursor: cursor(expected + 1),
		Messages:    []mail.Message{{ID: mail.MessageID(id), ThreadID: mail.ThreadID("thread-" + id), Sender: "sender@example.test", Recipients: []string{"recipient@example.test"}, Subject: "subject", Body: "body", ReceivedAt: time.Now().UTC()}},
		Memberships: []mail.Membership{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "raw-" + id, MessageID: mail.MessageID(id)}},
	}
}

// The process installs one ingest hook registry on the shared repository;
// a tenant activation never replaces it.
func TestLiveTenantActivationKeepsTheProcessIngestRegistry(t *testing.T) {
	f := newMultiTenantLive(t)
	a := f.createTenant(t, "a-ingest.tail0000.ts.net:443", 0x51)
	process := f.startProcess(t, f.config(t), nil)
	process.waitReady(t)
	process.waitLocal(t, a.record.ID)
	repository := process.process.repository
	installed := repository.IngestRegistry()
	if installed == nil || len(installed.Hooks()) == 0 {
		t.Fatalf("the process installed no ingest hooks: %v", installed)
	}
	b := f.createTenant(t, "b-ingest.tail0000.ts.net:443", 0x61)
	process.waitLocal(t, b.record.ID)
	if got := repository.IngestRegistry(); got != installed {
		t.Fatal("a second tenant's activation replaced the process ingest registry")
	}
}

// Two tenants commit projections concurrently while a tenant activates; run
// under -race this covers the shared repository's hook registry.
func TestLiveTwoTenantsCommitConcurrently(t *testing.T) {
	f := newMultiTenantLive(t)
	a := f.createTenant(t, "a-commit.tail0000.ts.net:443", 0x71)
	process := f.startProcess(t, f.config(t), nil)
	process.waitReady(t)
	process.waitLocal(t, a.record.ID)
	repository := process.process.repository
	account, err := identity.ParseAccountID("80000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	logicalA := tenantProjectionMailbox(t, repository, a.record.ID, account, 0x7a)
	revisionA := uint64(1)
	commitA := func() error {
		_, err := repository.CommitProjectionDelta(tenant.WithID(context.Background(), a.record.ID), account, tenantProjectionDelta(logicalA, revisionA))
		revisionA++
		return err
	}
	// A commits while B is created and activated.
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if err := commitA(); err != nil {
				done <- err
				return
			}
		}
	}()
	// Several activations widen the window the race detector watches.
	var activated []multiTenantTenant
	for i, host := range []string{"b-commit", "c-commit", "d-commit"} {
		activated = append(activated, f.createTenant(t, host+".tail0000.ts.net:443", byte(0x81+0x10*i)))
	}
	local := func() bool {
		for _, tenantCase := range activated {
			if _, ok := process.process.registry.Local(tenantCase.record.ID); !ok {
				return false
			}
		}
		return true
	}
	deadline := time.Now().Add(30 * time.Second)
	for !local() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatalf("A's commit during the activations: %v", err)
	}
	if !local() {
		t.Fatal("the new tenants never became local")
	}
	b := activated[0]
	// Both tenants commit at once.
	logicalB := tenantProjectionMailbox(t, repository, b.record.ID, account, 0x8a)
	var group sync.WaitGroup
	errs := make(chan error, 2)
	group.Add(2)
	go func() {
		defer group.Done()
		for range 5 {
			if err := commitA(); err != nil {
				errs <- err
				return
			}
		}
	}()
	go func() {
		defer group.Done()
		ctxB := tenant.WithID(context.Background(), b.record.ID)
		for revision := uint64(1); revision <= 5; revision++ {
			if _, err := repository.CommitProjectionDelta(ctxB, account, tenantProjectionDelta(logicalB, revision)); err != nil {
				errs <- err
				return
			}
		}
	}()
	group.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent tenant commit: %v", err)
	}
}
