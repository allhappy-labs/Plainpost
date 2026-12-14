package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// originVectorsPath is the shared origin rule (Task 2): Go, Swift, Python
// and plainpost_create_tenant agree on it.
const originVectorsPath = "../../../../../Protocol/node-sync-v1/fixtures/origin-v1.json"

// tenantAdminLive is a multi-mode schema migrated by its owner (the
// superuser TEST_POSTGRES_URL) and served by a LOGIN runtime role, as the
// tenant admin listener runs.
type tenantAdminLive struct {
	schema  string
	owner   *Repository
	runtime *Repository
}

func newTenantAdminLive(t *testing.T) *tenantAdminLive {
	t.Helper()
	_, schema := liveSchema(t)
	ctx := context.Background()
	owner := openLiveSchemaRepository(t, schema, tenant.Multi, nil)
	var superuser bool
	if err := owner.raw.QueryRow(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&superuser); err != nil {
		t.Fatal(err)
	}
	if !superuser {
		t.Skip("the tenant admin suite needs a superuser TEST_POSTGRES_URL to create its runtime role")
	}
	if err := owner.Migrate(ctx); err != nil {
		t.Fatalf("multi-mode Migrate: %v", err)
	}
	role := fmt.Sprintf("plainpost_rt_%d", time.Now().UnixNano())
	if _, err := owner.raw.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+liveRuntimePassword+"' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = owner.raw.Exec(context.Background(), "DROP OWNED BY "+role)
		_, _ = owner.raw.Exec(context.Background(), "DROP ROLE IF EXISTS "+role)
	})
	if err := owner.GrantRuntimeRole(ctx, role); err != nil {
		t.Fatalf("GrantRuntimeRole: %v", err)
	}
	return &tenantAdminLive{schema: schema, owner: owner, runtime: openLiveLoginRepository(t, schema, role)}
}

// tableCounts counts every row of every table in the schema, as the owner.
func tableCounts(t *testing.T, ctx context.Context, repository *Repository) map[string]int64 {
	t.Helper()
	rows, err := repository.raw.Query(ctx, `SELECT relname FROM pg_class
WHERE relnamespace = current_schema()::regnamespace AND relkind IN ('r','p') ORDER BY relname`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int64{}
	for _, table := range tables {
		var count int64
		if err := repository.raw.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		counts[table] = count
	}
	return counts
}

func assertPlainpostRefusal(t *testing.T, what string, err error, message string) {
	t.Helper()
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) || pgError.Code != "P0001" || pgError.Message != message {
		t.Fatalf("%s = %v; want P0001 %q", what, err, message)
	}
}

// The installation row of a self-hosted Node cannot be deleted, not even by
// the owner: every tenant table cascades from it.
func TestLiveInstallationTenantRowCannotBeDeleted(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	installation, err := repository.InstallationTenant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.PutBootstrapVerifier(tenant.WithID(ctx, installation.ID), []byte(`{"seed":true}`)); err != nil {
		t.Fatal(err)
	}
	before := tableCounts(t, ctx, repository)
	if before["node_tenants"] != 1 || before["node_bootstrap_verifiers"] != 1 {
		t.Fatalf("seeded counts = %v", before)
	}
	_, err = repository.raw.Exec(ctx, "DELETE FROM node_tenants WHERE installation")
	assertPlainpostRefusal(t, "owner DELETE of the installation row", err, "plainpost: installation tenant")
	_, err = repository.raw.Exec(ctx, "DELETE FROM node_tenants")
	assertPlainpostRefusal(t, "owner DELETE of every row", err, "plainpost: installation tenant")
	_, err = repository.raw.Exec(ctx, "TRUNCATE node_tenants CASCADE")
	assertPlainpostRefusal(t, "owner TRUNCATE node_tenants CASCADE", err, "plainpost: installation tenant")
	_, err = repository.raw.Exec(ctx, "SELECT plainpost_delete_tenant($1)", installation.ID.String())
	assertPlainpostRefusal(t, "plainpost_delete_tenant(installation)", err, "plainpost: tenant not erasing")
	if err := repository.DeleteTenant(ctx, installation.ID); err == nil {
		t.Fatal("DeleteTenant(installation) succeeded")
	}
	after := tableCounts(t, ctx, repository)
	for table, count := range before {
		if after[table] != count {
			t.Errorf("%s rows %d → %d", table, count, after[table])
		}
	}
}

func TestVectorLiveCreateTenantRefusesMalformedOriginsInSQL(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	wire, err := os.ReadFile(originVectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Accept []struct{ Input, Canonical string } `json:"accept"`
		Reject []string                            `json:"reject"`
	}
	if err := json.Unmarshal(wire, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Accept) < 10 || len(vectors.Reject) < 50 {
		t.Fatalf("origin vectors: %d accept, %d reject", len(vectors.Accept), len(vectors.Reject))
	}
	for _, input := range vectors.Reject {
		_, err := f.runtime.raw.Exec(ctx, "SELECT plainpost_create_tenant($1, $2)", tenant.NewID().String(), input)
		var pgError *pgconn.PgError
		if !errors.As(err, &pgError) || pgError.Code != "P0001" || pgError.Message != "plainpost: origin is not canonical" {
			t.Errorf("plainpost_create_tenant(%q) = %v; want P0001 origin is not canonical", input, err)
		}
	}
	_, err = f.runtime.raw.Exec(ctx, "SELECT plainpost_create_tenant($1, NULL)", tenant.NewID().String())
	assertPlainpostRefusal(t, "plainpost_create_tenant(NULL)", err, "plainpost: origin is not canonical")
	for _, vector := range vectors.Accept {
		if vector.Input != vector.Canonical {
			t.Fatalf("accept vector %q is not canonical", vector.Input)
		}
		if _, err := f.runtime.raw.Exec(ctx, "SELECT plainpost_create_tenant($1, $2)", tenant.NewID().String(), vector.Input); err != nil {
			t.Errorf("plainpost_create_tenant(%q) = %v; want created", vector.Input, err)
		}
	}
	var count int
	if err := f.owner.raw.QueryRow(ctx, "SELECT count(*) FROM node_tenants").Scan(&count); err != nil || count != len(vectors.Accept) {
		t.Fatalf("node_tenants rows = %d, %v; want %d", count, err, len(vectors.Accept))
	}
}

func TestLiveSetLifecycleRefusesTheInstallationTenant(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	installation, err := repository.InstallationTenant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, to := range []tenant.Lifecycle{tenant.Paused, tenant.Suspended, tenant.Erasing, tenant.Active} {
		if err := repository.SetTenantLifecycle(ctx, installation.ID, to); !errors.Is(err, ErrInstallationTenant) {
			t.Errorf("SetTenantLifecycle(installation, %s) = %v; want ErrInstallationTenant", to, err)
		}
	}
	if err := repository.SetTenantSchedule(ctx, installation.ID, nil, nil); !errors.Is(err, ErrInstallationTenant) {
		t.Errorf("SetTenantSchedule(installation) = %v; want ErrInstallationTenant", err)
	}
	var lifecycle string
	if err := repository.raw.QueryRow(ctx, "SELECT lifecycle FROM node_tenants WHERE installation").Scan(&lifecycle); err != nil || lifecycle != string(tenant.Active) {
		t.Fatalf("installation lifecycle = %q, %v; want active", lifecycle, err)
	}
}

func TestLiveDeleteTenantRefusesANonErasingTenant(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	record, err := f.runtime.CreateTenant(ctx, "https://abcdefghijklmnop.eu.sync.plainpost.dev:443")
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.runtime.CreateTenant(ctx, "https://qrstuvwxyz234567.eu.sync.plainpost.dev:443")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []tenant.ID{record.ID, other.ID} {
		if err := f.runtime.PutBootstrapVerifier(tenant.WithID(ctx, id), []byte(`{"seed":true}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.runtime.DeleteTenant(ctx, record.ID); !errors.Is(err, ErrTenantNotErasing) {
		t.Fatalf("DeleteTenant(active) = %v; want ErrTenantNotErasing", err)
	}
	directory := f.runtime.TenantDirectory(0)
	if _, found, err := directory.ByID(ctx, record.ID); err != nil || !found {
		t.Fatalf("active tenant after refused delete: found=%t, %v", found, err)
	}
	if err := f.runtime.SetTenantLifecycle(ctx, record.ID, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.DeleteTenant(ctx, record.ID); err != nil {
		t.Fatalf("DeleteTenant(erasing) = %v", err)
	}
	if _, found, err := f.runtime.TenantDirectory(0).ByID(ctx, record.ID); err != nil || found {
		t.Fatalf("deleted tenant: found=%t, %v", found, err)
	}
	// Every tenant table holds nothing of the deleted tenant; the other
	// tenant keeps its rows.
	rows, err := f.owner.raw.Query(ctx, `SELECT c.relname FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind IN ('r','p') AND a.attname = 'tenant_id' AND NOT a.attisdropped ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if len(tables) < 80 {
		t.Fatalf("tenant tables = %d", len(tables))
	}
	for _, table := range tables {
		var count int64
		if err := f.owner.raw.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()+" WHERE tenant_id = $1", record.ID.String()).Scan(&count); err != nil || count != 0 {
			t.Errorf("%s rows of the deleted tenant = %d, %v", table, count, err)
		}
	}
	if _, found, err := f.runtime.BootstrapVerifier(tenant.WithID(ctx, other.ID)); err != nil || !found {
		t.Fatalf("the other tenant's verifier: found=%t, %v", found, err)
	}
	// An unknown tenant: nothing to delete.
	if err := f.runtime.DeleteTenant(ctx, tenant.NewID()); err != nil {
		t.Fatalf("DeleteTenant(unknown) = %v; want nil", err)
	}
}

func TestLiveTenantScheduleIsReadThroughTheDirectory(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	record, err := f.runtime.CreateTenant(ctx, "https://abcdefghijklmnop.eu.sync.plainpost.dev:443")
	if err != nil {
		t.Fatal(err)
	}
	directory := f.runtime.TenantDirectory(0)
	got, found, err := directory.ByHost(ctx, record.Origin)
	if err != nil || !found || got.PausesAt != nil || got.ErasesAt != nil || got.ID != record.ID {
		t.Fatalf("ByHost before a schedule = %+v, %t, %v", got, found, err)
	}
	pauses := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	erases := pauses.Add(30 * 24 * time.Hour)
	if err := f.runtime.SetTenantSchedule(ctx, record.ID, &pauses, &erases); err != nil {
		t.Fatal(err)
	}
	got, found, err = directory.ByID(ctx, record.ID)
	if err != nil || !found || got.PausesAt == nil || !got.PausesAt.Equal(pauses) || got.ErasesAt == nil || !got.ErasesAt.Equal(erases) {
		t.Fatalf("ByID after a schedule = %+v, %t, %v", got, found, err)
	}
	if err := f.runtime.SetTenantSchedule(ctx, record.ID, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := directory.ByHost(ctx, record.Origin); got.PausesAt != nil || got.ErasesAt != nil {
		t.Fatalf("ByHost after clearing = %+v", got)
	}
	if err := f.runtime.SetTenantSchedule(ctx, tenant.NewID(), nil, nil); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("SetTenantSchedule(unknown) = %v; want ErrTenantNotFound", err)
	}
	if err := f.runtime.SetTenantLifecycle(ctx, record.ID, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.SetTenantSchedule(ctx, record.ID, &pauses, nil); !errors.Is(err, ErrTenantErasing) {
		t.Fatalf("SetTenantSchedule(erasing) = %v; want ErrTenantErasing", err)
	}
}

// Binary N (the P0-4 head) scans five columns from the 0073 directory
// functions; 0079 leaves them as they were.
func TestLiveOldDirectoryFunctionsStillAnswerAfter0079(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	record, err := f.runtime.CreateTenant(ctx, "https://abcdefghijklmnop.eu.sync.plainpost.dev:443")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"tenant_id", "origin", "lifecycle", "installation", "created_at"}
	for _, query := range []struct{ sql, argument string }{
		{"SELECT * FROM plainpost_tenant_by_host($1)", record.Origin},
		{"SELECT * FROM plainpost_tenant_by_id($1)", record.ID.String()},
	} {
		rows, err := f.runtime.raw.Query(ctx, query.sql, query.argument)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, field := range rows.FieldDescriptions() {
			names = append(names, field.Name)
		}
		if fmt.Sprint(names) != fmt.Sprint(want) {
			rows.Close()
			t.Fatalf("%s columns = %v; want %v", query.sql, names, want)
		}
		if !rows.Next() {
			rows.Close()
			t.Fatalf("%s found nothing", query.sql)
		}
		// Binary N's lookupTenant scan.
		var id string
		var origin *string
		var lifecycle string
		var installation bool
		var created time.Time
		if err := rows.Scan(&id, &origin, &lifecycle, &installation, &created); err != nil || id != record.ID.String() || origin == nil || *origin != record.Origin || lifecycle != "active" || installation {
			rows.Close()
			t.Fatalf("%s row = %s %v %s %t, %v", query.sql, id, origin, lifecycle, installation, err)
		}
		rows.Close()
	}
}

// A pause, resume or suspend writes the lifecycle and both dates in one
// transaction: a failure after the lifecycle write changes nothing.
func TestLiveLifecycleAndScheduleAreOneWrite(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	record, err := f.runtime.CreateTenant(ctx, "https://abcdefghijklmnop.eu.sync.plainpost.dev:443")
	if err != nil {
		t.Fatal(err)
	}
	directory := f.runtime.TenantDirectory(0)
	erases := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	f.runtime.betweenTenantWrites = func() error { return errors.New("synthetic failure between the writes") }
	if err := f.runtime.SetTenantLifecycleAndSchedule(ctx, record.ID, tenant.Paused, nil, &erases); err == nil {
		t.Fatal("the failpoint did not fail the write")
	}
	got, found, err := directory.ByID(ctx, record.ID)
	if err != nil || !found || got.Lifecycle != tenant.Active || got.ErasesAt != nil {
		t.Fatalf("after a failed write = %+v, %t, %v; want unchanged", got, found, err)
	}
	f.runtime.betweenTenantWrites = nil
	if err := f.runtime.SetTenantLifecycleAndSchedule(ctx, record.ID, tenant.Paused, nil, &erases); err != nil {
		t.Fatal(err)
	}
	got, _, _ = directory.ByID(ctx, record.ID)
	if got.Lifecycle != tenant.Paused || got.ErasesAt == nil || !got.ErasesAt.Equal(erases) || got.PausesAt != nil {
		t.Fatalf("after the write = %+v", got)
	}
	if err := f.runtime.SetTenantLifecycleAndSchedule(ctx, tenant.NewID(), tenant.Paused, nil, nil); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("unknown tenant = %v", err)
	}
	if err := f.runtime.SetTenantLifecycle(ctx, record.ID, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.SetTenantLifecycleAndSchedule(ctx, record.ID, tenant.Active, nil, nil); !errors.Is(err, ErrTenantErasing) {
		t.Fatalf("erasing tenant = %v; want ErrTenantErasing", err)
	}
	if got, _, _ := directory.ByID(ctx, record.ID); got.Lifecycle != tenant.Erasing || got.ErasesAt == nil {
		t.Fatalf("erasing tenant changed: %+v", got)
	}
}

// A binary with 0084 started against a 0083 schema (before operations
// migrate ran) is not ready, so it never takes leases or serves a tenant,
// but its directory still resolves Hosts (without an erase schedule) so the
// client listener can proxy to the holders that are.
func TestLiveDirectoryResolvesOnASchemaBeforeTheEraseSchedules(t *testing.T) {
	_, schema := liveSchema(t)
	ctx := context.Background()
	owner := openLiveSchemaRepository(t, schema, tenant.Multi, nil)
	migrations := embeddedMigrationsForTest(t)
	schedules := slices.IndexFunc(migrations, func(migration nodeMigration) bool { return migration.name == "0084_tenant_erase_schedules.sql" })
	if schedules < 0 {
		t.Fatal("0084_tenant_erase_schedules.sql is not embedded; this test pins the step before it")
	}
	if err := owner.migrateNodeSet(ctx, migrations[:schedules]); err != nil {
		t.Fatal(err)
	}
	if err := owner.Ready(ctx); err == nil {
		t.Fatal("Ready accepted a 0083 schema")
	}
	record, err := owner.CreateTenant(ctx, "https://beforeschedules.eu.sync.plainpost.dev:443")
	if err != nil {
		t.Fatal(err)
	}
	directory := owner.TenantDirectory(0)
	if got, found, err := directory.ByHost(ctx, record.Origin); err != nil || !found || got.ID != record.ID || got.EraseScheduledAt != nil {
		t.Fatalf("ByHost on 0083 = %+v, %t, %v", got, found, err)
	}
	if got, found, err := directory.ByID(ctx, record.ID); err != nil || !found || got.Origin != record.Origin {
		t.Fatalf("ByID on 0083 = %+v, %t, %v", got, found, err)
	}
	if lifecycle, found, err := owner.TenantLifecycle(ctx, record.ID); err != nil || !found || lifecycle != tenant.Active {
		t.Fatalf("TenantLifecycle on 0083 = %s, %t, %v", lifecycle, found, err)
	}
	if err := owner.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := owner.Ready(ctx); err != nil {
		t.Fatalf("Ready after migrate = %v", err)
	}
	if got, found, err := directory.ByHost(ctx, record.Origin); err != nil || !found || got.ID != record.ID || got.EraseScheduledAt != nil {
		t.Fatalf("ByHost after migrate = %+v, %t, %v", got, found, err)
	}
}

// A retried set of a still-scheduled ID answers erasing, not same, once the
// tenant is erasing (as cancel does).
func TestLiveSetEraseScheduleOnAnErasingTenantAnswersErasing(t *testing.T) {
	f := newTenantAdminLive(t)
	ctx := context.Background()
	record, err := f.runtime.CreateTenant(ctx, "https://setretryerasing.eu.sync.plainpost.dev:443")
	if err != nil {
		t.Fatal(err)
	}
	schedule := uuid.New()
	erases := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)
	if _, outcome, err := f.runtime.SetTenantEraseSchedule(ctx, record.ID, schedule, EraseScheduleReasonStartOver, erases, now); err != nil || outcome != EraseScheduleSetCreated {
		t.Fatalf("first set = %q, %v", outcome, err)
	}
	if _, outcome, err := f.runtime.SetTenantEraseSchedule(ctx, record.ID, schedule, EraseScheduleReasonStartOver, erases, now); err != nil || outcome != EraseScheduleSetSame {
		t.Fatalf("retry = %q, %v", outcome, err)
	}
	if err := f.runtime.SetTenantLifecycle(ctx, record.ID, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := f.runtime.SetTenantEraseSchedule(ctx, record.ID, schedule, EraseScheduleReasonStartOver, erases, now); err != nil || outcome != EraseScheduleSetErasing {
		t.Fatalf("retry on an erasing tenant = %q, %v; want erasing", outcome, err)
	}
}
