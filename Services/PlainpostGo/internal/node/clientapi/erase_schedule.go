package clientapi

import (
	"bytes"
	"errors"
	"io"
	"net/http"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// EraseScheduleCapability is listed only by a multi-mode (hosted) Node, as
// hosted.v1 is: GET /v1/status's "hosted" carries eraseScheduledAt and
// eraseScheduleReason while an erase is scheduled, and any member device
// cancels it with POST EraseScheduleCancelPath. A self-hosted Node has no
// tenant admin listener, so it can never hold a schedule.
const EraseScheduleCapability = "erase_schedule.v1"

// EraseScheduleCancelPath is the device's cancel route.
const EraseScheduleCancelPath = "/v1/account/erase-schedule/cancel"

// EraseScheduleReasonStartOver is the only schedule reason: the owner lost
// every device and asked to start over.
const EraseScheduleReasonStartOver = "start_over"

// The cancel's states: something was scheduled and is now cancelled, or
// nothing was (a second device's tap is harmless).
const (
	EraseScheduleCancelled = "cancelled"
	EraseScheduleNone      = "none"
)

const (
	eraseScheduleCancelRequestKind = "node-account.erase-schedule-cancel-request.v1"
	eraseScheduleCancelResultKind  = "node-account.erase-schedule-cancel-result.v1"
)

// ErrEraseUnderway is HostedPolicy.CancelEraseSchedule's answer once the
// scheduled erase began: it can no longer be cancelled.
var ErrEraseUnderway = errors.New("the scheduled erase is underway")

// wantEraseScheduleCancelBody is the only body the cancel route accepts.
var wantEraseScheduleCancelBody = []byte(`{"kind":"` + eraseScheduleCancelRequestKind + `"}`)

type eraseScheduleCancelResultWire struct {
	Kind  string `json:"kind"`
	State string `json:"state"`
}

// serveEraseScheduleCancelHTTP answers POST EraseScheduleCancelPath for an
// authenticated member device (the session middleware admits only those;
// any member may cancel): 200 node-account.erase-schedule-cancel-result.v1
// with state "cancelled" or "none", or 409 conflict with reason
// erase_underway once the erase began. Without a cancel (single mode) the
// route does not exist: 404, as an unknown route. It logs nothing at Info or
// above.
func serveEraseScheduleCancelHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, _ sessionauth.Principal) {
	cancel := dependencies.Hosted.CancelEraseSchedule
	if cancel == nil {
		writeHTTPProblem(writer, http.StatusNotFound, ProblemInvalidRequest)
		return
	}
	writer.Header().Set("Cache-Control", "no-store")
	if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, int64(len(wantEraseScheduleCancelBody))+1))
	if err != nil || !bytes.Equal(body, wantEraseScheduleCancelBody) {
		writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
		return
	}
	state, err := cancel(request.Context())
	switch {
	case errors.Is(err, ErrEraseUnderway):
		writeHTTPProblemBecause(writer, http.StatusConflict, ProblemConflict, ReasonEraseUnderway)
		return
	case err != nil || (state != EraseScheduleCancelled && state != EraseScheduleNone):
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	raw, err := canonicalJSON(eraseScheduleCancelResultWire{Kind: eraseScheduleCancelResultKind, State: state})
	if err != nil {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(raw)
}
