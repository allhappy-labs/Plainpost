package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// numericColumnAllowlist is every NUMERIC column the Node schema may keep
// (0097): account-trust epochs and signed-request sequences, whose wire
// contracts admit the full UInt64 range and which are never range-scanned.
// Every other unsigned counter is BIGINT, because under row-level security
// only a LEAKPROOF comparison is an index condition and the numeric
// comparisons are not.
var numericColumnAllowlist = map[string]bool{
	"node_calendar_disconnect.trust_epoch":            true,
	"node_calendar_setup.trust_epoch":                 true,
	"node_client_sequences.last_sequence":             true,
	"node_client_sequences.trust_epoch":               true,
	"node_notification_policy_operations.trust_epoch": true,
	"node_operations.signer_trust_epoch":              true,
}

func TestLiveTenantCatalogCountersAreBigint(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := repository.raw.Query(ctx, `SELECT c.relname || '.' || a.attname FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind IN ('r','p') AND a.attnum > 0 AND NOT a.attisdropped AND a.atttypid = 'numeric'::regtype
ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	columns, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, column := range columns {
		seen[column] = true
		if !numericColumnAllowlist[column] {
			t.Errorf("%s is NUMERIC; a Node counter must be BIGINT so its comparisons can be index conditions under RLS", column)
		}
	}
	for column := range numericColumnAllowlist {
		if !seen[column] {
			t.Errorf("allowlisted NUMERIC column %s is missing; drop it from the allowlist", column)
		}
	}
	var leakproof bool
	if err := repository.raw.QueryRow(ctx, "SELECT bool_and(proleakproof) FROM pg_proc WHERE oid IN ('int8lt'::regproc, 'int8le'::regproc, 'int8gt'::regproc, 'int8ge'::regproc, 'int8eq'::regproc)").Scan(&leakproof); err != nil {
		t.Fatal(err)
	}
	if !leakproof {
		t.Fatal("the int8 comparison functions are not LEAKPROOF on this server")
	}
}

// TestLiveRuntimeRangeReadsUseIndexConditions plans the hot revision range
// reads as the runtime role, under row-level security with a tenant set, and
// requires the revision predicates in the index condition: a numeric (not
// LEAKPROOF) comparison would be a filter after reading the account's whole
// change log.
func TestLiveRuntimeRangeReadsUseIndexConditions(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	cases := []struct {
		name      string
		statement string
		index     string
		want      []string
	}{
		{"deltas", clientProjectionDeltasSQL, "node_projection_changes_pkey", []string{"revision > $2", "revision <= $3"}},
		{"committed changes", "SELECT ordinal FROM node_projection_changes WHERE account_id=$1 AND revision=$2 ORDER BY ordinal", "node_projection_changes_pkey", []string{"revision = $2"}},
		{"outbox", "SELECT cursor FROM node_projection_outbox WHERE account_id=$1 AND revision=$2", "node_projection_outbox_pkey", []string{"revision = $2"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tx, err := f.runtime.raw.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			for _, setting := range []string{
				fmt.Sprintf("SET LOCAL plainpost.tenant_id = '%s'", f.a.record.ID),
				// The tables are nearly empty; the plan shape, not the
				// planner's choice of scan, is under test.
				"SET LOCAL enable_seqscan = off",
				"SET LOCAL enable_bitmapscan = off",
			} {
				if _, err := tx.Exec(ctx, setting); err != nil {
					t.Fatal(err)
				}
			}
			// The simple protocol sends the $n placeholders to the server
			// unbound, as EXPLAIN (GENERIC_PLAN) wants them.
			results, err := tx.Conn().PgConn().Exec(ctx, "EXPLAIN (GENERIC_PLAN, COSTS OFF) "+c.statement).ReadAll()
			if err != nil {
				t.Fatal(err)
			}
			var lines []string
			for _, row := range results[0].Rows {
				lines = append(lines, string(row[0]))
			}
			plan := strings.Join(lines, "\n")
			var condition string
			for index, line := range lines {
				if strings.Contains(line, " Scan using "+c.index+" ") && index+1 < len(lines) && strings.Contains(lines[index+1], "Index Cond:") {
					condition = lines[index+1]
				}
			}
			if condition == "" {
				t.Fatalf("no index scan on %s:\n%s", c.index, plan)
			}
			for _, want := range c.want {
				if !strings.Contains(condition, want) {
					t.Errorf("index condition %q lacks %q:\n%s", strings.TrimSpace(condition), want, plan)
				}
			}
		})
	}
}
