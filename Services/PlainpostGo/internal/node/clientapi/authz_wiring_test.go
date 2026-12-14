package clientapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/authz"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// handlerRoutes are the table's routes NewHTTPHandler serves itself; the trust, Central
// link and erase authorization routes are served beside it (AuthorizeHTTP).
func handlerRoutes(t *testing.T) []authz.Route {
	t.Helper()
	var routes []authz.Route
	for _, route := range authz.Routes {
		if route.Family != authz.FamilyNodeSync && route.Family != authz.FamilyCalendar {
			continue
		}
		if route.Pattern == "/v1/account/erase-authorization" {
			continue
		}
		routes = append(routes, route)
	}
	if len(routes) < 50 {
		t.Fatalf("only %d client API routes in the table", len(routes))
	}
	return routes
}

func concretePath(pattern string) string {
	segments := strings.Split(pattern, "/")
	for index, segment := range segments {
		if strings.HasPrefix(segment, "{") {
			segments[index] = "x"
		}
	}
	return strings.Join(segments, "/")
}

func servePolicyRequest(t *testing.T, principal sessionauth.Principal, service HTTPService, method, path string, body *readTrackingBody) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, body)
	if method != http.MethodGet {
		request.Header.Set("Content-Type", "application/json")
	}
	request = request.WithContext(sessionauth.WithPrincipalForTesting(request.Context(), principal))
	response := httptest.NewRecorder()
	newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady}).ServeHTTP(response, request)
	return response
}

func refusedByPolicy(response *httptest.ResponseRecorder) bool {
	if response.Code != http.StatusForbidden {
		return false
	}
	return strings.Contains(response.Body.String(), `"category":"unauthorized"`)
}

// TestPolicyPointDecidesEveryRouteBeforeItsHandler runs every client API route of the
// table as a member and as an admin: what the matrix refuses is a 403 unauthorized in
// the route's problem family, before the body is read; what it allows reaches the
// route (whatever the route then answers).
func TestPolicyPointDecidesEveryRouteBeforeItsHandler(t *testing.T) {
	member := clientAPIHTTPPrincipal(t)
	member.Role = "member"
	admin := clientAPIHTTPPrincipal(t)
	admin.Role = sessionauth.RoleAdmin
	for _, route := range handlerRoutes(t) {
		for _, principal := range []sessionauth.Principal{member, admin} {
			name := route.Method + " " + route.Pattern + " as " + principal.Role
			spy := &installationOperationSpy{mailModeHTTPServiceSpy: newMailModeHTTPServiceSpy(t)}
			body := &readTrackingBody{reader: strings.NewReader("{}")}
			if route.Method == http.MethodGet {
				body.reader = strings.NewReader("")
			}
			response := servePolicyRequest(t, principal, spy, route.Method, concretePath(route.Pattern), body)
			allowed := authz.Decide(authz.Device(principal), route.Act, authz.Resource{})
			if allowed {
				if refusedByPolicy(response) {
					t.Errorf("%s: refused (%s), the matrix allows %s", name, response.Body, route.Act)
				}
				continue
			}
			if !refusedByPolicy(response) || body.read || spy.erases+spy.backups != 0 {
				t.Errorf("%s = %d %s, body read %v, reached %d; want a 403 unauthorized before the route", name, response.Code, response.Body, body.read, spy.erases+spy.backups)
				continue
			}
			if got := response.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("%s: Cache-Control = %q", name, got)
			}
			wantType := "application/problem+json"
			if route.Family == authz.FamilyCalendar {
				wantType = "application/json"
			}
			if got := response.Header().Get("Content-Type"); got != wantType {
				t.Errorf("%s: Content-Type = %q, want %q", name, got, wantType)
			}
		}
	}
}

// The admin-only acts are exactly export, backup and erase among the client API's
// routes (team-foundations design §2.4, owner decision 2026-11-20); erase-schedule
// cancel stays open to any member.
func TestMembersAreRefusedOnlyTheAdminOnlyRoutes(t *testing.T) {
	member := authz.Device(sessionauth.Principal{Role: "member"})
	var refused []string
	for _, route := range handlerRoutes(t) {
		if !authz.Decide(member, route.Act, authz.Resource{}) {
			refused = append(refused, route.Method+" "+route.Pattern)
		}
	}
	want := []string{"GET /v1/account/data-export", "POST /v1/operations/backup", "POST /v1/operations/erase"}
	if strings.Join(refused, ",") != strings.Join(want, ",") {
		t.Fatalf("member refusals = %v, want %v", refused, want)
	}
}

// A request the table has no route for keeps no authority: the dispatch answers it
// as before (here 405 and 404) for an admin and a member alike.
func TestPolicyPointLeavesUnknownRequestsToTheDispatch(t *testing.T) {
	for _, role := range []string{"member", sessionauth.RoleAdmin} {
		principal := clientAPIHTTPPrincipal(t)
		principal.Role = role
		spy := &installationOperationSpy{mailModeHTTPServiceSpy: newMailModeHTTPServiceSpy(t)}
		wrongMethod := servePolicyRequest(t, principal, spy, http.MethodGet, "/v1/operations/erase", &readTrackingBody{reader: strings.NewReader("")})
		assertClientAPIProblem(t, wrongMethod, http.StatusMethodNotAllowed, ProblemInvalidRequest)
		unknown := servePolicyRequest(t, principal, spy, http.MethodPost, "/v1/operations/unknown", &readTrackingBody{reader: strings.NewReader("{}")})
		assertClientAPIProblem(t, unknown, http.StatusNotFound, ProblemInvalidRequest)
		if spy.erases != 0 {
			t.Fatalf("%s: an unknown request reached erase", role)
		}
	}
	got, ok := authorizeRoute(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/operations/unknown", nil), clientAPIHTTPPrincipal(t))
	if !ok || got != (sessionauth.Principal{}) {
		t.Fatalf("unknown route = %#v %v; want no principal, dispatched", got, ok)
	}
}

func TestAuthorizeHTTPDecidesTheRoutesBesideTheHandler(t *testing.T) {
	serve := func(role string) *httptest.ResponseRecorder {
		principal := clientAPIHTTPPrincipal(t)
		principal.Role = role
		request := httptest.NewRequest(http.MethodPost, "/v1/account/erase-authorization", strings.NewReader("{}"))
		request = request.WithContext(sessionauth.WithPrincipalForTesting(request.Context(), principal))
		response := httptest.NewRecorder()
		if AuthorizeHTTP(response, request) {
			response.WriteHeader(http.StatusTeapot)
		}
		return response
	}
	assertClientAPIProblem(t, serve("member"), http.StatusForbidden, ProblemUnauthorized)
	if got := serve(sessionauth.RoleAdmin).Code; got != http.StatusTeapot {
		t.Fatalf("admin = %d, want passed on", got)
	}
	// Trust transitions are the chain's to decide: a member's commit goes on.
	request := httptest.NewRequest(http.MethodPost, "/v1/trust/commits", nil)
	request = request.WithContext(sessionauth.WithPrincipalForTesting(request.Context(), clientAPIHTTPPrincipal(t)))
	if !AuthorizeHTTP(httptest.NewRecorder(), request) {
		t.Fatal("a member's trust commit was refused by the policy point")
	}
	// Without a principal the handler answers itself.
	if !AuthorizeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/operations/erase", nil)) {
		t.Fatal("a request without a principal was answered by the policy point")
	}
}
