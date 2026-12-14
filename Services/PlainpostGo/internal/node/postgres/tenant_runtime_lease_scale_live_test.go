package postgres

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// liveScaleTenants is liveLeaseTenants for thousands of tenants: one INSERT
// instead of one CreateTenant each. The lease functions read node_tenants only.
func liveScaleTenants(t *testing.T, count int) *Repository {
	t.Helper()
	_, schema := liveSchema(t)
	ctx := context.Background()
	repository := openLiveSchemaRepository(t, schema, tenant.Multi, nil)
	if err := repository.Migrate(ctx); err != nil {
		t.Fatalf("multi-mode Migrate: %v", err)
	}
	origins := make([]string, 0, count)
	for index := range count {
		origin, err := tenant.CanonicalOrigin(fmt.Sprintf("scale-%d.tail0000.ts.net", index))
		if err != nil {
			t.Fatal(err)
		}
		origins = append(origins, origin)
	}
	if _, err := repository.raw.Exec(ctx, "INSERT INTO node_tenants (tenant_id, origin) SELECT gen_random_uuid(), origin FROM unnest($1::text[]) AS origin", origins); err != nil {
		t.Fatalf("insert tenants: %v", err)
	}
	return repository
}

// staleLeaseStatistics leaves the planner the statistics a live cell has
// between two autoanalyzes: every lease's expires_at is past the newest value
// ANALYZE saw, so `expires_at > now()` is estimated at about one row. holder's
// next round then renews (re-claims) every lease.
func staleLeaseStatistics(t *testing.T, repository *Repository, holder string, count int) {
	t.Helper()
	ctx := context.Background()
	if _, err := repository.raw.Exec(ctx, "UPDATE node_tenant_runtime_leases SET expires_at = now() - interval '1 hour'"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.raw.Exec(ctx, "ANALYZE node_tenant_runtime_leases"); err != nil {
		t.Fatal(err)
	}
	if claims := claimLeases(t, repository, holder, liveLeaseTTL, count); len(claims) != count {
		t.Fatalf("%s re-claimed %d of %d", holder, len(claims), count)
	}
}

func medianDuration(t *testing.T, runs int, call func() error) time.Duration {
	t.Helper()
	durations := make([]time.Duration, 0, runs)
	for range runs {
		started := time.Now()
		if err := call(); err != nil {
			t.Fatal(err)
		}
		durations = append(durations, time.Since(started))
	}
	slices.Sort(durations)
	return durations[len(durations)/2]
}

// The balance read and a lease round stay linear in the cell's tenants with
// the statistics a live cell has (staleLeaseStatistics): at 10,000 tenants, all
// held by one process, both take milliseconds. 0086's balance planned its free
// sample as a nested loop over every tenant x every lease (~3 s here).
// PLAINPOST_LEASE_SCALE_SIZES (comma-separated) measures other sizes and logs
// the timings, for the capacity notes.
func TestLiveTenantRuntimeLeaseRoundIsLinear(t *testing.T) {
	sizes := []int{10000}
	if value := os.Getenv("PLAINPOST_LEASE_SCALE_SIZES"); value != "" {
		sizes = nil
		for field := range strings.SplitSeq(value, ",") {
			size, err := strconv.Atoi(strings.TrimSpace(field))
			if err != nil || size <= 0 {
				t.Fatalf("PLAINPOST_LEASE_SCALE_SIZES: %q", field)
			}
			sizes = append(sizes, size)
		}
	}
	ctx := context.Background()
	for _, size := range sizes {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			repository := liveScaleTenants(t, size)
			const holder = "scale-holder"
			if claims := claimLeases(t, repository, holder, liveLeaseTTL, size); len(claims) != size {
				t.Fatalf("claimed %d of %d", len(claims), size)
			}
			// A cell's leases are renewed every round: churn like a few minutes of it.
			for range 30 {
				claimLeases(t, repository, holder, liveLeaseTTL, 0)
			}
			staleLeaseStatistics(t, repository, holder, size)
			balance := medianDuration(t, 5, func() error {
				got, err := repository.TenantRuntimeBalance(ctx, holder, liveLeaseTTL, true)
				if err == nil && (got.Tenants != int64(size) || got.Held != int64(size) || got.Holders != 1 || len(got.FreeSample) != 0) {
					err = fmt.Errorf("balance = %+v", got)
				}
				return err
			})
			// A renewal round of every lease, as every process runs each round.
			round := medianDuration(t, 5, func() error {
				claims, err := repository.ClaimTenantRuntimes(ctx, holder, "https://"+holder+".cell.test:8443", liveLeaseTTL, 64, nil)
				if err == nil && len(claims) != size {
					err = fmt.Errorf("round returned %d of %d", len(claims), size)
				}
				return err
			})
			var pages int64
			if err := repository.raw.QueryRow(ctx, "SELECT pg_relation_size('node_tenant_runtime_leases') / 8192").Scan(&pages); err != nil {
				t.Fatal(err)
			}
			t.Logf("tenants %d: balance %.1f ms, renewal round %.1f ms, lease table %d pages", size, float64(balance.Microseconds())/1000, float64(round.Microseconds())/1000, pages)
			if balance > time.Second || round > 2*time.Second {
				t.Fatalf("tenants %d: balance %v, round %v: not linear", size, balance, round)
			}
		})
	}
}
