package tenantadmin

import (
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

func lookupPath(origin string) string {
	return "/admin/v1/tenants?origin=" + url.QueryEscape(origin)
}

// I2: GET /admin/v1/tenants?origin= answers the tenant the origin holds,
// exactly as GET /admin/v1/tenants/{id} does, erasing ones included.
func TestAdminFindsATenantByOrigin(t *testing.T) {
	id, other := tenant.NewID(), tenant.NewID()
	const otherOrigin = "https://qrstuvwxyzabcdef.eu.sync.plainpost.dev:443"
	backend := &fakeBackend{active: true, records: map[tenant.ID]tenant.Record{
		id:    {ID: id, Origin: testOrigin, Lifecycle: tenant.Active, CreatedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)},
		other: {ID: other, Origin: otherOrigin, Lifecycle: tenant.Suspended, CreatedAt: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)},
	}}
	var forgets []string
	h := newFakeHandler(t, backend, nil, &forgets)
	byID := serve(h, http.MethodGet, "/admin/v1/tenants/"+id.String(), "")
	if byID.Code != http.StatusOK {
		t.Fatalf("GET by ID = %d %s", byID.Code, byID.Body)
	}
	forgets = nil
	for _, path := range []string{lookupPath(testOrigin), "/admin/v1/tenants?origin=" + testOrigin} {
		response := serve(h, http.MethodGet, path, "")
		if response.Code != http.StatusOK || response.Body.String() != byID.Body.String() {
			t.Fatalf("GET %s = %d %s\nwant %s", path, response.Code, response.Body, byID.Body)
		}
	}
	if len(forgets) == 0 || forgets[0] != "forget-host:"+testOrigin {
		t.Fatalf("directory calls %v; want the origin's cached entry dropped first", forgets)
	}
	if response := serve(h, http.MethodGet, lookupPath(otherOrigin), ""); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"id":"`+other.String()+`"`) || !strings.Contains(response.Body.String(), `"lifecycle":"suspended"`) {
		t.Fatalf("GET other = %d %s", response.Code, response.Body)
	}
	// An erasing tenant (a create's rollback, say) answers with its erase:
	// Sync Control reads the ID and the phase from it.
	if _, err := backend.RequestTenantErase(t.Context(), id, time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	response := serve(h, http.MethodGet, lookupPath(testOrigin), "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"lifecycle":"erasing"`) || !strings.Contains(response.Body.String(), `"phase":"requested"`) || !strings.Contains(response.Body.String(), `"id":"`+id.String()+`"`) {
		t.Fatalf("GET erasing by origin = %d %s", response.Code, response.Body)
	}
	assertCanonicalJSON(t, response.Body.Bytes())
}

// An origin the directory does not hold (never created, or purged) is 404.
func TestAdminOriginLookupNotFound(t *testing.T) {
	id := tenant.NewID()
	backend := &fakeBackend{active: true, records: map[tenant.ID]tenant.Record{}}
	backend.erasures = map[tenant.ID]nodepostgres.TenantErasure{id: {Tenant: id, Phase: nodepostgres.TenantErasePurged, RequestedAt: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)}}
	h := newFakeHandler(t, backend, nil, nil)
	if response := serve(h, http.MethodGet, lookupPath(testOrigin), ""); response.Code != http.StatusNotFound || response.Body.String() != `{"code":"not_found","kind":"node-admin.problem.v1"}` {
		t.Fatalf("GET unknown origin = %d %s", response.Code, response.Body)
	}
}

// The origin is checked exactly as a create checks it, and the query holds
// exactly one origin parameter and nothing else.
func TestAdminOriginLookupRefusesBadQueries(t *testing.T) {
	backend := &fakeBackend{active: true, records: map[tenant.ID]tenant.Record{}}
	h := newFakeHandler(t, backend, nil, nil)
	for name, query := range map[string]string{
		"no query":         "",
		"empty query":      "?",
		"empty origin":     "?origin=",
		"uppercase origin": "?origin=" + url.QueryEscape("https://ABCDEFGHIJKLMNOP.eu.sync.plainpost.dev:443"),
		"no port":          "?origin=" + url.QueryEscape("https://abcdefghijklmnop.eu.sync.plainpost.dev"),
		"path":             "?origin=" + url.QueryEscape(testOrigin+"/"),
		"http":             "?origin=" + url.QueryEscape("http://abcdefghijklmnop.eu.sync.plainpost.dev:443"),
		"ip literal":       "?origin=" + url.QueryEscape("https://10.0.0.1:443"),
		"reserved suffix":  "?origin=" + url.QueryEscape("https://node.local:443"),
		"bare host":        "?origin=abcdefghijklmnop.eu.sync.plainpost.dev",
		"two origins":      "?origin=" + url.QueryEscape(testOrigin) + "&origin=" + url.QueryEscape(testOrigin),
		"extra parameter":  "?origin=" + url.QueryEscape(testOrigin) + "&lifecycle=active",
		"extra flag":       "?origin=" + url.QueryEscape(testOrigin) + "&x",
		"other parameter":  "?host=" + url.QueryEscape(testOrigin),
		"mixed-case name":  "?Origin=" + url.QueryEscape(testOrigin),
		"semicolon":        "?origin=" + url.QueryEscape(testOrigin) + ";x=1",
		"bad escape":       "?origin=%zz",
	} {
		response := serve(h, http.MethodGet, "/admin/v1/tenants"+query, "")
		if response.Code != http.StatusBadRequest || response.Body.String() != `{"code":"invalid_request","kind":"node-admin.problem.v1"}` {
			t.Errorf("%s: GET %q = %d %s", name, query, response.Code, response.Body)
		}
	}
	if calls := backend.callList(); len(calls) != 0 {
		t.Fatalf("a bad lookup reached the store: %v", calls)
	}
}

// The lookup answers 503 until the startup checks pass, like every route.
func TestAdminOriginLookupWaitsForStartupChecks(t *testing.T) {
	var ready atomic.Bool
	id := tenant.NewID()
	backend := &fakeBackend{active: true, records: map[tenant.ID]tenant.Record{id: {ID: id, Origin: testOrigin, Lifecycle: tenant.Active}}}
	h := UntilReady(ready.Load, newFakeHandler(t, backend, nil, nil))
	if response := serve(h, http.MethodGet, lookupPath(testOrigin), ""); response.Code != http.StatusServiceUnavailable || response.Body.String() != `{"code":"unavailable","kind":"node-admin.problem.v1"}` {
		t.Fatalf("lookup before the checks = %d %s", response.Code, response.Body)
	}
	ready.Store(true)
	if response := serve(h, http.MethodGet, lookupPath(testOrigin), ""); response.Code != http.StatusOK {
		t.Fatalf("lookup after the checks = %d %s", response.Code, response.Body)
	}
}

// M7: a purged tenant answers every per-tenant route as GET reads it: its
// erase is terminal, so pause, resume, suspend and export are 409
// tenant_erasing, not 404.
func TestAdminPurgedTenantRefusesLifecycleAndExport(t *testing.T) {
	backend, h, id := eraseFixture(t, nil)
	destroyed := time.Date(2026, 10, 28, 9, 30, 0, 0, time.UTC)
	backend.erasures = map[tenant.ID]nodepostgres.TenantErasure{id: {
		Tenant: id, Phase: nodepostgres.TenantErasePurged, RequestedAt: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC),
		KeyDestroyedAt: &destroyed, PurgedAt: &destroyed,
	}}
	delete(backend.records, id)
	h.archiver = &fakeArchiver{}
	if response := serve(h, http.MethodGet, "/admin/v1/tenants/"+id.String(), ""); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"lifecycle":"erased"`) {
		t.Fatalf("GET purged = %d %s", response.Code, response.Body)
	}
	for _, route := range []string{"pause", "resume", "suspend"} {
		if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/"+route, lifecycleBody("", "")); response.Code != http.StatusConflict || response.Body.String() != `{"code":"tenant_erasing","kind":"node-admin.problem.v1"}` {
			t.Errorf("%s of a purged tenant = %d %s", route, response.Code, response.Body)
		}
	}
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/export", ""); response.Code != http.StatusConflict || response.Body.String() != `{"code":"tenant_erasing","kind":"node-admin.problem.v1"}` {
		t.Errorf("export of a purged tenant = %d %s", response.Code, response.Body)
	}
	// A tenant with neither row nor receipt stays 404.
	unknown := tenant.NewID().String()
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+unknown+"/pause", lifecycleBody("", "")); response.Code != http.StatusNotFound {
		t.Errorf("pause of an unknown tenant = %d %s", response.Code, response.Body)
	}
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+unknown+"/export", ""); response.Code != http.StatusNotFound {
		t.Errorf("export of an unknown tenant = %d %s", response.Code, response.Body)
	}
}
