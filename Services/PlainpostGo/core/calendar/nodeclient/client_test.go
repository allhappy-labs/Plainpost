package nodeclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
)

// The cases of Swift's NodeCalendarClientTests (P7-u1 moves its behaviour cases onto this client), through the real
// lane to nodetest's verifying Node.

func TestCalendarClientCapabilities(t *testing.T) {
	w := newWorld(t)
	w.answer(200, fixture(t, "capabilities"))
	caps, err := w.client.Capabilities(w.ctx)
	if err != nil || caps.Version != 1 || !caps.Enabled || caps.Google.ClientID == nil || *caps.Google.ClientID != "fixture-desktop-client.apps.googleusercontent.com" {
		t.Fatalf("capabilities %+v %v", caps, err)
	}
	paths, bodies := w.arrivals()
	if !slices.Equal(paths, []string{"GET /v1/calendar/capabilities"}) || len(bodies[0]) != 0 {
		t.Fatalf("arrivals %v", paths)
	}
}

func TestCalendarClientStatusIsMappedBeforeDecoding(t *testing.T) {
	for _, c := range []struct {
		status int
		want   Kind
	}{{404, Unsupported}, {501, Unsupported}, {401, Unauthorized}, {403, Unauthorized}, {409, Conflict}, {503, Unavailable}, {418, InvalidResponse}} {
		w := newWorld(t)
		w.answer(c.status, []byte("bad JSON"))
		if _, err := w.client.Capabilities(w.ctx); KindOf(err) != c.want {
			t.Errorf("%d: %v, want %s", c.status, err, c.want)
		}
	}
	// Only the capability probe reads 404 as "update the Node".
	w := newWorld(t)
	w.answer(404, []byte("{}"))
	if _, err := w.client.Connections(w.ctx); KindOf(err) != InvalidResponse {
		t.Fatalf("a read's 404: %v", err)
	}
}

// The refusals the gate names: snapshot_changed and calendar_index_pending (and target_calendar_required) refine a
// conflict; a 409 without a code stays a conflict. Their categories and codes are what calendar_failed carries.
func TestCalendarClientConflictCodes(t *testing.T) {
	for _, c := range []struct {
		code string
		want Kind
	}{{"target_calendar_required", TargetCalendarRequired}, {"calendar_index_pending", CalendarIndexPending}, {"snapshot_changed", SnapshotChanged}, {"", Conflict}} {
		w := newWorld(t)
		w.answer(409, problemBody("conflict", c.code))
		response := calendar.Participation("accepted")
		_, err := w.client.Command(w.ctx, calendar.Command{OperationID: "op", Connection: "conn", Generation: 1, Event: "identity", Invitation: "inv",
			Revision: "r", Scope: "occurrence", Response: &response})
		if KindOf(err) != c.want || c.want.Category() != "conflict" || c.want.Code() != c.code {
			t.Errorf("%q: %v (%s/%s)", c.code, err, c.want.Category(), c.want.Code())
		}
	}
}

func TestCalendarClientRoutesAndBodies(t *testing.T) {
	w := newWorld(t)
	for _, name := range []string{"connectionsResult", "connectionResult", "connectionResult", "eventResult", "invitationReadResult", "commandResult", "operationReadResult"} {
		w.answer(200, fixture(t, name))
	}
	if _, err := w.client.Connections(w.ctx); err != nil {
		t.Fatal(err)
	}
	var configure wire.CalendarConnectionRequest
	if err := wire.DecodeFamily(fixture(t, "connectionRequest"), "connection-command", &configure); err != nil {
		t.Fatal(err)
	}
	if _, err := w.client.Configure(w.ctx, configure.Command); err != nil {
		t.Fatal(err)
	}
	var disconnect wire.CalendarDisconnectCommand
	if err := wire.DecodeFamily(fixture(t, "disconnectRequest"), "disconnect-command", &disconnect); err != nil {
		t.Fatal(err)
	}
	if _, err := w.client.Disconnect(w.ctx, disconnect); err != nil {
		t.Fatal(err)
	}
	if _, err := w.client.Event(w.ctx, "event-001"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.client.Invitations(w.ctx, []string{"message-001"}); err != nil {
		t.Fatal(err)
	}
	var command wire.CalendarCommandRequest
	if err := wire.DecodeFamily(fixture(t, "commandRequest"), "command-request", &command); err != nil {
		t.Fatal(err)
	}
	if _, err := w.client.Command(w.ctx, command.Command); err != nil {
		t.Fatal(err)
	}
	receipts, unknown, err := w.client.Receipts(w.ctx, []string{"operation-001", "operation-002"})
	if err != nil || len(receipts) != 1 || !slices.Equal(unknown, []string{"operation-002"}) {
		t.Fatalf("receipts %v %v %v", receipts, unknown, err)
	}
	paths, bodies := w.arrivals()
	want := []string{"connections/read", "connections/configure", "connections/disconnect", "event", "invitations", "commands", "operations/read"}
	for i := range want {
		want[i] = "POST /v1/calendar/" + want[i]
	}
	if !slices.Equal(paths, want) {
		t.Fatalf("paths %v", paths)
	}
	for i, name := range []string{"connectionsRequest", "connectionRequest", "disconnectRequest", "eventRequest", "invitationReadRequest", "commandRequest", "operationReadRequest"} {
		if !bytes.Equal(bodies[i], fixture(t, name)) {
			t.Errorf("%s: %s", name, bodies[i])
		}
	}
}

func TestCalendarClientCreateCommandEncodesCanonically(t *testing.T) {
	w := newWorld(t)
	receipt := wire.CalendarReceipt{OperationID: "operation-create-001", Owner: "google", Calendar: "pending", Delivery: "not_needed", Event: "event"}
	w.answer(200, encodeFamily(t, "command-result", wire.CalendarCommandResult{Receipt: receipt}))
	var create wire.CalendarCommandRequest
	if err := wire.DecodeFamily(fixture(t, "createCommandRequest"), "command-request", &create); err != nil {
		t.Fatal(err)
	}
	got, err := w.client.Command(w.ctx, create.Command)
	if err != nil || got != receipt {
		t.Fatalf("receipt %+v %v", got, err)
	}
	if _, bodies := w.arrivals(); !bytes.Equal(bodies[0], fixture(t, "createCommandRequest")) {
		t.Fatalf("body %s", bodies[0])
	}
}

func TestCalendarClientRefusesMalformedCommandsAndBatches(t *testing.T) {
	w := newWorld(t)
	response := calendar.Participation("accepted")
	for name, command := range map[string]calendar.Command{
		"no generation": {OperationID: "op", Connection: "c", Revision: "r", Scope: "occurrence", Response: &response},
		"no branch":     {OperationID: "op", Connection: "c", Generation: 1, Revision: "r", Scope: "occurrence"},
		"no revision":   {OperationID: "op", Connection: "c", Generation: 1, Scope: "occurrence", Response: &response},
	} {
		if _, err := w.client.Command(w.ctx, command); KindOf(err) != InvalidRequest {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, ids := range map[string][]string{"none": nil, "twice": {"a", "a"}, "empty": {""}, "too many": make201()} {
		if _, err := w.client.Invitations(w.ctx, ids); KindOf(err) != InvalidRequest {
			t.Errorf("%s: %v", name, err)
		}
	}
	if paths, _ := w.arrivals(); len(paths) != 0 {
		t.Fatalf("refused requests went out: %v", paths)
	}
}

func make201() []string {
	ids := make([]string, 201)
	for i := range ids {
		ids[i] = strings.Repeat("x", i+1)
	}
	return ids
}

func TestCalendarClientReceiptsRefuseWhatWasntAsked(t *testing.T) {
	w := newWorld(t)
	w.answer(200, []byte(`{"kind":"node-calendar.operation-read-result.v1","receipts":[],"unknownOperationIDs":["other"]}`))
	if _, _, err := w.client.Receipts(w.ctx, []string{"op"}); KindOf(err) != InvalidResponse {
		t.Fatalf("an unknown ID never asked for: %v", err)
	}
}

func TestCalendarClientWindowCollectsPagesAndRejectsCycles(t *testing.T) {
	w := newWorld(t)
	first, firstBody := windowPage(t, "cursor-a", "event-001")
	_, secondBody := windowPage(t, "", "event-002")
	w.answer(200, firstBody)
	w.answer(200, secondBody)
	result, err := w.client.Window(w.ctx, first.Window, false)
	if err != nil || len(result.Events) != 2 || result.Events[1].ID != "event-002" || result.NextCursor != "" {
		t.Fatalf("window %+v %v", result, err)
	}
	_, bodies := w.arrivals()
	if strings.Contains(string(bodies[0]), "refresh") || !strings.Contains(string(bodies[1]), `"cursor":"cursor-a"`) {
		t.Fatalf("bodies %s / %s", bodies[0], bodies[1])
	}
	cycle := newWorld(t)
	cycle.answer(200, firstBody)
	cycle.answer(200, firstBody)
	if _, err := cycle.client.Window(cycle.ctx, first.Window, false); KindOf(err) != InvalidResponse {
		t.Fatalf("cycle: %v", err)
	}
	empty := newWorld(t)
	_, emptyPage := windowPage(t, "cursor-b")
	empty.answer(200, emptyPage)
	if _, err := empty.client.Window(empty.ctx, first.Window, false); KindOf(err) != InvalidResponse {
		t.Fatalf("an empty page with a cursor: %v", err)
	}
	other := newWorld(t)
	moved := first
	moved.Window.Timezone = "UTC"
	other.answer(200, encodeFamily(t, "window-result", moved))
	if _, err := other.client.Window(other.ctx, first.Window, false); KindOf(err) != InvalidResponse {
		t.Fatalf("another window: %v", err)
	}
}

// Only a first page asks to refresh; a changed snapshot restarts from the first page as a read, keeping the first
// page's refresh metadata (Swift testWindowRefreshIsExplicitAndChangedSnapshotRestartsFromFirstPage).
func TestCalendarClientWindowSnapshotChangedRestartsFromTheFirstPage(t *testing.T) {
	w := newWorld(t)
	first, a := windowPage(t, "cursor-a", "event-001")
	_, b := windowPage(t, "cursor-b", "event-001")
	last, _ := windowPage(t, "", "event-002")
	last.Coverage = "cached"
	last.Failures = map[string]string{"4a7f52f8-0b83-4ce5-b4cc-9646a22e84ba": "unavailable"}
	w.answer(200, a)
	w.answer(409, problemBody("conflict", "snapshot_changed"))
	w.answer(200, b)
	w.answer(200, encodeFamily(t, "window-result", last))
	result, err := w.client.Window(w.ctx, first.Window, true)
	if err != nil || len(result.Events) != 2 || result.Coverage != "complete" {
		t.Fatalf("window %+v %v", result, err)
	}
	_, bodies := w.arrivals()
	if len(bodies) != 4 || !strings.Contains(string(bodies[0]), `"refresh":true`) || strings.Contains(string(bodies[1]), "refresh") ||
		!strings.Contains(string(bodies[2]), `"cursor":""`) || strings.Contains(string(bodies[2]), "refresh") || !strings.Contains(string(bodies[3]), `"cursor":"cursor-b"`) {
		t.Fatalf("bodies %q", bodies)
	}
	// A snapshot that keeps changing ends as a conflict after MaxWindowRestarts.
	again := newWorld(t)
	for range MaxWindowRestarts {
		again.answer(200, a)
		again.answer(409, problemBody("conflict", "snapshot_changed"))
	}
	if _, err := again.client.Window(again.ctx, first.Window, false); KindOf(err) != Conflict {
		t.Fatalf("kept changing: %v", err)
	}
}

// The window route's answer may be up to 8 MiB (README; the transport's cap for POST /v1/calendar/window); one over
// it is never a window.
func TestCalendarClientWindowPageBoundIsEightMiB(t *testing.T) {
	w := newWorld(t)
	page, _ := windowPage(t, "")
	notes := strings.Repeat("n", 1_000_000)
	for i := range 8 {
		event, _ := windowPage(t, "", "e")
		e := event.Events[0]
		e.ID = "event-" + string(rune('a'+i))
		e.Notes = notes
		page.Events = append(page.Events, e)
	}
	under := encodeFamily(t, "window-result", page)
	if len(under) <= 1<<20 || len(under) > wire.CalendarWindowBytes {
		t.Fatalf("under the bound: %d bytes", len(under))
	}
	w.answer(200, under)
	if result, err := w.client.Window(w.ctx, page.Window, false); err != nil || len(result.Events) != 8 {
		t.Fatalf("a %d-byte page: %v", len(under), err)
	}
	// Over it: the lane's transport refuses the answer (and the replay), so it is never a window.
	over := append(append([]byte{}, under[:len(under)-1]...), bytes.Repeat([]byte(" "), wire.CalendarWindowBytes-len(under)+2)...)
	over = append(over, '}')
	o := newWorld(t)
	o.answer(200, over)
	o.answer(200, over)
	if _, err := o.client.Window(o.ctx, page.Window, false); err == nil {
		t.Fatalf("a %d-byte page was read", len(over))
	}
	// Other routes keep their 1 MiB.
	c := newWorld(t)
	c.answer(200, append(bytes.Repeat([]byte(" "), 1<<20), fixture(t, "connectionsResult")...))
	c.answer(200, append(bytes.Repeat([]byte(" "), 1<<20), fixture(t, "connectionsResult")...))
	if _, err := c.client.Connections(c.ctx); err == nil {
		t.Fatal("a connections answer over 1 MiB was read")
	}
}

func TestCalendarClientAFiveHundredOnACommandIsUncertainAndOnAReadIsUnavailable(t *testing.T) {
	w := newWorld(t)
	w.answer(503, nil)
	create := &calendar.Create{Calendar: "c", Title: "T", Start: calendar.CalendarTime{Kind: "date", Value: "2027-01-01", Timezone: "UTC"},
		End: calendar.CalendarTime{Kind: "date", Value: "2027-01-02", Timezone: "UTC"}, Repeat: "none", Guests: []string{}, Conference: "none"}
	if _, err := w.client.Command(w.ctx, calendar.Command{OperationID: "11111111-1111-4111-8111-111111111111", Connection: "c", Generation: 1, Scope: "occurrence", Create: create}); KindOf(err) != DeliveryUncertain {
		t.Fatalf("command 5xx: %v", err)
	}
	w.answer(503, nil)
	if _, err := w.client.Connections(w.ctx); KindOf(err) != Unavailable {
		t.Fatalf("read 5xx: %v", err)
	}
}

// A lost answer is replayed by the lane and returned when the replay is the request's own route; a replay that is
// lost too is deliveryUncertain, and the request went once.
func TestCalendarClientLostAnswers(t *testing.T) {
	w := newWorld(t)
	w.node.Script(nodetest.Answer{Fail: nodetest.FailAfterDispatch})
	w.answer(200, fixture(t, "capabilities"))
	if caps, err := w.client.Capabilities(w.ctx); err != nil || !caps.Enabled {
		t.Fatalf("replayed: %+v %v", caps, err)
	}
	lost := newWorld(t)
	lost.node.Script(nodetest.Answer{Fail: nodetest.FailAfterDispatch}, nodetest.Answer{Fail: nodetest.FailAfterDispatch})
	if _, err := lost.client.Connections(lost.ctx); KindOf(err) != DeliveryUncertain {
		t.Fatalf("lost twice: %v", err)
	}
	if paths, _ := lost.arrivals(); len(paths) == 0 || paths[0] != "POST /v1/calendar/connections/read" {
		t.Fatalf("arrivals %v", paths)
	}
}

func TestCalendarClientUnreachableAndCancelled(t *testing.T) {
	w := newWorld(t)
	w.node.FailBeforeDispatch("/v1/calendar/", 1)
	if _, err := w.client.Connections(w.ctx); KindOf(err) != Unavailable {
		t.Fatalf("unreachable: %v", err)
	}
	ctx, cancel := context.WithCancel(w.ctx)
	cancel()
	if _, err := w.client.Connections(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	// (A fresh lane: the unreachable one waits out its pause.)
	r := newWorld(t)
	r.node.Script(nodetest.Answer{Status: 401, SessionProblem: "node-auth-rejected"})
	if _, err := r.client.Connections(r.ctx); KindOf(err) != Unauthorized {
		t.Fatalf("auth rejected: %v", err)
	}
}

func TestCalendarProblemCategories(t *testing.T) {
	for kind, want := range map[Kind][2]string{
		Unsupported: {"unavailable", ""}, Conflict: {"conflict", ""}, Unavailable: {"unavailable", ""}, Unauthorized: {"unauthorized", ""},
		InvalidResponse: {"unavailable", ""}, DeliveryUncertain: {"unavailable", ""}, UnknownOperation: {"not_found", ""},
		TargetCalendarRequired: {"conflict", "target_calendar_required"}, SnapshotChanged: {"conflict", "snapshot_changed"},
		CalendarIndexPending: {"conflict", "calendar_index_pending"}, InvalidRequest: {"invalid_request", ""},
	} {
		if kind.Category() != want[0] || kind.Code() != want[1] {
			t.Errorf("%s: %s/%s", kind, kind.Category(), kind.Code())
		}
	}
}

// A canonical ID alone proves nothing. The requested operation must be a durable
// alias of that intent; its read-back must agree with the canonical read-back.
func TestCalendarClientCanonicalReceiptMustMatchAlias(t *testing.T) {
	for _, edit := range []bool{false, true} {
		for _, mismatch := range []string{"event", "revision", "unknown", "unavailable", "none"} {
			t.Run(fmt.Sprintf("edit=%v/%s", edit, mismatch), func(t *testing.T) {
				w := newWorld(t)
				response := calendar.Participation("accepted")
				command := calendar.Command{OperationID: "asked", Connection: "c", Generation: 1, Event: "event", Invitation: "inv", Revision: "before", Scope: "occurrence", Response: &response}
				if edit {
					command.Response = nil
					command.Invitation = ""
					command.Edit = &calendar.Edit{Title: "Changed", Start: calendar.CalendarTime{Kind: "date", Value: "2027-01-01", Timezone: "UTC"}, End: calendar.CalendarTime{Kind: "date", Value: "2027-01-02", Timezone: "UTC"}}
				}
				canonical := wire.CalendarReceipt{OperationID: "canonical", Owner: "google", Calendar: "confirmed", Delivery: "not_needed", Event: "event", Revision: "after"}
				w.answer(200, encodeFamily(t, "command-result", wire.CalendarCommandResult{Receipt: canonical}))
				alias := canonical
				alias.OperationID = "asked"
				switch mismatch {
				case "event":
					alias.Event = "unrelated"
				case "revision":
					alias.Revision = "stale"
				}
				if mismatch == "unavailable" {
					w.answer(503, problemBody("unavailable", ""))
				} else if mismatch == "unknown" {
					w.answer(200, operationRead(t, []wire.CalendarReceipt{canonical}, "asked"))
				} else {
					w.answer(200, operationRead(t, []wire.CalendarReceipt{alias, canonical}))
				}
				got, err := w.client.Command(w.ctx, command)
				if mismatch == "none" {
					if err != nil || got != canonical {
						t.Fatalf("valid alias: %+v %v", got, err)
					}
				} else if mismatch == "unavailable" {
					if KindOf(err) != DeliveryUncertain {
						t.Fatalf("lost admitted command: %v", err)
					}
				} else if KindOf(err) != InvalidResponse {
					t.Fatalf("accepted %s receipt: %+v %v", mismatch, got, err)
				}
			})
		}
	}
}
