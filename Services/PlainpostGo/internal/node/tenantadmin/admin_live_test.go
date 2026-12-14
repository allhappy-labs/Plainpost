package tenantadmin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment/attachmenttest"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenanterase"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
)

const adminLiveRuntimePassword = "tenant-admin-runtime"

// adminLive is a multi-mode schema migrated by the superuser
// TEST_POSTGRES_URL and served by a LOGIN runtime role that owns nothing,
// the role the tenant admin listener runs as.
type adminLive struct {
	base    *pgxpool.Pool
	schema  string
	runtime *nodepostgres.Repository
	keys    tenantkeys.Provider
}

func newAdminLive(t *testing.T) *adminLive {
	t.Helper()
	baseURL := os.Getenv("TEST_POSTGRES_URL")
	if baseURL == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	base, err := pgxpool.New(ctx, baseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(base.Close)
	var superuser bool
	if err := base.QueryRow(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&superuser); err != nil || !superuser {
		t.Skip("the tenant admin live tests need a superuser TEST_POSTGRES_URL")
	}
	schema := fmt.Sprintf("node_tenant_admin_%d", time.Now().UnixNano())
	role := fmt.Sprintf("plainpost_rt_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	if _, err := base.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+adminLiveRuntimePassword+"' NOSUPERUSER NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.WithoutCancel(ctx)
		_, _ = base.Exec(cleanup, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		_, _ = base.Exec(cleanup, "DROP OWNED BY "+role)
		_, _ = base.Exec(cleanup, "DROP ROLE IF EXISTS "+role)
	})
	parsed, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	owner, err := nodepostgres.OpenTenancy(ctx, parsed.String(), tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	if err := owner.Migrate(ctx); err != nil {
		t.Fatalf("multi-mode Migrate: %v", err)
	}
	if err := owner.GrantRuntimeRole(ctx, role); err != nil {
		t.Fatalf("GrantRuntimeRole: %v", err)
	}
	parsed.User = url.UserPassword(role, adminLiveRuntimePassword)
	runtime, err := nodepostgres.OpenTenancy(ctx, parsed.String(), tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.Close)
	return &adminLive{base: base, schema: schema, runtime: runtime, keys: tenantkeystest.NewEphemeral()}
}

// dependencies are the handler's, as the multi process wires them: each
// tenant's secret store is sealed under its data key.
func (f *adminLive) dependencies(keys tenantkeys.Provider) Dependencies {
	return Dependencies{
		Repository: f.runtime,
		Directory:  f.runtime.TenantDirectory(time.Hour),
		Keys:       keys,
		SecretStore: func(ctx context.Context, id tenant.ID) (*secrets.PostgresSecretStore, error) {
			key, err := keys.DataKey(ctx, id)
			if err != nil {
				return nil, err
			}
			return f.runtime.NewSecretStore(tenant.WithID(ctx, id), tenantkeys.MasterKeySource(key), secrets.StoreOptions{})
		},
		Now: time.Now,
	}
}

func (f *adminLive) tenantRows(t *testing.T) int {
	t.Helper()
	var count int
	if err := f.base.QueryRow(context.Background(), "SELECT count(*) FROM "+pgx.Identifier{f.schema, "node_tenants"}.Sanitize()).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestLiveAdminCreateSameOriginIs409(t *testing.T) {
	f := newAdminLive(t)
	h := NewHandler(f.dependencies(f.keys))
	first := serve(h, http.MethodPost, "/admin/v1/tenants", createBody(testOrigin))
	if first.Code != http.StatusCreated {
		t.Fatalf("first create = %d %s", first.Code, first.Body)
	}
	second := serve(h, http.MethodPost, "/admin/v1/tenants", createBody(testOrigin))
	if second.Code != http.StatusConflict || second.Body.String() != `{"code":"tenant_exists","kind":"node-admin.problem.v1"}` {
		t.Fatalf("second create = %d %s", second.Code, second.Body)
	}
	if rows := f.tenantRows(t); rows != 1 {
		t.Fatalf("node_tenants rows = %d, want 1", rows)
	}
	// The first tenant reads back: lifecycle only, no genesis yet.
	var created struct {
		Tenant struct {
			ID              string `json:"id"`
			GenesisComplete bool   `json:"genesisComplete"`
		} `json:"tenant"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	read := serve(h, http.MethodGet, "/admin/v1/tenants/"+created.Tenant.ID, "")
	if read.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", read.Code, read.Body)
	}
	var tenantWire map[string]any
	if err := json.Unmarshal(read.Body.Bytes(), &tenantWire); err != nil {
		t.Fatal(err)
	}
	if tenantWire["lifecycle"] != "active" || tenantWire["genesisComplete"] != false || tenantWire["origin"] != testOrigin || tenantWire["id"] != created.Tenant.ID {
		t.Fatalf("GET body = %s", read.Body)
	}
}

// failingKeys fails Create, or the data key every secret store needs, and
// records the tenants it created and destroyed keys for.
type failingKeys struct {
	tenantkeys.Provider
	createErr, dataKeyErr error
	created, destroyed    []tenant.ID
}

func (k *failingKeys) Create(ctx context.Context, id tenant.ID) error {
	if k.createErr != nil {
		return k.createErr
	}
	k.created = append(k.created, id)
	return k.Provider.Create(ctx, id)
}

func (k *failingKeys) Destroy(ctx context.Context, id tenant.ID) error {
	k.destroyed = append(k.destroyed, id)
	return k.Provider.Destroy(ctx, id)
}

func (k *failingKeys) DataKey(ctx context.Context, id tenant.ID) (tenantkeys.DataKey, error) {
	if k.dataKeyErr != nil {
		return tenantkeys.DataKey{}, k.dataKeyErr
	}
	return k.Provider.DataKey(ctx, id)
}

// saga is an erase saga over the fixture with keys as the Node's destroyer.
func (f *adminLive) saga(t *testing.T, keys tenantkeys.Provider, directory *nodepostgres.TenantDirectory) *tenanterase.Saga {
	t.Helper()
	root := attachmenttest.Root(t)
	return &tenanterase.Saga{
		Repository: f.runtime, Keys: keys, Destroyer: tenanterase.NodeKeyDestroyer(keys), Holder: "admin-test",
		SecretStore: f.dependencies(keys).SecretStore, Directory: directory,
		Blobs: func(_ context.Context, id tenant.ID) (attachment.BlobStore, error) {
			return attachment.NewFilesystemBlobStore(root, attachment.TenantNamespace(id))
		},
	}
}

// createdTenantID is the one tenant row's ID, read as the owner.
func (f *adminLive) createdTenantID(t *testing.T) tenant.ID {
	t.Helper()
	var value string
	if err := f.base.QueryRow(context.Background(), "SELECT tenant_id::text FROM "+pgx.Identifier{f.schema, "node_tenants"}.Sanitize()).Scan(&value); err != nil {
		t.Fatal(err)
	}
	id, err := tenant.ParseID(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// A create whose key fails rolls back through the erase saga: the tenant is
// erasing with a receipt at once, and the saga purges it, which frees the
// origin.
func TestLiveAdminCreateRollsBackWhenKeysFail(t *testing.T) {
	f := newAdminLive(t)
	keys := &failingKeys{Provider: f.keys, createErr: tenantkeys.ErrUnavailable}
	deps := f.dependencies(keys)
	// A miss for the origin is cached before the create.
	if _, found, err := deps.Directory.ByHost(context.Background(), testOrigin); err != nil || found {
		t.Fatalf("ByHost before create = %t, %v", found, err)
	}
	response := serve(NewHandler(deps), http.MethodPost, "/admin/v1/tenants", createBody(testOrigin))
	if response.Code != http.StatusServiceUnavailable || response.Body.String() != `{"code":"unavailable","kind":"node-admin.problem.v1"}` {
		t.Fatalf("create = %d %s", response.Code, response.Body)
	}
	id := f.createdTenantID(t)
	if record, found, err := deps.Directory.ByHost(context.Background(), testOrigin); err != nil || !found || record.Lifecycle != tenant.Erasing {
		t.Fatalf("ByHost(origin) after the rollback = %+v, %t, %v; want the erasing tenant", record, found, err)
	}
	if erasure, found, err := f.runtime.TenantErasure(context.Background(), id); err != nil || !found || erasure.Phase != nodepostgres.TenantEraseRequested {
		t.Fatalf("receipt = %+v, %t, %v", erasure, found, err)
	}
	// Sync Control never got the ID (the create answered 503): it finds
	// the rolled-back tenant by its origin, erasing.
	if found := serve(NewHandler(deps), http.MethodGet, lookupPath(testOrigin), ""); found.Code != http.StatusOK || !strings.Contains(found.Body.String(), `"id":"`+id.String()+`"`) || !strings.Contains(found.Body.String(), `"phase":"requested"`) {
		t.Fatalf("lookup after the rollback = %d %s", found.Code, found.Body)
	}
	if _, err := f.saga(t, keys, deps.Directory).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rows := f.tenantRows(t); rows != 0 {
		t.Fatalf("node_tenants rows after the saga = %d, want 0", rows)
	}
	if len(keys.destroyed) != 1 || keys.destroyed[0] != id {
		t.Fatalf("keys destroyed %v; want the tenant's (a half-made Transit key goes by name)", keys.destroyed)
	}
	// The origin is free again.
	if again := serve(NewHandler(f.dependencies(f.keys)), http.MethodPost, "/admin/v1/tenants", createBody(testOrigin)); again.Code != http.StatusCreated {
		t.Fatalf("create after the purge = %d %s", again.Code, again.Body)
	}
}

// The secret store fails after Keys.Create: 503, the tenant is erasing with
// a receipt, and the saga destroys the key and purges it.
func TestLiveAdminCreateRollbackAfterKeysGoesThroughErase(t *testing.T) {
	f := newAdminLive(t)
	keys := &failingKeys{Provider: f.keys, dataKeyErr: tenantkeys.ErrUnavailable}
	deps := f.dependencies(keys)
	response := serve(NewHandler(deps), http.MethodPost, "/admin/v1/tenants", createBody(testOrigin))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("create = %d %s", response.Code, response.Body)
	}
	id := f.createdTenantID(t)
	if len(keys.created) != 1 || keys.created[0] != id || len(keys.destroyed) != 0 {
		t.Fatalf("keys created %v, destroyed %v; want created, not yet destroyed", keys.created, keys.destroyed)
	}
	if erasure, found, err := f.runtime.TenantErasure(context.Background(), id); err != nil || !found || erasure.Phase != nodepostgres.TenantEraseRequested {
		t.Fatalf("receipt = %+v, %t, %v", erasure, found, err)
	}
	read := serve(NewHandler(f.dependencies(f.keys)), http.MethodGet, "/admin/v1/tenants/"+id.String(), "")
	if read.Code != http.StatusOK || !strings.Contains(read.Body.String(), `"lifecycle":"erasing"`) || !strings.Contains(read.Body.String(), `"phase":"requested"`) {
		t.Fatalf("GET after the rollback = %d %s", read.Code, read.Body)
	}
	if _, err := f.saga(t, keys, deps.Directory).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if erasure, _, err := f.runtime.TenantErasure(context.Background(), id); err != nil || erasure.Phase != nodepostgres.TenantErasePurged {
		t.Fatalf("receipt after the saga = %+v, %v", erasure, err)
	}
	if rows := f.tenantRows(t); rows != 0 {
		t.Fatalf("node_tenants rows = %d, want 0", rows)
	}
	if len(keys.destroyed) != 1 || keys.destroyed[0] != id {
		t.Fatalf("keys destroyed %v", keys.destroyed)
	}
	if _, err := f.keys.DataKey(context.Background(), id); !errors.Is(err, tenantkeys.ErrDestroyed) {
		t.Fatalf("DataKey after the purge = %v; want ErrDestroyed", err)
	}
	if _, found, err := f.runtime.TenantDirectory(0).ByHost(context.Background(), testOrigin); err != nil || found {
		t.Fatalf("ByHost(origin) = %t, %v; want not found", found, err)
	}
}

// erase.keyDestroyedAt, the signal for the erase confirmation copy, appears
// only from key_destroyed on, and stays after the purge.
func TestAdminEraseReportsKeyDestructionOnlyOnceDone(t *testing.T) {
	f := newAdminLive(t)
	ctx := context.Background()
	deps := f.dependencies(f.keys)
	h := NewHandler(deps)
	created := serve(h, http.MethodPost, "/admin/v1/tenants", createBody(testOrigin))
	if created.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", created.Code, created.Body)
	}
	id := f.createdTenantID(t)
	path := "/admin/v1/tenants/" + id.String()
	if response := serve(h, http.MethodPost, path+"/erase", `{"kind":"node-admin.erase-request.v1"}`); response.Code != http.StatusAccepted || strings.Contains(response.Body.String(), "keyDestroyedAt") {
		t.Fatalf("erase = %d %s", response.Code, response.Body)
	}
	read := func() string {
		t.Helper()
		response := serve(h, http.MethodGet, path, "")
		if response.Code != http.StatusOK {
			t.Fatalf("GET = %d %s", response.Code, response.Body)
		}
		return response.Body.String()
	}
	claim, claimed, err := f.runtime.ClaimTenantErase(ctx, "admin-test", time.Minute)
	if err != nil || !claimed {
		t.Fatalf("claim = %t, %v", claimed, err)
	}
	for _, to := range []nodepostgres.TenantErasePhase{nodepostgres.TenantEraseRequested, nodepostgres.TenantEraseWorkersStopped, nodepostgres.TenantEraseProviderDrained, nodepostgres.TenantEraseKeyDestroyed} {
		if to != claim.Phase {
			if err := f.runtime.AdvanceTenantErase(ctx, "admin-test", claim, to, claim.Report, time.Now()); err != nil {
				t.Fatalf("advance to %s: %v", to, err)
			}
			claim.Phase = to
		}
		body := read()
		if !strings.Contains(body, `"phase":"`+string(to)+`"`) || !strings.Contains(body, `"lifecycle":"erasing"`) {
			t.Fatalf("GET at %s = %s", to, body)
		}
		if has := strings.Contains(body, `"keyDestroyedAt":`); has != (to == nodepostgres.TenantEraseKeyDestroyed) {
			t.Fatalf("GET at %s: keyDestroyedAt present = %t: %s", to, has, body)
		}
	}
	if err := f.keys.Destroy(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.saga(t, f.keys, deps.Directory).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	body := read()
	if !strings.Contains(body, `"lifecycle":"erased"`) || !strings.Contains(body, `"phase":"purged"`) || !strings.Contains(body, `"keyDestroyedAt":`) || strings.Contains(body, `"origin"`) {
		t.Fatalf("GET after the purge = %s", body)
	}
}

// I2: a lost 201. Sync Control never read the create's response, so it
// knows only the origin: it finds the tenant by origin, erases it and, once
// the saga purged it, creates the origin again.
func TestLiveAdminLost201Recovery(t *testing.T) {
	f := newAdminLive(t)
	ctx := context.Background()
	deps := f.dependencies(f.keys)
	h := NewHandler(deps)
	if lost := serve(h, http.MethodPost, "/admin/v1/tenants", createBody(testOrigin)); lost.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", lost.Code, lost.Body)
	}
	// The response is dropped; a retry is refused.
	if retry := serve(h, http.MethodPost, "/admin/v1/tenants", createBody(testOrigin)); retry.Code != http.StatusConflict {
		t.Fatalf("retried create = %d %s", retry.Code, retry.Body)
	}
	found := serve(h, http.MethodGet, lookupPath(testOrigin), "")
	if found.Code != http.StatusOK {
		t.Fatalf("lookup = %d %s", found.Code, found.Body)
	}
	var stranded struct {
		ID        string `json:"id"`
		Lifecycle string `json:"lifecycle"`
		Origin    string `json:"origin"`
	}
	if err := json.Unmarshal(found.Body.Bytes(), &stranded); err != nil {
		t.Fatal(err)
	}
	if stranded.ID != f.createdTenantID(t).String() || stranded.Lifecycle != "active" || stranded.Origin != testOrigin {
		t.Fatalf("lookup = %s", found.Body)
	}
	if byID := serve(h, http.MethodGet, "/admin/v1/tenants/"+stranded.ID, ""); byID.Body.String() != found.Body.String() {
		t.Fatalf("lookup %s differs from GET by ID %s", found.Body, byID.Body)
	}
	if erase := serve(h, http.MethodPost, "/admin/v1/tenants/"+stranded.ID+"/erase", `{"kind":"node-admin.erase-request.v1"}`); erase.Code != http.StatusAccepted {
		t.Fatalf("erase = %d %s", erase.Code, erase.Body)
	}
	if erasing := serve(h, http.MethodGet, lookupPath(testOrigin), ""); erasing.Code != http.StatusOK || !strings.Contains(erasing.Body.String(), `"lifecycle":"erasing"`) || !strings.Contains(erasing.Body.String(), `"phase":"requested"`) {
		t.Fatalf("lookup while erasing = %d %s", erasing.Code, erasing.Body)
	}
	if _, err := f.saga(t, f.keys, deps.Directory).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if purged := serve(h, http.MethodGet, "/admin/v1/tenants/"+stranded.ID, ""); purged.Code != http.StatusOK || !strings.Contains(purged.Body.String(), `"lifecycle":"erased"`) || !strings.Contains(purged.Body.String(), `"purgedAt":`) {
		t.Fatalf("GET after the purge = %d %s", purged.Code, purged.Body)
	}
	if gone := serve(h, http.MethodGet, lookupPath(testOrigin), ""); gone.Code != http.StatusNotFound {
		t.Fatalf("lookup after the purge = %d %s", gone.Code, gone.Body)
	}
	// Lifecycle routes on the purged tenant answer as GET reads it: erased
	// is terminal.
	if pause := serve(h, http.MethodPost, "/admin/v1/tenants/"+stranded.ID+"/pause", `{"kind":"node-admin.lifecycle-request.v1"}`); pause.Code != http.StatusConflict || pause.Body.String() != `{"code":"tenant_erasing","kind":"node-admin.problem.v1"}` {
		t.Fatalf("pause of the purged tenant = %d %s", pause.Code, pause.Body)
	}
	again := serve(h, http.MethodPost, "/admin/v1/tenants", createBody(testOrigin))
	if again.Code != http.StatusCreated || strings.Contains(again.Body.String(), stranded.ID) {
		t.Fatalf("create after the purge = %d %s", again.Code, again.Body)
	}
	if rows := f.tenantRows(t); rows != 1 {
		t.Fatalf("node_tenants rows = %d, want 1", rows)
	}
}
