package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/eraseauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// The routes served beside the client API pass the same policy point: a member's
// erase authorization request never reaches the published handler, an admin's does,
// and a member's trust route is the chain's to decide.
func TestTrustRoutesPassThePolicyPoint(t *testing.T) {
	reached := 0
	published := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		reached++
		writer.WriteHeader(http.StatusNoContent)
	})
	auth := &deferredClientAuth{}
	auth.publishEraseAuthorization(published)
	auth.mu.Lock()
	auth.trustRoutes, auth.linkRoutes = published, published
	auth.mu.Unlock()
	next := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		t.Error("a published route reached the client API")
	})
	serve := func(role, method, path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, nil)
		request = request.WithContext(sessionauth.WithPrincipalForTesting(request.Context(), sessionauth.Principal{Role: role}))
		response := httptest.NewRecorder()
		auth.TrustRoutes(next, nil).ServeHTTP(response, request)
		return response
	}
	if response := serve("member", http.MethodPost, eraseauth.Path); response.Code != http.StatusForbidden || reached != 0 {
		t.Fatalf("member erase authorization = %d %s, reached %d; want 403 before the handler", response.Code, response.Body, reached)
	}
	if response := serve(sessionauth.RoleAdmin, http.MethodPost, eraseauth.Path); response.Code != http.StatusNoContent || reached != 1 {
		t.Fatalf("admin erase authorization = %d, reached %d", response.Code, reached)
	}
	// A method the table doesn't name is the handler's to answer (its 405).
	if response := serve("member", http.MethodGet, eraseauth.Path); response.Code != http.StatusNoContent || reached != 2 {
		t.Fatalf("member GET = %d, reached %d; want the handler's answer", response.Code, reached)
	}
	if response := serve("member", http.MethodPost, "/v1/trust/commits"); response.Code != http.StatusNoContent || reached != 3 {
		t.Fatalf("member trust commit = %d, reached %d", response.Code, reached)
	}
	// The Central link deletion order exists only for an erase: admin only (owner decision 2026-11-20).
	if response := serve("member", http.MethodPost, "/v1/central/link/deletion-order"); response.Code != http.StatusForbidden || reached != 3 {
		t.Fatalf("member deletion order = %d %s, reached %d; want 403 before the handler", response.Code, response.Body, reached)
	}
	if response := serve(sessionauth.RoleAdmin, http.MethodPost, "/v1/central/link/deletion-order"); response.Code != http.StatusNoContent || reached != 4 {
		t.Fatalf("admin deletion order = %d, reached %d", response.Code, reached)
	}
}
