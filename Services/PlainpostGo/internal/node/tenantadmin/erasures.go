package tenantadmin

import (
	"log/slog"
	"net/http"
	"net/url"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
)

const erasuresPath = "/admin/v1/erasures"

// erasuresWire is node-admin.erasures.v1: the erase receipts in one phase,
// oldest request first.
type erasuresWire struct {
	Erasures []erasureEntryWire `json:"erasures"`
	Kind     string             `json:"kind"`
}

type erasureEntryWire struct {
	ID          string `json:"id"`
	Phase       string `json:"phase"`
	RequestedAt string `json:"requestedAt"`
}

// decodePhaseQuery reads the erasures query: exactly one parameter, phase,
// once, holding one of the five erase phases.
func decodePhaseQuery(r *http.Request) (nodepostgres.TenantErasePhase, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(values) != 1 || len(values["phase"]) != 1 {
		return "", errInvalidRequest
	}
	phase := nodepostgres.TenantErasePhase(values["phase"][0])
	if !phase.Valid() {
		return "", errInvalidRequest
	}
	return phase, nil
}

// listErasures answers GET /admin/v1/erasures?phase=<phase>: the erase
// receipts in that phase, oldest request first, at most
// nodepostgres.MaxErasuresListed. Sync Control reads it to reconcile erases
// it has not confirmed (a purged tenant lists under purged: its receipt
// outlives the row). A query that is not exactly one valid phase is 400
// invalid_request.
func (h *handler) listErasures(w http.ResponseWriter, r *http.Request) {
	phase, err := decodePhaseQuery(r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	if h.store == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	erasures, err := h.store.TenantErasuresInPhase(r.Context(), phase, nodepostgres.MaxErasuresListed)
	if err != nil {
		slog.Warn("tenant admin erasures", "code", "tenant_erasures_failed")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	wire := erasuresWire{Erasures: make([]erasureEntryWire, 0, len(erasures)), Kind: kindErasures}
	for _, erasure := range erasures {
		wire.Erasures = append(wire.Erasures, erasureEntryWire{ID: erasure.Tenant.String(), Phase: string(erasure.Phase), RequestedAt: wireTime(erasure.RequestedAt)})
	}
	writeJSON(w, http.StatusOK, wire)
}
