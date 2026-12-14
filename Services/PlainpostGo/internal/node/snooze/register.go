package snooze

import (
	"context"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Capabilities go into nodeFeatures() in Task 11, once snooze works end to end.
var Capabilities = []string{"snooze.v1"}

// FolderPass is how often the folder worker runs without a wake signal
// (single mode), and the least time between two passes a dispatcher wake
// starts while a snooze's work stays due.
const FolderPass = 30 * time.Second

// FolderSafety is the folder worker's safety interval in multi mode, where
// the dispatcher wakes it: about every half hour, so the slow sweep (hourly)
// runs about every other one.
const FolderSafety = 30 * time.Minute

// Runtime is the sync runtime as snooze uses it: reconfigured once a new Snoozed folder is
// registered, and asked for a provider sync when a return needs the folder's contents.
type Runtime interface {
	Reconfigure(ctx context.Context, account identity.AccountID) error
	ProviderSync
}

type Dependencies struct {
	Repository *postgres.Repository
	Actions    Actions
	Lane       ingest.MailboxLane
	Runtime    Runtime
	Events     EventPublisher
	Now        func() time.Time
	// NodeDevice is this Node's own device ID for the account (zero while unknown), the author of
	// its reminder records. Without it no record is written.
	NodeDevice func(context.Context, identity.AccountID) identity.DeviceID
}

// Register adds the snooze_return handler and the wake hook, and returns the folder worker
// that the platform's startWorkers runs (`worker.Start(ctx, wake)`).
func Register(jobs *scheduler.Registry, hooks *ingest.Registry, deps Dependencies) *FolderWorker {
	ensurer := &FolderEnsurer{
		Folders: deps.Repository, Lane: deps.Lane, Runtime: deps.Runtime,
		SyncsNewFolders: deps.Repository.SyncsNewProviderMailboxes, Poll: 500 * time.Millisecond, Timeout: 30 * time.Second,
	}
	worker := NewFolderWorker(deps.Repository, ensurer, deps.Actions, deps.Repository, deps.Repository)
	worker.Status, worker.Now = deps.Repository, deps.Now
	jobs.Register(&ReturnHandler{
		Snoozes: deps.Repository, Folders: deps.Repository, Actions: deps.Actions, Status: deps.Repository, Tx: deps.Repository,
		Events: deps.Events, Sync: deps.Runtime, Silencer: deps.Repository, Records: deps.Repository, NodeDevice: deps.NodeDevice,
		Nudge: worker.Nudge, Now: deps.Now,
	})
	hooks.Register(&WakeHook{Snoozes: deps.Repository, Jobs: deps.Repository, Senders: deps.Repository, Now: deps.Now})
	return worker
}
