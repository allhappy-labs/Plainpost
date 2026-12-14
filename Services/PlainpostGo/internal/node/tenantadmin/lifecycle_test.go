package tenantadmin

import (
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

func lifecycleBody(pausesAt, erasesAt string) string {
	members := []string{}
	if erasesAt != "" {
		members = append(members, `"erasesAt":"`+erasesAt+`"`)
	}
	members = append(members, `"kind":"node-admin.lifecycle-request.v1"`)
	if pausesAt != "" {
		members = append(members, `"pausesAt":"`+pausesAt+`"`)
	}
	return "{" + strings.Join(members, ",") + "}"
}

func countForgets(forgets []string) int {
	count := 0
	for _, value := range forgets {
		if value == "forget" {
			count++
		}
	}
	return count
}

// The transition table: pause, suspend and resume from every lifecycle, each
// replacing both dates with the request's; erasing refuses all three.
func TestLifecycleTransitions(t *testing.T) {
	routes := map[string]tenant.Lifecycle{"pause": tenant.Paused, "suspend": tenant.Suspended, "resume": tenant.Active}
	oldPause := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	oldErase := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, from := range []tenant.Lifecycle{tenant.Active, tenant.Paused, tenant.Suspended} {
		for route, want := range routes {
			t.Run(string(from)+"/"+route, func(t *testing.T) {
				id := tenant.NewID()
				backend := &fakeBackend{active: true, records: map[tenant.ID]tenant.Record{id: {ID: id, Origin: testOrigin, Lifecycle: from, CreatedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), PausesAt: &oldPause, ErasesAt: &oldErase}}}
				var forgets []string
				h := newFakeHandler(t, backend, nil, &forgets)
				response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/"+route, lifecycleBody("", "2026-11-30T00:00:00Z"))
				if response.Code != http.StatusOK {
					t.Fatalf("POST %s from %s = %d %s", route, from, response.Code, response.Body)
				}
				assertCanonicalJSON(t, response.Body.Bytes())
				// genesisComplete says whether genesis ran, whatever the lifecycle.
				want := `{"createdAt":"2026-10-01T00:00:00Z","erasesAt":"2026-11-30T00:00:00Z","genesisComplete":true,"id":"` + id.String() + `","kind":"node-admin.tenant.v1","lifecycle":"` + string(want) + `","origin":"` + testOrigin + `"}`
				if response.Body.String() != want {
					t.Fatalf("POST %s from %s body = %s\nwant %s", route, from, response.Body, want)
				}
				record := backend.records[id]
				if record.PausesAt != nil || record.ErasesAt == nil || !record.ErasesAt.Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)) {
					t.Fatalf("schedule = %v, %v; want the request's (pause cleared)", record.PausesAt, record.ErasesAt)
				}
				if got := countForgets(forgets); got != 1 {
					t.Fatalf("Forget called %d times, want 1", got)
				}
			})
		}
	}
	for route := range routes {
		t.Run("erasing/"+route, func(t *testing.T) {
			id := tenant.NewID()
			backend := &fakeBackend{records: map[tenant.ID]tenant.Record{id: {ID: id, Origin: testOrigin, Lifecycle: tenant.Erasing}}}
			var forgets []string
			h := newFakeHandler(t, backend, nil, &forgets)
			response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/"+route, lifecycleBody("2026-11-01T00:00:00Z", ""))
			if response.Code != http.StatusConflict || response.Body.String() != `{"code":"tenant_erasing","kind":"node-admin.problem.v1"}` {
				t.Fatalf("POST %s of an erasing tenant = %d %s", route, response.Code, response.Body)
			}
			if backend.records[id].Lifecycle != tenant.Erasing || backend.records[id].PausesAt != nil {
				t.Fatalf("erasing tenant changed: %+v", backend.records[id])
			}
		})
	}
}

// Both dates come from the request; absent clears them.
func TestLifecycleSetsAndClearsBothDates(t *testing.T) {
	id := tenant.NewID()
	backend := &fakeBackend{active: true, records: map[tenant.ID]tenant.Record{id: {ID: id, Origin: testOrigin, Lifecycle: tenant.Active, CreatedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}}}
	h := newFakeHandler(t, backend, nil, nil)
	response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/pause", lifecycleBody("2026-11-01T00:00:00Z", "2026-11-30T00:00:00Z"))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"erasesAt":"2026-11-30T00:00:00Z"`) || !strings.Contains(response.Body.String(), `"pausesAt":"2026-11-01T00:00:00Z"`) {
		t.Fatalf("pause with dates = %d %s", response.Code, response.Body)
	}
	response = serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/resume", lifecycleBody("", ""))
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), "At\":\"2026-11") {
		t.Fatalf("resume without dates = %d %s", response.Code, response.Body)
	}
	if record := backend.records[id]; record.PausesAt != nil || record.ErasesAt != nil || record.Lifecycle != tenant.Active {
		t.Fatalf("after resume = %+v", record)
	}
}

func TestLifecycleRefusesBadRequestsAndUnknownTenants(t *testing.T) {
	id := tenant.NewID()
	installation := tenant.NewID()
	backend := &fakeBackend{records: map[tenant.ID]tenant.Record{
		id:           {ID: id, Origin: testOrigin, Lifecycle: tenant.Active},
		installation: {ID: installation, Lifecycle: tenant.Active, Installation: true},
	}}
	h := newFakeHandler(t, backend, nil, nil)
	path := "/admin/v1/tenants/" + id.String() + "/pause"
	for _, body := range []string{
		"",
		"{}",
		`{"kind":"node-admin.tenant-create.v1"}`,
		`{"kind":"node-admin.lifecycle-request.v1","pausesAt":"2026-11-01T00:00:00.000Z"}`,
		`{"kind":"node-admin.lifecycle-request.v1","pausesAt":"2026-11-01T01:00:00+01:00"}`,
		`{"kind":"node-admin.lifecycle-request.v1","pausesAt":null}`,
		`{"kind":"node-admin.lifecycle-request.v1","pausesAt":"2026-11-31T00:00:00Z"}`,
		`{"kind":"node-admin.lifecycle-request.v1","reason":"x"}`,
		`{"kind":"node-admin.lifecycle-request.v1"}{}`,
		// Names match exactly, once each (encoding/json would match KIND and take the last kind).
		`{"KIND":"node-admin.lifecycle-request.v1"}`,
		`{"kind":"node-admin.lifecycle-request.v1","PausesAt":"2026-11-01T00:00:00Z"}`,
		`{"kind":"node-admin.lifecycle-request.v1","kind":"node-admin.lifecycle-request.v1"}`,
		`{"kind":"node-admin.lifecycle-request.v1","pausesAt":"2026-11-01T00:00:00Z","pausesAt":"2026-11-02T00:00:00Z"}`,
		`[]`,
	} {
		if response := serve(h, http.MethodPost, path, body); response.Code != http.StatusBadRequest || response.Body.String() != `{"code":"invalid_request","kind":"node-admin.problem.v1"}` {
			t.Errorf("POST %q = %d %s", body, response.Code, response.Body)
		}
	}
	if calls := backend.callList(); len(calls) != 0 {
		t.Fatalf("a bad request reached the store: %v", calls)
	}
	for _, target := range []string{
		"/admin/v1/tenants/" + tenant.NewID().String() + "/pause",
		"/admin/v1/tenants/" + installation.String() + "/suspend",
		"/admin/v1/tenants/not-an-id/pause",
		"/admin/v1/tenants/" + id.String() + "/backup",
		"/admin/v1/tenants/" + id.String() + "/pause/x",
	} {
		if response := serve(h, http.MethodPost, target, lifecycleBody("", "")); response.Code != http.StatusNotFound || response.Body.String() != `{"code":"not_found","kind":"node-admin.problem.v1"}` {
			t.Errorf("POST %s = %d %s", target, response.Code, response.Body)
		}
	}
	if response := serve(h, http.MethodGet, path, ""); response.Code != http.StatusNotFound {
		t.Errorf("GET %s = %d", path, response.Code)
	}
}

// Task 6 review: the admin API answers 503 until the process's startup
// checks passed, and then serves.
func TestAdminAnswersUnavailableUntilStartupChecksPass(t *testing.T) {
	var ready atomic.Bool
	inner := &countingHandler{next: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })}
	h := UntilReady(ready.Load, inner)
	for _, request := range [][2]string{{http.MethodPost, "/admin/v1/tenants"}, {http.MethodGet, "/admin/v1/tenants/" + tenant.NewID().String()}} {
		response := serve(h, request[0], request[1], createBody(testOrigin))
		if response.Code != http.StatusServiceUnavailable || response.Body.String() != `{"code":"unavailable","kind":"node-admin.problem.v1"}` {
			t.Fatalf("%s %s before checks = %d %s", request[0], request[1], response.Code, response.Body)
		}
	}
	if inner.count() != 0 {
		t.Fatalf("%d requests reached the admin API before the startup checks", inner.count())
	}
	ready.Store(true)
	if response := serve(h, http.MethodGet, "/admin/v1/tenants/x", ""); response.Code != http.StatusTeapot || inner.count() != 1 {
		t.Fatalf("after checks = %d, reached %d", response.Code, inner.count())
	}
	if response := serve(UntilReady(nil, inner), http.MethodGet, "/", ""); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil readiness = %d, want 503", response.Code)
	}
}

// Task 6 review: a tenant without installation state (mid-create, or after a
// rollback whose Destroy failed) or one neither active nor paused reads as
// genesisComplete false, never 503.
func TestAdminReadTreatsMissingInstallationAsIncomplete(t *testing.T) {
	missing := errors.Join(secrets.ErrInstallationMissing)
	for _, lifecycle := range []tenant.Lifecycle{tenant.Active, tenant.Paused} {
		id := tenant.NewID()
		backend := &fakeBackend{loadErr: missing, records: map[tenant.ID]tenant.Record{id: {ID: id, Origin: testOrigin, Lifecycle: lifecycle}}}
		h := newFakeHandler(t, backend, nil, nil)
		response := serve(h, http.MethodGet, "/admin/v1/tenants/"+id.String(), "")
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"genesisComplete":false`) {
			t.Fatalf("GET %s without installation state = %d %s", lifecycle, response.Code, response.Body)
		}
	}
	if !errors.Is(secrets.ErrInstallationMissing, secrets.ErrUnavailable) {
		t.Fatal("ErrInstallationMissing must stay an ErrUnavailable for existing callers")
	}
	// genesisComplete ignores the lifecycle: every tenant's state is read.
	for _, lifecycle := range []tenant.Lifecycle{tenant.Active, tenant.Paused, tenant.Suspended, tenant.Erasing} {
		for _, test := range []struct {
			name    string
			loadErr error
			status  int
			body    string
		}{
			{"readable", nil, http.StatusOK, `"genesisComplete":true`},
			{"missing", secrets.ErrInstallationMissing, http.StatusOK, `"genesisComplete":false`},
			{"destroyed", tenantkeys.ErrDestroyed, http.StatusOK, `"genesisComplete":false`},
			{"database down", errors.New("database down"), http.StatusServiceUnavailable, `{"code":"unavailable","kind":"node-admin.problem.v1"}`},
		} {
			id := tenant.NewID()
			backend := &fakeBackend{active: true, loadErr: test.loadErr, records: map[tenant.ID]tenant.Record{id: {ID: id, Origin: testOrigin, Lifecycle: lifecycle}}}
			h := newFakeHandler(t, backend, nil, nil)
			response := serve(h, http.MethodGet, "/admin/v1/tenants/"+id.String(), "")
			if response.Code != test.status || !strings.Contains(response.Body.String(), test.body) {
				t.Fatalf("GET %s, %s = %d %s; want %d %s", lifecycle, test.name, response.Code, response.Body, test.status, test.body)
			}
		}
	}
}

// A write that fails after the lifecycle changes nothing: the store does both
// in one transaction, and the answer is 503.
func TestLifecycleFailingPartwayChangesNothing(t *testing.T) {
	id := tenant.NewID()
	backend := &fakeBackend{scheduleErr: errors.New("connection lost"), records: map[tenant.ID]tenant.Record{id: {ID: id, Origin: testOrigin, Lifecycle: tenant.Active}}}
	var forgets []string
	h := newFakeHandler(t, backend, nil, &forgets)
	response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/pause", lifecycleBody("", "2026-11-30T00:00:00Z"))
	if response.Code != http.StatusServiceUnavailable || response.Body.String() != `{"code":"unavailable","kind":"node-admin.problem.v1"}` {
		t.Fatalf("failing write = %d %s", response.Code, response.Body)
	}
	if record := backend.records[id]; record.Lifecycle != tenant.Active || record.ErasesAt != nil {
		t.Fatalf("a failed write changed the tenant: %+v", record)
	}
	if got := strings.Join(backend.callList(), ","); got != "lifecycle-and-schedule:paused" {
		t.Fatalf("calls = %s; want one combined write", got)
	}
}

// A lapse's request never moves a tenant off suspended; an operator's still does.
func TestLifecycleUnlessSuspended(t *testing.T) {
	id := tenant.NewID()
	erases := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	backend := &fakeBackend{active: true, records: map[tenant.ID]tenant.Record{id: {ID: id, Origin: testOrigin, Lifecycle: tenant.Suspended, CreatedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), ErasesAt: &erases}}}
	h := newFakeHandler(t, backend, nil, nil)
	body := `{"kind":"node-admin.lifecycle-request.v1","unlessSuspended":"true"}`
	for _, route := range []string{"pause", "resume"} {
		response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/"+route, body)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"lifecycle":"suspended"`) {
			t.Fatalf("%s = %d %s", route, response.Code, response.Body)
		}
	}
	if got := backend.records[id]; got.Lifecycle != tenant.Suspended || got.ErasesAt == nil {
		t.Fatalf("record = %+v", got)
	}
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/pause", `{"kind":"node-admin.lifecycle-request.v1","unlessSuspended":"false"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("bad value = %d", response.Code)
	}
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/resume", lifecycleBody("", "")); response.Code != http.StatusOK || backend.records[id].Lifecycle != tenant.Active {
		t.Fatalf("operator resume = %d %s", response.Code, response.Body)
	}
}
