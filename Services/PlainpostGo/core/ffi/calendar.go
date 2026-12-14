package ffi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The calendar's request surface (phase 7, P7-a1; plan decisions 4–6 and 16). This file is the router and the seams
// the later batches fill: the engines that answer each route (P7-e1's device engine, calendar_direct.go; P7-n1's
// Node client, calendar_node.go), the core-calendar.sqlite lifecycle (P7-s1/e1) and the account-switch hook
// (P6-sw calls it, P7-e1 implements it). Until an engine registers, every routed request answers calendar_failed
// with calendarProblem.category unavailable (CalendarAccess: state unavailable), so the apps can ship the surface
// first.
//
// Routing (decision 4) is the core's, never the UI's: an account whose mail source is node_backed uses the Node's
// calendar, in node mode and in fallback alike (fallback is about mail reachability; the calendar keeps the Node's
// state and refreshes stale until the Node answers); a Direct account, or one without a source row (implicit
// Direct, as Swift reads it), uses the device engine. The source is read from core-mail.sqlite's
// account_mail_sources through the read-only connections, so a reader routes as its writer does.
//
// Calls (decision 5: CalendarAccess, CalendarConnections, CalendarWindow, CalendarEvent, CalendarInvitations,
// CalendarReceipts) are bounded local reads on either role: read kinds (reads.go), answered with the mail store's
// read connection held, uncancelled on a call (reads_uncancelled_test.go). Submits (CalendarCapabilities,
// CalendarRefresh, CalendarConfigure, CalendarDisconnect, CalendarCommand, CalendarFollowOperation) wait on the
// network or the journal: submit only, writer only (a reader may submit CalendarCapabilities:
// calendarReaderSubmits). They route with the read connection held only for the lookup, never across the engine's
// work. ValidateCalendarDraft, DebugSeedCalendar and DebugCalendarWireCheck aren't routed (registerCalendarUnrouted).

// CalendarEngine answers the calendar requests of the accounts on one route. Answer runs on the caller's goroutine:
// ctx is the submit's, or for a call the core's (uncancelled: Close waits for it, so a call must stay bounded). It
// must not call back into the core's dispatch nor take the store locks (a call runs with the mail store's read
// connection held). It answers the request's own result variant (CalendarAccess → CalendarAccessResult, …); an error
// that is a *CalendarProblem answers calendar_failed with its category, and for a merged request marks only the
// route's accounts; any other error fails the whole request as a read's error does (readErrorResponse).
type CalendarEngine interface {
	Answer(ctx context.Context, call CalendarCall) (api.Result, error)
}

// CalendarCall is one request for one route's accounts.
type CalendarCall struct {
	// Kind is the request's kind (api.<Kind>Kind).
	Kind string
	// Route is the engine's route.
	Route api.CalendarRoute
	// AccountIDs are the request's accounts on this route, in request order (none for CalendarCapabilities
	// {pairedNode}).
	AccountIDs []string
	// Request is the request narrowed to AccountIDs: a merged request (CalendarConnections, CalendarWindow,
	// CalendarRefresh) names only them, and CalendarWindow.hidden only their calendars.
	Request api.Request
	// Submitted says whether it came through Submit.
	Submitted bool
}

// CalendarProblem is a calendar refusal: calendar_failed with error.calendarProblem (node-calendar-v1's category
// and code). An engine returns one; the router answers one for a route without an engine.
type CalendarProblem struct {
	Category api.CalendarWireProblemCategory
	Code     *api.CalendarWireProblemCode
	Message  string
}

func (p *CalendarProblem) Error() string { return p.Message }

func (p *CalendarProblem) response() api.ResponseEnvelope {
	return api.ResponseEnvelope{Ok: false, Error: &api.CoreError{Code: api.CoreErrorCodeCalendarFailed, Message: p.Message,
		CalendarProblem: p.wire()}}
}

func (p *CalendarProblem) wire() *api.CalendarWireProblem {
	return &api.CalendarWireProblem{Category: p.Category, Code: p.Code}
}

// CalendarBusyError is CalendarLifecycle.Reset's refusal (decision 6): steps are still in flight past the bound, and
// nothing changed. ResetStore answers calendar_busy with error.calendarBusy.
type CalendarBusyError struct{ Steps int }

func (e *CalendarBusyError) Error() string {
	return fmt.Sprintf("%d calendar steps are still in flight", e.Steps)
}

// CalendarLifecycle is core-calendar.sqlite's side of the store's lifecycle paths (decision 6; P7-s1 owns the file,
// P7-e1 the loops; one implementation registers, registerCalendarLifecycle). The store epoch is shared: the calendar
// keys its file by the mail file's epoch, so a reader never mixes one epoch's mail with another's calendar.
type CalendarLifecycle interface {
	// Reset is ResetStore's calendar half. It runs first, before the mail store changes: it stops the calendar's
	// loops and waits, at most 15 s, for the steps in flight to reach a durable state. Past the bound it restarts
	// the loops and returns a *CalendarBusyError, unless force, which carries those steps over as uncertain. On
	// success the core swaps core-mail.sqlite and then calls finish once, inside the same critical section, with
	// the new file's epoch: recreate the calendar file under it, carry the durable tables over, restart. An empty
	// epoch means the mail reset failed: keep the calendar file and restart.
	Reset(ctx context.Context, force bool) (finish func(epoch string), err error)
	// ResetAtOpen is the same at open (Config.resetStore), before any calendar loop starts; epoch is the new mail
	// file's. An error is logged; the open goes on.
	ResetAtOpen(ctx context.Context, epoch string) error
	// Reopen retires the reader's calendar handle, which closes once its last read ends (the mail reads'
	// refcounted close); the next read opens the current file. Called when the mail read connections are retired
	// because the writer started the file over (StoreReset), with the core's sync lock held: it must return at
	// once and not call into the core.
	Reopen()
	// Close releases the file at core close.
	Close()
}

// CalendarSourceHook is the account switch's calendar half (decision 16; P6-sw calls calendarSourceChanged, P7-e1
// implements it). Direct → Node: the device calendar disconnects (connection rows dropped, the CalDAV password
// deleted from the calendar scope, the Google grant untouched); unsettled operations finish against the provider
// first, bounded, then are marked uncertain. Node → Direct: nothing to move; CalendarAccess answers connect.
type CalendarSourceHook interface {
	OnSourceChange(ctx context.Context, accountID string, from, to api.CalendarRoute) error
}

// Registries, written only by init (as registry.go's).
var (
	calendarEngineOpeners  = map[api.CalendarRoute]func(*core) (CalendarEngine, error){}
	calendarLifecycleOpen  func(*core) CalendarLifecycle
	calendarSourceHookOpen func(*core) CalendarSourceHook
	calendarUnrouted       = map[string]func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope{}
)

// registerCalendarEngine registers the engine of one route (calendar_direct.go, calendar_node.go). open runs once per
// core, on its first request for the route; an error answers that request unavailable and the next one tries again.
// An engine that also has Close() is closed with the core.
func registerCalendarEngine(route api.CalendarRoute, open func(*core) (CalendarEngine, error)) {
	mustRegisterBeforeOpen("registerCalendarEngine")
	if route != api.CalendarRouteNode && route != api.CalendarRouteDirect || open == nil {
		panic("registerCalendarEngine: a route needs its name and an opener")
	}
	if calendarEngineOpeners[route] != nil {
		panic("registerCalendarEngine: " + string(route) + " is registered twice")
	}
	calendarEngineOpeners[route] = open
}

// registerCalendarLifecycle registers core-calendar.sqlite's lifecycle (one implementation).
func registerCalendarLifecycle(open func(*core) CalendarLifecycle) {
	mustRegisterBeforeOpen("registerCalendarLifecycle")
	if open == nil {
		panic("registerCalendarLifecycle: needs an opener")
	}
	if calendarLifecycleOpen != nil {
		panic("registerCalendarLifecycle: registered twice")
	}
	calendarLifecycleOpen = open
}

// registerCalendarSourceHook registers the account switch's calendar half (one implementation).
func registerCalendarSourceHook(open func(*core) CalendarSourceHook) {
	mustRegisterBeforeOpen("registerCalendarSourceHook")
	if open == nil {
		panic("registerCalendarSourceHook: needs an opener")
	}
	if calendarSourceHookOpen != nil {
		panic("registerCalendarSourceHook: registered twice")
	}
	calendarSourceHookOpen = open
}

// registerCalendarUnrouted answers one of the calendar kinds no account routes (ValidateCalendarDraft,
// DebugSeedCalendar, DebugCalendarWireCheck), after the role and debugHooks checks this file makes.
func registerCalendarUnrouted(kind string, answer func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope) {
	mustRegisterBeforeOpen("registerCalendarUnrouted")
	switch {
	case kind != api.ValidateCalendarDraftKind && kind != api.DebugSeedCalendarKind && kind != api.DebugCalendarWireCheckKind:
		panic("registerCalendarUnrouted: " + kind + " is routed by account")
	case answer == nil:
		panic("registerCalendarUnrouted: " + kind + " needs an answer")
	case calendarUnrouted[kind] != nil:
		panic("registerCalendarUnrouted: " + kind + " is registered twice")
	}
	calendarUnrouted[kind] = answer
}

// calendarReaderSubmits are the calendar submits a reader core takes (the Mac app's reader asks capabilities itself,
// as it does DetectProvider); the others are the writer's (forbidden on a reader).
var calendarReaderSubmits = map[string]bool{api.CalendarCapabilitiesKind: true}

// calendarState is one core's calendar instances, opened on first use and closed with the core.
type calendarState struct {
	mu        sync.Mutex
	engines   map[api.CalendarRoute]CalendarEngine
	lifecycle CalendarLifecycle
	source    CalendarSourceHook
	closed    bool
	changes   calendarChanges
}

// calendarCores maps each open core to its calendar state (not a core field: P7-a1 adds no line to ffi.go).
var calendarCores sync.Map // *core → *calendarState

func (c *core) calendar() *calendarState {
	if st, ok := calendarCores.Load(c); ok {
		return st.(*calendarState)
	}
	st, _ := calendarCores.LoadOrStore(c, &calendarState{engines: map[api.CalendarRoute]CalendarEngine{}})
	return st.(*calendarState)
}

func unavailableProblem(message string) *CalendarProblem {
	return &CalendarProblem{Category: api.CalendarWireProblemCategoryUnavailable, Message: message}
}

// engine is the route's engine, opened on first use.
func (st *calendarState) engine(c *core, route api.CalendarRoute) (CalendarEngine, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return nil, errClosedCore
	}
	if engine := st.engines[route]; engine != nil {
		return engine, nil
	}
	open := calendarEngineOpeners[route]
	if open == nil {
		return nil, unavailableProblem("this core has no calendar engine for " + string(route) + " accounts yet")
	}
	engine, err := open(c)
	if err != nil {
		return nil, unavailableProblem(string(route) + " calendar engine: " + err.Error())
	}
	st.engines[route] = engine
	// The engines read core-calendar.sqlite: its lifecycle opens with them, so a reader's Reopen reaches it.
	if st.lifecycle == nil && calendarLifecycleOpen != nil {
		st.lifecycle = calendarLifecycleOpen(c)
	}
	return engine, nil
}

// lifecycleHook is the core's CalendarLifecycle, opened on first use; nil when none is registered or the core closed.
func (st *calendarState) lifecycleHook(c *core) CalendarLifecycle {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.lifecycle == nil && !st.closed && calendarLifecycleOpen != nil {
		st.lifecycle = calendarLifecycleOpen(c)
	}
	return st.lifecycle
}

// errClosedCore answers a calendar request that raced the core's close.
var errClosedCore = coreErr{code: api.CoreErrorCodeClosed, message: "the core is closing"}

// calendarResetBegin is ResetStore's calendar half (sync.go): nil finish when no lifecycle is registered.
func (c *core) calendarResetBegin(ctx context.Context, force bool) (finish func(epoch string), err error) {
	lifecycle := c.calendar().lifecycleHook(c)
	if lifecycle == nil {
		return func(string) {}, nil
	}
	inner, err := lifecycle.Reset(ctx, force)
	if err != nil {
		return nil, err
	}
	if inner == nil {
		inner = func(string) {}
	}
	var once sync.Once
	return func(epoch string) { once.Do(func() { inner(epoch) }) }, nil
}

// calendarBusyResponse is ResetStore's answer to a refused calendar reset.
func calendarBusyResponse(err error) api.ResponseEnvelope {
	var busy *CalendarBusyError
	if errors.As(err, &busy) {
		return api.ResponseEnvelope{Ok: false, Error: &api.CoreError{Code: api.CoreErrorCodeCalendarBusy, Message: busy.Error(),
			CalendarBusy: &api.CalendarBusy{Steps: int64(busy.Steps)}}}
	}
	var problem *CalendarProblem
	if errors.As(err, &problem) {
		return problem.response()
	}
	return errorResponse(api.CoreErrorCodeStoreUnavailable, "ResetStore: calendar: "+err.Error())
}

// calendarResetAtOpen is Config.resetStore's calendar half (sync.go openStore).
func (c *core) calendarResetAtOpen(ctx context.Context, epoch string) {
	lifecycle := c.calendar().lifecycleHook(c)
	if lifecycle == nil {
		return
	}
	if err := lifecycle.ResetAtOpen(ctx, epoch); err != nil {
		c.log(api.LogEventLevelWarning, "reset at open: calendar: "+err.Error(), "")
	}
}

// calendarReopen tells an open lifecycle that the mail read connections were retired for a new file (reads.go,
// sync.go). Called with c.sync.mu held: it opens nothing.
func (c *core) calendarReopen() {
	value, ok := calendarCores.Load(c)
	if !ok {
		return
	}
	st := value.(*calendarState)
	st.mu.Lock()
	lifecycle := st.lifecycle
	st.mu.Unlock()
	if lifecycle != nil {
		lifecycle.Reopen()
	}
}

// calendarSourceChanged is the account switch's calendar half (decision 16): P6-sw calls it when an account's route
// changes (Direct → Node, Node → Direct), after the mail source is written. A no-op without a hook, or for a change
// that keeps the route (node ↔ fallback).
func (c *core) calendarSourceChanged(ctx context.Context, accountID string, from, to api.CalendarRoute) error {
	if from == to {
		return nil
	}
	st := c.calendar()
	st.mu.Lock()
	if st.source == nil && !st.closed && calendarSourceHookOpen != nil {
		st.source = calendarSourceHookOpen(c)
	}
	hook := st.source
	st.mu.Unlock()
	if hook == nil {
		return nil
	}
	return hook.OnSourceChange(ctx, accountID, from, to)
}

// closeCalendar closes the core's calendar instances (sync.go closeStore).
func (c *core) closeCalendar() {
	c.closeDebugCalendar() // DebugSeedCalendar's CalDAV servers (debug_calendar.go)
	value, ok := calendarCores.LoadAndDelete(c)
	if !ok {
		return
	}
	st := value.(*calendarState)
	st.mu.Lock()
	st.closed = true
	engines, lifecycle := st.engines, st.lifecycle
	st.engines, st.lifecycle, st.source = map[api.CalendarRoute]CalendarEngine{}, nil, nil
	st.mu.Unlock()
	st.changes.stop()
	for _, engine := range engines {
		if closer, ok := engine.(interface{ Close() }); ok {
			closer.Close()
		}
	}
	if lifecycle != nil {
		lifecycle.Close()
	}
}

// calendarRouteOf is decision 4's routing: node_backed (node or fallback) → node; direct or no row → direct.
func calendarRouteOf(source sqlite.DirectSource) api.CalendarRoute {
	if source.Present && source.Kind == "node_backed" {
		return api.CalendarRouteNode
	}
	return api.CalendarRouteDirect
}

// calendarRoutes reads each account's route from the store.
func calendarRoutes(ctx context.Context, db *sqlite.DB, accountIDs []string) (map[string]api.CalendarRoute, error) {
	routes := make(map[string]api.CalendarRoute, len(accountIDs))
	for _, id := range accountIDs {
		source, err := db.AccountDirectSource(ctx, id)
		if err != nil {
			return nil, err
		}
		routes[id] = calendarRouteOf(source)
	}
	return routes, nil
}

// calendarRoutesHeld is calendarRoutes for a submit: it holds the read connection only for the lookup.
func (c *core) calendarRoutesHeld(ctx context.Context, accountIDs []string) (map[string]api.CalendarRoute, error) {
	held, release, err := c.holdStoreForRead(ctx, true)
	if err != nil {
		return nil, err
	}
	defer release()
	db, releaseDB, err := c.readStore(held)
	if err != nil {
		return nil, err
	}
	defer releaseDB()
	routes, err := calendarRoutes(held, db, accountIDs)
	if err == nil {
		c.debugCalendarRoutes(routes) // DebugSeedCalendar's accounts (debug_calendar.go)
	}
	return routes, err
}

// calendarAccounts are the accounts a routed request names, in order.
func calendarAccounts(request api.Request) []string {
	switch {
	case request.CalendarAccess != nil:
		return []string{request.CalendarAccess.AccountID}
	case request.CalendarConnections != nil:
		return request.CalendarConnections.AccountIDs
	case request.CalendarWindow != nil:
		return request.CalendarWindow.AccountIDs
	case request.CalendarEvent != nil:
		return []string{request.CalendarEvent.AccountID}
	case request.CalendarInvitations != nil:
		return []string{request.CalendarInvitations.AccountID}
	case request.CalendarReceipts != nil:
		return []string{request.CalendarReceipts.AccountID}
	case request.CalendarCapabilities != nil:
		if id := request.CalendarCapabilities.AccountID; id != nil {
			return []string{*id}
		}
		return nil
	case request.CalendarRefresh != nil:
		return request.CalendarRefresh.AccountIDs
	case request.CalendarConfigure != nil:
		return []string{request.CalendarConfigure.AccountID}
	case request.CalendarDisconnect != nil:
		return []string{request.CalendarDisconnect.AccountID}
	case request.CalendarCommand != nil:
		return []string{request.CalendarCommand.AccountID}
	case request.CalendarFollowOperation != nil:
		return []string{request.CalendarFollowOperation.AccountID}
	case request.CalendarIngest != nil:
		return []string{request.CalendarIngest.AccountID}
	}
	return nil
}

// narrowCalendarRequest is request for accountIDs only (a merged request's part for one route).
func narrowCalendarRequest(request api.Request, accountIDs []string) api.Request {
	switch {
	case request.CalendarConnections != nil:
		return api.Request{CalendarConnections: &api.CalendarConnections{AccountIDs: accountIDs}}
	case request.CalendarWindow != nil:
		narrowed := *request.CalendarWindow
		narrowed.AccountIDs = accountIDs
		narrowed.Hidden = nil
		for _, ref := range request.CalendarWindow.Hidden {
			if slices.Contains(accountIDs, ref.AccountID) {
				narrowed.Hidden = append(narrowed.Hidden, ref)
			}
		}
		return api.Request{CalendarWindow: &narrowed}
	case request.CalendarRefresh != nil:
		narrowed := *request.CalendarRefresh
		narrowed.AccountIDs = accountIDs
		return api.Request{CalendarRefresh: &narrowed}
	}
	return request
}

// answerCalendar routes one calendar request and answers it. routes has every account the request names.
func (c *core) answerCalendar(ctx context.Context, kind string, request api.Request, routes map[string]api.CalendarRoute, submitted bool) (api.Result, error) {
	accounts := calendarAccounts(request)
	if kind == api.CalendarCapabilitiesKind && len(accounts) == 0 {
		// {pairedNode: true}: the paired Node's capabilities.
		return c.answerCalendarRoute(ctx, kind, request, api.CalendarRouteNode, nil, submitted)
	}
	switch kind {
	case api.CalendarConnectionsKind, api.CalendarWindowKind, api.CalendarRefreshKind:
		return c.answerCalendarMerged(ctx, kind, request, accounts, routes, submitted)
	}
	route := routes[accounts[0]]
	result, err := c.answerCalendarRoute(ctx, kind, request, route, accounts, submitted)
	var problem *CalendarProblem
	if kind == api.CalendarAccessKind && errors.As(err, &problem) && problem.Category == api.CalendarWireProblemCategoryUnavailable {
		// CalendarAccess answers unavailable as a state the UI shows, not as a failure.
		return api.Result{CalendarAccessResult: &api.CalendarAccessResult{AccountID: accounts[0], Route: route,
			State: api.CalendarAccessStateUnavailable, Store: c.deviceCalendarStoreState(ctx)}}, nil
	}
	if err != nil {
		return api.Result{}, err
	}
	if access := result.CalendarAccessResult; access != nil {
		access.AccountID, access.Route = accounts[0], route
		// The device file's state is the device's, whatever the route (calendar_store_state.go); the Direct engine
		// already read it.
		if access.Store == nil && route != api.CalendarRouteDirect {
			access.Store = c.deviceCalendarStoreState(ctx)
		}
	}
	return result, nil
}

// calendarResultKinds is the result variant each routed kind answers.
var calendarResultKinds = map[string]func(api.Result) bool{
	api.CalendarAccessKind:          func(r api.Result) bool { return r.CalendarAccessResult != nil },
	api.CalendarConnectionsKind:     func(r api.Result) bool { return r.CalendarConnectionsResult != nil },
	api.CalendarWindowKind:          func(r api.Result) bool { return r.CalendarWindowResult != nil },
	api.CalendarEventKind:           func(r api.Result) bool { return r.CalendarEventResult != nil },
	api.CalendarInvitationsKind:     func(r api.Result) bool { return r.CalendarInvitationsResult != nil },
	api.CalendarReceiptsKind:        func(r api.Result) bool { return r.CalendarReceiptsResult != nil },
	api.CalendarCapabilitiesKind:    func(r api.Result) bool { return r.CalendarCapabilitiesResult != nil },
	api.CalendarRefreshKind:         func(r api.Result) bool { return r.CalendarRefreshResult != nil },
	api.CalendarConfigureKind:       func(r api.Result) bool { return r.CalendarConnectionResult != nil },
	api.CalendarDisconnectKind:      func(r api.Result) bool { return r.CalendarConnectionResult != nil },
	api.CalendarCommandKind:         func(r api.Result) bool { return r.CalendarCommandResult != nil },
	api.CalendarFollowOperationKind: func(r api.Result) bool { return r.CalendarFollowOperationResult != nil },
	api.CalendarIngestKind:          func(r api.Result) bool { return r.Accepted != nil },
}

// answerCalendarRoute asks one route's engine and checks it answered the kind's result.
func (c *core) answerCalendarRoute(ctx context.Context, kind string, request api.Request, route api.CalendarRoute, accounts []string, submitted bool) (api.Result, error) {
	engine, err := c.calendar().engine(c, route)
	if err != nil {
		return api.Result{}, err
	}
	result, err := engine.Answer(ctx, CalendarCall{Kind: kind, Route: route, AccountIDs: accounts, Request: request, Submitted: submitted})
	if err != nil {
		return api.Result{}, err
	}
	if is := calendarResultKinds[kind]; is == nil || !is(result) {
		return api.Result{}, fmt.Errorf("the %s calendar engine answered %s with another result", route, kind)
	}
	return result, nil
}

// answerCalendarMerged answers a request over several accounts: each route's engine answers its own accounts, and
// the parts merge (decision 4's one merged week). A route that fails with a *CalendarProblem marks its accounts
// (problem; stale for the window and refresh) and the others still answer.
func (c *core) answerCalendarMerged(ctx context.Context, kind string, request api.Request, accounts []string, routes map[string]api.CalendarRoute, submitted bool) (api.Result, error) {
	byRoute := map[api.CalendarRoute][]string{}
	var order []api.CalendarRoute
	for _, id := range accounts {
		route := routes[id]
		if _, seen := byRoute[route]; !seen {
			order = append(order, route)
		}
		byRoute[route] = append(byRoute[route], id)
	}
	connections := map[string]api.CalendarAccountConnections{}
	states := map[string]api.CalendarAccountState{}
	var events []api.CalendarWindowEvent
	for _, route := range order {
		ids := byRoute[route]
		result, err := c.answerCalendarRoute(ctx, kind, narrowCalendarRequest(request, ids), route, ids, submitted)
		var problem *CalendarProblem
		if errors.As(err, &problem) {
			for _, id := range ids {
				connections[id] = api.CalendarAccountConnections{AccountID: id, Route: route, Connections: []api.CalendarWireConnection{}, Problem: problem.wire()}
				states[id] = api.CalendarAccountState{AccountID: id, Route: route, Stale: true, Problem: problem.wire()}
			}
			continue
		}
		if err != nil {
			return api.Result{}, err
		}
		mine := func(id string) bool { return slices.Contains(ids, id) }
		switch {
		case result.CalendarConnectionsResult != nil:
			for _, entry := range result.CalendarConnectionsResult.Accounts {
				if mine(entry.AccountID) {
					entry.Route = route
					if entry.Connections == nil {
						entry.Connections = []api.CalendarWireConnection{}
					}
					connections[entry.AccountID] = entry
				}
			}
		case result.CalendarWindowResult != nil:
			for _, event := range result.CalendarWindowResult.Events {
				if mine(event.AccountID) {
					events = append(events, event)
				}
			}
			for _, state := range result.CalendarWindowResult.Accounts {
				if mine(state.AccountID) {
					state.Route = route
					states[state.AccountID] = state
				}
			}
		case result.CalendarRefreshResult != nil:
			for _, state := range result.CalendarRefreshResult.Accounts {
				if mine(state.AccountID) {
					state.Route = route
					states[state.AccountID] = state
				}
			}
		}
	}
	missing := func(id string) *api.CalendarWireProblem {
		return unavailableProblem("the " + string(routes[id]) + " calendar engine didn't answer for the account").wire()
	}
	switch kind {
	case api.CalendarConnectionsKind:
		out := make([]api.CalendarAccountConnections, 0, len(accounts))
		for _, id := range accounts {
			entry, ok := connections[id]
			if !ok {
				entry = api.CalendarAccountConnections{AccountID: id, Route: routes[id], Connections: []api.CalendarWireConnection{}, Problem: missing(id)}
			}
			out = append(out, entry)
		}
		return api.Result{CalendarConnectionsResult: &api.CalendarConnectionsResult{Accounts: out}}, nil
	}
	out := make([]api.CalendarAccountState, 0, len(accounts))
	for _, id := range accounts {
		state, ok := states[id]
		if !ok {
			state = api.CalendarAccountState{AccountID: id, Route: routes[id], Stale: true, Problem: missing(id)}
		}
		out = append(out, state)
	}
	if kind == api.CalendarRefreshKind {
		return api.Result{CalendarRefreshResult: &api.CalendarRefreshResult{Accounts: out}}, nil
	}
	if w := request.CalendarWindow; w != nil {
		events = resolveWindowEvents(events, string(w.Window.Timezone))
	}
	sortCalendarEvents(events)
	if len(events) == 0 {
		events = []api.CalendarWindowEvent{}
	}
	return api.Result{CalendarWindowResult: &api.CalendarWindowResult{Events: events, Accounts: out}}, nil
}

// sortCalendarEvents is the merged window's order: startInstant, endInstant, accountID, calendarID, id.
func sortCalendarEvents(events []api.CalendarWindowEvent) {
	slices.SortStableFunc(events, func(a, b api.CalendarWindowEvent) int {
		return cmp.Or(
			cmp.Compare(a.StartInstant, b.StartInstant),
			cmp.Compare(a.EndInstant, b.EndInstant),
			cmp.Compare(a.AccountID, b.AccountID),
			cmp.Compare(a.Event.CalendarID, b.Event.CalendarID),
			cmp.Compare(a.Event.ID, b.Event.ID),
		)
	})
}

// calendarWindowMaxDays is node-calendar-v1's longest window (internal/node/calendar ValidateWindow).
const calendarWindowMaxDays = 31

// validateCalendarRequest refuses what the schema's bounds (bounds_calendar.go) can't say: duplicate IDs (the
// schema's uniqueItems), a window that isn't [start, end) in RFC 3339 within 31 days of an IANA zone,
// CalendarCapabilities without exactly one of accountID and pairedNode.
func validateCalendarRequest(request api.Request) error {
	unique := func(name string, values []string) error {
		seen := make(map[string]bool, len(values))
		for _, v := range values {
			if seen[v] {
				return fmt.Errorf("%s names %q twice", name, v)
			}
			seen[v] = true
		}
		return nil
	}
	window := func(name string, w *api.CalendarWireWindow) error {
		if w == nil {
			return nil
		}
		start, err := time.Parse(time.RFC3339Nano, w.Start)
		if err != nil {
			return fmt.Errorf("%s.start isn't an RFC 3339 time", name)
		}
		end, err := time.Parse(time.RFC3339Nano, w.End)
		if err != nil {
			return fmt.Errorf("%s.end isn't an RFC 3339 time", name)
		}
		if !end.After(start) {
			return fmt.Errorf("%s ends before it starts", name)
		}
		// node-calendar-v1's window rules (the Node's calendar.ValidateWindow): a zone the window's days are read
		// in, and at most 31 of them. The span bound is what keeps CalendarWindow an uncancelled call.
		location, err := time.LoadLocation(w.Timezone)
		if err != nil || w.Timezone == "" || w.Timezone == "Local" {
			return fmt.Errorf("%s.timezone isn't an IANA time zone", name)
		}
		if end.In(location).After(start.In(location).AddDate(0, 0, calendarWindowMaxDays)) {
			return fmt.Errorf("%s spans more than %d days", name, calendarWindowMaxDays)
		}
		return nil
	}
	switch {
	case request.CalendarConnections != nil:
		return unique("accountIDs", request.CalendarConnections.AccountIDs)
	case request.CalendarWindow != nil:
		w := request.CalendarWindow
		if err := unique("accountIDs", w.AccountIDs); err != nil {
			return err
		}
		for _, ref := range w.Hidden {
			if !slices.Contains(w.AccountIDs, ref.AccountID) {
				return fmt.Errorf("hidden names account %q, which accountIDs doesn't", ref.AccountID)
			}
		}
		return window("window", &w.Window)
	case request.CalendarInvitations != nil:
		return unique("messageIDs", request.CalendarInvitations.MessageIDs)
	case request.CalendarReceipts != nil:
		return unique("operationIDs", request.CalendarReceipts.OperationIDs)
	case request.CalendarIngest != nil:
		return unique("messageIDs", request.CalendarIngest.MessageIDs)
	case request.CalendarRefresh != nil:
		if err := unique("accountIDs", request.CalendarRefresh.AccountIDs); err != nil {
			return err
		}
		return window("window", request.CalendarRefresh.Window)
	case request.CalendarCapabilities != nil:
		paired := request.CalendarCapabilities.PairedNode != nil && *request.CalendarCapabilities.PairedNode
		if (request.CalendarCapabilities.AccountID != nil) == paired {
			return errors.New("CalendarCapabilities names exactly one of accountID and pairedNode: true")
		}
		if request.CalendarCapabilities.NodeAccountID != nil && !paired {
			return errors.New("CalendarCapabilities names nodeAccountID only with pairedNode: true")
		}
	case request.CalendarFollowOperation != nil:
		// The followed operation is the command's own: the same ID, and the branch operation names.
		f := request.CalendarFollowOperation
		if f.OperationID != f.Command.OperationID {
			return fmt.Errorf("operationID %q isn't command.operationID %q", f.OperationID, f.Command.OperationID)
		}
		switch f.Operation {
		case api.CalendarFollowOperationOperationCreate:
			if f.Command.Create == nil {
				return errors.New("operation create follows a command with create")
			}
		case api.CalendarFollowOperationOperationResponse:
			if f.Command.Response == nil {
				return errors.New("operation response follows a command with response")
			}
		}
	}
	return nil
}

// calendarFailure maps a calendar request's error: a *CalendarProblem as calendar_failed, the rest as a read's.
func calendarFailure(ctx context.Context, err error) api.ResponseEnvelope {
	var problem *CalendarProblem
	if errors.As(err, &problem) {
		return problem.response()
	}
	var known coreErr
	if errors.As(err, &known) {
		return errorResponse(known.code, known.message)
	}
	return readFailure(ctx, err)
}

// calendarProblemError lets a read kind's AnswerFiles answer calendar_failed through readErrorResponse.
type calendarProblemError struct{ *CalendarProblem }

func (e calendarProblemError) response() api.ResponseEnvelope { return e.CalendarProblem.response() }

// calendarRead registers one calendar call (a read kind; decision 5).
func calendarRead(kind string, has func(api.Request) bool) {
	registerRead(readSpec{Kind: kind, Has: has, Validate: validateCalendarRequest, Uncancelled: always,
		AnswerFiles: func(c *core, ctx context.Context, db *sqlite.DB, request api.Request) (api.Result, error) {
			routes, err := calendarRoutes(ctx, db, calendarAccounts(request))
			if err != nil {
				return api.Result{}, err
			}
			c.debugCalendarRoutes(routes)
			result, err := c.answerCalendar(ctx, kind, request, routes, false)
			var problem *CalendarProblem
			if errors.As(err, &problem) {
				return api.Result{}, calendarProblemError{problem}
			}
			var known coreErr
			if errors.As(err, &known) {
				return api.Result{}, calendarCoreErr{known}
			}
			return result, err
		},
	})
}

// calendarCoreErr carries a coreErr (closed) through readErrorResponse.
type calendarCoreErr struct{ coreErr }

func (e calendarCoreErr) response() api.ResponseEnvelope { return errorResponse(e.code, e.message) }

// calendarSubmit registers one calendar submit (decision 5): submit only; the writer's, unless a reader may submit it.
func calendarSubmit(kind string, has func(api.Request) bool) {
	registerSubmit(submitSpec{Kind: kind, Has: has,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if !submitted {
				return errorResponse(api.CoreErrorCodeUnsupportedRequest, kind+" waits on the network or the journal: submit only")
			}
			if c.config.Role != api.CoreRoleWriter && !calendarReaderSubmits[kind] {
				return errorResponse(api.CoreErrorCodeForbidden, kind+" needs the writer core")
			}
			if err := validateCalendarRequest(request); err != nil {
				return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
			}
			var routes map[string]api.CalendarRoute
			if accounts := calendarAccounts(request); len(accounts) > 0 { // {pairedNode} names none: no store needed
				var err error
				if routes, err = c.calendarRoutesHeld(ctx, accounts); err != nil {
					return readFailure(ctx, err)
				}
			}
			result, err := c.answerCalendar(ctx, kind, request, routes, true)
			if err != nil {
				return calendarFailure(ctx, err)
			}
			return okResponse(result)
		},
	})
}

// calendarUnroutedAnswer answers ValidateCalendarDraft, DebugSeedCalendar or DebugCalendarWireCheck through its
// registered handler, or unavailable.
func (c *core) calendarUnroutedAnswer(ctx context.Context, kind string, request api.Request, submitted bool) api.ResponseEnvelope {
	if ctx == nil {
		ctx = c.ctx
	}
	answer := calendarUnrouted[kind]
	if answer == nil {
		return unavailableProblem("this core has no " + kind + " yet").response()
	}
	return answer(c, ctx, request, submitted)
}

func init() {
	calendarRead(api.CalendarAccessKind, func(r api.Request) bool { return r.CalendarAccess != nil })
	calendarRead(api.CalendarConnectionsKind, func(r api.Request) bool { return r.CalendarConnections != nil })
	calendarRead(api.CalendarWindowKind, func(r api.Request) bool { return r.CalendarWindow != nil })
	calendarRead(api.CalendarEventKind, func(r api.Request) bool { return r.CalendarEvent != nil })
	calendarRead(api.CalendarInvitationsKind, func(r api.Request) bool { return r.CalendarInvitations != nil })
	calendarRead(api.CalendarReceiptsKind, func(r api.Request) bool { return r.CalendarReceipts != nil })
	// Pure: a reader answers it before any file exists.
	registerRead(readSpec{Kind: api.ValidateCalendarDraftKind, Has: func(r api.Request) bool { return r.ValidateCalendarDraft != nil },
		Direct: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.calendarUnroutedAnswer(ctx, api.ValidateCalendarDraftKind, request, submitted)
		},
	})

	calendarSubmit(api.CalendarCapabilitiesKind, func(r api.Request) bool { return r.CalendarCapabilities != nil })
	calendarSubmit(api.CalendarRefreshKind, func(r api.Request) bool { return r.CalendarRefresh != nil })
	calendarSubmit(api.CalendarConfigureKind, func(r api.Request) bool { return r.CalendarConfigure != nil })
	calendarSubmit(api.CalendarDisconnectKind, func(r api.Request) bool { return r.CalendarDisconnect != nil })
	calendarSubmit(api.CalendarCommandKind, func(r api.Request) bool { return r.CalendarCommand != nil })
	calendarSubmit(api.CalendarFollowOperationKind, func(r api.Request) bool { return r.CalendarFollowOperation != nil })
	// P7-u3: a reader read's ingestPending, forwarded to the writer.
	calendarSubmit(api.CalendarIngestKind, func(r api.Request) bool { return r.CalendarIngest != nil })

	registerSubmit(submitSpec{Kind: api.DebugSeedCalendarKind, Has: func(r api.Request) bool { return r.DebugSeedCalendar != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if c.config.Role != api.CoreRoleWriter {
				return errorResponse(api.CoreErrorCodeForbidden, "DebugSeedCalendar needs the writer core")
			}
			return c.calendarUnroutedAnswer(ctx, api.DebugSeedCalendarKind, request, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugCalendarWireCheckKind, Has: func(r api.Request) bool { return r.DebugCalendarWireCheck != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.calendarUnroutedAnswer(ctx, api.DebugCalendarWireCheckKind, request, submitted)
		},
	})
}

// calendarChangeInterval is calendarChanged's coalescing window per account and scope (decision 5).
const calendarChangeInterval = 250 * time.Millisecond

// calendarChanges coalesces calendarChanged: the first change of an account and scope goes out at once; more within
// calendarChangeInterval go out once at its end, their operationIDs merged.
type calendarChanges struct {
	mu      sync.Mutex
	stopped bool
	pending map[calendarChangeKey]*calendarChangeWindow
}

type calendarChangeKey struct {
	accountID string
	scope     api.CalendarChangedScope
}

type calendarChangeWindow struct {
	timer      *time.Timer
	dirty      bool
	operations []string
}

// emitCalendarChanged announces a change of an account's calendar (engines call it; decision 5).
func (c *core) emitCalendarChanged(accountID string, scope api.CalendarChangedScope, operationIDs []string) {
	c.calendar().changes.note(c, calendarChangeKey{accountID: accountID, scope: scope}, operationIDs)
}

func (q *calendarChanges) note(c *core, key calendarChangeKey, operationIDs []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.stopped {
		return
	}
	if q.pending == nil {
		q.pending = map[calendarChangeKey]*calendarChangeWindow{}
	}
	if window := q.pending[key]; window != nil {
		window.dirty = true
		window.operations = mergeOperationIDs(window.operations, operationIDs)
		return
	}
	window := &calendarChangeWindow{}
	q.pending[key] = window
	window.timer = time.AfterFunc(calendarChangeInterval, func() { q.flush(c, key, window) })
	c.emit(api.CoreEvent{CalendarChanged: calendarChangedEvent(key, mergeOperationIDs(nil, operationIDs))})
}

// flush ends key's window: a change noted meanwhile goes out and opens the next window.
func (q *calendarChanges) flush(c *core, key calendarChangeKey, window *calendarChangeWindow) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.stopped || q.pending[key] != window {
		return
	}
	if !window.dirty {
		delete(q.pending, key)
		return
	}
	next := &calendarChangeWindow{}
	q.pending[key] = next
	next.timer = time.AfterFunc(calendarChangeInterval, func() { q.flush(c, key, next) })
	c.emit(api.CoreEvent{CalendarChanged: calendarChangedEvent(key, window.operations)})
}

func (q *calendarChanges) stop() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.stopped = true
	for _, window := range q.pending {
		window.timer.Stop()
	}
	q.pending = nil
}

func calendarChangedEvent(key calendarChangeKey, operationIDs []string) *api.CalendarChanged {
	event := &api.CalendarChanged{AccountID: key.accountID, Scope: key.scope}
	if len(operationIDs) > 0 {
		event.OperationIDs = operationIDs
	}
	return event
}

// mergeOperationIDs appends the IDs not already in into, in order.
func mergeOperationIDs(into, more []string) []string {
	for _, id := range more {
		if !slices.Contains(into, id) {
			into = append(into, id)
		}
	}
	return into
}
