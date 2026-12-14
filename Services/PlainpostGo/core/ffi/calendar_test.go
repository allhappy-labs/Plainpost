package ffi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// fakeCalendarEngine records each call and answers what answer says.
type fakeCalendarEngine struct {
	route  api.CalendarRoute
	mu     sync.Mutex
	calls  []CalendarCall
	answer func(call CalendarCall) (api.Result, error)
}

func (e *fakeCalendarEngine) Answer(_ context.Context, call CalendarCall) (api.Result, error) {
	e.mu.Lock()
	e.calls = append(e.calls, call)
	e.mu.Unlock()
	if e.answer != nil {
		return e.answer(call)
	}
	return e.defaultAnswer(call)
}

func (e *fakeCalendarEngine) recorded() []CalendarCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.calls)
}

// fakeEvent is a well-formed event (the generated decoder refuses an empty time kind).
func fakeEvent(id, calendarID string) api.CalendarWireEvent {
	at := api.CalendarWireEventTime{Kind: api.CalendarWireTimeKindDateTime, Value: "2026-11-11T10:00:00", Timezone: "Europe/Berlin"}
	return api.CalendarWireEvent{ID: id, CalendarID: calendarID, Start: at, End: at}
}

// defaultAnswer answers each kind with a marker of the route: an event per account (at a time that interleaves the
// routes), a connection per account named for the route.
func (e *fakeCalendarEngine) defaultAnswer(call CalendarCall) (api.Result, error) {
	switch call.Kind {
	case api.CalendarAccessKind:
		return api.Result{CalendarAccessResult: &api.CalendarAccessResult{State: api.CalendarAccessStateReady}}, nil
	case api.CalendarConnectionsKind:
		out := &api.CalendarConnectionsResult{}
		for _, id := range call.AccountIDs {
			out.Accounts = append(out.Accounts, api.CalendarAccountConnections{AccountID: id,
				Connections: []api.CalendarWireConnection{{ID: string(e.route) + "-" + id, Kind: api.CalendarWireProviderGoogle,
					Delivery: api.CalendarWireDeliveryGoogle, Calendars: []api.CalendarWireCollection{}}}})
		}
		return api.Result{CalendarConnectionsResult: out}, nil
	case api.CalendarWindowKind:
		out := &api.CalendarWindowResult{}
		for i, id := range call.AccountIDs {
			// The window places events by their own times (resolveWindowEvents), so the times interleave the routes.
			start := time.Date(2026, 11, 11, 9+2*i, 0, 0, 0, time.UTC)
			if e.route == api.CalendarRouteNode {
				start = start.Add(time.Hour)
			}
			event := fakeEvent(string(e.route)+"-"+id, "cal")
			event.Start = api.CalendarWireEventTime{Kind: api.CalendarWireTimeKindDateTime, Value: start.Format(time.RFC3339), Timezone: "UTC"}
			event.End = api.CalendarWireEventTime{Kind: api.CalendarWireTimeKindDateTime, Value: start.Add(30 * time.Minute).Format(time.RFC3339), Timezone: "UTC"}
			out.Events = append(out.Events, api.CalendarWindowEvent{AccountID: id, Event: event})
			out.Accounts = append(out.Accounts, api.CalendarAccountState{AccountID: id})
		}
		return api.Result{CalendarWindowResult: out}, nil
	case api.CalendarRefreshKind:
		out := &api.CalendarRefreshResult{}
		for _, id := range call.AccountIDs {
			out.Accounts = append(out.Accounts, api.CalendarAccountState{AccountID: id})
		}
		return api.Result{CalendarRefreshResult: out}, nil
	case api.CalendarEventKind:
		return api.Result{CalendarEventResult: &api.CalendarEventResult{Event: fakeEvent(string(e.route), "cal")}}, nil
	case api.CalendarCommandKind:
		return api.Result{CalendarCommandResult: &api.CalendarCommandResult{Receipt: api.CalendarWireReceipt{OperationID: string(e.route),
			Owner: api.CalendarWireDeliveryEmail, Calendar: api.CalendarWireStepStatePending, Delivery: api.CalendarWireStepStateNotNeeded}}}, nil
	case api.CalendarCapabilitiesKind:
		return api.Result{CalendarCapabilitiesResult: &api.CalendarCapabilitiesResult{Providers: []api.CalendarWireProvider{}}}, nil
	}
	return api.Result{}, errors.New("the fake engine doesn't answer " + call.Kind)
}

// fakeCalendarLifecycle records the lifecycle calls.
type fakeCalendarLifecycle struct {
	mu        sync.Mutex
	busySteps int
	log       []string
}

func (l *fakeCalendarLifecycle) note(entry string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.log = append(l.log, entry)
}

func (l *fakeCalendarLifecycle) entries() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.log)
}

func (l *fakeCalendarLifecycle) Reset(_ context.Context, force bool) (func(string), error) {
	l.note("reset force=" + strconv.FormatBool(force))
	if l.busySteps > 0 && !force {
		return nil, &CalendarBusyError{Steps: l.busySteps}
	}
	return func(epoch string) { l.note("finish " + epoch) }, nil
}

func (l *fakeCalendarLifecycle) ResetAtOpen(_ context.Context, epoch string) error {
	l.note("resetAtOpen " + epoch)
	return nil
}

func (l *fakeCalendarLifecycle) Reopen() { l.note("reopen") }
func (l *fakeCalendarLifecycle) Close()  { l.note("close") }

type fakeSourceHook struct {
	mu    sync.Mutex
	calls []string
}

func (h *fakeSourceHook) OnSourceChange(_ context.Context, accountID string, from, to api.CalendarRoute) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, accountID+":"+string(from)+"→"+string(to))
	return nil
}

// withCalendar installs fake engines (nil: none for the route), lifecycle and source hook for one test, and puts
// the registries back after it.
func withCalendar(t *testing.T, node, direct *fakeCalendarEngine, lifecycle func(*core) CalendarLifecycle, source CalendarSourceHook) {
	t.Helper()
	savedEngines := calendarEngineOpeners
	savedLifecycle, savedSource := calendarLifecycleOpen, calendarSourceHookOpen
	t.Cleanup(func() {
		calendarEngineOpeners = savedEngines
		calendarLifecycleOpen, calendarSourceHookOpen = savedLifecycle, savedSource
	})
	calendarEngineOpeners = map[api.CalendarRoute]func(*core) (CalendarEngine, error){}
	if node != nil {
		node.route = api.CalendarRouteNode
		calendarEngineOpeners[api.CalendarRouteNode] = func(*core) (CalendarEngine, error) { return node, nil }
	}
	if direct != nil {
		direct.route = api.CalendarRouteDirect
		calendarEngineOpeners[api.CalendarRouteDirect] = func(*core) (CalendarEngine, error) { return direct, nil }
	}
	calendarLifecycleOpen = lifecycle
	calendarSourceHookOpen = nil
	if source != nil {
		calendarSourceHookOpen = func(*core) CalendarSourceHook { return source }
	}
}

// seedMailSources writes the four kinds of account the routing distinguishes: node_backed in node mode and in
// fallback, direct, and one without a source row (implicit Direct).
func seedMailSources(t *testing.T, handle int64) {
	t.Helper()
	logical := strings.Repeat("A", 43)
	seed := `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at) VALUES
  ('acc_node', 'node_backed', 'node', '00000000-0000-4000-8000-000000000001', '` + logical + `', 'google:1', 1, 0),
  ('acc_fallback', 'node_backed', 'fallback', '00000000-0000-4000-8000-000000000002', '` + logical + `', 'google:2', 3, 0),
  ('acc_direct', 'direct', NULL, NULL, NULL, NULL, 1, 0);`
	if err := lookup(handle).sync.store.ExecScript(context.Background(), seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func calendarCall(t *testing.T, handle int64, request string) api.ResponseEnvelope {
	t.Helper()
	return decodeResponse(t, Call(handle, []byte(`{"request":`+request+`}`)))
}

// calendarSubmittedNow is calendarCall for a submit-only request (ResetStore), answered on the caller's goroutine.
func calendarSubmittedNow(t *testing.T, handle int64, request string) api.ResponseEnvelope {
	t.Helper()
	return decodeResponse(t, callSubmitted(handle, []byte(`{"request":`+request+`}`)))
}

func calendarSubmitted(t *testing.T, handle int64, events *recorder, callID uint64, request string) api.ResponseEnvelope {
	t.Helper()
	submitJSON(handle, callID, `{"request":`+request+`}`)
	return events.callResult(t, callID)
}

func mustOK(t *testing.T, response api.ResponseEnvelope) api.Result {
	t.Helper()
	if !response.Ok || response.Result == nil {
		t.Fatalf("not ok: %+v", response.Error)
	}
	return *response.Result
}

// The plan's routing test (decision 4): a Node-backed account routes to the Node handler in node mode and in
// fallback; a Direct account (and one without a source row) to the device handler. Calls and submits alike.
func TestCalendarRoutesByAccountSource(t *testing.T) {
	node, direct := &fakeCalendarEngine{}, &fakeCalendarEngine{}
	withCalendar(t, node, direct, nil, nil)
	events := newRecorder()
	handle, _ := openCore(t, nil, events.host())
	seedMailSources(t, handle)

	want := map[string]api.CalendarRoute{
		"acc_node": api.CalendarRouteNode, "acc_fallback": api.CalendarRouteNode,
		"acc_direct": api.CalendarRouteDirect, "acc_none": api.CalendarRouteDirect,
	}
	for account, route := range want {
		access := mustOK(t, calendarCall(t, handle, `{"kind":"CalendarAccess","accountID":"`+account+`"}`)).CalendarAccessResult
		if access.Route != route || access.AccountID != account || access.State != api.CalendarAccessStateReady {
			t.Errorf("CalendarAccess %s = %+v, want route %s", account, access, route)
		}
		event := mustOK(t, calendarCall(t, handle, `{"kind":"CalendarEvent","accountID":"`+account+`","eventID":"e"}`)).CalendarEventResult
		if event.Event.ID != string(route) {
			t.Errorf("CalendarEvent %s answered by %s, want %s", account, event.Event.ID, route)
		}
		command := `{"kind":"CalendarCommand","accountID":"` + account + `","command":{"operationID":"op","connectionID":"c","generation":1,"eventID":"","invitationID":"","revision":"","scope":"occurrence"}}`
		receipt := mustOK(t, calendarSubmitted(t, handle, events, uint64(len(account)*100+len(route)), command)).CalendarCommandResult
		if receipt.Receipt.OperationID != string(route) {
			t.Errorf("CalendarCommand %s answered by %s, want %s", account, receipt.Receipt.OperationID, route)
		}
	}
	for _, engine := range []*fakeCalendarEngine{node, direct} {
		for _, call := range engine.recorded() {
			for _, id := range call.AccountIDs {
				if want[id] != engine.route {
					t.Errorf("%s reached the %s engine (%s)", id, engine.route, call.Kind)
				}
			}
		}
	}

	// {pairedNode: true} is the Node's, with no account.
	caps := calendarSubmitted(t, handle, events, 9001, `{"kind":"CalendarCapabilities","pairedNode":true}`)
	mustOK(t, caps)
	if last := node.recorded()[len(node.recorded())-1]; last.Kind != api.CalendarCapabilitiesKind || len(last.AccountIDs) != 0 {
		t.Errorf("pairedNode capabilities reached the Node engine as %+v", last)
	}
}

// One merged week (decision 4): each route answers its own accounts, narrowed (hidden too), and the parts merge
// in the window's order with the accounts in request order.
func TestCalendarWindowMergesTheRoutes(t *testing.T) {
	node, direct := &fakeCalendarEngine{}, &fakeCalendarEngine{}
	withCalendar(t, node, direct, nil, nil)
	handle, _ := openCore(t, nil, newRecorder().host())
	seedMailSources(t, handle)

	window := mustOK(t, calendarCall(t, handle, `{"kind":"CalendarWindow","accountIDs":["acc_direct","acc_node","acc_none","acc_fallback"],
		"window":{"start":"2026-11-09T00:00:00Z","end":"2026-11-16T00:00:00Z","timezone":"Europe/Berlin"},
		"hidden":[{"accountID":"acc_node","calendarID":"x"},{"accountID":"acc_direct","calendarID":"y"}],"showDeclined":false}`)).CalendarWindowResult
	var order []string
	for _, event := range window.Events {
		order = append(order, event.Event.ID)
	}
	if want := []string{"direct-acc_direct", "node-acc_node", "direct-acc_none", "node-acc_fallback"}; !reflect.DeepEqual(order, want) {
		t.Errorf("events %v, want %v", order, want)
	}
	var accounts []string
	for _, state := range window.Accounts {
		accounts = append(accounts, state.AccountID+"/"+string(state.Route))
	}
	if want := []string{"acc_direct/direct", "acc_node/node", "acc_none/direct", "acc_fallback/node"}; !reflect.DeepEqual(accounts, want) {
		t.Errorf("accounts %v, want %v", accounts, want)
	}
	nodeCall, directCall := node.recorded()[0], direct.recorded()[0]
	if !reflect.DeepEqual(nodeCall.Request.CalendarWindow.AccountIDs, []string{"acc_node", "acc_fallback"}) ||
		len(nodeCall.Request.CalendarWindow.Hidden) != 1 || nodeCall.Request.CalendarWindow.Hidden[0].CalendarID != "x" {
		t.Errorf("the Node engine was asked %+v", nodeCall.Request.CalendarWindow)
	}
	if !reflect.DeepEqual(directCall.Request.CalendarWindow.AccountIDs, []string{"acc_direct", "acc_none"}) ||
		len(directCall.Request.CalendarWindow.Hidden) != 1 || directCall.Request.CalendarWindow.Hidden[0].CalendarID != "y" {
		t.Errorf("the device engine was asked %+v", directCall.Request.CalendarWindow)
	}

	connections := mustOK(t, calendarCall(t, handle, `{"kind":"CalendarConnections","accountIDs":["acc_fallback","acc_direct"]}`)).CalendarConnectionsResult
	if len(connections.Accounts) != 2 || connections.Accounts[0].Connections[0].ID != "node-acc_fallback" ||
		connections.Accounts[1].Connections[0].ID != "direct-acc_direct" || connections.Accounts[0].Route != api.CalendarRouteNode {
		t.Errorf("connections %+v", connections.Accounts)
	}
}

// A route that can't answer marks only its own accounts: without a Node engine the Node accounts are stale with
// problem unavailable, and the Direct accounts still answer. With no engine at all every call is unavailable.
func TestCalendarUnavailableRoutes(t *testing.T) {
	direct := &fakeCalendarEngine{}
	withCalendar(t, nil, direct, nil, nil)
	events := newRecorder()
	handle, _ := openCore(t, nil, events.host())
	seedMailSources(t, handle)

	refresh := mustOK(t, calendarSubmitted(t, handle, events, 1, `{"kind":"CalendarRefresh","accountIDs":["acc_node","acc_direct"]}`)).CalendarRefreshResult
	if len(refresh.Accounts) != 2 || !refresh.Accounts[0].Stale || refresh.Accounts[0].Problem == nil ||
		refresh.Accounts[0].Problem.Category != api.CalendarWireProblemCategoryUnavailable ||
		refresh.Accounts[1].Problem != nil || refresh.Accounts[1].Route != api.CalendarRouteDirect {
		t.Fatalf("refresh %+v", refresh.Accounts)
	}
	access := mustOK(t, calendarCall(t, handle, `{"kind":"CalendarAccess","accountID":"acc_fallback"}`)).CalendarAccessResult
	if access.Route != api.CalendarRouteNode || access.State != api.CalendarAccessStateUnavailable {
		t.Fatalf("access without a Node engine %+v", access)
	}
	response := calendarCall(t, handle, `{"kind":"CalendarEvent","accountID":"acc_node","eventID":"e"}`)
	if response.Ok || response.Error.Code != api.CoreErrorCodeCalendarFailed || response.Error.CalendarProblem == nil ||
		response.Error.CalendarProblem.Category != api.CalendarWireProblemCategoryUnavailable {
		t.Fatalf("event without a Node engine %+v", response.Error)
	}

	// An engine's problem answers as calendar_failed with its category and code.
	code := api.CalendarWireProblemCodeSnapshotChanged
	direct.answer = func(CalendarCall) (api.Result, error) {
		return api.Result{}, &CalendarProblem{Category: api.CalendarWireProblemCategoryConflict, Code: &code, Message: "moved"}
	}
	response = calendarCall(t, handle, `{"kind":"CalendarEvent","accountID":"acc_direct","eventID":"e"}`)
	if response.Ok || response.Error.Code != api.CoreErrorCodeCalendarFailed || *response.Error.CalendarProblem.Code != code {
		t.Fatalf("an engine's problem %+v", response.Error)
	}
	// An engine answering another result is a bug: internal.
	direct.answer = func(CalendarCall) (api.Result, error) { return api.Result{Accepted: &api.Accepted{}}, nil }
	if response = calendarCall(t, handle, `{"kind":"CalendarEvent","accountID":"acc_direct","eventID":"e"}`); response.Ok || response.Error.Code != api.CoreErrorCodeInternal {
		t.Fatalf("a wrong result %+v", response)
	}
}

// Requests the schema's bounds can't refuse (TestStoreRequestBounds doesn't walk unions): duplicates, windows,
// CalendarCapabilities' one-of, and the bounded members inside CalendarConfigure's command union.
func TestCalendarRequestValidation(t *testing.T) {
	withCalendar(t, &fakeCalendarEngine{}, &fakeCalendarEngine{}, nil, nil)
	events := newRecorder()
	handle, _ := openCore(t, nil, events.host())
	long := func(n int) string { return strings.Repeat("a", n) }
	refused := []string{
		`{"kind":"CalendarConnections","accountIDs":["a","a"]}`,
		`{"kind":"CalendarWindow","accountIDs":["a"],"window":{"start":"2026-11-16T00:00:00Z","end":"2026-11-09T00:00:00Z","timezone":"UTC"},"showDeclined":false}`,
		`{"kind":"CalendarWindow","accountIDs":["a"],"window":{"start":"monday","end":"2026-11-09T00:00:00Z","timezone":"UTC"},"showDeclined":false}`,
		`{"kind":"CalendarWindow","accountIDs":["a"],"window":{"start":"2026-11-09T00:00:00Z","end":"2026-11-16T00:00:00Z","timezone":"UTC"},"hidden":[{"accountID":"b","calendarID":"c"}],"showDeclined":false}`,
		// node-calendar-v1's window rules: at most 31 days, read in an IANA zone (the bound that keeps the call
		// uncancelled).
		`{"kind":"CalendarWindow","accountIDs":["a"],"window":{"start":"2026-11-01T00:00:00Z","end":"2026-12-02T00:00:01Z","timezone":"UTC"},"showDeclined":false}`,
		`{"kind":"CalendarWindow","accountIDs":["a"],"window":{"start":"2026-11-09T00:00:00Z","end":"2026-11-16T00:00:00Z","timezone":"Mars/Olympus"},"showDeclined":false}`,
		`{"kind":"CalendarWindow","accountIDs":["a"],"window":{"start":"2026-11-09T00:00:00Z","end":"2026-11-16T00:00:00Z","timezone":"Local"},"showDeclined":false}`,
		`{"kind":"CalendarInvitations","accountID":"a","messageIDs":["m","m"]}`,
		`{"kind":"CalendarReceipts","accountID":"a","operationIDs":["o","o"]}`,
	}
	for _, request := range refused {
		if response := calendarCall(t, handle, request); response.Ok || response.Error.Code != api.CoreErrorCodeInvalidRequest {
			t.Errorf("%s: %+v", request, response)
		}
	}
	submitted := []string{
		`{"kind":"CalendarCapabilities"}`,
		`{"kind":"CalendarCapabilities","accountID":"a","pairedNode":true}`,
		`{"kind":"CalendarCapabilities","pairedNode":false}`,
		`{"kind":"CalendarRefresh","accountIDs":["a"],"window":{"start":"x","end":"y","timezone":"UTC"}}`,
		`{"kind":"CalendarRefresh","accountIDs":["a"],"window":{"start":"2026-01-01T00:00:00Z","end":"2027-01-01T00:00:00Z","timezone":"UTC"}}`,
		`{"kind":"CalendarConfigure","accountID":"a","command":{"kind":"caldav","operationID":"o","expectedGeneration":0,"caldav":{"endpoint":"https://x","username":"u","password":"` + long(16385) + `","approvedRedirectOrigins":[]}}}`,
		`{"kind":"CalendarConfigure","accountID":"a","command":{"kind":"googleExistingGrant","operationID":"","expectedGeneration":0}}`,
		`{"kind":"CalendarConfigure","accountID":"a","command":{"kind":"googleExistingGrant","operationID":"o","expectedGeneration":9007199254740992}}`,
		// googleGrant's schema bounds: a code over 4096, a verifier over 128 or under 43 (RFC 7636), no redirect.
		`{"kind":"CalendarConfigure","accountID":"a","command":{"kind":"googleGrant","operationID":"o","expectedGeneration":0,"authorization":{"authorizationCode":"` + long(4097) + `","codeVerifier":"` + long(43) + `","redirectURI":"r"}}}`,
		`{"kind":"CalendarConfigure","accountID":"a","command":{"kind":"googleGrant","operationID":"o","expectedGeneration":0,"authorization":{"authorizationCode":"c","codeVerifier":"` + long(129) + `","redirectURI":"r"}}}`,
		`{"kind":"CalendarConfigure","accountID":"a","command":{"kind":"googleGrant","operationID":"o","expectedGeneration":0,"authorization":{"authorizationCode":"c","codeVerifier":"v","redirectURI":"r"}}}`,
		`{"kind":"CalendarConfigure","accountID":"a","command":{"kind":"googleGrant","operationID":"o","expectedGeneration":0,"authorization":{"authorizationCode":"c","codeVerifier":"` + long(43) + `","redirectURI":""}}}`,
		`{"kind":"CalendarConfigure","accountID":"a","command":{"kind":"node","command":{"operationID":"o","expectedGeneration":0,"kind":"google","configuration":{"google":{"authorizationCode":"` + long(4097) + `","codeVerifier":"v","clientID":"c","redirectURI":"r"}}}}}`,
		`{"kind":"CalendarConfigure","accountID":"a","command":{"kind":"node","command":{"operationID":"o","expectedGeneration":0,"kind":"caldav","configuration":{"caldav":{"endpoint":"e","username":"u","password":"p","approvedRedirectOrigins":["` + long(2049) + `"]}}}}}`,
		`{"kind":"CalendarCommand","accountID":"a","command":{"operationID":"o","connectionID":"c","generation":1,"eventID":"","invitationID":"","revision":"","scope":"occurrence","create":{"calendarID":"cal","title":"t","location":"","notes":"","start":{"kind":"date","value":"2026-11-11","timezone":"UTC"},"end":{"kind":"date","value":"2026-11-12","timezone":"UTC"},"repeat":"none","guests":["ab"],"conference":"none"}}}`,
		// P7-a1 review: a followed operation is its command's: the same operation ID, and the branch it names.
		`{"kind":"CalendarFollowOperation","accountID":"a","operationID":"o2","operation":"create","command":{"operationID":"o","connectionID":"c","generation":1,"eventID":"","invitationID":"","revision":"","scope":"occurrence","create":{"calendarID":"cal","title":"t","location":"","notes":"","start":{"kind":"date","value":"2026-11-11","timezone":"UTC"},"end":{"kind":"date","value":"2026-11-12","timezone":"UTC"},"repeat":"none","guests":[],"conference":"none"}}}`,
		`{"kind":"CalendarFollowOperation","accountID":"a","operationID":"o","operation":"create","command":{"operationID":"o","connectionID":"c","generation":1,"eventID":"","invitationID":"","revision":"","scope":"occurrence"}}`,
		`{"kind":"CalendarFollowOperation","accountID":"a","operationID":"o","operation":"response","command":{"operationID":"o","connectionID":"c","generation":1,"eventID":"","invitationID":"","revision":"","scope":"occurrence","create":{"calendarID":"cal","title":"t","location":"","notes":"","start":{"kind":"date","value":"2026-11-11","timezone":"UTC"},"end":{"kind":"date","value":"2026-11-12","timezone":"UTC"},"repeat":"none","guests":[],"conference":"none"}}}`,
	}
	for i, request := range submitted {
		if response := calendarSubmitted(t, handle, events, uint64(100+i), request); response.Ok || response.Error.Code != api.CoreErrorCodeInvalidRequest {
			t.Errorf("%s: %+v", request, response)
		}
	}
	// The same follow with a matching ID and branch passes validation (the fake engine answers it).
	matching := `{"kind":"CalendarFollowOperation","accountID":"a","operationID":"o","operation":"create","command":{"operationID":"o","connectionID":"c","generation":1,"eventID":"","invitationID":"","revision":"","scope":"occurrence","create":{"calendarID":"cal","title":"t","location":"","notes":"","start":{"kind":"date","value":"2026-11-11","timezone":"UTC"},"end":{"kind":"date","value":"2026-11-12","timezone":"UTC"},"repeat":"none","guests":[],"conference":"none"}}}`
	if response := calendarSubmitted(t, handle, events, 200, matching); !response.Ok && response.Error.Code == api.CoreErrorCodeInvalidRequest {
		t.Errorf("matching follow refused: %+v", response.Error)
	}
}

// Submits are submit only and the writer's; a reader may submit only CalendarCapabilities (the pinned list).
func TestCalendarSubmitRoles(t *testing.T) {
	if want := map[string]bool{api.CalendarCapabilitiesKind: true}; !reflect.DeepEqual(calendarReaderSubmits, want) {
		t.Fatalf("calendar reader allow-list %v, want %v", calendarReaderSubmits, want)
	}
	withCalendar(t, &fakeCalendarEngine{}, &fakeCalendarEngine{}, nil, nil)
	_, dir := openCore(t, nil, Host{})
	events := newRecorder()
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, events.host())
	if response := calendarSubmitted(t, reader, events, 1, `{"kind":"CalendarRefresh","accountIDs":["a"]}`); response.Ok || response.Error.Code != api.CoreErrorCodeForbidden {
		t.Errorf("reader CalendarRefresh %+v", response)
	}
	if response := calendarSubmitted(t, reader, events, 2, `{"kind":"CalendarCapabilities","accountID":"a"}`); !response.Ok {
		t.Errorf("reader CalendarCapabilities %+v", response.Error)
	}
	if response := calendarCall(t, reader, `{"kind":"CalendarCapabilities","accountID":"a"}`); response.Ok || response.Error.Code != api.CoreErrorCodeUnsupportedRequest {
		t.Errorf("CalendarCapabilities as a call %+v", response)
	}
}

// Decision 6: ResetStore asks the calendar first. Busy past the bound answers calendar_busy and changes nothing;
// force carries on; finish gets the new file's epoch. Config.resetStore resets the calendar at open; a reader
// sharing the directory reopens its calendar handle when the writer moves the file.
func TestCalendarFollowsTheStoreLifecycle(t *testing.T) {
	lifecycles := map[api.CoreRole]*fakeCalendarLifecycle{api.CoreRoleWriter: {busySteps: 2}, api.CoreRoleReader: {}}
	withCalendar(t, &fakeCalendarEngine{}, &fakeCalendarEngine{}, func(c *core) CalendarLifecycle { return lifecycles[c.config.Role] }, nil)
	writer, dir := openCore(t, nil, Host{})
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	mustOK(t, calendarCall(t, reader, `{"kind":"CalendarAccess","accountID":"a"}`)) // opens the reader's calendar
	epoch := mustOK(t, calendarCall(t, writer, `{"kind":"ChangesSince","seq":0,"limit":1}`)).ChangesSinceResult.Epoch

	busy := calendarSubmittedNow(t, writer, `{"kind":"ResetStore"}`)
	if busy.Ok || busy.Error.Code != api.CoreErrorCodeCalendarBusy || busy.Error.CalendarBusy == nil || busy.Error.CalendarBusy.Steps != 2 {
		t.Fatalf("busy ResetStore %+v", busy)
	}
	if again := mustOK(t, calendarCall(t, writer, `{"kind":"ChangesSince","seq":0,"limit":1}`)).ChangesSinceResult.Epoch; again != epoch {
		t.Fatalf("a refused ResetStore changed the store: epoch %q → %q", epoch, again)
	}
	reset := mustOK(t, calendarSubmittedNow(t, writer, `{"kind":"ResetStore","force":true}`)).ResetStoreResult
	if want := []string{"reset force=false", "reset force=true", "reopen", "finish " + reset.Epoch}; !reflect.DeepEqual(lifecycles[api.CoreRoleWriter].entries(), want) {
		t.Fatalf("writer lifecycle %v, want %v", lifecycles[api.CoreRoleWriter].entries(), want)
	}
	if !slices.Contains(lifecycles[api.CoreRoleReader].entries(), "reopen") {
		t.Fatalf("the reader's calendar didn't reopen: %v", lifecycles[api.CoreRoleReader].entries())
	}
	Close(reader)
	if entries := lifecycles[api.CoreRoleReader].entries(); entries[len(entries)-1] != "close" {
		t.Fatalf("the reader's calendar wasn't closed: %v", entries)
	}

	// Config.resetStore: the calendar resets at open, under the new file's epoch. (A fresh directory: reopening
	// with resetStore right after a ResetStore and Close is intermittently store-unusable on the base too.)
	first, fresh := openCore(t, nil, Host{})
	Close(first)
	atOpen := &fakeCalendarLifecycle{}
	lifecycles[api.CoreRoleWriter] = atOpen
	reopened, _ := openCore(t, map[string]any{"dataDir": fresh, "resetStore": true}, Host{})
	newEpoch := mustOK(t, calendarCall(t, reopened, `{"kind":"ChangesSince","seq":0,"limit":1}`)).ChangesSinceResult.Epoch
	if want := []string{"resetAtOpen " + newEpoch}; !reflect.DeepEqual(atOpen.entries(), want) {
		t.Fatalf("reset at open %v, want %v", atOpen.entries(), want)
	}

	// P7-a1 review: an open that starts the file over by itself (here a file it can't read, moved aside) is a new
	// epoch too, so the calendar resets at open without Config.resetStore. A plain reopen doesn't.
	plain, unreadable := openCore(t, nil, Host{})
	Close(plain)
	quiet := &fakeCalendarLifecycle{}
	lifecycles[api.CoreRoleWriter] = quiet
	again, _ := openCore(t, map[string]any{"dataDir": unreadable}, Host{})
	mustOK(t, calendarCall(t, again, `{"kind":"ChangesSince","seq":0,"limit":1}`))
	Close(again)
	for _, entry := range quiet.entries() {
		if strings.HasPrefix(entry, "resetAtOpen") {
			t.Fatalf("a plain reopen reset the calendar: %v", quiet.entries())
		}
	}
	path := filepath.Join(unreadable, store.FileName)
	for _, sidecar := range []string{"-wal", "-shm", "-journal"} {
		_ = os.Remove(path + sidecar)
	}
	if err := os.WriteFile(path, []byte("not a database, long enough to be a header: 0123456789abcdef0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	selfReset := &fakeCalendarLifecycle{}
	lifecycles[api.CoreRoleWriter] = selfReset
	restarted, _ := openCore(t, map[string]any{"dataDir": unreadable}, Host{})
	restartedEpoch := mustOK(t, calendarCall(t, restarted, `{"kind":"ChangesSince","seq":0,"limit":1}`)).ChangesSinceResult.Epoch
	if want := []string{"resetAtOpen " + restartedEpoch}; !reflect.DeepEqual(selfReset.entries(), want) {
		t.Fatalf("reset at open after an unreadable file %v, want %v", selfReset.entries(), want)
	}
}

// Decision 16: the account switch's calendar half runs when the route changes, never for node ↔ fallback.
func TestCalendarSourceChangeHook(t *testing.T) {
	hook := &fakeSourceHook{}
	withCalendar(t, nil, nil, nil, hook)
	handle, _ := openCore(t, nil, Host{})
	c := lookup(handle)
	ctx := context.Background()
	for _, change := range [][2]api.CalendarRoute{{"direct", "node"}, {"node", "node"}, {"node", "direct"}} {
		if err := c.calendarSourceChanged(ctx, "acc", change[0], change[1]); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"acc:direct→node", "acc:node→direct"}; !reflect.DeepEqual(hook.calls, want) {
		t.Fatalf("hook calls %v, want %v", hook.calls, want)
	}
	// Without a hook (before P7-e1) the switch goes on.
	withCalendar(t, nil, nil, nil, nil)
	other, _ := openCore(t, nil, Host{})
	if err := lookup(other).calendarSourceChanged(ctx, "acc", "direct", "node"); err != nil {
		t.Fatalf("without a hook: %v", err)
	}
}

// Decision 5: calendarChanged is coalesced per account and scope: the first goes out at once, the rest of the
// window once at its end with the operation IDs merged.
func TestCalendarChangedIsCoalesced(t *testing.T) {
	events := newRecorder()
	handle, _ := openCore(t, nil, events.host())
	c := lookup(handle)
	c.emitCalendarChanged("acc", api.CalendarChangedScopeReceipts, []string{"op1"})
	c.emitCalendarChanged("acc", api.CalendarChangedScopeReceipts, []string{"op2"})
	c.emitCalendarChanged("acc", api.CalendarChangedScopeReceipts, []string{"op1", "op3"})
	c.emitCalendarChanged("acc", api.CalendarChangedScopeWindow, nil)
	changed := func() []api.CalendarChanged {
		var out []api.CalendarChanged
		for _, event := range events.snapshot() {
			if event.Event.CalendarChanged != nil {
				out = append(out, *event.Event.CalendarChanged)
			}
		}
		return out
	}
	if got := changed(); len(got) != 2 || !reflect.DeepEqual(got[0].OperationIDs, []string{"op1"}) || got[1].Scope != api.CalendarChangedScopeWindow {
		t.Fatalf("at once: %+v", got)
	}
	events.waitFor(t, "the coalesced CalendarChanged", func(api.EventEnvelope) bool { return len(changed()) == 3 })
	if got := changed()[2]; got.Scope != api.CalendarChangedScopeReceipts || !reflect.DeepEqual(got.OperationIDs, []string{"op2", "op1", "op3"}) {
		t.Fatalf("coalesced: %+v", got)
	}
	time.Sleep(2 * calendarChangeInterval)
	if got := changed(); len(got) != 3 {
		t.Fatalf("a quiet window sent more: %+v", got)
	}
}

// The calendarChanged event and the calendar errors round-trip through the generated types.
func TestCalendarMessagesRoundTrip(t *testing.T) {
	for _, raw := range []string{
		`{"seq":1,"event":{"kind":"CalendarChanged","accountID":"a","scope":"receipts","operationIDs":["o"]}}`,
		`{"ok":false,"error":{"code":"calendar_busy","message":"m","calendarBusy":{"steps":2}}}`,
		`{"ok":false,"error":{"code":"calendar_failed","message":"m","calendarProblem":{"category":"conflict","code":"snapshot_changed"}}}`,
	} {
		var into any = &api.EventEnvelope{}
		if strings.HasPrefix(raw, `{"ok"`) {
			into = &api.ResponseEnvelope{}
		}
		if err := json.Unmarshal([]byte(raw), into); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		out, _ := json.Marshal(into)
		var a, b any
		_ = json.Unmarshal([]byte(raw), &a)
		_ = json.Unmarshal(out, &b)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s re-encoded as %s", raw, out)
		}
	}
}

// P7-a1 review: the calendar registries are sealed by the first Open like the others, so a late registration
// panics instead of racing the lock-free reads of every open core.
func TestCalendarRegistriesSealOnFirstOpen(t *testing.T) {
	unsealRegistries(t)
	withCalendar(t, nil, nil, nil, nil)
	savedUnrouted := calendarUnrouted
	t.Cleanup(func() { calendarUnrouted = savedUnrouted })
	register := func() map[string]func() {
		calendarEngineOpeners = map[api.CalendarRoute]func(*core) (CalendarEngine, error){}
		calendarLifecycleOpen, calendarSourceHookOpen = nil, nil
		calendarUnrouted = map[string]func(*core, context.Context, api.Request, bool) api.ResponseEnvelope{}
		return map[string]func(){
			"registerCalendarEngine": func() {
				registerCalendarEngine(api.CalendarRouteDirect, func(*core) (CalendarEngine, error) { return nil, errors.New("late") })
			},
			"registerCalendarLifecycle":  func() { registerCalendarLifecycle(func(*core) CalendarLifecycle { return nil }) },
			"registerCalendarSourceHook": func() { registerCalendarSourceHook(func(*core) CalendarSourceHook { return nil }) },
			"registerCalendarUnrouted": func() {
				registerCalendarUnrouted(api.ValidateCalendarDraftKind, func(*core, context.Context, api.Request, bool) api.ResponseEnvelope {
					return api.ResponseEnvelope{}
				})
			},
		}
	}
	for name, call := range register() {
		if message := panicMessage(call); message != "" {
			t.Fatalf("%s before Open panicked: %s", name, message)
		}
	}
	withCalendar(t, nil, nil, nil, nil) // Open with no late registrations in effect
	if handle := Open([]byte(`{}`), Host{}); handle > 0 {
		Close(handle)
	}
	if !registriesSealed.Load() {
		t.Fatal("Open didn't seal the registries")
	}
	for name, call := range register() {
		if message := panicMessage(call); !strings.Contains(message, name+": registries are sealed") {
			t.Errorf("%s after Open: panic = %q, want the sealed refusal", name, message)
		}
	}
}
