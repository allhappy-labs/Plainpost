package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SetMailboxesPerTenant sets PLAINPOST_NODE_MAILBOXES_PER_TENANT, the most
// provider accounts one tenant may configure (spec §12.5). Zero, the default,
// is no cap, so a self-hosted Node that sets nothing is unchanged. Set it once,
// before the repository serves any tenant.
func (r *Repository) SetMailboxesPerTenant(limit int) {
	if limit < 0 {
		limit = 0
	}
	r.mailboxesPerTenant.Store(int64(limit))
}

// MailboxesPerTenant is the cap SetMailboxesPerTenant set; zero is none. It
// is the cell's: a tenant's own limit (SetTenantLimits) can lower it.
func (r *Repository) MailboxesPerTenant() int {
	return int(r.mailboxesPerTenant.Load())
}

// MailboxLimit is the mailbox cap in force for the context's tenant: the
// cell's, lowered by the tenant's own limit. With no tenant in ctx, or when
// its limits can't be read, it is the cell's: never none where the cell has
// one.
func (r *Repository) MailboxLimit(ctx context.Context) int {
	cell := r.MailboxesPerTenant()
	id, ok := tenant.IDFrom(ctx)
	if !ok {
		return cell
	}
	own, err := r.TenantLimits(ctx, id)
	if err != nil {
		return cell
	}
	return tenant.Cap(own.Mailboxes, cell)
}

// checkMailboxCap refuses, with provider.ErrMailboxLimit, a logical mailbox
// about to become a configured provider account once the tenant holds the cap.
// A mailbox already configured passes, so a new credential for an account
// already on the Node never counts. Otherwise it counts the tenant's enabled
// configurations (row-level security scopes the count to the tenant), and accounts above a lowered cap keep
// running. It runs inside the serializable transaction that configures the
// mailbox, so concurrent adds cannot pass the cap.
//
// Only the paths a user adds an account through call it (provider import,
// Google assignment, a generic session save); claimConfiguredLogicalMailbox,
// which every configuration commit shares, does not, so a path that restores
// accounts the tenant already had stays outside the cap.
func (r *Repository) checkMailboxCap(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) error {
	// The tenant's own limit is read in the transaction, so a lowered one
	// holds from its commit; one that can't be read leaves the cell's.
	var document []byte
	if err := tx.QueryRow(ctx, "SELECT plainpost_tenant_limits(plainpost_current_tenant())").Scan(&document); err != nil {
		return err
	}
	own, err := decodeTenantLimitsColumn(document)
	if err != nil {
		own = tenant.Limits{}
	}
	limit := tenant.Cap(own.Mailboxes, r.MailboxesPerTenant())
	if limit <= 0 {
		return nil
	}
	var configured bool
	var others int
	if err := tx.QueryRow(ctx, `SELECT
		EXISTS(SELECT 1 FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$2 AND enabled),
		(SELECT count(*) FROM node_provider_session_configs WHERE enabled AND NOT (account_id=$1 AND logical_mailbox=$2))`,
		account.String(), logical.Bytes()).Scan(&configured, &others); err != nil {
		return err
	}
	if !configured && others >= limit {
		return provider.ErrMailboxLimit
	}
	return nil
}
