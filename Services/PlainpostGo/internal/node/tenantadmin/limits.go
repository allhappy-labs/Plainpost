package tenantadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

const (
	limitsRoute = "limits"
	// kindTenantLimits is a tenant's own limits (crypto and operations
	// hygiene design §2.7): what Central derived from its billing subject's
	// plan, which Sync Control sets here. The Node never hears the plan.
	kindTenantLimits = "node-admin.tenant-limits.v1"
	// codeLimitsAboveCell (409) refuses limits with a field above the cell's
	// configured value: the cell's value is every tenant's ceiling. Sync
	// Control retries until an operator raises the cell or Central lowers
	// the plan.
	codeLimitsAboveCell = "limits_above_cell"
)

// limitsStore is the repository's tenant limits side.
type limitsStore interface {
	SetTenantLimits(ctx context.Context, id tenant.ID, limits tenant.Limits) error
}

// limitsFieldsWire is node-admin.tenant-limits.v1's limits. Every member is
// optional; an absent one is the cell's value, and an empty object clears the
// tenant's own limits.
type limitsFieldsWire struct {
	DailyDownloadMB      *int `json:"dailyDownloadMB,omitempty"`
	Mailboxes            *int `json:"mailboxes,omitempty"`
	RecipientsPerMessage *int `json:"recipientsPerMessage,omitempty"`
	ScheduledSendsPerDay *int `json:"scheduledSendsPerDay,omitempty"`
}

// decodeTenantLimits reads one node-admin.tenant-limits.v1 object: exactly
// kind and limits, limits holding only known members, each a whole number
// within its bound (tenant.Limits.Valid).
func decodeTenantLimits(w http.ResponseWriter, r *http.Request) (tenant.Limits, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		return tenant.Limits{}, errInvalidRequest
	}
	if err := exactMembers(body, "kind", "limits"); err != nil {
		return tenant.Limits{}, err
	}
	var request struct {
		Kind   *string         `json:"kind"`
		Limits json.RawMessage `json:"limits"`
	}
	if err := json.Unmarshal(body, &request); err != nil || request.Kind == nil || *request.Kind != kindTenantLimits {
		return tenant.Limits{}, errInvalidRequest
	}
	if err := exactMembers(request.Limits, "dailyDownloadMB", "mailboxes", "recipientsPerMessage", "scheduledSendsPerDay"); err != nil {
		return tenant.Limits{}, err
	}
	var fields limitsFieldsWire
	decoder := json.NewDecoder(bytes.NewReader(request.Limits))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fields); err != nil {
		return tenant.Limits{}, errInvalidRequest
	}
	limits := tenant.Limits{}
	for _, field := range []struct {
		value *int
		into  *int
	}{
		{fields.DailyDownloadMB, &limits.DailyDownloadMB}, {fields.Mailboxes, &limits.Mailboxes},
		{fields.RecipientsPerMessage, &limits.RecipientsPerMessage}, {fields.ScheduledSendsPerDay, &limits.ScheduledSendsPerDay},
	} {
		if field.value == nil {
			continue
		}
		if *field.value <= 0 {
			return tenant.Limits{}, errInvalidRequest
		}
		*field.into = *field.value
	}
	if !limits.Valid() {
		return tenant.Limits{}, errInvalidRequest
	}
	return limits, nil
}

// limits answers PUT /admin/v1/tenants/{id}/limits with 204: the tenant's own
// limits become the request's, replacing any earlier ones, and its node reads
// them within seconds, with no restart. A field above the cell's configured
// value is 409 limits_above_cell; erasing and erased tenants are 409
// tenant_erasing; an unknown tenant or the installation tenant is 404.
func (h *handler) limits(w http.ResponseWriter, r *http.Request, id tenant.ID) {
	if r.Method != http.MethodPut {
		writeProblem(w, http.StatusNotFound, codeNotFound)
		return
	}
	limits, err := decodeTenantLimits(w, r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	if h.limitsStore == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	if limits.Above(h.cellLimits) {
		writeProblem(w, http.StatusConflict, codeLimitsAboveCell)
		return
	}
	err = h.limitsStore.SetTenantLimits(r.Context(), id, limits)
	switch {
	case err == nil:
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, nodepostgres.ErrTenantErasing):
		writeProblem(w, http.StatusConflict, codeTenantErasing)
	case errors.Is(err, nodepostgres.ErrTenantMoving):
		writeProblem(w, http.StatusConflict, codeTenantMoving)
	case errors.Is(err, nodepostgres.ErrTenantNotFound):
		erased, readErr := h.erasedTenant(r.Context(), id)
		switch {
		case readErr != nil:
			writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		case erased:
			writeProblem(w, http.StatusConflict, codeTenantErasing)
		default:
			writeProblem(w, http.StatusNotFound, codeNotFound)
		}
	default:
		slog.Warn("tenant admin limits", "code", "tenant_limits_failed")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
	}
}
