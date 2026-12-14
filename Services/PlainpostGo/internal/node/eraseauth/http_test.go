package eraseauth

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	protocol "github.com/allhappy-labs/plainpost/services/protocol/eraseauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
)

var testNow = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)

func testKeys(t *testing.T) accounttrust.NodeKeys {
	t.Helper()
	nodeID, err := identity.ParseDeviceID("6f1c5d2e-8a3b-4c7d-9e0f-1a2b3c4d5e6f")
	if err != nil {
		t.Fatal(err)
	}
	keys := accounttrust.NodeKeys{NodeID: nodeID}
	keys.SigningScalar[31] = 7
	keys.AgreementScalar[31] = 9
	return keys
}

func testPrincipal(t *testing.T, nodeID identity.DeviceID) sessionauth.Principal {
	t.Helper()
	accountID, err := identity.ParseAccountID("10000000-0000-4000-8000-000000000901")
	if err != nil {
		t.Fatal(err)
	}
	clientID, err := identity.ParseDeviceID("20000000-0000-4000-8000-000000000902")
	if err != nil {
		t.Fatal(err)
	}
	return sessionauth.Principal{AccountID: accountID, ClientID: clientID, NodeID: nodeID, Role: "admin"}
}

// TestVectorEraseAuthorizationRoutes reads the route's vectors
// (fixtures/erase-authorization-v1.json routeCases): an admin device gets an
// authorization naming it, a member device is refused.
func TestVectorEraseAuthorizationRoutes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-sync-v1", "fixtures", "erase-authorization-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		RouteCases []struct {
			Name, Role, Category string
			Status               int
		}
	}
	if err := json.Unmarshal(raw, &file); err != nil || len(file.RouteCases) != 2 {
		t.Fatalf("route cases: %d, %v", len(file.RouteCases), err)
	}
	keys := testKeys(t)
	handler := NewHTTPHandler(keys, func() time.Time { return testNow })
	for _, item := range file.RouteCases {
		principal := testPrincipal(t, keys.NodeID)
		principal.Role = item.Role
		response := serve(t, handler, &principal, http.MethodPost, Path, "application/json", requestBody)
		if item.Status != http.StatusOK {
			expectProblem(t, item.Name, response, item.Status, clientapi.NodeSyncProblem(item.Category))
			continue
		}
		if response.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", item.Name, response.Code, response.Body)
		}
		authorization, err := protocol.Verify(response.Body.Bytes(), keys.NodeID, linkwire.NodeSigningKeyDigest(keys.SigningPublic()), testNow)
		if err != nil || authorization.RequesterDeviceID != principal.ClientID {
			t.Fatalf("%s: %+v, %v", item.Name, authorization, err)
		}
	}
}

const requestBody = `{"kind":"node-account.erase-authorization-request.v1"}`

func serve(t *testing.T, handler http.Handler, principal *sessionauth.Principal, method, target, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if principal != nil {
		request = request.WithContext(sessionauth.WithPrincipalForTesting(request.Context(), *principal))
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func expectProblem(t *testing.T, what string, response *httptest.ResponseRecorder, status int, category clientapi.NodeSyncProblem) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("%s = %d %s; want %d", what, response.Code, response.Body, status)
	}
	problem, err := clientapi.DecodeProblemV1(response.Body.Bytes())
	if err != nil || problem.Category != category || problem.Reason != "" || response.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("%s problem = %s (%s), %v; want %s", what, response.Body, response.Header().Get("Content-Type"), err, category)
	}
}

func TestEraseAuthorizationNeedsAnAdminDevice(t *testing.T) {
	keys := testKeys(t)
	handler := NewHTTPHandler(keys, func() time.Time { return testNow })
	// No principal: what the session middleware leaves for a non-member.
	expectProblem(t, "no principal", serve(t, handler, nil, http.MethodPost, Path, "application/json", requestBody), http.StatusForbidden, clientapi.ProblemUnauthorized)
	// A principal admitted for another Node is not this Node's member.
	other, _ := identity.ParseDeviceID("6f1c5d2e-8a3b-4c7d-9e0f-1a2b3c4d5e70")
	stranger := testPrincipal(t, other)
	expectProblem(t, "another node's principal", serve(t, handler, &stranger, http.MethodPost, Path, "application/json", requestBody), http.StatusForbidden, clientapi.ProblemUnauthorized)
}

func TestEraseAuthorizationRouteShape(t *testing.T) {
	keys := testKeys(t)
	handler := NewHTTPHandler(keys, func() time.Time { return testNow })
	principal := testPrincipal(t, keys.NodeID)
	if !IsRoute(Path) || Path != "/v1/account/erase-authorization" || IsRoute(Path+"/") || IsRoute("/v1/account/data-export") {
		t.Fatal("IsRoute")
	}
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		response := serve(t, handler, &principal, method, Path, "application/json", requestBody)
		expectProblem(t, method, response, http.StatusMethodNotAllowed, clientapi.ProblemInvalidRequest)
		if response.Header().Get("Allow") != http.MethodPost {
			t.Fatalf("%s Allow = %q", method, response.Header().Get("Allow"))
		}
	}
	for name, body := range map[string]string{
		"empty":          "",
		"empty object":   `{}`,
		"extra member":   `{"kind":"node-account.erase-authorization-request.v1","nodeID":"x"}`,
		"another kind":   `{"kind":"node-account.erase-authorization.v1"}`,
		"whitespace":     `{ "kind":"node-account.erase-authorization-request.v1"}`,
		"trailing value": requestBody + `{}`,
		"newline":        requestBody + "\n",
		"too large":      `{"kind":"` + strings.Repeat("x", 64<<10) + `"}`,
	} {
		expectProblem(t, name, serve(t, handler, &principal, http.MethodPost, Path, "application/json", body), http.StatusBadRequest, clientapi.ProblemInvalidRequest)
	}
	expectProblem(t, "query", serve(t, handler, &principal, http.MethodPost, Path+"?x=1", "application/json", requestBody), http.StatusBadRequest, clientapi.ProblemInvalidRequest)
	expectProblem(t, "empty query", serve(t, handler, &principal, http.MethodPost, Path+"?", "application/json", requestBody), http.StatusBadRequest, clientapi.ProblemInvalidRequest)
	for _, contentType := range []string{"", "text/plain", "application/json; charset=utf-8"} {
		expectProblem(t, "content type "+contentType, serve(t, handler, &principal, http.MethodPost, Path, contentType, requestBody), http.StatusUnsupportedMediaType, clientapi.ProblemInvalidRequest)
	}
	expectProblem(t, "another path", serve(t, handler, &principal, http.MethodPost, "/v1/account/erase", "application/json", requestBody), http.StatusNotFound, clientapi.ProblemInvalidRequest)

	response := serve(t, handler, &principal, http.MethodPost, Path, "application/json", requestBody)
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("answer = %d %v %s", response.Code, response.Header(), response.Body)
	}
	// A refusal is not cached either.
	if refused := serve(t, handler, &principal, http.MethodGet, Path, "", ""); refused.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("refusal Cache-Control = %q", refused.Header().Get("Cache-Control"))
	}
}

func TestEraseAuthorizationIsSignedByThisNode(t *testing.T) {
	keys := testKeys(t)
	clock := testNow.Add(300 * time.Millisecond)
	handler := NewHTTPHandler(keys, func() time.Time { return clock })
	principal := testPrincipal(t, keys.NodeID)
	response := serve(t, handler, &principal, http.MethodPost, Path, "application/json", requestBody)
	if response.Code != http.StatusOK {
		t.Fatalf("answer = %d %s", response.Code, response.Body)
	}
	got, err := protocol.Verify(response.Body.Bytes(), keys.NodeID, linkwire.NodeSigningKeyDigest(keys.SigningPublic()), testNow.Add(time.Minute))
	if err != nil {
		t.Fatalf("Verify = %v (%s)", err, response.Body)
	}
	if got.NodeID != keys.NodeID || !got.IssuedAt.Equal(testNow) || !got.ExpiresAt.Equal(testNow.Add(protocol.Lifetime)) || !bytes.Equal(got.SigningKey, keys.SigningPublic()) {
		t.Fatalf("authorization = %+v", got)
	}
	// Each answer is a fresh authorization.
	again := serve(t, handler, &principal, http.MethodPost, Path, "application/json", requestBody)
	second, err := protocol.Verify(again.Body.Bytes(), keys.NodeID, linkwire.NodeSigningKeyDigest(keys.SigningPublic()), testNow.Add(time.Minute))
	if err != nil || second.Nonce == got.Nonce {
		t.Fatalf("second authorization = %+v, %v", second, err)
	}
	// Another Node's keys sign another document, which this Node's ID and
	// digest refuse.
	other := testKeys(t)
	other.NodeID, _ = identity.ParseDeviceID("6f1c5d2e-8a3b-4c7d-9e0f-1a2b3c4d5e70")
	other.SigningScalar[31] = 8
	otherPrincipal := testPrincipal(t, other.NodeID)
	foreign := serve(t, NewHTTPHandler(other, func() time.Time { return clock }), &otherPrincipal, http.MethodPost, Path, "application/json", requestBody)
	if _, err := protocol.Verify(foreign.Body.Bytes(), keys.NodeID, linkwire.NodeSigningKeyDigest(keys.SigningPublic()), testNow.Add(time.Minute)); !errors.Is(err, protocol.ErrInvalid) {
		t.Fatalf("another node's authorization = %v; want ErrInvalid", err)
	}
}

// A Node whose keys can't sign answers unavailable, and nothing is logged
// at Info or above on any path.
func TestEraseAuthorizationUnavailableAndQuiet(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	broken := testKeys(t)
	broken.SigningScalar = [32]byte{}
	principal := testPrincipal(t, broken.NodeID)
	expectProblem(t, "unsigned", serve(t, NewHTTPHandler(broken, func() time.Time { return testNow }), &principal, http.MethodPost, Path, "application/json", requestBody), http.StatusServiceUnavailable, clientapi.ProblemUnavailable)
	keys := testKeys(t)
	handler := NewHTTPHandler(keys, func() time.Time { return testNow })
	serve(t, handler, &principal, http.MethodPost, Path, "application/json", requestBody)
	serve(t, handler, nil, http.MethodPost, Path, "application/json", requestBody)
	serve(t, handler, &principal, http.MethodGet, Path, "", "")
	if logs.Len() != 0 {
		t.Fatalf("logged at Info or above: %s", logs.String())
	}
}
