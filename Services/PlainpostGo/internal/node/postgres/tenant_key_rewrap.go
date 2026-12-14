package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

var (
	_ tenantkeys.WrappedKeyReplacer = (*Repository)(nil)
	_ tenantkeys.WrappedKeyRotator  = (*Repository)(nil)
)

// ReplaceTenantKey stores rewrapped, one of the context's tenant's data keys
// wrapped again under a newer Transit key version, in place of old, which the
// row must still hold as its current or its previous key, and only while it
// is not destroyed (tenantkeys.ErrConflict otherwise). The Transit key name,
// the data keys and their versions are unchanged (SEC-5's rewrap).
func (r *Repository) ReplaceTenantKey(ctx context.Context, old, rewrapped string) error {
	tag, err := r.pool.Exec(ctx, `UPDATE node_tenant_keys SET
  wrapped_key = CASE WHEN wrapped_key = $1 THEN $2 ELSE wrapped_key END,
  previous_wrapped_key = CASE WHEN previous_wrapped_key = $1 THEN $2 ELSE previous_wrapped_key END
WHERE tenant_id = plainpost_current_tenant() AND (wrapped_key = $1 OR previous_wrapped_key = $1) AND destroyed_at IS NULL`, old, rewrapped)
	if err != nil {
		return fmt.Errorf("replace tenant key: %w", normalizeNodeError(err))
	}
	if tag.RowsAffected() != 1 {
		return tenantkeys.ErrConflict
	}
	return nil
}

// RotateTenantKey makes next, a new data key wrapped for nextVersion, the
// context's tenant's current key and keeps the current one as the previous
// key, only while the row still holds current at currentVersion, holds no
// previous key and is not destroyed (tenantkeys.ErrConflict otherwise).
// rotated_at takes the database clock. A malformed key wraps
// tenantkeys.ErrCorrupt.
func (r *Repository) RotateTenantKey(ctx context.Context, current string, currentVersion uint64, next string, nextVersion uint64) error {
	if nextVersion <= currentVersion {
		return fmt.Errorf("rotate tenant key: the new version must follow the current one: %w", tenantkeys.ErrCorrupt)
	}
	tag, err := r.pool.Exec(ctx, `UPDATE node_tenant_keys SET
  previous_wrapped_key = wrapped_key, previous_key_version = key_version,
  wrapped_key = $3, key_version = $4, rotated_at = clock_timestamp()
WHERE tenant_id = plainpost_current_tenant() AND wrapped_key = $1 AND key_version = $2
  AND previous_wrapped_key IS NULL AND destroyed_at IS NULL`, current, currentVersion, next, nextVersion)
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "23514" {
			return fmt.Errorf("rotate tenant key: refused (SQLSTATE %s): %w", pgError.Code, tenantkeys.ErrCorrupt)
		}
		return fmt.Errorf("rotate tenant key: %w", normalizeNodeError(err))
	}
	if tag.RowsAffected() != 1 {
		return tenantkeys.ErrConflict
	}
	return nil
}

// RetirePreviousTenantKey drops the context's tenant's previous data key,
// only while the current key is at version and the previous one is previous
// (tenantkeys.ErrConflict otherwise).
func (r *Repository) RetirePreviousTenantKey(ctx context.Context, version uint64, previous string) error {
	tag, err := r.pool.Exec(ctx, `UPDATE node_tenant_keys SET previous_wrapped_key = NULL, previous_key_version = NULL
WHERE tenant_id = plainpost_current_tenant() AND key_version = $1 AND previous_wrapped_key = $2 AND destroyed_at IS NULL`, version, previous)
	if err != nil {
		return fmt.Errorf("retire previous tenant key: %w", normalizeNodeError(err))
	}
	if tag.RowsAffected() != 1 {
		return tenantkeys.ErrConflict
	}
	return nil
}
