package clientapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestNotificationPolicyWireIsClosedAndOpaque(t *testing.T) {
	mailbox := identity.LogicalMailboxID(bytes32(7))
	request := NotificationPolicyUpdateRequest{LogicalMailboxID: &mailbox, Mode: NotificationPolicySenderSubject, ExpectedVersion: 3, IdempotencyKey: "retry-1"}
	raw, err := EncodeNotificationPolicyUpdateRequestV1(request)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeNotificationPolicyUpdateRequestV1(raw)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.LogicalMailboxID == nil || decoded.Mode != request.Mode || decoded.ExpectedVersion != request.ExpectedVersion || decoded.IdempotencyKey != request.IdempotencyKey || decoded.Clear {
		t.Fatalf("decoded = %#v", decoded)
	}
	if string(raw) == "" || !contains(raw, base64.RawURLEncoding.EncodeToString(mailbox.Bytes())) {
		t.Fatal("logical mailbox was not encoded opaquely")
	}
	for _, bad := range []NotificationPolicyUpdateRequest{
		{Mode: "unknown", ExpectedVersion: 1, IdempotencyKey: "x"},
		{Mode: NotificationPolicyRichPreview, ExpectedVersion: 0, IdempotencyKey: "x"},
		{Mode: NotificationPolicyRichPreview, ExpectedVersion: 1, IdempotencyKey: ""},
		{Mode: NotificationPolicyRichPreview, ExpectedVersion: 1, Clear: true, IdempotencyKey: "x"},
	} {
		if _, err := EncodeNotificationPolicyUpdateRequestV1(bad); err == nil {
			t.Fatalf("accepted invalid request %#v", bad)
		}
	}
}

func TestNotificationPolicyHTTPRequiresCurrentPrincipalAndSupportsReadUpdateClear(t *testing.T) {
	mailbox := identity.LogicalMailboxID(bytes32(9))
	service := &policyRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t), result: NotificationPolicyResult{Mode: NotificationPolicyRichPreview, Version: 1, ScopeVersion: 1}}
	readBody, _ := EncodeNotificationPolicyReadRequestV1(NotificationPolicyReadRequest{LogicalMailboxID: &mailbox})
	request := httptest.NewRequest(http.MethodPost, "/v1/notifications/policy/read", bytes.NewReader(readBody))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	policyHTTPHandler(service).ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.readCalls != 1 {
		t.Fatalf("read status=%d calls=%d body=%s", response.Code, service.readCalls, response.Body.String())
	}

	update, _ := EncodeNotificationPolicyUpdateRequestV1(NotificationPolicyUpdateRequest{LogicalMailboxID: &mailbox, Mode: NotificationPolicyOff, ExpectedVersion: 1, IdempotencyKey: "off-1"})
	request = httptest.NewRequest(http.MethodPut, "/v1/notifications/policy", bytes.NewReader(update))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	policyHTTPHandler(service).ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.updateCalls != 1 {
		t.Fatalf("update status=%d calls=%d body=%s", response.Code, service.updateCalls, response.Body.String())
	}

	clear, _ := EncodeNotificationPolicyUpdateRequestV1(NotificationPolicyUpdateRequest{LogicalMailboxID: &mailbox, Clear: true, ExpectedVersion: 2, IdempotencyKey: "clear-1"})
	request = httptest.NewRequest(http.MethodPut, "/v1/notifications/policy", bytes.NewReader(clear))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	policyHTTPHandler(service).ServeHTTP(response, request)
	if response.Code != http.StatusOK || service.updateCalls != 2 || !service.last.Clear {
		t.Fatalf("clear status=%d calls=%d request=%#v", response.Code, service.updateCalls, service.last)
	}
}

func TestNotificationPolicyHTTPMapsStaleAndIdempotencyConflicts(t *testing.T) {
	service := &policyRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t), err: serviceProblem(ProblemConflict)}
	request := httptest.NewRequest(http.MethodPut, "/v1/notifications/policy", bytes.NewReader(mustPolicyUpdate(t, NotificationPolicyUpdateRequest{Mode: NotificationPolicyGeneric, ExpectedVersion: 1, IdempotencyKey: "x"})))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	policyHTTPHandler(service).ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

type policyRouteService struct {
	*clientAPIHTTPServiceSpy
	result                 NotificationPolicyResult
	err                    error
	readCalls, updateCalls int
	last                   NotificationPolicyUpdateRequest
}

func policyHTTPHandler(service HTTPService) http.Handler {
	return sessionauth.Middleware(clientAPIHTTPVerifier{principal: clientAPIHTTPPrincipalForPolicy()}, sessionauth.NewSequenceWindow())(newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady}))
}
func clientAPIHTTPPrincipalForPolicy() sessionauth.Principal {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000801")
	client, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	node, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000803")
	return sessionauth.Principal{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: 2}
}
func (service *policyRouteService) ReadNotificationPolicy(context.Context, sessionauth.Principal, NotificationPolicyReadRequest) (NotificationPolicyResult, error) {
	service.readCalls++
	return service.result, service.err
}
func (service *policyRouteService) UpdateNotificationPolicy(_ context.Context, _ sessionauth.Principal, request NotificationPolicyUpdateRequest) (NotificationPolicyResult, error) {
	service.updateCalls++
	service.last = request
	return service.result, service.err
}

func bytes32(v byte) []byte {
	result := make([]byte, 32)
	for i := range result {
		result[i] = v
	}
	return result
}
func contains(raw []byte, value string) bool {
	return string(raw) != "" && len(value) > 0 && string(raw) != value && indexOf(string(raw), value) >= 0
}
func indexOf(value, needle string) int {
	for i := 0; i+len(needle) <= len(value); i++ {
		if value[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}
func mustPolicyUpdate(t *testing.T, value NotificationPolicyUpdateRequest) []byte {
	t.Helper()
	raw, err := EncodeNotificationPolicyUpdateRequestV1(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
