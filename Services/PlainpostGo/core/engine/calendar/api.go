package calendar

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/assembly"
	"github.com/allhappy-labs/plainpost/services/core/calendar/window"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
)

// The engine's request surface (core-api-v1's calendar group for a Direct account; core/ffi/calendar_direct.go
// converts). Calls are bounded local reads of the store; Refresh, Configure, Disconnect, Command and Follow are the
// writer's submits.

// Access states (core-api-v1 CalendarAccessState).
const (
	AccessReady               = "ready"
	AccessConnect             = "connect"
	AccessNeedsCalendarAccess = "needsCalendarAccess"
	AccessSignInAgain         = "signInAgain"
	AccessUnavailable         = "unavailable"
)

// StaleAfter is how old a window's refresh may be before the window answers stale (the 5-minute subscription
// refresh plus slack, as the Node route's cache).
const StaleAfter = 5*time.Minute + 30*time.Second

// Access is the account's calendar state for the UI's route (decision 4): ready with an enabled connection;
// connect with none (Node → Direct lands here, decision 16); needsCalendarAccess when a Google calendar has no
// calendar grant or one without the calendar scopes; signInAgain when Google refused the calendar grant. The mail's
// sign-in state is not the calendar's (SPEC-H 8.1: the calendar has its own Google grant, CalDAV its own password).
func (e *Engine) Access(ctx context.Context, accountID string) (string, error) {
	account, ok := e.cfg.Accounts.Account(accountID)
	if !ok {
		return AccessUnavailable, nil
	}
	inst, err := e.instance()
	if err != nil {
		return "", err
	}
	rows, err := inst.store.Connections(ctx, e.accountID(accountID))
	if err != nil {
		return "", err
	}
	enabled := false
	for _, c := range rows {
		enabled = enabled || c.Enabled
	}
	switch e.access(accountID) {
	case GoogleAccessSignInAgain:
		return AccessSignInAgain, nil
	case GoogleAccessNeedsCalendarAccess:
		if account.GoogleCalendar() {
			return AccessNeedsCalendarAccess, nil
		}
	}
	if enabled {
		return AccessReady, nil
	}
	return AccessConnect, nil
}

// Connections are the account's visible connections and their calendars (the Node's CalendarConnections).
func (e *Engine) Connections(ctx context.Context, accountID string) ([]wire.CalendarConnection, error) {
	inst, err := e.instance()
	if err != nil {
		return nil, err
	}
	a := e.accountID(accountID)
	rows, err := inst.store.Connections(ctx, a)
	if err != nil {
		return nil, err
	}
	cols, err := inst.store.Collections(ctx, a, nil)
	if err != nil {
		return nil, err
	}
	out := []wire.CalendarConnection{}
	for _, c := range rows {
		if !c.Enabled && !c.SetupFailed {
			continue
		}
		native := window.Connection(c)
		for _, col := range cols {
			if col.Connection == c.ID {
				native.Calendars = append(native.Calendars, window.Collection(col))
			}
		}
		out = append(out, native)
	}
	return out, nil
}

// WindowEvent is one event of a window and its calendar's colour.
type WindowEvent struct {
	Event wire.CalendarEvent
	Color string
}

// WindowView is one account's part of a merged window.
type WindowView struct {
	Events      []WindowEvent
	Stale       bool
	RefreshedAt string
	Coverage    string
	// Cached: the account has a connection, so the coverage and refreshed time mean something.
	Cached bool
}

// Window reads one account's events in w from the store (never the network): hidden calendars and, unless
// showDeclined, declined events are left out; stale when the last refresh is older than StaleAfter, missing, or
// incomplete. A writer engine also notes the window, so the loop refreshes it when it is stale (decision 9: the
// visible window).
func (e *Engine) Window(ctx context.Context, accountID string, w calendar.Window, hidden []string, showDeclined bool) (WindowView, error) {
	inst, err := e.instance()
	if err != nil {
		return WindowView{}, err
	}
	a := e.accountID(accountID)
	cols, err := inst.store.Collections(ctx, a, nil)
	if err != nil {
		return WindowView{}, err
	}
	view := WindowView{Events: []WindowEvent{}}
	if len(cols) == 0 {
		return view, nil
	}
	snapshot, err := inst.coordinator.Read(ctx, a, nil, w)
	if err != nil && snapshot.Events == nil {
		return WindowView{}, err
	}
	colors := map[calendar.CalendarID]string{}
	for _, col := range cols {
		colors[col.ID] = window.Collection(col).Color
	}
	skip := map[string]bool{}
	for _, id := range hidden {
		skip[id] = true
	}
	for _, event := range snapshot.Events {
		if event.Key.Account != a || skip[string(event.Key.Calendar)] || !showDeclined && event.Response == "declined" {
			continue
		}
		view.Events = append(view.Events, WindowEvent{Event: window.Event(event), Color: colors[event.Key.Calendar]})
	}
	view.Cached = true
	view.Coverage = snapshot.Coverage
	if !snapshot.RefreshedAt.IsZero() {
		view.RefreshedAt = snapshot.RefreshedAt.UTC().Format(time.RFC3339)
	}
	now := e.cfg.Now()
	view.Stale = snapshot.RefreshedAt.IsZero() || now.Sub(snapshot.RefreshedAt) > StaleAfter || snapshot.Coverage != "complete"
	if view.Stale {
		e.want(accountID, w)
	}
	return view, nil
}

// Event reads one stored event.
func (e *Engine) Event(ctx context.Context, accountID, eventID string) (wire.CalendarEvent, error) {
	inst, err := e.instance()
	if err != nil {
		return wire.CalendarEvent{}, err
	}
	a := e.accountID(accountID)
	event, err := inst.store.CalendarEvent(ctx, a, calendar.EventID(eventID))
	if err != nil {
		return wire.CalendarEvent{}, err
	}
	if event.Key.Account != a || string(event.ID) != eventID {
		return wire.CalendarEvent{}, calendar.ErrConflict
	}
	return window.Event(event), nil
}

// Invitations reads the invitations of mail messages (decision 10), resolved to the account's stored events. It is a
// call and never reaches the provider: on the writer it ingests the leaves already stored (InvitationIngress.ReadLocal)
// and hands what needs the provider (a missing leaf, an old message's discovery through Config.Parts) to the loop,
// which says calendarChanged{invitations} when done (ingest.go); a reader core's handle is read-only, so it only reads
// (InvitationIngress.Peek: a stored leaf not ingested yet shows pending_parse until the writer ingests it).
func (e *Engine) Invitations(ctx context.Context, accountID string, messageIDs []string) ([]wire.CalendarInvitation, error) {
	invitations, _, err := e.InvitationsPending(ctx, accountID, messageIDs)
	return invitations, err
}

// InvitationsPending is Invitations with, on a reader core, Peek's work: the messages a full read would still do
// something for (P7-u3). The reader can't write, so the app forwards them to the writer (CalendarIngest → Ingest). The
// writer queues its own work, so pending is always empty there.
func (e *Engine) InvitationsPending(ctx context.Context, accountID string, messageIDs []string) ([]wire.CalendarInvitation, []string, error) {
	inst, err := e.instance()
	if err != nil {
		return nil, nil, err
	}
	if inst.invitations == nil {
		return []wire.CalendarInvitation{}, nil, nil
	}
	a := e.accountID(accountID)
	var rows []calendar.Invitation
	var pending []string
	if _, readOnly := inst.store.(readOnlyStore); readOnly {
		rows, pending, err = inst.invitations.Peek(ctx, a, messageIDs)
	} else {
		// The writer answers as the reader does while every message is settled (Peek lists no work): a read, with
		// no parse and no write per message (G5). Only a request with work ingests, through ReadLocal, as before.
		var work []string
		rows, work, err = inst.invitations.Peek(ctx, a, messageIDs)
		if err == nil && len(work) > 0 {
			rows, work, err = inst.invitations.ReadLocal(ctx, a, messageIDs)
			e.queueIngest(accountID, work)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	invitations, err := assembly.NativeInvitations(ctx, inst.store, inst.coordinator, a, rows)
	if err != nil {
		return nil, nil, err
	}
	return invitations, pending, nil
}

// Receipts reads operations' receipts; an unknown ID is listed apart. A queued delivery reads as in_flight: the
// wire's step states don't name the device's queue. An uncertain write the worker stopped reading back
// (calendar.GivenUp) is also abandoned: its outcome is unknown for good, and nothing writes it again.
func (e *Engine) Receipts(ctx context.Context, accountID string, operationIDs []string) (receipts []wire.CalendarReceipt, unknown, abandoned []string, err error) {
	if !validOperationIDs(operationIDs) {
		return nil, nil, nil, ErrInvalidRequest
	}
	inst, err := e.instance()
	if err != nil {
		return nil, nil, nil, err
	}
	a := e.accountID(accountID)
	receipts, unknown, abandoned = []wire.CalendarReceipt{}, []string{}, []string{}
	var batch map[string]calendar.OperationRecord
	if store, ok := inst.store.(calendar.ReceiptStore); ok {
		if batch, err = store.OperationReceipts(ctx, a, operationIDs); err != nil {
			return nil, nil, nil, err
		}
	}
	for _, id := range operationIDs {
		op, found := batch[id]
		var err error
		if !found {
			op, err = inst.store.Operation(ctx, a, id)
		}
		if errors.Is(err, calendar.ErrNotFound) {
			unknown = append(unknown, id)
			continue
		}
		if err != nil {
			return nil, nil, nil, err
		}
		// The store resolves an alias (a deduped second operation ID) to the canonical operation; the wire keeps the
		// ID asked for, as the Node's operation read does.
		receipt := WireReceipt(op.Receipt)
		receipt.OperationID = id
		receipts = append(receipts, receipt)
		// The last claim increments its counter before the provider read. Wait
		// for its durable completion marker, or (old journals / a crashed final
		// claim) its lease expiry. The bounded worker attempt ends before that lease.
		if calendar.GivenUp(op) && (op.Receipt.Code == calendar.ConfirmationAbandonedCode || !e.cfg.Now().Before(op.LeaseUntil)) {
			abandoned = append(abandoned, id)
		}
	}
	return receipts, unknown, abandoned, nil
}

// WireReceipt is a receipt as node-calendar-v1 carries it: a queued delivery is in_flight.
func WireReceipt(r calendar.Receipt) wire.CalendarReceipt {
	if r.Delivery == calendar.StepQueued {
		r.Delivery = "in_flight"
	}
	return r
}

// Capabilities are a Direct account's calendar capabilities: CalDAV always, Google for a Google account (its own
// calendar grant, whatever the mail signs in with: accounts.Account.GoogleCalendar).
func (e *Engine) Capabilities(accountID string) (wire.CalendarCapabilities, error) {
	account, ok := e.cfg.Accounts.Account(accountID)
	if !ok {
		return wire.CalendarCapabilities{}, ErrUnknownAccount
	}
	out := wire.CalendarCapabilities{Version: 1, Enabled: true, Providers: []string{"caldav"}}
	if account.GoogleCalendar() {
		out.Providers = []string{"google", "caldav"}
	}
	return out, nil
}

// Command admits a create, an edit or a response (the Node's SubmitCalendar): the receipt answers at once, and the
// worker carries the work out (Pass).
func (e *Engine) Command(ctx context.Context, accountID string, q calendar.Command) (wire.CalendarReceipt, error) {
	if calendar.ValidateCommand(q) != nil {
		return wire.CalendarReceipt{}, ErrInvalidRequest
	}
	inst, err := e.instance()
	if err != nil {
		return wire.CalendarReceipt{}, err
	}
	a := e.accountID(accountID)
	if err := e.directAuthority(ctx, accountID); err != nil {
		return wire.CalendarReceipt{}, err
	}
	if _, err := e.setupConnection(ctx, inst, a, string(q.Connection), q.Generation); err != nil {
		return wire.CalendarReceipt{}, err
	}
	receipt, err := inst.commands.Submit(ctx, a, DeviceTrustEpoch, q)
	if err != nil {
		return wire.CalendarReceipt{}, err
	}
	e.nudge()
	e.changed(accountID, ScopeReceipts, q.OperationID)
	return WireReceipt(receipt), nil
}

// Follow answers whether the device knows an operation (decision 12's import is the Node route's; a Direct
// account's operations are the device's own journal rows).
func (e *Engine) Follow(ctx context.Context, accountID, operationID string) (bool, error) {
	inst, err := e.instance()
	if err != nil {
		return false, err
	}
	_, err = inst.store.Operation(ctx, e.accountID(accountID), operationID)
	if errors.Is(err, calendar.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// ProblemCode is a calendar error's node-calendar-v1 conflict refinement, or "".
func ProblemCode(err error) string {
	switch {
	case errors.Is(err, calendar.ErrTargetCalendarRequired):
		return "target_calendar_required"
	case errors.Is(err, calendar.ErrIndexPending):
		return "calendar_index_pending"
	case errors.Is(err, window.ErrSnapshotChanged):
		return "snapshot_changed"
	}
	return ""
}

// ProblemCategory is a calendar error's node-calendar-v1 category (the Node's mapCalendarError).
func ProblemCategory(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrInvalidRequest), errors.Is(err, calendar.ErrInvalid):
		return "invalid_request"
	case errors.Is(err, ErrUnknownAccount):
		return "not_found"
	case errors.Is(err, calendar.ErrTargetCalendarRequired), errors.Is(err, calendar.ErrIndexPending), errors.Is(err, calendar.ErrConflict),
		errors.Is(err, calendar.ErrStaleGeneration), errors.Is(err, calendar.ErrNotFound), errors.Is(err, calendar.ErrCalendarLimit),
		errors.Is(err, calendar.ErrRemapRequired), errors.Is(err, calendar.ErrTrustChanged):
		return "conflict"
	}
	return "unavailable"
}

// validOperationIDs bounds a batch read (the wire's 1…200 distinct identifiers).
func validOperationIDs(ids []string) bool {
	if len(ids) > nodecalendarv1.OperationReadRequestOperationIDsMaxItems {
		return false
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || strings.TrimSpace(id) != id || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}
