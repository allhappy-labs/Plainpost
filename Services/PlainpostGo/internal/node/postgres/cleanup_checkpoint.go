package postgres

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
)

// NewCleanupCheckpointJournal keeps the PostgreSQL pool private while giving
// startup the one narrow lifecycle dependency it needs. The journal runs on
// context.WithoutCancel(ctx), so it keeps ctx's tenant.
func (r *Repository) NewCleanupCheckpointJournal(ctx context.Context) (lifecycle.Journal, error) {
	if r == nil {
		return nil, lifecycle.ErrUnavailable
	}
	return lifecycle.NewPostgresJournal(ctx, r.pool)
}
