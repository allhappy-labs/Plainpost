package tenanterase

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment/attachmenttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/openbaotest"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
)

const eraseLiveRuntimePassword = "tenant-erase-runtime"

// eraseLive is a multi-mode schema migrated by the superuser
// TEST_POSTGRES_URL and served by a LOGIN runtime role that owns nothing,
// the role a multi-mode process (and so the saga) runs as.
type eraseLive struct {
	owner     *pgxpool.Pool // the superuser on the schema: counts past RLS
	ownerURL  string
	runtime   *nodepostgres.Repository
	keys      *countingKeys
	root      string
	clock     *fakeClock
	directory *nodepostgres.TenantDirectory
}

func newEraseLive(t *testing.T) *eraseLive {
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
		t.Skip("the tenant erase live tests need a superuser TEST_POSTGRES_URL")
	}
	schema := fmt.Sprintf("node_tenant_erase_%d", time.Now().UnixNano())
	role := fmt.Sprintf("plainpost_rt_%d", time.Now().UnixNano())
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	if _, err := base.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+eraseLiveRuntimePassword+"' NOSUPERUSER NOBYPASSRLS"); err != nil {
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
	ownerURL := parsed.String()
	migrator, err := nodepostgres.OpenTenancy(ctx, ownerURL, tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(migrator.Close)
	if err := migrator.Migrate(ctx); err != nil {
		t.Fatalf("multi-mode Migrate: %v", err)
	}
	if err := migrator.GrantRuntimeRole(ctx, role); err != nil {
		t.Fatalf("GrantRuntimeRole: %v", err)
	}
	owner, err := pgxpool.New(ctx, ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	parsed.User = url.UserPassword(role, eraseLiveRuntimePassword)
	runtime, err := nodepostgres.OpenTenancy(ctx, parsed.String(), tenant.Multi)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.Close)
	root := attachmenttest.Root(t)
	f := &eraseLive{owner: owner, ownerURL: ownerURL, runtime: runtime, root: root, clock: &fakeClock{now: time.Now().UTC().Truncate(time.Second)}, directory: runtime.TenantDirectory(time.Hour)}
	f.useKeys(newCountingKeys(tenantkeystest.NewEphemeral()))
	return f
}

// useKeys makes keys the fixture's provider and the runtime repository's
// sealer's.
func (f *eraseLive) useKeys(keys *countingKeys) {
	f.keys = keys
	f.runtime.SetContentSealer(contentseal.New(keys, f.runtime.TenantOf))
}

// secretStore opens tenant id's secret store under its data key, as the
// multi-mode process does.
func (f *eraseLive) secretStore(ctx context.Context, id tenant.ID) (*secrets.PostgresSecretStore, error) {
	key, err := f.keys.DataKey(ctx, id)
	if err != nil {
		return nil, err
	}
	return f.runtime.NewSecretStore(tenant.WithID(ctx, id), tenantkeys.MasterKeySource(key), secrets.StoreOptions{})
}

// blobs opens tenant id's filesystem attachment store.
func (f *eraseLive) blobs(_ context.Context, id tenant.ID) (attachment.BlobStore, error) {
	return attachment.NewFilesystemBlobStore(f.root, attachment.TenantNamespace(id))
}

// saga is a saga of holder over the fixture, with the Node's own destroyer.
func (f *eraseLive) saga(holder string) *Saga {
	opener, err := provider.NewOpener(provider.GoogleOAuthRuntimeConfig{})
	if err != nil {
		panic(err)
	}
	return &Saga{
		Repository: f.runtime, Keys: f.keys, Destroyer: NodeKeyDestroyer(f.keys), Opener: opener,
		SecretStore: f.secretStore, Blobs: f.blobs, HTTP: &http.Client{Timeout: 5 * time.Second},
		Holder: holder, Now: f.clock.Now, Directory: f.directory, ClaimTTL: time.Minute,
	}
}

// createTenant adds a hosted tenant and provisions its key, as the admin
// create does.
func (f *eraseLive) createTenant(t *testing.T, host string) tenant.Record {
	t.Helper()
	record := f.createTenantWithoutKey(t, host)
	if err := f.keys.Create(context.Background(), record.ID); err != nil {
		t.Fatalf("keys.Create: %v", err)
	}
	return record
}

func (f *eraseLive) createTenantWithoutKey(t *testing.T, host string) tenant.Record {
	t.Helper()
	origin, err := tenant.CanonicalOrigin(host)
	if err != nil {
		t.Fatal(err)
	}
	record, err := f.runtime.CreateTenant(context.Background(), origin)
	if err != nil {
		t.Fatalf("CreateTenant(%s): %v", origin, err)
	}
	return record
}

func (f *eraseLive) requestErase(t *testing.T, id tenant.ID) nodepostgres.TenantErasure {
	t.Helper()
	erasure, err := f.runtime.RequestTenantErase(context.Background(), id, f.clock.Now())
	if err != nil {
		t.Fatalf("RequestTenantErase: %v", err)
	}
	return erasure
}

func (f *eraseLive) phase(t *testing.T, id tenant.ID) nodepostgres.TenantErasePhase {
	t.Helper()
	erasure, found, err := f.runtime.TenantErasure(context.Background(), id)
	if err != nil || !found {
		t.Fatalf("TenantErasure = %t, %v", found, err)
	}
	return erasure.Phase
}

func (f *eraseLive) erasure(t *testing.T, id tenant.ID) nodepostgres.TenantErasure {
	t.Helper()
	erasure, found, err := f.runtime.TenantErasure(context.Background(), id)
	if err != nil || !found {
		t.Fatalf("TenantErasure = %t, %v", found, err)
	}
	return erasure
}

// tick runs one RunOnce of saga.
func tick(t *testing.T, saga *Saga) {
	t.Helper()
	if _, err := saga.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce(%s): %v", saga.Holder, err)
	}
}

// runUntil ticks saga until id's erase reaches want, at most ticks times.
func (f *eraseLive) runUntil(t *testing.T, saga *Saga, id tenant.ID, want nodepostgres.TenantErasePhase, ticks int) {
	t.Helper()
	for range ticks {
		tick(t, saga)
		if f.phase(t, id) == want {
			return
		}
	}
	t.Fatalf("erase is at %s after %d ticks, want %s", f.phase(t, id), ticks, want)
}

// tenantRows counts, as the owner (past RLS), the rows of tenant id in
// every table that has a tenant_id column, except the erasure receipt.
func (f *eraseLive) tenantRows(t *testing.T, id tenant.ID) map[string]int {
	t.Helper()
	ctx := context.Background()
	rows, err := f.owner.Query(ctx, `SELECT c.relname FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind IN ('r','p') AND a.attname = 'tenant_id' AND NOT a.attisdropped
  AND c.relname <> 'node_tenant_erasures' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, table := range tables {
		var count int
		if err := f.owner.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()+" WHERE tenant_id = $1", id.String()).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count > 0 {
			counts[table] = count
		}
	}
	return counts
}

// fakeClock is the saga's clock; tests move it past deadlines.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// countingKeys counts Destroy calls and can fail the first ones; with an
// OpenBao provider underneath it also forwards TransitKeyExists.
type countingKeys struct {
	tenantkeys.Provider
	mu          sync.Mutex
	destroys    map[tenant.ID]int
	destroyed   map[tenant.ID]int // Destroy calls that returned nil
	destroyErrs []error
}

func newCountingKeys(provider tenantkeys.Provider) *countingKeys {
	return &countingKeys{Provider: provider, destroys: map[tenant.ID]int{}, destroyed: map[tenant.ID]int{}}
}

func (k *countingKeys) Destroy(ctx context.Context, id tenant.ID) error {
	k.mu.Lock()
	k.destroys[id]++
	var fail error
	if len(k.destroyErrs) > 0 {
		fail, k.destroyErrs = k.destroyErrs[0], k.destroyErrs[1:]
	}
	k.mu.Unlock()
	if fail != nil {
		return fail
	}
	if err := k.Provider.Destroy(ctx, id); err != nil {
		return err
	}
	k.mu.Lock()
	k.destroyed[id]++
	k.mu.Unlock()
	return nil
}

func (k *countingKeys) failDestroys(errs ...error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.destroyErrs = append(k.destroyErrs, errs...)
}

func (k *countingKeys) destroyCalls(id tenant.ID) (calls, succeeded int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.destroys[id], k.destroyed[id]
}

func (k *countingKeys) TransitKeyExists(ctx context.Context, id tenant.ID) (bool, error) {
	checker, ok := k.Provider.(transitKeyChecker)
	if !ok {
		return false, tenantkeys.ErrUnsupported
	}
	return checker.TransitKeyExists(ctx, id)
}

// openBaoKeys is an OpenBao provider over a fake Transit server, storing
// its wrapped keys in the fixture's runtime repository; now is its clock
// (nil: time.Now).
func (f *eraseLive) openBaoKeys(t *testing.T, transit *openbaotest.Transit, now func() time.Time) tenantkeys.Provider {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(transit.Token()), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := tenantkeys.NewOpenBaoProvider(tenantkeys.OpenBaoConfig{Addr: transit.URL(), Mount: "transit", TokenFile: tokenFile, Now: now}, f.runtime)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// deleteTransitKey deletes the tenant's Transit key at the fake, as the
// external destroyer would.
func deleteTransitKey(t *testing.T, transit *openbaotest.Transit, id tenant.ID) {
	t.Helper()
	name := tenantkeys.TransitKeyName(id)
	base := transit.URL().String() + "/v1/transit/keys/" + name
	for _, request := range []struct{ method, url, body string }{
		{http.MethodPost, base + "/config", `{"deletion_allowed":true}`},
		{http.MethodDelete, base, ""},
	} {
		req, err := http.NewRequest(request.method, request.url, stringsReader(request.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Vault-Token", transit.Token())
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode/100 != 2 {
			t.Fatalf("%s %s = %d", request.method, request.url, response.StatusCode)
		}
	}
	if transit.KeyExists(name) {
		t.Fatal("the fake still holds the Transit key")
	}
}

func stringsReader(value string) *strings.Reader { return strings.NewReader(value) }
