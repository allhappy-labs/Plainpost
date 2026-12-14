package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/centrallink"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	nodeNotification "github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// These tests run the real Central link service, its routes and the real
// notification relay (Postgres repositories, migrations applied to their own
// schema) against the real Node side (the Central link manager, its push
// tokens and recipients on the Node database, and the producer in link
// mode), over TLS. Only Sign in with Apple and APNs are fakes. Central is
// the hosted module's test harness process
// (PlainpostHosted/cmd/plainpost-central-e2e), named by
// PLAINPOST_TEST_CENTRAL_E2E_BINARY; Scripts/test-central-link-interop.sh
// builds it and runs these tests against it.

const e2eAudience = "com.marynavdovenko.Plainpost"

type e2ePush struct {
	token    []byte
	envelope []byte
}

type e2eCentralOptions struct {
	NoLinks      bool
	RelayRefusal string // "" | "not_entitled" | "unauthorized"
}

// e2eCentral is a real Central: link routes and the relay over TLS, in the
// harness process.
type e2eCentral struct {
	t      *testing.T
	origin string
	client *http.Client        // trusts only the harness certificate
	key    account.ManifestKey // no private key
}

// startE2ECentral launches $PLAINPOST_TEST_CENTRAL_E2E_BINARY. It skips when
// the variable is unset, unless PLAINPOST_REQUIRE_CENTRAL_E2E=1, which makes
// that a t.Fatal. Full mode also needs TEST_POSTGRES_URL.
func startE2ECentral(t *testing.T, options e2eCentralOptions) *e2eCentral {
	t.Helper()
	binary := os.Getenv("PLAINPOST_TEST_CENTRAL_E2E_BINARY")
	if binary == "" {
		if os.Getenv("PLAINPOST_REQUIRE_CENTRAL_E2E") == "1" {
			t.Fatal("PLAINPOST_TEST_CENTRAL_E2E_BINARY is required when PLAINPOST_REQUIRE_CENTRAL_E2E=1")
		}
		t.Skip("PLAINPOST_TEST_CENTRAL_E2E_BINARY is required for the Central link interop tests")
	}
	var args []string
	if options.RelayRefusal != "" {
		args = []string{"--relay-refusal", options.RelayRefusal}
	} else {
		baseURL := os.Getenv("TEST_POSTGRES_URL")
		if baseURL == "" {
			if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
				t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
			}
			t.Skip("TEST_POSTGRES_URL is required for the Central link end-to-end tests")
		}
		args = []string{"--database-url", baseURL}
		if options.NoLinks {
			args = append(args, "--no-links")
		}
	}
	cmd := exec.Command(binary, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	// Closing stdin is the harness's cue to drop its schema and exit.
	t.Cleanup(func() {
		_ = stdin.Close()
		select {
		case err := <-exited:
			if err != nil {
				t.Errorf("the Central harness exited with %v", err)
			}
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			t.Error("the Central harness didn't exit on stdin EOF")
		}
	})
	type readResult struct {
		line []byte
		err  error
	}
	readyRead := make(chan readResult, 1)
	go func() {
		line, err := bufio.NewReader(stdout).ReadBytes('\n')
		readyRead <- readResult{line, err}
	}()
	var line []byte
	var readErr error
	select {
	case result := <-readyRead:
		line, readErr = result.line, result.err
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		readErr = errors.New("no ready line within 60s")
	}
	go func() { exited <- cmd.Wait() }()
	if readErr != nil {
		t.Fatalf("the Central harness didn't get ready: %v", readErr)
	}
	var ready struct {
		Kind          string `json:"kind"`
		Origin        string `json:"origin"`
		Certificate   string `json:"certificate"`
		PaginationKey struct {
			ID        string    `json:"id"`
			PublicKey []byte    `json:"publicKey"`
			NotBefore time.Time `json:"notBefore"`
			ExpiresAt time.Time `json:"expiresAt"`
		} `json:"paginationKey"`
	}
	if err := json.Unmarshal(line, &ready); err != nil || ready.Kind != "central-e2e.ready.v1" {
		t.Fatalf("the Central harness's ready line = %q %v", line, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(ready.Certificate)) {
		t.Fatal("the Central harness's certificate doesn't parse")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	t.Cleanup(transport.CloseIdleConnections)
	key := account.ManifestKey{ID: ready.PaginationKey.ID, Purpose: account.PurposeTrustPagination, PublicKey: ready.PaginationKey.PublicKey, NotBefore: ready.PaginationKey.NotBefore, ExpiresAt: ready.PaginationKey.ExpiresAt, Status: account.KeyActive}
	return &e2eCentral{t: t, origin: ready.Origin, client: &http.Client{Transport: transport}, key: key}
}

// turnOn is what a member device does: Sign in with Apple, Central's
// POST /v1/links with the Node's challenge, then the result to the Node.
func (central *e2eCentral) turnOn(ctx context.Context, manager *centrallink.Manager, principal sessionauth.Principal, subject string) linkwire.LinkDocument {
	t := central.t
	t.Helper()
	challenge, err := manager.Challenge(ctx, principal)
	if err != nil {
		t.Fatalf("challenge = %v", err)
	}
	body, err := linkwire.LinkRequest{AppleIdentityToken: "good:" + subject, Challenge: challenge.Challenge}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	status, raw := central.post("/v1/links", body)
	if status != http.StatusOK {
		t.Fatalf("POST /v1/links = %d %s", status, raw)
	}
	nonce := central.lastAppleNonce()
	if nonce != linkwire.AppleNonce(challenge.Challenge.Payload) {
		t.Fatal("Central didn't bind the Apple token to the challenge")
	}
	result, err := linkwire.DecodeLinkResult(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Link.VerifyWithKey(central.key) {
		t.Fatal("the device can't verify Central's link")
	}
	document, err := linkwire.DecodeLinkDocument(result.Link.Payload)
	if err != nil {
		t.Fatal(err)
	}
	state, err := manager.Install(ctx, principal, linkwire.LinkInstall{CentralKey: linkwire.PinnedKey{PublicKey: central.key.PublicKey, ServerKeyID: central.key.ID}, Link: result.Link, Origin: central.origin, SealedCredential: result.SealedCredential})
	if err != nil {
		t.Fatalf("install = %v", err)
	}
	if state.State != linkwire.StateOn || len(state.Features) != 1 || state.Features[0] != linkwire.FeaturePush {
		t.Fatalf("link state = %+v", state)
	}
	return document
}

func (central *e2eCentral) post(path string, body []byte) (int, []byte) {
	central.t.Helper()
	response, err := central.client.Post(central.origin+path, "application/json", bytes.NewReader(body))
	if err != nil {
		central.t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	return response.StatusCode, raw
}

// control calls one of the harness's /_e2e/ routes and decodes its JSON
// answer into result; it fails the test on any other status than want.
func (central *e2eCentral) control(ctx context.Context, method, path string, body []byte, want int, result any) {
	central.t.Helper()
	request, err := http.NewRequestWithContext(ctx, method, central.origin+path, bytes.NewReader(body))
	if err != nil {
		central.t.Fatal(err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := central.client.Do(request)
	if err != nil {
		central.t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	if response.StatusCode != want {
		central.t.Fatalf("%s %s = %d %s, want %d", method, path, response.StatusCode, raw, want)
	}
	if result != nil {
		if err := json.Unmarshal(raw, result); err != nil {
			central.t.Fatalf("%s %s: %v", method, path, err)
		}
	}
}

// setDown takes Central down (every route but the harness's answers 503)
// or brings it back.
func (central *e2eCentral) setDown(down bool) {
	central.t.Helper()
	body, _ := json.Marshal(struct {
		Down bool `json:"down"`
	}{down})
	central.control(context.Background(), http.MethodPost, "/_e2e/down", body, http.StatusNoContent, nil)
}

func linkIDText(id [16]byte) string { return identity.DeviceID(id).String() }

type e2eLinkState struct {
	Status           string   `json:"status"`
	ActiveRecipients []string `json:"activeRecipients"`
}

func (central *e2eCentral) link(ctx context.Context, linkID [16]byte) e2eLinkState {
	central.t.Helper()
	var state e2eLinkState
	central.control(ctx, http.MethodGet, "/_e2e/links/"+linkIDText(linkID), nil, http.StatusOK, &state)
	return state
}

func (central *e2eCentral) linkStatus(ctx context.Context, linkID [16]byte) string {
	central.t.Helper()
	return central.link(ctx, linkID).Status
}

// activeRecipients is Central's active recipient list of the link, as a set
// of devices.
func (central *e2eCentral) activeRecipients(ctx context.Context, linkID [16]byte) map[identity.DeviceID]bool {
	central.t.Helper()
	result := map[identity.DeviceID]bool{}
	for _, device := range central.link(ctx, linkID).ActiveRecipients {
		parsed, err := identity.ParseDeviceID(device)
		if err != nil {
			central.t.Fatal(err)
		}
		result[parsed] = true
	}
	return result
}

// takePushes returns the pushes Central handed APNs since the last take.
func (central *e2eCentral) takePushes() []e2ePush {
	central.t.Helper()
	var taken struct {
		Pushes []struct {
			Token    []byte `json:"token"`
			Envelope []byte `json:"envelope"`
		} `json:"pushes"`
	}
	central.control(context.Background(), http.MethodPost, "/_e2e/apns/take", nil, http.StatusOK, &taken)
	result := make([]e2ePush, 0, len(taken.Pushes))
	for _, push := range taken.Pushes {
		result = append(result, e2ePush{token: push.Token, envelope: push.Envelope})
	}
	return result
}

// lastAppleNonce is the nonce Central handed Sign in with Apple last.
func (central *e2eCentral) lastAppleNonce() [32]byte {
	central.t.Helper()
	var last struct {
		Nonce []byte `json:"nonce"`
	}
	central.control(context.Background(), http.MethodGet, "/_e2e/apple/last-nonce", nil, http.StatusOK, &last)
	if len(last.Nonce) != 32 {
		central.t.Fatalf("Apple nonce of %d bytes", len(last.Nonce))
	}
	return [32]byte(last.Nonce)
}

// e2eNode is the Node's side: its link manager and a producer in link mode.
type e2eNode struct {
	t         *testing.T
	pool      *pgxpool.Pool
	resources nodeResources
	state     enrollment.InstallationState
	w         *pushTestAccount
	store     *centrallink.PostgresStore
	client    *centrallink.Client
	manager   *centrallink.Manager
	http      *http.Client
}

func newE2ENode(t *testing.T, ctx context.Context, central *e2eCentral) *e2eNode {
	t.Helper()
	cfg, pool := preparedStartupNode(t)
	t.Cleanup(pool.Close)
	resources, err := initializeNode(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resources.Close() })
	installation, _ := enrollment.NewPostgresInstallationStateStore(resources.secretStore)
	state, err := installation.LoadOrInitialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w := seedPushAccount(t, ctx, resources, state.Identity)
	if _, err := pool.Exec(ctx, `INSERT INTO node_accounts(id) VALUES($1) ON CONFLICT DO NOTHING`, w.accountID.String()); err != nil {
		t.Fatal(err)
	}
	keys := nodeKeys(state.Identity)
	client, err := centrallink.NewClient(central.client, keys.Sign, cryptorand.Reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := centrallink.NewPostgresStore(resources.secretStore, w.accountID, state.Identity.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	config := centrallink.Config{Account: w.accountID, Keys: keys, Store: store, Trust: w.store, Repo: resources.repository, Sync: resources.secretStore, Client: client}
	manager, err := centrallink.NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	return &e2eNode{t: t, pool: pool, resources: resources, state: state, w: w, store: store, client: client, manager: manager, http: central.client}
}

// purgeHook runs the erase's link delete as the Node runs it right before
// the purge.
func (node *e2eNode) purgeHook(ctx context.Context) []byte {
	previous := centralLinkHTTPClient
	centralLinkHTTPClient = func() *http.Client { return node.http }
	defer func() { centralLinkHTTPClient = previous }()
	state := node.state
	state.Active = &enrollment.ActiveState{AccountID: node.w.accountID, NodeID: node.state.Identity.NodeID}
	return deleteCentralLinkBeforePurge(ctx, node.resources.secretStore, staticInstallation{state: state})
}

type staticInstallation struct{ state enrollment.InstallationState }

func (installation staticInstallation) Load(context.Context) (enrollment.InstallationState, error) {
	return installation.state, nil
}

func (node *e2eNode) principal(device pushTestDevice) sessionauth.Principal {
	return sessionauth.Principal{AccountID: node.w.accountID, NodeID: node.state.Identity.NodeID, ClientID: device.id, TrustEpoch: node.w.head.Epoch, PersonID: node.w.person, Role: account.RoleAdmin}
}

func checkpointOf(state account.TrustStateV2) trust.TrustCheckpoint {
	return trust.CheckpointOfV2(state)
}

func (node *e2eNode) pushToken(device pushTestDevice, head account.TrustStateV2) linkwire.PushToken {
	return linkwire.PushToken{AgreementPublicKey: elliptic.Marshal(elliptic.P256(), device.agreement.X, device.agreement.Y), Transport: linkwire.TransportAPNs, Token: deviceAPNsToken(device), Environment: "production", Topic: e2eAudience, TrustHead: checkpointOf(head)}
}

func deviceAPNsToken(device pushTestDevice) []byte {
	return []byte("apns-" + device.id.String())
}

// publish is one new-mail publication through the producer in link mode,
// with the link's recipients and relay, the Node's real routes
// and Central's real relay. The outbox and content are the push tests'.
func (node *e2eNode) publish(ctx context.Context, revision uint64, outbox *pushTestOutbox) error {
	node.t.Helper()
	record, _, found, err := node.store.Load(ctx)
	if err != nil || !found {
		node.t.Fatalf("link record = %t %v", found, err)
	}
	relay, err := nodeNotification.NewLinkHTTPRelay(record.Origin, centrallink.RelayAuthorizer{Store: node.store, Client: node.client}, node.http)
	if err != nil {
		node.t.Fatal(err)
	}
	producer, err := nodeNotification.NewProducer(nodeNotification.ProducerDependencies{
		Recipients: centrallink.Recipients{Source: node.resources.repository, Trust: node.w.store, Account: node.w.accountID},
		Content:    pushTestContent{},
		Signer:     nodeNotification.NewP256Signer(node.state.Identity.NodeID, scalarKey(node.state.Identity.SigningScalar)),
		Outbox:     outbox,
		Relay:      relay,
	})
	if err != nil {
		node.t.Fatal(err)
	}
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{1}, 32))
	return producer.Publish(ctx, mail.CommittedProjection{Account: node.w.accountID, Revision: revision, Changes: []mail.ProjectionChange{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, Kind: mail.ProjectionUpsert, MessageID: mail.MessageID(fmt.Sprintf("message-%d", revision)), ThreadID: "thread-1"}}})
}

// opened checks each push opens with its device's key and carries the head
// that device registered with; it returns the devices that got one.
func (node *e2eNode) opened(pushes []e2ePush, devices map[identity.DeviceID]pushTestDevice, heads map[identity.DeviceID]account.TrustStateV2, tokens map[identity.DeviceID][]byte) map[identity.DeviceID]int {
	node.t.Helper()
	nodePublic := scalarKey(node.state.Identity.SigningScalar).PublicKey
	result := map[identity.DeviceID]int{}
	for _, push := range pushes {
		header, err := nodeNotification.ParseOpaqueHeader(push.envelope)
		if err != nil {
			node.t.Fatal(err)
		}
		device, ok := devices[header.RecipientDeviceID]
		if !ok {
			node.t.Fatalf("push for an unexpected device %s", header.RecipientDeviceID)
		}
		value, err := nodeNotification.OpenEnvelope(push.envelope, device.agreement, nodePublic, time.Now())
		if err != nil {
			node.t.Fatalf("%s can't open its push: %v", device.id, err)
		}
		want := heads[device.id]
		if value.Header.TrustHead != account.TrustCommitV2Digest(want) || value.Header.TrustRevision != want.Revision || value.Header.TrustEpoch != want.Epoch {
			node.t.Fatalf("%s's push carries another head than it registered", device.id)
		}
		if !bytes.Equal(push.token, tokens[device.id]) {
			node.t.Fatalf("%s's push went to APNs route %q, want %q", device.id, push.token, tokens[device.id])
		}
		result[device.id]++
	}
	return result
}

func waitFor(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func shortenLinkLoop(t *testing.T) {
	interval := centrallink.LoopInterval
	centrallink.LoopInterval = 25 * time.Millisecond
	t.Cleanup(func() { centrallink.LoopInterval = interval })
}

// A Node account turns notifications on and gets push end to end through
// Central's real relay; a device that joined on the Node gets push, a
// removed device stops getting it (the Node drops its route and Central's
// list loses it), Central being down only holds push back, and Turn Off
// ends it.
func TestLiveCentralLinkEndToEnd(t *testing.T) {
	ctx := context.Background()
	shortenLinkLoop(t)
	central := startE2ECentral(t, e2eCentralOptions{})
	node := newE2ENode(t, ctx, central)
	w := node.w

	document := central.turnOn(ctx, node.manager, node.principal(w.a), "owner")
	if central.linkStatus(ctx, document.LinkID) != "active" {
		t.Fatal("no active link at Central")
	}
	for _, device := range []pushTestDevice{w.a, w.b} {
		state, err := node.manager.PutPushToken(ctx, node.principal(device), node.pushToken(device, w.head))
		if err != nil || state != linkwire.PushTokenRegistered {
			t.Fatalf("push token of %s = %q %v", device.id, state, err)
		}
	}
	if recipients := central.activeRecipients(ctx, document.LinkID); len(recipients) != 2 || !recipients[w.a.id] || !recipients[w.b.id] {
		t.Fatalf("Central's recipients = %v", recipients)
	}
	devices := map[identity.DeviceID]pushTestDevice{w.a.id: w.a, w.b.id: w.b, w.d.id: w.d}
	tokens := map[identity.DeviceID][]byte{w.a.id: deviceAPNsToken(w.a), w.b.id: deviceAPNsToken(w.b), w.d.id: deviceAPNsToken(w.d)}
	genesis := w.head
	heads := map[identity.DeviceID]account.TrustStateV2{w.a.id: genesis, w.b.id: genesis}
	if err := node.publish(ctx, 1, &pushTestOutbox{}); err != nil {
		t.Fatalf("publish = %v", err)
	}
	if got := node.opened(central.takePushes(), devices, heads, tokens); got[w.a.id] != 1 || got[w.b.id] != 1 || len(got) != 2 {
		t.Fatalf("pushes = %v", got)
	}

	// The Node admits D and removes B. The removal drops B's route on the
	// Node at once, and the manager's loop syncs Central's list without it.
	w.joinAndRemove(ctx)
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { node.manager.Run(runCtx); close(done) }()
	waitFor(t, "Central to drop the removed device", func() bool {
		recipients := central.activeRecipients(ctx, document.LinkID)
		_, kept := recipients[w.b.id]
		return !kept && len(recipients) == 1
	})
	stop()
	<-done
	state, err := node.manager.PutPushToken(ctx, node.principal(w.d), node.pushToken(w.d, w.head))
	if err != nil || state != linkwire.PushTokenRegistered {
		t.Fatalf("push token of the joined device = %q %v", state, err)
	}
	// B, removed, can't register again.
	if _, err := node.manager.PutPushToken(ctx, node.principal(w.b), node.pushToken(w.b, genesis)); err == nil {
		t.Fatal("the removed device registered a push token")
	}
	heads[w.d.id] = w.head
	if err := node.publish(ctx, 2, &pushTestOutbox{}); err != nil {
		t.Fatalf("publish = %v", err)
	}
	if got := node.opened(central.takePushes(), devices, heads, tokens); got[w.a.id] != 1 || got[w.d.id] != 1 || got[w.b.id] != 0 {
		t.Fatalf("pushes after the join and the removal = %v", got)
	}

	// Central down: push holds back as retryable; the Node's own routes and
	// trust are untouched; push resumes once Central is back.
	central.setDown(true)
	held := &pushTestOutbox{}
	if err := node.publish(ctx, 3, held); !errors.Is(err, nodeNotification.ErrRetryable) {
		t.Fatalf("publish with Central down = %v, want retryable", err)
	}
	if state, err := node.manager.PutPushToken(ctx, node.principal(w.a), node.pushToken(w.a, genesis)); err != nil || state != linkwire.PushTokenRegistered && state != linkwire.PushTokenWaiting {
		t.Fatalf("push token with Central down = %q %v", state, err)
	}
	if head, err := w.store.Load(ctx); err != nil || head.Checkpoint != checkpointOf(w.head) {
		t.Fatalf("trust head with Central down = %v", err)
	}
	if linkState, err := node.manager.State(ctx); err != nil || linkState.State != linkwire.StateOn {
		t.Fatalf("link state with Central down = %+v %v", linkState, err)
	}
	if len(central.takePushes()) != 0 {
		t.Fatal("a push went out while Central was down")
	}
	central.setDown(false)
	if err := node.publish(ctx, 3, held); err != nil {
		t.Fatalf("publish after Central came back = %v", err)
	}
	if got := node.opened(central.takePushes(), devices, heads, tokens); got[w.a.id] != 1 || got[w.d.id] != 1 {
		t.Fatalf("pushes after Central came back = %v", got)
	}

	// Turn Off: the link goes at Central and the link path declines.
	if linkState, err := node.manager.TurnOff(ctx); err != nil || linkState.State != linkwire.StateOff {
		t.Fatalf("turn off = %+v %v", linkState, err)
	}
	if central.linkStatus(ctx, document.LinkID) != "deleted" {
		t.Fatal("Turn Off left the link at Central")
	}
	publisher := &nodeNotificationPublisher{repository: node.resources.repository, secretStore: node.resources.secretStore, linkHTTP: node.http}
	activeState := enrollment.InstallationState{Identity: node.state.Identity, Active: &enrollment.ActiveState{AccountID: w.accountID, NodeID: node.state.Identity.NodeID, ActivationVersion: enrollment.ActivationVersionNodeAccount}}
	signer := func() (nodeNotification.NodeSigner, error) {
		return nodeNotification.NewP256Signer(node.state.Identity.NodeID, scalarKey(node.state.Identity.SigningScalar)), nil
	}
	if _, _, linked, err := publisher.linkedProducerFor(ctx, w.accountID, activeState, signer); linked || err != nil {
		t.Fatalf("linked after Turn Off = %t %v", linked, err)
	}
	if len(central.takePushes()) != 0 {
		t.Fatal("unexpected push after Turn Off")
	}
}

// Erase deletes the link at Central; when Central is down the Node's signed
// deletion order, carried by the device that asked, deletes it later.
func TestLiveCentralLinkEraseDeletesTheLink(t *testing.T) {
	ctx := context.Background()
	central := startE2ECentral(t, e2eCentralOptions{})
	node := newE2ENode(t, ctx, central)
	w := node.w

	first := central.turnOn(ctx, node.manager, node.principal(w.a), "owner")
	if order := node.purgeHook(ctx); order != nil {
		t.Fatal("the erase hook returned an order although Central took the delete")
	}
	if !centralLinkGate(node.resources.secretStore).Closed() {
		t.Fatal("the erase hook left the process's link managers unfenced")
	}
	if central.linkStatus(ctx, first.LinkID) != "deleted" {
		t.Fatal("erase left the link at Central")
	}

	// Again, with Central down while the Node erases: the member device
	// fetched its own order first; the operator's command gets one too.
	second := central.turnOn(ctx, node.manager, node.principal(w.a), "owner")
	if second.LinkID == first.LinkID {
		t.Fatal("a deleted link came back")
	}
	order, err := node.manager.DeletionOrder(ctx, node.principal(w.a))
	if err != nil || order.Origin != central.origin {
		t.Fatalf("deletion order = %+v %v", order, err)
	}
	central.setDown(true)
	operatorOrder := node.purgeHook(ctx)
	central.setDown(false)
	if central.linkStatus(ctx, second.LinkID) != "active" {
		t.Fatal("the link went although Central was down")
	}
	if instruction := centralLinkDeletionInstruction(operatorOrder); !strings.Contains(instruction, central.origin+"/v1/links/delete") {
		t.Fatalf("operator instruction = %q", instruction)
	}
	operatorResult, err := linkwire.DecodeDeletionOrderResult(operatorOrder)
	if err != nil {
		t.Fatal(err)
	}
	body, err := linkwire.EncodeLinkDeleteRequest(operatorResult.Order)
	if err != nil {
		t.Fatal(err)
	}
	if status, raw := central.post("/v1/links/delete", body); status != http.StatusOK {
		t.Fatalf("deletion order = %d %s", status, raw)
	}
	if central.linkStatus(ctx, second.LinkID) != "deleted" {
		t.Fatal("the deletion order didn't delete the link")
	}
	if status, _ := central.post("/v1/links/delete", body); status != http.StatusNotFound {
		t.Fatalf("deletion order again = %d, want 404", status)
	}
}

// A Central without the link routes (an older one): the Node makes no link
// record, a device's Turn On is refused cleanly, and no push goes.
func TestLiveCentralLinkAgainstAnOlderCentral(t *testing.T) {
	ctx := context.Background()
	shortenLinkLoop(t)
	central := startE2ECentral(t, e2eCentralOptions{NoLinks: true})
	node := newE2ENode(t, ctx, central)
	w := node.w

	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { node.manager.Run(runCtx); close(done) }()
	time.Sleep(300 * time.Millisecond)
	stop()
	<-done
	if _, _, found, err := node.store.Load(ctx); found || err != nil {
		t.Fatalf("an older Central made a link record: %t %v", found, err)
	}
	challenge, err := node.manager.Challenge(ctx, node.principal(w.a))
	if err != nil {
		t.Fatalf("challenge = %v", err)
	}
	body, _ := linkwire.LinkRequest{AppleIdentityToken: "good:owner", Challenge: challenge.Challenge}.Encode()
	if status, _ := central.post("/v1/links", body); status != http.StatusNotFound {
		t.Fatalf("POST /v1/links at an older Central = %d, want 404", status)
	}
	// Push tokens still register (waiting), and the link path declines.
	if state, err := node.manager.PutPushToken(ctx, node.principal(w.a), node.pushToken(w.a, w.head)); err != nil || state != linkwire.PushTokenWaiting {
		t.Fatalf("push token without a link = %q %v", state, err)
	}
	publisher := &nodeNotificationPublisher{repository: node.resources.repository, secretStore: node.resources.secretStore, linkHTTP: node.http}
	activeState := enrollment.InstallationState{Identity: node.state.Identity, Active: &enrollment.ActiveState{AccountID: w.accountID, NodeID: node.state.Identity.NodeID, ActivationVersion: enrollment.ActivationVersionNodeAccount}}
	signer := func() (nodeNotification.NodeSigner, error) {
		return nodeNotification.NewP256Signer(node.state.Identity.NodeID, scalarKey(node.state.Identity.SigningScalar)), nil
	}
	if _, _, linked, err := publisher.linkedProducerFor(ctx, w.accountID, activeState, signer); linked || err != nil {
		t.Fatalf("linked against an older Central = %t %v", linked, err)
	}
}
