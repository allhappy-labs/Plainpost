package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantadmin"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
)

// conformanceNode is one running Node the conformance suite drives through
// its client listener only: a device of the Node's (or, in multi mode, one
// tenant's) account and that account's fake provider.
type conformanceNode interface {
	Name() string                           // "single" | "multi"
	Device(t *testing.T) *conformanceDevice // a genesis-admitted device with a signed session to this Node's tenant
	Provider() *providertest.Server
}

// conformanceNeighbourhood is a multi-mode node's other tenants: each case
// must leave their delta feeds and user records unchanged.
type conformanceNeighbourhood interface {
	Neighbours() []*conformanceDevice
}

// conformanceHosting is a multi-mode node's tenant admin: the hosted.v1 case
// pauses and resumes the device's tenant through it.
type conformanceHosting interface {
	SetLifecycle(t *testing.T, route string)
}

// conformanceAdmin is a multi-mode node's tenant admin handler, which the
// admin route cases call directly (the admin listener is mutual TLS).
type conformanceAdmin interface {
	Admin() http.Handler
}

// conformanceCase is one route (or one capability on a route) run with the
// same assertions against every node.
type conformanceCase struct {
	Route, Method string
	Capability    string
	Run           func(t *testing.T, n conformanceNode)
}

// conformanceCaseName names a case's subtest: the route, its method, and
// the capability it exercises when one route carries several.
func conformanceCaseName(c conformanceCase) string {
	name := c.Method + " " + c.Route
	if c.Capability != "" {
		name += " [" + c.Capability + "]"
	}
	return name
}

// conformanceTestPassword is every fake provider's password.
const conformanceTestPassword = "conformance-password"

// conformanceNodeBase is what both nodes share: the device, its provider and
// how the node is stopped.
type conformanceNodeBase struct {
	name       string
	device     *conformanceDevice
	provider   *providertest.Server
	neighbours []*conformanceDevice
	stopOnce   sync.Once
	stop       func()
}

func (n *conformanceNodeBase) Name() string                         { return n.name }
func (n *conformanceNodeBase) Device(*testing.T) *conformanceDevice { return n.device }
func (n *conformanceNodeBase) Provider() *providertest.Server       { return n.provider }
func (n *conformanceNodeBase) Neighbours() []*conformanceDevice     { return n.neighbours }
func (n *conformanceNodeBase) close()                               { n.stopOnce.Do(n.stop) }

// conformanceSingleOrigin is the single node's public origin.
const conformanceSingleOrigin = "https://conformance-single.tail0000.ts.net:18443"

// newSingleConformanceNode runs a self-hosted Node (runNode over its own
// schema, Node-account activation, no Central, Gmail OAuth off as the
// zero-value configuration leaves it), admits a device through the genesis
// route, and imports that device's generic IMAP account with seeded mail.
func newSingleConformanceNode(t *testing.T) conformanceNode {
	t.Helper()
	cfg, _ := preparedStartupNode(t)
	cfg.EnrollmentEndpoint, cfg.ClientPublicURL = conformanceSingleOrigin, conformanceSingleOrigin
	cfg.CentralAPIURL = ""
	// The self-host default (PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT unset).
	cfg.SearchBodyIndexDefault = true
	cfg.AccountBootstrapManifestFile, cfg.AccountOfflineRootKeyID, cfg.AccountOfflineRootPublicKeyFile = "", "", ""
	ctx := context.Background()
	resources, err := initializeNode(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	store, err := enrollment.NewPostgresInstallationStateStore(resources.secretStore)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.LoadOrInitialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	resources.Close()
	credential := enrollment.BootstrapCredential{CapabilityID: [16]byte{0x71}, Capability: [32]byte{0x72}}
	cfg.BootstrapVerifierFile = filepath.Join(t.TempDir(), "node-bootstrap-verifier.json")
	if err := os.WriteFile(cfg.BootstrapVerifierFile, conformanceVerifierWire(t, state.Identity, credential, conformanceSingleOrigin), 0o600); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	// runNode's assembly with client auth configured, as a production
	// self-hosted Node runs it (runNode turns it on only with cfg.Production,
	// which also pins the database URL to the production schema). Every
	// listener is plain HTTP on loopback: the device signs for the configured
	// origin, which is what the Node checks.
	go func() {
		done <- runNodeWithRestoreGateAndAuth(runCtx, cfg, initializeNode, func(server *http.Server, _ config.Config, _ bool) error { return server.ListenAndServe() }, func(ctx context.Context, resources nodeResources) restoreReadiness {
			gate, err := newProductionRestoreReadiness(ctx, resources, cfg)
			if err != nil && gate == nil {
				return startupFailure{err: err}
			}
			return gate
		}, true)
	}()
	node := &conformanceNodeBase{name: "single"}
	node.stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Minute):
			t.Error("the single node did not stop")
		}
	}
	t.Cleanup(node.close)
	host := strings.TrimPrefix(conformanceSingleOrigin, "https://")
	node.device = conformanceGenesis(t, "single", []string{cfg.ClientAddress}, host, credential, state.Identity, conformanceSingleOrigin)
	node.provider = node.device.importSeededAccount(t, "single")
	return node
}

// conformanceMultiHosts are the multi node's three tenants; the device
// targets the middle one.
var conformanceMultiHosts = []string{
	"conformance-a.eu.sync.plainpost.dev:443",
	"conformance-b.eu.sync.plainpost.dev:443",
	"conformance-c.eu.sync.plainpost.dev:443",
}

type multiConformanceNode struct {
	conformanceNodeBase
	admin   http.Handler
	tenant  tenant.ID
	routing *conformanceRouting
	// owner reads as the schema owner (superuser, so row security doesn't
	// hide any tenant); neighbourTenants parallels neighbours.
	owner            *pgxpool.Pool
	neighbourTenants []tenant.ID
}

// conformanceScopeCounts is a node whose neighbour tenants' message rows
// can be counted by node_messages.search_scope.
type conformanceScopeCounts interface {
	NeighbourScopeCounts(t *testing.T) []map[int16]int
}

// NeighbourScopeCounts is, per neighbour tenant, how many message rows hold
// each search_scope.
func (n *multiConformanceNode) NeighbourScopeCounts(t *testing.T) []map[int16]int {
	t.Helper()
	var counts []map[int16]int
	for _, id := range n.neighbourTenants {
		rows, err := n.owner.Query(context.Background(), "SELECT search_scope, count(*) FROM node_messages WHERE tenant_id = $1 GROUP BY search_scope", id.String())
		if err != nil {
			t.Fatal(err)
		}
		perScope := map[int16]int{}
		for rows.Next() {
			var scope int16
			var count int
			if err := rows.Scan(&scope, &count); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			perScope[scope] = count
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		counts = append(counts, perScope)
	}
	return counts
}

// Routing is how many of the device's requests the receiving process
// served itself and how many it proxied to the holder.
func (n *multiConformanceNode) Routing() (local, proxied int) {
	n.routing.mu.Lock()
	defer n.routing.mu.Unlock()
	return n.routing.local, n.routing.proxied
}

// conformanceRouting counts the watched tenant's requests per receiving
// process: served locally (the process holds the tenant) or proxied.
type conformanceRouting struct {
	mu             sync.Mutex
	tenants        map[string]tenant.ID
	local, proxied int
}

func (r *conformanceRouting) watch(host string, id tenant.ID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tenants[host] = id
}

func (r *conformanceRouting) count(process *nodeProcess, host string) {
	r.mu.Lock()
	id, watched := r.tenants[host]
	r.mu.Unlock()
	if !watched {
		return
	}
	_, local := process.registry.Local(id)
	r.mu.Lock()
	defer r.mu.Unlock()
	if local {
		r.local++
	} else {
		r.proxied++
	}
}

// SetLifecycle moves the device's tenant through the admin API (pause,
// resume or suspend), with no scheduled dates.
func (n *multiConformanceNode) SetLifecycle(t *testing.T, route string) {
	t.Helper()
	response := adminRequest(t, n.admin, http.MethodPost, "/admin/v1/tenants/"+n.tenant.String()+"/"+route, `{"kind":"node-admin.lifecycle-request.v1"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("admin %s = %d %s", route, response.Code, response.Body)
	}
}

// Admin is the tenant admin handler of the multi node's first process.
func (n *multiConformanceNode) Admin() http.Handler { return n.admin }

// conformanceAdminTenant is a multi-mode node's tenant admin handler and the
// ID of the tenant the device belongs to, for the cases that drive that
// tenant through the admin API (the erase schedule).
type conformanceAdminTenant interface {
	conformanceAdmin
	TenantID() tenant.ID
}

// TenantID is the device's tenant.
func (n *multiConformanceNode) TenantID() tenant.ID { return n.tenant }

// newMultiConformanceNode runs a hosted cell: two multi-mode processes that
// proxy to each other over the mutual-TLS cell listener, three tenants
// created through the tenant admin API, each with a genesis-admitted device
// and a generic IMAP account with seeded mail. The device targets the middle
// tenant and sends its requests to both processes in turn, so some of every
// case's requests are proxied to the process holding the tenant.
func newMultiConformanceNode(t *testing.T) conformanceNode {
	t.Helper()
	f := newMultiTenantLive(t)
	pki := newCellTestPKI(t)
	cellConfig := func() config.Config {
		cfg := f.config(t)
		cfg.CellListener = pki.cfg
		cfg.CellListener.Address = startupAddress(t)
		cfg.CellAdvertiseURL = "https://" + cfg.CellListener.Address
		// Hosted keeps no body index unless a tenant opts in.
		cfg.SearchBodyIndexDefault = false
		// Hosted caps what a tenant can send (spec §12.5).
		// Two mailboxes per tenant: the seeded account and one more, so the
		// mailbox cap case reaches it without importing ten.
		cfg.SendingLimits = config.SendingLimits{ScheduledSendsPerDay: 500, RecipientsPerMessage: 100, MailboxesPerTenant: 2}
		return cfg
	}
	ownerPool, err := pgxpool.New(context.Background(), f.ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ownerPool.Close)
	node := &multiConformanceNode{conformanceNodeBase: conformanceNodeBase{name: "multi"}, owner: ownerPool, routing: &conformanceRouting{tenants: map[string]tenant.ID{}}}
	// Each process counts the device tenants' requests it receives on its
	// client listener, and whether it then serves them itself or proxies
	// them to the holder over the cell listener.
	counted := func(process *nodeProcess) {
		// The cell keeps its tenants for the whole run, so it uses the
		// production lease TTL. startProcess's 3 s TTL (made for hand-over
		// tests) gives up every lease when one round takes 2 s; a stall that
		// long on a busy machine restarted every tenant mid-case, and the
		// case then read 503.
		process.leaser.ttl = defaultTenantLeaseTTL
		process.wrapClient = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				node.routing.count(process, request.Host)
				next.ServeHTTP(writer, request)
			})
		}
	}
	p1 := f.startProcess(t, cellConfig(), counted)
	p2 := f.startProcess(t, cellConfig(), counted)
	p1.waitReady(t)
	p2.waitReady(t)
	node.stop = func() {
		p1.stop()
		p2.stop()
	}
	t.Cleanup(node.close)
	node.admin = tenantadmin.NewHandler(tenantAdminDependencies(p1.process))
	targets := []string{p1.cfg.ClientAddress, p2.cfg.ClientAddress}
	for index, host := range conformanceMultiHosts {
		origin := "https://" + host
		_, id, credential := adminCreate(t, node.admin, origin)
		label := "multi-" + string(rune('a'+index))
		device := conformanceGenesis(t, label, targets, host, credential, f.tenantIdentity(t, id), origin)
		server := device.importSeededAccount(t, label)
		if index == 1 {
			node.device, node.provider, node.tenant = device, server, id
			node.routing.watch(host, id)
		} else {
			node.neighbours = append(node.neighbours, device)
			node.neighbourTenants = append(node.neighbourTenants, id)
		}
	}
	return node
}

// conformanceVerifierWire is a v3 genesis bootstrap verifier for local
// under origin, as the operator mounts it (single) or the admin API stores
// it (multi).
func conformanceVerifierWire(t *testing.T, local enrollment.Identity, credential enrollment.BootstrapCredential, origin string) []byte {
	t.Helper()
	verifier, _ := enrollment.BootstrapCapabilityVerifier(enrollment.BootstrapCapabilityID(credential.CapabilityID), credential.Capability[:])
	signingDigest := sha256.Sum256(local.Public().SigningPublic)
	wire, err := json.Marshal(struct {
		CapabilityID       string `json:"capabilityID"`
		CapabilityVerifier string `json:"capabilityVerifier"`
		CanonicalOrigin    string `json:"canonicalOrigin"`
		Kind               string `json:"kind"`
		NodeDeviceID       string `json:"nodeDeviceID"`
		Purpose            string `json:"purpose"`
		SigningKeyDigest   string `json:"signingKeyDigest"`
	}{enrollment.BootstrapCapabilityID(credential.CapabilityID).String(), base64.RawURLEncoding.EncodeToString(verifier[:]), origin, "sync-node.bootstrap-verifier.v3", local.NodeID.String(), "genesis", base64.RawURLEncoding.EncodeToString(signingDigest[:])})
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

// conformanceGenesis runs the owner device's side of a Node's genesis over
// HTTP: the bootstrap presentation must show local, then the genesis
// admits the device. It returns the device once its signed session is
// served.
func conformanceGenesis(t *testing.T, name string, targets []string, host string, credential enrollment.BootstrapCredential, local enrollment.Identity, origin string) *conformanceDevice {
	t.Helper()
	post := func(path string, body []byte) (int, []byte) {
		request, err := http.NewRequest(http.MethodPost, "http://"+targets[0]+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Host = host
		request.Header.Set("Authorization", bootstrapAuthorization(credential))
		if body != nil {
			request.Header.Set("Content-Type", "application/json")
		} else {
			request.Body, request.ContentLength = http.NoBody, 0
		}
		// The bootstrap routes answer the version handshake first.
		response, err := http.DefaultClient.Do(handshaken(request))
		if err != nil {
			return 0, nil
		}
		defer response.Body.Close()
		raw, _ := io.ReadAll(response.Body)
		return response.StatusCode, raw
	}
	var presentation []byte
	waitForTenant(t, 60*time.Second, name+" bootstrap presentation", func() bool {
		var status int
		status, presentation = post("/v1/bootstrap/enrollment-presentation", nil)
		return status == http.StatusOK
	})
	var presented struct {
		CanonicalOrigin string `json:"canonicalOrigin"`
		NodeDeviceID    string `json:"nodeDeviceID"`
	}
	if err := json.Unmarshal(presentation, &presented); err != nil || presented.NodeDeviceID != local.NodeID.String() || presented.CanonicalOrigin != origin {
		t.Fatalf("%s presentation = %s, %v; want node %s at %s", name, presentation, err, local.NodeID, origin)
	}
	owner := nodeAccountGenesisOwnerFor(t, local, credential.CapabilityID, origin, strings.HasPrefix(name, "multi"))
	body, accountID, ownerID, key := owner.body, owner.account, owner.device, owner.signing
	var status int
	var result []byte
	waitForTenant(t, 60*time.Second, name+" genesis", func() bool {
		status, result = post("/v1/bootstrap/genesis", body)
		return status != 0 && status != http.StatusNotFound && status != http.StatusServiceUnavailable
	})
	if status != http.StatusOK {
		t.Fatalf("%s genesis = %d %s", name, status, result)
	}
	epoch, _ := identity.NewTrustEpoch(1)
	device := &conformanceDevice{name: name, account: accountID, client: ownerID, node: local.NodeID, epoch: epoch, key: key, audience: host, host: host, targets: targets,
		platform: "macos", agreement: owner.agreement, person: owner.person, role: account.RoleAdmin, nodeSigning: local.Public().SigningPublic}
	// The activation publishes the client API asynchronously.
	waitForTenant(t, 60*time.Second, name+" signed session", func() bool {
		return device.do(t, http.MethodGet, "/v1/status", nil).Status == http.StatusOK
	})
	return device
}

// conformanceDevice is one owner device: it signs every request
// (Plainpost-Signed-Request) and every operation with its key, under a
// strictly increasing sequence, and sends its requests to its node's client
// listeners in turn.
type conformanceDevice struct {
	name     string
	account  identity.AccountID
	client   identity.DeviceID
	node     identity.DeviceID
	epoch    identity.TrustEpoch
	key      *ecdsa.PrivateKey
	audience string
	host     string
	targets  []string

	// platform, agreement, person and role are the device's trust v2 record
	// (key is its signing key); nodeSigning verifies the Node's documents.
	platform    string
	agreement   *ecdsa.PrivateKey
	person      account.PersonID
	role        string
	nodeSigning []byte
	joined      *conformanceJoin

	mu       sync.Mutex
	sequence uint64
	next     int
	ops      int

	// The device's provider account (importSeededAccount).
	logical        identity.LogicalMailboxID
	authorityEpoch string
	user           string
	server         *providertest.Server
}

// conformanceResponse is one answer.
type conformanceResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

// problem decodes a node-sync problem answer.
func (r conformanceResponse) problem(t *testing.T) clientapi.Problem {
	t.Helper()
	problem, err := clientapi.DecodeProblemV1(r.Body)
	if err != nil {
		t.Fatalf("answer %d is not a problem: %s", r.Status, r.Body)
	}
	return problem
}

// kind is the answer's JSON "kind".
func (r conformanceResponse) kind() string {
	var head struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(r.Body, &head)
	return head.Kind
}

func (d *conformanceDevice) do(t *testing.T, method, path string, body []byte, headers ...string) conformanceResponse {
	t.Helper()
	return d.send(t, method, path, body, 30*time.Second, headers...)
}

// send signs and sends one request; headers are name, value pairs.
func (d *conformanceDevice) send(t *testing.T, method, path string, body []byte, timeout time.Duration, headers ...string) conformanceResponse {
	t.Helper()
	response, err := d.sendErr(method, path, body, timeout, headers...)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// sendErr is send without the testing.T, for a request a goroutine sends
// (the held long poll): failures are returned, never t.Fatal'd.
func (d *conformanceDevice) sendErr(method, path string, body []byte, timeout time.Duration, headers ...string) (conformanceResponse, error) {
	d.mu.Lock()
	// The sequence is consumed when the Node admits the request; the lock
	// is held until the answer so no later sequence overtakes it.
	defer d.mu.Unlock()
	d.sequence++
	target := d.targets[d.next%len(d.targets)]
	d.next++
	signed := nodesession.SignedRequestV1{AccountID: d.account, ClientID: d.client, NodeID: d.node, TrustEpoch: d.epoch, Audience: d.audience, Sequence: d.sequence, Method: method, Path: path, BodySHA256: sha256.Sum256(body), IssuedAt: time.Now().UTC().Truncate(time.Second)}
	signature, err := lowSSignature(d.key, nodesession.RequestTranscript(signed))
	if err != nil {
		return conformanceResponse{}, err
	}
	signed.Signature = signature
	header, err := sessionauth.EncodeSignedRequestHeader(signed)
	if err != nil {
		return conformanceResponse{}, err
	}
	request, err := http.NewRequest(method, "http://"+target+path, bytes.NewReader(body))
	if err != nil {
		return conformanceResponse{}, err
	}
	if body == nil {
		request.Body, request.ContentLength = http.NoBody, 0
	} else {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Host = d.host
	request.Header.Set(sessionauth.SignedRequestHeader, header)
	// The version handshake: the harness's device speaks this code's level and takes a recorded mutation.
	setConformanceHandshake(request.Header)
	for index := 0; index+1 < len(headers); index += 2 {
		if headers[index+1] == conformanceOmitHeader {
			request.Header.Del(headers[index])
			continue
		}
		request.Header.Set(headers[index], headers[index+1])
	}
	response, err := (&http.Client{Timeout: timeout}).Do(request)
	if err != nil {
		return conformanceResponse{}, fmt.Errorf("%s %s %s: %w", d.name, method, path, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return conformanceResponse{}, err
	}
	return conformanceResponse{Status: response.StatusCode, Header: response.Header, Body: raw}, nil
}

// conformanceOmitHeader, as a header value, leaves that header out of the request (a client that doesn't send it).
const conformanceOmitHeader = "\x00omit"

// setConformanceHandshake is the version handshake every client sends: the suite is a Linux client at this code's
// level that takes a recorded mutation.
func setConformanceHandshake(header http.Header) {
	header.Set(handshake.ClientHeader, "linux/conformance protocol="+strconv.Itoa(handshake.Level))
	header.Set(handshake.FeaturesHeader, handshake.MutationRecorded)
}

// lowSSignature is a raw low-S P-256 signature over transcript's SHA-256,
// as the apps sign.
func lowSSignature(key *ecdsa.PrivateKey, transcript []byte) ([]byte, error) {
	digest := sha256.Sum256(transcript)
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return nil, err
	}
	if half := new(big.Int).Rsh(elliptic.P256().Params().N, 1); s.Cmp(half) > 0 {
		s.Sub(elliptic.P256().Params().N, s)
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signature, nil
}

// expect sends a request and requires status, returning the answer.
func (d *conformanceDevice) expect(t *testing.T, status int, method, path string, body []byte, headers ...string) conformanceResponse {
	t.Helper()
	response := d.do(t, method, path, body, headers...)
	if response.Status != status {
		t.Fatalf("%s %s %s = %d %s; want %d", d.name, method, path, response.Status, response.Body, status)
	}
	return response
}

// encoded is value's canonical encoding (a clientapi Encode…V1).
func encoded[T any](t *testing.T, encode func(T) ([]byte, error), value T) []byte {
	t.Helper()
	raw, err := encode(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// decoded decodes an answer with a clientapi Decode…V1.
func decoded[T any](t *testing.T, decode func([]byte) (T, error), response conformanceResponse) T {
	t.Helper()
	value, err := decode(response.Body)
	if err != nil {
		t.Fatalf("decode %d %s: %v", response.Status, response.Body, err)
	}
	return value
}

// logicalText is a logical mailbox ID in its wire form.
func logicalText(id identity.LogicalMailboxID) string {
	return base64.RawURLEncoding.EncodeToString(id.Bytes())
}

// newConformanceLogical is a fresh random logical mailbox ID.
func newConformanceLogical(t *testing.T) identity.LogicalMailboxID {
	t.Helper()
	raw := make([]byte, 32)
	for {
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		if id, err := identity.NewLogicalMailboxID(raw); err == nil {
			return id
		}
	}
}

// conformanceMessage is a plain-text message for the fake provider.
func conformanceMessage(tag, from, to, subject, body string) []byte {
	return []byte(fmt.Sprintf("Message-ID: <%s@conformance.test>\r\nFrom: %s\r\nTo: %s\r\nSubject: %s\r\nDate: Mon, 10 Aug 2026 12:34:56 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n", tag, from, to, subject, body))
}

// conformanceAttachmentBytes is the seeded attachment's content.
const conformanceAttachmentBytes = "conformance attachment bytes"

// conformanceAttachmentMessage carries one attachment, report.txt, in
// 7bit: its declared (BODYSTRUCTURE) size is its content size. A base64
// part declares its encoded size, which the Node refuses to serve (see the
// task 11 report).
func conformanceAttachmentMessage(tag, to string) []byte {
	return []byte(fmt.Sprintf("Message-ID: <%s@conformance.test>\r\nFrom: Ada <ada@example.test>\r\nTo: %s\r\nSubject: Conformance attachment\r\nDate: Mon, 10 Aug 2026 12:35:56 +0000\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"b1\"\r\n\r\n--b1\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nSee the report.\r\n--b1\r\nContent-Type: text/plain; name=\"report.txt\"\r\nContent-Disposition: attachment; filename=\"report.txt\"\r\nContent-Transfer-Encoding: 7bit\r\n\r\n%s\r\n--b1--\r\n", tag, to, conformanceAttachmentBytes))
}

// conformanceInvitationMessage carries a calendar invitation (METHOD:REQUEST)
// to to, as an organizer's mail client sends it.
func conformanceInvitationMessage(tag, to string) []byte {
	calendar := fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Conformance//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:conformance-%s@example.test\r\nDTSTAMP:20261025T070000Z\r\nDTSTART:20261110T090000Z\r\nDTEND:20261110T100000Z\r\nSUMMARY:Conformance planning\r\nORGANIZER:mailto:ada@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:%s\r\nSEQUENCE:0\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", tag, to)
	return []byte(fmt.Sprintf("Message-ID: <%s@conformance.test>\r\nFrom: Ada <ada@example.test>\r\nTo: %s\r\nSubject: Conformance invitation\r\nDate: Mon, 10 Aug 2026 12:36:56 +0000\r\nMIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=\"b2\"\r\n\r\n--b2\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nYou are invited.\r\n--b2\r\nContent-Type: text/calendar; charset=utf-8; method=REQUEST\r\nContent-Transfer-Encoding: 7bit\r\n\r\n%s--b2--\r\n", tag, to, calendar))
}

// conformanceSubjects are the seeded Inbox messages: each case that changes
// a message uses its own.
var conformanceSubjects = []string{"Conformance hello", "Conformance read", "Conformance flag", "Conformance archive", "Conformance snooze", "Conformance move"}

// importSeededAccount starts the device's fake provider (generic IMAP,
// seeded Inbox), imports it through POST /v1/mail/providers/imap/import
// and waits until the account is ready and its mail is in the snapshot.
func (d *conformanceDevice) importSeededAccount(t *testing.T, tag string) *providertest.Server {
	t.Helper()
	d.user = "owner-" + tag + "@example.test"
	mailboxes := providertest.DefaultMailboxes(false)
	for index, subject := range conformanceSubjects {
		mailboxes[0].Messages = append(mailboxes[0].Messages, providertest.Message{Raw: conformanceMessage(fmt.Sprintf("%s-%d", tag, index), "Ada <ada@example.test>", d.user, subject, "Hello from "+tag+" "+subject+".")})
	}
	mailboxes[0].Messages = append(mailboxes[0].Messages, providertest.Message{Raw: conformanceAttachmentMessage(tag+"-attachment", d.user)}, providertest.Message{Raw: conformanceInvitationMessage(tag+"-invitation", d.user)})
	server := providertest.Start(t, providertest.Options{User: d.user, Password: conformanceTestPassword, Mailboxes: mailboxes})
	d.server = server
	d.logical = newConformanceLogical(t)
	result := d.importIMAP(t, server, d.user, d.logical)
	if result.State != clientapi.ProviderImportCreated {
		t.Fatalf("%s import = %+v", d.name, result)
	}
	d.waitReady(t, d.logical)
	d.waitSubject(t, d.logical, "Conformance attachment")
	for _, assignment := range d.accounts(t).Accounts[0].Assignments {
		if assignment.AuthorityEpoch != "" {
			d.authorityEpoch = assignment.AuthorityEpoch
		}
	}
	if d.authorityEpoch == "" {
		t.Fatalf("%s account has no authority epoch", d.name)
	}
	return server
}

// importIMAP imports a generic IMAP account on server as logical.
func (d *conformanceDevice) importIMAP(t *testing.T, server *providertest.Server, user string, logical identity.LogicalMailboxID) clientapi.ProviderImportResult {
	t.Helper()
	imap, smtp := server.Endpoints()
	archive := "Archive"
	request := encoded(t, clientapi.EncodeIMAPProviderImportRequestV1, clientapi.IMAPProviderImportRequest{
		ExpectedProviderIdentity: user, LogicalMailboxID: logical, Username: user, Password: conformanceTestPassword,
		IMAP:  clientapi.MailEndpoint{Host: imap.Host, Port: imap.Port, Security: string(imap.Security)},
		SMTP:  clientapi.MailEndpoint{Host: smtp.Host, Port: smtp.Port, Security: string(smtp.Security)},
		Roles: clientapi.MailboxRolePaths{Inbox: "INBOX", Sent: "Sent", Drafts: "Drafts", Trash: "Trash", Archive: &archive},
	})
	response := d.expect(t, http.StatusOK, http.MethodPost, "/v1/mail/providers/imap/import", request)
	return decoded(t, clientapi.DecodeProviderImportResultV1, response)
}

func (d *conformanceDevice) accounts(t *testing.T) clientapi.MailAccountsResult {
	t.Helper()
	return decoded(t, clientapi.DecodeMailAccountsResultV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/mail/accounts", nil))
}

// account is logical's entry in /v1/mail/accounts, if listed.
func (d *conformanceDevice) mailAccount(t *testing.T, logical identity.LogicalMailboxID) (clientapi.MailAccount, bool) {
	t.Helper()
	for _, account := range d.accounts(t).Accounts {
		if account.LogicalMailboxID == logical {
			return account, true
		}
	}
	return clientapi.MailAccount{}, false
}

func (d *conformanceDevice) waitReady(t *testing.T, logical identity.LogicalMailboxID) {
	t.Helper()
	waitForTenant(t, 60*time.Second, d.name+" account ready", func() bool {
		account, found := d.mailAccount(t, logical)
		return found && account.State == clientapi.MailAccountReady
	})
}

// snapshot is every message of logical's snapshot.
func (d *conformanceDevice) snapshot(t *testing.T, logical identity.LogicalMailboxID) []clientapi.Message {
	t.Helper()
	var messages []clientapi.Message
	after := ""
	for {
		request := encoded(t, clientapi.EncodeAccountSnapshotRequestV1, clientapi.AccountSnapshotRequest{After: after, Limit: 200, LogicalMailboxID: logical})
		response := d.do(t, http.MethodPost, "/v1/mail/snapshot", request)
		if response.Status != http.StatusOK {
			return nil
		}
		page := decoded(t, clientapi.DecodeSnapshotPageV1, response)
		messages = append(messages, page.Messages...)
		if page.NextCursor == "" {
			return messages
		}
		after = page.NextCursor
	}
}

// findSubject is logical's message with subject, if the snapshot has it.
func (d *conformanceDevice) findSubject(t *testing.T, logical identity.LogicalMailboxID, subject string) (clientapi.Message, bool) {
	t.Helper()
	for _, message := range d.snapshot(t, logical) {
		if message.Subject == subject {
			return message, true
		}
	}
	return clientapi.Message{}, false
}

// waitSubject waits until logical's snapshot has a message with subject.
func (d *conformanceDevice) waitSubject(t *testing.T, logical identity.LogicalMailboxID, subject string) clientapi.Message {
	t.Helper()
	var message clientapi.Message
	waitForTenant(t, 60*time.Second, d.name+" message "+subject, func() bool {
		var found bool
		message, found = d.findSubject(t, logical, subject)
		return found
	})
	return message
}

// message is the device account's seeded message with subject.
func (d *conformanceDevice) message(t *testing.T, subject string) clientapi.Message {
	t.Helper()
	return d.waitSubject(t, d.logical, subject)
}

// mutate signs variant as an operation of the device's account, sends it
// to /v1/mutations, and replays the same operation while the Node answers
// pending. It returns the terminal state.
func (d *conformanceDevice) mutate(t *testing.T, variant clientapi.OperationVariant) string {
	t.Helper()
	response, canonical := d.sendOperation(t, variant)
	deadline := time.Now().Add(60 * time.Second)
	for {
		if response.Status != http.StatusOK {
			t.Fatalf("%s %s = %d %s", d.name, variant.Kind, response.Status, response.Body)
		}
		result := decoded(t, clientapi.DecodeMutationResultV1, response)
		if result.State != "pending" {
			return result.State
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s %s still pending", d.name, variant.Kind)
		}
		time.Sleep(200 * time.Millisecond)
		response = d.do(t, http.MethodPost, "/v1/mutations", canonical)
	}
}

// sendOperation signs variant and sends it once; it returns the answer and
// the request body (to replay it).
func (d *conformanceDevice) sendOperation(t *testing.T, variant clientapi.OperationVariant) (conformanceResponse, []byte) {
	t.Helper()
	d.mu.Lock()
	d.ops++
	key := fmt.Sprintf("conformance-%s-%d-%d", d.name, time.Now().UnixNano(), d.ops)
	d.mu.Unlock()
	unsigned, err := clientapi.NewUnsignedOperationV2(clientapi.UnsignedOperation{Actor: activity.Human(),
		AccountID: d.account.String(), ClientID: d.client.String(), NodeID: d.node.String(),
		TrustEpoch: "1", AuthorityEpoch: d.authorityEpoch, LogicalMailboxID: d.logical,
		IdempotencyKey: key, IssuedAt: time.Now().UTC().Truncate(time.Second).Format(time.RFC3339), Variant: variant,
	})
	if err != nil {
		t.Fatal(err)
	}
	transcript, err := clientapi.OperationTranscriptV2(unsigned)
	if err != nil {
		t.Fatal(err)
	}
	operation, err := clientapi.NewSignedOperationV2(unsigned, signNodeAccountTest(t, d.key, transcript))
	if err != nil {
		t.Fatal(err)
	}
	canonical := encoded(t, clientapi.EncodeMutationRequestV1, clientapi.MutationRequest{CanonicalOperation: encoded(t, clientapi.EncodeOperationV2, operation)})
	return d.do(t, http.MethodPost, "/v1/mutations", canonical), canonical
}

// mailDeltaHead bootstraps a /v1/mail/deltas cursor at the head.
func (d *conformanceDevice) mailDeltaHead(t *testing.T) clientapi.MailDeltaPage {
	t.Helper()
	request := encoded(t, clientapi.EncodeDeltaRequestV1, clientapi.DeltaRequest{Limit: 200})
	return decoded(t, clientapi.DecodeMailDeltaPageV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/mail/deltas", request))
}

// mailDeltasSince reads /v1/mail/deltas from cursor (one page).
func (d *conformanceDevice) mailDeltasSince(t *testing.T, cursor string) (clientapi.MailDeltaPage, conformanceResponse) {
	t.Helper()
	request := encoded(t, clientapi.EncodeDeltaRequestV1, clientapi.DeltaRequest{After: cursor, Limit: 200})
	response := d.do(t, http.MethodPost, "/v1/mail/deltas", request)
	if response.Status != http.StatusOK {
		return clientapi.MailDeltaPage{}, response
	}
	return decoded(t, clientapi.DecodeMailDeltaPageV1, response), response
}

// userRecordRevision is the head revision of the device's user records.
func (d *conformanceDevice) userRecordRevision(t *testing.T) uint64 {
	t.Helper()
	request := encoded(t, clientapi.EncodeUserRecordChangesRequestV1, clientapi.UserRecordChangesRequest{Limit: 200})
	result := decoded(t, clientapi.DecodeUserRecordChangesResultV1, d.expect(t, http.StatusOK, http.MethodPost, "/v1/user-records/changes", request))
	return result.Revision
}

// neighbourState is what a case must leave unchanged in another tenant.
type neighbourState struct {
	cursor, revision string
	userRecords      uint64
	provider         string
}

func neighbourSnapshot(t *testing.T, device *conformanceDevice) neighbourState {
	t.Helper()
	head := device.mailDeltaHead(t)
	return neighbourState{cursor: head.NextCursor, revision: head.Revision, userRecords: device.userRecordRevision(t), provider: providerFingerprint(device.server)}
}

// providerFingerprint is a fake provider's mail state: every mailbox's
// messages (UID, flags, content digest) and every SMTP submission. A
// command that leaked onto another tenant's provider changes it even
// before that tenant's Node syncs it.
func providerFingerprint(server *providertest.Server) string {
	var out strings.Builder
	for _, name := range server.Mailboxes() {
		fmt.Fprintf(&out, "%s:", name)
		for _, message := range server.Messages(name) {
			digest := sha256.Sum256(message.Raw)
			flags := append([]string(nil), message.Flags...)
			sort.Strings(flags)
			fmt.Fprintf(&out, " %d%v%x", message.UID, flags, digest[:6])
		}
		out.WriteString("\n")
	}
	for _, submission := range server.Submissions() {
		digest := sha256.Sum256(submission.Message)
		fmt.Fprintf(&out, "submitted %x\n", digest[:6])
	}
	return out.String()
}

// assertNeighbourUnchanged: the other tenant's delta feed has no change
// since before the case, at the same revision, and its user records did not
// move.
func assertNeighbourUnchanged(t *testing.T, device *conformanceDevice, before neighbourState) {
	t.Helper()
	page, response := device.mailDeltasSince(t, before.cursor)
	if response.Status != 0 && response.Status != http.StatusOK {
		t.Fatalf("neighbour %s delta feed after the case = %d %s", device.name, response.Status, response.Body)
	}
	if len(page.Changes) != 0 || page.Revision != before.revision {
		t.Fatalf("neighbour %s saw %d changes (revision %s → %s)", device.name, len(page.Changes), before.revision, page.Revision)
	}
	if revision := device.userRecordRevision(t); revision != before.userRecords {
		t.Fatalf("neighbour %s user records moved %d → %d", device.name, before.userRecords, revision)
	}
	if after := providerFingerprint(device.server); after != before.provider {
		t.Fatalf("neighbour %s's provider changed:\nbefore %s\nafter  %s", device.name, before.provider, after)
	}
}

// waitFakeMessage waits until the provider's mailbox holds a message whose
// raw bytes contain needle and returns it.
func waitFakeMessage(t *testing.T, server *providertest.Server, mailbox, needle string) providertest.Message {
	t.Helper()
	var found providertest.Message
	waitForTenant(t, 60*time.Second, "a message with "+needle+" in "+mailbox, func() bool {
		for _, message := range server.Messages(mailbox) {
			if bytes.Contains(message.Raw, []byte(needle)) {
				found = message
				return true
			}
		}
		return false
	})
	return found
}

// fakeHas reports whether mailbox holds a message containing needle.
func fakeHas(server *providertest.Server, mailbox, needle string) bool {
	for _, message := range server.Messages(mailbox) {
		if bytes.Contains(message.Raw, []byte(needle)) {
			return true
		}
	}
	return false
}

// pollFor checks condition every interval until it holds or timeout passes.
// Cases that drive the provider sync on each check use it, so the account's
// session is not kept under constant reconcile pressure.
func pollFor(t *testing.T, timeout, interval time.Duration, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(interval)
	}
}

// raw sends an unauthenticated request (the join routes) to the device's
// node, in turn across its client listeners like every other request.
func (d *conformanceDevice) raw(t *testing.T, method, path string, body []byte, headers ...string) conformanceResponse {
	t.Helper()
	d.mu.Lock()
	target := d.targets[d.next%len(d.targets)]
	d.next++
	d.mu.Unlock()
	request, err := http.NewRequest(method, "http://"+target+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body == nil {
		request.Body, request.ContentLength = http.NoBody, 0
	} else {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Host = d.host
	// An unsigned request says who asks too: the routes served before authentication answer the handshake first.
	setConformanceHandshake(request.Header)
	for index := 0; index+1 < len(headers); index += 2 {
		request.Header.Set(headers[index], headers[index+1])
	}
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	if err != nil {
		t.Fatalf("%s %s %s: %v", d.name, method, path, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return conformanceResponse{Status: response.StatusCode, Header: response.Header, Body: raw}
}

// signedDocument verifies a Node-signed document ({kind, payload,
// signature}) with the Node's signing key and returns its kind and payload
// fields.
func (d *conformanceDevice) signedDocument(t *testing.T, response conformanceResponse) (string, map[string]json.RawMessage) {
	t.Helper()
	var document struct {
		Kind      string `json:"kind"`
		Payload   string `json:"payload"`
		Signature string `json:"signature"`
	}
	if err := json.Unmarshal(response.Body, &document); err != nil {
		t.Fatalf("signed document %d %s: %v", response.Status, response.Body, err)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(document.Payload)
	signature, _ := base64.RawURLEncoding.DecodeString(document.Signature)
	if !account.VerifyProtocolSignature(account.OperationNodeDocumentVerify, account.RoleDeviceSigning, d.nodeSigning, trust.NodeDocumentTranscript(document.Kind, payload), signature) {
		t.Fatalf("%s does not verify under the Node's key", document.Kind)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatal(err)
	}
	return document.Kind, fields
}

// self is the device's trust v2 identity.
func (d *conformanceDevice) self() trusttest.Device {
	return trusttest.Device{ID: d.client, PersonID: d.person, Kind: account.RecordKindDevice, Platform: d.platform, Role: d.role, Signing: d.key, Agreement: d.agreement}
}

// last is the chain's head state.
func (chain trustChain) last() account.TrustStateV2 { return chain.entries[len(chain.entries)-1].State }

// trustChain is the account's whole trust chain from genesis
// (GET /v1/trust/chain?after=genesis), verified, with its head and labels.
type trustChain struct {
	entries []trust.HistoryEntryV2
	head    trust.TrustCheckpoint
	labels  map[string]string
}

func (d *conformanceDevice) trustChain(t *testing.T) trustChain {
	t.Helper()
	response := d.expect(t, http.StatusOK, http.MethodGet, "/v1/trust/chain?after=genesis", nil)
	kind, fields := d.signedDocument(t, response)
	var chain trustChain
	var entries []json.RawMessage
	var more bool
	if kind != accounttrust.ChainPageKind || json.Unmarshal(fields["entries"], &entries) != nil || json.Unmarshal(fields["labels"], &chain.labels) != nil || json.Unmarshal(fields["more"], &more) != nil || more {
		t.Fatalf("trust chain = %s %v", kind, fields)
	}
	verifier := trust.NewChainV2()
	for _, raw := range entries {
		entry, err := trust.DecodeHistoryEntryV2(raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := verifier.Append(entry.State); err != nil {
			t.Fatalf("the served chain does not verify: %v", err)
		}
		chain.entries = append(chain.entries, entry)
	}
	head, err := trust.DecodeTrustCheckpointWire(fields["head"])
	if err != nil {
		t.Fatal(err)
	}
	chain.head = head
	return chain
}

// conformanceJoin is a device joining the account through the trust and
// join routes, as the apps do: the owner registers a join code, the newcomer
// asks with it (unauthenticated), the owner sees the request and admits it
// with a trust commit, and the newcomer polls its join until admitted.
type conformanceJoin struct {
	offer        trust.NodeJoinOffer
	macKey       [32]byte
	registered   conformanceResponse // POST /v1/trust/join-offers
	openState    conformanceResponse // GET /v1/trust/join-offers/{id} before the request
	receipt      conformanceResponse // POST /v1/join/requests
	badMAC       conformanceResponse // the same request with a wrong MAC
	requested    conformanceResponse // GET /v1/trust/join-offers/{id} after it
	pendingState conformanceResponse // GET /v1/join/requests/{id} before the commit
	commit       conformanceResponse // POST /v1/trust/commits
	replay       conformanceResponse // the same commit again
	admitted     conformanceResponse // GET /v1/join/requests/{id} after it
	before       trust.TrustCheckpoint
	device       *conformanceDevice // the joined device (iOS), with its own key
	label        string
}

func (j conformanceJoin) offerPath() string { return j.offer.OfferID.String() }

// joinDevice joins one device per node and returns that join to every
// later caller: an account admits a bounded number of devices, so each
// trust case asserts its own step of the one join.
func (d *conformanceDevice) joinDevice(t *testing.T) conformanceJoin {
	t.Helper()
	if d.joined != nil {
		return *d.joined
	}
	join := d.newJoin(t)
	d.joined = &join
	return join
}

func (d *conformanceDevice) newJoin(t *testing.T) conformanceJoin {
	t.Helper()
	var join conformanceJoin
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	macKey, err := trust.DeriveNodeJoinMACKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	join.macKey = macKey
	offerID, err := account.ParseID(uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	join.offer = trust.NodeJoinOffer{OfferID: offerID, AccountID: d.account, NodeID: d.node, CreatorDeviceID: d.client, MACKeyDigest: trust.NodeJoinMACKeyDigest(macKey[:]), CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute)}
	join.offer.Signature = signNodeAccountTest(t, d.key, trust.NodeJoinOfferTranscript(join.offer))
	offerWire, err := trust.EncodeNodeJoinOffer(join.offer)
	if err != nil {
		t.Fatal(err)
	}
	registration, _ := json.Marshal(map[string]any{"kind": "node.join-offer-registration.v1", "offer": json.RawMessage(offerWire), "macKey": base64.RawURLEncoding.EncodeToString(macKey[:])})
	join.registered = d.do(t, http.MethodPost, "/v1/trust/join-offers", registration)
	join.openState = d.do(t, http.MethodGet, "/v1/trust/join-offers/"+join.offerPath(), nil)

	// The newcomer, an iPhone with its own keys.
	signing, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	agreementKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	newcomerID, err := identity.ParseDeviceID(uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	join.label = "Conformance iPhone " + newcomerID.String()[:8]
	bundle := account.DeviceBundle{SigningKey: elliptic.Marshal(elliptic.P256(), signing.X, signing.Y), AgreementKey: elliptic.Marshal(elliptic.P256(), agreementKey.X, agreementKey.Y)}
	request := trust.NodeJoinRequest{OfferID: offerID, AccountID: d.account, NodeID: d.node, DeviceID: newcomerID, Platform: "ios", PublicBundle: bundle, Label: join.label, IssuedAt: now}
	request.Signature = signNodeAccountTest(t, signing, trust.NodeJoinRequestTranscript(request))
	requestWire, err := trust.EncodeNodeJoinRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	submission := func(mac [32]byte) []byte {
		body, _ := json.Marshal(map[string]any{"kind": "node.join-request-submission.v1", "request": json.RawMessage(requestWire), "mac": base64.RawURLEncoding.EncodeToString(mac[:])})
		return body
	}
	mac := trust.NodeJoinRequestMAC(macKey, request)
	wrong := mac
	wrong[0] ^= 1
	join.badMAC = d.raw(t, http.MethodPost, "/v1/join/requests", submission(wrong))
	join.receipt = d.raw(t, http.MethodPost, "/v1/join/requests", submission(mac))
	proof := func() string {
		issued := time.Now().UTC().Truncate(time.Second)
		signature := signNodeAccountTest(t, signing, trust.NodeJoinStatusTranscript(offerID, newcomerID, issued))
		return newcomerID.String() + " " + issued.Format(time.RFC3339) + " " + base64.RawURLEncoding.EncodeToString(signature)
	}
	join.pendingState = d.raw(t, http.MethodGet, "/v1/join/requests/"+join.offerPath(), nil, accounttrust.JoinProofHeader, proof())
	join.requested = d.do(t, http.MethodGet, "/v1/trust/join-offers/"+join.offerPath(), nil)
	var state struct {
		State      string          `json:"state"`
		Pending    json.RawMessage `json:"pending"`
		Request    json.RawMessage `json:"request"`
		RequestMAC string          `json:"requestMAC"`
	}
	if join.requested.Status != http.StatusOK || json.Unmarshal(join.requested.Body, &state) != nil || state.State != accounttrust.OfferRequested {
		t.Fatalf("offer after the join request = %d %s", join.requested.Status, join.requested.Body)
	}
	// The owner checks the MAC with its own key, then admits the pending
	// device with a commit (as the apps build it).
	seen, err := trust.DecodeNodeJoinRequest(state.Request)
	if err != nil || base64.RawURLEncoding.EncodeToString(func() []byte { m := trust.NodeJoinRequestMAC(macKey, seen); return m[:] }()) != state.RequestMAC {
		t.Fatalf("owner MAC check of the pending request: %v", err)
	}
	pending, err := trust.DecodeNodeJoinPending(state.Pending)
	if err != nil {
		t.Fatal(err)
	}
	chain := d.trustChain(t)
	join.before = chain.head
	evidence := trusttest.JoinEvidence(join.offer, seen, pending)
	newcomer := trusttest.Device{ID: newcomerID, PersonID: d.person, Kind: account.RecordKindDevice, Platform: seen.Platform, Role: d.role, Signing: signing, Agreement: agreementKey}
	next := trusttest.Next(chain.last(), d.self(), trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{newcomer}, Evidence: evidence})
	commit := trusttest.CommitRequest(chain.head, trusttest.Entry(next, evidence))
	join.commit = d.do(t, http.MethodPost, "/v1/trust/commits", commit)
	join.replay = d.do(t, http.MethodPost, "/v1/trust/commits", commit)
	join.admitted = d.raw(t, http.MethodGet, "/v1/join/requests/"+join.offerPath(), nil, accounttrust.JoinProofHeader, proof())
	join.device = &conformanceDevice{name: d.name + "-joined", account: d.account, client: newcomerID, node: d.node, epoch: d.epoch, key: signing, audience: d.audience, host: d.host, targets: d.targets,
		platform: seen.Platform, agreement: agreementKey, person: d.person, role: d.role, nodeSigning: d.nodeSigning, logical: d.logical, authorityEpoch: d.authorityEpoch, user: d.user, server: d.server}
	return join
}
