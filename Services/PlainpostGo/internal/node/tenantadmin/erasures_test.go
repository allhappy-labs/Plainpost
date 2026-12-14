package tenantadmin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

const problemInvalidRequest = `{"code":"invalid_request","kind":"node-admin.problem.v1"}`

func TestErasuresQueryIsExactlyOnePhase(t *testing.T) {
	backend := &fakeBackend{active: true}
	h := newFakeHandler(t, backend, nil, nil)
	for name, query := range map[string]string{
		"no query":       "",
		"empty query":    "?",
		"empty phase":    "?phase=",
		"unknown phase":  "?phase=x",
		"two phases":     "?phase=provider_drained&phase=purged",
		"other":          "?other=1",
		"extra":          "?phase=purged&other=1",
		"mixed-case":     "?Phase=purged",
		"upper value":    "?phase=PURGED",
		"semicolon":      "?phase=purged;x=1",
		"bad escape":     "?phase=%zz",
		"phase and flag": "?phase=purged&x",
	} {
		if response := serve(h, http.MethodGet, erasuresPath+query, ""); response.Code != http.StatusBadRequest || response.Body.String() != problemInvalidRequest {
			t.Errorf("%s: GET %q = %d %s", name, query, response.Code, response.Body)
		}
	}
	if calls := backend.callList(); len(calls) != 0 {
		t.Fatalf("a bad query reached the store: %v", calls)
	}
}

func TestErasuresWireIsCanonical(t *testing.T) {
	first, second, third := tenant.NewID(), tenant.NewID(), tenant.NewID()
	backend := &fakeBackend{active: true, erasures: map[tenant.ID]nodepostgres.TenantErasure{
		second: {Tenant: second, Phase: nodepostgres.TenantEraseProviderDrained, RequestedAt: time.Date(2026, 10, 27, 13, 0, 0, 500, time.UTC)},
		first:  {Tenant: first, Phase: nodepostgres.TenantEraseProviderDrained, RequestedAt: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)},
		third:  {Tenant: third, Phase: nodepostgres.TenantEraseRequested, RequestedAt: time.Date(2026, 10, 27, 11, 0, 0, 0, time.UTC)},
	}}
	h := newFakeHandler(t, backend, nil, nil)
	response := serve(h, http.MethodGet, erasuresPath+"?phase=provider_drained", "")
	want := `{"erasures":[{"id":"` + first.String() + `","phase":"provider_drained","requestedAt":"2026-10-27T12:00:00Z"},{"id":"` + second.String() + `","phase":"provider_drained","requestedAt":"2026-10-27T13:00:00Z"}],"kind":"node-admin.erasures.v1"}`
	if response.Code != http.StatusOK || response.Body.String() != want {
		t.Fatalf("GET = %d %s\nwant %s", response.Code, response.Body, want)
	}
	if got := response.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q", got)
	}
	assertCanonicalJSON(t, response.Body.Bytes())
	empty := serve(h, http.MethodGet, erasuresPath+"?phase=purged", "")
	if empty.Code != http.StatusOK || empty.Body.String() != `{"erasures":[],"kind":"node-admin.erasures.v1"}` {
		t.Fatalf("GET empty = %d %s", empty.Code, empty.Body)
	}
	if post := serve(h, http.MethodPost, erasuresPath+"?phase=purged", ""); post.Code != http.StatusNotFound {
		t.Fatalf("POST = %d %s; want 404", post.Code, post.Body)
	}
}

func TestErasuresWaitForStartupChecks(t *testing.T) {
	h := UntilReady(func() bool { return false }, newFakeHandler(t, &fakeBackend{active: true}, nil, nil))
	if response := serve(h, http.MethodGet, erasuresPath+"?phase=purged", ""); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET before ready = %d %s", response.Code, response.Body)
	}
}

// requestErasure creates a tenant under host and requests its erase at at.
func (f *adminLive) requestErasure(t *testing.T, host string, at time.Time) tenant.ID {
	t.Helper()
	origin, err := tenant.CanonicalOrigin(host)
	if err != nil {
		t.Fatal(err)
	}
	record, err := f.runtime.CreateTenant(context.Background(), origin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.runtime.RequestTenantErase(context.Background(), record.ID, at); err != nil {
		t.Fatal(err)
	}
	return record.ID
}

type listedErasures struct {
	Erasures []struct {
		ID, Phase, RequestedAt string
	}
	Kind string
}

func (f *adminLive) listErasures(t *testing.T, h http.Handler, phase string) listedErasures {
	t.Helper()
	response := serve(h, http.MethodGet, erasuresPath+"?phase="+phase, "")
	if response.Code != http.StatusOK {
		t.Fatalf("GET phase=%s = %d %s", phase, response.Code, response.Body)
	}
	var listed listedErasures
	if err := decodeJSON(response.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	return listed
}

func TestLiveErasuresListsOnlyThePhaseAsked(t *testing.T) {
	f := newAdminLive(t)
	h := NewHandler(f.dependencies(f.keys))
	base := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	// Requested out of order: the list is oldest request first.
	later := f.requestErasure(t, "erasures-later.tail0000.ts.net", base.Add(2*time.Hour))
	earlier := f.requestErasure(t, "erasures-earlier.tail0000.ts.net", base.Add(time.Hour))
	waiting := f.requestErasure(t, "erasures-waiting.tail0000.ts.net", base)
	for _, id := range []tenant.ID{later, earlier} {
		// An external destroyer leaves a drained erase at provider_drained
		// until Sync Control confirms: the state the list exists for.
		if _, err := f.base.Exec(context.Background(), "UPDATE "+pgx.Identifier{f.schema, "node_tenant_erasures"}.Sanitize()+" SET phase = 'provider_drained' WHERE tenant_id = $1", id.String()); err != nil {
			t.Fatal(err)
		}
	}
	drained := f.listErasures(t, h, "provider_drained")
	if drained.Kind != kindErasures || len(drained.Erasures) != 2 || drained.Erasures[0].ID != earlier.String() || drained.Erasures[1].ID != later.String() {
		t.Fatalf("provider_drained = %+v; want [%s %s]", drained, earlier, later)
	}
	for _, entry := range drained.Erasures {
		if entry.Phase != "provider_drained" {
			t.Fatalf("entry %+v is not provider_drained", entry)
		}
	}
	if drained.Erasures[0].RequestedAt != "2026-10-27T13:00:00Z" {
		t.Fatalf("requestedAt = %s", drained.Erasures[0].RequestedAt)
	}
	if requested := f.listErasures(t, h, "requested"); len(requested.Erasures) != 1 || requested.Erasures[0].ID != waiting.String() {
		t.Fatalf("requested = %+v; want [%s]", requested, waiting)
	}
	if purged := f.listErasures(t, h, "purged"); len(purged.Erasures) != 0 {
		t.Fatalf("purged = %+v; want none", purged)
	}
}

// A purged tenant's row is gone, but its receipt lists under purged.
func TestLiveErasuresSurviveThePurge(t *testing.T) {
	f := newAdminLive(t)
	ctx := context.Background()
	deps := f.dependencies(f.keys)
	h := NewHandler(deps)
	if created := serve(h, http.MethodPost, "/admin/v1/tenants", createBody(testOrigin)); created.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", created.Code, created.Body)
	}
	id := f.createdTenantID(t)
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/erase", `{"kind":"node-admin.erase-request.v1"}`); response.Code != http.StatusAccepted {
		t.Fatalf("erase = %d %s", response.Code, response.Body)
	}
	claim, claimed, err := f.runtime.ClaimTenantErase(ctx, "admin-test", time.Minute)
	if err != nil || !claimed {
		t.Fatalf("claim = %t, %v", claimed, err)
	}
	for _, to := range []nodepostgres.TenantErasePhase{nodepostgres.TenantEraseWorkersStopped, nodepostgres.TenantEraseProviderDrained, nodepostgres.TenantEraseKeyDestroyed} {
		if err := f.runtime.AdvanceTenantErase(ctx, "admin-test", claim, to, claim.Report, time.Now()); err != nil {
			t.Fatalf("advance to %s: %v", to, err)
		}
		claim.Phase = to
	}
	if err := f.keys.Destroy(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.saga(t, f.keys, deps.Directory).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if rows := f.tenantRows(t); rows != 0 {
		t.Fatalf("node_tenants rows = %d, want 0", rows)
	}
	purged := f.listErasures(t, h, "purged")
	if len(purged.Erasures) != 1 || purged.Erasures[0].ID != id.String() || purged.Erasures[0].Phase != "purged" {
		t.Fatalf("purged = %+v; want the erased tenant", purged)
	}
}

// Without GrantRuntimeRole the runtime role cannot run the definer: it is
// revoked from PUBLIC.
func TestLiveErasuresRequireTheDefinerGrant(t *testing.T) {
	f := newAdminLive(t)
	ctx := context.Background()
	role := "plainpost_nogrant_" + strings.ReplaceAll(f.schema, "node_tenant_admin_", "")
	if _, err := f.base.Exec(ctx, "CREATE ROLE "+role+" NOLOGIN NOSUPERUSER NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.base.Exec(context.Background(), "DROP OWNED BY "+role)
		_, _ = f.base.Exec(context.Background(), "DROP ROLE IF EXISTS "+role)
	})
	if _, err := f.base.Exec(ctx, "GRANT USAGE ON SCHEMA "+pgx.Identifier{f.schema}.Sanitize()+" TO "+role); err != nil {
		t.Fatal(err)
	}
	var allowed bool
	if err := f.base.QueryRow(ctx, "SELECT has_function_privilege($1, $2::regprocedure, 'EXECUTE')", role, pgx.Identifier{f.schema}.Sanitize()+".plainpost_tenant_erasures_in_phase(text, int)").Scan(&allowed); err != nil || allowed {
		t.Fatalf("ungranted role may execute = %t, %v; want false", allowed, err)
	}
	tx, err := f.base.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+role); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, "SELECT * FROM "+pgx.Identifier{f.schema}.Sanitize()+".plainpost_tenant_erasures_in_phase('purged', 10)")
	var pgError *pgconn.PgError
	if !errorsAs(err, &pgError) || pgError.Code != "42501" {
		t.Fatalf("ungranted call = %v; want 42501", err)
	}
	// The granted runtime role may.
	if listed := f.listErasures(t, NewHandler(f.dependencies(f.keys)), "requested"); listed.Kind != kindErasures {
		t.Fatalf("granted listing = %+v", listed)
	}
}

func decodeJSON(body []byte, into any) error { return json.Unmarshal(body, into) }

func errorsAs(err error, target any) bool { return errors.As(err, target) }
