package tenantadmin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"time"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantexport"
)

// The archive routes: POST /admin/v1/tenants/{id}/export and
// POST /admin/v1/tenants/import.
const (
	exportRoute = "export"
	importPath  = tenantsPath + "/import"
	archiveType = "application/vnd.plainpost.tenant-archive"
	// archiveTransferTimeout replaces the listener's read and write bounds
	// for one archive transfer: a tenant's archive takes longer than an
	// admin request.
	archiveTransferTimeout = 6 * time.Hour
)

// importReceiptHeader carries the receipt `operations tenant-remove-moved` asks
// for at the source: a header, since the tenant body's schema is closed.
const importReceiptHeader = "Plainpost-Import-Receipt"

// tenantArchiver is the export side of tenantexport.Exporter.
type tenantArchiver interface {
	Export(ctx context.Context, id tenant.ID, w io.Writer) error
	ImportWithReceipt(ctx context.Context, r io.Reader) (tenant.Record, string, error)
}

var _ tenantArchiver = (*tenantexport.Exporter)(nil)

// extendArchiveDeadlines lifts the listener's bounds for this transfer
// where the connection supports it.
func extendArchiveDeadlines(w http.ResponseWriter) {
	controller := http.NewResponseController(w)
	deadline := time.Now().Add(archiveTransferTimeout)
	_ = controller.SetReadDeadline(deadline)
	_ = controller.SetWriteDeadline(deadline)
}

// export answers POST /admin/v1/tenants/{id}/export (empty body) with 200
// application/vnd.plainpost.tenant-archive: the tenant's archive (tenantexport), streamed. An
// unknown tenant and the installation tenant are 404; an erasing or purged
// one is 409 tenant_erasing, and one with an erase schedule in force is 409
// erase_schedule_exists (a move would drop it). A failure after the archive
// has started aborts the connection, so the client sees a truncated
// archive, which Import refuses.
// That includes the tenant starting to erase mid-stream: Export's erase
// watcher stops the export (nodepostgres.ErrTenantErasing).
func (h *handler) export(w http.ResponseWriter, r *http.Request, id tenant.ID) {
	if body, err := io.ReadAll(io.LimitReader(r.Body, 1)); err != nil || len(body) != 0 {
		writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	if h.archiver == nil || h.directoryReader == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	h.directory.Forget(id)
	record, found, err := h.directoryReader.ByID(r.Context(), id)
	switch {
	case err != nil:
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	case !found:
		// No row: a purged tenant is refused as erasing, as the lifecycle
		// routes refuse it; with no receipt either it is unknown.
		erased, err := h.erasedTenant(r.Context(), id)
		switch {
		case err != nil:
			writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		case erased:
			writeProblem(w, http.StatusConflict, codeTenantErasing)
		default:
			writeProblem(w, http.StatusNotFound, codeNotFound)
		}
		return
	case record.Installation:
		writeProblem(w, http.StatusNotFound, codeNotFound)
		return
	case record.Lifecycle == tenant.Erasing:
		writeProblem(w, http.StatusConflict, codeTenantErasing)
		return
	}
	extendArchiveDeadlines(w)
	stream := &archiveStream{w: w}
	err = h.archiver.Export(r.Context(), id, stream)
	switch {
	case err == nil:
		if !stream.started {
			stream.start()
		}
	case stream.started:
		slog.Warn("tenant admin export", "code", "tenant_export_failed")
		panic(http.ErrAbortHandler)
	case errors.Is(err, nodepostgres.ErrTenantNotFound):
		writeProblem(w, http.StatusNotFound, codeNotFound)
	case errors.Is(err, nodepostgres.ErrTenantErasing):
		writeProblem(w, http.StatusConflict, codeTenantErasing)
	case errors.Is(err, nodepostgres.ErrEraseScheduled):
		// A move would drop the schedule: cancel it, move, and set a new
		// one (a new ID) on the destination.
		writeProblem(w, http.StatusConflict, codeEraseScheduleExists)
	case errors.Is(err, nodepostgres.ErrTenantNotMoving):
		// Only a tenant under a move's hold is exported: POST …/move/begin first.
		writeProblem(w, http.StatusConflict, codeTenantNotMoving)
	case errors.Is(err, nodepostgres.ErrTenantStillRunning):
		writeProblem(w, http.StatusConflict, codeTenantStillRunning)
	default:
		slog.Warn("tenant admin export", "code", "tenant_export_failed")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
	}
}

// archiveStream answers 200 application/vnd.plainpost.tenant-archive on its first write.
type archiveStream struct {
	w       http.ResponseWriter
	started bool
}

func (s *archiveStream) start() {
	s.started = true
	header := s.w.Header()
	header.Set("Content-Type", archiveType)
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	s.w.WriteHeader(http.StatusOK)
}

func (s *archiveStream) Write(p []byte) (int, error) {
	if !s.started {
		s.start()
	}
	return s.w.Write(p)
}

// importTenant answers POST /admin/v1/tenants/import, whose body is a
// tenant archive (application/vnd.plainpost.tenant-archive), with 201 and the imported tenant
// (node-admin.tenant.v1). A malformed archive, one of another schema
// version, one of rows of another tenant or one over the import limit is
// 400 invalid_request; an ID or origin this cell holds, or objects already
// in the tenant's namespace, is 409 tenant_exists; an erased tenant's ID is 409 tenant_erasing (its
// receipt is its tombstone). Import makes no key: the tenant's wrapped data
// key arrives as a row, under the same Transit key name.
func (h *handler) importTenant(w http.ResponseWriter, r *http.Request) {
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != archiveType {
		writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	if h.archiver == nil || h.directoryReader == nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	extendArchiveDeadlines(w)
	record, receipt, err := h.archiver.ImportWithReceipt(r.Context(), r.Body)
	switch {
	case err == nil:
	case errors.Is(err, nodepostgres.ErrTenantErased):
		writeProblem(w, http.StatusConflict, codeTenantErasing)
		return
	case errors.Is(err, nodepostgres.ErrTenantExists):
		writeProblem(w, http.StatusConflict, codeTenantExists)
		return
	case errors.Is(err, tenantexport.ErrObjectsPresent):
		// Not a tenant this cell holds: objects left in its namespace (a
		// killed import, or a store another cell shares). The wire code
		// stays closed; the operator clears the namespace by hand.
		slog.Warn("tenant admin import", "code", "tenant_import_objects_present")
		writeProblem(w, http.StatusConflict, codeTenantExists)
		return
	case errors.Is(err, tenantexport.ErrInvalidArchive), errors.Is(err, tenantexport.ErrSchemaVersion):
		writeProblem(w, http.StatusBadRequest, codeInvalidRequest)
		return
	case errors.Is(err, nodepostgres.ErrTenantRestoreUnknown):
		// The COMMIT failed and a fresh read could not tell whether it
		// landed: the objects are kept, and a read of the tenant settles it.
		slog.Warn("tenant admin import", "code", "tenant_import_outcome_unknown")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	default:
		slog.Warn("tenant admin import", "code", "tenant_import_failed")
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	h.directory.ForgetHost(record.Origin)
	h.directory.Forget(record.ID)
	h.notifyCreated(record.ID)
	w.Header().Set(importReceiptHeader, receipt)
	h.writeTenant(w, r, record.ID, http.StatusCreated)
}
