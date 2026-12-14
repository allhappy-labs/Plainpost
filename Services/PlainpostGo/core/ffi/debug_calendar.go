package ffi

import (
	"context"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	enginecal "github.com/allhappy-labs/plainpost/services/core/engine/calendar"
	"github.com/allhappy-labs/plainpost/services/core/internal/caldavtest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
)

// DebugSeedCalendar (debugHooks only; writer only; P7-seed, plan B5): the seeded apps' calendar is this core's own,
// with a fixture standing in for the provider. Each requested account takes the route it names for as long as the
// core runs (debugCalendarRoute; its mail source isn't touched), and:
//
//   - node: an in-core fake Node answers the account's Node route instead of the lane (coreNodeTransport.Send asks
//     debugCalendarNodeFor first). Everything else is the Node route's own: the window cache fills from its answers,
//     a create is admitted pending and confirmed by the follow's next read (its invitations one read later), a
//     response confirms at once, a setup (empty/connected) fails with a cause (Google: access_not_granted, CalDAV:
//     access_denied), and capabilities offer the Node's Google client except in seeded.
//   - direct: an in-core CalDAV server (core/internal/caldavtest on 127.0.0.1; its certificate trusted by this core's
//     device engine only, debugCalendarRoots) is connected through the engine's own CalendarConfigure{caldav} and, in
//     seeded, its window refreshed. The account must be one the core knows (the engine sends as it).
//
// seeded is the week of now in timeZone (Monday first) and the days after it: one-off, recurring, all-day and
// multi-zone events over three coloured calendars, and an invitation to answer (with its mail message on the Node
// route). empty is no connection; connected is the connections without events. Seeding an account again replaces
// its fixture (a Direct account's earlier calendar is erased first). Nothing here exists without debugHooks: the
// request is refused (debug_disabled) and the hooks below find no fixture.

// debugCalendarSeeds maps a core to its seeded accounts.
var debugCalendarSeeds sync.Map // *core → *debugCalendarState

type debugCalendarState struct {
	mu     sync.Mutex
	routes map[string]api.CalendarRoute
	nodes  map[string]*debugCalendarNode
	davs   map[string]*caldavtest.Server // account → its CalDAV server
	roots  map[string]*x509.CertPool     // host:port → the server's roots
	// fetchRetry replaces the Node route's FetchRetry once a seed asked for it (fetchRetryMs); zero: the default.
	fetchRetry time.Duration
}

func (c *core) debugCalendar() *debugCalendarState {
	value, _ := debugCalendarSeeds.LoadOrStore(c, &debugCalendarState{routes: map[string]api.CalendarRoute{},
		nodes: map[string]*debugCalendarNode{}, davs: map[string]*caldavtest.Server{}, roots: map[string]*x509.CertPool{}})
	return value.(*debugCalendarState)
}

func (c *core) loadedDebugCalendar() *debugCalendarState {
	if !c.debugHooks() {
		return nil
	}
	if value, ok := debugCalendarSeeds.Load(c); ok {
		return value.(*debugCalendarState)
	}
	return nil
}

func (c *core) debugHooks() bool { return c.config.DebugHooks != nil && *c.config.DebugHooks }

// debugCalendarRoutes overrides routes for the seeded accounts (calendar.go's router).
func (c *core) debugCalendarRoutes(routes map[string]api.CalendarRoute) {
	st := c.loadedDebugCalendar()
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for id := range routes {
		if route, ok := st.routes[id]; ok {
			routes[id] = route
		}
	}
}

// debugCalendarNodeFor is the fake Node of a seeded Node-route account, nil for any other.
func (c *core) debugCalendarNodeFor(account string) *debugCalendarNode {
	st := c.loadedDebugCalendar()
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.nodes[account]
}

// debugCalendarFetchRetry is the Node route's FetchRetry a seed asked for (fetchRetryMs), zero for the default (no
// debug hooks, no seed, or none asked).
func (c *core) debugCalendarFetchRetry() time.Duration {
	st := c.loadedDebugCalendar()
	if st == nil {
		return 0
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.fetchRetry
}

// debugCalendarRoots trusts a seeded CalDAV server's certificate for its own host only (calendar_direct.go).
func (c *core) debugCalendarRoots(host string) *x509.CertPool {
	st := c.loadedDebugCalendar()
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.roots[host]
}

// debugCalendarNetwork wraps the device engine's CalDAV client: a seeded server's host trusts its roots.
func (c *core) debugCalendarNetwork(base func(*url.URL) (*http.Client, error)) func(*url.URL) (*http.Client, error) {
	return func(endpoint *url.URL) (*http.Client, error) {
		if roots := c.debugCalendarRoots(endpoint.Host); roots != nil {
			return enginecal.DeviceNetworkWithRoots(roots, nil).CalDAV(endpoint)
		}
		return base(endpoint)
	}
}

// closeDebugCalendar stops the core's CalDAV servers (closeCalendar).
func (c *core) closeDebugCalendar() {
	value, ok := debugCalendarSeeds.LoadAndDelete(c)
	if !ok {
		return
	}
	st := value.(*debugCalendarState)
	st.mu.Lock()
	davs := st.davs
	st.davs = map[string]*caldavtest.Server{}
	st.mu.Unlock()
	for _, dav := range davs {
		dav.Close()
	}
}

func answerDebugSeedCalendar(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
	seed := request.DebugSeedCalendar
	zone := "UTC"
	if seed.TimeZone != nil {
		zone = *seed.TimeZone
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "DebugSeedCalendar: time zone "+zone+" doesn't load")
	}
	now := time.UnixMilli(seed.Now).In(loc)
	if seed.FetchRetryMs != nil {
		st := c.debugCalendar()
		st.mu.Lock()
		st.fetchRetry = time.Duration(*seed.FetchRetryMs) * time.Millisecond
		st.mu.Unlock()
	}
	for _, account := range seed.Accounts {
		var err error
		switch account.Route {
		case api.CalendarRouteNode:
			err = c.seedNodeCalendar(ctx, account.AccountID, seed.Scenario, now)
		case api.CalendarRouteDirect:
			err = c.seedDirectCalendar(ctx, account.AccountID, seed.Scenario, now)
		default:
			return errorResponse(api.CoreErrorCodeInvalidRequest, "DebugSeedCalendar: route "+string(account.Route))
		}
		if err != nil {
			return calendarFailure(ctx, err)
		}
	}
	return okResponse(api.Result{Accepted: &api.Accepted{}})
}

func init() {
	registerCalendarUnrouted(api.DebugSeedCalendarKind, answerDebugSeedCalendar)
}

// --- The Node route's fixture ---

func (c *core) seedNodeCalendar(ctx context.Context, account string, scenario api.DebugSeedCalendarScenario, now time.Time) error {
	node := newDebugCalendarNode(scenario, now, func() time.Time { return c.nodeLaneOptions().Clock.Now() })
	st := c.debugCalendar()
	st.mu.Lock()
	st.routes[account] = api.CalendarRouteNode
	st.nodes[account] = node
	st.mu.Unlock()
	// The Node cache starts filled (capabilities and connections), as after a Node's first answer: the account's
	// CalendarAccess is ready (or connect) from the first call, never "not read yet".
	routes := map[string]api.CalendarRoute{account: api.CalendarRouteNode}
	result, err := c.answerCalendar(ctx, api.CalendarRefreshKind, api.Request{CalendarRefresh: &api.CalendarRefresh{AccountIDs: []string{account}}}, routes, true)
	if err != nil {
		return err
	}
	if states := result.CalendarRefreshResult; states != nil && len(states.Accounts) == 1 && states.Accounts[0].Problem != nil {
		return &CalendarProblem{Category: states.Accounts[0].Problem.Category, Message: "DebugSeedCalendar: the seeded Node's first read failed"}
	}
	// The invitation's message is read too, so its card and the event's responses answer from the first call.
	node.mu.Lock()
	invitations := node.invitations([]string{debugInvitedMessageID})
	node.mu.Unlock()
	if len(invitations) == 0 {
		return nil
	}
	body, err := wire.EncodeCalendarJSON(invitations)
	if err != nil {
		return err
	}
	db, release, err := c.calendarStore(ctx)
	if err != nil {
		return err
	}
	defer release()
	return db.PutNodeInvitations(ctx, account, map[string][]byte{debugInvitedMessageID: body}, c.nodeLaneOptions().Clock.Now())
}

// debugCalendarNode is the fake Node: the node-calendar-v1 routes the Node route's client sends, over one account's
// fixture (the Swift DebugSeededCalendarNode this replaced, in the core).
type debugCalendarNode struct {
	mu       sync.Mutex
	scenario api.DebugSeedCalendarScenario
	clock    func() time.Time
	events   map[string]debugCalendarEvent
	receipts map[string]wire.CalendarReceipt
	creates  map[string]calendar.Create
	// pendingAsks counts the reads of debugPendingMessageID: the first is the Node's placeholder.
	pendingAsks int
}

type debugCalendarEvent struct {
	event      wire.CalendarEvent
	start, end time.Time
}

const (
	debugInvitedEventID   = "soon-invited"
	debugInvitedMessageID = "seeded-invitation-message"
	// debugPendingMessageID is a message whose calendar part the fake Node hasn't parsed on the first read (the
	// pending_parse placeholder) and has on every later one: the seeded invitation again. No seeded thread names it;
	// the Swift tests ask for it to wait on the core's own calendarChanged{invitations} (R7).
	debugPendingMessageID = "seeded-invitation-pending-message"
	debugGoogleClientID   = "seeded-calendar.apps.googleusercontent.com"
	debugSettingsID       = "10000000-0000-4000-8000-000000000009"
	debugMeetURL          = "https://meet.google.com/aaa-bbbb-ccc"
	// debugSeededNodeID scopes a seeded account's operations (calendarNodeScope), as a Node account's Node does.
	debugSeededNodeID = "seeded-calendar-node"
)

// debugCalendarConnections: Google (Work, read-only Holidays) and CalDAV (Home), each calendar its own colour.
func debugCalendarConnections(zone string) []wire.CalendarConnection {
	return []wire.CalendarConnection{
		{ID: "google", Generation: 1, Kind: "google", SendingMailbox: "", AttendeeAddress: "sam@work.example", Delivery: "google", Enabled: true,
			Calendars: []wire.CalendarCollection{
				{ID: "work", Name: "Work", Color: "#557AC6", Timezone: zone, Writable: true, Scheduling: true, Meet: true},
				{ID: "holidays", Name: "Holidays", Color: "#999999", Timezone: zone},
			}},
		{ID: "caldav", Generation: 1, Kind: "caldav", SendingMailbox: "personal", AttendeeAddress: "sam@home.example", Delivery: "email", Enabled: true,
			Calendars: []wire.CalendarCollection{{ID: "home", Name: "Home", Color: "#488A78", Timezone: zone, Writable: true}}},
	}
}

// debugDay is the start of day days after day's (a wall day in loc).
func debugDay(day time.Time, days int) time.Time {
	return calendar.WallDay(day.Year(), day.Month(), day.Day()+days, day.Location())
}

func debugAt(day time.Time, days, hour, minute int) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day()+days, hour, minute, 0, 0, day.Location())
}

func newDebugCalendarNode(scenario api.DebugSeedCalendarScenario, now time.Time, clock func() time.Time) *debugCalendarNode {
	n := &debugCalendarNode{scenario: scenario, clock: clock, events: map[string]debugCalendarEvent{},
		receipts: map[string]wire.CalendarReceipt{}, creates: map[string]calendar.Create{}}
	if scenario != api.DebugSeedCalendarScenarioSeeded {
		return n
	}
	loc := now.Location()
	today := debugDay(now, 0)
	week := debugDay(today, -((int(today.Weekday()) + 6) % 7)) // Monday
	add := func(e wire.CalendarEvent, start, end time.Time) {
		n.events[e.ID] = debugCalendarEvent{event: e, start: start, end: end}
	}
	timed := func(id, title, calendarID string, start time.Time, minutes int) {
		end := start.Add(time.Duration(minutes) * time.Minute)
		add(debugEvent(id, title, calendarID, debugWall(start), debugWall(end)), start, end)
	}
	// This week: a working week, the 13:00 hour free every day (the iPhone's slot tests tap it).
	for _, e := range []struct {
		id, title, calendar string
		day, hour, minutes  int
	}{
		{"standup", "Team check-in", "work", 0, 9, 45}, {"focus", "Product direction", "work", 1, 10, 90},
		{"lunch", "Lunch with Anna", "home", 2, 12, 60}, {"review", "Design review", "work", 3, 14, 60},
		{"walk", "Afternoon walk", "work", 4, 16, 45},
	} {
		timed(e.id, e.title, e.calendar, debugAt(week, e.day, e.hour, 0), e.minutes)
	}
	review := n.events["review"]
	review.event.ConferenceURL = debugMeetURL
	n.events["review"] = review
	// Recurring: a weekly Monday series, the week before last to next week (one occurrence each).
	for w := -2; w <= 1; w++ {
		start := debugAt(week, 7*w, 8, 0)
		e := debugEvent(fmt.Sprintf("weekly-%s", start.Format("20060102")), "Weekly planning", "work", debugWall(start), debugWall(start.Add(30*time.Minute)))
		e.Recurring, e.RecurrenceID, e.CanEditSeries = true, start.UTC().Format("20060102T150405Z"), true
		add(e, start, start.Add(30*time.Minute))
	}
	// Multi-zone: a call kept in New York's time, Wednesday 09:00 there.
	if ny, err := time.LoadLocation("America/New_York"); err == nil {
		day := debugDay(week, 2)
		start := time.Date(day.Year(), day.Month(), day.Day(), 9, 0, 0, 0, ny)
		e := debugEvent("call-new-york", "Call with New York", "work", debugWallIn(start, ny), debugWallIn(start.Add(30*time.Minute), ny))
		add(e, start, start.Add(30*time.Minute))
	}
	// All-day: a read-only holiday on Sunday, and a two-day offsite from the day after tomorrow.
	allDay := func(id, title, calendarID string, start, end time.Time) {
		e := debugEvent(id, title, calendarID, calendar.CalendarTime{Kind: "date", Value: start.Format("2006-01-02"), Timezone: loc.String()},
			calendar.CalendarTime{Kind: "date", Value: end.Format("2006-01-02"), Timezone: loc.String()})
		e.CanEditOccurrence = calendarID != "holidays"
		add(e, start, end)
	}
	allDay("holiday", "Public holiday", "holidays", debugDay(week, 6), debugDay(week, 7))
	// The days ahead, for the agenda (one of them 75 days out, past empty pages).
	for _, e := range []struct {
		id, title, calendar string
		day, hour           int
	}{{"soon-a", "Roadmap sync", "work", 1, 9}, {"soon-b", "Dentist", "home", 1, 15}, {"soon-c", "Quarterly planning", "work", 3, 11}, {"soon-far", "Annual review", "work", 75, 10}} {
		timed(e.id, e.title, e.calendar, debugAt(today, e.day, e.hour, 0), 60)
	}
	allDay("soon-offsite", "Team offsite", "work", debugDay(today, 2), debugDay(today, 3))
	// An invitation to answer, with its message.
	start := debugAt(today, 1, 11, 0)
	invited := debugEvent(debugInvitedEventID, "Design critique", "work", debugWall(start), debugWall(start.Add(time.Hour)))
	invited.Organizer, invited.Response, invited.CanRespond = "anna@work.example", "needsAction", true
	invited.MessageID, invited.ConferenceURL = debugInvitedMessageID, debugMeetURL
	add(invited, start, start.Add(time.Hour))
	return n
}

// debugWall is t as a date_time in its own zone (wall clock and the zone's name).
func debugWall(t time.Time) calendar.CalendarTime { return debugWallIn(t, t.Location()) }

func debugWallIn(t time.Time, loc *time.Location) calendar.CalendarTime {
	return calendar.CalendarTime{Kind: "date_time", Value: t.In(loc).Format("2006-01-02T15:04:05"), Timezone: loc.String()}
}

func debugEvent(id, title, calendarID string, start, end calendar.CalendarTime) wire.CalendarEvent {
	connection := "google"
	if calendarID == "home" {
		connection = "caldav"
	}
	return wire.CalendarEvent{ID: id, ConnectionID: connection, CalendarID: calendarID, Organizer: "sam@work.example", Revision: "v1",
		Title: title, Start: start, End: end, AttendeeAddress: "sam@work.example", Response: "accepted", CanEditOccurrence: true}
}

// Send answers one request of the Node route's client (nodeclient.Transport's shape).
func (n *debugCalendarNode) Send(_ context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	status, body, err := n.answer(request)
	if err != nil {
		return nodeclient.Response{}, err
	}
	return nodeclient.Response{Status: status, Header: http.Header{}, Body: body}, nil
}

func (n *debugCalendarNode) answer(request nodeclient.Request) (int, []byte, error) {
	settings := n.scenario != api.DebugSeedCalendarScenarioSeeded
	zone := "UTC"
	if e, ok := n.events["standup"]; ok {
		zone = e.event.Start.Timezone
	}
	ok := func(kind string, value any) (int, []byte, error) {
		body, err := wire.EncodeFamily(kind, value)
		return 200, body, err
	}
	switch strings.TrimPrefix(request.Path, "/v1/calendar/") {
	case "capabilities":
		caps := wire.CalendarCapabilities{Version: 1, Providers: []string{"google", "caldav"}, Enabled: true}
		if settings {
			client := debugGoogleClientID
			caps.Google = wire.CalendarGoogleAvailability{Configured: true, ClientID: &client}
		}
		return ok("capabilities", caps)
	case "connections/read":
		connections := []wire.CalendarConnection{}
		if n.scenario != api.DebugSeedCalendarScenarioEmpty {
			connections = debugCalendarConnections(zone)
		}
		return ok("connections-result", wire.CalendarConnectionsResult{Connections: connections})
	case "connections/configure":
		if !settings {
			return 404, nil, nil
		}
		var r wire.CalendarConnectionRequest
		if err := wire.DecodeFamily(request.Body, "connection-command", &r); err != nil {
			return 400, nil, nil
		}
		command := r.Command
		connection := wire.CalendarConnection{ID: debugSettingsID, Generation: 1, Kind: command.Kind, Delivery: "email", Calendars: []wire.CalendarCollection{}}
		if command.SendingMailboxID != nil {
			connection.SendingMailbox = *command.SendingMailboxID
		}
		if command.AttendeeAddress != nil {
			connection.AttendeeAddress = *command.AttendeeAddress
		}
		code := "access_denied"
		if command.Kind == "google" {
			connection.Delivery, code = "google", "access_not_granted"
		}
		return ok("connection-result", wire.CalendarConnectionResult{Connection: connection, OperationID: command.OperationID, State: "failed", Code: code})
	case "window":
		var r wire.CalendarWindowRequest
		if err := wire.DecodeFamily(request.Body, "window-request", &r); err != nil {
			return 400, nil, nil
		}
		events := []wire.CalendarEvent{}
		for _, e := range n.events {
			if e.start.Before(r.Window.End) && e.end.After(r.Window.Start) {
				events = append(events, e.event)
			}
		}
		sort.Slice(events, func(i, j int) bool { return events[i].ID < events[j].ID })
		return ok("window-result", wire.CalendarWindowResult{Events: events, Window: r.Window, Coverage: "complete",
			RefreshedAt: n.clock().UTC().Format(time.RFC3339), Failures: map[string]string{}})
	case "event":
		var r wire.CalendarEventRequest
		if err := wire.DecodeFamily(request.Body, "event-request", &r); err != nil {
			return 400, nil, nil
		}
		e, found := n.events[r.EventID]
		if !found {
			return 409, nil, nil
		}
		return ok("event-result", wire.CalendarEventResult{Event: e.event})
	case "invitations":
		var r wire.CalendarInvitationReadRequest
		if err := wire.DecodeFamily(request.Body, "invitation-read-request", &r); err != nil {
			return 400, nil, nil
		}
		return ok("invitation-read-result", wire.CalendarInvitationReadResult{Invitations: n.invitations(r.MessageIDs)})
	case "commands":
		var r wire.CalendarCommandRequest
		if err := wire.DecodeFamily(request.Body, "command-request", &r); err != nil {
			return 400, nil, nil
		}
		command := r.Command
		id := command.OperationID
		if _, seen := n.receipts[id]; !seen && command.Create != nil {
			delivery := calendar.StepState("not_needed")
			if len(command.Create.Guests) > 0 {
				delivery = "pending"
			}
			n.creates[id] = *command.Create
			n.receipts[id] = wire.CalendarReceipt{OperationID: id, Owner: "google", Calendar: "pending", Delivery: delivery, Event: calendar.EventID("created-" + id)}
		}
		if _, seen := n.receipts[id]; !seen && command.Response != nil {
			if e, found := n.events[debugInvitedEventID]; found {
				e.event.Response = *command.Response
				n.events[debugInvitedEventID] = e
				n.receipts[id] = wire.CalendarReceipt{OperationID: id, Owner: "google", Calendar: "confirmed", Delivery: "not_needed",
					Event: debugInvitedEventID, Revision: "2"}
			}
		}
		receipt, found := n.receipts[id]
		if !found {
			return 409, nil, nil
		}
		return ok("command-result", wire.CalendarCommandResult{Receipt: receipt})
	case "operations/read":
		var r wire.CalendarOperationReadRequest
		if err := wire.DecodeFamily(request.Body, "operation-read-request", &r); err != nil {
			return 400, nil, nil
		}
		result := wire.CalendarOperationReadResult{Receipts: []wire.CalendarReceipt{}, UnknownOperationIDs: []string{}}
		for _, id := range r.OperationIDs {
			if _, found := n.receipts[id]; !found {
				result.UnknownOperationIDs = append(result.UnknownOperationIDs, id)
				continue
			}
			result.Receipts = append(result.Receipts, n.advance(id))
		}
		return ok("operation-read-result", result)
	}
	return 404, nil, nil
}

// invitations are the seeded invitation's, when its message is asked for; debugPendingMessageID answers the Node's
// pending_parse placeholder on its first read, then the seeded invitation under its own ID.
func (n *debugCalendarNode) invitations(messageIDs []string) []wire.CalendarInvitation {
	invitations := []wire.CalendarInvitation{}
	e, found := n.events[debugInvitedEventID]
	if !found {
		return invitations
	}
	start, end, eventID := e.event.Start, e.event.End, calendar.EventID(e.event.ID)
	invited := func(id calendar.InvitationID, messageID string) wire.CalendarInvitation {
		return wire.CalendarInvitation{ID: id, Event: eventID, MessageID: messageID,
			UID: "seeded-uid", Organizer: e.event.Organizer, AttendeeAddress: e.event.AttendeeAddress, Method: "REQUEST", Revision: "1",
			State: "actionable", Stamp: "20261101T000000Z", Title: e.event.Title, Start: &start, End: &end, CalendarEventID: &eventID}
	}
	if slices.Contains(messageIDs, debugInvitedMessageID) {
		invitations = append(invitations, invited("seeded-invitation", debugInvitedMessageID))
	}
	if slices.Contains(messageIDs, debugPendingMessageID) {
		n.pendingAsks++
		if n.pendingAsks == 1 {
			invitations = append(invitations, wire.CalendarInvitation{ID: "seeded-invitation-pending", Event: eventID,
				MessageID: debugPendingMessageID, UID: "seeded-uid", State: "unresolved", Revision: calendar.InvitationPendingParse})
		} else {
			invitations = append(invitations, invited("seeded-invitation-pending", debugPendingMessageID))
		}
	}
	return invitations
}

// advance moves a create one step per read: its calendar write confirms (the event appears), then its invitations.
func (n *debugCalendarNode) advance(id string) wire.CalendarReceipt {
	receipt := n.receipts[id]
	create, isCreate := n.creates[id]
	switch {
	case !isCreate:
	case receipt.Calendar == "pending":
		receipt.Calendar, receipt.Revision = "confirmed", "v1"
		e := debugEvent(string(receipt.Event), create.Title, string(create.Calendar), create.Start, create.End)
		e.Location, e.Notes = create.Location, create.Notes
		start, end := debugInstant(create.Start), debugInstant(create.End)
		n.events[e.ID] = debugCalendarEvent{event: e, start: start, end: end}
	case receipt.Delivery == "pending":
		receipt.Delivery = "confirmed"
	}
	n.receipts[id] = receipt
	return receipt
}

// debugInstant is a create's time as an instant (its zone's, or UTC when it doesn't resolve).
func debugInstant(t calendar.CalendarTime) time.Time {
	resolved, err := calendar.ResolveTimes(t, t, time.UTC)
	if err != nil {
		return time.Time{}
	}
	return resolved.Start
}

// --- The Direct route's fixture ---

func (c *core) seedDirectCalendar(ctx context.Context, account string, scenario api.DebugSeedCalendarScenario, now time.Time) error {
	st := c.debugCalendar()
	st.mu.Lock()
	st.routes[account] = api.CalendarRouteDirect
	delete(st.nodes, account)
	old := st.davs[account]
	delete(st.davs, account)
	if old != nil {
		delete(st.roots, debugHost(old.Endpoint()))
	}
	st.mu.Unlock()
	if old != nil {
		old.Close()
	}
	// The account's earlier calendar goes: its connection names a server this run doesn't have.
	if err := c.directCalendarRemoveAccount(ctx, account); err != nil {
		return err
	}
	if scenario == api.DebugSeedCalendarScenarioEmpty {
		return nil
	}
	dav := caldavtest.Start(caldavtest.Options{Calendars: 2, SyncCollection: true, Names: []string{"Work", "Home"}, Colors: []string{"#557AC6", "#488A78"}})
	st.mu.Lock()
	st.davs[account] = dav
	st.roots[debugHost(dav.Endpoint())] = dav.Roots()
	st.mu.Unlock()

	routes := map[string]api.CalendarRoute{account: api.CalendarRouteDirect}
	result, err := c.answerCalendar(ctx, api.CalendarConfigureKind, api.Request{CalendarConfigure: &api.CalendarConfigure{AccountID: account,
		Command: api.CalendarConfigureCommand{CalendarConfigureCalDAV: &api.CalendarConfigureCalDAV{OperationID: "seeded-caldav-" + account,
			Caldav: api.CalendarWireCalDAVConfiguration{Endpoint: dav.Endpoint(), Username: caldavtest.Username, Password: caldavtest.Password,
				ApprovedRedirectOrigins: []string{}}}}}}, routes, true)
	if err != nil {
		return err
	}
	connection := result.CalendarConnectionResult
	if connection == nil || connection.State != api.CalendarWireStepStateConfirmed {
		return unavailableProblem(fmt.Sprintf("DebugSeedCalendar: the seeded CalDAV setup didn't confirm: %+v", connection))
	}
	if scenario != api.DebugSeedCalendarScenarioSeeded {
		return nil
	}
	for name, data := range debugDirectObjects(now, connection.Connection.AttendeeAddress) {
		calendarIndex := 0
		if strings.HasPrefix(name, "home-") {
			calendarIndex = 1
		}
		dav.PutIn(calendarIndex, name+".ics", data)
	}
	today := debugDay(now, 0)
	window := api.CalendarWireWindow{Start: debugDay(today, -7).Format(time.RFC3339), End: debugDay(today, 24).Format(time.RFC3339), Timezone: now.Location().String()}
	_, err = c.answerCalendar(ctx, api.CalendarRefreshKind, api.Request{CalendarRefresh: &api.CalendarRefresh{AccountIDs: []string{account}, Window: &window}}, routes, true)
	return err
}

func debugHost(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil {
		return u.Host
	}
	return ""
}

// debugDirectObjects is the seeded scenario as CalDAV resources (name → iCalendar), "home-" ones in the Home
// calendar: a one-off, a weekly series (RRULE), an all-day offsite, a call in New York's time and an invitation to
// attendee from another organizer.
func debugDirectObjects(now time.Time, attendee string) map[string]string {
	zone := now.Location().String()
	today := debugDay(now, 0)
	week := debugDay(today, -((int(today.Weekday()) + 6) % 7))
	local := func(t time.Time) string { return t.Format("20060102T150405") }
	event := func(uid, lines string) string {
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost seeded calendar//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20261101T090000Z\r\n" + lines + "END:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	timed := func(start time.Time, minutes int, tz string) string {
		return "DTSTART;TZID=" + tz + ":" + local(start) + "\r\nDTEND;TZID=" + tz + ":" + local(start.Add(time.Duration(minutes)*time.Minute)) + "\r\n"
	}
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		ny = time.UTC
	}
	call := debugDay(week, 2)
	callStart := time.Date(call.Year(), call.Month(), call.Day(), 9, 0, 0, 0, ny)
	objects := map[string]string{
		"standup": event("seeded-standup", timed(debugAt(week, 0, 9, 0), 45, zone)+"SUMMARY:Team check-in\r\n"),
		"weekly":  event("seeded-weekly", timed(debugAt(week, -14, 8, 0), 30, zone)+"RRULE:FREQ=WEEKLY;COUNT=4\r\nSUMMARY:Weekly planning\r\n"),
		"offsite": event("seeded-offsite", "DTSTART;VALUE=DATE:"+debugDay(today, 2).Format("20060102")+"\r\nDTEND;VALUE=DATE:"+
			debugDay(today, 3).Format("20060102")+"\r\nSUMMARY:Team offsite\r\n"),
		"call-new-york": event("seeded-call-new-york", timed(callStart, 30, ny.String())+"SUMMARY:Call with New York\r\n"),
		"home-lunch":    event("seeded-lunch", timed(debugAt(week, 2, 12, 0), 60, zone)+"SUMMARY:Lunch with Anna\r\n"),
	}
	if attendee != "" {
		objects["invited"] = event("seeded-invited", timed(debugAt(today, 1, 11, 0), 60, zone)+"SUMMARY:Design critique\r\n"+
			"ORGANIZER:mailto:anna@work.example\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:anna@work.example\r\n"+
			"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:"+attendee+"\r\n")
	}
	return objects
}
