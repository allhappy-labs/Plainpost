package ffi

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

// The seeded apps' calendar (P7-seed): DebugSeedCalendar on a writer core with debug hooks.

const (
	seedAccount = "seeded-calendar"
	// seedNow is Friday 13 November 2026, 10:00 in Berlin: its week starts Monday the 9th.
	seedNow    = 1794560400000
	seedWindow = `{"start":"2026-11-09T00:00:00+01:00","end":"2026-11-16T00:00:00+01:00","timezone":"Europe/Berlin"}`
	seedAhead  = `{"start":"2027-01-20T00:00:00+01:00","end":"2027-02-01T00:00:00+01:00","timezone":"Europe/Berlin"}`
)

func seedCalendar(scenario, route string, accounts ...string) string {
	list := ""
	for i, id := range accounts {
		if i > 0 {
			list += ","
		}
		list += fmt.Sprintf(`{"accountID":%q,"route":%q}`, id, route)
	}
	return fmt.Sprintf(`{"kind":"DebugSeedCalendar","scenario":%q,"accounts":[%s],"now":%d,"timeZone":"Europe/Berlin"}`, scenario, list, int64(seedNow))
}

func berlin(t *testing.T, value string) int64 {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	at, err := time.ParseInLocation("2006-01-02T15:04", value, loc)
	if err != nil {
		t.Fatal(err)
	}
	return at.UnixMilli()
}

func windowEvents(t *testing.T, w *accountWorld, account, window string) map[string]api.CalendarWindowEvent {
	t.Helper()
	result := w.ok(w.call(`{"kind":"CalendarWindow","accountIDs":["` + account + `"],"window":` + window + `,"showDeclined":false}`)).CalendarWindowResult
	out := map[string]api.CalendarWindowEvent{}
	for _, e := range result.Events {
		out[e.Event.ID] = e
	}
	return out
}

func TestDebugSeedCalendarNeedsDebugHooks(t *testing.T) {
	w := newAccountWorld(t, map[string]any{"debugHooks": false})
	if response := w.submit(seedCalendar("seeded", "node", seedAccount)); response.Ok || response.Error.Code != api.CoreErrorCodeDebugDisabled {
		t.Fatalf("without debug hooks: %+v", response)
	}
	// Nothing was seeded: the account routes as its (missing) mail source says, Direct.
	access := w.ok(w.call(`{"kind":"CalendarAccess","accountID":"` + seedAccount + `"}`)).CalendarAccessResult
	if access.Route != api.CalendarRouteDirect {
		t.Fatalf("access %+v", access)
	}
}

// The Node route's fixture: the window cache fills from the fake Node's answers, as from a Node's.
func TestDebugSeedCalendarNodeSeeded(t *testing.T) {
	w := newAccountWorld(t, nil)
	Lifecycle(w.handle, LifecycleForeground) // the follow loop runs in the core's wake group, as in the apps
	w.ok(w.submit(seedCalendar("seeded", "node", seedAccount)))
	access := w.ok(w.call(`{"kind":"CalendarAccess","accountID":"` + seedAccount + `"}`)).CalendarAccessResult
	if access.Route != api.CalendarRouteNode || access.State != api.CalendarAccessStateReady {
		t.Fatalf("the seeded account takes the Node route, its cache filled (ready from the first call): %+v", access)
	}
	refresh := w.ok(w.submit(`{"kind":"CalendarRefresh","accountIDs":["` + seedAccount + `"],"window":` + seedWindow + `,"subscribe":true}`)).CalendarRefreshResult
	if len(refresh.Accounts) != 1 || refresh.Accounts[0].Problem != nil || refresh.Accounts[0].Coverage == nil || *refresh.Accounts[0].Coverage != "complete" {
		t.Fatalf("refresh %+v", refresh)
	}
	if access := w.ok(w.call(`{"kind":"CalendarAccess","accountID":"` + seedAccount + `"}`)).CalendarAccessResult; access.State != api.CalendarAccessStateReady {
		t.Fatalf("access after the refresh: %+v", access)
	}
	connections := w.ok(w.call(`{"kind":"CalendarConnections","accountIDs":["` + seedAccount + `"]}`)).CalendarConnectionsResult
	if len(connections.Accounts) != 1 || len(connections.Accounts[0].Connections) != 2 {
		t.Fatalf("connections %+v", connections)
	}

	week := windowEvents(t, w, seedAccount, seedWindow)
	for id, want := range map[string]struct {
		start int64
		color string
	}{
		"standup":         {berlin(t, "2026-11-09T09:00"), "#557AC6"},
		"lunch":           {berlin(t, "2026-11-11T12:00"), "#488A78"},
		"review":          {berlin(t, "2026-11-12T14:00"), "#557AC6"},
		"weekly-20261109": {berlin(t, "2026-11-09T08:00"), "#557AC6"},
		// 09:00 in New York is 15:00 in Berlin.
		"call-new-york": {berlin(t, "2026-11-11T15:00"), "#557AC6"},
		"holiday":       {berlin(t, "2026-11-15T00:00"), "#999999"},
		"soon-invited":  {berlin(t, "2026-11-14T11:00"), "#557AC6"},
		"soon-offsite":  {berlin(t, "2026-11-15T00:00"), "#557AC6"},
	} {
		got, ok := week[id]
		if !ok {
			t.Fatalf("%s isn't in the week: %v", id, slices.Collect(func(yield func(string) bool) {
				for id := range week {
					if !yield(id) {
						return
					}
				}
			}))
		}
		if got.StartInstant != want.start || got.Color != want.color || got.AccountID != seedAccount {
			t.Errorf("%s: start %d color %s account %s, want %d %s", id, got.StartInstant, got.Color, got.AccountID, want.start, want.color)
		}
	}
	if e := week["weekly-20261109"].Event; !e.Recurring || e.RecurrenceID == "" {
		t.Errorf("the weekly event is an occurrence: %+v", e)
	}
	if e := week["call-new-york"].Event; e.Start.Timezone != "America/New_York" {
		t.Errorf("the call keeps its zone: %+v", e.Start)
	}
	if day := week["holiday"].StartDay; day == nil || *day != "2026-11-15" {
		t.Errorf("the holiday is all-day: %+v", week["holiday"])
	}
	for at := berlin(t, "2026-11-09T13:00"); at < berlin(t, "2026-11-16T00:00"); at += 24 * 3600 * 1000 {
		for id, e := range week {
			if e.StartDay == nil && e.StartInstant < at+30*60*1000 && e.EndInstant > at {
				t.Errorf("%s takes the 13:00 slot the iPhone's tests tap", id)
			}
		}
	}
	// Seventy-five days out, for the agenda's paging.
	w.ok(w.submit(`{"kind":"CalendarRefresh","accountIDs":["` + seedAccount + `"],"window":` + seedAhead + `}`))
	if far, ok := windowEvents(t, w, seedAccount, seedAhead)["soon-far"]; !ok || far.StartInstant != berlin(t, "2027-01-27T10:00") {
		t.Fatalf("soon-far: %+v", far)
	}

	// The invitation: its message reads it, and a response confirms at once.
	// Read already: the first call answers it.
	if result := w.ok(w.call(`{"kind":"CalendarInvitations","accountID":"` + seedAccount + `","messageIDs":["seeded-invitation-message"]}`)).CalendarInvitationsResult; len(result.Invitations) != 1 || result.Invitations[0].EventID != "soon-invited" {
		t.Fatalf("invitations %+v", result)
	}
	respond := `{"operationID":"op-respond","connectionID":"google","generation":1,"eventID":"soon-invited","invitationID":"seeded-invitation","revision":"v1","scope":"occurrence","response":"accepted"}`
	receipt := w.ok(w.submit(`{"kind":"CalendarCommand","accountID":"` + seedAccount + `","command":` + respond + `}`)).CalendarCommandResult.Receipt
	if receipt.Calendar != api.CalendarWireStepStateConfirmed {
		t.Fatalf("response receipt %+v", receipt)
	}

	// A create is pending, then confirmed by the follow's read; the event is in the window after.
	create := `{"operationID":"op-create","connectionID":"google","generation":1,"eventID":"","invitationID":"","revision":"","scope":"occurrence","create":{"calendarID":"work","title":"Budget review","location":"","notes":"","start":{"kind":"date_time","value":"2026-11-13T15:00:00","timezone":"Europe/Berlin"},"end":{"kind":"date_time","value":"2026-11-13T15:30:00","timezone":"Europe/Berlin"},"repeat":"none","guests":["maria@example.com"],"conference":"none"}}`
	receipt = w.ok(w.submit(`{"kind":"CalendarCommand","accountID":"` + seedAccount + `","command":` + create + `}`)).CalendarCommandResult.Receipt
	if receipt.Calendar != api.CalendarWireStepStatePending || receipt.Delivery != api.CalendarWireStepStatePending {
		t.Fatalf("create receipt %+v", receipt)
	}
	waitUntil(t, "the create confirmed", func() bool {
		receipts := w.ok(w.call(`{"kind":"CalendarReceipts","accountID":"` + seedAccount + `","operationIDs":["op-create"]}`)).CalendarReceiptsResult
		return len(receipts.Receipts) == 1 && receipts.Receipts[0].Calendar == api.CalendarWireStepStateConfirmed && receipts.Receipts[0].Delivery == api.CalendarWireStepStateConfirmed
	})
	w.ok(w.submit(`{"kind":"CalendarRefresh","accountIDs":["` + seedAccount + `"],"window":` + seedWindow + `,"subscribe":true}`))
	if created, ok := windowEvents(t, w, seedAccount, seedWindow)["created-op-create"]; !ok || created.StartInstant != berlin(t, "2026-11-13T15:00") {
		t.Fatalf("the created event: %+v", created)
	}

	// The seeded scenario's capabilities: the calendar on, no Google client (Settings' scenarios offer one).
	caps := w.ok(w.submit(`{"kind":"CalendarCapabilities","accountID":"` + seedAccount + `"}`)).CalendarCapabilitiesResult
	if !caps.Enabled || caps.Google.Configured {
		t.Fatalf("capabilities %+v", caps)
	}
}

// Settings › Calendars: empty has no connections and a setup that fails with its cause; connected has two.
func TestDebugSeedCalendarNodeSettings(t *testing.T) {
	w := newAccountWorld(t, nil)
	w.ok(w.submit(seedCalendar("empty", "node", seedAccount)))
	w.ok(w.submit(`{"kind":"CalendarRefresh","accountIDs":["` + seedAccount + `"]}`))
	connections := w.ok(w.call(`{"kind":"CalendarConnections","accountIDs":["` + seedAccount + `"]}`)).CalendarConnectionsResult
	if len(connections.Accounts) != 1 || len(connections.Accounts[0].Connections) != 0 || connections.Accounts[0].Problem != nil {
		t.Fatalf("empty: %+v", connections)
	}
	if access := w.ok(w.call(`{"kind":"CalendarAccess","accountID":"` + seedAccount + `"}`)).CalendarAccessResult; access.State != api.CalendarAccessStateConnect {
		t.Fatalf("empty access: %+v", access)
	}
	caps := w.ok(w.submit(`{"kind":"CalendarCapabilities","accountID":"` + seedAccount + `"}`)).CalendarCapabilitiesResult
	if !caps.Google.Configured || caps.Google.ClientID == nil || *caps.Google.ClientID != debugGoogleClientID {
		t.Fatalf("Settings offer the Node's Google client: %+v", caps)
	}
	for kind, code := range map[string]string{"caldav": "access_denied", "google": "access_not_granted"} {
		configuration := `"caldav":{"endpoint":"https://dav.example.test","username":"sam","password":"wrong","approvedRedirectOrigins":[]}`
		if kind == "google" {
			configuration = `"google":{"authorizationCode":"code","codeVerifier":"verifier-verifier-verifier-verifier-verifier","clientID":"` + debugGoogleClientID + `","redirectURI":"http://127.0.0.1:1/callback"}`
		}
		command := `{"kind":"node","command":{"operationID":"op-setup-` + kind + `","expectedGeneration":0,"kind":"` + kind + `","configuration":{` + configuration + `},"sendingMailboxID":null,"attendeeAddress":"sam@home.example"}}`
		result := w.ok(w.submit(`{"kind":"CalendarConfigure","accountID":"` + seedAccount + `","command":` + command + `}`)).CalendarConnectionResult
		if result.State != api.CalendarWireStepStateFailed || result.Code == nil || string(*result.Code) != code {
			t.Errorf("%s setup: %+v", kind, result)
		}
	}

	w.ok(w.submit(seedCalendar("connected", "node", seedAccount)))
	w.ok(w.submit(`{"kind":"CalendarRefresh","accountIDs":["` + seedAccount + `"],"window":` + seedWindow + `}`))
	connections = w.ok(w.call(`{"kind":"CalendarConnections","accountIDs":["` + seedAccount + `"]}`)).CalendarConnectionsResult
	if len(connections.Accounts[0].Connections) != 2 {
		t.Fatalf("connected: %+v", connections)
	}
	if events := windowEvents(t, w, seedAccount, seedWindow); len(events) != 0 {
		t.Fatalf("connected has no events: %v", events)
	}
}

// The Direct route's fixture: an in-core CalDAV server connected through the device engine.
func TestDebugSeedCalendarDirect(t *testing.T) {
	w := newDirectWorld(t)
	w.ok(w.submit(seedCalendar("seeded", "direct", "acc_me")))
	connections := w.ok(w.call(`{"kind":"CalendarConnections","accountIDs":["acc_me"]}`)).CalendarConnectionsResult
	if len(connections.Accounts) != 1 || connections.Accounts[0].Route != api.CalendarRouteDirect || len(connections.Accounts[0].Connections) != 1 ||
		len(connections.Accounts[0].Connections[0].Calendars) != 2 {
		t.Fatalf("connections %+v", connections)
	}
	w.ok(w.submit(`{"kind":"CalendarRefresh","accountIDs":["acc_me"],"window":` + seedWindow + `,"subscribe":true}`))
	week := map[string]api.CalendarWindowEvent{}
	for _, e := range windowEvents(t, w.accountWorld, "acc_me", seedWindow) {
		week[e.Event.Title+"@"+time.UnixMilli(e.StartInstant).UTC().Format("2006-01-02T15:04")] = e
	}
	for key, color := range map[string]string{
		"Team check-in@2026-11-09T08:00":      "#557AC6",
		"Weekly planning@2026-11-09T07:00":    "#557AC6",
		"Call with New York@2026-11-11T14:00": "#557AC6",
		"Lunch with Anna@2026-11-11T11:00":    "#488A78",
		"Design critique@2026-11-14T10:00":    "#557AC6",
		"Team offsite@2026-11-14T23:00":       "#557AC6",
	} {
		e, ok := week[key]
		if !ok {
			t.Errorf("%s isn't in the week: %v", key, slices.Sorted(func(yield func(string) bool) {
				for k := range week {
					if !yield(k) {
						return
					}
				}
			}))
			continue
		}
		if e.Color != color {
			t.Errorf("%s colour %s, want %s", key, e.Color, color)
		}
	}
	if e := week["Weekly planning@2026-11-09T07:00"].Event; !e.Recurring {
		t.Errorf("the weekly event recurs: %+v", e)
	}
	// An invitation from another organizer (its response is answered from its mail once P7-i1 wires the parts).
	if e := week["Design critique@2026-11-14T10:00"].Event; e.Organizer != "anna@work.example" {
		t.Errorf("the invitation's organizer: %+v", e)
	}

	// connected: the connection, no events; empty: nothing.
	w.ok(w.submit(seedCalendar("connected", "direct", "acc_me")))
	w.ok(w.submit(`{"kind":"CalendarRefresh","accountIDs":["acc_me"],"window":` + seedWindow + `,"subscribe":true}`))
	if events := windowEvents(t, w.accountWorld, "acc_me", seedWindow); len(events) != 0 {
		t.Fatalf("connected has no events: %v", events)
	}
	w.ok(w.submit(seedCalendar("empty", "direct", "acc_me")))
	connections = w.ok(w.call(`{"kind":"CalendarConnections","accountIDs":["acc_me"]}`)).CalendarConnectionsResult
	if len(connections.Accounts[0].Connections) != 0 {
		t.Fatalf("empty: %+v", connections)
	}
}

// The fake Node's pending message (R7): the Node's pending_parse placeholder on the first read, the seeded invitation
// on every later one; the seeded message is unaffected.
func TestDebugCalendarNodePendingMessageResolvesOnTheSecondRead(t *testing.T) {
	now := time.UnixMilli(seedNow)
	n := newDebugCalendarNode(api.DebugSeedCalendarScenarioSeeded, now, func() time.Time { return now })
	first := n.invitations([]string{debugPendingMessageID, debugInvitedMessageID})
	if len(first) != 2 || first[0].State != "actionable" || first[1].State != "unresolved" || first[1].Revision != calendar.InvitationPendingParse {
		t.Fatalf("first read %+v", first)
	}
	second := n.invitations([]string{debugPendingMessageID})
	if len(second) != 1 || second[0].State != "actionable" || second[0].MessageID != debugPendingMessageID || second[0].ID != "seeded-invitation-pending" {
		t.Fatalf("second read %+v", second)
	}
}

// DebugSeedCalendar's fetchRetryMs (R7) sets the Node route's FetchRetry for the core; without it the default stands.
func TestDebugSeedCalendarFetchRetry(t *testing.T) {
	w := newAccountWorld(t, nil)
	c := lookup(w.handle)
	w.ok(w.submit(seedCalendar("seeded", "node", seedAccount)))
	if got := c.debugCalendarFetchRetry(); got != 0 {
		t.Fatalf("a seed without fetchRetryMs: %v", got)
	}
	seed := strings.Replace(seedCalendar("seeded", "node", seedAccount), `"timeZone"`, `"fetchRetryMs":200,"timeZone"`, 1)
	w.ok(w.submit(seed))
	if got := c.debugCalendarFetchRetry(); got != 200*time.Millisecond {
		t.Fatalf("fetchRetryMs 200: %v", got)
	}
	tooShort := strings.Replace(seedCalendar("seeded", "node", seedAccount), `"timeZone"`, `"fetchRetryMs":1,"timeZone"`, 1)
	if response := w.submit(tooShort); response.Ok {
		t.Fatalf("fetchRetryMs below its minimum was accepted")
	}
}
