package postgres

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// OnProjectionCommitted sets the function told, after the commit, the tenant
// and account of every mail projection publication (a new projection
// revision). The client API's change feed uses it to answer held delta
// requests. It runs on the committing goroutine, so it must not block. Set it
// before the sync runtime starts; nil clears it.
func (r *Repository) OnProjectionCommitted(notify func(tenant.ID, identity.AccountID)) {
	if r == nil {
		return
	}
	if notify == nil {
		r.projectionCommitted.Store(nil)
		return
	}
	r.projectionCommitted.Store(&notify)
}

// projectionPublished calls the listener for a committed publication; a
// zero revision is a commit that published nothing. The tenant is the one the
// commit ran under (the zero ID before the tenant schema exists).
func (r *Repository) projectionPublished(ctx context.Context, account identity.AccountID, revision uint64) {
	if revision == 0 {
		return
	}
	if notify := r.projectionCommitted.Load(); notify != nil {
		(*notify)(r.tenantOf(ctx), account)
	}
}
