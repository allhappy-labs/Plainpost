package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/centrallink"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/eraseauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The main-package route test cannot name clientapi.errDraftNotFound, so this
// test-only error mirrors its errors.Is contract without widening production
// clientapi API solely for fixture setup.
type nodeClientHTTPDraftNotFound struct{}

func (nodeClientHTTPDraftNotFound) Error() string { return "draft state not found" }
func (nodeClientHTTPDraftNotFound) Is(target error) bool {
	return target != nil && target.Error() == "draft state not found"
}

func TestNodeClientHTTPMountForwardsDraftStateAndPreservesMissingAsNotFound(t *testing.T) {
	principal := nodeClientHTTPPrincipal(t)
	reads := &nodeClientAPIServiceStub{draftState: clientapi.DraftState{DraftID: "existing-draft", Revision: "4", State: "appended"}}
	normal, mutationGate := &nodeClientHTTPGate{}, &nodeClientHTTPGate{}
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: reads, Controls: reads, Mutation: reads, ClientAPIReady: normal.Ready, MutationReady: mutationGate.Ready})
	handler := newNodeClientHTTPHandler(nodeClientHTTPDependencies{
		Ready: (&nodeClientHTTPGate{}).Ready, AdmissionReady: (&nodeClientHTTPGate{}).Ready,
		API: api, Auth: &deferredClientAuth{verifier: &nodeClientHTTPVerifier{principal: principal}, sequences: sessionauth.NewSequenceWindow()},
	})

	existing := httptest.NewRecorder()
	handler.ServeHTTP(existing, nodeClientHTTPRequest(http.MethodGet, "/v1/drafts/existing-draft", nil, true))
	if existing.Code != http.StatusOK || reads.draftStateCalls != 1 {
		t.Fatalf("existing draft state = %d, calls=%d; want 200/one dispatch", existing.Code, reads.draftStateCalls)
	}
	state, err := clientapi.DecodeDraftStateV1(existing.Body.Bytes())
	if err != nil || state != reads.draftState {
		t.Fatalf("existing draft state = %#v, err=%v; want forwarded durable state", state, err)
	}

	reads.draftStateErr = nodeClientHTTPDraftNotFound{}
	missing := httptest.NewRecorder()
	handler.ServeHTTP(missing, nodeClientHTTPRequest(http.MethodGet, "/v1/drafts/fresh-draft", nil, true))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing fresh draft state = %d; want distinct 404, not 503", missing.Code)
	}
}

// The main-owned mount has three distinct gates. Its outer base gate must run
// before session authentication, while post-auth normal and mutation gates
// are deliberately separate during durable recovery.
func TestNodeClientHTTPMountDefersAPIUntilAuthenticatedAndSeparatesRecoveryAdmission(t *testing.T) {
	principal := nodeClientHTTPPrincipal(t)
	reads := &nodeClientAPIServiceStub{snapshot: clientapi.SnapshotPage{Messages: []clientapi.Message{}, Revision: "71"}}
	mutation := &nodeClientAPIServiceStub{mutation: clientapi.MutationResult{IdempotencyKey: "mutation-71", State: "pending"}}
	normal, mutationGate := &nodeClientHTTPGate{}, &nodeClientHTTPGate{}
	base, strict := &nodeClientHTTPGate{}, &nodeClientHTTPGate{}
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: reads, Controls: reads, Mutation: mutation, ClientAPIReady: normal.Ready, MutationReady: mutationGate.Ready})
	verifier := &nodeClientHTTPVerifier{principal: principal}
	handler := newNodeClientHTTPHandler(nodeClientHTTPDependencies{Ready: strict.Ready, AdmissionReady: base.Ready, API: api, Auth: &deferredClientAuth{verifier: verifier, sequences: sessionauth.NewSequenceWindow()}})

	snapshot := mustNodeClientSnapshot(t)
	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, nodeClientHTTPRequest(http.MethodPost, "/v1/snapshot", snapshot, false))
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated snapshot = %d, want 401", unauthenticated.Code)
	}
	if base.calls != 1 {
		t.Fatalf("outer base gate calls = %d, want one before authentication", base.calls)
	}
	if reads.snapshotCalls != 0 || normal.calls != 0 || mutationGate.calls != 0 {
		t.Fatalf("unauthenticated request reached post-auth API: snapshot=%d normal=%d mutation=%d", reads.snapshotCalls, normal.calls, mutationGate.calls)
	}

	authenticated := httptest.NewRecorder()
	handler.ServeHTTP(authenticated, nodeClientHTTPRequest(http.MethodPost, "/v1/snapshot", snapshot, true))
	if authenticated.Code != http.StatusOK || reads.snapshotCalls != 1 {
		t.Fatalf("authenticated snapshot = %d, calls=%d; want mounted 200/non-404", authenticated.Code, reads.snapshotCalls)
	}

	normal.err = errors.New("recovery remains blocked")
	blockedRead := httptest.NewRecorder()
	handler.ServeHTTP(blockedRead, nodeClientHTTPRequest(http.MethodPost, "/v1/snapshot", snapshot, true))
	if blockedRead.Code != http.StatusServiceUnavailable || reads.snapshotCalls != 1 {
		t.Fatalf("recovery-blocked normal read = %d, calls=%d; want 503/no dispatch", blockedRead.Code, reads.snapshotCalls)
	}
	blockedMutation := httptest.NewRecorder()
	handler.ServeHTTP(blockedMutation, nodeClientHTTPRequest(http.MethodPost, "/v1/mutations", mustNodeClientMutation(t, principal), true))
	if blockedMutation.Code != http.StatusOK || mutation.mutationCalls != 1 {
		t.Fatalf("recovery-blocked exact mutation = %d, calls=%d; want 200/dispatch", blockedMutation.Code, mutation.mutationCalls)
	}
}

// /readyz remains the strict runtime coherence probe. Once restore and
// session-auth construction have succeeded, its failure must not prevent the
// base gate from admitting an authenticated request to the cache-safe API.
func TestNodeClientHTTPMountBaseAdmissionDoesNotBorrowStrictReadiness(t *testing.T) {
	principal := nodeClientHTTPPrincipal(t)
	reads := &nodeClientAPIServiceStub{snapshot: clientapi.SnapshotPage{Messages: []clientapi.Message{}, Revision: "72"}}
	normal, mutationGate := &nodeClientHTTPGate{}, &nodeClientHTTPGate{}
	base := &nodeClientHTTPGate{}
	strict := &nodeClientHTTPGate{err: errors.New("provider baseline incomplete")}
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: reads, Controls: reads, Mutation: reads, ClientAPIReady: normal.Ready, MutationReady: mutationGate.Ready})
	handler := newNodeClientHTTPHandler(nodeClientHTTPDependencies{Ready: strict.Ready, AdmissionReady: base.Ready, API: api, Auth: &deferredClientAuth{verifier: &nodeClientHTTPVerifier{principal: principal}, sequences: sessionauth.NewSequenceWindow()}})

	ready := httptest.NewRecorder()
	handler.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusServiceUnavailable {
		t.Fatalf("strict readyz = %d, want 503", ready.Code)
	}
	snapshot := httptest.NewRecorder()
	handler.ServeHTTP(snapshot, nodeClientHTTPRequest(http.MethodPost, "/v1/snapshot", mustNodeClientSnapshot(t), true))
	if snapshot.Code != http.StatusOK || reads.snapshotCalls != 1 {
		t.Fatalf("base-admitted snapshot = %d, calls=%d; want 200 despite strict readiness", snapshot.Code, reads.snapshotCalls)
	}
}

// A fatal or exited runtime closes both post-auth gates. The outer base check
// may still be healthy, but neither route may dispatch against a dead owner
// generation or stale cached lifecycle.
func TestNodeClientHTTPMountRuntimeExitClosesNormalAndMutationGates(t *testing.T) {
	principal := nodeClientHTTPPrincipal(t)
	service := &nodeClientAPIServiceStub{snapshot: clientapi.SnapshotPage{Messages: []clientapi.Message{}, Revision: "73"}, mutation: clientapi.MutationResult{IdempotencyKey: "mutation-73", State: "pending"}}
	normal, mutationGate := &nodeClientHTTPGate{}, &nodeClientHTTPGate{}
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: service, Controls: service, Mutation: service, ClientAPIReady: normal.Ready, MutationReady: mutationGate.Ready})
	handler := newNodeClientHTTPHandler(nodeClientHTTPDependencies{Ready: (&nodeClientHTTPGate{}).Ready, AdmissionReady: (&nodeClientHTTPGate{}).Ready, API: api, Auth: &deferredClientAuth{verifier: &nodeClientHTTPVerifier{principal: principal}, sequences: sessionauth.NewSequenceWindow()}})

	normal.err = errors.New("runtime exited")
	mutationGate.err = errors.New("runtime exited")
	snapshot := httptest.NewRecorder()
	handler.ServeHTTP(snapshot, nodeClientHTTPRequest(http.MethodPost, "/v1/snapshot", mustNodeClientSnapshot(t), true))
	if snapshot.Code != http.StatusServiceUnavailable || service.snapshotCalls != 0 {
		t.Fatalf("snapshot after runtime exit = %d, calls=%d; want 503/no dispatch", snapshot.Code, service.snapshotCalls)
	}
	mutation := httptest.NewRecorder()
	handler.ServeHTTP(mutation, nodeClientHTTPRequest(http.MethodPost, "/v1/mutations", mustNodeClientMutation(t, principal), true))
	if mutation.Code != http.StatusServiceUnavailable || service.mutationCalls != 0 {
		t.Fatalf("mutation after runtime exit = %d, calls=%d; want 503/no dispatch", mutation.Code, service.mutationCalls)
	}
}

type nodeClientHTTPGate struct {
	err   error
	calls int
}

func (gate *nodeClientHTTPGate) Ready(context.Context) error {
	gate.calls++
	return gate.err
}

type nodeClientHTTPVerifier struct {
	principal sessionauth.Principal
	sequence  uint64
}

func (verifier *nodeClientHTTPVerifier) Verify(request *http.Request, body []byte) (sessionauth.Principal, uint64, [sha256.Size]byte, error) {
	if request.Header.Get("X-Test-Node-Auth") != "accepted" {
		return sessionauth.Principal{}, 0, [sha256.Size]byte{}, sessionauth.ErrRejected
	}
	verifier.sequence++
	return verifier.principal, verifier.sequence, sha256.Sum256(body), nil
}

func nodeClientHTTPRequest(method, path string, body []byte, authenticated bool) *http.Request {
	request := httptest.NewRequest(method, path, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	setConformanceHandshake(request.Header)
	if authenticated {
		request.Header.Set("X-Test-Node-Auth", "accepted")
	}
	// A client says who it is on every request (the version handshake).
	return handshaken(request)
}

func mustNodeClientSnapshot(t *testing.T) []byte {
	t.Helper()
	value, err := clientapi.EncodeSnapshotRequestV1(clientapi.SnapshotRequest{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func mustNodeClientMutation(t *testing.T, principal sessionauth.Principal) []byte {
	t.Helper()
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	read := true
	unsigned, err := clientapi.NewUnsignedOperationV2(clientapi.UnsignedOperation{Actor: activity.Human(), AccountID: principal.AccountID.String(), AuthorityEpoch: "1", ClientID: principal.ClientID.String(), IdempotencyKey: "node-http-mutation", IssuedAt: "2026-08-21T12:34:56Z", LogicalMailboxID: logical, NodeID: principal.NodeID.String(), TrustEpoch: "1", Variant: clientapi.OperationVariant{Kind: "set_read", MessageIDs: []string{"message-1"}, Read: &read}})
	if err != nil {
		t.Fatal(err)
	}
	operation, err := clientapi.NewSignedOperationV2(unsigned, bytes.Repeat([]byte{1}, 64))
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := clientapi.EncodeOperationV2(operation)
	if err != nil {
		t.Fatal(err)
	}
	request, err := clientapi.EncodeMutationRequestV1(clientapi.MutationRequest{CanonicalOperation: canonical})
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func nodeClientHTTPPrincipal(t *testing.T) sessionauth.Principal {
	t.Helper()
	account, err := identity.ParseAccountID("40000000-0000-4000-8000-000000000971")
	if err != nil {
		t.Fatal(err)
	}
	client, err := identity.ParseDeviceID("11111111-1111-4111-8111-111111111971")
	if err != nil {
		t.Fatal(err)
	}
	node, err := identity.ParseDeviceID("22222222-2222-4222-8222-222222222971")
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := identity.NewTrustEpoch(1)
	if err != nil {
		t.Fatal(err)
	}
	return sessionauth.Principal{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: epoch}
}

type nodeClientHTTPBootstrap struct{ calls int }

func (bootstrap *nodeClientHTTPBootstrap) PresentNode(context.Context, enrollment.BootstrapCredential) ([]byte, error) {
	bootstrap.calls++
	return nil, enrollment.ErrBootstrapUnavailable
}

func (bootstrap *nodeClientHTTPBootstrap) Genesis(context.Context, enrollment.BootstrapCredential, []byte) ([]byte, error) {
	bootstrap.calls++
	return nil, enrollment.ErrBootstrapUnavailable
}

// The version handshake stands in front of every route a client calls, not only the client API's (issue #22;
// team-foundations design §3.2: every request, signed or not, says who asks). A request without Plainpost-Client
// to a trust, link or erase route, or to a bootstrap, join or recovery route, is told to update and reaches no
// handler, whatever credential it carries; with the header the route is served as before. Every answer says the
// Node's level.
func TestEveryClientRouteAnswersTheVersionHandshake(t *testing.T) {
	principal := nodeClientHTTPPrincipal(t)
	// An admin device: the erase authorization route is admin-only (authz ActTenantErase).
	principal.Role = sessionauth.RoleAdmin
	reached := map[string]int{}
	route := func(name string) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			reached[name]++
			writer.WriteHeader(http.StatusTeapot)
		})
	}
	bootstrap := &nodeClientHTTPBootstrap{}
	reads := &nodeClientAPIServiceStub{}
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: reads, Controls: reads, Mutation: reads, ClientAPIReady: (&nodeClientHTTPGate{}).Ready, MutationReady: (&nodeClientHTTPGate{}).Ready})
	handler := newNodeClientHTTPHandler(nodeClientHTTPDependencies{
		Ready: (&nodeClientHTTPGate{}).Ready, AdmissionReady: (&nodeClientHTTPGate{}).Ready, API: api, NodeBootstrap: bootstrap,
		Auth: &deferredClientAuth{verifier: &nodeClientHTTPVerifier{principal: principal}, sequences: sessionauth.NewSequenceWindow(),
			trustRoutes: route("trust"), linkRoutes: route("link"), eraseRoutes: route("erase"), joinRoutes: route("join")},
	})
	credential := "Plainpost-Bootstrap-v1 " + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 16)) + "." + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	for _, tc := range []struct {
		name, method, path string
		authenticated      bool
		// reaches is the stub the route is served by; "" for the bootstrap routes, which answer 404 themselves.
		reaches string
	}{
		{"trust chain", http.MethodGet, "/v1/trust/chain", true, "trust"},
		{"trust commits", http.MethodPost, "/v1/trust/commits", true, "trust"},
		{"node descriptor", http.MethodGet, "/v1/node/descriptor", true, "trust"},
		{"central link", http.MethodPost, centrallink.LinkPath, true, "link"},
		{"erase authorization", http.MethodPost, eraseauth.Path, true, "erase"},
		{"join request", http.MethodPost, "/v1/join/requests", false, "join"},
		{"join status", http.MethodGet, "/v1/join/requests/offer-1", false, "join"},
		{"recovery chain", http.MethodPost, "/v1/recovery/chain", false, "join"},
		{"recovery use", http.MethodPost, "/v1/recovery/use", false, "join"},
		{"bootstrap presentation", http.MethodPost, "/v1/bootstrap/enrollment-presentation", false, ""},
		{"bootstrap genesis", http.MethodPost, "/v1/bootstrap/genesis", false, ""},
	} {
		request := func() *http.Request {
			var body io.Reader
			if tc.path == "/v1/bootstrap/genesis" {
				body = strings.NewReader(`{}`)
			}
			request := httptest.NewRequest(tc.method, tc.path, body)
			request.RemoteAddr = "100.64.0.9:5555"
			if body != nil {
				request.Header.Set("Content-Type", "application/json")
			}
			if tc.authenticated {
				request.Header.Set("X-Test-Node-Auth", "accepted")
			}
			if tc.reaches == "" {
				request.Header.Set("Authorization", credential)
			}
			return request
		}
		before, presented := reached[tc.reaches], bootstrap.calls
		refused := httptest.NewRecorder()
		handler.ServeHTTP(refused, request())
		problem, err := clientapi.DecodeProblemV1(refused.Body.Bytes())
		if refused.Code != http.StatusUpgradeRequired || err != nil || problem.Reason != clientapi.ReasonClientUpdateRequired || problem.MinimumProtocol != handshake.Level {
			t.Errorf("%s without Plainpost-Client = %d %s (%v); want 426 client_update_required with the minimum", tc.name, refused.Code, refused.Body, err)
		}
		if refused.Header().Get(handshake.NodeHeader) != handshake.NodeValue(handshake.Level) {
			t.Errorf("%s: the refusal says %q of the Node's level", tc.name, refused.Header().Get(handshake.NodeHeader))
		}
		if reached[tc.reaches] != before || bootstrap.calls != presented {
			t.Errorf("%s: a client that must update reached the route", tc.name)
		}

		served := httptest.NewRecorder()
		handler.ServeHTTP(served, handshaken(request()))
		if served.Header().Get(handshake.NodeHeader) != handshake.NodeValue(handshake.Level) {
			t.Errorf("%s: the answer says %q of the Node's level", tc.name, served.Header().Get(handshake.NodeHeader))
		}
		if tc.reaches == "" {
			// As before the handshake: a credential the Node does not take is an unknown route.
			if served.Code != http.StatusNotFound || bootstrap.calls != presented+1 {
				t.Errorf("%s with the header = %d, bootstrap calls %d; want the route's own 404", tc.name, served.Code, bootstrap.calls-presented)
			}
			continue
		}
		if served.Code != http.StatusTeapot || reached[tc.reaches] != before+1 {
			t.Errorf("%s with the header = %d, reached %d; want the route served", tc.name, served.Code, reached[tc.reaches]-before)
		}
	}
}
