package nodeclient

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	corenode "github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
)

// Transport sends one signed request on an account's Node session (P6-t's session.Lane): it reconciles whatever
// custody holds first, and an answer lost after dispatch is replayed once and returned when the replay is this
// request's own route (the lane's Proxy rule, as Swift's NodeCalendarClient asked its sender). The ffi's transport
// is the core's lane for the account's Node; tests use nodetest's Node behind a real lane.
type Transport interface {
	Send(ctx context.Context, account string, request corenode.Request) (corenode.Response, error)
}

// Client is the node-calendar-v1 client of one account (the port of Swift's NodeCalendarClient): the nine routes,
// the batch reads, window paging with the README's bounds, and its problem mapping.
type Client struct {
	transport Transport
	account   string
}

// NewClient is account's client over transport.
func NewClient(transport Transport, account string) *Client {
	return &Client{transport: transport, account: account}
}

// Paging bounds (README "Command bodies…": "the native client collects pages with duplicate-event, cycle and
// total-page bounds"), as Swift's.
const (
	// MaxWindowPages is the most pages one window read follows.
	MaxWindowPages = 128
	// MaxWindowEvents is the most events one window read collects over its pages.
	MaxWindowEvents = 100_000
	// MaxWindowRestarts is how often a window read starts over after snapshot_changed before it answers conflict.
	MaxWindowRestarts = 3
	// MaxBatchIDs is the batch reads' bound (message and operation IDs).
	MaxBatchIDs = nodecalendarv1.OperationReadRequestOperationIDsMaxItems
	// readBodyLimit is a request body's bound outside the two command families (README: 256 KiB commands).
	readBodyLimit = wire.CalendarCommandBytes
)

// Capabilities reads GET /v1/calendar/capabilities; a 404/501 is unsupported, a version other than 1 too.
func (c *Client) Capabilities(ctx context.Context) (wire.CalendarCapabilities, error) {
	body, err := c.execute(ctx, "GET", "/v1/calendar/capabilities", nil, true, false)
	if err != nil {
		return wire.CalendarCapabilities{}, err
	}
	var result wire.CalendarCapabilities
	if err := decode(body, "capabilities", &result); err != nil {
		return wire.CalendarCapabilities{}, err
	}
	if result.Version != 1 {
		return wire.CalendarCapabilities{}, problem(Unsupported, "calendar API version %d", result.Version)
	}
	return result, nil
}

// Connections reads the account's enabled connections.
func (c *Client) Connections(ctx context.Context) ([]wire.CalendarConnection, error) {
	var result wire.CalendarConnectionsResult
	if err := c.call(ctx, "connections/read", wire.CalendarConnectionsRequest{}, "connections-request", "connections-result", readBodyLimit, false, &result); err != nil {
		return nil, err
	}
	return result.Connections, nil
}

// Configure sends a connection command.
func (c *Client) Configure(ctx context.Context, command wire.CalendarConnectionCommand) (wire.CalendarConnectionResult, error) {
	var result wire.CalendarConnectionResult
	err := c.call(ctx, "connections/configure", wire.CalendarConnectionRequest{Command: command}, "connection-command", "connection-result", wire.CalendarConnectionBytes, false, &result)
	return result, err
}

// Disconnect sends a disconnect command.
func (c *Client) Disconnect(ctx context.Context, command wire.CalendarDisconnectCommand) (wire.CalendarConnectionResult, error) {
	var result wire.CalendarConnectionResult
	err := c.call(ctx, "connections/disconnect", command, "disconnect-command", "connection-result", wire.CalendarConnectionBytes, false, &result)
	return result, err
}

// Window reads a whole window, page by page. Only the first page asks the Node to refresh (refresh); a snapshot that
// changes between pages starts over from the first page as a read (no refresh), at most MaxWindowRestarts times, and
// then answers conflict. The first page's refresh metadata describes the whole result.
func (c *Client) Window(ctx context.Context, window calendar.Window, refresh bool) (wire.CalendarWindowResult, error) {
	request := wire.CalendarWindowRequest{Window: window, Refresh: refresh}
	for range MaxWindowRestarts {
		result, err := c.windowPages(ctx, request)
		if KindOf(err) != SnapshotChanged {
			return result, err
		}
		request = wire.CalendarWindowRequest{Window: window}
	}
	return wire.CalendarWindowResult{}, problem(Conflict, "the window kept changing between pages")
}

func (c *Client) windowPages(ctx context.Context, request wire.CalendarWindowRequest) (wire.CalendarWindowResult, error) {
	next := request
	cursors := map[string]bool{request.Cursor: true}
	eventIDs := map[string]bool{}
	var accumulated *wire.CalendarWindowResult
	for range MaxWindowPages {
		var page wire.CalendarWindowResult
		if err := c.call(ctx, "window", next, "window-request", "window-result", readBodyLimit, false, &page); err != nil {
			return wire.CalendarWindowResult{}, err
		}
		if !sameWindow(page.Window, request.Window) {
			return wire.CalendarWindowResult{}, problem(InvalidResponse, "a page answered another window")
		}
		for _, event := range page.Events {
			if eventIDs[event.ID] {
				return wire.CalendarWindowResult{}, problem(InvalidResponse, "event %q came twice", event.ID)
			}
			eventIDs[event.ID] = true
		}
		if accumulated == nil {
			first := page
			first.Events = slices.Clone(page.Events)
			accumulated = &first
		} else {
			accumulated.Events = append(accumulated.Events, page.Events...)
			accumulated.NextCursor = page.NextCursor
		}
		if len(accumulated.Events) > MaxWindowEvents {
			return wire.CalendarWindowResult{}, problem(InvalidResponse, "the window has more than %d events", MaxWindowEvents)
		}
		if page.NextCursor == "" {
			return *accumulated, nil
		}
		if len(page.Events) == 0 || cursors[page.NextCursor] {
			return wire.CalendarWindowResult{}, problem(InvalidResponse, "the window's pages don't advance")
		}
		cursors[page.NextCursor] = true
		next = wire.CalendarWindowRequest{Window: request.Window, Cursor: page.NextCursor}
	}
	return wire.CalendarWindowResult{}, problem(InvalidResponse, "the window has more than %d pages", MaxWindowPages)
}

func sameWindow(a, b calendar.Window) bool {
	return a.Start.Equal(b.Start) && a.End.Equal(b.End) && a.Timezone == b.Timezone
}

// Event reads one event.
func (c *Client) Event(ctx context.Context, id string) (wire.CalendarEvent, error) {
	if err := validIDs([]string{id}); err != nil {
		return wire.CalendarEvent{}, err
	}
	var result wire.CalendarEventResult
	if err := c.call(ctx, "event", wire.CalendarEventRequest{EventID: id}, "event-request", "event-result", readBodyLimit, false, &result); err != nil {
		return wire.CalendarEvent{}, err
	}
	return result.Event, nil
}

// Invitations reads the invitations of up to MaxBatchIDs messages.
func (c *Client) Invitations(ctx context.Context, messageIDs []string) ([]wire.CalendarInvitation, error) {
	if err := validIDs(messageIDs); err != nil {
		return nil, err
	}
	var result wire.CalendarInvitationReadResult
	if err := c.call(ctx, "invitations", wire.CalendarInvitationReadRequest{MessageIDs: messageIDs}, "invitation-read-request", "invitation-read-result", readBodyLimit, false, &result); err != nil {
		return nil, err
	}
	return result.Invitations, nil
}

// Command sends a create, edit or response. Exactly one of them; only a create names no revision. A 5xx may have
// come after the commit, so it is deliveryUncertain: only the receipt can say.
func (c *Client) Command(ctx context.Context, command calendar.Command) (wire.CalendarReceipt, error) {
	branches := 0
	for _, set := range []bool{command.Edit != nil, command.Response != nil, command.Create != nil} {
		if set {
			branches++
		}
	}
	if command.Generation == 0 || command.Generation > nodecalendarv1.CounterMaximum || branches != 1 || (command.Create == nil && command.Revision == "") {
		return wire.CalendarReceipt{}, problem(InvalidRequest, "a command is exactly one create, edit or response under a generation, and only a create names no revision")
	}
	var result wire.CalendarCommandResult
	if err := c.call(ctx, "commands", wire.CalendarCommandRequest{Command: command}, "command-request", "command-result", wire.CalendarCommandBytes, true, &result); err != nil {
		return wire.CalendarReceipt{}, err
	}
	if result.Receipt.OperationID != command.OperationID {
		if command.Create != nil {
			return wire.CalendarReceipt{}, problem(InvalidResponse, "the receipt names another operation")
		}
		// A different ID is only a dedupe hint. Verify the durable alias: Node admission
		// binds it to the same event/invitation revision and exact intent (IntentDigest).
		// Receipt.Revision is the resulting revision, so comparing it to the command's
		// pre-write revision would reject successful edits and attendee-copy responses.
		// Read both together to allow progress since the command answer.
		receipts, _, err := c.Receipts(ctx, []string{command.OperationID, result.Receipt.OperationID})
		if err != nil {
			// The command already answered: a failed verification read cannot mean
			// it was never dispatched (Unavailable would discard the local intent).
			return wire.CalendarReceipt{}, &Problem{Kind: DeliveryUncertain, Message: "the canonical receipt could not be verified", Err: err}
		}
		if len(receipts) != 2 {
			return wire.CalendarReceipt{}, problem(InvalidResponse, "the canonical receipt has no admitted alias")
		}
		alias, canonical := receipts[0], receipts[1]
		if canonical.OperationID == command.OperationID {
			alias, canonical = canonical, alias
		}
		alias.OperationID = canonical.OperationID
		if alias != canonical {
			return wire.CalendarReceipt{}, problem(InvalidResponse, "the alias and canonical receipts disagree")
		}
		result.Receipt = canonical
	}
	return result.Receipt, nil
}

// Receipts reads operations' receipts: the receipts the Node has and the operations it says the account never
// admitted (unknown: the only definitive "not received"). An operation in neither isn't known yet either way.
func (c *Client) Receipts(ctx context.Context, operationIDs []string) ([]wire.CalendarReceipt, []string, error) {
	if err := validIDs(operationIDs); err != nil {
		return nil, nil, err
	}
	var result wire.CalendarOperationReadResult
	if err := c.call(ctx, "operations/read", wire.CalendarOperationReadRequest{OperationIDs: operationIDs}, "operation-read-request", "operation-read-result", readBodyLimit, false, &result); err != nil {
		return nil, nil, err
	}
	requested := map[string]bool{}
	for _, id := range operationIDs {
		requested[id] = true
	}
	seen := map[string]bool{}
	for _, id := range result.UnknownOperationIDs {
		if !requested[id] || seen[id] {
			return nil, nil, problem(InvalidResponse, "the unknown operations aren't the requested ones")
		}
		seen[id] = true
	}
	for _, receipt := range result.Receipts {
		if !requested[receipt.OperationID] || seen[receipt.OperationID] {
			return nil, nil, problem(InvalidResponse, "the receipts aren't the requested operations")
		}
		seen[receipt.OperationID] = true
	}
	return result.Receipts, result.UnknownOperationIDs, nil
}

// validIDs is the batch reads' rule: 1…MaxBatchIDs distinct identifiers (operation and message IDs share it).
func validIDs(ids []string) error {
	if len(ids) == 0 || len(ids) > MaxBatchIDs {
		return problem(InvalidRequest, "a batch read names 1…%d IDs", MaxBatchIDs)
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || len([]rune(id)) > nodecalendarv1.IdentifierMaxLength || strings.ContainsRune(id, 0) || seen[id] {
			return problem(InvalidRequest, "a batch read's IDs are distinct identifiers")
		}
		seen[id] = true
	}
	return nil
}

// call sends one POST family and decodes its result family.
func (c *Client) call(ctx context.Context, route string, request any, requestKind, resultKind string, limit int, commits bool, result any) error {
	body, err := wire.EncodeFamily(requestKind, request)
	if err != nil || len(body) > limit {
		return &Problem{Kind: InvalidRequest, Message: "the " + requestKind + " doesn't encode within its bounds", Err: err}
	}
	answer, err := c.execute(ctx, "POST", "/v1/calendar/"+route, body, false, commits)
	if err != nil {
		return err
	}
	return decode(answer, resultKind, result)
}

func decode(body []byte, kind string, result any) error {
	if err := wire.DecodeFamily(body, kind, result); err != nil {
		return &Problem{Kind: InvalidResponse, Message: "the " + kind + " doesn't decode", Err: err}
	}
	return nil
}

// execute is Swift's NodeCalendarClient.execute over the lane: a lost answer the lane couldn't replay is
// deliveryUncertain, a rejected signature unauthorized, any other lane failure unavailable; the status is mapped
// before decoding, and a command's 5xx is deliveryUncertain. A cancelled context answers its own error.
func (c *Client) execute(ctx context.Context, method, path string, body []byte, capability, commits bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	response, err := c.transport.Send(ctx, c.account, corenode.Request{Method: method, Path: path, Body: body, Caller: corenode.CallerService})
	if err != nil {
		switch {
		case ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) && !errors.Is(err, corenode.ErrTransportFailureAfterDispatch):
			return nil, ctx.Err()
		case errors.Is(err, corenode.ErrAuthenticationRejected):
			return nil, &Problem{Kind: Unauthorized, Message: "the Node rejected the session", Err: err}
		case errors.Is(err, corenode.ErrApplicationResultUncertain), errors.Is(err, corenode.ErrTransportFailureAfterDispatch):
			return nil, &Problem{Kind: DeliveryUncertain, Message: "the answer was lost after the request went out", Err: err}
		}
		return nil, &Problem{Kind: Unavailable, Message: "the Node couldn't be asked", Err: err}
	}
	if commits && response.Status >= 500 && response.Status <= 599 {
		return nil, problem(DeliveryUncertain, "the Node answered %d to a command", response.Status)
	}
	if err := statusProblem(response.Status, response.Body, capability); err != nil {
		return nil, err
	}
	limit := 1 << 20
	if method == "POST" && path == "/v1/calendar/window" {
		limit = wire.CalendarWindowBytes
	}
	if len(response.Body) > limit {
		return nil, problem(InvalidResponse, "the answer is over %d bytes", limit)
	}
	return response.Body, nil
}
