package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

var _ tenantkeys.WrappedKeyStore = (*Repository)(nil)

// TenantKey returns the context's tenant's wrapped data key, and false when
// it has none.
func (r *Repository) TenantKey(ctx context.Context) (tenantkeys.WrappedKey, bool, error) {
	var key tenantkeys.WrappedKey
	var previous *string
	var previousVersion *uint64
	err := r.pool.QueryRow(ctx, `SELECT transit_key, wrapped_key, key_version, previous_wrapped_key, previous_key_version, created_at, rotated_at, destroyed_at FROM node_tenant_keys
WHERE tenant_id = plainpost_current_tenant()`).Scan(&key.TransitKey, &key.Ciphertext, &key.Version, &previous, &previousVersion, &key.CreatedAt, &key.RotatedAt, &key.DestroyedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return tenantkeys.WrappedKey{}, false, nil
	}
	if err != nil {
		return tenantkeys.WrappedKey{}, false, fmt.Errorf("read tenant key: %w", normalizeNodeError(err))
	}
	if previous != nil && previousVersion != nil {
		key.Previous = &tenantkeys.PreviousWrappedKey{Ciphertext: *previous, Version: *previousVersion}
	}
	return key, true, nil
}

// PutTenantKey stores the context's tenant's wrapped data key unless the
// tenant already has one, which stands. The key must name the tenant's own
// Transit key. Permanent refusals (another tenant's key name, a malformed
// key, a tenant with no directory row) wrap tenantkeys.ErrCorrupt.
func (r *Repository) PutTenantKey(ctx context.Context, key tenantkeys.WrappedKey) error {
	id, ok, err := r.resolveTenant(ctx)
	if err != nil {
		return fmt.Errorf("store tenant key: %w", err)
	}
	if !ok {
		return fmt.Errorf("store tenant key: %w", tenant.ErrNoTenant)
	}
	if key.TransitKey != tenantkeys.TransitKeyName(id) {
		return fmt.Errorf("store tenant key: the key does not name the tenant's Transit key: %w", tenantkeys.ErrCorrupt)
	}
	if _, err := r.pool.Exec(ctx, `INSERT INTO node_tenant_keys (provider, transit_key, wrapped_key) VALUES ('openbao', $1, $2)
ON CONFLICT (tenant_id) DO NOTHING`, key.TransitKey, key.Ciphertext); err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && (pgError.Code == "23503" || pgError.Code == "23514") {
			// A tenant with no directory row, or a malformed key: retrying
			// cannot succeed.
			return fmt.Errorf("store tenant key: refused (SQLSTATE %s): %w", pgError.Code, tenantkeys.ErrCorrupt)
		}
		return fmt.Errorf("store tenant key: %w", normalizeNodeError(err))
	}
	return nil
}

// MarkTenantKeyDestroyed sets the context's tenant's destroyed_at to at,
// keeping an earlier mark. A tenant with no row is a no-op.
func (r *Repository) MarkTenantKeyDestroyed(ctx context.Context, at time.Time) error {
	if _, err := r.pool.Exec(ctx, `UPDATE node_tenant_keys SET destroyed_at = $1
WHERE tenant_id = plainpost_current_tenant() AND destroyed_at IS NULL`, at); err != nil {
		return fmt.Errorf("mark tenant key destroyed: %w", normalizeNodeError(err))
	}
	return nil
}
