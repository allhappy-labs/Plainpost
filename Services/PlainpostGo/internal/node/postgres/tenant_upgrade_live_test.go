package postgres

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// openLiveSchemaRepository opens a second repository on schema in mode. params
// are extra connection startup parameters.
func openLiveSchemaRepository(t *testing.T, schema string, mode tenant.Mode, params map[string]string) *Repository {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_POSTGRES_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	for key, value := range params {
		cfg.ConnConfig.RuntimeParams[key] = value
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return withLiveSealer(newRepository(pool, mode))
}

func embeddedMigrationsForTest(t *testing.T) []nodeMigration {
	t.Helper()
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) < tenantMigrationVersion {
		t.Fatalf("embedded migrations end at %d, want at least %d", len(migrations), tenantMigrationVersion)
	}
	return migrations
}

type tableSnapshot struct {
	count    int64
	filenode uint32
}

// snapshotTenantTables returns every ordinary table of the schema except the
// directory tables, with its row count and relfilenode.
func snapshotTenantTables(t *testing.T, ctx context.Context, repository *Repository) map[string]tableSnapshot {
	t.Helper()
	rows, err := repository.raw.Query(ctx, `SELECT relname, pg_relation_filenode(oid)::bigint FROM pg_class
WHERE relnamespace = current_schema()::regnamespace AND relkind = 'r'
  AND relname NOT IN ('node_schema_migrations', 'node_tenants') ORDER BY relname`)
	if err != nil {
		t.Fatal(err)
	}
	result := map[string]tableSnapshot{}
	var names []string
	for rows.Next() {
		var name string
		var filenode int64
		if err := rows.Scan(&name, &filenode); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
		result[name] = tableSnapshot{filenode: uint32(filenode)}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		snapshot := result[name]
		if err := repository.raw.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{name}.Sanitize()).Scan(&snapshot.count); err != nil {
			t.Fatal(err)
		}
		result[name] = snapshot
	}
	return result
}

func installationTenantRows(t *testing.T, ctx context.Context, repository *Repository) (tenant.ID, int) {
	t.Helper()
	var count int
	if err := repository.raw.QueryRow(ctx, "SELECT count(*) FROM node_tenants").Scan(&count); err != nil {
		t.Fatal(err)
	}
	var value string
	var origin *string
	var installation bool
	err := repository.raw.QueryRow(ctx, "SELECT tenant_id::text, origin, installation FROM node_tenants WHERE installation").Scan(&value, &origin, &installation)
	if errors.Is(err, pgx.ErrNoRows) {
		return tenant.ID{}, count
	}
	if err != nil {
		t.Fatal(err)
	}
	if origin != nil || !installation {
		t.Fatalf("installation tenant origin = %v, installation = %t; want NULL and true", origin, installation)
	}
	id, err := tenant.ParseID(value)
	if err != nil {
		t.Fatal(err)
	}
	return id, count
}

// countersBigintVersion is 0097, which rewrites the counter tables.
const countersBigintVersion = 97

func TestLiveInPlaceUpgradeStampsEveryRow(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	migrations := embeddedMigrationsForTest(t)
	if err := repository.migrateNodeSet(ctx, migrations[:tenantMigrationVersion-1]); err != nil {
		t.Fatal(err)
	}
	seed, err := os.ReadFile("testdata/tenant_upgrade_seed_0069.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.raw.Exec(ctx, string(seed)); err != nil {
		t.Fatalf("load 0069 seed: %v", err)
	}
	before := snapshotTenantTables(t, ctx, repository)
	if len(before) != 87 {
		t.Fatalf("schema 0069 has %d tenant tables, want 87", len(before))
	}
	seeded := 0
	for _, snapshot := range before {
		if snapshot.count > 0 {
			seeded++
		}
	}
	if seeded < 18 || before["node_messages"].count != 3 || before["node_draft_upload_chunks"].count != 2 {
		t.Fatalf("seed filled %d tables (messages %d, chunks %d); want the full fixture", seeded, before["node_messages"].count, before["node_draft_upload_chunks"].count)
	}

	// Through 0096: 0097 rewrites the counter tables on purpose (BIGINT).
	if err := repository.migrateNodeSet(ctx, migrations[:countersBigintVersion-1]); err != nil {
		t.Fatal(err)
	}
	installation, count := installationTenantRows(t, ctx, repository)
	if count != 1 || installation.IsZero() {
		t.Fatalf("node_tenants rows = %d, installation = %v; want exactly the installation tenant", count, installation)
	}
	after := snapshotTenantTables(t, ctx, repository)
	for name, old := range before {
		current, ok := after[name]
		if !ok {
			t.Errorf("table %s is gone after 0070", name)
			continue
		}
		var total, foreign int64
		if err := repository.raw.QueryRow(ctx, "SELECT count(*), count(*) FILTER (WHERE tenant_id IS DISTINCT FROM $1) FROM "+pgx.Identifier{name}.Sanitize(), installation.String()).Scan(&total, &foreign); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if total != old.count || foreign != 0 {
			t.Errorf("%s: rows %d -> %d, %d not stamped with the installation tenant", name, old.count, total, foreign)
		}
		if current.filenode != old.filenode {
			t.Errorf("%s: relfilenode %d -> %d; 0070 must not rewrite the table", name, old.filenode, current.filenode)
		}
	}
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for name, current := range snapshotTenantTables(t, ctx, repository) {
		if old, ok := before[name]; ok && current.count != old.count {
			t.Errorf("%s: rows %d -> %d through 0097", name, old.count, current.count)
		}
	}
	record, err := repository.InstallationTenant(ctx)
	if err != nil || record.ID != installation || !record.Installation || record.Origin != "" || record.Lifecycle != tenant.Active {
		t.Fatalf("InstallationTenant() = %+v, %v; want the stamped tenant %s", record, err, installation)
	}
}

func TestLiveFreshDatabaseSingleMigrateCreatesInstallationTenant(t *testing.T) {
	repository, schema := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	installation, count := installationTenantRows(t, ctx, repository)
	if count != 1 || installation.IsZero() {
		t.Fatalf("node_tenants rows = %d, installation = %v; want one installation tenant", count, installation)
	}
	account := tenant.NewID().String()
	var stamped string
	if err := repository.raw.QueryRow(ctx, "INSERT INTO node_accounts(id) VALUES($1) RETURNING tenant_id::text", account).Scan(&stamped); err != nil {
		t.Fatalf("raw insert after Migrate: %v", err)
	}
	if stamped != installation.String() {
		t.Fatalf("raw insert tenant_id = %s, want %s", stamped, installation)
	}
	reopened := openLiveSchemaRepository(t, schema, tenant.Single, nil)
	record, err := reopened.InstallationTenant(ctx)
	if err != nil || record.ID != installation || !record.Installation || record.Origin != "" || record.Lifecycle != tenant.Active || record.CreatedAt.IsZero() {
		t.Fatalf("InstallationTenant() = %+v, %v; want %s", record, err, installation)
	}
	if err := reopened.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if again, count := installationTenantRows(t, ctx, repository); count != 1 || again != installation {
		t.Fatalf("second Migrate: rows = %d, installation = %v; want %s kept", count, again, installation)
	}

	raw, _ := liveSchema(t)
	connection, err := raw.raw.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	migrations := embeddedMigrationsForTest(t)
	if err := initializeNodeLedger(ctx, connection, migrations[0]); err != nil {
		connection.Release()
		t.Fatal(err)
	}
	err = applyNodeMigrations(ctx, connection, migrations)
	connection.Release()
	if err != nil {
		t.Fatal(err)
	}
	if _, count := installationTenantRows(t, ctx, raw); count != 0 {
		t.Fatalf("raw applyNodeMigrations created %d tenants, want none", count)
	}

	_, multiSchema := liveSchema(t)
	multi := openLiveSchemaRepository(t, multiSchema, tenant.Multi, nil)
	if err := multi.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, count := installationTenantRows(t, ctx, multi); count != 0 {
		t.Fatalf("multi-mode Migrate created %d tenants, want none", count)
	}
	if _, err := multi.InstallationTenant(ctx); err == nil {
		t.Fatal("InstallationTenant() in multi mode succeeded, want a refusal")
	}
}

func TestLiveInstallationTenantRefusesHostedDatabase(t *testing.T) {
	_, schema := liveSchema(t)
	ctx := context.Background()
	multi := openLiveSchemaRepository(t, schema, tenant.Multi, nil)
	if err := multi.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := multi.raw.Exec(ctx, "INSERT INTO node_tenants(tenant_id, origin) VALUES($1, 'https://a.tail0000.ts.net:443')", tenant.NewID().String()); err != nil {
		t.Fatal(err)
	}
	single := openLiveSchemaRepository(t, schema, tenant.Single, nil)
	if _, err := single.InstallationTenant(ctx); !errors.Is(err, ErrMultiTenantDatabase) {
		t.Fatalf("InstallationTenant() = %v, want ErrMultiTenantDatabase", err)
	}
	if err := single.Migrate(ctx); !errors.Is(err, ErrMultiTenantDatabase) {
		t.Fatalf("single Migrate() = %v, want ErrMultiTenantDatabase", err)
	}
	if _, count := installationTenantRows(t, ctx, single); count != 1 {
		t.Fatalf("node_tenants rows = %d after the refusals, want only the hosted tenant", count)
	}
}

// M4: once 0070 is in the ledger, a missing tenant table is a broken database,
// not "no tenant yet".
func TestLiveSingleResolverSurfacesMissingTenancyAfter0070(t *testing.T) {
	early, _ := liveSchema(t)
	ctx := context.Background()
	migrations := embeddedMigrationsForTest(t)
	if err := early.migrateNodeSet(ctx, migrations[:tenantMigrationVersion-1]); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := early.resolveTenant(ctx); ok || err != nil {
		t.Fatalf("resolveTenant at schema 0069 = %t, %v; want no tenant and no error", ok, err)
	}

	repository, schema := liveSchema(t)
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.raw.Exec(ctx, "ALTER TABLE node_tenants RENAME TO node_tenants_lost"); err != nil {
		t.Fatal(err)
	}
	broken := openLiveSchemaRepository(t, schema, tenant.Single, nil)
	if _, ok, err := broken.resolveTenant(ctx); err == nil || ok {
		t.Fatalf("resolveTenant with 0070 applied and node_tenants missing = %t, %v; want an error", ok, err)
	}
	if err := broken.EnsureAccount(ctx, liveAccount); err == nil {
		t.Fatal("EnsureAccount succeeded on a database whose tenant table is missing")
	}
}

// M4: the resolver only reads, so a read-only replica or standby can serve.
func TestLiveSingleResolverWorksOnReadOnlyConnection(t *testing.T) {
	repository, schema := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	installation, _ := installationTenantRows(t, ctx, repository)
	readOnly := openLiveSchemaRepository(t, schema, tenant.Single, map[string]string{"default_transaction_read_only": "on"})
	got, ok, err := readOnly.resolveTenant(ctx)
	if err != nil || !ok || got != installation {
		t.Fatalf("read-only resolveTenant = %v, %t, %v; want %s", got, ok, err, installation)
	}
	var setting string
	if err := readOnly.pool.QueryRow(ctx, "SELECT current_setting('plainpost.tenant_id', true)").Scan(&setting); err != nil || setting != installation.String() {
		t.Fatalf("read-only statement setting = %q, %v; want %s", setting, err, installation)
	}

	_, emptySchema := liveSchema(t)
	multi := openLiveSchemaRepository(t, emptySchema, tenant.Multi, nil)
	if err := multi.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	empty := openLiveSchemaRepository(t, emptySchema, tenant.Single, map[string]string{"default_transaction_read_only": "on"})
	if _, ok, err := empty.resolveTenant(ctx); ok || err != nil {
		t.Fatalf("read-only resolveTenant without an installation tenant = %t, %v; want no tenant", ok, err)
	}
}

type keyIndex struct {
	table      string
	definition string
	btree      bool
	leading    string
	constraint string
}

// snapshotTenantIndexes returns every index on a tenant table (one with a
// tenant_id column, or every non-directory table before 0070) by name. The
// directory tables (directoryTables: no RLS, reached only through definers,
// such as the erase schedules keyed by a cell-wide schedule_id) and the
// migration ledger are not tenant tables.
func snapshotTenantIndexes(t *testing.T, ctx context.Context, repository *Repository) map[string]keyIndex {
	t.Helper()
	rows, err := repository.raw.Query(ctx, `SELECT ic.relname, tc.relname, pg_get_indexdef(i.indexrelid), am.amname = 'btree',
  coalesce(a.attname::text, ''), coalesce(con.conname::text, '') || coalesce(':' || con.contype::text, '')
FROM pg_index i
JOIN pg_class ic ON ic.oid = i.indexrelid
JOIN pg_class tc ON tc.oid = i.indrelid
JOIN pg_am am ON am.oid = ic.relam
LEFT JOIN pg_attribute a ON a.attrelid = tc.oid AND a.attnum = i.indkey[0]
LEFT JOIN pg_constraint con ON con.conindid = i.indexrelid AND con.contype IN ('p', 'u', 'x')
WHERE tc.relnamespace = current_schema()::regnamespace AND tc.relkind = 'r'
  AND NOT (tc.relname = ANY($1))`, append([]string{"node_schema_migrations"}, directoryTables...))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	result := map[string]keyIndex{}
	for rows.Next() {
		var name string
		var value keyIndex
		if err := rows.Scan(&name, &value.table, &value.definition, &value.btree, &value.leading, &value.constraint); err != nil {
			t.Fatal(err)
		}
		result[name] = value
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

type keyForeign struct {
	table      string
	definition string
	leading    string
	referenced string
}

func snapshotTenantForeignKeys(t *testing.T, ctx context.Context, repository *Repository) map[string]keyForeign {
	t.Helper()
	rows, err := repository.raw.Query(ctx, `SELECT con.conname, tc.relname, pg_get_constraintdef(con.oid), a.attname, ra.attname
FROM pg_constraint con
JOIN pg_class tc ON tc.oid = con.conrelid
JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = con.conkey[1]
JOIN pg_attribute ra ON ra.attrelid = con.confrelid AND ra.attnum = con.confkey[1]
WHERE con.connamespace = current_schema()::regnamespace AND con.contype = 'f'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	result := map[string]keyForeign{}
	for rows.Next() {
		var name string
		var value keyForeign
		if err := rows.Scan(&name, &value.table, &value.definition, &value.leading, &value.referenced); err != nil {
			t.Fatal(err)
		}
		result[name] = value
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func notNullColumns(t *testing.T, ctx context.Context, repository *Repository) map[string]bool {
	t.Helper()
	rows, err := repository.raw.Query(ctx, `SELECT c.relname || '.' || a.attname FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind = 'r' AND a.attnum > 0 AND NOT a.attisdropped AND a.attnotnull`)
	if err != nil {
		t.Fatal(err)
	}
	columns, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	result := map[string]bool{}
	for _, column := range columns {
		result[column] = true
	}
	return result
}

var referencesColumnsPattern = regexp.MustCompile(`REFERENCES ([^(]+)\(`)

func TestLiveInPlaceUpgradeRebuildsKeys(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	migrations := embeddedMigrationsForTest(t)
	if err := repository.migrateNodeSet(ctx, migrations[:tenantMigrationVersion-1]); err != nil {
		t.Fatal(err)
	}
	seed, err := os.ReadFile("testdata/tenant_upgrade_seed_0069.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.raw.Exec(ctx, string(seed)); err != nil {
		t.Fatalf("load 0069 seed: %v", err)
	}
	beforeTables := snapshotTenantTables(t, ctx, repository)
	beforeIndexes := snapshotTenantIndexes(t, ctx, repository)
	beforeForeign := snapshotTenantForeignKeys(t, ctx, repository)
	beforeNotNull := notNullColumns(t, ctx, repository)
	btree, gin := 0, 0
	for _, index := range beforeIndexes {
		if index.btree {
			btree++
		} else {
			gin++
		}
	}
	if len(beforeTables) != 87 || btree != 167 || gin != 3 || len(beforeForeign) != 99 {
		t.Fatalf("schema 0069 has %d tables, %d btree and %d other indexes, %d foreign keys; want 87, 167, 3, 99",
			len(beforeTables), btree, gin, len(beforeForeign))
	}

	// The key rebuild is compared through 0096: 0097 rewrites the counter
	// tables (BIGINT), drops a duplicate index and renames the foreign keys
	// onto node_provider_mailboxes on purpose.
	if err := repository.migrateNodeSet(ctx, migrations[:countersBigintVersion-1]); err != nil {
		t.Fatal(err)
	}
	afterTables := snapshotTenantTables(t, ctx, repository)
	for name, old := range beforeTables {
		current := afterTables[name]
		if current.count != old.count || current.filenode != old.filenode {
			t.Errorf("%s: rows %d -> %d, relfilenode %d -> %d; the key rebuild must keep the heap", name, old.count, current.count, old.filenode, current.filenode)
		}
	}
	afterNotNull := notNullColumns(t, ctx, repository)
	for column := range beforeNotNull {
		if !afterNotNull[column] {
			t.Errorf("column %s lost NOT NULL when its key was rebuilt", column)
		}
	}
	afterIndexes := snapshotTenantIndexes(t, ctx, repository)
	for name, old := range beforeIndexes {
		current, ok := afterIndexes[name]
		if !ok {
			t.Errorf("index %s on %s is gone; names must survive the rebuild", name, old.table)
			continue
		}
		want := old.definition
		if old.btree {
			want = strings.Replace(old.definition, "USING btree (", "USING btree (tenant_id, ", 1)
		}
		if current.table != old.table || current.definition != want || current.constraint != old.constraint {
			t.Errorf("index %s:\n got %s (constraint %q)\nwant %s (constraint %q)", name, current.definition, current.constraint, want, old.constraint)
		}
	}
	for name, current := range afterIndexes {
		if current.btree && current.leading != "tenant_id" && tenantIndexLeadAllowlist[name].table != current.table {
			t.Errorf("btree index %s on %s leads with %s, want tenant_id", name, current.table, current.leading)
		}
	}
	afterForeign := snapshotTenantForeignKeys(t, ctx, repository)
	for name, old := range beforeForeign {
		current, ok := afterForeign[name]
		if !ok {
			// 0091 dropped it on purpose: an account notice names no mailbox.
			if name == "node_notification_events_account_id_logical_mailbox_fkey" {
				continue
			}
			t.Errorf("foreign key %s on %s is gone", name, old.table)
			continue
		}
		want := strings.Replace(old.definition, "FOREIGN KEY (", "FOREIGN KEY (tenant_id, ", 1)
		want = referencesColumnsPattern.ReplaceAllString(want, "REFERENCES ${1}(tenant_id, ")
		if current.table != old.table || current.definition != want {
			t.Errorf("foreign key %s:\n got %s\nwant %s", name, current.definition, want)
		}
	}
	tenantForeign := map[string]int{}
	for name, current := range afterForeign {
		if current.leading != "tenant_id" || current.referenced != "tenant_id" {
			t.Errorf("foreign key %s on %s is (%s, …) -> (%s, …), want tenant_id leading on both sides", name, current.table, current.leading, current.referenced)
		}
		if _, old := beforeForeign[name]; !old && name == current.table+"_tenant_fk" {
			tenantForeign[current.table]++
		}
	}
	for name := range beforeTables {
		if tenantForeign[name] != 1 {
			t.Errorf("%s has %d tenant foreign keys, want 1", name, tenantForeign[name])
		}
	}
	// 0097 keeps every row and leaves every foreign key tenant-leading.
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for name, current := range snapshotTenantTables(t, ctx, repository) {
		if old, ok := beforeTables[name]; ok && current.count != old.count {
			t.Errorf("%s: rows %d -> %d through 0097", name, old.count, current.count)
		}
	}
	for name, current := range snapshotTenantForeignKeys(t, ctx, repository) {
		if current.leading != "tenant_id" || current.referenced != "tenant_id" {
			t.Errorf("after 0097 foreign key %s on %s is (%s, …) -> (%s, …), want tenant_id leading on both sides", name, current.table, current.leading, current.referenced)
		}
	}
}

func TestLiveOneAccountPerTenant(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	_, err := repository.raw.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", tenant.NewID().String())
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "node_account_singleton" {
		t.Fatalf("second account in the installation tenant = %v, want 23505 on node_account_singleton", err)
	}
	// Another tenant holds its own single account, even with the same account ID.
	hosted := tenant.NewID().String()
	if _, err := repository.raw.Exec(ctx, "INSERT INTO node_tenants(tenant_id, origin) VALUES($1, 'https://b.tail0000.ts.net:443')", hosted); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.raw.Exec(ctx, "INSERT INTO node_accounts(tenant_id, id) VALUES($1, $2)", hosted, liveAccount.String()); err != nil {
		t.Fatalf("first account in a second tenant: %v", err)
	}
	_, err = repository.raw.Exec(ctx, "INSERT INTO node_accounts(tenant_id, id) VALUES($1, $2)", hosted, tenant.NewID().String())
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "node_account_singleton" {
		t.Fatalf("second account in the second tenant = %v, want 23505 on node_account_singleton", err)
	}
}

// shimTenantConflictTargets lets current write paths, whose conflict targets
// lead with tenant_id, seed a pre-0070 schema in a legacy upgrade test: it adds
// a constant tenant_id to every table and a tenant-leading copy of every unique
// index. The returned function drops the column (and with it the copies), so
// Migrate then upgrades exactly the legacy schema with the seeded rows.
func shimTenantConflictTargets(t *testing.T, ctx context.Context, repository *Repository) func() {
	t.Helper()
	if _, err := repository.raw.Exec(ctx, `DO $$
DECLARE
  table_name text;
  index_row record;
BEGIN
  FOR table_name IN SELECT relname FROM pg_class WHERE relnamespace = current_schema()::regnamespace AND relkind = 'r' AND relname <> 'node_schema_migrations' LOOP
    EXECUTE format('ALTER TABLE %I ADD COLUMN tenant_id uuid NOT NULL DEFAULT ''00000000-0000-4000-8000-000000000071''', table_name);
  END LOOP;
  FOR index_row IN
    SELECT i.indexrelid, pg_get_indexdef(i.indexrelid) AS definition
    FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid JOIN pg_am am ON am.oid = ic.relam
    WHERE ic.relnamespace = current_schema()::regnamespace AND i.indisunique AND am.amname = 'btree'
      AND i.indrelid <> 'node_schema_migrations'::regclass
  LOOP
    EXECUTE replace(regexp_replace(index_row.definition, '^CREATE UNIQUE INDEX \S+ ON ', 'CREATE UNIQUE INDEX plainpost_shim_' || index_row.indexrelid || ' ON '),
      ' USING btree (', ' USING btree (tenant_id, ');
  END LOOP;
END
$$`); err != nil {
		t.Fatalf("shim tenant conflict targets: %v", err)
	}
	return func() {
		t.Helper()
		if _, err := repository.raw.Exec(ctx, `DO $$
DECLARE
  table_name text;
BEGIN
  FOR table_name IN SELECT c.relname FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
    WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind = 'r' AND a.attname = 'tenant_id' AND NOT a.attisdropped LOOP
    EXECUTE format('ALTER TABLE %I DROP COLUMN tenant_id', table_name);
  END LOOP;
END
$$`); err != nil {
			t.Fatalf("remove tenant conflict target shim: %v", err)
		}
	}
}

// TestLiveReadyReportsA0069LedgerAsBehind: a database a pre-tenancy binary
// migrated (schema 0069, a ledger without the expand column) is reported as
// behind, and Ready writes nothing to it.
func TestLiveReadyReportsA0069LedgerAsBehind(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	migrations := embeddedMigrationsForTest(t)
	if err := repository.migrateNodeSet(ctx, migrations[:tenantMigrationVersion-1]); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.raw.Exec(ctx, "ALTER TABLE node_schema_migrations DROP COLUMN expand"); err != nil {
		t.Fatal(err)
	}
	err := repository.Ready(ctx)
	if !errors.Is(err, ErrSchemaBehind) || err.Error() != ErrSchemaBehind.Error() {
		t.Fatalf("Ready() on a 0069 ledger = %v, want %v", err, ErrSchemaBehind)
	}
	var expand, entries int
	if err := repository.raw.QueryRow(ctx, "SELECT count(*) FROM pg_attribute WHERE attrelid = 'node_schema_migrations'::regclass AND attname = 'expand' AND NOT attisdropped").Scan(&expand); err != nil {
		t.Fatal(err)
	}
	if err := repository.raw.QueryRow(ctx, "SELECT count(*) FROM node_schema_migrations").Scan(&entries); err != nil {
		t.Fatal(err)
	}
	if expand != 0 || entries != tenantMigrationVersion-1 {
		t.Fatalf("Ready() changed the 0069 ledger: expand column %d, %d entries", expand, entries)
	}
}
