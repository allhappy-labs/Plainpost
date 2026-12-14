package postgres

import (
	"context"
	"fmt"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// NewSecretStore shares the repository pool; callers never receive SQL access.
// A store opened for a context tenant keeps its key state between reads
// while the repository follows the secret-state notices
// (FollowSecretNotices).
func (r *Repository) NewSecretStore(ctx context.Context, source secrets.MasterKeySource, options secrets.StoreOptions) (*secrets.PostgresSecretStore, error) {
	store, err := secrets.NewPostgresSecretStore(ctx, r.pool, source, options)
	if err != nil {
		return nil, err
	}
	if id, ok := tenant.IDFrom(ctx); ok {
		store.SetStateNotices(r.secretNotices, id)
	}
	return store, nil
}

// OpenSecretStoreReadOnly opens existing encrypted state without allowing the
// secret-store constructor to initialize or advance key rotation.
func (r *Repository) OpenSecretStoreReadOnly(ctx context.Context, source secrets.MasterKeySource) (*secrets.PostgresSecretStore, error) {
	return secrets.OpenPostgresSecretStoreReadOnly(ctx, r.pool, source)
}

// SecretKeyStateExists reports whether the context tenant's secret store was
// ever initialized: its node_secret_key_state row exists, so its secrets are
// sealed under some master key.
func (r *Repository) SecretKeyStateExists(ctx context.Context) (bool, error) {
	var exists bool
	if err := r.pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM node_secret_key_state)").Scan(&exists); err != nil {
		return false, fmt.Errorf("read secret key state: %w", normalizeNodeError(err))
	}
	return exists, nil
}
