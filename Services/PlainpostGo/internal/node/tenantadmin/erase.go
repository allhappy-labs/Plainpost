package tenantadmin

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// The erase routes: POST /admin/v1/tenants/{id}/{route}.
const (
	eraseRoute        = "erase"
	keyDestroyedRoute = "key-destroyed"
)

type kindOnlyRequest struct {
	Kind *string `json:"kind"`
}

// decodeKindOnly reads one object whose only member is "kind": want.
func decodeKindOnly(w http.ResponseWriter, r *http.Request, want string) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		return errInvalidRequest
	}
	if err := exactMembers(body, "kind"); err != nil {
		return err
	}
	var request kindOnlyRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return errInvalidRequest
	}
	if request.Kind == nil || *request.Kind != want {
		return errInvalidRequest
	}
	return nil
}

// erase answers POST /admin/v1/tenants/{id}/erase
// ({"kind":"node-admin.erase-request.v1"}, optionally with
// "eraseScheduleID"): the tenant's erase receipt is
// written and the tenant becomes erasing, in one transaction, and the answer
// is 202 with the tenant. A repeat answers the same, with the first
// receipt (a purged tenant answers lifecycle "erased"). An unknown tenant
// and the installation tenant are 404. An erasing tenant with no receipt is
// a moved source being removed: 409 tenant_erasing, nothing written. The process's erase saga does the
// rest; the tenant's erase.keyDestroyedAt appears once its key is gone.
//
// With eraseScheduleID the erase is the one that schedule is due for, and
// happens only through RequestScheduledTenantErase, which decides in the
// erase's own transaction: a schedule in force is consumed and the erase
// requested (a repeat answers the receipt); a cancelled, replaced or
// missing schedule is 409 erase_schedule_cancelled and nothing is written.
// The due time is not checked: the operator owns it.
func (h *handler) erase(w http.ResponseWriter, r *http.Request, id tenant.ID) {
	schedule, err := decodeEraseRequest(w, r)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	if h.store == nil || h.directoryReader == nil || (schedule != nil && h.schedules == nil) {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	// An erasing tenant with no receipt is a moved source being removed
	// (operations tenant-remove-moved; a create's rollback writes its receipt
	// with the lifecycle). Its key and mailboxes are the destination's, so an
	// erase would drain and destroy them.
	if record, found, err := h.directoryReader.ByID(r.Context(), id); err != nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	} else if found && !record.Installation && record.Lifecycle == tenant.Erasing {
		if _, erased, err := h.store.TenantErasure(r.Context(), id); err != nil {
			writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
			return
		} else if !erased {
			writeProblem(w, http.StatusConflict, codeTenantErasing)
			return
		}
	}
	if schedule != nil {
		_, err = h.schedules.RequestScheduledTenantErase(r.Context(), id, *schedule, h.now())
	} else {
		_, err = h.store.RequestTenantErase(r.Context(), id, h.now())
	}
	// This process drops its cached entry at once, so no cached active
	// record outlives the request here; the others within the TTL.
	h.directory.Forget(id)
	switch {
	case err == nil:
	case errors.Is(err, nodepostgres.ErrTenantNotFound), errors.Is(err, nodepostgres.ErrInstallationTenant):
		writeProblem(w, http.StatusNotFound, codeNotFound)
		return
	case errors.Is(err, nodepostgres.ErrEraseScheduleCancelled):
		writeProblem(w, http.StatusConflict, codeEraseScheduleCancelled)
		return
	case errors.Is(err, nodepostgres.ErrTenantMoving):
		// Never erase a copy mid-move: the erase works on what the destination uses too. End the move first.
		writeProblem(w, http.StatusConflict, codeTenantMoving)
		return
	default:
		slog.Warn("tenant admin erase", "code", "tenant_erase_request_failed")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	h.writeTenant(w, r, id, http.StatusAccepted)
}

// keyDestroyed answers POST /admin/v1/tenants/{id}/key-destroyed
// ({"kind":"node-admin.key-destroyed.v1"}): Sync Control's confirmation that
// the external destroyer deleted the tenant's Transit key. It answers 202
// with the tenant (a repeat too). A tenant without an erase receipt, or one
// whose erase has not reached provider_drained (its key is still needed to
// return snoozed mail and save pending sends), is 409 tenant_not_erasing:
// Sync Control confirms only once erase.phase is provider_drained. The saga
// counts the key destroyed only once the Transit key is also gone.
func (h *handler) keyDestroyed(w http.ResponseWriter, r *http.Request, id tenant.ID) {
	if err := decodeKindOnly(w, r, kindKeyDestroyed); err != nil {
		writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	if h.store == nil || h.directoryReader == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	_, err := h.store.ConfirmTenantKeyDestroyed(r.Context(), id, h.now())
	switch {
	case err == nil:
	case errors.Is(err, nodepostgres.ErrTenantNotFound), errors.Is(err, nodepostgres.ErrEraseNotDrained):
		// No receipt, or an erase not yet at provider_drained (it still
		// needs the key): the existing reason fits both, since the key is not
		// the erase's to destroy yet.
		writeProblem(w, http.StatusConflict, codeTenantNotErasing)
		return
	default:
		slog.Warn("tenant admin key destroyed", "code", "tenant_key_destroyed_failed")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	h.directory.Forget(id)
	h.writeTenant(w, r, id, http.StatusAccepted)
}
