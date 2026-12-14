package tenantadmin

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// lifecycleRoutes are POST /admin/v1/tenants/{id}/{route} and the lifecycle
// each moves the tenant to, from active, paused or suspended alike.
var lifecycleRoutes = map[string]tenant.Lifecycle{
	"pause":   tenant.Paused,
	"resume":  tenant.Active,
	"suspend": tenant.Suspended,
}

type lifecycleRequest struct {
	ErasesAt *string `json:"erasesAt"`
	Kind     *string `json:"kind"`
	PausesAt *string `json:"pausesAt"`
	// UnlessSuspended, "true" when set: a suspended tenant stays as it is.
	UnlessSuspended *string `json:"unlessSuspended"`
}

// decodeLifecycleRequest reads one node-admin.lifecycle-request.v1 object
// and returns its scheduled pause and erase (an absent date is nil) and whether a
// suspended tenant stays as it is.
func decodeLifecycleRequest(w http.ResponseWriter, r *http.Request) (pausesAt, erasesAt *time.Time, unlessSuspended bool, err error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		return nil, nil, false, errInvalidRequest
	}
	if err := exactMembers(body, "erasesAt", "kind", "pausesAt", "unlessSuspended"); err != nil {
		return nil, nil, false, err
	}
	var request lifecycleRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return nil, nil, false, errInvalidRequest
	}
	if request.Kind == nil || *request.Kind != kindLifecycleRequest {
		return nil, nil, false, errInvalidRequest
	}
	if request.UnlessSuspended != nil && *request.UnlessSuspended != "true" {
		return nil, nil, false, errInvalidRequest
	}
	if pausesAt, err = parseWireTime(request.PausesAt); err != nil {
		return nil, nil, false, err
	}
	if erasesAt, err = parseWireTime(request.ErasesAt); err != nil {
		return nil, nil, false, err
	}
	return pausesAt, erasesAt, request.UnlessSuspended != nil, nil
}

// parseWireTime reads an optional YYYY-MM-DDTHH:MM:SSZ time, refusing any
// other form (fractions, offsets, out-of-range fields).
func parseWireTime(value *string) (*time.Time, error) {
	if value == nil {
		return nil, nil
	}
	parsed, err := time.Parse(wireTimeLayout, *value)
	if err != nil || wireTime(parsed) != *value {
		return nil, errInvalidRequest
	}
	return &parsed, nil
}

// lifecycle answers POST /admin/v1/tenants/{id}/pause|resume|suspend: the
// tenant moves to the route's lifecycle and both scheduled dates become the
// request's. Erasing, and erased (purged: only the receipt remains),
// refuse with 409 tenant_erasing; an unknown tenant or the installation
// tenant is 404. The tenant keeps its runtime; the directory write fails the
// sends a pause held (plainpost_set_tenant_lifecycle), and the workers read
// the lifecycle for the rest of spec §9.5 (lifecyclework, the scheduler's gate
// and the rules hook).
func (h *handler) lifecycle(w http.ResponseWriter, r *http.Request, id tenant.ID, to tenant.Lifecycle) {
	pausesAt, erasesAt, unlessSuspended, err := decodeLifecycleRequest(w, r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	if h.store == nil || h.directoryReader == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	// One transaction: the lifecycle and both dates change together or not
	// at all.
	if unlessSuspended {
		err = h.store.SetTenantLifecycleAndScheduleUnlessSuspended(r.Context(), id, to, pausesAt, erasesAt)
	} else {
		err = h.store.SetTenantLifecycleAndSchedule(r.Context(), id, to, pausesAt, erasesAt)
	}
	// Every process's workers and status read the directory record: this
	// one reads the change at once, the others within the TTL.
	h.directory.Forget(id)
	switch {
	case err == nil:
	case errors.Is(err, nodepostgres.ErrTenantErasing):
		writeProblem(w, http.StatusConflict, codeTenantErasing)
		return
	case errors.Is(err, nodepostgres.ErrTenantMoving):
		// Held for a move to another cell: the same request is accepted once the move ends.
		writeProblem(w, http.StatusConflict, codeTenantMoving)
		return
	case errors.Is(err, nodepostgres.ErrTenantNotFound):
		// No row: a purged tenant (its receipt answers GET as "erased") is
		// refused as erasing, since erasing is terminal; with no receipt
		// either it is unknown.
		erased, readErr := h.erasedTenant(r.Context(), id)
		switch {
		case readErr != nil:
			writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		case erased:
			writeProblem(w, http.StatusConflict, codeTenantErasing)
		default:
			writeProblem(w, http.StatusNotFound, codeNotFound)
		}
		return
	case errors.Is(err, nodepostgres.ErrInstallationTenant):
		writeProblem(w, http.StatusNotFound, codeNotFound)
		return
	default:
		slog.Warn("tenant admin lifecycle", "code", "tenant_lifecycle_failed")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	h.writeTenant(w, r, id, http.StatusOK)
}

// UntilReady answers every request 503 unavailable until ready reports
// true: the multi-mode process's startup checks (Ready and CheckTenancy)
// have passed. A nil ready is never ready.
func UntilReady(ready func() bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ready == nil || next == nil || !ready() {
			writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}
