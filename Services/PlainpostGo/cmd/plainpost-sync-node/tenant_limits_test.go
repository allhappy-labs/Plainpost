package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// Two tenants on one cell, one with limits of its own: each tenant node's caps
// are the cell's lowered by its own, re-read after tenantLimitsTTL, with no
// restart; a read that fails keeps the last good value, or the cell's.
func TestTenantNodesApplyTheirOwnLimitsUnderTheCell(t *testing.T) {
	tenantA, _ := tenant.ParseID("6f1c2d3e-4a5b-4c6d-8e7f-00000000000a")
	tenantB, _ := tenant.ParseID("6f1c2d3e-4a5b-4c6d-8e7f-00000000000b")
	cfg := config.Config{SendingLimits: config.SendingLimits{ScheduledSendsPerDay: 500, RecipientsPerMessage: 100, MailboxesPerTenant: 10}, TenantDailyDownloadBudget: 1000 << 20}
	stored := map[tenant.ID]tenant.Limits{tenantA: {ScheduledSendsPerDay: 20, RecipientsPerMessage: 5, DailyDownloadMB: 200}}
	var readErr error
	reads := 0
	read := func(ctx context.Context, id tenant.ID) (tenant.Limits, error) {
		reads++
		if got, ok := tenant.IDFrom(ctx); !ok || got != id {
			t.Fatalf("read for %s ran in tenant %s's context", id, got)
		}
		return stored[id], readErr
	}
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	cacheA, cacheB := newTenantLimitsCache(read, tenantA), newTenantLimitsCache(read, tenantB)
	cacheA.now, cacheB.now = clock, clock
	limitsA, limitsB := nodeSendingLimits(cfg, cacheA.Limits), nodeSendingLimits(cfg, cacheB.Limits)
	downloadA, downloadB := tenantDownloadBudget(cacheA.Limits, cfg.TenantDailyDownloadBudget), tenantDownloadBudget(cacheB.Limits, cfg.TenantDailyDownloadBudget)
	ctx := context.Background()
	check := func(step string, sendsA, recipientsA int, downloadMBA uint64) {
		t.Helper()
		if got := limitsA.ScheduledSendsPerDay.At(ctx); got != sendsA {
			t.Fatalf("%s: tenant A sends per day %d, want %d", step, got, sendsA)
		}
		if got := limitsA.RecipientsPerMessage.At(ctx); got != recipientsA {
			t.Fatalf("%s: tenant A recipients %d, want %d", step, got, recipientsA)
		}
		if got := downloadA(ctx); got != downloadMBA<<20 {
			t.Fatalf("%s: tenant A download budget %d MB, want %d", step, got>>20, downloadMBA)
		}
		if limitsB.ScheduledSendsPerDay.At(ctx) != 500 || limitsB.RecipientsPerMessage.At(ctx) != 100 || downloadB(ctx) != 1000<<20 {
			t.Fatalf("%s: tenant B, with no document, does not run on the cell's caps", step)
		}
	}
	check("own limits", 20, 5, 200)
	// A raise above the cell is held to the cell; it applies once the cached read is stale.
	stored[tenantA] = tenant.Limits{ScheduledSendsPerDay: 900, RecipientsPerMessage: 50}
	check("within the TTL", 20, 5, 200)
	now = now.Add(tenantLimitsTTL)
	check("after the TTL", 500, 50, 1000)
	// A failed read keeps what was read last.
	readErr, stored[tenantA] = errors.New("database down"), tenant.Limits{}
	now = now.Add(tenantLimitsTTL)
	check("failed read", 500, 50, 1000)
	if reads == 0 {
		t.Fatal("no limits were read")
	}
	// With no good read at all, a tenant runs on the cell's caps, never none.
	cold := newTenantLimitsCache(read, tenantA)
	if got := nodeSendingLimits(cfg, cold.Limits).ScheduledSendsPerDay.At(ctx); got != 500 {
		t.Fatalf("a tenant whose limits can't be read caps at %d, want the cell's 500", got)
	}
}

func TestSingleModeRunsOnTheConfiguredCaps(t *testing.T) {
	cfg := config.Config{SendingLimits: config.SendingLimits{ScheduledSendsPerDay: 500, RecipientsPerMessage: 100}}
	limits := nodeSendingLimits(cfg, nil)
	if limits.ScheduledSendsPerDay.At(context.Background()) != 500 || limits.RecipientsPerMessage.At(context.Background()) != 100 {
		t.Fatal("single mode lost its configured caps")
	}
	if off := nodeSendingLimits(config.Config{}, nil); off.ScheduledSendsPerDay != nil || off.RecipientsPerMessage != nil {
		t.Fatal("limits off are not off")
	}
	if tenantDownloadBudget(nil, 1<<30) != nil {
		t.Fatal("single mode replaced the configured download budget")
	}
	if got := cellLimits(config.Config{SendingLimits: config.SendingLimits{MailboxesPerTenant: 10}, TenantDailyDownloadBudget: 300 << 20}); got != (tenant.Limits{Mailboxes: 10, DailyDownloadMB: 300}) {
		t.Fatalf("cell limits = %+v", got)
	}
}
