package postgres

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
)

// NewAttachmentRepository retains PostgreSQL-pool ownership inside the node
// repository while assembling Task 6's one production attachment module.
// Callers supply only the existing secret-store, Task 5 PartSource adapter,
// configured BlobStore, and bounded quota. The ledger's detached cleanup keeps
// ctx's tenant (context.WithoutCancel(ctx)).
func (r *Repository) NewAttachmentRepository(ctx context.Context, store secrets.SecretStore, source attachment.PartSource, blobs attachment.BlobStore, quotaBytes uint64) (*attachment.Repository, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("node attachment database is unavailable")
	}
	return attachment.NewPostgresRepository(ctx, r.pool, store, source, blobs, quotaBytes)
}
