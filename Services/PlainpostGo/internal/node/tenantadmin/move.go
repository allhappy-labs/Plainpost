package tenantadmin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// A tenant's move to another cell (NL-3). The move stays the operator's runbook
// (Deploy/sync-node/runbooks/multi-tenant-cell.md); these routes make its steps safe:
//
//	POST /admin/v1/tenants/{id}/move/begin   sets the move's hold
//	GET  /admin/v1/tenants/{id}/move         reads it
//	POST /admin/v1/tenants/{id}/move/end     clears it
//
// A held tenant runs nothing (no runtime claims it, its holder lets it go) and its row does not change: a pause,
// resume, suspend, limits, erase or erase schedule is refused with 409 tenant_moving until the move ends, and its
// clients are answered unavailable. The export and the removal of the source both need the hold with no runtime
// left ("moving": true, "running": false). The archive carries no hold of its own: an imported tenant arrives held,
// and move/end at the destination is what starts it there.
const (
	moveRoute      = "move"
	moveBeginRoute = "move/begin"
	moveEndRoute   = "move/end"

	kindTenantMove = "node-admin.tenant-move.v1"

	// codeTenantMoving (409) refuses a change to a tenant under a move's hold. It is not final: Sync Control
	// tries again later, as for unavailable.
	codeTenantMoving = "tenant_moving"
	// codeTenantNotMoving (409) refuses an export of a tenant without the hold.
	codeTenantNotMoving = "tenant_not_moving"
	// codeTenantStillRunning (409) refuses an export of a held tenant whose runtime has not stopped yet; the
	// holder lets go within one lease term.
	codeTenantStillRunning = "tenant_still_running"
)

// moveStore is the directory's move hold; *postgres.Repository implements it.
type moveStore interface {
	BeginTenantMove(ctx context.Context, id tenant.ID) error
	EndTenantMove(ctx context.Context, id tenant.ID) error
	TenantMove(ctx context.Context, id tenant.ID) (nodepostgres.TenantMove, bool, error)
}

// tenantMoveWire is node-admin.tenant-move.v1, keys in order.
type tenantMoveWire struct {
	Kind        string  `json:"kind"`
	Moving      bool    `json:"moving"`
	MovingSince *string `json:"movingSince,omitempty"`
	Running     bool    `json:"running"`
}

// move answers the three routes. begin and end take an empty body.
func (h *handler) move(w http.ResponseWriter, r *http.Request, id tenant.ID, route string) {
	moves, ok := h.store.(moveStore)
	if !ok || h.directoryReader == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	if route != moveRoute {
		if body, err := io.ReadAll(io.LimitReader(r.Body, 1)); err != nil || len(body) != 0 {
			writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
			return
		}
	}
	var err error
	switch route {
	case moveBeginRoute:
		err = moves.BeginTenantMove(r.Context(), id)
	case moveEndRoute:
		err = moves.EndTenantMove(r.Context(), id)
	}
	// Every process's claims read the directory itself; this process's cached record goes now.
	h.directory.Forget(id)
	switch {
	case err == nil:
	case errors.Is(err, nodepostgres.ErrTenantErasing):
		writeProblem(w, http.StatusConflict, codeTenantErasing)
		return
	case errors.Is(err, nodepostgres.ErrEraseScheduled):
		// The schedule would not travel: clear it, move, and set a new one at the destination.
		writeProblem(w, http.StatusConflict, codeEraseScheduleExists)
		return
	case errors.Is(err, nodepostgres.ErrTenantNotFound), errors.Is(err, nodepostgres.ErrInstallationTenant):
		h.writeMissingTenant(w, r, id)
		return
	default:
		slog.Warn("tenant admin move", "code", "tenant_move_failed")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	move, found, err := moves.TenantMove(r.Context(), id)
	switch {
	case err != nil:
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
	case !found:
		h.writeMissingTenant(w, r, id)
	default:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, tenantMoveWire{Kind: kindTenantMove, Moving: move.Since != nil, MovingSince: optionalWireTime(move.Since), Running: move.Running})
	}
}

// writeMissingTenant answers for a tenant with no directory row: a purged one is refused as erasing, as the
// lifecycle routes refuse it; with no receipt either it is unknown.
func (h *handler) writeMissingTenant(w http.ResponseWriter, r *http.Request, id tenant.ID) {
	erased, err := h.erasedTenant(r.Context(), id)
	switch {
	case err != nil:
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
	case erased:
		writeProblem(w, http.StatusConflict, codeTenantErasing)
	default:
		writeProblem(w, http.StatusNotFound, codeNotFound)
	}
}
