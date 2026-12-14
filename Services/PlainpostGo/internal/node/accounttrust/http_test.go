package accounttrust

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// localNode is the HTTP surface of a Node-rooted account: the local
// authorizer behind the session middleware, the trust routes, and the
// unauthenticated join routes.
type localNode struct {
	w       *localWorld
	handler http.Handler
	join    http.Handler
	served  []identity.DeviceID
}

func (w *localWorld) startHTTP() *localNode {
	w.t.Helper()
	authorizer, err := NewAuthorizer(AuthorizerConfig{Store: w.store, Account: w.accountID, NodeID: w.node.NodeID, Audience: w.audience, NodeSigningPublic: w.node.SigningPublic(), NodeAgreementPublic: w.node.AgreementPublic()})
	if err != nil {
		w.t.Fatal(err)
	}
	verifier, err := sessionauth.NewLocalVerifier(sessionauth.LocalVerifierConfig{AccountID: w.accountID, NodeID: w.node.NodeID, Audience: w.audience, Clock: w.clock.Now, Authority: authorizer})
	if err != nil {
		w.t.Fatal(err)
	}
	running := &localNode{w: w, join: NewJoinHTTPHandler(w.authority)}
	trustRoutes := NewHTTPHandler(w.authority)
	application := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if IsTrustRoute(request.URL.Path) {
			trustRoutes.ServeHTTP(writer, request)
			return
		}
		principal, _ := sessionauth.PrincipalFromContext(request.Context())
		running.served = append(running.served, principal.ClientID)
		writer.WriteHeader(http.StatusOK)
	})
	running.handler = sessionauth.MiddlewareWithRemoval(verifier, sessionauth.NewSequenceWindow(), RemovalResponder(w.authority))(application)
	return running
}

func (running *localNode) do(client trusttest.Device, sequence uint64, method, path string, body []byte) *httptest.ResponseRecorder {
	running.w.t.Helper()
	return running.doIssued(client, sequence, method, path, body, running.w.clock.Now().Truncate(time.Second))
}

func (running *localNode) doIssued(client trusttest.Device, sequence uint64, method, path string, body []byte, issuedAt time.Time) *httptest.ResponseRecorder {
	w := running.w
	w.t.Helper()
	epoch, _ := identity.NewTrustEpoch(1)
	signed := nodesession.SignedRequestV1{AccountID: w.accountID, ClientID: client.ID, NodeID: w.node.NodeID, TrustEpoch: epoch, Audience: w.audience, Sequence: sequence, Method: method, Path: path, BodySHA256: sha256.Sum256(body), IssuedAt: issuedAt}
	signed.Signature = trusttest.Sign(client.Signing, nodesession.RequestTranscript(signed))
	header, err := sessionauth.EncodeSignedRequestHeader(signed)
	if err != nil {
		w.t.Fatal(err)
	}
	request := httptest.NewRequest(method, "https://node.example"+path, bytes.NewReader(body))
	request.Header.Set(sessionauth.SignedRequestHeader, header)
	if len(body) > 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	running.handler.ServeHTTP(response, request)
	return response
}

func decodeSigned(t *testing.T, raw []byte, signing []byte) (string, map[string]json.RawMessage) {
	t.Helper()
	var document struct {
		Kind      string `json:"kind"`
		Payload   string `json:"payload"`
		Signature string `json:"signature"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("signed document %s: %v", raw, err)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(document.Payload)
	signature, _ := base64.RawURLEncoding.DecodeString(document.Signature)
	if !account.VerifyProtocolSignature(account.OperationNodeDocumentVerify, account.RoleDeviceSigning, signing, trust.NodeDocumentTranscript(document.Kind, payload), signature) {
		t.Fatalf("%s signature does not verify", document.Kind)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatal(err)
	}
	return document.Kind, fields
}

func TestTrustRoutesJoinADeviceEndToEnd(t *testing.T) {
	w := newLocalWorld(t, false)
	w.seedGenesis()
	running := w.startHTTP()

	// A registers a join code.
	code := w.offer(w.a, 10*time.Minute)
	registration, _ := json.Marshal(map[string]any{"kind": "node.join-offer-registration.v1", "offer": json.RawMessage(code.wire), "macKey": base64.RawURLEncoding.EncodeToString(code.macKey[:])})
	if response := running.do(w.a, 1, http.MethodPost, "/v1/trust/join-offers", registration); response.Code != http.StatusOK {
		t.Fatalf("register offer = %d %s", response.Code, response.Body)
	}

	// B joins without a session.
	requestWire, mac := w.request(w.b, code, "MacBook Pro")
	submission, _ := json.Marshal(map[string]any{"kind": "node.join-request-submission.v1", "request": json.RawMessage(requestWire), "mac": base64.RawURLEncoding.EncodeToString(mac[:])})
	joinRequest := httptest.NewRequest(http.MethodPost, "https://node.example/v1/join/requests", bytes.NewReader(submission))
	joinRequest.Header.Set("Content-Type", "application/json")
	joinResponse := httptest.NewRecorder()
	running.join.ServeHTTP(joinResponse, joinRequest)
	if joinResponse.Code != http.StatusOK {
		t.Fatalf("join request = %d %s", joinResponse.Code, joinResponse.Body)
	}
	if kind, _ := decodeSigned(t, joinResponse.Body.Bytes(), w.node.SigningPublic()); kind != "node.join-receipt.v2" {
		t.Fatalf("receipt kind = %s", kind)
	}
	// A bad MAC is refused.
	badMAC := mac
	badMAC[1] ^= 1
	badSubmission, _ := json.Marshal(map[string]any{"kind": "node.join-request-submission.v1", "request": json.RawMessage(requestWire), "mac": base64.RawURLEncoding.EncodeToString(badMAC[:])})
	badRequest := httptest.NewRequest(http.MethodPost, "https://node.example/v1/join/requests", bytes.NewReader(badSubmission))
	badRequest.Header.Set("Content-Type", "application/json")
	badResponse := httptest.NewRecorder()
	running.join.ServeHTTP(badResponse, badRequest)
	if badResponse.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad MAC = %d", badResponse.Code)
	}

	// A long-polls its offer and sees the request.
	status := running.do(w.a, 2, http.MethodGet, "/v1/trust/join-offers/"+code.offer.OfferID.String()+"?waitMilliseconds=10", nil)
	var state struct {
		Kind       string          `json:"kind"`
		State      string          `json:"state"`
		Pending    json.RawMessage `json:"pending"`
		Request    json.RawMessage `json:"request"`
		RequestMAC string          `json:"requestMAC"`
	}
	if status.Code != http.StatusOK || json.Unmarshal(status.Body.Bytes(), &state) != nil || state.State != OfferRequested {
		t.Fatalf("offer status = %d %s", status.Code, status.Body)
	}
	// The approver re-checks the MAC with its own key.
	request, err := trust.DecodeNodeJoinRequest(state.Request)
	if err != nil || base64.RawURLEncoding.EncodeToString(func() []byte { m := trust.NodeJoinRequestMAC(code.macKey, request); return m[:] }()) != state.RequestMAC {
		t.Fatalf("approver MAC check = %v", err)
	}
	pending, err := trust.DecodeNodeJoinPending(state.Pending)
	if err != nil || state.Kind != "node.join-offer-state.v2" {
		t.Fatalf("pending = %v, kind %s", err, state.Kind)
	}

	// A approves with a commit.
	head, previous := w.head()
	admission := w.joinAdmission(previous, w.a, w.b, code, PendingJoin{Request: request, Pending: pending})
	commitBody := trusttest.CommitRequest(head.Checkpoint, w.wire(admission))
	if response := running.do(w.a, 3, http.MethodPost, "/v1/trust/commits", commitBody); response.Code != http.StatusOK {
		t.Fatalf("commit = %d %s", response.Code, response.Body)
	}
	// A stale parent is 409 with the head.
	stale := running.do(w.a, 4, http.MethodPost, "/v1/trust/commits", commitBody)
	if stale.Code != http.StatusOK {
		t.Fatalf("replayed commit = %d %s", stale.Code, stale.Body)
	}

	// B polls its join and is admitted, then is served with its own key.
	issued := w.clock.Now().Truncate(time.Second)
	proof := trusttest.Sign(w.b.Signing, trust.NodeJoinStatusTranscript(code.offer.OfferID, w.b.ID, issued))
	poll := httptest.NewRequest(http.MethodGet, "https://node.example/v1/join/requests/"+code.offer.OfferID.String(), nil)
	poll.Header.Set(JoinProofHeader, w.b.ID.String()+" "+issued.Format(time.RFC3339)+" "+base64.RawURLEncoding.EncodeToString(proof))
	pollResponse := httptest.NewRecorder()
	running.join.ServeHTTP(pollResponse, poll)
	_, fields := decodeSigned(t, pollResponse.Body.Bytes(), w.node.SigningPublic())
	if pollResponse.Code != http.StatusOK || string(fields["state"]) != `"admitted"` {
		t.Fatalf("join status = %d %s", pollResponse.Code, fields["state"])
	}
	if response := running.do(w.b, 1, http.MethodGet, "/v1/trust/chain?after=genesis", nil); response.Code != http.StatusOK {
		t.Fatalf("B chain = %d %s", response.Code, response.Body)
	} else {
		kind, page := decodeSigned(t, response.Body.Bytes(), w.node.SigningPublic())
		var entries []json.RawMessage
		_ = json.Unmarshal(page["entries"], &entries)
		var labels map[string]string
		_ = json.Unmarshal(page["labels"], &labels)
		if kind != ChainPageKind || len(entries) != 2 || labels[w.b.ID.String()] != "MacBook Pro" {
			t.Fatalf("chain page = %s, %d entries, labels %v", kind, len(entries), labels)
		}
	}
	commits, _ := w.store.Commits(t.Context())
	afterPath := "/v1/trust/chain?afterEpoch=1&afterRevision=1&afterCommitDigest=" + base64.RawURLEncoding.EncodeToString(commits[0].Checkpoint.CommitDigest[:])
	if response := running.do(w.b, 2, http.MethodGet, afterPath, nil); response.Code != http.StatusOK {
		t.Fatalf("chain after = %d %s", response.Code, response.Body)
	}
	if response := running.do(w.b, 3, http.MethodGet, "/v1/node/descriptor", nil); response.Code != http.StatusOK {
		t.Fatalf("descriptor = %d", response.Code)
	} else if kind, fields := decodeSigned(t, response.Body.Bytes(), w.node.SigningPublic()); kind != "node.descriptor.v1" || !strings.Contains(string(fields["endpoints"]), w.origin) {
		t.Fatalf("descriptor = %s %s", kind, fields["endpoints"])
	}
}

func TestRemovedDeviceGetsForbiddenWithTheChainAndAnImpostorIsRejected(t *testing.T) {
	w := newLocalWorld(t, false)
	w.seedGenesis()
	w.join(w.a, w.b, "Mac")
	running := w.startHTTP()
	if response := running.do(w.b, 1, http.MethodPost, "/v1/probe", []byte(`{}`)); response.Code != http.StatusOK {
		t.Fatalf("B before removal = %d", response.Code)
	}

	head, previous := w.head()
	removal := trust.HistoryEntryV2{State: trusttest.Next(previous, w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.b.ID}})}
	body := trusttest.CommitRequest(head.Checkpoint, w.wire(removal))
	if response := running.do(w.a, 1, http.MethodPost, "/v1/trust/commits", body); response.Code != http.StatusOK {
		t.Fatalf("removal = %d %s", response.Code, response.Body)
	}
	// A stale parent now is 409 with the head.
	if response := running.do(w.a, 2, http.MethodPost, "/v1/trust/commits", mustReplaceParent(t, body, head.Checkpoint, w.wire(trust.HistoryEntryV2{State: trusttest.Next(previous, w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.b.ID}})}))); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), ProblemStaleParent) {
		t.Fatalf("stale parent = %d %s", response.Code, response.Body)
	}

	response := running.do(w.b, 2, http.MethodPost, "/v1/probe", []byte(`{}`))
	var problem struct {
		Code string          `json:"code"`
		Page json.RawMessage `json:"page"`
	}
	if response.Code != http.StatusForbidden || json.Unmarshal(response.Body.Bytes(), &problem) != nil || problem.Code != ProblemDeviceRemoved {
		t.Fatalf("removed device = %d %s", response.Code, response.Body)
	}
	_, page := decodeSigned(t, problem.Page, w.node.SigningPublic())
	var entries []json.RawMessage
	_ = json.Unmarshal(page["entries"], &entries)
	if len(entries) != 1 {
		t.Fatalf("removed page entries = %d", len(entries))
	}
	entry, err := trust.DecodeHistoryEntryV2(entries[0])
	if err != nil || entry.State.Transition.Kind != account.TransitionV2Revocation || entry.State.Transition.TargetDeviceIDs[0] != w.b.ID {
		t.Fatalf("removed page entry = %+v, %v", entry.State.Transition, err)
	}
	// From genesis, through the chain route, the removed device gets the
	// page it asked for.
	if response := running.do(w.b, 3, http.MethodGet, "/v1/trust/chain?after=genesis", nil); response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), ProblemDeviceRemoved) {
		t.Fatalf("removed chain = %d", response.Code)
	}
	// Another key under B's ID is a plain rejection.
	impostor := w.b
	impostor.Signing = trusttest.NewKey()
	if response := running.do(impostor, 4, http.MethodPost, "/v1/probe", []byte(`{}`)); response.Code != http.StatusUnauthorized {
		t.Fatalf("impostor = %d", response.Code)
	}
	if response := running.do(w.a, 3, http.MethodPost, "/v1/probe", []byte(`{}`)); response.Code != http.StatusOK {
		t.Fatalf("A after removal = %d", response.Code)
	}
	// Erase from a device is an ordinary member request: the removed device
	// and a device that never joined can't reach it.
	if response := running.do(w.b, 5, http.MethodPost, "/v1/operations/erase", []byte(`{}`)); response.Code != http.StatusForbidden {
		t.Fatalf("removed device erase = %d", response.Code)
	}
	if response := running.do(w.d, 1, http.MethodPost, "/v1/operations/erase", []byte(`{}`)); response.Code != http.StatusUnauthorized {
		t.Fatalf("stranger erase = %d", response.Code)
	}
	if response := running.do(w.a, 4, http.MethodPost, "/v1/operations/erase", []byte(`{}`)); response.Code != http.StatusOK {
		t.Fatalf("member erase reaches the application = %d", response.Code)
	}
	reachedB := 0
	for _, served := range running.served {
		if served == w.b.ID {
			reachedB++
		}
	}
	if reachedB != 1 {
		t.Fatalf("B reached the application %d times, want once (before removal)", reachedB)
	}
}

func mustReplaceParent(t *testing.T, _ []byte, parent trust.TrustCheckpoint, entry []byte) []byte {
	t.Helper()
	parent.Revision--
	return trusttest.CommitRequest(parent, entry)
}

// largeMembers adds n devices of their own people to the head, written to
// the store directly: a chain past the v1 runtime's 128 KiB head and 256 KiB
// request bounds.
func (w *localWorld) largeMembers(store Store, n int) {
	w.t.Helper()
	devices := make([]trusttest.Device, 0, n)
	for index := 0; index < n; index++ {
		devices = append(devices, trusttest.NewDevice(trusttest.NewPerson(), "android", account.RoleMember))
	}
	head := mustHead(w.t, store)
	previous, err := ParseHeadState(head.CommitWire)
	if err != nil {
		w.t.Fatal(err)
	}
	w.writeNext(store, trust.HistoryEntryV2{State: trusttest.Next(previous, w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: devices})})
}

// TestALargeChainTravelsTheTrustRoutes: with about 480 members a state is
// past 256 KiB; the Node takes its commit, serves its head and pages its
// chain within the page bounds.
func TestALargeChainTravelsTheTrustRoutes(t *testing.T) {
	w := newLocalWorld(t, false)
	w.seedGenesis()
	w.largeMembers(w.store, 480)
	head, previous := w.head()
	if len(head.CommitWire) <= 256<<10 {
		t.Fatalf("head state is only %d bytes", len(head.CommitWire))
	}
	running := w.startHTTP()
	ctx := context.Background()
	code := w.offer(w.a, 10*time.Minute)
	if _, err := w.authority.RegisterOffer(ctx, w.principal(w.a), code.wire, code.macKey); err != nil {
		t.Fatal(err)
	}
	requestWire, mac := w.request(w.b, code, "iPhone")
	if _, err := w.authority.SubmitJoin(ctx, requestWire, mac); err != nil {
		t.Fatal(err)
	}
	pending, _, _ := w.store.Pending(ctx, code.offer.OfferID)
	body := trusttest.CommitRequest(head.Checkpoint, w.wire(w.joinAdmission(previous, w.a, w.b, code, pending)))
	if len(body) <= 256<<10 {
		t.Fatalf("commit request is only %d bytes", len(body))
	}
	if response := running.do(w.a, 1, http.MethodPost, "/v1/trust/commits", body); response.Code != http.StatusOK {
		t.Fatalf("large commit = %d %s", response.Code, response.Body)
	}
	if response := running.do(w.b, 1, http.MethodGet, "/v1/trust/chain?after=genesis", nil); response.Code != http.StatusOK || response.Body.Len() > 8<<20 {
		t.Fatalf("chain = %d, %d bytes", response.Code, response.Body.Len())
	}
	if after, state := w.head(); after.Revision != head.Revision+1 || len(state.Members) != 483 {
		t.Fatalf("head after = %d, %d members", after.Revision, len(state.Members))
	}
}
