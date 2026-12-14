package clientapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
)

// A regression here would let a mis-mounted data handler invoke service
// semantics without the private-transport principal that binds account,
// client, node, epoch, and durable sequence consumption.
func TestClientAPIHTTPRouteMatrixRequiresPrincipalBeforeService(t *testing.T) {
	service := &clientAPIHTTPServiceSpy{}
	handler := clientAPIHTTPHandler(service, clientAPIHTTPReady, clientAPIHTTPReady)

	request := httptest.NewRequest(http.MethodPost, "/v1/snapshot", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusForbidden)
	}
	assertClientAPIProblem(t, response, http.StatusForbidden, ProblemUnauthorized)
	if service.snapshotCalls != 0 {
		t.Fatalf("snapshot calls = %d, want no service call without principal", service.snapshotCalls)
	}
}

func TestClientAPIHTTPDraftStateRouteReturnsDurableRevisionOnly(t *testing.T) {
	service := newClientAPIHTTPServiceSpy(t)
	service.draftState = DraftState{DraftID: "existing-draft", Revision: "4", State: "appended"}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/drafts/existing-draft", nil)
	authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
	}
	got, err := DecodeDraftStateV1(response.Body.Bytes())
	if err != nil {
		t.Fatalf("decode draft state response: %v", err)
	}
	if got != service.draftState {
		t.Fatalf("draft state = %#v, want %#v", got, service.draftState)
	}
	if service.draftStateCalls != 1 {
		t.Fatalf("draft state calls = %d, want 1", service.draftStateCalls)
	}
}

func TestClientAPIHTTPProviderSyncRouteWakesAuthenticatedService(t *testing.T) {
	service := newClientAPIHTTPServiceSpy(t)
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/provider-sync", bytes.NewReader(mustEncodeClientAPIHTTP(t, EncodeProviderSyncRequestV1, ProviderSyncRequest{})))
	request.Header.Set("Content-Type", "application/json")
	authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || service.providerSyncCalls != 1 {
		t.Fatalf("provider sync response = %d, calls = %d; want 204/1", response.Code, service.providerSyncCalls)
	}
}

func TestClientAPIHTTPDraftStateRouteKeepsMissingDraftDistinct(t *testing.T) {
	service := newClientAPIHTTPServiceSpy(t)
	service.draftStateErr = errDraftNotFound
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/drafts/new-draft", nil)
	authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, request)

	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusNotFound)
	}
	assertClientAPIProblem(t, response, http.StatusNotFound, ProblemConflict)
}

// Base restore/deletion admission occurs in httpserver before this handler.
// Once sessionauth has supplied a principal, normal client reads use the
// runtime's cache-safe ClientAPIReady gate, while the exact mutation route is
// allowed to use the narrower recovery-barrier MutationReady gate. Neither
// gate is allowed to create an unauthenticated escape hatch.
func TestClientAPIHTTPPostAuthAdmissionSeparatesNormalAndMutationRecoveryGates(t *testing.T) {
	service := newClientAPIHTTPServiceSpy(t)
	normalCalls, mutationCalls := 0, 0
	normalReady := func(context.Context) error {
		normalCalls++
		return errors.New("durable recovery remains blocked")
	}
	mutationReady := func(context.Context) error {
		mutationCalls++
		return nil
	}

	unauthenticated := clientAPIHTTPHandler(service, normalReady, mutationReady)
	unauthenticatedResponse := httptest.NewRecorder()
	unauthenticatedRequest := httptest.NewRequest(http.MethodPost, "/v1/snapshot", nil)
	unauthenticated.ServeHTTP(unauthenticatedResponse, unauthenticatedRequest)
	assertClientAPIProblem(t, unauthenticatedResponse, http.StatusForbidden, ProblemUnauthorized)
	if normalCalls != 0 || mutationCalls != 0 || service.calls() != 0 {
		t.Fatalf("unauthenticated gate/service calls = normal:%d mutation:%d service:%d", normalCalls, mutationCalls, service.calls())
	}

	normalRequest := httptest.NewRequest(http.MethodPost, "/v1/snapshot", bytes.NewReader(mustEncodeClientAPIHTTP(t, EncodeSnapshotRequestV1, SnapshotRequest{Limit: 1})))
	normalRequest.Header.Set("Content-Type", "application/json")
	normalResponse := httptest.NewRecorder()
	authenticatedClientAPIHTTPHandlerWithAdmission(clientAPIHTTPPrincipal(t), service, normalReady, mutationReady).ServeHTTP(normalResponse, normalRequest)
	assertClientAPIProblem(t, normalResponse, http.StatusServiceUnavailable, ProblemUnavailable)
	if normalCalls != 1 || mutationCalls != 0 || service.snapshotCalls != 0 {
		t.Fatalf("normal recovery admission = normal:%d mutation:%d snapshots:%d", normalCalls, mutationCalls, service.snapshotCalls)
	}

	mutationRequest := httptest.NewRequest(http.MethodPost, "/v1/mutations", bytes.NewReader(mustEncodeClientAPIHTTP(t, EncodeMutationRequestV1, MutationRequest{CanonicalOperation: clientAPIHTTPMutation(t)})))
	mutationRequest.Header.Set("Content-Type", "application/json")
	mutationRequest.Header.Set(handshake.ClientHeader, testClientHeader) // and no Plainpost-Features
	mutationResponse := httptest.NewRecorder()
	authenticatedClientAPIHTTPHandlerWithAdmission(clientAPIHTTPPrincipal(t), service, normalReady, mutationReady).ServeHTTP(mutationResponse, mutationRequest)
	if mutationResponse.Code != http.StatusOK || mutationCalls != 1 || service.mutationCalls != 1 {
		t.Fatalf("mutation recovery admission = status:%d mutation-gate:%d service:%d", mutationResponse.Code, mutationCalls, service.mutationCalls)
	}
	if service.mutation.AcceptsRecorded {
		t.Fatal("a client that named no feature was taken to accept recorded")
	}
	// An app that takes "recorded" names the feature in its handshake.
	capable := httptest.NewRequest(http.MethodPost, "/v1/mutations", bytes.NewReader(mustEncodeClientAPIHTTP(t, EncodeMutationRequestV1, MutationRequest{CanonicalOperation: clientAPIHTTPMutation(t)})))
	capable.Header.Set("Content-Type", "application/json")
	capable.Header.Set(handshake.ClientHeader, "ios/1.4.0 protocol=1")
	capable.Header.Set(handshake.FeaturesHeader, handshake.MutationRecorded)
	HandshakeMiddleware(false, 0)(authenticatedClientAPIHTTPHandlerWithAdmission(clientAPIHTTPPrincipal(t), service, normalReady, mutationReady)).ServeHTTP(httptest.NewRecorder(), capable)
	if !service.mutation.AcceptsRecorded {
		t.Fatal("the handshake's feature was not passed on")
	}
}

// A regression here would widen one of the closed routes, accept a
// noncanonical request body, or route a source-neutral request to the wrong
// semantic method. The observed response uses the real frozen codec; the
// spy substitutes only service semantics which belong to Tasks 1-3.
func TestClientAPIHTTPRouteMatrixDispatchesOnlyExactCanonicalRequests(t *testing.T) {
	messageID := "<message@example.test>"
	messagePath := "/v1/messages/" + base64.RawURLEncoding.EncodeToString([]byte(messageID))
	attachmentID := clientAPIAttachmentID()
	attachmentPath := "/v1/attachments/" + attachmentID
	logical := clientAPIHTTPMailbox(t)

	cases := []struct {
		name            string
		method, path    string
		body            func(*testing.T) []byte
		wantContentType string
		assert          func(*testing.T, *clientAPIHTTPServiceSpy, *httptest.ResponseRecorder)
	}{
		{
			name: "snapshot", method: http.MethodPost, path: "/v1/snapshot", body: func(t *testing.T) []byte {
				return mustEncodeClientAPIHTTP(t, EncodeSnapshotRequestV1, SnapshotRequest{After: "", Limit: 1})
			}, wantContentType: "application/json",
			assert: func(t *testing.T, service *clientAPIHTTPServiceSpy, response *httptest.ResponseRecorder) {
				if service.snapshotCalls != 1 || service.snapshot.After != "" || service.snapshot.Limit != 1 {
					t.Fatalf("snapshot calls/request = %d/%#v", service.snapshotCalls, service.snapshot)
				}
				assertClientAPIHTTPWire(t, response.Body.Bytes(), EncodeSnapshotPageV1, SnapshotPage{Messages: []Message{}, Revision: "1"})
				page, err := DecodeSnapshotPageV1(response.Body.Bytes())
				if err != nil || page.Revision != "1" || len(page.Messages) != 0 {
					t.Fatalf("snapshot response = %#v, %v", page, err)
				}
			},
		},
		{
			name: "deltas", method: http.MethodPost, path: "/v1/deltas", body: func(t *testing.T) []byte {
				return mustEncodeClientAPIHTTP(t, EncodeDeltaRequestV1, DeltaRequest{After: "", Limit: 1})
			}, wantContentType: "application/json",
			assert: func(t *testing.T, service *clientAPIHTTPServiceSpy, response *httptest.ResponseRecorder) {
				if service.deltaCalls != 1 || service.deltas.After != "" || service.deltas.Limit != 1 {
					t.Fatalf("delta calls/request = %d/%#v", service.deltaCalls, service.deltas)
				}
				assertClientAPIHTTPWire(t, response.Body.Bytes(), EncodeDeltaPageV1, DeltaPage{Changes: []Change{}, Revision: "1"})
				page, err := DecodeDeltaPageV1(response.Body.Bytes())
				if err != nil || page.Revision != "1" || len(page.Changes) != 0 {
					t.Fatalf("delta response = %#v, %v", page, err)
				}
			},
		},
		{
			name: "search", method: http.MethodPost, path: "/v1/search", body: func(t *testing.T) []byte {
				return mustEncodeClientAPIHTTP(t, EncodeSearchRequestV2, SearchRequest{After: "", Limit: 1, LogicalMailboxIDs: []identity.LogicalMailboxID{logical}, Query: "receipt"})
			}, wantContentType: "application/json",
			assert: func(t *testing.T, service *clientAPIHTTPServiceSpy, response *httptest.ResponseRecorder) {
				if service.searchCalls != 1 || service.search.Query != "receipt" || len(service.search.LogicalMailboxIDs) != 1 || service.search.LogicalMailboxIDs[0] != logical {
					t.Fatalf("search calls/request = %d/%#v", service.searchCalls, service.search)
				}
				assertClientAPIHTTPWire(t, response.Body.Bytes(), func(page SearchPage) ([]byte, error) { return EncodeSearchPageV2(page, true) }, SearchPage{Messages: []Message{}, Owners: []identity.LogicalMailboxID{}, Revision: "1"})
				page, bodySearched, err := DecodeSearchPageV2(response.Body.Bytes())
				if err != nil || !bodySearched || page.Revision != "1" || len(page.Messages) != 0 {
					t.Fatalf("search response = %#v, %v", page, err)
				}
			},
		},
		{
			name: "message", method: http.MethodGet, path: messagePath, body: func(*testing.T) []byte { return nil }, wantContentType: "application/json",
			assert: func(t *testing.T, service *clientAPIHTTPServiceSpy, response *httptest.ResponseRecorder) {
				if service.messageCalls != 1 || service.message.MessageID != messageID {
					t.Fatalf("message calls/request = %d/%#v", service.messageCalls, service.message)
				}
				assertClientAPIHTTPWire(t, response.Body.Bytes(), EncodeMessageResultV1, MessageResult{Message: clientAPIHTTPMessage(messageID)})
				result, err := DecodeMessageResultV1(response.Body.Bytes())
				if err != nil || result.Message.ID != messageID {
					t.Fatalf("message response = %#v, %v", result, err)
				}
			},
		},
		{
			name: "attachment", method: http.MethodGet, path: attachmentPath, body: func(*testing.T) []byte { return nil }, wantContentType: "application/octet-stream",
			assert: func(t *testing.T, service *clientAPIHTTPServiceSpy, response *httptest.ResponseRecorder) {
				if service.attachmentCalls != 1 || service.attachment.AttachmentID != attachmentID {
					t.Fatalf("attachment calls/request = %d/%#v", service.attachmentCalls, service.attachment)
				}
				if got := response.Header().Get("Content-Length"); got != "4" {
					t.Fatalf("content length = %q, want 4", got)
				}
				if got := response.Header().Get("Content-Digest"); got != "sha-256=:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=:" {
					t.Fatalf("content digest = %q", got)
				}
				if got := response.Header().Get("Content-Disposition"); got != `attachment; filename="photo.bin"` {
					t.Fatalf("content disposition = %q", got)
				}
				if got := response.Body.String(); got != "data" {
					t.Fatalf("attachment bytes = %q", got)
				}
				if !service.reader.closed {
					t.Fatal("attachment reader was not closed")
				}
			},
		},
		{
			name: "mutation", method: http.MethodPost, path: "/v1/mutations", body: func(t *testing.T) []byte {
				return mustEncodeClientAPIHTTP(t, EncodeMutationRequestV1, MutationRequest{CanonicalOperation: clientAPIHTTPMutation(t)})
			}, wantContentType: "application/json",
			assert: func(t *testing.T, service *clientAPIHTTPServiceSpy, response *httptest.ResponseRecorder) {
				if service.mutationCalls != 1 || !bytes.Equal(service.mutation.CanonicalOperation, clientAPIHTTPMutation(t)) {
					t.Fatal("mutation did not reach service byte-for-byte")
				}
				assertClientAPIHTTPWire(t, response.Body.Bytes(), EncodeMutationResultV1, MutationResult{IdempotencyKey: "http-mutation", State: "pending"})
				result, err := DecodeMutationResultV1(response.Body.Bytes())
				if err != nil || result.IdempotencyKey != "http-mutation" || result.State != "pending" {
					t.Fatalf("mutation response = %#v, %v", result, err)
				}
			},
		},
		{
			name: "google provision", method: http.MethodPost, path: "/v1/providers/google", body: func(t *testing.T) []byte {
				return mustEncodeClientAPIHTTP(t, EncodeGoogleProvisionRequestV1, GoogleProvisionRequest{AuthorizationCode: "authorization-code", ClientID: "client-id", CodeVerifier: strings.Repeat("a", 43), RedirectURI: "https://plainpost.example.test/oauth"})
			}, wantContentType: "application/json",
			assert: func(t *testing.T, service *clientAPIHTTPServiceSpy, response *httptest.ResponseRecorder) {
				if service.googleCalls != 1 || service.google.ClientID != "client-id" {
					t.Fatalf("google calls/request = %d/%#v", service.googleCalls, service.google)
				}
				assertClientAPIHTTPWire(t, response.Body.Bytes(), EncodeGoogleProvisionResultV1, GoogleProvisionResult{DiscoveredMailboxes: []DiscoveredMailbox{}, ProviderIdentity: "mail@example.test"})
				result, err := DecodeGoogleProvisionResultV1(response.Body.Bytes())
				if err != nil || result.ProviderIdentity != "mail@example.test" {
					t.Fatalf("google response = %#v, %v", result, err)
				}
			},
		},
		{
			name: "mailbox assignments", method: http.MethodPut, path: "/v1/mailboxes/assignments", body: func(t *testing.T) []byte {
				return mustEncodeClientAPIHTTP(t, EncodeMailboxAssignmentsRequestV1, MailboxAssignmentsRequest{Assignments: []MailboxAssignment{{LogicalMailboxID: logical, MailboxHandle: "inbox"}}})
			}, wantContentType: "application/json",
			assert: func(t *testing.T, service *clientAPIHTTPServiceSpy, response *httptest.ResponseRecorder) {
				if service.assignmentCalls != 1 || len(service.assignments.Assignments) != 1 || service.assignments.Assignments[0].MailboxHandle != "inbox" {
					t.Fatalf("assignment calls/request = %d/%#v", service.assignmentCalls, service.assignments)
				}
				assertClientAPIHTTPWire(t, response.Body.Bytes(), EncodeMailboxAssignmentsResultV1, MailboxAssignmentsResult{Assignments: []DiscoveredMailbox{}})
				result, err := DecodeMailboxAssignmentsResultV1(response.Body.Bytes())
				if err != nil || len(result.Assignments) != 0 {
					t.Fatalf("assignment response = %#v, %v", result, err)
				}
			},
		},
		{
			name: "mailbox assignments read", method: http.MethodGet, path: "/v1/mailboxes/assignments", body: func(*testing.T) []byte { return nil }, wantContentType: "application/json",
			assert: func(t *testing.T, service *clientAPIHTTPServiceSpy, response *httptest.ResponseRecorder) {
				if service.assignmentReadCalls != 1 || service.assignmentCalls != 0 {
					t.Fatalf("assignment read/write calls = %d/%d", service.assignmentReadCalls, service.assignmentCalls)
				}
				assertClientAPIHTTPWire(t, response.Body.Bytes(), EncodeMailboxAssignmentsResultV1, MailboxAssignmentsResult{Assignments: []DiscoveredMailbox{}})
			},
		},
		{
			name: "status", method: http.MethodGet, path: "/v1/status", body: func(*testing.T) []byte { return nil }, wantContentType: "application/json",
			assert: func(t *testing.T, service *clientAPIHTTPServiceSpy, response *httptest.ResponseRecorder) {
				if service.statusCalls != 1 {
					t.Fatalf("status calls = %d", service.statusCalls)
				}
				assertClientAPIHTTPWire(t, response.Body.Bytes(), EncodeStatusResultV1, StatusResult{Revision: "1", State: "ready"})
				result, err := DecodeStatusResultV1(response.Body.Bytes())
				if err != nil || result.Revision != "1" || result.State != "ready" {
					t.Fatalf("status response = %#v, %v", result, err)
				}
			},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			service := newClientAPIHTTPServiceSpy(t)
			request := httptest.NewRequest(test.method, test.path, bytes.NewReader(test.body(t)))
			if test.method == http.MethodPost || test.method == http.MethodPut {
				request.Header.Set("Content-Type", "application/json")
			}
			response := httptest.NewRecorder()
			authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d: %s", response.Code, http.StatusOK, response.Body.String())
			}
			if got := response.Header().Get("Content-Type"); got != test.wantContentType {
				t.Fatalf("content type = %q, want %q", got, test.wantContentType)
			}
			test.assert(t, service, response)
		})
	}
}

// A regression here would permit a signed but malformed route target to reach
// a service, or would turn a method/media/body contract break into a mutable
// framework response rather than the frozen node-sync-v1 problem family.
func TestClientAPIHTTPRouteMatrixRejectsAliasesQueriesMethodsAndBodies(t *testing.T) {
	cases := []struct {
		name         string
		method, path string
		body         string
		contentType  string
		wantStatus   int
		wantProblem  NodeSyncProblem
		wantAllow    string
	}{
		{name: "unknown route", method: http.MethodGet, path: "/v1/pairing/lookup", wantStatus: http.StatusNotFound, wantProblem: ProblemInvalidRequest},
		{name: "trailing slash", method: http.MethodGet, path: "/v1/status/", wantStatus: http.StatusNotFound, wantProblem: ProblemInvalidRequest},
		{name: "debug alias", method: http.MethodGet, path: "/debug/pprof", wantStatus: http.StatusNotFound, wantProblem: ProblemInvalidRequest},
		{name: "query", method: http.MethodGet, path: "/v1/status?cursor=one", wantStatus: http.StatusBadRequest, wantProblem: ProblemInvalidRequest},
		{name: "empty message token", method: http.MethodGet, path: "/v1/messages/", wantStatus: http.StatusNotFound, wantProblem: ProblemInvalidRequest},
		{name: "padded message token", method: http.MethodGet, path: "/v1/messages/YQ==", wantStatus: http.StatusBadRequest, wantProblem: ProblemInvalidRequest},
		{name: "message token noncanonical final bits", method: http.MethodGet, path: "/v1/messages/AB", wantStatus: http.StatusBadRequest, wantProblem: ProblemInvalidRequest},
		{name: "message token invalid UTF8", method: http.MethodGet, path: "/v1/messages/_w", wantStatus: http.StatusBadRequest, wantProblem: ProblemInvalidRequest},
		{name: "message token NUL", method: http.MethodGet, path: "/v1/messages/AA", wantStatus: http.StatusBadRequest, wantProblem: ProblemInvalidRequest},
		{name: "message token exceeds decoded bound", method: http.MethodGet, path: "/v1/messages/" + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("m"), 513)), wantStatus: http.StatusBadRequest, wantProblem: ProblemInvalidRequest},
		{name: "percent encoded message", method: http.MethodGet, path: "/v1/messages/a%2Fb", wantStatus: http.StatusBadRequest, wantProblem: ProblemInvalidRequest},
		{name: "short attachment handle", method: http.MethodGet, path: "/v1/attachments/a", wantStatus: http.StatusBadRequest, wantProblem: ProblemInvalidRequest},
		{name: "attachment handle noncanonical final bits", method: http.MethodGet, path: "/v1/attachments/" + strings.Repeat("A", 42) + "B", wantStatus: http.StatusBadRequest, wantProblem: ProblemInvalidRequest},
		{name: "snapshot wrong method", method: http.MethodGet, path: "/v1/snapshot", wantStatus: http.StatusMethodNotAllowed, wantProblem: ProblemInvalidRequest, wantAllow: http.MethodPost},
		{name: "assignment wrong method", method: http.MethodPost, path: "/v1/mailboxes/assignments", wantStatus: http.StatusMethodNotAllowed, wantProblem: ProblemInvalidRequest, wantAllow: http.MethodPut},
		{name: "status body", method: http.MethodGet, path: "/v1/status", body: `{}`, wantStatus: http.StatusBadRequest, wantProblem: ProblemInvalidRequest},
		{name: "json write media", method: http.MethodPost, path: "/v1/snapshot", body: `{}`, contentType: "text/plain", wantStatus: http.StatusUnsupportedMediaType, wantProblem: ProblemInvalidRequest},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			service := newClientAPIHTTPServiceSpy(t)
			request := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
			if test.contentType != "" {
				request.Header.Set("Content-Type", test.contentType)
			}
			response := httptest.NewRecorder()
			authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, request)
			assertClientAPIProblem(t, response, test.wantStatus, test.wantProblem)
			if got := response.Header().Get("Allow"); got != test.wantAllow {
				t.Fatalf("allow = %q, want %q", got, test.wantAllow)
			}
			if service.calls() != 0 {
				t.Fatalf("invalid route reached service %d times", service.calls())
			}
		})
	}
}

// A regression here would let the route reveal whether an authenticated caller
// named a missing message or a missing attachment. Both are intentionally the
// same privacy-safe fixed conflict response.
func TestClientAPIHTTPRouteMatrixHidesAbsentMessageAndAttachment(t *testing.T) {
	principal := clientAPIHTTPPrincipal(t)
	messagePath := "/v1/messages/" + base64.RawURLEncoding.EncodeToString([]byte("<missing@example.test>"))
	attachmentPath := "/v1/attachments/" + clientAPIAttachmentID()
	responses := make([][]byte, 0, 2)
	for _, test := range []struct {
		name, path string
		absent     func(*clientAPIHTTPServiceSpy)
	}{
		{name: "message", path: messagePath, absent: func(service *clientAPIHTTPServiceSpy) { service.messageAbsent = true }},
		{name: "attachment", path: attachmentPath, absent: func(service *clientAPIHTTPServiceSpy) { service.attachmentAbsent = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := newClientAPIHTTPServiceSpy(t)
			test.absent(service)
			response := httptest.NewRecorder()
			authenticatedClientAPIHTTPHandler(principal, service).ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
			assertClientAPIProblem(t, response, http.StatusNotFound, ProblemConflict)
			responses = append(responses, append([]byte(nil), response.Body.Bytes()...))
		})
	}
	if !bytes.Equal(responses[0], responses[1]) {
		t.Fatalf("absent object responses differ: %q / %q", responses[0], responses[1])
	}
}

// A regression here would turn a closed public problem category into an
// endpoint-specific error, making clients infer private provider or storage
// detail from status/body differences.
func TestClientAPIHTTPRouteMatrixUsesFixedProblemStatusAndCanonicalBody(t *testing.T) {
	for category, wantStatus := range map[NodeSyncProblem]int{
		ProblemInvalidRequest: http.StatusBadRequest,
		ProblemUnauthorized:   http.StatusForbidden,
		ProblemConflict:       http.StatusConflict,
		ProblemStaleCursor:    http.StatusConflict,
		ProblemUnavailable:    http.StatusServiceUnavailable,
	} {
		t.Run(string(category), func(t *testing.T) {
			service := newClientAPIHTTPServiceSpy(t)
			service.snapshotErr = serviceProblem(category)
			request := httptest.NewRequest(http.MethodPost, "/v1/snapshot", bytes.NewReader(mustEncodeClientAPIHTTP(t, EncodeSnapshotRequestV1, SnapshotRequest{After: "", Limit: 1})))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, request)
			assertClientAPIProblem(t, response, wantStatus, category)
		})
	}
}

// A regression here would let a route bypass sessionauth's global outer body
// limit before the service observes a principal or canonical request object.
func TestClientAPIHTTPRouteMatrixOuterSessionAuthBoundsBodyBeforeService(t *testing.T) {
	service := newClientAPIHTTPServiceSpy(t)
	request := httptest.NewRequest(http.MethodPost, "/v1/snapshot", strings.NewReader(strings.Repeat("x", nodesession.MaxRequestBodyBytes+1)))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusRequestEntityTooLarge)
	}
	if service.calls() != 0 {
		t.Fatalf("oversized outer body reached service %d times", service.calls())
	}
}

// A regression here would leak a reader after a cancelled/malformed stream,
// leave a connection unavailable for later work, or write more than the
// attachment service's declared size.
func TestClientAPIHTTPAttachmentClosesReaderOnCancellation(t *testing.T) {
	service := newClientAPIHTTPServiceSpy(t)
	service.reader = &clientAPIHTTPReader{reader: errReader{err: context.Canceled}}
	request := httptest.NewRequest(http.MethodGet, "/v1/attachments/"+clientAPIAttachmentID(), nil)
	response := httptest.NewRecorder()
	authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, request)
	if !service.reader.closed {
		t.Fatal("cancelled attachment reader was not closed")
	}
}

// A regression here would let a reader supply bytes beyond its durable
// declared size, which would make the HTTP response disagree with the signed
// attachment descriptor despite a Content-Length header.
func TestClientAPIHTTPAttachmentWritesAtMostDeclaredSizeAndCloses(t *testing.T) {
	service := newClientAPIHTTPServiceSpy(t)
	service.reader = &clientAPIHTTPReader{reader: strings.NewReader("data+")}
	response := httptest.NewRecorder()
	authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/attachments/"+clientAPIAttachmentID(), nil))
	if got := response.Body.String(); got != "data" {
		t.Fatalf("attachment bytes = %q, want exactly declared four bytes", got)
	}
	if !service.reader.closed {
		t.Fatal("overlong attachment reader was not closed")
	}
}

func TestClientAPIHTTPAttachmentLogsFixedStreamCompletionPhases(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	service := newClientAPIHTTPServiceSpy(t)
	response := httptest.NewRecorder()
	authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/attachments/"+clientAPIAttachmentID(), nil))
	if response.Code != http.StatusOK || response.Body.String() != "data" {
		t.Fatalf("attachment response = status:%d body:%q", response.Code, response.Body.String())
	}
	output := logs.String()
	for _, record := range []string{
		"category=stream route=attachment phase=copy outcome=completed error_class=none",
		"category=stream route=attachment phase=trailing-probe outcome=completed error_class=none",
	} {
		if !strings.Contains(output, record) {
			t.Fatalf("stream telemetry missing %q in %q", record, output)
		}
	}
	for _, forbidden := range []string{"attachment_id", "size=", "path=", "digest="} {
		if strings.Contains(output, forbidden) {
			t.Fatalf("stream telemetry leaked %q in %q", forbidden, output)
		}
	}
}

func TestClientAPIHTTPAttachmentLogsFixedStreamCopyFailureAfterHeaders(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	service := newClientAPIHTTPServiceSpy(t)
	service.attachmentReader = &clientAPIHTTPReader{reader: &clientAPIHTTPErrorAfterBytesReader{remaining: []byte("da"), err: errors.New("private reader detail")}}
	response := httptest.NewRecorder()
	authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/attachments/"+clientAPIAttachmentID(), nil))
	if response.Code != http.StatusOK || response.Body.String() != "da" {
		t.Fatalf("attachment response = status:%d body:%q", response.Code, response.Body.String())
	}
	output := logs.String()
	if !strings.Contains(output, "category=stream route=attachment phase=copy outcome=failed error_class=stream") {
		t.Fatalf("copy failure telemetry = %q", output)
	}
	if strings.Contains(output, "private reader detail") || strings.Contains(output, "attachment_id") || strings.Contains(output, "size=") {
		t.Fatalf("copy failure telemetry leaked private detail: %q", output)
	}
}

func TestClientAPIHTTPAttachmentRejectsRangeBeforeService(t *testing.T) {
	for _, test := range []struct {
		name   string
		ranges []string
	}{
		{name: "concrete", ranges: []string{"bytes=0-1"}},
		{name: "explicit empty", ranges: []string{""}},
		{name: "duplicate", ranges: []string{"", "bytes=0-1"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := newClientAPIHTTPServiceSpy(t)
			request := httptest.NewRequest(http.MethodGet, "/v1/attachments/"+clientAPIAttachmentID(), nil)
			request.Header["Range"] = append([]string(nil), test.ranges...)
			response := httptest.NewRecorder()
			authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, request)
			assertClientAPIProblem(t, response, http.StatusBadRequest, ProblemInvalidRequest)
			if service.attachmentCalls != 0 {
				t.Fatalf("range request reached attachment service %d times", service.attachmentCalls)
			}
		})
	}
}

func TestClientAPIHTTPAttachmentEncodesDigestAsStandardBase64(t *testing.T) {
	service := newClientAPIHTTPServiceSpy(t)
	digestBytes := append([]byte{0xfb}, bytes.Repeat([]byte{0}, 31)...)
	service.attachmentDigest = base64.RawURLEncoding.EncodeToString(digestBytes)
	response := httptest.NewRecorder()
	authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/attachments/"+clientAPIAttachmentID(), nil))
	want := "sha-256=:" + base64.StdEncoding.EncodeToString(digestBytes) + ":"
	if got := response.Header().Get("Content-Digest"); got != want {
		t.Fatalf("content digest = %q, want standard-base64 %q", got, want)
	}
}

// A first remote-to-hydrated open has no durable digest yet. The capability
// reader remains bounded and verifying, so transport must stream it without
// manufacturing a Content-Digest header or rejecting the valid descriptor.
func TestClientAPIHTTPAttachmentStreamsUndeclaredDigestAndCloses(t *testing.T) {
	service := newClientAPIHTTPServiceSpy(t)
	service.omitAttachmentDigest = true
	response := httptest.NewRecorder()
	authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/attachments/"+clientAPIAttachmentID(), nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", response.Code, http.StatusOK, response.Body.String())
	}
	if got := response.Body.String(); got != "data" {
		t.Fatalf("attachment bytes = %q, want %q", got, "data")
	}
	if got := response.Header().Get("Content-Digest"); got != "" {
		t.Fatalf("content digest = %q, want omitted for undeclared digest", got)
	}
	if !service.reader.closed {
		t.Fatal("undeclared-digest attachment reader was not closed")
	}
}

// The capability reader verifies its final length/hash only after an EOF
// probe beyond the declared byte count. Transport must trigger that probe but
// never write its byte into the response.
func TestClientAPIHTTPAttachmentProbesEOFAfterDeclaredBytes(t *testing.T) {
	service := newClientAPIHTTPServiceSpy(t)
	reader := &clientAPIHTTPFinalProbeReader{remaining: []byte("data")}
	service.attachmentReader = reader
	response := httptest.NewRecorder()
	authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/attachments/"+clientAPIAttachmentID(), nil))
	if got := response.Body.String(); got != "data" {
		t.Fatalf("attachment bytes = %q, want exactly declared bytes", got)
	}
	if !reader.probedEOF {
		t.Fatal("attachment stream did not receive its required final EOF probe")
	}
	if !reader.closed {
		t.Fatal("attachment reader was not closed after final probe")
	}
}

func TestClientAPIHTTPFailsClosedForMissingDependenciesAndEmptyPOST(t *testing.T) {
	principal := clientAPIHTTPPrincipal(t)
	validSnapshot := mustEncodeClientAPIHTTP(t, EncodeSnapshotRequestV1, SnapshotRequest{Limit: 1})
	for _, test := range []struct {
		name       string
		deps       HTTPDependencies
		body       []byte
		wantStatus int
	}{
		{name: "missing normal readiness", deps: HTTPDependencies{Service: newClientAPIHTTPServiceSpy(t), MutationReady: clientAPIHTTPReady}, body: validSnapshot, wantStatus: http.StatusServiceUnavailable},
		{name: "missing service", deps: HTTPDependencies{ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady}, body: validSnapshot, wantStatus: http.StatusServiceUnavailable},
		{name: "empty post body", deps: HTTPDependencies{Service: newClientAPIHTTPServiceSpy(t), ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady}, body: nil, wantStatus: http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/v1/snapshot", bytes.NewReader(test.body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			sessionauth.Middleware(clientAPIHTTPVerifier{principal: principal}, sessionauth.NewSequenceWindow())(newTestHTTPHandler(test.deps)).ServeHTTP(response, request)
			assertClientAPIProblem(t, response, test.wantStatus, map[int]NodeSyncProblem{http.StatusServiceUnavailable: ProblemUnavailable, http.StatusBadRequest: ProblemInvalidRequest}[test.wantStatus])
		})
	}
}

// A regression here would interpolate an attachment filename into a response
// header, allowing separators/control characters to create a second header.
func TestClientAPIHTTPAttachmentUsesSafeContentDispositionFilename(t *testing.T) {
	filename := "résumé;photo\r\nX-Injected: yes.bin"
	service := newClientAPIHTTPServiceSpy(t)
	service.attachmentFilename = filename
	response := httptest.NewRecorder()
	authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/attachments/"+clientAPIAttachmentID(), nil))
	want := mime.FormatMediaType("attachment", map[string]string{"filename": filename})
	if got := response.Header().Get("Content-Disposition"); got != want {
		t.Fatalf("content disposition = %q, want %q", got, want)
	}
	if got := response.Header().Get("Content-Disposition"); strings.ContainsAny(got, "\r\n") {
		t.Fatalf("unsafe content disposition = %q", got)
	}
}

func TestClientAPIHTTPAttachmentPreservesSafeDispositionAndNormalizesNone(t *testing.T) {
	for _, test := range []struct {
		name, source, want string
	}{
		{name: "inline", source: "inline", want: `inline; filename="photo.bin"`},
		{name: "attachment", source: "attachment", want: `attachment; filename="photo.bin"`},
		{name: "none", source: "none", want: `attachment; filename="photo.bin"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := newClientAPIHTTPServiceSpy(t)
			service.attachmentDisposition = test.source
			response := httptest.NewRecorder()
			authenticatedClientAPIHTTPHandler(clientAPIHTTPPrincipal(t), service).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/attachments/"+clientAPIAttachmentID(), nil))
			if got := response.Header().Get("Content-Disposition"); got != test.want {
				t.Fatalf("content disposition = %q, want %q", got, test.want)
			}
		})
	}
}

type clientAPIHTTPServiceSpy struct {
	snapshotCalls, deltaCalls, searchCalls, messageCalls, attachmentCalls, mutationCalls, googleCalls, assignmentCalls, assignmentReadCalls, statusCalls, providerSyncCalls, eraseCalls, backupCalls int
	snapshot                                                                                                                                                                                         SnapshotRequest
	deltas                                                                                                                                                                                           DeltaRequest
	search                                                                                                                                                                                           SearchRequest
	message                                                                                                                                                                                          MessageRequest
	attachment                                                                                                                                                                                       AttachmentRequest
	mutation                                                                                                                                                                                         MutationRequest
	google                                                                                                                                                                                           GoogleProvisionRequest
	assignments                                                                                                                                                                                      MailboxAssignmentsRequest
	snapshotErr                                                                                                                                                                                      error
	messageAbsent, attachmentAbsent                                                                                                                                                                  bool
	draftStateCalls                                                                                                                                                                                  int
	draftState                                                                                                                                                                                       DraftState
	draftStateErr                                                                                                                                                                                    error
	attachmentFilename                                                                                                                                                                               string
	attachmentDisposition                                                                                                                                                                            string
	attachmentDigest                                                                                                                                                                                 string
	omitAttachmentDigest                                                                                                                                                                             bool
	reader                                                                                                                                                                                           *clientAPIHTTPReader
	attachmentReader                                                                                                                                                                                 io.ReadCloser
}

func newClientAPIHTTPServiceSpy(t *testing.T) *clientAPIHTTPServiceSpy {
	t.Helper()
	return &clientAPIHTTPServiceSpy{attachmentFilename: "photo.bin", attachmentDisposition: "attachment", attachmentDigest: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", reader: &clientAPIHTTPReader{reader: strings.NewReader("data")}}
}

func (service *clientAPIHTTPServiceSpy) Snapshot(_ context.Context, _ sessionauth.Principal, request SnapshotRequest) (SnapshotPage, error) {
	service.snapshotCalls++
	service.snapshot = request
	return SnapshotPage{Messages: []Message{}, Revision: "1"}, service.snapshotErr
}

func (service *clientAPIHTTPServiceSpy) Deltas(_ context.Context, _ sessionauth.Principal, request DeltaRequest) (DeltaPage, error) {
	service.deltaCalls++
	service.deltas = request
	return DeltaPage{Changes: []Change{}, Revision: "1"}, nil
}
func (service *clientAPIHTTPServiceSpy) SearchV2(_ context.Context, _ sessionauth.Principal, request SearchRequest) (SearchPage, bool, error) {
	service.searchCalls++
	service.search = request
	return SearchPage{Messages: []Message{}, Owners: []identity.LogicalMailboxID{}, Revision: "1"}, true, nil
}
func (service *clientAPIHTTPServiceSpy) Message(_ context.Context, _ sessionauth.Principal, request MessageRequest) (*MessageResult, error) {
	service.messageCalls++
	service.message = request
	if service.messageAbsent {
		return nil, nil
	}
	return &MessageResult{Message: clientAPIHTTPMessage(request.MessageID)}, nil
}
func (service *clientAPIHTTPServiceSpy) OpenAttachment(_ context.Context, _ sessionauth.Principal, request AttachmentRequest) (*AttachmentOpenResult, error) {
	service.attachmentCalls++
	service.attachment = request
	if service.attachmentAbsent {
		return nil, nil
	}
	reader := io.ReadCloser(service.reader)
	if service.attachmentReader != nil {
		reader = service.attachmentReader
	}
	result := &AttachmentOpenResult{Attachment: Attachment{Disposition: service.attachmentDisposition, Filename: service.attachmentFilename, ID: request.AttachmentID, MIME: "application/octet-stream", Size: "4"}, Reader: reader}
	if !service.omitAttachmentDigest {
		result.Attachment.ContentDigest = &service.attachmentDigest
	}
	return result, nil
}
func (service *clientAPIHTTPServiceSpy) ApplyMutation(_ context.Context, _ sessionauth.Principal, request MutationRequest) (MutationResult, error) {
	service.mutationCalls++
	service.mutation = request
	return MutationResult{IdempotencyKey: "http-mutation", State: "pending"}, nil
}
func (service *clientAPIHTTPServiceSpy) ConfigureGoogleAccount(_ context.Context, _ sessionauth.Principal, request GoogleProvisionRequest) (GoogleProvisionResult, error) {
	service.googleCalls++
	service.google = request
	return GoogleProvisionResult{DiscoveredMailboxes: []DiscoveredMailbox{}, ProviderIdentity: "mail@example.test"}, nil
}
func (service *clientAPIHTTPServiceSpy) AssignMailbox(_ context.Context, _ sessionauth.Principal, request MailboxAssignmentsRequest) (MailboxAssignmentsResult, error) {
	service.assignmentCalls++
	service.assignments = request
	return MailboxAssignmentsResult{Assignments: []DiscoveredMailbox{}}, nil
}
func (service *clientAPIHTTPServiceSpy) ReadMailboxAssignments(_ context.Context, _ sessionauth.Principal) (MailboxAssignmentsResult, error) {
	service.assignmentReadCalls++
	return MailboxAssignmentsResult{Assignments: []DiscoveredMailbox{}}, nil
}
func (service *clientAPIHTTPServiceSpy) ReadDraftState(_ context.Context, _ sessionauth.Principal, _ string) (DraftState, error) {
	service.draftStateCalls++
	return service.draftState, service.draftStateErr
}
func (service *clientAPIHTTPServiceSpy) Status(_ context.Context, _ sessionauth.Principal, _ StatusRequest) (StatusResult, error) {
	service.statusCalls++
	return StatusResult{Revision: "1", State: "ready"}, nil
}

func (service *clientAPIHTTPServiceSpy) RequestProviderSync(_ context.Context, _ sessionauth.Principal, _ ProviderSyncRequest) error {
	service.providerSyncCalls++
	return nil
}

func (service *clientAPIHTTPServiceSpy) Backup(_ context.Context, _ sessionauth.Principal, _ BackupRequest) (BackupOperationResult, error) {
	service.backupCalls++
	return BackupOperationResult{State: "verified", CompletedAt: "2026-08-27T10:00:00Z"}, nil
}

func (service *clientAPIHTTPServiceSpy) Erase(_ context.Context, _ sessionauth.Principal, _ EraseRequest) (EraseOperationResult, error) {
	service.eraseCalls++
	return EraseOperationResult{State: "erased"}, nil
}

func (service *clientAPIHTTPServiceSpy) calls() int {
	return service.snapshotCalls + service.deltaCalls + service.searchCalls + service.messageCalls + service.attachmentCalls + service.mutationCalls + service.googleCalls + service.assignmentCalls + service.assignmentReadCalls + service.statusCalls + service.providerSyncCalls
}

type clientAPIHTTPVerifier struct{ principal sessionauth.Principal }

func (verifier clientAPIHTTPVerifier) Verify(*http.Request, []byte) (sessionauth.Principal, uint64, [32]byte, error) {
	return verifier.principal, 1, [32]byte{}, nil
}

func authenticatedClientAPIHTTPHandler(principal sessionauth.Principal, service *clientAPIHTTPServiceSpy) http.Handler {
	return authenticatedClientAPIHTTPHandlerWithAdmission(principal, service, clientAPIHTTPReady, clientAPIHTTPReady)
}

func authenticatedClientAPIHTTPHandlerWithAdmission(principal sessionauth.Principal, service *clientAPIHTTPServiceSpy, clientReady, mutationReady func(context.Context) error) http.Handler {
	return sessionauth.Middleware(clientAPIHTTPVerifier{principal: principal}, sessionauth.NewSequenceWindow())(clientAPIHTTPHandler(service, clientReady, mutationReady))
}

func clientAPIHTTPHandler(service *clientAPIHTTPServiceSpy, clientReady, mutationReady func(context.Context) error) http.Handler {
	return newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientReady, MutationReady: mutationReady})
}

func clientAPIHTTPReady(context.Context) error { return nil }

func clientAPIHTTPPrincipal(t *testing.T) sessionauth.Principal {
	t.Helper()
	account, err := identity.ParseAccountID("10000000-0000-4000-8000-000000000801")
	if err != nil {
		t.Fatal(err)
	}
	client, err := identity.ParseDeviceID("20000000-0000-4000-8000-000000000801")
	if err != nil {
		t.Fatal(err)
	}
	node, err := identity.ParseDeviceID("30000000-0000-4000-8000-000000000801")
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := identity.NewTrustEpoch(1)
	if err != nil {
		t.Fatal(err)
	}
	return sessionauth.Principal{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: epoch}
}

func clientAPIHTTPMailbox(t *testing.T) identity.LogicalMailboxID {
	t.Helper()
	value, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func clientAPIHTTPMessage(id string) Message {
	body := "body"
	return Message{Attachments: []Attachment{}, BCC: []Address{}, CC: []Address{}, ConversationKey: "cv1_0123456789abcdef0123456789abcdef01234567", Flags: []string{}, From: []Address{{DisplayName: "Sender", Mailbox: "sender@example.test"}}, HTMLBody: Body{State: BodyAbsent}, ID: id, InReplyTo: []string{}, Labels: []string{}, ReceivedAt: "2026-08-21T12:00:00Z", References: []string{}, ReplyTo: []Address{}, Subject: "Subject", TextBody: Body{State: BodyComplete, Value: &body}, ThreadID: "thread-1", To: []Address{{DisplayName: "Recipient", Mailbox: "recipient@example.test"}}}
}

func clientAPIHTTPMutation(t *testing.T) []byte {
	t.Helper()
	value, err := EncodeOperationV2(testOperation(t, OperationVariant{Kind: "set_read", MessageIDs: []string{"message-1"}, Read: boolPointer(true)}, bytes.Repeat([]byte{7}, 64)))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func clientAPIAttachmentID() string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
}

func mustEncodeClientAPIHTTP[T any](t *testing.T, encode func(T) ([]byte, error), value T) []byte {
	t.Helper()
	raw, err := encode(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertClientAPIHTTPWire[T any](t *testing.T, got []byte, encode func(T) ([]byte, error), wantValue T) {
	t.Helper()
	want, err := encode(wantValue)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("response bytes = %q, want exact canonical %q", got, want)
	}
}

func assertClientAPIProblem(t *testing.T, response *httptest.ResponseRecorder, wantStatus int, wantCategory NodeSyncProblem) {
	t.Helper()
	assertClientAPIProblemBecause(t, response, wantStatus, wantCategory, "")
}

// assertClientAPIProblemBecause also pins the problem's optional reason.
func assertClientAPIProblemBecause(t *testing.T, response *httptest.ResponseRecorder, wantStatus int, wantCategory NodeSyncProblem, wantReason ProblemReason) {
	t.Helper()
	if response.Code != wantStatus {
		t.Fatalf("status = %d, want %d: %s", response.Code, wantStatus, response.Body.String())
	}
	if got := response.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("problem content type = %q", got)
	}
	problem, err := DecodeProblemV1(response.Body.Bytes())
	if err != nil || problem.Category != wantCategory || problem.Reason != wantReason {
		t.Fatalf("problem = %#v, %v, want %s %q", problem, err, wantCategory, wantReason)
	}
	want, err := EncodeProblemV1(Problem{Category: wantCategory, Reason: wantReason})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(response.Body.Bytes(), want) {
		t.Fatalf("problem bytes = %q, want exact %q", response.Body.Bytes(), want)
	}
}

type clientAPIHTTPReader struct {
	reader io.Reader
	closed bool
}

func (reader *clientAPIHTTPReader) Read(destination []byte) (int, error) {
	return reader.reader.Read(destination)
}
func (reader *clientAPIHTTPReader) Close() error { reader.closed = true; return nil }

type clientAPIHTTPFinalProbeReader struct {
	remaining []byte
	probedEOF bool
	closed    bool
}

func (reader *clientAPIHTTPFinalProbeReader) Read(destination []byte) (int, error) {
	if len(reader.remaining) != 0 {
		count := copy(destination, reader.remaining)
		reader.remaining = reader.remaining[count:]
		return count, nil
	}
	reader.probedEOF = true
	return 0, io.EOF
}

func (reader *clientAPIHTTPFinalProbeReader) Close() error { reader.closed = true; return nil }

type clientAPIHTTPErrorAfterBytesReader struct {
	remaining []byte
	err       error
}

func (reader *clientAPIHTTPErrorAfterBytesReader) Read(destination []byte) (int, error) {
	if len(reader.remaining) != 0 {
		count := copy(destination, reader.remaining)
		reader.remaining = reader.remaining[count:]
		return count, nil
	}
	return 0, reader.err
}

func (reader *clientAPIHTTPErrorAfterBytesReader) Close() error { return nil }

type errReader struct{ err error }

func (reader errReader) Read([]byte) (int, error) { return 0, reader.err }

// A message whose sealed body cannot be opened while the key provider is down is a
// plain 503 unavailable: the device retries, and the body names no key or tenant.
func TestClientAPIUnavailableKeyIs503(t *testing.T) {
	const tenantText = "7d0c2a9e-4b1f-4c8e-9a3d-5e6f7a8b9c0d"
	store := &clientProjectionStoreFake{readErr: fmt.Errorf("open body of tenant %s: %w", tenantText, tenantkeys.ErrUnavailable)}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(91)}, &clientAttachmentIssuer{})
	handler := sessionauth.Middleware(clientAPIHTTPVerifier{principal: clientAPIHTTPPrincipal(t)}, sessionauth.NewSequenceWindow())(
		newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/messages/"+base64.RawURLEncoding.EncodeToString([]byte("<sealed@example.test>")), nil))
	assertClientAPIProblem(t, response, http.StatusServiceUnavailable, ProblemUnavailable)
	body := strings.ToLower(response.Body.String())
	for _, leak := range []string{tenantText, "tenant", "key", "seal"} {
		if strings.Contains(body, leak) {
			t.Fatalf("problem body %q names %q", body, leak)
		}
	}
}
