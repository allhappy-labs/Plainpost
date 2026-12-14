package tenantadmin

import (
	"net/http"
	"strings"
	"testing"
	"time"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

const (
	eraseRequestBody = `{"kind":"node-admin.erase-request.v1"}`
	keyDestroyedBody = `{"kind":"node-admin.key-destroyed.v1"}`
)

func eraseFixture(t *testing.T, forgets *[]string) (*fakeBackend, *handler, tenant.ID) {
	t.Helper()
	id := tenant.NewID()
	backend := &fakeBackend{active: true, records: map[tenant.ID]tenant.Record{id: {ID: id, Origin: testOrigin, Lifecycle: tenant.Active, CreatedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}}}
	return backend, newFakeHandler(t, backend, nil, forgets), id
}

// POST …/erase writes the receipt and answers 202 with the erasing tenant
// and its erase; a repeat answers the same receipt.
func TestAdminEraseRequestAnswers202WithTheTenant(t *testing.T) {
	var forgets []string
	backend, h, id := eraseFixture(t, &forgets)
	want := `{"createdAt":"2026-10-01T00:00:00Z","erase":{"phase":"requested","report":{"calendarFailed":0,"calendarRevoked":0,"sendsFailed":0,"sendsSaved":0,"snoozesFailed":0,"snoozesReturned":0},"requestedAt":"2026-10-27T12:00:00Z"},"genesisComplete":true,"id":"` + id.String() + `","kind":"node-admin.tenant.v1","lifecycle":"erasing","origin":"` + testOrigin + `"}`
	for range 2 {
		response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/erase", eraseRequestBody)
		if response.Code != http.StatusAccepted || response.Body.String() != want {
			t.Fatalf("erase = %d %s\nwant %s", response.Code, response.Body, want)
		}
		assertCanonicalJSON(t, response.Body.Bytes())
	}
	if len(forgets) < 2 || forgets[0] != "forget" {
		t.Fatalf("directory calls = %v; want the tenant forgotten after the request", forgets)
	}
	if calls := strings.Join(backend.callList(), ","); calls != "request-erase,request-erase" {
		t.Fatalf("calls = %s", calls)
	}
	// Erasing is terminal for the lifecycle routes.
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/resume", `{"kind":"node-admin.lifecycle-request.v1"}`); response.Code != http.StatusConflict {
		t.Fatalf("resume of an erasing tenant = %d %s", response.Code, response.Body)
	}
}

// An erasing tenant with no erase receipt is a moved source being removed
// (operations tenant-remove-moved): its key and mailboxes are the
// destination's, so POST …/erase refuses it and writes no receipt.
func TestAdminEraseRefusesAMovedSourceBeingRemoved(t *testing.T) {
	backend, h, id := eraseFixture(t, nil)
	record := backend.records[id]
	record.Lifecycle = tenant.Erasing
	backend.records[id] = record
	response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/erase", eraseRequestBody)
	if response.Code != http.StatusConflict || response.Body.String() != `{"code":"tenant_erasing","kind":"node-admin.problem.v1"}` {
		t.Fatalf("erase of a source being removed = %d %s", response.Code, response.Body)
	}
	if calls := strings.Join(backend.callList(), ","); strings.Contains(calls, "request-erase") {
		t.Fatalf("calls = %s; want no erase request", calls)
	}
	if _, ok := backend.erasures[id]; ok {
		t.Fatal("a receipt was written")
	}
}

func TestAdminEraseRequestRefusals(t *testing.T) {
	backend, h, id := eraseFixture(t, nil)
	installation := tenant.NewID()
	backend.records[installation] = tenant.Record{ID: installation, Installation: true, Lifecycle: tenant.Active}
	for name, request := range map[string]struct {
		path, body string
		status     int
		code       string
	}{
		"wrong kind":     {"/admin/v1/tenants/" + id.String() + "/erase", keyDestroyedBody, http.StatusBadRequest, codeInvalidRequest},
		"extra member":   {"/admin/v1/tenants/" + id.String() + "/erase", `{"kind":"node-admin.erase-request.v1","x":1}`, http.StatusBadRequest, codeInvalidRequest},
		"mixed case":     {"/admin/v1/tenants/" + id.String() + "/erase", `{"Kind":"node-admin.erase-request.v1"}`, http.StatusBadRequest, codeInvalidRequest},
		"empty":          {"/admin/v1/tenants/" + id.String() + "/erase", ``, http.StatusBadRequest, codeInvalidRequest},
		"unknown tenant": {"/admin/v1/tenants/" + tenant.NewID().String() + "/erase", eraseRequestBody, http.StatusNotFound, codeNotFound},
		"installation":   {"/admin/v1/tenants/" + installation.String() + "/erase", eraseRequestBody, http.StatusNotFound, codeNotFound},
		"bad id":         {"/admin/v1/tenants/not-an-id/erase", eraseRequestBody, http.StatusNotFound, codeNotFound},
		"confirm first":  {"/admin/v1/tenants/" + id.String() + "/key-destroyed", keyDestroyedBody, http.StatusConflict, codeTenantNotErasing},
		"confirm kind":   {"/admin/v1/tenants/" + id.String() + "/key-destroyed", eraseRequestBody, http.StatusBadRequest, codeInvalidRequest},
	} {
		response := serve(h, http.MethodPost, request.path, request.body)
		if response.Code != request.status || response.Body.String() != `{"code":"`+request.code+`","kind":"node-admin.problem.v1"}` {
			t.Errorf("%s: %d %s", name, response.Code, response.Body)
		}
	}
	if record := backend.records[id]; record.Lifecycle != tenant.Active {
		t.Fatalf("a refused request changed the tenant: %+v", record)
	}
}

// POST …/key-destroyed records Sync Control's confirmation and answers 202
// with the tenant, whose erase.keyDestroyedAt appears only once the saga
// reached key_destroyed.
func TestAdminKeyDestroyedConfirmsTheErase(t *testing.T) {
	backend, h, id := eraseFixture(t, nil)
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/erase", eraseRequestBody); response.Code != http.StatusAccepted {
		t.Fatalf("erase = %d %s", response.Code, response.Body)
	}
	// Before provider_drained the erase still needs the key: refused.
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/key-destroyed", keyDestroyedBody); response.Code != http.StatusConflict ||
		response.Body.String() != `{"code":"tenant_not_erasing","kind":"node-admin.problem.v1"}` {
		t.Fatalf("key-destroyed while requested = %d %s", response.Code, response.Body)
	}
	drained := backend.erasures[id]
	drained.Phase = nodepostgres.TenantEraseProviderDrained
	backend.erasures[id] = drained
	response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/key-destroyed", keyDestroyedBody)
	if response.Code != http.StatusAccepted || strings.Contains(response.Body.String(), "keyDestroyedAt") {
		t.Fatalf("key-destroyed = %d %s; want 202 without keyDestroyedAt", response.Code, response.Body)
	}
	if erasure := backend.erasures[id]; erasure.KeyDestroyConfirmedAt == nil {
		t.Fatal("the confirmation was not recorded")
	}
	destroyed := time.Date(2026, 10, 28, 9, 30, 0, 0, time.UTC)
	erasure := backend.erasures[id]
	erasure.Phase, erasure.KeyDestroyedAt = nodepostgres.TenantEraseKeyDestroyed, &destroyed
	backend.erasures[id] = erasure
	response = serve(h, http.MethodGet, "/admin/v1/tenants/"+id.String(), "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"keyDestroyedAt":"2026-10-28T09:30:00Z","phase":"key_destroyed"`) {
		t.Fatalf("GET at key_destroyed = %d %s", response.Code, response.Body)
	}
}

// A purged tenant's row is gone: GET answers its receipt as lifecycle
// "erased", and a repeated erase request answers the same.
func TestAdminReadsAPurgedTenantAsErased(t *testing.T) {
	backend, h, id := eraseFixture(t, nil)
	destroyed := time.Date(2026, 10, 28, 9, 30, 0, 0, time.UTC)
	purged := destroyed.Add(time.Minute)
	backend.erasures = map[tenant.ID]nodepostgres.TenantErasure{id: {
		Tenant: id, Phase: nodepostgres.TenantErasePurged, RequestedAt: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC),
		KeyDestroyedAt: &destroyed, PurgedAt: &purged, Report: nodepostgres.EraseReport{SnoozesReturned: 1, SendsSaved: 1, CalendarRevoked: 1},
	}}
	delete(backend.records, id)
	want := `{"erase":{"keyDestroyedAt":"2026-10-28T09:30:00Z","phase":"purged","purgedAt":"2026-10-28T09:31:00Z","report":{"calendarFailed":0,"calendarRevoked":1,"sendsFailed":0,"sendsSaved":1,"snoozesFailed":0,"snoozesReturned":1},"requestedAt":"2026-10-27T12:00:00Z"},"genesisComplete":false,"id":"` + id.String() + `","kind":"node-admin.tenant.v1","lifecycle":"erased"}`
	if response := serve(h, http.MethodGet, "/admin/v1/tenants/"+id.String(), ""); response.Code != http.StatusOK || response.Body.String() != want {
		t.Fatalf("GET purged = %d %s\nwant %s", response.Code, response.Body, want)
	}
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/erase", eraseRequestBody); response.Code != http.StatusAccepted || response.Body.String() != want {
		t.Fatalf("erase of a purged tenant = %d %s", response.Code, response.Body)
	}
}
