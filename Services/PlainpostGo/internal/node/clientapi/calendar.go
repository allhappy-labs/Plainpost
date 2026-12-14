package clientapi

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// CalendarService is the complete private calendar capability. Commands remain
// unavailable until a durable coordinator is explicitly supplied.
type CalendarService interface {
	CalendarCapabilities(context.Context, sessionauth.Principal) (CalendarCapabilities, error)
	CalendarConnections(context.Context, sessionauth.Principal) (CalendarConnectionsResult, error)
	ConfigureCalendar(context.Context, sessionauth.Principal, CalendarConnectionCommand) (CalendarConnectionResult, error)
	DisconnectCalendar(context.Context, sessionauth.Principal, CalendarDisconnectCommand) (CalendarConnectionResult, error)
	CalendarWindow(context.Context, sessionauth.Principal, CalendarWindowRequest) (CalendarWindowResult, error)
	CalendarEvent(context.Context, sessionauth.Principal, CalendarEventRequest) (CalendarEventResult, error)
	CalendarInvitations(context.Context, sessionauth.Principal, CalendarInvitationReadRequest) (CalendarInvitationReadResult, error)
	SubmitCalendar(context.Context, sessionauth.Principal, CalendarCommandRequest) (CalendarCommandResult, error)
	CalendarReceipts(context.Context, sessionauth.Principal, CalendarOperationReadRequest) (CalendarOperationReadResult, error)
}

func serveCalendarHTTP(w http.ResponseWriter, r *http.Request, d HTTPDependencies, p sessionauth.Principal) {
	s, ok := d.Service.(CalendarService)
	path := r.URL.Path
	get := path == "/v1/calendar/capabilities"
	method := "POST"
	if get {
		method = "GET"
	}
	if r.Method != method {
		writeCalendarProblem(w, http.StatusMethodNotAllowed, ProblemInvalidRequest)
		return
	}
	if get {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1))
		if err != nil || len(raw) != 0 {
			writeCalendarProblem(w, 400, ProblemInvalidRequest)
			return
		}
	} else {
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" {
			writeCalendarProblem(w, 415, ProblemInvalidRequest)
			return
		}
	}
	if d.ClientAPIReady == nil || d.ClientAPIReady(r.Context()) != nil {
		writeCalendarProblem(w, 503, ProblemUnavailable)
		return
	}
	if !ok {
		writeCalendarProblem(w, 501, ProblemUnavailable)
		return
	}
	switch path {
	case "/v1/calendar/capabilities":
		value, err := s.CalendarCapabilities(r.Context(), p)
		writeCalendarResult(w, "capabilities", value, err, 1<<20)
	case "/v1/calendar/connections/read":
		calendarHTTPCall(w, r, p, CalendarConnectionBytes, "connections-request", "connections-result", func(ctx context.Context, p sessionauth.Principal, _ CalendarConnectionsRequest) (CalendarConnectionsResult, error) {
			return s.CalendarConnections(ctx, p)
		})
	case "/v1/calendar/connections/configure":
		calendarHTTPCall(w, r, p, CalendarConnectionBytes, "connection-command", "connection-result", func(ctx context.Context, p sessionauth.Principal, q CalendarConnectionRequest) (CalendarConnectionResult, error) {
			return s.ConfigureCalendar(ctx, p, q.Command)
		})
	case "/v1/calendar/connections/disconnect":
		calendarHTTPCall(w, r, p, CalendarConnectionBytes, "disconnect-command", "connection-result", s.DisconnectCalendar)
	case "/v1/calendar/window":
		calendarHTTPCall(w, r, p, CalendarCommandBytes, "window-request", "window-result", s.CalendarWindow)
	case "/v1/calendar/event":
		calendarHTTPCall(w, r, p, CalendarCommandBytes, "event-request", "event-result", s.CalendarEvent)
	case "/v1/calendar/invitations":
		calendarHTTPCall(w, r, p, CalendarCommandBytes, "invitation-read-request", "invitation-read-result", s.CalendarInvitations)
	case "/v1/calendar/commands":
		calendarHTTPCall(w, r, p, CalendarCommandBytes, "command-request", "command-result", s.SubmitCalendar)
	case "/v1/calendar/operations/read":
		calendarHTTPCall(w, r, p, CalendarCommandBytes, "operation-read-request", "operation-read-result", s.CalendarReceipts)
	default:
		writeCalendarProblem(w, 404, ProblemInvalidRequest)
	}
}
func calendarHTTPCall[Q any, R any](w http.ResponseWriter, r *http.Request, p sessionauth.Principal, limit int, requestKind, resultKind string, call func(context.Context, sessionauth.Principal, Q) (R, error)) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, int64(limit+1)))
	if err != nil {
		writeCalendarProblem(w, 400, ProblemInvalidRequest)
		return
	}
	if len(raw) > limit {
		writeCalendarProblem(w, 413, ProblemInvalidRequest)
		return
	}
	var request Q
	if err = decodeCalendarFamily(raw, requestKind, &request); err != nil {
		writeCalendarProblem(w, 400, ProblemInvalidRequest)
		return
	}
	result, err := call(r.Context(), p, request)
	max := 1 << 20
	if resultKind == "window-result" {
		max = CalendarWindowBytes
	}
	writeCalendarResult(w, resultKind, result, err, max)
}
func writeCalendarResult(w http.ResponseWriter, kind string, value any, err error, limit int) {
	if err != nil {
		category := ProblemCategory(err)
		status := 503
		switch category {
		case ProblemInvalidRequest:
			status = 400
		case ProblemUnauthorized:
			status = 403
		case ProblemConflict:
			status = 409
		default:
			category = ProblemUnavailable
		}
		problem := calendarProblem(category)
		if category == ProblemConflict && errors.Is(err, calendar.ErrTargetCalendarRequired) {
			problem.Code = "target_calendar_required"
		}
		if category == ProblemConflict && errors.Is(err, errCalendarSnapshotChanged) {
			problem.Code = "snapshot_changed"
		}
		if category == ProblemConflict && errors.Is(err, calendar.ErrIndexPending) {
			problem.Code = "calendar_index_pending"
		}
		writeCalendarProblemValue(w, status, problem)
		return
	}
	raw, err := encodeCalendarFamily(kind, value)
	if err != nil || len(raw) > limit {
		writeCalendarProblem(w, 503, ProblemUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(200)
	_, _ = w.Write(raw)
}

func writeCalendarProblem(w http.ResponseWriter, status int, category NodeSyncProblem) {
	writeCalendarProblemValue(w, status, calendarProblem(category))
}

func writeCalendarProblemValue(w http.ResponseWriter, status int, problem CalendarProblem) {
	raw, _ := encodeCalendarFamily("problem", problem)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
