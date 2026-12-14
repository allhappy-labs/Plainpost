package clientapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar/wire/wiretest"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

const calendarProtocolRoot = "../../../../../Protocol/node-calendar-v1/"

type calendarContractRoute struct {
	Method    string `json:"method"`
	Path      string `json:"path"`
	Request   string `json:"request"`
	Result    string `json:"result"`
	BodyLimit int    `json:"bodyLimit"`
}

// calendarContractRouteService answers every calendar route with the typed
// value decoded from the route's canonical result seed.
type calendarContractRouteService struct {
	*clientAPIHTTPServiceSpy
	t       *testing.T
	results map[string]string
	calls   int
}

func calendarContractResult[T any](s *calendarContractRouteService, family string) (T, error) {
	s.calls++
	var value T
	kind, _ := wiretest.Target(family)
	if err := decodeCalendarFamily([]byte(s.results[family]), kind, &value); err != nil {
		s.t.Fatalf("result seed %s: %v", family, err)
	}
	return value, nil
}

func (s *calendarContractRouteService) CalendarCapabilities(context.Context, sessionauth.Principal) (CalendarCapabilities, error) {
	return calendarContractResult[CalendarCapabilities](s, "capabilities")
}
func (s *calendarContractRouteService) CalendarConnections(context.Context, sessionauth.Principal) (CalendarConnectionsResult, error) {
	return calendarContractResult[CalendarConnectionsResult](s, "connectionsResult")
}
func (s *calendarContractRouteService) ConfigureCalendar(context.Context, sessionauth.Principal, CalendarConnectionCommand) (CalendarConnectionResult, error) {
	return calendarContractResult[CalendarConnectionResult](s, "connectionResult")
}
func (s *calendarContractRouteService) DisconnectCalendar(context.Context, sessionauth.Principal, CalendarDisconnectCommand) (CalendarConnectionResult, error) {
	return calendarContractResult[CalendarConnectionResult](s, "connectionResult")
}
func (s *calendarContractRouteService) CalendarWindow(context.Context, sessionauth.Principal, CalendarWindowRequest) (CalendarWindowResult, error) {
	return calendarContractResult[CalendarWindowResult](s, "windowResult")
}
func (s *calendarContractRouteService) CalendarEvent(context.Context, sessionauth.Principal, CalendarEventRequest) (CalendarEventResult, error) {
	return calendarContractResult[CalendarEventResult](s, "eventResult")
}
func (s *calendarContractRouteService) CalendarInvitations(context.Context, sessionauth.Principal, CalendarInvitationReadRequest) (CalendarInvitationReadResult, error) {
	return calendarContractResult[CalendarInvitationReadResult](s, "invitationReadResult")
}
func (s *calendarContractRouteService) SubmitCalendar(context.Context, sessionauth.Principal, CalendarCommandRequest) (CalendarCommandResult, error) {
	return calendarContractResult[CalendarCommandResult](s, "commandResult")
}
func (s *calendarContractRouteService) CalendarReceipts(context.Context, sessionauth.Principal, CalendarOperationReadRequest) (CalendarOperationReadResult, error) {
	return calendarContractResult[CalendarOperationReadResult](s, "operationReadResult")
}

// TestCalendarContractRouteBodies sends every shared request vector through its
// authenticated HTTP route: accepted bodies reach the service and return the
// canonical result family; rejected or oversized bodies never reach it.
func TestCalendarContractRouteBodies(t *testing.T) {
	fixture, err := os.ReadFile(calendarProtocolRoot + "fixtures/protocol-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Families map[string]string       `json:"families"`
		Routes   []calendarContractRoute `json:"routes"`
		Cases    []wiretest.Case         `json:"cases"`
	}
	if err := json.Unmarshal(fixture, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Routes) != 9 {
		t.Fatalf("route table = %d routes", len(vectors.Routes))
	}
	service := &calendarContractRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t), t: t, results: vectors.Families}
	exercised := 0
	for _, route := range vectors.Routes {
		send := func(body []byte) *httptest.ResponseRecorder {
			request := httptest.NewRequest(route.Method, route.Path, bytes.NewReader(body))
			if route.Method == "POST" {
				request.Header.Set("Content-Type", "application/json")
			}
			response := httptest.NewRecorder()
			// A fresh session window per request: each vector is its own signed request.
			policyHTTPHandler(service).ServeHTTP(response, request)
			return response
		}
		checkResult := func(name string, response *httptest.ResponseRecorder) {
			t.Helper()
			if response.Code != 200 || response.Body.String() != vectors.Families[route.Result] {
				t.Errorf("%s %s: status=%d body is not the canonical %s", route.Path, name, response.Code, route.Result)
			}
		}
		if route.Request == "" {
			checkResult("empty body", send(nil))
			exercised++
			continue
		}
		for _, c := range vectors.Cases {
			if c.Family != route.Request && !(route.Request == "connectionRequest" && c.Family == "caldavConnectionRequest") && !(route.Request == "commandRequest" && c.Family == "createCommandRequest") {
				continue
			}
			raw := wiretest.Expand(t, c)
			before := service.calls
			response := send(raw)
			exercised++
			switch {
			case len(raw) > route.BodyLimit:
				if response.Code == 200 || service.calls != before {
					t.Errorf("%s %s: oversized %d-byte body reached the service (status %d)", route.Path, c.Name, len(raw), response.Code)
				}
			case c.Expect == "accept":
				checkResult(c.Name, response)
			default:
				if response.Code != 400 || service.calls != before {
					t.Errorf("%s %s: rejected vector status=%d calls=%d", route.Path, c.Name, response.Code, service.calls-before)
				}
			}
		}
	}
	if exercised < 300 {
		t.Fatalf("route vectors exercised = %d", exercised)
	}
}
