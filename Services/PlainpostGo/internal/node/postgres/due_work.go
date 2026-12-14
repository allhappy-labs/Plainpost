package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/rules"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// DueWorkTenants returns at most limit tenants whose runtime lease holder
// holds, unexpired, and that have background work due at now, each with the
// kinds due (multi mode): the claim predicates of the scheduler, calendar,
// rules, ingest action and bulk action workers and of the notification event
// drain, and the questions of the snooze folder worker, the invitation
// reconciler, the lifecycle worker, the recorded-mutation driver, the trust
// watch's join-offer prune and the search rebuilder (0099), and the
// attachment maintenance's timed work (0101). The answer is in tenant ID
// order, starting after after (zero: from the start) and wrapping around, so
// a caller that continues after the last tenant of a full answer reaches
// every due tenant however many stay due. It needs no tenant in ctx: it
// reads only tenant IDs and kinds, through the SECURITY DEFINER
// plainpost_due_work_tenants (0094, 0099, 0101), on the raw pool, and costs
// what is due rather than what is held. The dispatcher wakes each tenant's
// workers of those kinds, which then claim in the tenant's context.
func (r *Repository) DueWorkTenants(ctx context.Context, holder string, now time.Time, after tenant.ID, limit int) ([]duework.Due, error) {
	if r == nil || r.raw == nil {
		return nil, errors.New("due work tenants: repository is not open")
	}
	if err := validTenantRuntimeHolder(holder); err != nil || now.IsZero() || limit < 1 {
		return nil, errors.New("due work tenants: invalid holder, time or limit")
	}
	now = now.UTC()
	var start *string
	if !after.IsZero() {
		value := after.String()
		start = &value
	}
	rows, err := r.raw.Query(ctx, "SELECT tenant_id::text, work FROM plainpost_due_work_tenants($1, $2, $3, $4, $5::uuid, $6)",
		holder, now, now.Add(-rules.ApplyGrace), calendar.MaxReconcileAttempts, start, limit)
	if err != nil {
		return nil, fmt.Errorf("due work tenants: %w", normalizeNodeError(err))
	}
	due, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (duework.Due, error) {
		var id string
		var work int32
		if err := row.Scan(&id, &work); err != nil {
			return duework.Due{}, err
		}
		parsed, err := tenant.ParseID(id)
		if err != nil {
			return duework.Due{}, err
		}
		return duework.Due{Tenant: parsed, Work: duework.Work(work) & duework.All}, nil
	})
	if err != nil {
		return nil, fmt.Errorf("due work tenants: %w", normalizeNodeError(err))
	}
	return due, nil
}
