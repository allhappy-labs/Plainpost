package clientapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestCalendarHTTPRequiresAuthenticationAndCapability(t *testing.T) {
	service := newClientAPIHTTPServiceSpy(t)
	handler := newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady})
	request := httptest.NewRequest("GET", "/v1/calendar/capabilities", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != 403 {
		t.Fatal(response.Code)
	}
	response = httptest.NewRecorder()
	policyHTTPHandler(service).ServeHTTP(response, request)
	if response.Code != 501 {
		t.Fatalf("missing capability status=%d", response.Code)
	}
}
func TestCalendarHTTPRoutes(t *testing.T) {
	service := &calendarRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t)}
	for _, route := range []struct{ method, path, body string }{
		{"GET", "/v1/calendar/capabilities", ""}, {"POST", "/v1/calendar/connections/read", `{"kind":"node-calendar.connections-request.v1"}`},
		{"POST", "/v1/calendar/operations/read", `{"kind":"node-calendar.operation-read-request.v1","operationIDs":["op-1"]}`},
	} {
		r := httptest.NewRequest(route.method, route.path, bytes.NewBufferString(route.body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		policyHTTPHandler(service).ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", route.path, w.Code, w.Body.String())
		}
	}
}

type calendarRouteService struct {
	*clientAPIHTTPServiceSpy
	CalendarService
}

func (*calendarRouteService) CalendarCapabilities(context.Context, sessionauth.Principal) (CalendarCapabilities, error) {
	return CalendarCapabilities{Version: 1, Enabled: true, Providers: []string{"google", "caldav"}}, nil
}
func (*calendarRouteService) CalendarConnections(context.Context, sessionauth.Principal) (CalendarConnectionsResult, error) {
	return CalendarConnectionsResult{Connections: []CalendarConnection{}}, nil
}
func (*calendarRouteService) CalendarReceipts(context.Context, sessionauth.Principal, CalendarOperationReadRequest) (CalendarOperationReadResult, error) {
	return CalendarOperationReadResult{Receipts: []CalendarReceipt{}, UnknownOperationIDs: []string{}}, nil
}

func TestCalendarHTTPRejectsWrongMethodDuplicateAndSizeLimits(t *testing.T) {
	s := &calendarRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t)}
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", "/v1/calendar/operations/read", "", 405},
		{"POST", "/v1/calendar/operations/read", `{"kind":"node-calendar.operation-read-request.v1","operationIDs":[],"operationIDs":["other"]}`, 400},
		{"POST", "/v1/calendar/operations/read", `{"kind":"node-calendar.operation-read-request.v1","operationIDs":[],"accountID":"other"}`, 400},
		{"POST", "/v1/calendar/commands", strings.Repeat("x", CalendarCommandBytes+1), 413},
		{"POST", "/v1/calendar/connections/configure", strings.Repeat("x", CalendarConnectionBytes+1), 413},
		{"POST", "/v1/calendar/window?accountID=other", "{}", 400},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		policyHTTPHandler(s).ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s: got %d want %d", tc.path, w.Code, tc.status)
		}
	}
}
func TestCalendarHTTPChangedBodyReplayRejectedBySession(t *testing.T) {
	s := &calendarRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t)}
	handler := sessionauth.Middleware(calendarDigestVerifier{}, sessionauth.NewSequenceWindow())(newTestHTTPHandler(HTTPDependencies{Service: s, ClientAPIReady: clientAPIHTTPReady}))
	for index, body := range []string{`{"kind":"node-calendar.operation-read-request.v1","operationIDs":["a"]}`, `{"kind":"node-calendar.operation-read-request.v1","operationIDs":["b"]}`} {
		r := httptest.NewRequest("POST", "/v1/calendar/operations/read", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		want := 200
		if index == 1 {
			want = 409
		}
		if w.Code != want {
			t.Fatal("body digest replay", w.Code, w.Body.String())
		}
	}
}

type calendarDigestVerifier struct{}

func (calendarDigestVerifier) Verify(r *http.Request, body []byte) (sessionauth.Principal, uint64, [32]byte, error) {
	return clientAPIHTTPPrincipalForPolicy(), 1, sha256.Sum256(append([]byte(r.Method+r.URL.Path), body...)), nil
}

func TestCalendarHTTPUsesCalendarProblemFamily(t *testing.T) {
	s := &calendarRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t)}
	r := httptest.NewRequest("POST", "/v1/calendar/commands", strings.NewReader("{}"))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	policyHTTPHandler(s).ServeHTTP(w, r)
	if w.Code != 400 || w.Body.String() != `{"category":"invalid_request","kind":"node-calendar.problem.v1"}` {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestCalendarHTTPAllDeferredRoutesAreWired(t *testing.T) {
	raw, err := os.ReadFile("../../../../../Protocol/node-calendar-v1/fixtures/protocol-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct{ Families map[string]string }
	if err = json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, fixture string }{
		{"connections/configure", "connectionRequest"}, {"connections/disconnect", "disconnectRequest"},
		{"window", "windowRequest"}, {"event", "eventRequest"},
		{"invitations", "invitationReadRequest"}, {"commands", "commandRequest"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			s := &calendarDeferredRouteService{calendarRouteService: &calendarRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t)}}
			r := httptest.NewRequest("POST", "/v1/calendar/"+tc.path, strings.NewReader(vectors.Families[tc.fixture]))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			policyHTTPHandler(s).ServeHTTP(w, r)
			if w.Code != 503 || s.calls != 1 {
				t.Fatal("route did not reach calendar capability", w.Code, s.calls, w.Body.String())
			}
		})
	}
}

type calendarDeferredRouteService struct {
	*calendarRouteService
	calls int
}

func (s *calendarDeferredRouteService) ConfigureCalendar(context.Context, sessionauth.Principal, CalendarConnectionCommand) (CalendarConnectionResult, error) {
	s.calls++
	return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
}
func (s *calendarDeferredRouteService) DisconnectCalendar(context.Context, sessionauth.Principal, CalendarDisconnectCommand) (CalendarConnectionResult, error) {
	s.calls++
	return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
}
func (s *calendarDeferredRouteService) CalendarWindow(context.Context, sessionauth.Principal, CalendarWindowRequest) (CalendarWindowResult, error) {
	s.calls++
	return CalendarWindowResult{}, serviceProblem(ProblemUnavailable)
}
func (s *calendarDeferredRouteService) CalendarEvent(context.Context, sessionauth.Principal, CalendarEventRequest) (CalendarEventResult, error) {
	s.calls++
	return CalendarEventResult{}, serviceProblem(ProblemUnavailable)
}
func (s *calendarDeferredRouteService) CalendarInvitations(context.Context, sessionauth.Principal, CalendarInvitationReadRequest) (CalendarInvitationReadResult, error) {
	s.calls++
	return CalendarInvitationReadResult{}, serviceProblem(ProblemUnavailable)
}
func (s *calendarDeferredRouteService) SubmitCalendar(context.Context, sessionauth.Principal, CalendarCommandRequest) (CalendarCommandResult, error) {
	s.calls++
	return CalendarCommandResult{}, serviceProblem(ProblemUnavailable)
}

func TestCalendarHTTPCurrentAuthorityAccountScopeAndRedaction(t *testing.T) {
	for _, tc := range []struct {
		name           string
		stale, foreign bool
		status         int
	}{
		{"redacted", false, false, 200}, {"stale", true, false, 409}, {"foreign", false, true, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := calendarTestService()
			p := clientAPIHTTPPrincipalForPolicy()
			conn := calendar.Connection{ID: "10000000-0000-4000-8000-000000000001", Account: p.AccountID, Generation: 1, Kind: "google", Endpoint: "https://private.test/resource", Username: "private-login", Delivery: "google", Enabled: true}
			if tc.foreign {
				conn.Account = calendar.Connection{}.Account
			}
			runtime.calendar.Store = &calendarAPIStoreStub{connection: conn}
			service := &calendarRuntimeHTTPService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t), CalendarService: runtime}
			if tc.stale {
				p.TrustEpoch++
			}
			handler := sessionauth.Middleware(clientAPIHTTPVerifier{principal: p}, sessionauth.NewSequenceWindow())(newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady}))
			r := httptest.NewRequest("POST", "/v1/calendar/connections/read", strings.NewReader(`{"kind":"node-calendar.connections-request.v1"}`))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatal(w.Code, w.Body.String())
			}
			for _, secret := range []string{"private.test", "private-login", "provider-private", "accountID", "providerID"} {
				if strings.Contains(w.Body.String(), secret) {
					t.Fatal("response leaked provider coordinates")
				}
			}
		})
	}
}

type calendarRuntimeHTTPService struct {
	*clientAPIHTTPServiceSpy
	CalendarService
}
