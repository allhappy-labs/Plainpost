package bulkmail

import (
	policy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
)

var (
	_ Store        = (*postgres.Repository)(nil)
	_ ActionStatus = (*postgres.Repository)(nil)
	_ TxRunner     = (*postgres.Repository)(nil)
)

// Capabilities are the features the Node lists while the bulk_mail handler is registered: bulk_mail_intents.v1
// (#46) is a bulk_mail payload of up to 160 KiB naming Node message IDs, the mark_read and mark_unread actions,
// and POST /v1/bulk-mail-jobs/read's per-message outcomes.
var Capabilities = []string{policy.BulkMailIntentsCapability}

type Dependencies struct {
	Repository *postgres.Repository
	Actions    Actions
	Sync       ProviderSync
	Archive    ArchiveEnsurer
}

// Register adds the bulk_mail handler (and its schedule observer, which refuses a payload it
// can't run).
func Register(jobs *scheduler.Registry, deps Dependencies) {
	jobs.Register(&Handler{Store: deps.Repository, Actions: deps.Actions, Status: deps.Repository, Tx: deps.Repository, Sync: deps.Sync, Archive: deps.Archive})
}
