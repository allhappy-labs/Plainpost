package centrallink

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// ---- fixtures ----

func mustDevice(t *testing.T, value string) identity.DeviceID {
	t.Helper()
	id, err := identity.ParseDeviceID(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func publicKey(t *testing.T) []byte {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	return elliptic.Marshal(elliptic.P256(), key.X, key.Y)
}

type member struct {
	id identity.DeviceID
	// platform is a device's platform, or the record kind "node" or
	// "recovery".
	platform string
}

const (
	platformMacOS = "macos"
	kindNode      = "node"
)

// fakeTrust is an accounttrust.Store holding a chain of states whose last
// one is the head. The states have the v2 shape; their signatures are
// placeholders, which nothing here checks.
type fakeTrust struct {
	mu      sync.Mutex
	t       *testing.T
	account identity.AccountID
	commits []accounttrust.Commit
	broken  bool
	keys    map[identity.DeviceID]accounttrust.NodeKeys
}

func (store *fakeTrust) keysOf(device identity.DeviceID) accounttrust.NodeKeys {
	if store.keys == nil {
		store.keys = map[identity.DeviceID]accounttrust.NodeKeys{}
	}
	keys, ok := store.keys[device]
	if !ok {
		keys = newNodeKeys(store.t)
		keys.NodeID = device
		store.keys[device] = keys
	}
	return keys
}

func (store *fakeTrust) push(members ...member) trust.TrustCheckpoint {
	store.mu.Lock()
	defer store.mu.Unlock()
	epoch, _ := identity.NewTrustEpoch(1)
	revision := uint64(len(store.commits) + 1)
	records := make([]account.DeviceTrustRecordV2, 0, len(members))
	for index, value := range members {
		keys := store.keysOf(value.id)
		record := account.DeviceTrustRecordV2{AccountID: store.account, Epoch: epoch, Revision: 1, DeviceID: value.id, PersonID: account.PersonID(value.id), Kind: account.RecordKindDevice, Platform: value.platform, Role: account.RoleMember, Suite: account.SuiteP256V1, PublicBundle: account.DeviceBundle{SigningKey: keys.SigningPublic(), AgreementKey: keys.AgreementPublic()}, SignerDeviceID: members[0].id, Signature: bytes.Repeat([]byte{1}, 64)}
		if index == 0 {
			record.Role = account.RoleAdmin
		}
		switch value.platform {
		case kindNode:
			record.Kind, record.Platform, record.Role, record.PersonID = account.RecordKindNode, "", "", account.PersonID{}
		case account.RecordKindRecovery:
			record.Kind, record.Platform = account.RecordKindRecovery, ""
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool { return bytes.Compare(records[i].DeviceID[:], records[j].DeviceID[:]) < 0 })
	targets := make([]identity.DeviceID, 0, len(records))
	for _, record := range records {
		targets = append(targets, record.DeviceID)
	}
	state := account.TrustStateV2{AccountID: store.account, Epoch: epoch, Revision: revision, Transition: account.TrustTransitionV2{Kind: account.TransitionV2Genesis, TargetDeviceIDs: targets, PriorRecordDigests: []account.PriorRecordDigest{}}, Policy: account.TrustPolicyV2{Audience: account.AudienceTeam}, Members: records, SignerDeviceID: members[0].id, Signature: bytes.Repeat([]byte{2}, 64)}
	wire, err := trust.EncodeTrustStateV2(state)
	if err != nil {
		store.t.Fatalf("encode: %v", err)
	}
	parsed, err := trust.DecodeTrustStateV2(wire)
	if err != nil {
		store.t.Fatalf("decode: %v", err)
	}
	checkpoint := trust.CheckpointOfV2(parsed)
	store.commits = append(store.commits, accounttrust.Commit{Checkpoint: checkpoint, CommitWire: wire})
	return checkpoint
}

func (store *fakeTrust) Load(context.Context) (accounttrust.Head, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.broken || len(store.commits) == 0 {
		return accounttrust.Head{}, accounttrust.ErrUnavailable
	}
	last := store.commits[len(store.commits)-1]
	return accounttrust.Head{Revision: uint64(len(store.commits)), Checkpoint: last.Checkpoint, CommitWire: last.CommitWire}, nil
}

func (store *fakeTrust) Write(context.Context, uint64, accounttrust.Head, []accounttrust.Commit) (accounttrust.Head, error) {
	return accounttrust.Head{}, accounttrust.ErrRejected
}

func (store *fakeTrust) Commits(context.Context) ([]accounttrust.Commit, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]accounttrust.Commit(nil), store.commits...), nil
}

// fakeRepo keeps push tokens in memory.
type fakeRepo struct {
	mu     sync.Mutex
	tokens map[identity.DeviceID]nodepostgres.PushTokenRow
	sync   *fakeSync
}

func newFakeRepo(sync *fakeSync) *fakeRepo {
	return &fakeRepo{tokens: map[identity.DeviceID]nodepostgres.PushTokenRow{}, sync: sync}
}

func (repo *fakeRepo) PutPushToken(_ context.Context, _ identity.AccountID, row nodepostgres.PushTokenRow) error {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if existing, ok := repo.tokens[row.DeviceID]; ok && bytes.Equal(existing.APNsToken, row.APNsToken) {
		row.RoutingHandle = existing.RoutingHandle
	}
	repo.tokens[row.DeviceID] = row
	repo.sync.bump()
	return nil
}

func (repo *fakeRepo) RemovePushToken(_ context.Context, _ identity.AccountID, device identity.DeviceID) error {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	delete(repo.tokens, device)
	repo.sync.bump()
	return nil
}

func (repo *fakeRepo) PushTokens(context.Context, identity.AccountID) ([]nodepostgres.PushTokenRow, error) {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	var result []nodepostgres.PushTokenRow
	for _, row := range repo.tokens {
		result = append(result, row)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].DeviceID.String() < result[j].DeviceID.String() })
	return result, nil
}

func (repo *fakeRepo) SetRoutingHandles(_ context.Context, _ identity.AccountID, updates []nodepostgres.RoutingHandleUpdate) error {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	for _, update := range updates {
		row, ok := repo.tokens[update.DeviceID]
		if ok && bytes.Equal(row.APNsToken, update.APNsToken) {
			handle := update.RoutingHandle
			row.RoutingHandle = &handle
			repo.tokens[update.DeviceID] = row
		}
	}
	return nil
}

func (repo *fakeRepo) PushTokenRegistered(_ context.Context, _ identity.AccountID, device identity.DeviceID, token []byte) (bool, error) {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	row, ok := repo.tokens[device]
	return ok && row.RoutingHandle != nil && bytes.Equal(row.APNsToken, token), nil
}

type fakeSync struct {
	mu                 sync.Mutex
	generation, synced uint64
	notBefore          *time.Time
}

func (state *fakeSync) CentralLinkOrdersNotBefore(context.Context, identity.AccountID) (*time.Time, error) {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.notBefore, nil
}

func (state *fakeSync) bump() {
	state.mu.Lock()
	state.generation++
	state.mu.Unlock()
}

func (state *fakeSync) CentralLinkSyncGeneration(context.Context, identity.AccountID) (uint64, uint64, error) {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.generation, state.synced, nil
}

func (state *fakeSync) MarkCentralLinkChanged(context.Context, identity.AccountID) error {
	state.bump()
	return nil
}

func (state *fakeSync) MarkCentralLinkSynced(_ context.Context, _ identity.AccountID, generation uint64) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	if generation > state.synced {
		state.synced = generation
	}
	return nil
}

// fakeCentral is Central's link routes over TLS. It checks every proof
// with the Node key and the current or previous credential.
type fakeCentral struct {
	mu                    sync.Mutex
	t                     *testing.T
	server                *httptest.Server
	key                   account.ManifestKey
	nodeSigning           []byte
	nodeAgree             []byte
	account               identity.AccountID
	node                  identity.DeviceID
	linkID                [16]byte
	credential            [32]byte
	previous              *[32]byte
	down                  bool
	deleted               bool
	recipients            [][]linkwire.Recipient
	deletes               int
	rotations             int
	relayed               [][]byte
	badSignedEntitlements bool
	refuseRotate          bool
	now                   func() time.Time
	recipientsStatus      int
	resumes               int
	ordersNotBefore       []*time.Time
	// dateSkew moves Central's Date header off the test's clock.
	dateSkew time.Duration
	// noLinkRoutes answers every /v1/links/self route 404 (a Central rolled
	// back to a release without links).
	noLinkRoutes bool
	// relayStatus and relayCode answer /v1/notifications with that refusal.
	relayStatus int
	relayCode   string
	// requests counts every request Central got.
	requests int
}

func newFakeCentral(t *testing.T, node accounttrust.NodeKeys, accountID identity.AccountID) *fakeCentral {
	central := &fakeCentral{t: t, nodeSigning: node.SigningPublic(), nodeAgree: node.AgreementPublic(), account: accountID, node: node.NodeID}
	private, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	now := time.Now().UTC()
	central.key = account.ManifestKey{ID: "pagination-test", Purpose: account.PurposeTrustPagination, PublicKey: elliptic.Marshal(elliptic.P256(), private.X, private.Y), NotBefore: now.Add(-24 * time.Hour), ExpiresAt: now.Add(365 * 24 * time.Hour), Status: account.KeyActive, PrivateKey: private}
	_, _ = rand.Read(central.linkID[:])
	central.server = httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// Central's Date is the test's clock, as a real Central's matches a
		// Node's (the Node reads it to tell a clock skew).
		central.mu.Lock()
		now := central.now
		skew := central.dateSkew
		central.mu.Unlock()
		if now != nil {
			writer.Header().Set("Date", now().Add(skew).UTC().Format(http.TimeFormat))
		}
		central.serve(writer, request)
	}))
	t.Cleanup(central.server.Close)
	return central
}

func (central *fakeCentral) origin() string { return central.server.URL }

func (central *fakeCentral) pinned() linkwire.PinnedKey {
	return linkwire.PinnedKey{PublicKey: central.key.PublicKey, ServerKeyID: central.key.ID}
}

// linkResult answers a challenge (mapped: a document Central marks mapped).
func (central *fakeCentral) linkResult(nonce *[32]byte, mapped bool, accountID identity.AccountID, node identity.DeviceID, signing []byte) linkwire.LinkResult {
	central.t.Helper()
	payload, err := linkwire.LinkDocument{AccountID: accountID, ChallengeNonce: nonce, LinkID: central.linkID, Mapped: mapped, NodeID: node, NodeSigningKeyDigest: linkwire.NodeSigningKeyDigest(signing)}.Encode()
	if err != nil {
		central.t.Fatal(err)
	}
	document, err := linkwire.SignCentralDocument(central.key, linkwire.LinkDocumentKind, payload, time.Now())
	if err != nil {
		central.t.Fatal(err)
	}
	return linkwire.LinkResult{Link: document, SealedCredential: central.seal()}
}

func (central *fakeCentral) seal() linkwire.SealedCredential {
	central.t.Helper()
	var credential [32]byte
	_, _ = rand.Read(credential[:])
	if central.credential != [32]byte{} {
		previous := central.credential
		central.previous = &previous
	}
	central.credential = credential
	sealed, err := linkwire.SealCredential(rand.Reader, credential, central.nodeAgree, linkwire.SealBinding{AccountID: central.account, ExpiresAt: time.Now().Add(linkwire.CredentialLifetime), LinkID: central.linkID, NodeID: central.node})
	if err != nil {
		central.t.Fatal(err)
	}
	return sealed
}

func (central *fakeCentral) serve(writer http.ResponseWriter, request *http.Request) {
	central.mu.Lock()
	defer central.mu.Unlock()
	central.requests++
	if central.down {
		writer.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	body, _ := io.ReadAll(request.Body)
	if central.noLinkRoutes && strings.HasPrefix(request.URL.Path, "/v1/links/self") {
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	proof, err := linkwire.DecodeRequestProof(request.Header.Get(linkwire.ProofHeader))
	presented, authErr := linkwire.DecodeAuthorization(request.Header.Get("Authorization"))
	if err != nil || authErr != nil || proof.LinkID != central.linkID || central.deleted {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	var credentialBytes []byte
	if presented != nil {
		credentialBytes = presented[:]
	}
	now := time.Now()
	if central.now != nil {
		now = central.now()
	}
	if proof.Verify(central.nodeSigning, request.Method, request.URL.RequestURI(), body, credentialBytes, now) != nil {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	resume := presented == nil
	if !resume && *presented != central.credential && (central.previous == nil || *presented != *central.previous) {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	if resume && request.URL.Path != "/v1/links/self/credential" {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	if !resume && *presented == central.credential {
		central.previous = nil
	}
	switch request.URL.Path {
	case "/v1/links/self/credential":
		if central.refuseRotate && !resume {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		central.rotations++
		if resume {
			central.resumes++
		}
		document, _ := linkwire.EncodeCredentialResult(central.seal())
		_, _ = writer.Write(document)
	case "/v1/links/self/recipients":
		if central.recipientsStatus != 0 {
			writer.WriteHeader(central.recipientsStatus)
			return
		}
		list, err := linkwire.DecodeRecipientList(body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		recipients := list.Recipients
		central.ordersNotBefore = append(central.ordersNotBefore, list.OrdersNotBefore)
		central.recipients = append(central.recipients, recipients)
		var routes []linkwire.RecipientRoute
		for _, recipient := range recipients {
			handle := sha256.Sum256(recipient.DeviceID[:])
			if recipient.RoutingHandle != nil {
				handle = *recipient.RoutingHandle
			}
			routes = append(routes, linkwire.RecipientRoute{DeviceID: recipient.DeviceID, RoutingHandle: handle})
		}
		document, _ := linkwire.EncodeRecipientsResult(routes)
		_, _ = writer.Write(document)
	case "/v1/links/self/entitlements":
		payload, _ := linkwire.Entitlements{ExpiresAt: time.Now().Add(365 * 24 * time.Hour), Features: []string{linkwire.FeaturePush}, LinkID: central.linkID, NodeID: central.node}.Encode()
		key := central.key
		if central.badSignedEntitlements {
			other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			key.PrivateKey = other
		}
		document, _ := linkwire.SignCentralDocument(key, linkwire.EntitlementsKind, payload, time.Now())
		wire, _ := document.Encode()
		_, _ = writer.Write(wire)
	case "/v1/links/self":
		central.deletes++
		central.deleted = true
		writer.WriteHeader(http.StatusNoContent)
	case "/v1/notifications":
		if central.relayStatus != 0 {
			writer.WriteHeader(central.relayStatus)
			_, _ = writer.Write([]byte(`{"code":"` + central.relayCode + `","kind":"central.link-problem.v1"}`))
			return
		}
		central.relayed = append(central.relayed, body)
		_, _ = writer.Write([]byte(`{"kind":"producer.notification.submit-response.v2","outcome":"accepted"}`))
	default:
		writer.WriteHeader(http.StatusNotFound)
	}
}

func (central *fakeCentral) set(apply func(*fakeCentral)) {
	central.mu.Lock()
	defer central.mu.Unlock()
	apply(central)
}

type harness struct {
	t       *testing.T
	manager *Manager
	store   *MemoryStore
	trust   *fakeTrust
	repo    *fakeRepo
	sync    *fakeSync
	central *fakeCentral
	keys    accounttrust.NodeKeys
	account identity.AccountID
	iphone  identity.DeviceID
	mac     identity.DeviceID
	other   identity.DeviceID
	clock   *testClock
	config  Config
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (clock *testClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *testClock) Advance(duration time.Duration) {
	clock.mu.Lock()
	clock.now = clock.now.Add(duration)
	clock.mu.Unlock()
}

func newNodeKeys(t *testing.T) accounttrust.NodeKeys {
	t.Helper()
	signing, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	agreement, _ := ecdh.P256().GenerateKey(rand.Reader)
	return accounttrust.NodeKeys{NodeID: mustDevice(t, "56924b6c-0000-4000-8000-000000000001"), SigningScalar: [32]byte(signing.D.FillBytes(make([]byte, 32))), AgreementScalar: [32]byte(agreement.Bytes())}
}

func newHarness(t *testing.T, modify func(*Config)) *harness {
	t.Helper()
	accountID, _ := identity.ParseAccountID("f0f38818-0000-4000-8000-000000000002")
	h := &harness{t: t, account: accountID, iphone: mustDevice(t, "11111111-0000-4000-8000-000000000001"), mac: mustDevice(t, "22222222-0000-4000-8000-000000000001"), other: mustDevice(t, "33333333-0000-4000-8000-000000000001"), clock: &testClock{now: time.Now().UTC().Truncate(time.Second)}}
	h.keys = newNodeKeys(t)
	h.trust = &fakeTrust{t: t, account: accountID}
	h.trust.push(member{h.iphone, platformIOS}, member{h.mac, platformMacOS}, member{h.keys.NodeID, kindNode})
	h.sync = &fakeSync{}
	h.repo = newFakeRepo(h.sync)
	h.store = &MemoryStore{}
	h.central = newFakeCentral(t, h.keys, accountID)
	h.central.now = h.clock.Now
	client, err := NewClient(h.central.server.Client(), h.keys.Sign, rand.Reader, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	h.config = Config{Account: accountID, Keys: h.keys, Store: h.store, Trust: h.trust, Repo: h.repo, Sync: h.sync, Client: client, Clock: h.clock.Now}
	if modify != nil {
		modify(&h.config)
	}
	if h.manager, err = NewManager(h.config); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) principal(device identity.DeviceID) sessionauth.Principal {
	epoch, _ := identity.NewTrustEpoch(1)
	return sessionauth.Principal{AccountID: h.account, ClientID: device, NodeID: h.keys.NodeID, TrustEpoch: epoch}
}

// install runs Turn On as a device does: challenge, Central, install.
func (h *harness) install() linkwire.LinkInstall {
	h.t.Helper()
	ctx := context.Background()
	result, err := h.manager.Challenge(ctx, h.principal(h.iphone))
	if err != nil {
		h.t.Fatal(err)
	}
	challenge, err := linkwire.VerifiedChallenge(result.Challenge, time.Now())
	if err != nil {
		h.t.Fatal(err)
	}
	linkResult := h.central.linkResult(&challenge.Nonce, false, challenge.AccountID, challenge.NodeID, challenge.NodeSigningPublicKey)
	install := linkwire.LinkInstall{CentralKey: h.central.pinned(), Link: linkResult.Link, Origin: h.central.origin(), SealedCredential: linkResult.SealedCredential}
	if _, err := h.manager.Install(ctx, h.principal(h.iphone), install); err != nil {
		h.t.Fatalf("Install = %v", err)
	}
	return install
}

func (h *harness) pushToken(device identity.DeviceID, head trust.TrustCheckpoint) linkwire.PushToken {
	agreement, _ := ecdh.P256().GenerateKey(rand.Reader)
	return linkwire.PushToken{AgreementPublicKey: agreement.PublicKey().Bytes(), Transport: linkwire.TransportAPNs, Token: bytes.Repeat([]byte{device[0]}, 32), Environment: "production", Topic: "com.marynavdovenko.Plainpost", TrustHead: head}
}

func (h *harness) head() trust.TrustCheckpoint {
	head, _ := h.trust.Load(context.Background())
	return head.Checkpoint
}

// ---- tests ----

func TestTurnOnLinksSyncsAndShowsEntitlements(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	if _, err := h.manager.PutPushToken(ctx, h.principal(h.iphone), h.pushToken(h.iphone, h.head())); err != nil {
		t.Fatal(err)
	}
	if _, found := h.manager.StatusObject(ctx); found {
		t.Fatal("status reports a link before Turn On")
	}
	h.install()
	record, _, found, _ := h.store.Load(ctx)
	if !found || !record.Active() || record.Origin != h.central.origin() || record.Credential != h.central.credential {
		t.Fatalf("record = %+v", record)
	}
	if len(h.central.recipients) == 0 || len(h.central.recipients[len(h.central.recipients)-1]) != 1 {
		t.Fatalf("recipients sent = %v", h.central.recipients)
	}
	registered, _ := h.repo.PushTokenRegistered(ctx, h.account, h.iphone, bytes.Repeat([]byte{h.iphone[0]}, 32))
	if !registered {
		t.Fatal("the push token got no route")
	}
	object, found := h.manager.StatusObject(ctx)
	state, err := linkwire.DecodeStatusObject(object)
	if !found || err != nil || state.State != linkwire.StateOn || len(state.Features) != 1 || state.Features[0] != linkwire.FeaturePush {
		t.Fatalf("status = %s %v", object, err)
	}
	// A second push token PUT answers registered at once.
	answer, err := h.manager.PutPushToken(ctx, h.principal(h.iphone), h.pushToken(h.iphone, h.head()))
	if err != nil || answer != linkwire.PushTokenRegistered {
		t.Fatalf("push token = %s %v", answer, err)
	}
}

func TestInstallRefusesWhatDoesNotBindToThisNodesChallenge(t *testing.T) {
	ctx := context.Background()
	type mutation func(h *harness, challenge linkwire.Challenge, install *linkwire.LinkInstall)
	resign := func(h *harness, document linkwire.LinkDocument) linkwire.CentralDocument {
		payload, _ := document.Encode()
		signed, _ := linkwire.SignCentralDocument(h.central.key, linkwire.LinkDocumentKind, payload, time.Now())
		return signed
	}
	cases := map[string]struct {
		mutate mutation
		want   error
	}{
		"foreign nonce": {func(h *harness, challenge linkwire.Challenge, install *linkwire.LinkInstall) {
			var nonce [32]byte
			_, _ = rand.Read(nonce[:])
			*install = h.linkInstall(&nonce, challenge.AccountID, challenge.NodeID, challenge.NodeSigningPublicKey)
		}, ErrChallenge},
		"wrong account": {func(h *harness, challenge linkwire.Challenge, install *linkwire.LinkInstall) {
			other, _ := identity.ParseAccountID("99999999-0000-4000-8000-000000000002")
			*install = h.linkInstall(&challenge.Nonce, other, challenge.NodeID, challenge.NodeSigningPublicKey)
		}, ErrLinkInvalid},
		"wrong node": {func(h *harness, challenge linkwire.Challenge, install *linkwire.LinkInstall) {
			*install = h.linkInstall(&challenge.Nonce, challenge.AccountID, h.other, challenge.NodeSigningPublicKey)
		}, ErrLinkInvalid},
		"wrong key": {func(h *harness, challenge linkwire.Challenge, install *linkwire.LinkInstall) {
			*install = h.linkInstall(&challenge.Nonce, challenge.AccountID, challenge.NodeID, publicKey(t))
		}, ErrLinkInvalid},
		"mapped": {func(h *harness, challenge linkwire.Challenge, install *linkwire.LinkInstall) {
			link, _ := linkwire.DecodeLinkDocument(install.Link.Payload)
			link.ChallengeNonce, link.Mapped = nil, true
			install.Link = resign(h, link)
		}, ErrLinkInvalid},
		"bad Central signature": {func(h *harness, challenge linkwire.Challenge, install *linkwire.LinkInstall) {
			other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			install.CentralKey = linkwire.PinnedKey{PublicKey: elliptic.Marshal(elliptic.P256(), other.X, other.Y), ServerKeyID: h.central.key.ID}
		}, ErrLinkInvalid},
		"credential sealed for another link": {func(h *harness, challenge linkwire.Challenge, install *linkwire.LinkInstall) {
			sealed, _ := linkwire.SealCredential(rand.Reader, [32]byte{9}, h.keys.AgreementPublic(), linkwire.SealBinding{AccountID: h.account, ExpiresAt: time.Now().Add(time.Hour), LinkID: [16]byte{7}, NodeID: h.keys.NodeID})
			install.SealedCredential = sealed
		}, ErrLinkInvalid},
		"credential sealed to another key": {func(h *harness, challenge linkwire.Challenge, install *linkwire.LinkInstall) {
			other, _ := ecdh.P256().GenerateKey(rand.Reader)
			link, _ := linkwire.DecodeLinkDocument(install.Link.Payload)
			sealed, _ := linkwire.SealCredential(rand.Reader, [32]byte{9}, other.PublicKey().Bytes(), linkwire.SealBinding{AccountID: h.account, ExpiresAt: time.Now().Add(time.Hour), LinkID: link.LinkID, NodeID: h.keys.NodeID})
			install.SealedCredential = sealed
		}, ErrLinkInvalid},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			result, _ := h.manager.Challenge(ctx, h.principal(h.mac))
			challenge, _ := linkwire.VerifiedChallenge(result.Challenge, time.Now())
			install := h.linkInstall(&challenge.Nonce, challenge.AccountID, challenge.NodeID, challenge.NodeSigningPublicKey)
			test.mutate(h, challenge, &install)
			if _, err := h.manager.Install(ctx, h.principal(h.mac), install); !errors.Is(err, test.want) {
				t.Fatalf("Install = %v, want %v", err, test.want)
			}
			if _, _, found, _ := h.store.Load(ctx); found {
				t.Fatal("a refused link was stored")
			}
		})
	}
	t.Run("expired challenge", func(t *testing.T) {
		h := newHarness(t, nil)
		result, _ := h.manager.Challenge(ctx, h.principal(h.mac))
		challenge, _ := linkwire.VerifiedChallenge(result.Challenge, time.Now())
		install := h.linkInstall(&challenge.Nonce, challenge.AccountID, challenge.NodeID, challenge.NodeSigningPublicKey)
		h.clock.Advance(linkwire.ChallengeLifetime + time.Second)
		if _, err := h.manager.Install(ctx, h.principal(h.mac), install); !errors.Is(err, ErrChallenge) {
			t.Fatalf("Install = %v", err)
		}
	})
	t.Run("used challenge", func(t *testing.T) {
		h := newHarness(t, nil)
		install := h.install()
		if _, err := h.manager.Install(ctx, h.principal(h.mac), install); !errors.Is(err, ErrChallenge) {
			t.Fatalf("replayed Install = %v", err)
		}
	})
	t.Run("origin mismatch", func(t *testing.T) {
		h := newHarness(t, func(config *Config) { config.CentralOrigin = "https://api.plainpost.dev" })
		result, _ := h.manager.Challenge(ctx, h.principal(h.mac))
		if result.CentralOrigin != "https://api.plainpost.dev" {
			t.Fatal("challenge doesn't name the Node's Central")
		}
		challenge, _ := linkwire.VerifiedChallenge(result.Challenge, time.Now())
		install := h.linkInstall(&challenge.Nonce, challenge.AccountID, challenge.NodeID, challenge.NodeSigningPublicKey)
		if _, err := h.manager.Install(ctx, h.principal(h.mac), install); !errors.Is(err, ErrCentralMismatch) {
			t.Fatalf("Install = %v", err)
		}
	})
	t.Run("with manifests the pinned key isn't enough", func(t *testing.T) {
		var manifestKey account.ManifestKey
		h := newHarness(t, func(config *Config) {
			config.Manifests = func(time.Time) ([]account.SignedManifest, error) {
				return []account.SignedManifest{{Keys: []account.ManifestKey{manifestKey}}}, nil
			}
		})
		other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		manifestKey = h.central.key
		manifestKey.PublicKey, manifestKey.PrivateKey = elliptic.Marshal(elliptic.P256(), other.X, other.Y), nil
		result, _ := h.manager.Challenge(ctx, h.principal(h.mac))
		challenge, _ := linkwire.VerifiedChallenge(result.Challenge, time.Now())
		install := h.linkInstall(&challenge.Nonce, challenge.AccountID, challenge.NodeID, challenge.NodeSigningPublicKey)
		if _, err := h.manager.Install(ctx, h.principal(h.mac), install); !errors.Is(err, ErrLinkInvalid) {
			t.Fatalf("Install with the manifests' other key = %v", err)
		}
		manifestKey = h.central.key
		manifestKey.PrivateKey = nil
		if _, err := h.manager.Install(ctx, h.principal(h.mac), install); err != nil {
			t.Fatalf("Install with the manifests' key = %v", err)
		}
	})
	t.Run("only Mac and iPhone members", func(t *testing.T) {
		h := newHarness(t, nil)
		for _, device := range []identity.DeviceID{h.keys.NodeID, h.other} {
			if _, err := h.manager.Challenge(ctx, h.principal(device)); !errors.Is(err, ErrNotMember) {
				t.Fatalf("Challenge(%s) = %v", device, err)
			}
		}
	})
}

func (h *harness) linkInstall(nonce *[32]byte, accountID identity.AccountID, node identity.DeviceID, signing []byte) linkwire.LinkInstall {
	result := h.central.linkResult(nonce, false, accountID, node, signing)
	return linkwire.LinkInstall{CentralKey: h.central.pinned(), Link: result.Link, Origin: h.central.origin(), SealedCredential: result.SealedCredential}
}

func TestPushTokenRegistration(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	head := h.head()
	if _, err := h.manager.PutPushToken(ctx, h.principal(h.mac), h.pushToken(h.mac, head)); !errors.Is(err, ErrPlatform) {
		t.Fatalf("Mac push token = %v", err)
	}
	// A route on a transport this Node doesn't serve is refused even from an
	// iPhone (the wire refuses one first; the manager doesn't rely on it).
	for _, transport := range []linkwire.Transport{linkwire.TransportFCM, linkwire.TransportWNS, "webpush"} {
		token := h.pushToken(h.iphone, head)
		token.Transport = transport
		if _, err := h.manager.PutPushToken(ctx, h.principal(h.iphone), token); !errors.Is(err, ErrPlatform) {
			t.Fatalf("%s push token = %v", transport, err)
		}
	}
	if tokens, _ := h.repo.PushTokens(ctx, h.account); len(tokens) != 0 {
		t.Fatal("a refused transport stored a route")
	}
	unknown := head
	unknown.CommitDigest[0] ^= 1
	if _, err := h.manager.PutPushToken(ctx, h.principal(h.iphone), h.pushToken(h.iphone, unknown)); !errors.Is(err, ErrUnknownHead) {
		t.Fatalf("unknown head = %v", err)
	}
	// An older head of the chain that also holds the device is fine; one
	// that doesn't hold it is not.
	older := head
	h.trust.push(member{h.iphone, platformIOS}, member{h.other, platformIOS}, member{h.keys.NodeID, kindNode})
	if answer, err := h.manager.PutPushToken(ctx, h.principal(h.iphone), h.pushToken(h.iphone, older)); err != nil || answer != linkwire.PushTokenWaiting {
		t.Fatalf("older head = %s %v (no link yet: waiting)", answer, err)
	}
	h.trust.push(member{h.other, platformIOS}, member{h.iphone, platformIOS}, member{h.keys.NodeID, kindNode})
	if _, err := h.manager.PutPushToken(ctx, h.principal(h.other), h.pushToken(h.other, older)); !errors.Is(err, ErrUnknownHead) {
		t.Fatalf("head without the device = %v", err)
	}
	if err := h.manager.DeletePushToken(ctx, h.principal(h.iphone)); err != nil {
		t.Fatal(err)
	}
	if tokens, _ := h.repo.PushTokens(ctx, h.account); len(tokens) != 0 {
		t.Fatal("deleted push token remains")
	}
}

func TestCentralDownOnlyDelaysPushAndTheSyncResumes(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	h.central.set(func(central *fakeCentral) { central.down = true })
	before := len(h.central.recipients)
	answer, err := h.manager.PutPushToken(ctx, h.principal(h.iphone), h.pushToken(h.iphone, h.head()))
	if err != nil || answer != linkwire.PushTokenWaiting {
		t.Fatalf("push token with Central down = %s %v", answer, err)
	}
	// The Node's own work (the head, the routes) is untouched.
	if _, err := h.manager.Challenge(ctx, h.principal(h.mac)); err != nil {
		t.Fatalf("challenge with Central down = %v", err)
	}
	h.central.set(func(central *fakeCentral) { central.down = false })
	h.clock.Advance(10 * time.Minute)
	h.manager.pass(ctx, false)
	if len(h.central.recipients) != before+1 {
		t.Fatalf("sync didn't resume: %d -> %d", before, len(h.central.recipients))
	}
	if registered, _ := h.repo.PushTokenRegistered(ctx, h.account, h.iphone, bytes.Repeat([]byte{h.iphone[0]}, 32)); !registered {
		t.Fatal("route not registered after Central came back")
	}
	// Nothing new to say: no further sync.
	h.manager.pass(ctx, false)
	if len(h.central.recipients) != before+1 {
		t.Fatal("synced although nothing changed")
	}
}

// A device the head no longer holds is dropped from Central's list at the
// next sync and from the producer's recipients at once.
func TestRemovedDeviceLeavesTheRecipientsAndCentralsList(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.trust.push(member{h.iphone, platformIOS}, member{h.other, platformIOS}, member{h.keys.NodeID, kindNode})
	head := h.head()
	for _, device := range []identity.DeviceID{h.iphone, h.other} {
		if _, err := h.manager.PutPushToken(ctx, h.principal(device), h.pushToken(device, head)); err != nil {
			t.Fatal(err)
		}
	}
	h.install()
	recipients := Recipients{Source: h.repo, Trust: h.trust, Account: h.account}
	set, err := recipients.Current(ctx, h.account)
	if err != nil || len(set.Recipients) != 2 {
		t.Fatalf("recipients = %+v %v", set, err)
	}
	for _, recipient := range set.Recipients {
		if recipient.Stamp.Head != head.CommitDigest || recipient.Stamp.Revision != head.Revision {
			t.Fatal("recipient not stamped with its registered head")
		}
	}
	// The Node removes "other" (the store's membership effect would switch its
	// rows off; here the head alone already drops it).
	h.trust.push(member{h.iphone, platformIOS}, member{h.keys.NodeID, kindNode})
	_ = h.sync.MarkCentralLinkChanged(ctx, h.account)
	set, err = recipients.Current(ctx, h.account)
	if err != nil || len(set.Recipients) != 1 || set.Recipients[0].DeviceID != h.iphone {
		t.Fatalf("recipients after removal = %+v %v", set, err)
	}
	h.manager.pass(ctx, false)
	last := h.central.recipients[len(h.central.recipients)-1]
	if len(last) != 1 || last[0].DeviceID != h.iphone {
		t.Fatalf("Central's list after removal = %+v", last)
	}
}

func TestTurnOffWhileCentralIsDownRetriesAndLeavesATombstone(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	h.central.set(func(central *fakeCentral) { central.down = true })
	state, err := h.manager.TurnOff(ctx)
	if err != nil || state.State != linkwire.StateTurningOff {
		t.Fatalf("TurnOff = %+v %v", state, err)
	}
	record, _, _, _ := h.store.Load(ctx)
	if record.Active() {
		t.Fatal("push still uses a link that is turning off")
	}
	if _, err := (RelayAuthorizer{Store: h.store, Client: h.config.Client}).AuthorizeRelayHeaders(ctx, http.MethodPost, "/v1/notifications", []byte("{}")); err == nil {
		t.Fatal("relay authorized under a link turning off")
	}
	h.central.set(func(central *fakeCentral) { central.down = false })
	h.clock.Advance(time.Minute)
	h.manager.pass(ctx, false)
	if h.central.deletes != 1 {
		t.Fatalf("deletes = %d", h.central.deletes)
	}
	record, _, found, _ := h.store.Load(ctx)
	if !found || record.State != linkwire.StateOff {
		t.Fatalf("record after delete = %+v", record)
	}
	if _, found := h.manager.StatusObject(ctx); found {
		t.Fatal("status reports a turned-off link")
	}
	if _, err := h.manager.DeletionOrder(ctx, h.principal(h.iphone)); !errors.Is(err, ErrNoLink) {
		t.Fatalf("deletion order without a link = %v", err)
	}
}

func TestDeletionOrderIsSignedByTheNode(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	result, err := h.manager.DeletionOrder(ctx, h.principal(h.mac))
	if err != nil || !result.Order.Verify(h.keys.SigningPublic()) || result.Origin != h.central.origin() {
		t.Fatalf("order = %+v %v", result, err)
	}
	order, _ := linkwire.DecodeDeletionOrder(result.Order.Payload)
	if order.LinkID != h.central.linkID || order.NodeID != h.keys.NodeID {
		t.Fatal("order names another link")
	}
}

func TestDeleteLinkDeletesTheLinkAtCentral(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	record, _, _, _ := h.store.Load(ctx)
	if err := DeleteLink(ctx, h.manager.config.Client, h.keys, h.account, record); err != nil || h.central.deletes != 1 {
		t.Fatalf("delete = %v (%d)", err, h.central.deletes)
	}
}

func TestEntitlementsAreOnlyDisplayed(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.central.set(func(central *fakeCentral) { central.badSignedEntitlements = true })
	h.install()
	object, found := h.manager.StatusObject(ctx)
	state, _ := linkwire.DecodeStatusObject(object)
	if !found || state.State != linkwire.StateOn || len(state.Features) != 0 {
		t.Fatalf("unverified entitlements shown: %s", object)
	}
	// Push works without verified entitlements: routes, sync, relay auth.
	if _, err := h.manager.PutPushToken(ctx, h.principal(h.iphone), h.pushToken(h.iphone, h.head())); err != nil {
		t.Fatal(err)
	}
	if _, err := (RelayAuthorizer{Store: h.store, Client: h.config.Client}).AuthorizeRelayHeaders(ctx, http.MethodPost, "/v1/notifications", []byte("{}")); err != nil {
		t.Fatalf("relay without entitlements = %v", err)
	}
	if set, err := (Recipients{Source: h.repo, Trust: h.trust, Account: h.account}).Current(ctx, h.account); err != nil || len(set.Recipients) != 1 {
		t.Fatalf("recipients without entitlements = %v", err)
	}
	// Good ones are kept and a later bad one doesn't replace them.
	h.central.set(func(central *fakeCentral) { central.badSignedEntitlements = false })
	h.clock.Advance(EntitlementsRefresh + time.Minute)
	h.manager.pass(ctx, false)
	object, _ = h.manager.StatusObject(ctx)
	if state, _ := linkwire.DecodeStatusObject(object); len(state.Features) != 1 {
		t.Fatalf("verified entitlements not shown: %s", object)
	}
	h.central.set(func(central *fakeCentral) { central.badSignedEntitlements = true })
	h.clock.Advance(EntitlementsRefresh + time.Minute)
	h.manager.pass(ctx, false)
	object, _ = h.manager.StatusObject(ctx)
	if state, _ := linkwire.DecodeStatusObject(object); len(state.Features) != 1 {
		t.Fatalf("a bad document replaced the good one: %s", object)
	}
	// An expired entitlement turns nothing local off either.
	h.clock.Advance(2 * 365 * 24 * time.Hour)
	if _, err := h.manager.PutPushToken(ctx, h.principal(h.iphone), h.pushToken(h.iphone, h.head())); err != nil {
		t.Fatalf("push token after lapse = %v", err)
	}
}

func TestCredentialRotatesDailyAndResumesWhenRefused(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	first, _, _, _ := h.store.Load(ctx)
	h.manager.pass(ctx, false)
	if h.central.rotations != 0 {
		t.Fatal("rotated a fresh credential")
	}
	h.clock.Advance(CredentialRotateAfter + time.Minute)
	h.manager.pass(ctx, false)
	second, _, _, _ := h.store.Load(ctx)
	if h.central.rotations != 1 || second.Credential == first.Credential || second.Credential != h.central.credential {
		t.Fatalf("rotation = %d", h.central.rotations)
	}
	h.central.set(func(central *fakeCentral) { central.refuseRotate = true })
	h.clock.Advance(CredentialRotateAfter + time.Minute)
	h.manager.pass(ctx, false)
	third, _, _, _ := h.store.Load(ctx)
	if h.central.rotations != 2 || third.Credential != h.central.credential {
		t.Fatal("a refused rotation didn't resume")
	}
}

func TestHTTPRoutes(t *testing.T) {
	h := newHarness(t, nil)
	handler := NewHTTPHandler(h.manager)
	call := func(method, path string, body []byte, device identity.DeviceID) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, bytes.NewReader(body))
		request = request.WithContext(sessionauth.WithPrincipalForTesting(request.Context(), h.principal(device)))
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	if response := call(http.MethodPost, ChallengePath, nil, h.iphone); response.Code != http.StatusOK {
		t.Fatalf("challenge = %d %s", response.Code, response.Body)
	}
	token, _ := h.pushToken(h.mac, h.head()).Encode()
	if response := call(http.MethodPut, PushTokenPath, token, h.mac); response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), `"code":"platform"`) {
		t.Fatalf("Mac push token = %d %s", response.Code, response.Body)
	}
	token, _ = h.pushToken(h.iphone, h.head()).Encode()
	if response := call(http.MethodPut, PushTokenPath, token, h.iphone); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"state":"waiting"`) {
		t.Fatalf("push token = %d %s", response.Code, response.Body)
	}
	if response := call(http.MethodDelete, PushTokenPath, nil, h.iphone); response.Code != http.StatusNoContent {
		t.Fatalf("delete push token = %d", response.Code)
	}
	if response := call(http.MethodPost, DeletionOrderPath, nil, h.iphone); response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), `"code":"no-link"`) {
		t.Fatalf("deletion order = %d %s", response.Code, response.Body)
	}
	if response := call(http.MethodPut, LinkPath, []byte("{}"), h.iphone); response.Code != http.StatusBadRequest {
		t.Fatalf("bad install = %d", response.Code)
	}
	if response := call(http.MethodGet, LinkPath, nil, h.iphone); response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET link = %d", response.Code)
	}
	response := call(http.MethodDelete, LinkPath, nil, h.iphone)
	var state struct{ State string }
	_ = json.Unmarshal(response.Body.Bytes(), &state)
	if response.Code != http.StatusOK || state.State != linkwire.StateOff {
		t.Fatalf("turn off without link = %d %s", response.Code, response.Body)
	}
}

const officialCentralOrigin = "https://api.plainpost.dev"

// installAt runs Turn On with a Central document installed under origin.
func (h *harness) installAt(origin string) error {
	h.t.Helper()
	ctx := context.Background()
	result, err := h.manager.Challenge(ctx, h.principal(h.iphone))
	if err != nil {
		h.t.Fatal(err)
	}
	challenge, err := linkwire.VerifiedChallenge(result.Challenge, time.Now())
	if err != nil {
		h.t.Fatal(err)
	}
	linkResult := h.central.linkResult(&challenge.Nonce, false, challenge.AccountID, challenge.NodeID, challenge.NodeSigningPublicKey)
	_, err = h.manager.Install(ctx, h.principal(h.iphone), linkwire.LinkInstall{CentralKey: h.central.pinned(), Link: linkResult.Link, Origin: origin, SealedCredential: linkResult.SealedCredential})
	return err
}

// The Node's configured Central is the only origin an install may name.
func TestInstallNeedsTheConfiguredOrigin(t *testing.T) {
	h := newHarness(t, func(config *Config) { config.CentralOrigin = officialCentralOrigin })
	if err := h.installAt("https://central.example"); !errors.Is(err, ErrCentralMismatch) {
		t.Fatalf("Install at another origin = %v", err)
	}
	if err := h.installAt(officialCentralOrigin); err != nil {
		t.Fatalf("Install at the configured origin = %v", err)
	}
	record, _, found, _ := h.store.Load(context.Background())
	if !found || !record.Active() || record.Origin != officialCentralOrigin {
		t.Fatalf("record = %+v", record)
	}
}

// A Turn Off stuck while Central is unreachable doesn't block Turn On: the new
// link replaces the turning-off record, and nothing the old link's delete
// does afterwards changes it.
func TestTurnOnWhileTurningOffMakesTheNewLinkAndKeepsIt(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	h.central.set(func(central *fakeCentral) { central.down = true })
	if state, err := h.manager.TurnOff(ctx); err != nil || state.State != linkwire.StateTurningOff {
		t.Fatalf("TurnOff = %+v %v", state, err)
	}
	h.install()
	record, _, found, _ := h.store.Load(ctx)
	if !found || record.State != linkwire.StateOn {
		t.Fatalf("record after Turn On = %+v", record)
	}
	h.central.set(func(central *fakeCentral) { central.down = false })
	h.clock.Advance(time.Minute)
	h.manager.pass(ctx, false)
	h.clock.Advance(maxBackoff + time.Minute)
	h.manager.pass(ctx, false)
	after, _, found, _ := h.store.Load(ctx)
	if !found || after.State != linkwire.StateOn || after.LinkID != record.LinkID {
		t.Fatalf("record after the old link's delete window = %+v", after)
	}
	if state, err := h.manager.State(ctx); err != nil || state.State != linkwire.StateOn {
		t.Fatalf("State = %+v %v", state, err)
	}
	// The old link's pending delete went with its record: today's Install
	// replaces the record, so the Node no longer holds an order for it.
	if h.central.deletes != 0 {
		t.Fatalf("deletes = %d", h.central.deletes)
	}
}

// Run waits LoopInterval with nothing scheduled, and only until the earliest
// scheduled retry still ahead (never under minBackoff).
func TestManagerWaitsForTheEarliestScheduledRetry(t *testing.T) {
	h := newHarness(t, nil)
	if got := h.manager.nextWait(); got != LoopInterval {
		t.Fatalf("nextWait with nothing scheduled = %s, want %s", got, LoopInterval)
	}
	now := h.clock.Now()
	h.manager.stateMu.Lock()
	h.manager.nextEntitlements = now.Add(40 * time.Second)
	h.manager.nextSync = now.Add(8 * time.Second)
	h.manager.nextDelete = now.Add(-time.Second) // past: not a wait
	h.manager.stateMu.Unlock()
	if got := h.manager.nextWait(); got != 8*time.Second {
		t.Fatalf("nextWait = %s, want the recipient sync's 8s", got)
	}
	h.manager.stateMu.Lock()
	h.manager.nextSync = now.Add(time.Millisecond)
	h.manager.stateMu.Unlock()
	if got := h.manager.nextWait(); got != minBackoff {
		t.Fatalf("nextWait = %s, want the %s floor", got, minBackoff)
	}
}

// With a long Idle (multi mode) an idle manager waits about that long, and a
// stored link's own deadlines (credential rotation, entitlements refresh)
// bring the next pass forward.
func TestManagerWaitsForTheStoredLinksNextDeadline(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, func(config *Config) { config.Idle = 30 * time.Minute })
	if got := h.manager.nextWait(); got < 22*time.Minute || got > 38*time.Minute {
		t.Fatalf("nextWait with nothing stored = %s, want about 30 min", got)
	}
	now := h.clock.Now()
	h.install()
	record, revision, found, err := h.store.Load(ctx)
	if err != nil || !found || record.State != linkwire.StateOn {
		t.Fatalf("installed link = %+v, %t, %v", record, found, err)
	}
	record.CredentialIssuedAt, record.CredentialExpiresAt = now.Add(-CredentialRotateAfter+10*time.Minute), now.Add(48*time.Hour)
	if revision, err = h.store.Save(ctx, revision, record); err != nil {
		t.Fatal(err)
	}
	h.manager.stateMu.Lock()
	h.manager.entitlementsAt = time.Time{}
	h.manager.stateMu.Unlock()
	h.manager.noteRecordDue(ctx)
	if got := h.manager.nextWait(); got != 10*time.Minute {
		t.Fatalf("nextWait = %s, want the credential rotation in 10 min", got)
	}
	h.manager.stateMu.Lock()
	h.manager.entitlementsAt = now.Add(-EntitlementsRefresh + 5*time.Minute)
	h.manager.stateMu.Unlock()
	h.manager.noteRecordDue(ctx)
	if got := h.manager.nextWait(); got != 5*time.Minute {
		t.Fatalf("nextWait = %s, want the entitlements refresh in 5 min", got)
	}
	if _, err := h.store.Save(ctx, revision, Record{State: linkwire.StateOff}); err != nil {
		t.Fatal(err)
	}
	h.manager.noteRecordDue(ctx)
	if got := h.manager.nextWait(); got < 22*time.Minute {
		t.Fatalf("nextWait for a link that is off = %s, want about 30 min", got)
	}
}

// NL-4: a call to Central that keeps failing is retried further and further apart, up to maxBackoff, and never at
// the exact same moment as every other tenant's. Fixed 30 and 60 second retries had every linked tenant of a cell
// calling a Central that was down in step, and all of them together when it came back.
func TestFailedCallsToCentralBackOffWithJitter(t *testing.T) {
	for _, first := range []time.Duration{credentialRetry, entitlementsRetry} {
		var backoff time.Duration
		want := first
		for attempt := 1; attempt <= 8; attempt++ {
			var wait time.Duration
			backoff, wait = retryAfter(backoff, first)
			if backoff != want {
				t.Fatalf("first %s, attempt %d: backoff %s, want %s", first, attempt, backoff, want)
			}
			if wait < backoff*3/4 || wait > backoff*5/4 {
				t.Fatalf("first %s, attempt %d: wait %s is not within a quarter of %s", first, attempt, wait, backoff)
			}
			want = min(want*2, maxBackoff)
		}
		if backoff != maxBackoff {
			t.Fatalf("first %s: the backoff ends at %s, want %s", first, backoff, maxBackoff)
		}
	}
}

// NL-6: a Central rolled back to before the link routes answers the delete 404. That is not a deleted link: the
// link stays turning off and the delete is tried again, so it is not left active at Central while the Node says off.
func TestTurnOffAgainstACentralWithoutLinkRoutesKeepsRetrying(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	h.central.set(func(central *fakeCentral) { central.noLinkRoutes = true })
	if state, err := h.manager.TurnOff(ctx); err != nil || state.State != linkwire.StateTurningOff {
		t.Fatalf("TurnOff = %+v %v", state, err)
	}
	h.clock.Advance(time.Minute)
	h.manager.pass(ctx, false)
	if record, _, found, _ := h.store.Load(ctx); !found || record.State != linkwire.StateTurningOff {
		t.Fatalf("record after a 404 delete = %+v, want still turning off", record)
	}
	h.central.set(func(central *fakeCentral) { central.noLinkRoutes = false })
	h.clock.Advance(maxBackoff + time.Minute)
	h.manager.pass(ctx, false)
	if record, _, found, _ := h.store.Load(ctx); !found || record.State != linkwire.StateOff || h.central.deletes != 1 {
		t.Fatalf("record once the routes are back = %+v, deletes %d; want off after one delete", record, h.central.deletes)
	}
}

// NL-5: a stopped link is offered to Central again about once an hour. While Central refuses it, it stays stopped
// and is not asked more often; once Central takes it, push is back on without anyone turning notifications on.
func TestAStoppedLinkIsProbedAndComesBackWhenCentralTakesIt(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	h.central.set(func(central *fakeCentral) { central.deleted = true })
	h.manager.RelayRefused(401, "")
	h.manager.pass(ctx, false)
	if record, _, _, _ := h.store.Load(ctx); record.State != linkwire.StateStopped {
		t.Fatalf("state after a refused resume = %q", record.State)
	}
	h.manager.stateMu.Lock()
	next := h.manager.nextStoppedProbe
	h.manager.stateMu.Unlock()
	if wait := next.Sub(h.clock.Now()); wait < ProbeAfterNotFound*3/4 || wait > ProbeAfterNotFound*5/4 {
		t.Fatalf("the first probe of a stopped link is in %s, want about %s", wait, ProbeAfterNotFound)
	}
	h.clock.Advance(2 * ProbeAfterNotFound)
	h.manager.pass(ctx, false)
	if record, _, _, _ := h.store.Load(ctx); record.State != linkwire.StateStopped {
		t.Fatalf("a link Central still refuses = %q, want stopped", record.State)
	}
	h.central.set(func(central *fakeCentral) { central.deleted = false })
	h.clock.Advance(2 * ProbeAfterNotFound)
	h.manager.pass(ctx, false)
	record, _, _, _ := h.store.Load(ctx)
	if record.State != linkwire.StateOn || !record.Active() {
		t.Fatalf("state once Central takes the link = %q, want on", record.State)
	}
}

// NL-7: notifications are turned on again while the delete of the link's previous life is still on its way. Central
// reissued the link, the late delete then retired it. The install finds out by using the new credential once, and
// fails so the device asks for a new link; it used to store a link Central refuses, and push stopped.
func TestReinstallOverALinkTheLateDeleteRetiredFails(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	h.central.set(func(central *fakeCentral) { central.down = true })
	if state, err := h.manager.TurnOff(ctx); err != nil || state.State != linkwire.StateTurningOff {
		t.Fatalf("TurnOff = %+v %v", state, err)
	}
	h.central.set(func(central *fakeCentral) { central.down = false })
	// Central issues the link again, then the late delete lands: every request under it is refused from now on.
	result, err := h.manager.Challenge(ctx, h.principal(h.iphone))
	if err != nil {
		t.Fatal(err)
	}
	challenge, err := linkwire.VerifiedChallenge(result.Challenge, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	linkResult := h.central.linkResult(&challenge.Nonce, false, challenge.AccountID, challenge.NodeID, challenge.NodeSigningPublicKey)
	h.central.set(func(central *fakeCentral) { central.deleted = true })
	_, err = h.manager.Install(ctx, h.principal(h.iphone), linkwire.LinkInstall{CentralKey: h.central.pinned(), Link: linkResult.Link, Origin: h.central.origin(), SealedCredential: linkResult.SealedCredential})
	if !errors.Is(err, ErrLinkInvalid) {
		t.Fatalf("Install over a retired link = %v, want ErrLinkInvalid", err)
	}
	if record, _, found, _ := h.store.Load(ctx); found && record.Active() {
		t.Fatalf("the Node kept a link Central refuses: %+v", record)
	}
}
