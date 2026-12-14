package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/centrallink"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	nodeNotification "github.com/allhappy-labs/plainpost/services/internal/node/notification"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

func pushTokenRow(device pushTestDevice, head account.TrustStateV2, token byte) nodepostgres.PushTokenRow {
	return nodepostgres.PushTokenRow{DeviceID: device.id, APNsToken: bytes.Repeat([]byte{token}, 32), Topic: "com.marynavdovenko.Plainpost", Environment: "production", AgreementPublicKey: elliptic.Marshal(elliptic.P256(), device.agreement.X, device.agreement.Y), TrustHead: trust.CheckpointOfV2(head)}
}

func activeCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table, column string, device identity.DeviceID) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE "+column+"=$1 AND active", device.String()).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// The trust head write that removes a device switches its push routes off
// in the same transaction and marks Central's list changed (Batch 7): here
// the Node's removal of B.
func TestLiveRemovalDropsPushRoutesWithTheHead(t *testing.T) {
	cfg, pool := preparedStartupNode(t)
	defer pool.Close()
	ctx := context.Background()
	resources, err := initializeNode(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer resources.Close()
	installation, _ := enrollment.NewPostgresInstallationStateStore(resources.secretStore)
	state, err := installation.LoadOrInitialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	accountID, _ := identity.ParseAccountID("81000000-0000-4000-8000-000000000001")
	if _, err := pool.Exec(ctx, `INSERT INTO node_accounts(id) VALUES($1) ON CONFLICT DO NOTHING`, accountID.String()); err != nil {
		t.Fatal(err)
	}
	a, b := newPushTestDevice(t, "81000000-0000-4000-8000-000000000003"), newPushTestDevice(t, "81000000-0000-4000-8000-000000000004")
	stamp := account.TrustStateV2{Epoch: 1, Revision: 1}
	for _, device := range []pushTestDevice{a, b} {
		if err := resources.repository.PutPushToken(ctx, accountID, pushTokenRow(device, stamp, device.id[15])); err != nil {
			t.Fatal(err)
		}
	}
	before, _, _ := resources.secretStore.CentralLinkSyncGeneration(ctx, accountID)
	// Genesis (A, B, the Node) alone removes nobody: deletion orders stay good.
	w := seedPushAccount(t, ctx, resources, state.Identity)
	if notBefore, err := resources.secretStore.CentralLinkOrdersNotBefore(ctx, accountID); err != nil || notBefore != nil {
		t.Fatalf("orders not before after genesis = %v %v", notBefore, err)
	}
	// A join of D, then the Node removes B.
	removing := time.Now().UTC().Truncate(time.Second)
	w.joinAndRemove(ctx)
	if activeCount(t, ctx, pool, "node_push_tokens", "device_id", b.id) != 0 {
		t.Fatal("the removed device keeps a push route")
	}
	if activeCount(t, ctx, pool, "node_push_tokens", "device_id", a.id) != 1 {
		t.Fatal("a member lost its push route")
	}
	after, _, _ := resources.secretStore.CentralLinkSyncGeneration(ctx, accountID)
	if after <= before {
		t.Fatal("Central's recipient list wasn't marked changed")
	}
	// The removal voids every deletion order issued until now (B may hold one).
	notBefore, err := resources.secretStore.CentralLinkOrdersNotBefore(ctx, accountID)
	if err != nil || notBefore == nil || notBefore.Before(removing.Add(time.Second)) || notBefore.After(time.Now().Add(2*time.Second)) {
		t.Fatalf("orders not before after the removal = %v %v (removal at %v)", notBefore, err, removing)
	}
}

// linkRelay is Central's relay under the link: it checks the PlainpostLink
// headers with the Node key and keeps the envelopes.
type linkRelay struct {
	mu         sync.Mutex
	t          *testing.T
	nodeKey    []byte
	credential [32]byte
	linkID     [16]byte
	envelopes  [][]byte
	refused    int
}

func (relay *linkRelay) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	relay.mu.Lock()
	defer relay.mu.Unlock()
	body, _ := io.ReadAll(request.Body)
	proof, err := linkwire.DecodeRequestProof(request.Header.Get(linkwire.ProofHeader))
	credential, authErr := linkwire.DecodeAuthorization(request.Header.Get("Authorization"))
	if err != nil || authErr != nil || credential == nil || *credential != relay.credential || proof.LinkID != relay.linkID || proof.Verify(relay.nodeKey, request.Method, request.URL.RequestURI(), body, credential[:], time.Now()) != nil || request.URL.Path != "/v1/notifications" {
		relay.refused++
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	var submission struct {
		Envelope string `json:"envelope"`
		Kind     string `json:"kind"`
	}
	_ = json.Unmarshal(body, &submission)
	envelope, _ := base64.RawURLEncoding.DecodeString(submission.Envelope)
	relay.envelopes = append(relay.envelopes, envelope)
	_, _ = writer.Write([]byte(`{"kind":"producer.notification.submit-response.v2","outcome":"accepted"}`))
}

func scalarKey(scalar [32]byte) *ecdsa.PrivateKey {
	key := &ecdsa.PrivateKey{D: new(big.Int).SetBytes(scalar[:])}
	key.Curve = elliptic.P256()
	key.X, key.Y = elliptic.P256().ScalarBaseMult(scalar[:])
	return key
}

// Under the link the Node sends push itself: to every iPhone of its head
// with a push token (D joined on the Node gets push), never to the removed
// B, each envelope carrying the head that device registered, opened with
// its own key, through Central's relay under the link.
func TestLiveLinkModePublishesToTheNodesMembersAtTheirHeads(t *testing.T) {
	cfg, pool := preparedStartupNode(t)
	defer pool.Close()
	ctx := context.Background()
	resources, err := initializeNode(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer resources.Close()
	installation, _ := enrollment.NewPostgresInstallationStateStore(resources.secretStore)
	state, err := installation.LoadOrInitialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO node_accounts(id) VALUES('81000000-0000-4000-8000-000000000001') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	// B's route is there before the Node removes B.
	accountID, _ := identity.ParseAccountID("81000000-0000-4000-8000-000000000001")
	w := seedPushAccount(t, ctx, resources, state.Identity)
	w.joinAndRemove(ctx)
	if w.accountID != accountID {
		t.Fatal("seed account changed")
	}
	for _, device := range []pushTestDevice{w.a, w.d} {
		registered := w.head
		if device.id == w.a.id {
			registered = w.genesis
		}
		if err := resources.repository.PutPushToken(ctx, w.accountID, pushTokenRow(device, registered, device.id[15])); err != nil {
			t.Fatal(err)
		}
		_ = resources.repository.SetRoutingHandles(ctx, w.accountID, []nodepostgres.RoutingHandleUpdate{{DeviceID: device.id, APNsToken: bytes.Repeat([]byte{device.id[15]}, 32), RoutingHandle: [32]byte{device.id[15], 1}}})
	}
	// B registers after its removal: the head still drops it.
	_ = resources.repository.PutPushToken(ctx, w.accountID, pushTokenRow(w.b, w.genesis, 0x0b))
	_ = resources.repository.SetRoutingHandles(ctx, w.accountID, []nodepostgres.RoutingHandleUpdate{{DeviceID: w.b.id, APNsToken: bytes.Repeat([]byte{0x0b}, 32), RoutingHandle: [32]byte{0x0b, 1}}})

	relay := &linkRelay{t: t, nodeKey: state.Identity.Public().SigningPublic, linkID: [16]byte{0x4c, 1}}
	_, _ = rand.Read(relay.credential[:])
	server := httptest.NewTLSServer(relay)
	defer server.Close()
	store, err := centrallink.NewPostgresStore(resources.secretStore, w.accountID, state.Identity.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	publisher := &nodeNotificationPublisher{repository: resources.repository, secretStore: resources.secretStore, linkHTTP: server.Client()}
	activeState := enrollment.InstallationState{Identity: state.Identity, Active: &enrollment.ActiveState{AccountID: w.accountID, NodeID: state.Identity.NodeID, ActivationVersion: enrollment.ActivationVersionNodeAccount}}
	signer := func() (nodeNotification.NodeSigner, error) {
		return nodeNotification.NewP256Signer(state.Identity.NodeID, scalarKey(state.Identity.SigningScalar)), nil
	}
	// Without a link nothing changes: the link path declines.
	if _, _, linked, err := publisher.linkedProducerFor(ctx, w.accountID, activeState, signer); linked || err != nil {
		t.Fatalf("linked without a link = %t %v", linked, err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := store.Save(ctx, 0, centrallink.Record{State: linkwire.StateOn, LinkID: relay.linkID, Origin: server.URL, Credential: relay.credential, CredentialIssuedAt: now, CredentialExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	producer, ok, linked, err := publisher.linkedProducerFor(ctx, w.accountID, activeState, signer)
	if err != nil || !ok || !linked || producer == nil {
		t.Fatalf("linked producer = %t %t %v", ok, linked, err)
	}
	// Publish through a real producer with the link's recipients and relay; the content and outbox are the push test's fakes.
	linkClient, _, _ := newCentralLinkClient(activeState)
	linkRelayTransport, err := nodeNotification.NewLinkHTTPRelay(server.URL, centrallink.RelayAuthorizer{Store: store, Client: linkClient}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	signerValue, _ := signer()
	recipients := centrallink.Recipients{Source: resources.repository, Trust: w.store, Account: w.accountID}
	built, err := nodeNotification.NewProducer(nodeNotification.ProducerDependencies{Recipients: recipients, Content: pushTestContent{}, Signer: signerValue, Outbox: &pushTestOutbox{}, Relay: linkRelayTransport})
	if err != nil {
		t.Fatal(err)
	}
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{1}, 32))
	if err := built.Publish(ctx, mail.CommittedProjection{Account: w.accountID, Revision: 1, Changes: []mail.ProjectionChange{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, Kind: mail.ProjectionUpsert, MessageID: "message-1", ThreadID: "thread-1"}}}); err != nil {
		t.Fatalf("Publish = %v", err)
	}
	if relay.refused != 0 || len(relay.envelopes) != 2 {
		t.Fatalf("relay got %d envelopes, refused %d", len(relay.envelopes), relay.refused)
	}
	nodePublic := scalarKey(state.Identity.SigningScalar).PublicKey
	opened := map[identity.DeviceID]nodeNotification.OpenedEnvelope{}
	for _, envelope := range relay.envelopes {
		header, err := nodeNotification.ParseOpaqueHeader(envelope)
		if err != nil {
			t.Fatal(err)
		}
		device := w.a
		want := w.genesis
		if header.RecipientDeviceID == w.d.id {
			device, want = w.d, w.head
		} else if header.RecipientDeviceID != w.a.id {
			t.Fatalf("envelope for %s", header.RecipientDeviceID)
		}
		value, err := nodeNotification.OpenEnvelope(envelope, device.agreement, nodePublic, time.Now())
		if err != nil {
			t.Fatalf("open = %v", err)
		}
		if value.Header.TrustHead != account.TrustCommitV2Digest(want) || value.Header.TrustRevision != want.Revision {
			t.Fatalf("%s's envelope carries another head", header.RecipientDeviceID)
		}
		opened[header.RecipientDeviceID] = value
	}
	if _, ok := opened[w.d.id]; !ok {
		t.Fatal("the device that joined on the Node got no push")
	}
	if _, ok := opened[w.b.id]; ok {
		t.Fatal("the removed device got push")
	}
}
