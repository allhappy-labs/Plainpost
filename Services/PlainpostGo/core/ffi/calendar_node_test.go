package ffi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	calnode "github.com/allhappy-labs/plainpost/services/core/calendar/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// P7-n1 through the ABI: a Node-backed account's calendar on the core's lane to nodetest's verifying Node.

func calendarFixture(t *testing.T, name string) []byte {
	t.Helper()
	dir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "node-calendar-v1", "fixtures", "protocol-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Families map[string]string `json:"families"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	body, ok := doc.Families[name]
	if !ok {
		t.Fatalf("no fixture %s", name)
	}
	return []byte(body)
}

// newCalendarNodeWorld is the lane world with laneAccount Node-backed (decision 4 routes it to the Node engine).
func newCalendarNodeWorld(t *testing.T) *laneWorld {
	t.Helper()
	// As a started Node client whose custody account is laneAccount (submit_node_client_test.go starts a real one).
	// Installed before the world opens, so its restore runs after the world's Close has joined the core's wake group:
	// a calendar pass the test's calls queued reads calendarNodeAccount until then (#67).
	stubCalendarNodeAccount(t)
	w := newLaneWorld(t)
	seed := fmt.Sprintf(`INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
 VALUES ('%s', 'node_backed', 'node', '%s', '%s', 'google:1', 1, 0);`, laneAccount, nodetest.VectorNode, strings.Repeat("A", 43))
	if err := lookup(w.handle).sync.store.ExecScript(context.Background(), seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return w
}

// stubCalendarNodeAccount makes laneAccount the custody Node account of every calendar send, and restores the real
// lookup at the test's end. Call it before opening the core: cleanups run last-in-first-out, so the restore then
// follows the core's Close, which joins the wake group's calendar pass; restoring first races a pass still sending.
func stubCalendarNodeAccount(t *testing.T) {
	t.Helper()
	started := calendarNodeAccount
	calendarNodeAccount = func(*core, context.Context, string) (string, error) { return laneAccount, nil }
	t.Cleanup(func() { calendarNodeAccount = started })
}

// Before the core's Node client has started there is no Node account to ask: a command is refused unavailable without
// reaching custody or the Node, and its operation is unknown (nothing reached the Node), so the form may resend.
func TestCalendarNodeRefusesToSendBeforeTheNodeClientStarts(t *testing.T) {
	w := newCalendarNodeWorld(t)
	calendarNodeAccount = defaultCalendarNodeAccount
	response := w.submitJSON(`{"kind":"CalendarCommand","accountID":"` + laneAccount + `","command":` + calendarNodeCreate + `}`)
	if response.Ok || response.Error.CalendarProblem == nil || response.Error.CalendarProblem.Category != api.CalendarWireProblemCategoryUnavailable {
		t.Fatalf("a command before the client started: %+v", response)
	}
	for _, a := range w.node.Arrivals() {
		t.Fatalf("reached the Node: %s %s", a.Method, a.Path)
	}
	receipts := mustOK(t, w.call(`{"kind":"CalendarReceipts","accountID":"`+laneAccount+`","operationIDs":["op-create-1"]}`)).CalendarReceiptsResult
	if len(receipts.UnknownOperationIDs) != 1 || len(receipts.Receipts) != 0 {
		t.Fatalf("receipts %+v", receipts)
	}
}

func (w *laneWorld) script(status int, body []byte) {
	w.node.Script(nodetest.Answer{Status: status, Body: body, Header: map[string]string{"Content-Type": "application/json"}})
}

func (w *laneWorld) call(request string) api.ResponseEnvelope {
	w.t.Helper()
	return calendarCall(w.t, w.handle, request)
}

func (w *laneWorld) submitJSON(request string) api.ResponseEnvelope {
	w.t.Helper()
	var value any
	if err := json.Unmarshal([]byte(request), &value); err != nil {
		w.t.Fatal(err)
	}
	return w.submit(value)
}

func (w *laneWorld) calendarChanged(scope api.CalendarChangedScope) bool {
	for _, event := range w.events.snapshot() {
		if c := event.Event.CalendarChanged; c != nil && c.AccountID == laneAccount && c.Scope == scope {
			return true
		}
	}
	return false
}

const calendarNodeWindow = `{"start":"2026-10-25T00:00:00Z","end":"2026-10-26T00:00:00Z","timezone":"Europe/Zurich"}`

func TestCalendarNodeRouteThroughTheABI(t *testing.T) {
	w := newCalendarNodeWorld(t)
	// Calls read the cache only: nothing read yet.
	access := mustOK(t, w.call(`{"kind":"CalendarAccess","accountID":"`+laneAccount+`"}`)).CalendarAccessResult
	if access.Route != api.CalendarRouteNode || access.State != api.CalendarAccessStateUnavailable {
		t.Fatalf("access before a read %+v", access)
	}
	window := mustOK(t, w.call(`{"kind":"CalendarWindow","accountIDs":["`+laneAccount+`"],"window":`+calendarNodeWindow+`,"showDeclined":false}`)).CalendarWindowResult
	if len(window.Events) != 0 || !window.Accounts[0].Stale || window.Accounts[0].Route != api.CalendarRouteNode {
		t.Fatalf("window before a read %+v", window)
	}
	// Those calls queued background reads (connections, the window) that the core's wake loop runs; let them land.
	deadline := time.Now().Add(10 * time.Second)
	for w.node.Count("/v1/calendar/") < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("the background reads never ran: %v", w.node.Requests())
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The refresh submit reads capabilities, connections and the window (refresh on its first page).
	w.node.ClearRequests()
	w.script(200, calendarFixture(t, "capabilities"))
	w.script(200, calendarFixture(t, "connectionsResult"))
	page := strings.Replace(string(calendarFixture(t, "windowResult")), `"nextCursor":"window-cursor-002"`, `"nextCursor":""`, 1)
	w.script(200, []byte(page))
	refresh := mustOK(t, w.submitJSON(`{"kind":"CalendarRefresh","accountIDs":["`+laneAccount+`"],"window":`+calendarNodeWindow+`,"subscribe":true}`)).CalendarRefreshResult
	if state := refresh.Accounts[0]; state.Stale || state.Coverage == nil || *state.Coverage != "complete" || state.RefreshedAt == nil {
		t.Fatalf("refresh %+v", state)
	}
	var paths []string
	for _, a := range w.node.Arrivals() {
		if strings.HasPrefix(a.Path, "/v1/calendar/") {
			paths = append(paths, a.Method+" "+a.Path)
		}
	}
	if strings.Join(paths, ",") != "GET /v1/calendar/capabilities,POST /v1/calendar/connections/read,POST /v1/calendar/window" {
		t.Fatalf("refresh went %v", paths)
	}
	window = mustOK(t, w.call(`{"kind":"CalendarWindow","accountIDs":["`+laneAccount+`"],"window":`+calendarNodeWindow+`,"showDeclined":false}`)).CalendarWindowResult
	if len(window.Events) != 1 || window.Accounts[0].Stale {
		t.Fatalf("window %+v", window)
	}
	event := window.Events[0]
	// 09:00 Europe/Zurich on 25 October 2026 (CET, after the fall-back) is 08:00 UTC.
	if event.AccountID != laneAccount || event.Color != "#123456" || event.StartInstant != time.Date(2026, 10, 25, 8, 0, 0, 0, time.UTC).UnixMilli() ||
		event.StartDay != nil || event.Event.ID != "event-001" {
		t.Fatalf("event %+v", event)
	}
	connections := mustOK(t, w.call(`{"kind":"CalendarConnections","accountIDs":["`+laneAccount+`"]}`)).CalendarConnectionsResult
	if a := connections.Accounts[0]; a.Problem != nil || len(a.Connections) != 1 || a.Connections[0].Calendars[0].Color != "#123456" {
		t.Fatalf("connections %+v", connections)
	}
	if access := mustOK(t, w.call(`{"kind":"CalendarAccess","accountID":"`+laneAccount+`"}`)).CalendarAccessResult; access.State != api.CalendarAccessStateReady {
		t.Fatalf("access %+v", access)
	}
	w.events.waitFor(t, "CalendarChanged{window}", func(api.EventEnvelope) bool { return w.calendarChanged(api.CalendarChangedScopeWindow) })
	// lifecycle(background) ends the subscription.
	engine := lookup(w.handle).nodeCalendarLoop().engine.Load()
	if !engine.Subscribed(laneAccount) {
		t.Fatal("not subscribed")
	}
	Lifecycle(w.handle, LifecycleBackground)
	if engine.Subscribed(laneAccount) {
		t.Fatal("the subscription outlived the background")
	}
	Lifecycle(w.handle, LifecycleForeground)
}

const calendarNodeCreate = `{"operationID":"op-create-1","connectionID":"4a7f52f8-0b83-4ce5-b4cc-9646a22e84ba","generation":1,"eventID":"","invitationID":"","revision":"","scope":"occurrence","create":{"calendarID":"calendar-001","title":"Planning","location":"","notes":"","start":{"kind":"date","value":"2027-01-01","timezone":"UTC"},"end":{"kind":"date","value":"2027-01-02","timezone":"UTC"},"repeat":"none","guests":[],"conference":"none"}}`

// A command's receipt is the CallResult; the ledger follows it to its end and CalendarReceipts answers from there.
// ResetStore carries the ledger over.
func TestCalendarNodeCommandIsFollowedAndSurvivesAReset(t *testing.T) {
	w := newCalendarNodeWorld(t)
	w.script(200, []byte(`{"kind":"node-calendar.command-result.v1","receipt":{"calendar":"pending","code":"","delivery":"not_needed","eventID":"event-9","operationID":"op-create-1","owner":"google","revision":""}}`))
	receipt := mustOK(t, w.submitJSON(`{"kind":"CalendarCommand","accountID":"`+laneAccount+`","command":`+calendarNodeCreate+`}`)).CalendarCommandResult.Receipt
	if receipt.Calendar != api.CalendarWireStepStatePending || receipt.EventID != "event-9" {
		t.Fatalf("receipt %+v", receipt)
	}
	receipts := mustOK(t, w.call(`{"kind":"CalendarReceipts","accountID":"`+laneAccount+`","operationIDs":["op-create-1","op-never"]}`)).CalendarReceiptsResult
	if len(receipts.Receipts) != 1 || receipts.Receipts[0].Calendar != api.CalendarWireStepStatePending || len(receipts.UnknownOperationIDs) != 1 {
		t.Fatalf("receipts %+v", receipts)
	}
	// The follow loop reads it once due (the lane's clock); the core's wake loop or this pass, whichever is first.
	w.script(200, []byte(`{"kind":"node-calendar.operation-read-result.v1","receipts":[{"calendar":"confirmed","code":"","delivery":"not_needed","eventID":"event-9","operationID":"op-create-1","owner":"google","revision":"r1"}],"unknownOperationIDs":[]}`))
	clock := nodeLaneTestOptions.Clock.(*nodetest.Clock)
	clock.Advance(calnode.FollowDelays[0] * time.Second)
	engine := lookup(w.handle).nodeCalendarLoop().engine.Load()
	deadline := time.Now().Add(10 * time.Second)
	for {
		engine.Pass(context.Background())
		receipts = mustOK(t, w.call(`{"kind":"CalendarReceipts","accountID":"`+laneAccount+`","operationIDs":["op-create-1"]}`)).CalendarReceiptsResult
		if len(receipts.Receipts) == 1 && receipts.Receipts[0].Calendar == api.CalendarWireStepStateConfirmed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never confirmed: %+v", receipts)
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.events.waitFor(t, "CalendarChanged{receipts}", func(api.EventEnvelope) bool { return w.calendarChanged(api.CalendarChangedScopeReceipts) })
	// ResetStore: the calendar file starts over under the new epoch with the ledger carried over.
	mustOK(t, w.submitJSON(`{"kind":"ResetStore"}`))
	newCalendarNodeSource(t, w)
	receipts = mustOK(t, w.call(`{"kind":"CalendarReceipts","accountID":"`+laneAccount+`","operationIDs":["op-create-1"]}`)).CalendarReceiptsResult
	if len(receipts.Receipts) != 1 || receipts.Receipts[0].Revision != "r1" {
		t.Fatalf("after the reset %+v", receipts)
	}
}

// newCalendarNodeSource writes the source row again (a reset starts the mail file over).
func newCalendarNodeSource(t *testing.T, w *laneWorld) {
	t.Helper()
	seed := fmt.Sprintf(`INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
 VALUES ('%s', 'node_backed', 'node', '%s', '%s', 'google:1', 1, 0);`, laneAccount, nodetest.VectorNode, strings.Repeat("A", 43))
	c := lookup(w.handle)
	release := c.useStore()
	defer release()
	if err := c.sync.store.ExecScript(context.Background(), seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// The Node's refusals keep their category and code through calendar_failed: calendar_index_pending and
// target_calendar_required refine a conflict; nothing reached is unknown afterwards.
func TestCalendarNodeRefusalsKeepTheirCodes(t *testing.T) {
	w := newCalendarNodeWorld(t)
	respond := `{"operationID":"op-rsvp","connectionID":"c","generation":1,"eventID":"identity","invitationID":"inv","revision":"r","scope":"occurrence","response":"accepted"}`
	for i, code := range []string{"calendar_index_pending", "target_calendar_required"} {
		w.script(409, []byte(`{"category":"conflict","code":"`+code+`","kind":"node-calendar.problem.v1"}`))
		response := w.submitJSON(`{"kind":"CalendarCommand","accountID":"` + laneAccount + `","command":` + strings.Replace(respond, "op-rsvp", fmt.Sprint("op-rsvp-", i), 1) + `}`)
		if response.Ok || response.Error.Code != api.CoreErrorCodeCalendarFailed || response.Error.CalendarProblem == nil ||
			response.Error.CalendarProblem.Category != api.CalendarWireProblemCategoryConflict || response.Error.CalendarProblem.Code == nil ||
			string(*response.Error.CalendarProblem.Code) != code {
			t.Fatalf("%s: %+v", code, response.Error)
		}
	}
	receipts := mustOK(t, w.call(`{"kind":"CalendarReceipts","accountID":"`+laneAccount+`","operationIDs":["op-rsvp-0","op-rsvp-1"]}`)).CalendarReceiptsResult
	if len(receipts.UnknownOperationIDs) != 2 {
		t.Fatalf("nothing was admitted: %+v", receipts)
	}
	// A Direct-only configure on a Node account is refused.
	response := w.submitJSON(`{"kind":"CalendarConfigure","accountID":"` + laneAccount + `","command":{"kind":"googleExistingGrant","operationID":"op","expectedGeneration":0}}`)
	if response.Ok || response.Error.CalendarProblem == nil || response.Error.CalendarProblem.Category != api.CalendarWireProblemCategoryInvalidRequest {
		t.Fatalf("direct configure: %+v", response.Error)
	}
	// A refresh the Node can't answer marks the account (stale, problem), not the request.
	w.script(503, nil)
	refresh := mustOK(t, w.submitJSON(`{"kind":"CalendarRefresh","accountIDs":["`+laneAccount+`"]}`)).CalendarRefreshResult
	if state := refresh.Accounts[0]; !state.Stale || state.Problem == nil || state.Problem.Category != api.CalendarWireProblemCategoryUnavailable {
		t.Fatalf("refresh %+v", state)
	}
}

// CalendarFollowOperation hands an app's pending operation to the ledger: known the second time, never sent.
func TestCalendarNodeFollowOperation(t *testing.T) {
	w := newCalendarNodeWorld(t)
	follow := `{"kind":"CalendarFollowOperation","accountID":"` + laneAccount + `","operationID":"op-create-1","operation":"create","command":` + calendarNodeCreate + `}`
	if result := mustOK(t, w.submitJSON(follow)).CalendarFollowOperationResult; result.Known || result.OperationID != "op-create-1" {
		t.Fatalf("first %+v", result)
	}
	if result := mustOK(t, w.submitJSON(follow)).CalendarFollowOperationResult; !result.Known {
		t.Fatalf("repeat %+v", result)
	}
	for _, a := range w.node.Arrivals() {
		if a.Path == "/v1/calendar/commands" {
			t.Fatal("a followed operation was sent")
		}
	}
}

// The calendar file's handle follows the core: a reader core with no file yet answers the Node account unavailable.
func TestCalendarNodeOnAReaderBeforeTheFile(t *testing.T) {
	w := newCalendarNodeWorld(t)
	dir := lookup(w.handle).config.DataDir
	reader := openReaderOn(t, dir)
	connections := mustOK(t, calendarCall(t, reader, `{"kind":"CalendarConnections","accountIDs":["`+laneAccount+`"]}`)).CalendarConnectionsResult
	if a := connections.Accounts[0]; a.Route != api.CalendarRouteNode || a.Problem == nil || a.Problem.Category != api.CalendarWireProblemCategoryUnavailable {
		t.Fatalf("reader %+v", connections)
	}
	// Once the writer cached them, the reader answers from the file.
	w.script(200, calendarFixture(t, "capabilities"))
	w.script(200, calendarFixture(t, "connectionsResult"))
	mustOK(t, w.submitJSON(`{"kind":"CalendarRefresh","accountIDs":["`+laneAccount+`"]}`))
	connections = mustOK(t, calendarCall(t, reader, `{"kind":"CalendarConnections","accountIDs":["`+laneAccount+`"]}`)).CalendarConnectionsResult
	if a := connections.Accounts[0]; a.Problem != nil || len(a.Connections) != 1 {
		t.Fatalf("reader after %+v", connections)
	}
}

func openReaderOn(t *testing.T, dir string) int64 {
	t.Helper()
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	return reader
}

// Several mail accounts on one Node share the Node's one calendar (P7-u1): a merged window, connections and refresh
// over all of them carry it once, through the representative (the Node's first Node-backed account by ID), and the
// others answer no events and no connections with the representative's state.
func TestCalendarNodeAccountsOnOneNodeShowTheCalendarOnce(t *testing.T) {
	w := newCalendarNodeWorld(t)
	const sibling = "22222222-2222-4222-8222-222222222222" // sorts after laneAccount: laneAccount represents the Node
	seed := fmt.Sprintf(`INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
 VALUES ('%s', 'node_backed', 'node', '%s', '%s', 'google:2', 1, 0);`, sibling, nodetest.VectorNode, strings.Repeat("B", 43))
	if err := lookup(w.handle).sync.store.ExecScript(context.Background(), seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	w.script(200, calendarFixture(t, "capabilities"))
	w.script(200, calendarFixture(t, "connectionsResult"))
	page := strings.Replace(string(calendarFixture(t, "windowResult")), `"nextCursor":"window-cursor-002"`, `"nextCursor":""`, 1)
	w.script(200, []byte(page))
	refresh := mustOK(t, w.submitJSON(`{"kind":"CalendarRefresh","accountIDs":["`+sibling+`","`+laneAccount+`"],"window":`+calendarNodeWindow+`}`)).CalendarRefreshResult
	if len(refresh.Accounts) != 2 || refresh.Accounts[0].AccountID != sibling || refresh.Accounts[1].AccountID != laneAccount ||
		refresh.Accounts[0].Stale || refresh.Accounts[0].Coverage == nil || *refresh.Accounts[0].Coverage != "complete" {
		t.Fatalf("refresh %+v", refresh)
	}
	if count := w.node.Count("/v1/calendar/window"); count != 1 {
		t.Fatalf("the Node's window was read %d times for one Node", count)
	}

	window := mustOK(t, w.call(`{"kind":"CalendarWindow","accountIDs":["`+sibling+`","`+laneAccount+`"],"window":`+calendarNodeWindow+`,"showDeclined":true}`)).CalendarWindowResult
	if len(window.Events) != 1 || window.Events[0].AccountID != laneAccount {
		t.Fatalf("the shared calendar's events, once, on the representative: %+v", window.Events)
	}
	if len(window.Accounts) != 2 || window.Accounts[0].AccountID != sibling || window.Accounts[1].AccountID != laneAccount ||
		window.Accounts[0].Stale != window.Accounts[1].Stale || window.Accounts[0].Route != api.CalendarRouteNode {
		t.Fatalf("states in request order, the sibling's the representative's: %+v", window.Accounts)
	}

	connections := mustOK(t, w.call(`{"kind":"CalendarConnections","accountIDs":["`+sibling+`","`+laneAccount+`"]}`)).CalendarConnectionsResult
	if len(connections.Accounts) != 2 || len(connections.Accounts[0].Connections) != 0 || len(connections.Accounts[1].Connections) != 1 {
		t.Fatalf("connections once, on the representative: %+v", connections)
	}

}

// A Node that can't be read never reads as "no calendars" through an account sharing it: the representative's problem
// is the sibling's too, in request order.
func TestCalendarNodeSharedAccountsCarryTheRepresentativesProblem(t *testing.T) {
	problem := &api.CalendarWireProblem{Category: api.CalendarWireProblemCategoryUnavailable}
	out := sharedConnections([]string{"b", "a"}, map[string]string{"b": "a"}, map[string]api.CalendarAccountConnections{
		"a": {AccountID: "a", Route: api.CalendarRouteNode, Connections: []api.CalendarWireConnection{}, Problem: problem},
	})
	if len(out) != 2 || out[0].AccountID != "b" || out[0].Problem != problem || len(out[0].Connections) != 0 || out[1].AccountID != "a" || out[1].Problem != problem {
		t.Fatalf("%+v", out)
	}
}

// The Node scopes calendar operations by the device's Node account, which every Node-backed account shares, so the
// core's ledger answers an operation through any of them. Removing the account that sent a create and a response
// (the app's deletion: its mail source goes first, then RemoveAccount) while another stays on the Node leaves both
// readable, followable and announced through the account that remains, never re-added under it, never sent again;
// RemoveAccount{deleteSecrets} hands them over instead of erasing them.
func TestCalendarNodePendingOperationsOutliveTheirAccount(t *testing.T) {
	w := newCalendarNodeWorld(t)
	const sibling = "22222222-2222-4222-8222-222222222222"
	seed := fmt.Sprintf(`INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
 VALUES ('%s', 'node_backed', 'node', '%s', '%s', 'google:2', 1, 0);`, sibling, nodetest.VectorNode, strings.Repeat("B", 43))
	c := lookup(w.handle)
	if err := c.sync.store.ExecScript(context.Background(), seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// A create and a response, both still pending on the Node.
	w.script(200, []byte(`{"kind":"node-calendar.command-result.v1","receipt":{"calendar":"pending","code":"","delivery":"not_needed","eventID":"event-9","operationID":"op-create-1","owner":"google","revision":""}}`))
	mustOK(t, w.submitJSON(`{"kind":"CalendarCommand","accountID":"`+laneAccount+`","command":`+calendarNodeCreate+`}`))
	respond := `{"operationID":"op-rsvp","connectionID":"c","generation":1,"eventID":"identity","invitationID":"inv","revision":"r","scope":"occurrence","response":"accepted"}`
	w.script(200, []byte(`{"kind":"node-calendar.command-result.v1","receipt":{"calendar":"pending","code":"","delivery":"pending","eventID":"identity","operationID":"op-rsvp","owner":"google","revision":""}}`))
	mustOK(t, w.submitJSON(`{"kind":"CalendarCommand","accountID":"`+laneAccount+`","command":`+respond+`}`))
	follow := `{"kind":"CalendarFollowOperation","accountID":"` + laneAccount + `","operationID":"op-rsvp","operation":"response","command":` + respond + `}`

	// The app deletes laneAccount: its mail source goes, then RemoveAccount (no secrets).
	if err := c.sync.store.ExecScript(context.Background(), `DELETE FROM account_mail_sources WHERE account_id='`+laneAccount+`';`); err != nil {
		t.Fatalf("purge: %v", err)
	}
	mustOK(t, w.call(`{"kind":"RemoveAccount","accountID":"`+laneAccount+`"}`))

	receipts := mustOK(t, w.call(`{"kind":"CalendarReceipts","accountID":"`+sibling+`","operationIDs":["op-create-1","op-rsvp","op-never"]}`)).CalendarReceiptsResult
	if len(receipts.Receipts) != 2 || receipts.Receipts[0].OperationID != "op-create-1" || receipts.Receipts[1].OperationID != "op-rsvp" ||
		len(receipts.UnknownOperationIDs) != 1 || receipts.UnknownOperationIDs[0] != "op-never" {
		t.Fatalf("through the account that stays: %+v", receipts)
	}
	again := strings.Replace(follow, laneAccount, sibling, 1)
	if result := mustOK(t, w.submitJSON(again)).CalendarFollowOperationResult; !result.Known {
		t.Fatalf("a hand-over through the account that stays is a repeat: %+v", result)
	}

	// The follow loop settles both; the account that stays hears it.
	w.script(200, []byte(`{"kind":"node-calendar.operation-read-result.v1","receipts":[`+
		`{"calendar":"confirmed","code":"","delivery":"not_needed","eventID":"event-9","operationID":"op-create-1","owner":"google","revision":"r1"},`+
		`{"calendar":"confirmed","code":"","delivery":"confirmed","eventID":"identity","operationID":"op-rsvp","owner":"google","revision":"r2"}],"unknownOperationIDs":[]}`))
	clock := nodeLaneTestOptions.Clock.(*nodetest.Clock)
	clock.Advance(calnode.FollowDelays[0] * time.Second)
	engine := c.nodeCalendarLoop().engine.Load()
	deadline := time.Now().Add(10 * time.Second)
	for {
		engine.Pass(context.Background())
		receipts = mustOK(t, w.call(`{"kind":"CalendarReceipts","accountID":"`+sibling+`","operationIDs":["op-create-1","op-rsvp"]}`)).CalendarReceiptsResult
		if len(receipts.Receipts) == 2 && receipts.Receipts[0].Calendar == api.CalendarWireStepStateConfirmed && receipts.Receipts[1].Calendar == api.CalendarWireStepStateConfirmed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never settled through the account that stays: %+v %v", receipts, w.node.Requests())
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.events.waitFor(t, "CalendarChanged{receipts} for the account that stays", func(api.EventEnvelope) bool {
		for _, event := range w.events.snapshot() {
			if changed := event.Event.CalendarChanged; changed != nil && changed.AccountID == sibling && changed.Scope == api.CalendarChangedScopeReceipts {
				return true
			}
		}
		return false
	})
	if count := w.node.Count("/v1/calendar/commands"); count != 2 {
		t.Fatalf("the create and the response were sent %d times between them", count)
	}

	// RemoveAccount{deleteSecrets} erases the account's calendar but hands its Node operations to the Node's account.
	mustOK(t, w.submitJSON(`{"kind":"RemoveAccount","accountID":"`+laneAccount+`","deleteSecrets":true}`))
	receipts = mustOK(t, w.call(`{"kind":"CalendarReceipts","accountID":"`+sibling+`","operationIDs":["op-create-1","op-rsvp"]}`)).CalendarReceiptsResult
	if len(receipts.Receipts) != 2 || len(receipts.UnknownOperationIDs) != 0 {
		t.Fatalf("after the erase: %+v", receipts)
	}
}

func TestCalendarNodeOperationsCannotCrossNodes(t *testing.T) {
	w := newCalendarNodeWorld(t)
	const other = "22222222-2222-4222-8222-222222222222"
	c := lookup(w.handle)
	seed := fmt.Sprintf(`INSERT INTO account_mail_sources (account_id,kind,mode,node_id,logical_mailbox_id,provider_identity,generation,mode_changed_at) VALUES ('%s','node_backed','node','aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa','%s','google:other',1,0)`, other, strings.Repeat("B", 43))
	if err := c.sync.store.ExecScript(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	w.script(200, []byte(`{"kind":"node-calendar.command-result.v1","receipt":{"calendar":"pending","code":"","delivery":"not_needed","eventID":"event-9","operationID":"op-create-1","owner":"google","revision":""}}`))
	mustOK(t, w.submitJSON(`{"kind":"CalendarCommand","accountID":"`+laneAccount+`","command":`+calendarNodeCreate+`}`))
	result := mustOK(t, w.call(`{"kind":"CalendarReceipts","accountID":"`+other+`","operationIDs":["op-create-1"]}`)).CalendarReceiptsResult
	if len(result.Receipts) != 0 || len(result.UnknownOperationIDs) != 1 {
		t.Fatalf("receipt leaked to another Node: %+v", result)
	}
	if heir, ok := c.nodeCalendarHeir(context.Background(), laneAccount, true); ok {
		t.Fatalf("another Node inherited operation: %s", heir)
	}
	if err := c.sync.store.ExecScript(context.Background(), `DELETE FROM account_mail_sources WHERE account_id='`+laneAccount+`'`); err != nil {
		t.Fatal(err)
	}
	if heir, ok := c.nodeCalendarHeir(context.Background(), laneAccount, false); ok {
		t.Fatalf("another Node inherited after source deletion: %s", heir)
	}
}

// CalendarCapabilities{pairedNode} on a device with no Node-backed account yet (its first Direct→Node move reads the
// Node's Google client ID, P7-d): the device's own Node session answers, and nothing is cached for an account.
func TestCalendarPairedNodeCapabilitiesBeforeAnyNodeAccount(t *testing.T) {
	stubCalendarNodeAccount(t)
	w := newLaneWorld(t)
	w.script(200, calendarFixture(t, "capabilities"))
	caps := mustOK(t, w.submitJSON(`{"kind":"CalendarCapabilities","pairedNode":true}`)).CalendarCapabilitiesResult
	if caps == nil || !caps.Enabled {
		t.Fatalf("capabilities %+v", caps)
	}
	var paths []string
	for _, a := range w.node.Arrivals() {
		if strings.HasPrefix(a.Path, "/v1/calendar/") {
			paths = append(paths, a.Method+" "+a.Path)
		}
	}
	if strings.Join(paths, ",") != "GET /v1/calendar/capabilities" {
		t.Fatalf("went %v", paths)
	}

	// Before the core's Node client has started nothing is sent.
	calendarNodeAccount = defaultCalendarNodeAccount
	w.node.ClearRequests()
	response := w.submitJSON(`{"kind":"CalendarCapabilities","pairedNode":true}`)
	if response.Ok || response.Error.CalendarProblem == nil || response.Error.CalendarProblem.Category != api.CalendarWireProblemCategoryUnavailable {
		t.Fatalf("before the client started: %+v", response)
	}
	for _, a := range w.node.Arrivals() {
		t.Fatalf("reached the Node: %s %s", a.Method, a.Path)
	}
}
