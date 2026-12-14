package postgres

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// TestLiveEveryTenantAccountTableHasItsDependencyStatistic: migration 0096
// gives every table with tenant_id and account_id a functional-dependency
// statistic on the pair, so the planner does not multiply the two
// selectivities (one row per account at a few hundred tenants).
func TestLiveEveryTenantAccountTableHasItsDependencyStatistic(t *testing.T) {
	_, schema := liveSchema(t)
	ctx := context.Background()
	owner := openLiveSchemaRepository(t, schema, tenant.Multi, nil)
	if err := owner.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	rows, err := owner.raw.Query(ctx, `
SELECT c.relname, s.stxname IS NOT NULL AND s.stxkind = '{f}'::"char"[]
FROM pg_class AS c
LEFT JOIN pg_statistic_ext AS s ON s.stxrelid = c.oid AND s.stxname = c.relname || '_tenant_account'
WHERE c.relnamespace = to_regnamespace($1) AND c.relkind = 'r' AND c.relname LIKE 'node\_%'
  AND EXISTS (SELECT 1 FROM pg_attribute AS a WHERE a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped)
  AND EXISTS (SELECT 1 FROM pg_attribute AS a WHERE a.attrelid = c.oid AND a.attname = 'account_id' AND NOT a.attisdropped)
ORDER BY c.relname`, schema)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	tables := 0
	for rows.Next() {
		var name string
		var has bool
		if err := rows.Scan(&name, &has); err != nil {
			t.Fatal(err)
		}
		tables++
		if !has {
			t.Errorf("%s has no (tenant_id, account_id) dependency statistic", name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// node_messages, node_memberships and the other per-account tables.
	if tables < 50 {
		t.Fatalf("found %d tenant/account tables, want the whole schema", tables)
	}
}
