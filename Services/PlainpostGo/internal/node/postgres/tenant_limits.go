package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// tenantLimitsColumn is node_tenants.limits (0108): the document's members,
// each omitted when absent.
type tenantLimitsColumn struct {
	DailyDownloadMB      int `json:"dailyDownloadMB,omitempty"`
	Mailboxes            int `json:"mailboxes,omitempty"`
	RecipientsPerMessage int `json:"recipientsPerMessage,omitempty"`
	ScheduledSendsPerDay int `json:"scheduledSendsPerDay,omitempty"`
}

// SetTenantLimits stores tenant id's own limits (node-admin.tenant-limits.v1),
// replacing any earlier ones; limits with every field absent clears them, so
// the cell's values apply. It returns ErrTenantNotFound for an unknown tenant
// and the installation tenant, and ErrTenantErasing for an erasing one. The
// caller checks the limits against the cell's ceiling first.
func (r *Repository) SetTenantLimits(ctx context.Context, id tenant.ID, limits tenant.Limits) error {
	if r == nil || r.raw == nil || id.IsZero() || !limits.Valid() {
		return errors.New("set tenant limits: invalid tenant or limits")
	}
	var document any
	if limits != (tenant.Limits{}) {
		encoded, err := json.Marshal(tenantLimitsColumn{DailyDownloadMB: limits.DailyDownloadMB, Mailboxes: limits.Mailboxes, RecipientsPerMessage: limits.RecipientsPerMessage, ScheduledSendsPerDay: limits.ScheduledSendsPerDay})
		if err != nil {
			return fmt.Errorf("set tenant limits: %w", err)
		}
		document = string(encoded)
	}
	var answer string
	if err := r.raw.QueryRow(ctx, "SELECT plainpost_set_tenant_limits($1, $2::jsonb)", id.String(), document).Scan(&answer); err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "P0001" && pgError.Message == erasingTenantMessage {
			return ErrTenantErasing
		}
		if errors.As(err, &pgError) && pgError.Code == "P0001" && pgError.Message == movingTenantMessage {
			return ErrTenantMoving
		}
		return fmt.Errorf("set tenant limits: %w", normalizeNodeError(err))
	}
	if answer != "set" {
		return ErrTenantNotFound
	}
	return nil
}

// TenantLimits is tenant id's own limits; every field absent when it has
// none (and for an unknown tenant). A stored document this binary cannot read
// is an error, so its readers fall back to the cell's values.
func (r *Repository) TenantLimits(ctx context.Context, id tenant.ID) (tenant.Limits, error) {
	if r == nil || r.raw == nil || id.IsZero() {
		return tenant.Limits{}, errors.New("tenant limits: invalid tenant")
	}
	var document []byte
	if err := r.raw.QueryRow(ctx, "SELECT plainpost_tenant_limits($1)", id.String()).Scan(&document); err != nil {
		return tenant.Limits{}, fmt.Errorf("tenant limits: %w", normalizeNodeError(err))
	}
	return decodeTenantLimitsColumn(document)
}

func decodeTenantLimitsColumn(document []byte) (tenant.Limits, error) {
	if document == nil {
		return tenant.Limits{}, nil
	}
	var column tenantLimitsColumn
	if err := json.Unmarshal(document, &column); err != nil {
		return tenant.Limits{}, errors.New("tenant limits: stored document is unreadable")
	}
	limits := tenant.Limits{Mailboxes: column.Mailboxes, ScheduledSendsPerDay: column.ScheduledSendsPerDay, RecipientsPerMessage: column.RecipientsPerMessage, DailyDownloadMB: column.DailyDownloadMB}
	if !limits.Valid() {
		return tenant.Limits{}, errors.New("tenant limits: stored document is out of bounds")
	}
	return limits, nil
}
