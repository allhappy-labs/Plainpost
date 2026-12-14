package tenantadmin

import (
	"context"
	"errors"
	"net/http"
	"testing"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

type fakeLimitsStore struct {
	set map[tenant.ID]tenant.Limits
	err error
}

func (s *fakeLimitsStore) SetTenantLimits(_ context.Context, id tenant.ID, limits tenant.Limits) error {
	if s.err != nil {
		return s.err
	}
	if s.set == nil {
		s.set = map[tenant.ID]tenant.Limits{}
	}
	s.set[id] = limits
	return nil
}

func limitsHandler(t *testing.T, store *fakeLimitsStore) (*handler, tenant.ID) {
	t.Helper()
	h := newFakeHandler(t, &fakeBackend{}, nil, nil)
	h.limitsStore = store
	h.cellLimits = tenant.Limits{Mailboxes: 10, ScheduledSendsPerDay: 500, RecipientsPerMessage: 100}
	id, err := tenant.ParseID("6f1c2d3e-4a5b-4c6d-8e7f-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	return h, id
}

func TestAdminLimitsStoresTheTenantsOwnLimits(t *testing.T) {
	store := &fakeLimitsStore{}
	h, id := limitsHandler(t, store)
	path := "/admin/v1/tenants/" + id.String() + "/limits"
	response := serve(h, http.MethodPut, path, `{"kind":"node-admin.tenant-limits.v1","limits":{"dailyDownloadMB":500,"mailboxes":3,"recipientsPerMessage":50,"scheduledSendsPerDay":100}}`)
	if response.Code != http.StatusNoContent {
		t.Fatalf("put = %d %s", response.Code, response.Body)
	}
	// The cell sets no download budget, so the tenant's own is its only one.
	if want := (tenant.Limits{Mailboxes: 3, ScheduledSendsPerDay: 100, RecipientsPerMessage: 50, DailyDownloadMB: 500}); store.set[id] != want {
		t.Fatalf("stored %+v, want %+v", store.set[id], want)
	}
	// Absent members are the cell's; an empty object clears.
	if response := serve(h, http.MethodPut, path, `{"kind":"node-admin.tenant-limits.v1","limits":{"mailboxes":10}}`); response.Code != http.StatusNoContent || store.set[id] != (tenant.Limits{Mailboxes: 10}) {
		t.Fatalf("partial put = %d %+v", response.Code, store.set[id])
	}
	if response := serve(h, http.MethodPut, path, `{"kind":"node-admin.tenant-limits.v1","limits":{}}`); response.Code != http.StatusNoContent || store.set[id] != (tenant.Limits{}) {
		t.Fatalf("clearing put = %d %+v", response.Code, store.set[id])
	}
}

func TestAdminLimitsRefusesAboveTheCellAndMalformedDocuments(t *testing.T) {
	store := &fakeLimitsStore{}
	h, id := limitsHandler(t, store)
	path := "/admin/v1/tenants/" + id.String() + "/limits"
	if response := serve(h, http.MethodPut, path, `{"kind":"node-admin.tenant-limits.v1","limits":{"mailboxes":11}}`); response.Code != http.StatusConflict || !problemIs(response.Body.String(), codeLimitsAboveCell) {
		t.Fatalf("above the cell = %d %s", response.Code, response.Body)
	}
	for _, body := range []string{
		`{"kind":"node-admin.tenant-limits.v1"}`,
		`{"kind":"node-admin.tenant-limits.v2","limits":{}}`,
		`{"kind":"node-admin.tenant-limits.v1","limits":{"mailboxes":0}}`,
		`{"kind":"node-admin.tenant-limits.v1","limits":{"mailboxes":-1}}`,
		`{"kind":"node-admin.tenant-limits.v1","limits":{"mailboxes":2.5}}`,
		`{"kind":"node-admin.tenant-limits.v1","limits":{"mailboxes":null}}`,
		`{"kind":"node-admin.tenant-limits.v1","limits":{"members":2}}`,
		`{"kind":"node-admin.tenant-limits.v1","limits":{"dailyDownloadMB":99}}`,
		`{"kind":"node-admin.tenant-limits.v1","limits":{"recipientsPerMessage":257}}`,
		`{"kind":"node-admin.tenant-limits.v1","limits":{"mailboxes":1,"mailboxes":2}}`,
		`{"kind":"node-admin.tenant-limits.v1","limits":[],"x":1}`,
	} {
		if response := serve(h, http.MethodPut, path, body); response.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d %s", body, response.Code, response.Body)
		}
	}
	if len(store.set) != 0 {
		t.Fatalf("a refused document was stored: %+v", store.set)
	}
	if response := serve(h, http.MethodPost, path, `{"kind":"node-admin.tenant-limits.v1","limits":{}}`); response.Code != http.StatusNotFound {
		t.Fatalf("POST = %d", response.Code)
	}
}

func TestAdminLimitsMapsTheStoresRefusals(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{nodepostgres.ErrTenantErasing, http.StatusConflict, codeTenantErasing},
		{nodepostgres.ErrTenantNotFound, http.StatusNotFound, codeNotFound},
		{errors.New("database down"), http.StatusServiceUnavailable, codeUnavailable},
	} {
		h, id := limitsHandler(t, &fakeLimitsStore{err: tc.err})
		response := serve(h, http.MethodPut, "/admin/v1/tenants/"+id.String()+"/limits", `{"kind":"node-admin.tenant-limits.v1","limits":{"mailboxes":1}}`)
		if response.Code != tc.status || !problemIs(response.Body.String(), tc.code) {
			t.Fatalf("%v = %d %s, want %d %s", tc.err, response.Code, response.Body, tc.status, tc.code)
		}
	}
}

func problemIs(body, code string) bool {
	return body == `{"code":"`+code+`","kind":"node-admin.problem.v1"}`
}
