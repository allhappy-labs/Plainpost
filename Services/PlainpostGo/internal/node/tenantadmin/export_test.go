package tenantadmin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantexport"
)

type fakeArchiver struct {
	exportErr     error
	exportWrites  bool
	importErr     error
	imported      tenant.Record
	exports       int
	importsCalled int
}

func (a *fakeArchiver) Export(_ context.Context, _ tenant.ID, w io.Writer) error {
	a.exports++
	if a.exportWrites {
		_, _ = w.Write([]byte("archive"))
	}
	return a.exportErr
}

func (a *fakeArchiver) ImportWithReceipt(_ context.Context, r io.Reader) (tenant.Record, string, error) {
	a.importsCalled++
	_, _ = io.Copy(io.Discard, r)
	if a.importErr != nil {
		return tenant.Record{}, "", a.importErr
	}
	return a.imported, "fake-import-receipt", nil
}

// The archive routes refuse what they must before any work and map the
// exporter's refusals to the closed problem codes.
func TestArchiveRoutesMapRefusals(t *testing.T) {
	id := tenant.NewID()
	created := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	records := map[tenant.ID]tenant.Record{id: {ID: id, Origin: testOrigin, Lifecycle: tenant.Active, CreatedAt: created}}
	exportPath := "/admin/v1/tenants/" + id.String() + "/export"
	problem := func(code string) string { return `{"code":"` + code + `","kind":"node-admin.problem.v1"}` }

	// No exporter: 503 on both routes.
	h := newFakeHandler(t, &fakeBackend{active: true, records: records}, nil, nil)
	if response := serve(h, http.MethodPost, exportPath, ""); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("export without an exporter = %d", response.Code)
	}

	for _, test := range []struct {
		name      string
		lifecycle tenant.Lifecycle
		archiver  *fakeArchiver
		target    tenant.ID
		body      string
		status    int
		response  string
	}{
		{name: "export", lifecycle: tenant.Active, archiver: &fakeArchiver{exportWrites: true}, target: id, status: http.StatusOK, response: "archive"},
		{name: "export of a paused tenant", lifecycle: tenant.Paused, archiver: &fakeArchiver{exportWrites: true}, target: id, status: http.StatusOK, response: "archive"},
		{name: "export with a body", lifecycle: tenant.Active, archiver: &fakeArchiver{}, target: id, body: "{}", status: http.StatusBadRequest, response: problem(codeInvalidRequest)},
		{name: "export of an unknown tenant", lifecycle: tenant.Active, archiver: &fakeArchiver{}, target: tenant.NewID(), status: http.StatusNotFound, response: problem(codeNotFound)},
		{name: "export of an erasing tenant", lifecycle: tenant.Erasing, archiver: &fakeArchiver{}, target: id, status: http.StatusConflict, response: problem(codeTenantErasing)},
		{name: "export racing an erase", lifecycle: tenant.Active, archiver: &fakeArchiver{exportErr: nodepostgres.ErrTenantErasing}, target: id, status: http.StatusConflict, response: problem(codeTenantErasing)},
		{name: "export failing before the archive", lifecycle: tenant.Active, archiver: &fakeArchiver{exportErr: errors.New("database down")}, target: id, status: http.StatusServiceUnavailable, response: problem(codeUnavailable)},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := records[id]
			record.Lifecycle = test.lifecycle
			h := newFakeHandler(t, &fakeBackend{active: true, records: map[tenant.ID]tenant.Record{id: record}}, nil, nil)
			h.archiver = test.archiver
			response := serve(h, http.MethodPost, "/admin/v1/tenants/"+test.target.String()+"/export", test.body)
			if response.Code != test.status || response.Body.String() != test.response {
				t.Fatalf("= %d %s; want %d %s", response.Code, response.Body, test.status, test.response)
			}
			if test.status == http.StatusOK && response.Header().Get("Content-Type") != archiveType {
				t.Fatalf("Content-Type = %q", response.Header().Get("Content-Type"))
			}
			if wantExports := test.status == http.StatusOK || test.archiver.exportErr != nil; (test.archiver.exports == 1) != wantExports {
				t.Fatalf("exports = %d", test.archiver.exports)
			}
		})
	}

	// A failure after the archive started aborts the connection.
	t.Run("export failing mid-archive", func(t *testing.T) {
		h := newFakeHandler(t, &fakeBackend{active: true, records: records}, nil, nil)
		h.archiver = &fakeArchiver{exportWrites: true, exportErr: errors.New("object store down")}
		defer func() {
			if recovered := recover(); recovered != http.ErrAbortHandler {
				t.Fatalf("recovered %v, want http.ErrAbortHandler", recovered)
			}
		}()
		serve(h, http.MethodPost, exportPath, "")
	})

	for _, test := range []struct {
		name        string
		contentType string
		err         error
		status      int
		code        string
	}{
		{name: "not a tar", contentType: "application/json", status: http.StatusBadRequest, code: codeInvalidRequest},
		{name: "erased", contentType: archiveType, err: nodepostgres.ErrTenantErased, status: http.StatusConflict, code: codeTenantErasing},
		{name: "exists", contentType: archiveType, err: nodepostgres.ErrTenantExists, status: http.StatusConflict, code: codeTenantExists},
		{name: "objects present", contentType: archiveType, err: tenantexport.ErrObjectsPresent, status: http.StatusConflict, code: codeTenantExists},
		{name: "invalid", contentType: archiveType, err: fmt.Errorf("%w: bad", tenantexport.ErrInvalidArchive), status: http.StatusBadRequest, code: codeInvalidRequest},
		{name: "schema version", contentType: archiveType, err: tenantexport.ErrSchemaVersion, status: http.StatusBadRequest, code: codeInvalidRequest},
		{name: "unavailable", contentType: archiveType, err: errors.New("database down"), status: http.StatusServiceUnavailable, code: codeUnavailable},
		{name: "outcome unknown", contentType: archiveType, err: fmt.Errorf("%w: reset", nodepostgres.ErrTenantRestoreUnknown), status: http.StatusServiceUnavailable, code: codeUnavailable},
		{name: "too large", contentType: archiveType, err: tenantexport.ErrArchiveTooLarge, status: http.StatusBadRequest, code: codeInvalidRequest},
	} {
		t.Run("import "+test.name, func(t *testing.T) {
			h := newFakeHandler(t, &fakeBackend{active: true, records: records}, nil, nil)
			archiver := &fakeArchiver{importErr: test.err}
			h.archiver = archiver
			request := newRequest(http.MethodPost, importPath, "archive")
			request.Header.Set("Content-Type", test.contentType)
			response := serveRequest(h, request)
			if response.Code != test.status || response.Body.String() != problem(test.code) {
				t.Fatalf("= %d %s; want %d %s", response.Code, response.Body, test.status, test.code)
			}
			if (archiver.importsCalled == 1) != (test.contentType == archiveType) {
				t.Fatalf("imports = %d", archiver.importsCalled)
			}
		})
	}

	// A successful import answers 201 with the tenant, and this process
	// forgets the host and the ID.
	var forgets []string
	h = newFakeHandler(t, &fakeBackend{active: true, records: records}, nil, &forgets)
	h.archiver = &fakeArchiver{imported: records[id]}
	var notified []tenant.ID
	h.created = func(imported tenant.ID) { notified = append(notified, imported) }
	request := newRequest(http.MethodPost, importPath, "archive")
	request.Header.Set("Content-Type", archiveType)
	response := serveRequest(h, request)
	if len(notified) != 1 || notified[0] != id {
		t.Fatalf("Created calls after the import = %v, want [%s]", notified, id)
	}
	want := `{"createdAt":"2026-10-01T00:00:00Z","genesisComplete":true,"id":"` + id.String() + `","kind":"node-admin.tenant.v1","lifecycle":"active","origin":"` + testOrigin + `"}`
	if response.Code != http.StatusCreated || response.Body.String() != want {
		t.Fatalf("import = %d %s\nwant %s", response.Code, response.Body, want)
	}
	if got := response.Header().Get(importReceiptHeader); got != "fake-import-receipt" {
		t.Fatalf("import receipt header = %q", got)
	}
	if len(forgets) < 2 || forgets[0] != "forget-host:"+testOrigin {
		t.Fatalf("forgets = %v", forgets)
	}
}

func newRequest(method, path, body string) *http.Request {
	return httptest.NewRequest(method, path, strings.NewReader(body))
}

func serveRequest(h http.Handler, request *http.Request) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	return response
}
