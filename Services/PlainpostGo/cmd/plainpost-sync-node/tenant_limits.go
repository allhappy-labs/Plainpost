package main

import (
	"context"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// cellLimits is the cell's configured caps as a limits document: every
// tenant's ceiling, and what a tenant with no document of its own runs with
// (crypto and operations hygiene design §2.7).
func cellLimits(cfg config.Config) tenant.Limits {
	return tenant.Limits{
		Mailboxes:            cfg.SendingLimits.MailboxesPerTenant,
		ScheduledSendsPerDay: cfg.SendingLimits.ScheduledSendsPerDay,
		RecipientsPerMessage: cfg.SendingLimits.RecipientsPerMessage,
		DailyDownloadMB:      int(cfg.TenantDailyDownloadBudget >> 20),
	}
}

// tenantLimitsTTL is how long a tenant node runs on the limits it last read:
// a document Sync Control sets applies within it, with no restart.
const tenantLimitsTTL = 5 * time.Second

// tenantLimitsReadTimeout bounds one read of them; a read that fails keeps
// what was read last.
const tenantLimitsReadTimeout = 2 * time.Second

// tenantLimitsCache reads one tenant's own limits (the repository's
// TenantLimits) at most once per ttl. A read that fails keeps the last good
// value, or, with none, every field absent: the cell's values, never none.
type tenantLimitsCache struct {
	read func(context.Context, tenant.ID) (tenant.Limits, error)
	id   tenant.ID
	ttl  time.Duration
	now  func() time.Time

	mu     sync.Mutex
	readAt time.Time
	value  tenant.Limits
}

func newTenantLimitsCache(read func(context.Context, tenant.ID) (tenant.Limits, error), id tenant.ID) *tenantLimitsCache {
	return &tenantLimitsCache{read: read, id: id, ttl: tenantLimitsTTL, now: time.Now}
}

// Limits is the tenant's own limits as last read.
func (c *tenantLimitsCache) Limits(ctx context.Context) tenant.Limits {
	if c == nil || c.read == nil {
		return tenant.Limits{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if !c.readAt.IsZero() && now.Sub(c.readAt) < c.ttl {
		return c.value
	}
	// Bounded, as every caller of the tenant's caps waits on it.
	readCtx, cancel := context.WithTimeout(tenant.WithID(ctx, c.id), tenantLimitsReadTimeout)
	value, err := c.read(readCtx, c.id)
	cancel()
	if err != nil {
		// Tried again within a second, not on every cap a busy tenant reads.
		c.readAt = now.Add(time.Second - c.ttl)
		return c.value
	}
	c.value, c.readAt = value, now
	return value
}

// tenantCap is one cap in force: the cell's, lowered by the tenant's own
// field when own is set. With own nil (single mode) it is the cell's, fixed.
func tenantCap(own func(context.Context) tenant.Limits, field func(tenant.Limits) int, cell int) limit.Cap {
	if own == nil {
		return limit.Fixed(cell)
	}
	return func(ctx context.Context) int { return tenant.Cap(field(own(ctx)), cell) }
}

// tenantDownloadBudget is the tenant-wide daily download budget in force, in
// bytes; nil (the configured budget) with own nil.
func tenantDownloadBudget(own func(context.Context) tenant.Limits, cellBytes uint64) func(context.Context) uint64 {
	if own == nil {
		return nil
	}
	cellMB := int(cellBytes >> 20)
	return func(ctx context.Context) uint64 {
		return uint64(tenant.Cap(own(ctx).DailyDownloadMB, cellMB)) << 20
	}
}
