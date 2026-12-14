package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// tenantPolicyExpression is the policy predicate on every tenant table, as
// pg_get_expr renders it.
const tenantPolicyExpression = "(tenant_id = plainpost_current_tenant())"

// tenantDirectoryTables are the only tables without tenant_id and RLS, and
// each must exist.
var tenantDirectoryTables = map[string]bool{"node_schema_migrations": true, "node_restore_generation": true, "node_tenants": true, "node_tenant_runtime_leases": true, "node_tenant_runtime_holders": true, "node_tenant_erasures": true, "node_tenant_erase_schedules": true}

// allowlistedIndex is an index that may lead with a column other than
// tenant_id: the table it must be on and its exact definition, as
// pg_get_indexdef renders it, less the schema qualifier. Pinning the
// definition keeps a later migration from recreating it UNIQUE across
// tenants (a uniqueness oracle between tenants) or widening it.
type allowlistedIndex struct {
	table      string
	definition string
}

// tenantIndexLeadAllowlist names the indexes that may lead with another
// column. node_scheduled_jobs_due_global is the cross-tenant dispatcher index
// (0075).
var tenantIndexLeadAllowlist = map[string]allowlistedIndex{
	"node_scheduled_jobs_due_global": {
		table:      "node_scheduled_jobs",
		definition: "CREATE INDEX node_scheduled_jobs_due_global ON node_scheduled_jobs USING btree (due_at, id) WHERE (state = ANY (ARRAY['scheduled'::text, 'running'::text]))",
	},
	// The due-work dispatcher's own cross-tenant scans (0099).
	"node_scheduled_jobs_running_lease": {
		table:      "node_scheduled_jobs",
		definition: "CREATE INDEX node_scheduled_jobs_running_lease ON node_scheduled_jobs USING btree (lease_until) WHERE (state = 'running'::text)",
	},
	"node_snoozes_finished_recent": {
		table:      "node_snoozes",
		definition: "CREATE INDEX node_snoozes_finished_recent ON node_snoozes USING btree (updated_at) WHERE (state = ANY (ARRAY['returned'::text, 'cancelled'::text, 'failed'::text]))",
	},
	"node_join_offers_due": {
		table:      "node_join_offers",
		definition: "CREATE INDEX node_join_offers_due ON node_join_offers USING btree (expires_at)",
	},
	// The attachment maintenance's due work (0101).
	"node_attachment_blobs_publishing_lease": {
		table:      "node_attachment_blobs",
		definition: "CREATE INDEX node_attachment_blobs_publishing_lease ON node_attachment_blobs USING btree (lease_expires_at) WHERE (state = 'publishing'::text)",
	},
	"node_attachment_blobs_deleting_due": {
		table:      "node_attachment_blobs",
		definition: "CREATE INDEX node_attachment_blobs_deleting_due ON node_attachment_blobs USING btree (delete_after) WHERE (state = 'deleting'::text)",
	},
	"node_attachment_bindings_hydrating_lease": {
		table:      "node_attachment_bindings",
		definition: "CREATE INDEX node_attachment_bindings_hydrating_lease ON node_attachment_bindings USING btree (lease_expires_at) WHERE (state = 'hydrating'::text)",
	},
}

func TestLiveTenantCatalogEveryTableIsolated(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	type tableRow struct {
		oid              uint32
		name             string
		rowSecurity      bool
		forceRowSecurity bool
	}
	rows, err := repository.raw.Query(ctx, `SELECT oid, relname, relrowsecurity, relforcerowsecurity FROM pg_class
WHERE relnamespace = current_schema()::regnamespace AND relkind IN ('r','p') ORDER BY relname`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []tableRow
	for rows.Next() {
		var row tableRow
		if err := rows.Scan(&row.oid, &row.name, &row.rowSecurity, &row.forceRowSecurity); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(tables) < 80 {
		t.Fatalf("schema has %d tables, want the full Node schema", len(tables))
	}
	seenDirectory := map[string]bool{}
	tenantTables := 0
	for _, table := range tables {
		if _, directory := tenantDirectoryTables[table.name]; directory {
			seenDirectory[table.name] = true
			var policies int
			if err := repository.raw.QueryRow(ctx, "SELECT count(*) FROM pg_policy WHERE polrelid = $1", table.oid).Scan(&policies); err != nil {
				t.Fatal(err)
			}
			if table.rowSecurity || table.forceRowSecurity || policies != 0 {
				t.Errorf("directory table %s has row security %t/%t and %d policies, want none", table.name, table.rowSecurity, table.forceRowSecurity, policies)
			}
			continue
		}
		tenantTables++
		var typeName, defaultExpr string
		var notNull bool
		err := repository.raw.QueryRow(ctx, `SELECT format_type(a.atttypid, a.atttypmod), a.attnotnull, coalesce(pg_get_expr(d.adbin, d.adrelid), '')
FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
WHERE a.attrelid = $1 AND a.attname = 'tenant_id' AND NOT a.attisdropped`, table.oid).Scan(&typeName, &notNull, &defaultExpr)
		if errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("table %s has no tenant_id and is not a directory table", table.name)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if typeName != "uuid" || !notNull || defaultExpr != "plainpost_tenant_default()" {
			t.Errorf("%s.tenant_id = %s not null=%t default %q; want uuid NOT NULL DEFAULT plainpost_tenant_default()", table.name, typeName, notNull, defaultExpr)
		}
		if !table.rowSecurity || !table.forceRowSecurity {
			t.Errorf("table %s row security enabled=%t forced=%t; want both", table.name, table.rowSecurity, table.forceRowSecurity)
		}
		assertTenantPolicy(t, ctx, repository, table.oid, table.name)
		assertTenantIndexes(t, ctx, repository, table.oid, table.name)
		assertTenantForeignKeys(t, ctx, repository, table.oid, table.name)
	}
	for name, required := range tenantDirectoryTables {
		if required && !seenDirectory[name] {
			t.Errorf("directory table %s is missing", name)
		}
	}
	if tenantTables < 80 {
		t.Fatalf("schema has %d tenant tables, want the full Node schema", tenantTables)
	}
	for name, want := range tenantIndexLeadAllowlist {
		var on, definition, schema string
		var unique bool
		err := repository.raw.QueryRow(ctx, `SELECT i.indrelid::regclass::text, pg_get_indexdef(i.indexrelid), i.indisunique, current_schema() FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
WHERE c.relnamespace = current_schema()::regnamespace AND c.relname = $1`, name).Scan(&on, &definition, &unique, &schema)
		definition = strings.Replace(definition, " ON "+schema+".", " ON ", 1)
		if err != nil || on != want.table || unique || definition != want.definition {
			t.Errorf("allowlisted index %s is on %q, unique=%t (%v):\n got %s\nwant %s", name, on, unique, err, definition, want.definition)
		}
	}
	// Every reader evaluates the policy, so PUBLIC holds EXECUTE on the tenant
	// function explicitly, even where default privileges revoke it.
	var publicExecute bool
	if err := repository.raw.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_proc p, aclexplode(p.proacl) acl
WHERE p.oid = 'plainpost_current_tenant()'::regprocedure AND acl.grantee = 0 AND acl.privilege_type = 'EXECUTE')`).Scan(&publicExecute); err != nil || !publicExecute {
		t.Errorf("explicit PUBLIC EXECUTE on plainpost_current_tenant() = %t, %v; want granted", publicExecute, err)
	}
	// Trigger functions run as the invoker, so RLS scopes what they read.
	var definers []string
	rows, err = repository.raw.Query(ctx, `SELECT p.proname FROM pg_proc p
WHERE p.prosecdef AND (
  (p.prorettype = 'trigger'::regtype AND p.pronamespace = current_schema()::regnamespace)
  OR p.oid IN (SELECT tg.tgfoid FROM pg_trigger tg JOIN pg_class c ON c.oid = tg.tgrelid
    WHERE c.relnamespace = current_schema()::regnamespace AND NOT tg.tgisinternal))`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		definers = append(definers, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(definers) != 0 {
		t.Errorf("trigger functions %v are SECURITY DEFINER; want invoker so RLS applies", definers)
	}
}

// tenantDefinerFunctions are the only SECURITY DEFINER functions allowed in
// the schema: each runs with the owner's rights and so bypasses RLS and the
// directory's privileges. plainpost_tenant_default is the tenant_id default;
// the rest are the tenant directory (0073, and the tenant admin's record,
// schedule and delete functions of 0079), the tenant runtime leases (0074)
// and their balance check-in (0086),
// the cross-tenant due-job dispatch (0075), the erase saga's receipts
// (0080), the tenant import's guarded inserts and sequence advance
// (0080), and the erase schedule's set, read, cancel and scheduled erase
// (0084), failing sends held across a pause (0090), and the cell-wide
// operational counts for /metrics (0103), and a tenant's own limits, set and
// read (0108).
var tenantDefinerFunctions = map[string]bool{
	"plainpost_tenant_default":        true,
	"plainpost_tenant_by_host":        true,
	"plainpost_tenant_by_id":          true,
	"plainpost_tenant_record_by_host": true,
	"plainpost_tenant_record_by_id":   true,
	"plainpost_create_tenant":         true,
	"plainpost_set_tenant_lifecycle":  true,
	"plainpost_set_tenant_schedule":   true,
	"plainpost_set_tenant_limits":     true,
	// The move hold (0116): the directory's begin, end and read.
	"plainpost_begin_tenant_move":              true,
	"plainpost_end_tenant_move":                true,
	"plainpost_tenant_move":                    true,
	"plainpost_tenant_limits":                  true,
	"plainpost_fail_held_sends":                true,
	"plainpost_tenant_suspended_for_update":    true,
	"plainpost_delete_tenant":                  true,
	"plainpost_claim_tenant_runtimes":          true,
	"plainpost_tenant_runtime_held":            true,
	"plainpost_release_tenant_runtime":         true,
	"plainpost_tenant_runtime_holder":          true,
	"plainpost_tenant_runtime_balance":         true,
	"plainpost_claim_balanced_tenant_runtimes": true,
	"plainpost_due_job_tenants":                true,
	"plainpost_due_work_tenants":               true,
	"plainpost_cell_operational_counts":        true,
	"plainpost_request_tenant_erase":           true,
	"plainpost_confirm_tenant_key_destroyed":   true,
	"plainpost_claim_tenant_erase":             true,
	"plainpost_renew_tenant_erase":             true,
	"plainpost_release_tenant_erase":           true,
	"plainpost_advance_tenant_erase":           true,
	"plainpost_tenant_erasure":                 true,
	"plainpost_tenant_erasures_overdue":        true,
	"plainpost_tenant_erasures_in_phase":       true,
	"plainpost_set_tenant_erase_schedule":      true,
	"plainpost_tenant_erase_schedule":          true,
	"plainpost_cancel_tenant_erase_schedule":   true,
	"plainpost_request_scheduled_tenant_erase": true,
	"plainpost_restore_tenant_rows":            true,
	"plainpost_advance_tenant_sequence":        true,
	"plainpost_create_restored_tenant":         true,
}

// TestLiveTenantCatalogDefinersAndViews: a view runs with its
// owner's rights unless it is security_invoker, and a materialized view holds
// its own copy of the rows, so either would read past RLS. SECURITY DEFINER
// functions are allowlisted by name, pin their search_path, and are not
// executable by PUBLIC.
func TestLiveTenantCatalogDefinersAndViews(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := repository.raw.Query(ctx, `SELECT c.relname, c.relkind::text,
  coalesce(c.reloptions @> ARRAY['security_invoker=true'] OR c.reloptions @> ARRAY['security_invoker=on'], false)
FROM pg_class c WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind IN ('v','m') ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name, kind string
		var invoker bool
		if err := rows.Scan(&name, &kind, &invoker); err != nil {
			t.Fatal(err)
		}
		if kind == "m" || !invoker {
			t.Errorf("relation %s (relkind %s, security_invoker=%t) would read tenant rows past RLS; use a security_invoker view or none", name, kind, invoker)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows, err = repository.raw.Query(ctx, `SELECT p.proname,
  coalesce(EXISTS (SELECT 1 FROM unnest(p.proconfig) AS setting WHERE setting LIKE 'search_path=%'), false),
  has_function_privilege('public', p.oid, 'EXECUTE')
FROM pg_proc p WHERE p.pronamespace = current_schema()::regnamespace AND p.prosecdef ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for rows.Next() {
		var name string
		var pinned, public bool
		if err := rows.Scan(&name, &pinned, &public); err != nil {
			t.Fatal(err)
		}
		seen[name] = true
		if !tenantDefinerFunctions[name] {
			t.Errorf("function %s is SECURITY DEFINER and not in the allowlist %v", name, tenantDefinerFunctions)
		}
		if !pinned {
			t.Errorf("SECURITY DEFINER function %s does not pin its search_path", name)
		}
		if public {
			t.Errorf("PUBLIC may execute SECURITY DEFINER function %s", name)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for name := range tenantDefinerFunctions {
		if !seen[name] {
			t.Errorf("allowlisted SECURITY DEFINER function %s is missing", name)
		}
	}
	var installationPublic bool
	if err := repository.raw.QueryRow(ctx, "SELECT has_function_privilege('public', 'plainpost_installation_tenant()'::regprocedure, 'EXECUTE')").Scan(&installationPublic); err != nil || installationPublic {
		t.Errorf("PUBLIC EXECUTE on plainpost_installation_tenant() = %t, %v; want revoked", installationPublic, err)
	}
}

func assertTenantPolicy(t *testing.T, ctx context.Context, repository *Repository, oid uint32, table string) {
	t.Helper()
	rows, err := repository.raw.Query(ctx, `SELECT polname, polpermissive, polcmd::text,
  array(SELECT CASE WHEN role = 0 THEN 'public' ELSE role::regrole::text END FROM unnest(polroles) AS role ORDER BY 1),
  coalesce(pg_get_expr(polqual, polrelid), ''), coalesce(pg_get_expr(polwithcheck, polrelid), '')
FROM pg_policy WHERE polrelid = $1 ORDER BY polname`, oid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		var name, command, qual, check string
		var permissive bool
		var roles []string
		if err := rows.Scan(&name, &permissive, &command, &roles, &qual, &check); err != nil {
			t.Fatal(err)
		}
		if name != "tenant_isolation" || !permissive || command != "*" || len(roles) != 1 || roles[0] != "public" || qual != tenantPolicyExpression || check != tenantPolicyExpression {
			t.Errorf("%s policy = %s permissive=%t cmd=%s roles=%v using %q check %q; want tenant_isolation permissive * {public} %s", table, name, permissive, command, roles, qual, check, tenantPolicyExpression)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("%s has %d policies, want exactly tenant_isolation", table, count)
	}
}

func assertTenantIndexes(t *testing.T, ctx context.Context, repository *Repository, oid uint32, table string) {
	t.Helper()
	rows, err := repository.raw.Query(ctx, `SELECT ic.relname, i.indisprimary, i.indisunique, am.amname,
  coalesce((SELECT attname FROM pg_attribute WHERE attrelid = i.indrelid AND attnum = i.indkey[0]), '')
FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid JOIN pg_am am ON am.oid = ic.relam
WHERE i.indrelid = $1`, oid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	hasPrimary := false
	for rows.Next() {
		var name, method, first string
		var primary, unique bool
		if err := rows.Scan(&name, &primary, &unique, &method, &first); err != nil {
			t.Fatal(err)
		}
		hasPrimary = hasPrimary || primary
		if (primary || unique || method == "btree") && first != "tenant_id" && tenantIndexLeadAllowlist[name].table != table {
			t.Errorf("%s index %s (%s, primary=%t unique=%t) leads with %q, want tenant_id", table, name, method, primary, unique, first)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !hasPrimary {
		t.Errorf("%s has no primary key", table)
	}
}

func assertTenantForeignKeys(t *testing.T, ctx context.Context, repository *Repository, oid uint32, table string) {
	t.Helper()
	rows, err := repository.raw.Query(ctx, `SELECT con.conname, con.confrelid::regclass::text, con.confdeltype::text, array_length(con.conkey, 1),
  (SELECT attname FROM pg_attribute WHERE attrelid = con.conrelid AND attnum = con.conkey[1]),
  (SELECT attname FROM pg_attribute WHERE attrelid = con.confrelid AND attnum = con.confkey[1])
FROM pg_constraint con WHERE con.contype = 'f' AND con.conrelid = $1`, oid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	directoryKeys := 0
	for rows.Next() {
		var name, referenced, onDelete, first, referencedFirst string
		var columns int
		if err := rows.Scan(&name, &referenced, &onDelete, &columns, &first, &referencedFirst); err != nil {
			t.Fatal(err)
		}
		if first != "tenant_id" || referencedFirst != "tenant_id" {
			t.Errorf("%s foreign key %s is (%s, ...) REFERENCES %s(%s, ...); want tenant_id first on both sides", table, name, first, referenced, referencedFirst)
		}
		if referenced == "node_tenants" {
			directoryKeys++
			if columns != 1 || onDelete != "c" {
				t.Errorf("%s directory key %s has %d columns, on delete %s; want (tenant_id) ON DELETE CASCADE", table, name, columns, onDelete)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if directoryKeys != 1 {
		t.Errorf("%s has %d foreign keys to node_tenants, want 1", table, directoryKeys)
	}
}

// liveOwnerRoleRepository opens a single-mode repository whose session role is
// a fresh NOSUPERUSER NOBYPASSRLS role that owns a fresh schema: the self-host
// shape, where the Node role owns the tables and FORCE ROW LEVEL SECURITY is
// what subjects it to the policies. maxConns 1 pins every statement to one
// pooled connection. The repository is migrated.
func liveOwnerRoleRepository(t *testing.T, maxConns int32) *Repository {
	t.Helper()
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	var superuser bool
	if err := admin.QueryRow(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&superuser); err != nil {
		t.Fatal(err)
	}
	if !superuser {
		t.Skip("the owner-role fixture needs a superuser TEST_POSTGRES_URL to create its role")
	}
	suffix := time.Now().UnixNano()
	role := fmt.Sprintf("node_rls_owner_%d", suffix)
	schema := fmt.Sprintf("node_rls_%d", suffix)
	if _, err := admin.Exec(ctx, "CREATE ROLE "+role+" NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		_, _ = admin.Exec(context.Background(), "DROP OWNED BY "+role)
		_, _ = admin.Exec(context.Background(), "DROP ROLE IF EXISTS "+role)
	})
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema+" AUTHORIZATION "+role); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["role"] = role
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		processOperationLeaseOwners.reset()
	})
	repository := withLiveSealer(newRepository(pool, tenant.Single))
	var currentUser string
	var bypass bool
	if err := repository.raw.QueryRow(ctx, "SELECT current_user, rolbypassrls OR rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&currentUser, &bypass); err != nil || currentUser != role || bypass {
		t.Fatalf("session role = %q bypass=%t err=%v; want %s without bypass", currentUser, bypass, err, role)
	}
	if err := repository.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() as the non-bypass owner = %v", err)
	}
	return repository
}

func TestLiveReusedConnectionSeesNoRowsNotAnError(t *testing.T) {
	repository := liveOwnerRoleRepository(t, 1)
	ctx := context.Background()
	var before int32
	if err := repository.raw.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	logical := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "rls-message", "rls-thread", "rls-raw", "rls", 0)); err != nil {
		t.Fatal(err)
	}
	var tenantCount int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_messages").Scan(&tenantCount); err != nil || tenantCount != 1 {
		t.Fatalf("tenant count of node_messages = %d, %v; want 1", tenantCount, err)
	}
	// The same pooled connection, after the tenant transactions ended: the
	// setting is gone, so the policies match no row and refuse every insert.
	var after int32
	var setting *string
	var raw int
	if err := repository.raw.QueryRow(ctx, "SELECT pg_backend_pid(), current_setting('plainpost.tenant_id', true)").Scan(&after, &setting); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("backend pid %d after seeding, want the reused connection %d", after, before)
	}
	if setting != nil && *setting != "" {
		t.Fatalf("plainpost.tenant_id = %q on the reused connection, want unset", *setting)
	}
	if err := repository.raw.QueryRow(ctx, "SELECT count(*) FROM node_messages").Scan(&raw); err != nil || raw != 0 {
		t.Fatalf("raw count of node_messages = %d, %v; want 0 and no error", raw, err)
	}
	_, err := repository.raw.Exec(ctx, "INSERT INTO node_accounts (id) VALUES ($1)", mustAccountID("00000000-0000-0000-0000-000000000002").String())
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) || pgError.Code != "42501" {
		t.Fatalf("raw INSERT INTO node_accounts = %v, want SQLSTATE 42501", err)
	}
}

func TestLiveSingleModeOwnerRoleRunsUnderForcedRLS(t *testing.T) {
	repository := liveOwnerRoleRepository(t, 0)
	ctx := context.Background()
	var active bool
	if err := repository.raw.QueryRow(ctx, "SELECT row_security_active('node_messages')").Scan(&active); err != nil || !active {
		t.Fatalf("row security active for the owner role = %t, %v; want true", active, err)
	}
	if err := repository.EnsureAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	logical := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, testDelta(logical, 1, "owner-message", "owner-thread", "owner-raw", "owner body", 0)); err != nil {
		t.Fatal(err)
	}
	message, err := repository.ReadMessage(ctx, liveAccount, "owner-message")
	if err != nil || message.Body != "owner body" || message.ThreadID != "owner-thread" {
		t.Fatalf("ReadMessage() = %+v, %v; want the committed message", message, err)
	}
	content := bytes.Repeat([]byte("owner draft "), 64)
	key := DraftUploadKey{Digest: sha256.Sum256(content), TotalBytes: int64(len(content))}
	now := time.Now().UTC()
	received, err := repository.PutDraftUploadChunk(ctx, liveAccount, key, 0, content, now)
	if err != nil || received != key.TotalBytes {
		t.Fatalf("PutDraftUploadChunk() = %d, %v; want %d", received, err, key.TotalBytes)
	}
	got, err := repository.ReadDraftUploadContent(ctx, liveAccount, key.Digest, key.TotalBytes, now)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("ReadDraftUploadContent() = %d bytes, %v; want the uploaded bytes", len(got), err)
	}
}

// TestLiveSingleModeMigrationSeesInstallationTenantRows runs a later data
// migration as the non-bypass owner: the runner sets the installation tenant
// in the migration transaction, so the migration sees the tenant's rows.
func TestLiveSingleModeMigrationSeesInstallationTenantRows(t *testing.T) {
	repository := liveOwnerRoleRepository(t, 0)
	ctx := context.Background()
	if err := repository.EnsureAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	migrations := embeddedMigrationsForTest(t)
	contents := []byte(`DO $$
BEGIN
  IF (SELECT count(*) FROM node_accounts) <> 1 THEN
    RAISE EXCEPTION 'plainpost test: migration sees % accounts', (SELECT count(*) FROM node_accounts);
  END IF;
END
$$;
UPDATE node_accounts SET id = id;`)
	probe := nodeMigration{version: len(migrations) + 1, name: fmt.Sprintf("%04d_rls_probe.sql", len(migrations)+1), contents: contents, checksum: sha256.Sum256(contents)}
	if err := repository.migrateNodeSet(ctx, append(migrations, probe)); err != nil {
		t.Fatalf("data migration as the non-bypass owner = %v", err)
	}
}

// TenantTables is every table but the directory tables, each once, and
// every table follows the tables its foreign keys reference.
func TestLiveTenantTablesAreTheCatalogsInReferenceOrder(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	tables, err := repository.TenantTables(ctx)
	if err != nil {
		t.Fatal(err)
	}
	position := map[string]int{}
	for index, table := range tables {
		if _, twice := position[table]; twice {
			t.Fatalf("TenantTables lists %s twice", table)
		}
		position[table] = index
	}
	rows, err := repository.raw.Query(ctx, `SELECT relname FROM pg_class
WHERE relnamespace = current_schema()::regnamespace AND relkind IN ('r','p') ORDER BY relname`)
	if err != nil {
		t.Fatal(err)
	}
	catalog := 0
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		_, listed := position[name]
		if _, directory := tenantDirectoryTables[name]; directory == listed {
			t.Errorf("table %s: directory=%t, listed by TenantTables=%t", name, directory, listed)
		}
		if !tenantDirectoryTables[name] {
			catalog++
		}
	}
	rows.Close()
	if catalog != len(tables) || len(tables) < 88 {
		t.Fatalf("TenantTables has %d tables, the catalog %d tenant tables", len(tables), catalog)
	}
	edges, err := repository.raw.Query(ctx, `SELECT child.relname, parent.relname FROM pg_constraint con
JOIN pg_class child ON child.oid = con.conrelid JOIN pg_class parent ON parent.oid = con.confrelid
WHERE con.contype = 'f' AND con.conrelid <> con.confrelid AND child.relnamespace = current_schema()::regnamespace`)
	if err != nil {
		t.Fatal(err)
	}
	defer edges.Close()
	checked := 0
	for edges.Next() {
		var child, parent string
		if err := edges.Scan(&child, &parent); err != nil {
			t.Fatal(err)
		}
		if tenantDirectoryTables[parent] {
			continue
		}
		checked++
		if position[parent] >= position[child] {
			t.Errorf("%s (at %d) references %s (at %d), which does not precede it", child, position[child], parent, position[parent])
		}
	}
	if checked < 50 {
		t.Fatalf("only %d references between tenant tables; the order check proves little", checked)
	}
}

// cellWideCountFunctions read every tenant's rows on purpose and return
// counts only, no tenant ID or row (each is also a SECURITY DEFINER function
// in tenantDefinerFunctions). They are the only exceptions to
// TestLiveTenantCatalogFunctionsNameTheTenant.
var cellWideCountFunctions = map[string]string{
	"plainpost_cell_operational_counts(timestamp with time zone)": "OPS-6: the multi-mode /metrics gauges, summed over the cell (0103)",
}

// A function that reads or writes a tenant table by anything less than the
// tenant is confined only by row-level security, which neither the BYPASSRLS
// migrator nor an owner's cascade is under: every statement names tenant_id.
// Checked per function: a new function with no tenant_id at all fails here.
func TestLiveTenantCatalogFunctionsNameTheTenant(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := repository.raw.Query(ctx, `SELECT p.oid::regprocedure::text FROM pg_proc p
WHERE p.pronamespace = current_schema()::regnamespace AND p.prosrc !~ 'tenant_id'
  AND EXISTS (SELECT 1 FROM pg_class c WHERE c.relnamespace = current_schema()::regnamespace AND c.relrowsecurity
    AND p.prosrc ~ ('\m(FROM|UPDATE|INTO|JOIN)\s+' || c.relname || '\M')) ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var function string
		if err := rows.Scan(&function); err != nil {
			t.Fatal(err)
		}
		if _, cellWide := cellWideCountFunctions[function]; cellWide {
			continue
		}
		t.Errorf("%s addresses a tenant table without tenant_id", function)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
