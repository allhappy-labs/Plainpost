package tenantadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// The erase schedule routes (erase_schedule.v1): GET, POST and DELETE
// /admin/v1/tenants/{id}/erase-schedule. A schedule is a pending erase date
// set without changing the tenant's lifecycle; every member device sees it
// in /v1/status and any of them cancels it. The Node never erases on its
// own: the operator erases later with the schedule's ID (POST …/erase with
// eraseScheduleID), and the Node refuses a schedule no longer in force.
const eraseScheduleRoute = "erase-schedule"

// maxEraseScheduleAhead bounds how far ahead a schedule may be set.
const maxEraseScheduleAhead = 90 * 24 * time.Hour

// eraseScheduleStore is the erase schedule side of Repository. The handler
// finds it on its store; without it the schedule routes and a scheduled
// erase answer 503.
type eraseScheduleStore interface {
	SetTenantEraseSchedule(ctx context.Context, id tenant.ID, schedule uuid.UUID, reason string, erasesAt, now time.Time) (nodepostgres.TenantEraseSchedule, string, error)
	TenantEraseSchedule(ctx context.Context, id tenant.ID) (nodepostgres.TenantEraseSchedule, bool, error)
	CancelTenantEraseSchedule(ctx context.Context, id tenant.ID, by string, now time.Time) (nodepostgres.TenantEraseSchedule, string, error)
	RequestScheduledTenantErase(ctx context.Context, id tenant.ID, schedule uuid.UUID, now time.Time) (nodepostgres.TenantErasure, error)
}

// eraseScheduleWire is node-admin.erase-schedule.v1. cancelledAt appears
// only on a cancelled schedule.
type eraseScheduleWire struct {
	CancelledAt *string `json:"cancelledAt,omitempty"`
	ErasesAt    string  `json:"erasesAt"`
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	Reason      string  `json:"reason"`
	RequestedAt string  `json:"requestedAt"`
	State       string  `json:"state"`
}

func newEraseScheduleWire(schedule nodepostgres.TenantEraseSchedule) eraseScheduleWire {
	return eraseScheduleWire{
		CancelledAt: optionalWireTime(schedule.CancelledAt), ErasesAt: wireTime(schedule.ErasesAt), ID: schedule.ID.String(),
		Kind: kindEraseSchedule, Reason: schedule.Reason, RequestedAt: wireTime(schedule.RequestedAt), State: schedule.State,
	}
}

type eraseScheduleRequest struct {
	ErasesAt *string `json:"erasesAt"`
	ID       *string `json:"id"`
	Kind     *string `json:"kind"`
	Reason   *string `json:"reason"`
}

// parseScheduleID reads a schedule ID: a UUID in its canonical lowercase
// form, not the nil UUID.
func parseScheduleID(text string) (uuid.UUID, error) {
	parsed, err := uuid.Parse(text)
	if err != nil || parsed == uuid.Nil || parsed.String() != text {
		return uuid.UUID{}, errInvalidRequest
	}
	return parsed, nil
}

// decodeEraseScheduleRequest reads one node-admin.erase-schedule-request.v1
// object, every member present: its ID, and its erase time, which must be
// after now and at most maxEraseScheduleAhead after it.
func decodeEraseScheduleRequest(w http.ResponseWriter, r *http.Request, now time.Time) (uuid.UUID, time.Time, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		return uuid.UUID{}, time.Time{}, errInvalidRequest
	}
	if err := exactMembers(body, "erasesAt", "id", "kind", "reason"); err != nil {
		return uuid.UUID{}, time.Time{}, err
	}
	var request eraseScheduleRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return uuid.UUID{}, time.Time{}, errInvalidRequest
	}
	if request.Kind == nil || *request.Kind != kindEraseScheduleRequest || request.Reason == nil || *request.Reason != nodepostgres.EraseScheduleReasonStartOver ||
		request.ID == nil || request.ErasesAt == nil {
		return uuid.UUID{}, time.Time{}, errInvalidRequest
	}
	id, err := parseScheduleID(*request.ID)
	if err != nil {
		return uuid.UUID{}, time.Time{}, err
	}
	erasesAt, err := parseWireTime(request.ErasesAt)
	if err != nil {
		return uuid.UUID{}, time.Time{}, err
	}
	if !erasesAt.After(now) || erasesAt.After(now.Add(maxEraseScheduleAhead)) {
		return uuid.UUID{}, time.Time{}, errInvalidRequest
	}
	return id, *erasesAt, nil
}

// eraseSchedule serves /admin/v1/tenants/{id}/erase-schedule: GET reads,
// POST sets and DELETE clears. Any other method is 404, as an unknown
// route is.
func (h *handler) eraseSchedule(w http.ResponseWriter, r *http.Request, id tenant.ID) {
	switch r.Method {
	case http.MethodGet:
		h.readEraseSchedule(w, r, id)
	case http.MethodPost:
		h.setEraseSchedule(w, r, id)
	case http.MethodDelete:
		h.clearEraseSchedule(w, r, id)
	default:
		writeProblem(w, http.StatusNotFound, codeNotFound)
	}
}

// setEraseSchedule answers POST …/erase-schedule
// ({"erasesAt","id","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}):
// 201 with a new schedule; 200 with the stored one when the same ID is
// already scheduled (a retry: the stored erasesAt wins); 409
// erase_schedule_cancelled for an ID that was cancelled (never revived);
// 409 erase_schedule_exists while another ID is scheduled; 409
// tenant_erasing for an erasing or erased tenant; 404 for an unknown tenant
// or the installation tenant. A new ID replaces a cancelled or consumed
// schedule. The tenant's lifecycle is unchanged.
func (h *handler) setEraseSchedule(w http.ResponseWriter, r *http.Request, id tenant.ID) {
	now := h.now()
	scheduleID, erasesAt, err := decodeEraseScheduleRequest(w, r, now)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	if h.schedules == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	schedule, outcome, err := h.schedules.SetTenantEraseSchedule(r.Context(), id, scheduleID, nodepostgres.EraseScheduleReasonStartOver, erasesAt, now)
	// Status reads the schedule from the directory record: this process
	// reads the change at once, the others within the TTL.
	h.directory.Forget(id)
	if errors.Is(err, nodepostgres.ErrTenantMoving) {
		writeProblem(w, http.StatusConflict, codeTenantMoving)
		return
	}
	if err != nil {
		slog.Warn("tenant admin erase schedule", "code", "tenant_erase_schedule_set_failed")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	switch outcome {
	case nodepostgres.EraseScheduleSetCreated:
		writeJSON(w, http.StatusCreated, newEraseScheduleWire(schedule))
	case nodepostgres.EraseScheduleSetSame:
		writeJSON(w, http.StatusOK, newEraseScheduleWire(schedule))
	case nodepostgres.EraseScheduleSetCancelled:
		writeProblem(w, http.StatusConflict, codeEraseScheduleCancelled)
	case nodepostgres.EraseScheduleSetExists:
		writeProblem(w, http.StatusConflict, codeEraseScheduleExists)
	case nodepostgres.EraseScheduleSetErasing:
		writeProblem(w, http.StatusConflict, codeTenantErasing)
	default:
		writeProblem(w, http.StatusNotFound, codeNotFound)
	}
}

// readEraseSchedule answers GET …/erase-schedule: 200 with the tenant's
// schedule (the one in force, else the latest set) in any state, or 404
// when it has none (an unknown tenant included).
func (h *handler) readEraseSchedule(w http.ResponseWriter, r *http.Request, id tenant.ID) {
	if h.schedules == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	schedule, found, err := h.schedules.TenantEraseSchedule(r.Context(), id)
	switch {
	case err != nil:
		slog.Warn("tenant admin erase schedule", "code", "tenant_erase_schedule_read_failed")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
	case !found:
		writeProblem(w, http.StatusNotFound, codeNotFound)
	default:
		writeJSON(w, http.StatusOK, newEraseScheduleWire(schedule))
	}
}

// clearEraseSchedule answers DELETE …/erase-schedule (no body): the
// operator cancels the schedule in force, 200 with it (state cancelled).
// 404 when none is scheduled: none was set, it was already cancelled, or
// its erase began.
func (h *handler) clearEraseSchedule(w http.ResponseWriter, r *http.Request, id tenant.ID) {
	if !requireNoBody(w, r) {
		return
	}
	if h.schedules == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	cancelled, outcome, err := h.schedules.CancelTenantEraseSchedule(r.Context(), id, nodepostgres.EraseScheduleByOperator, h.now())
	h.directory.Forget(id)
	if errors.Is(err, nodepostgres.ErrTenantMoving) {
		writeProblem(w, http.StatusConflict, codeTenantMoving)
		return
	}
	if err != nil {
		slog.Warn("tenant admin erase schedule", "code", "tenant_erase_schedule_clear_failed")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	if outcome != nodepostgres.EraseScheduleCancelCancelled {
		writeProblem(w, http.StatusNotFound, codeNotFound)
		return
	}
	// The row the cancel changed, not a second read.
	writeJSON(w, http.StatusOK, newEraseScheduleWire(cancelled))
}

// requireNoBody refuses a request that carries a body: 400
// invalid_request.
func requireNoBody(w http.ResponseWriter, r *http.Request) bool {
	if r.Body == nil {
		return true
	}
	var one [1]byte
	if count, err := r.Body.Read(one[:]); count == 0 && errors.Is(err, io.EOF) {
		return true
	}
	writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
	return false
}

type eraseRequest struct {
	EraseScheduleID *string `json:"eraseScheduleID"`
	Kind            *string `json:"kind"`
}

// decodeEraseRequest reads one node-admin.erase-request.v1 object: its kind
// and, optionally, eraseScheduleID, the schedule the erase is due for (nil
// without it).
func decodeEraseRequest(w http.ResponseWriter, r *http.Request) (*uuid.UUID, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		return nil, errInvalidRequest
	}
	if err := exactMembers(body, "eraseScheduleID", "kind"); err != nil {
		return nil, err
	}
	var request eraseRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return nil, errInvalidRequest
	}
	if request.Kind == nil || *request.Kind != kindEraseRequest {
		return nil, errInvalidRequest
	}
	if request.EraseScheduleID == nil {
		return nil, nil
	}
	schedule, err := parseScheduleID(*request.EraseScheduleID)
	if err != nil {
		return nil, err
	}
	return &schedule, nil
}
