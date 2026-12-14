package scheduledmail

import (
	"time"

	"github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
)

// Capabilities go into nodeFeatures() in Task 14, once Send Later and reminders work end to
// end (platform plan 1 contract update 2). Sorted.
var Capabilities = []string{"follow_up.v1", "scheduled_send.v1"}

// Dependencies are what the Node assembly provides at startup.
type Dependencies struct {
	Repository *postgres.Repository
	Runner     ActionRunner          // the platform's ActionQueue: the mailbox session lane
	Cleanup    mutation.DraftCleanup // the sync runtime's draft cleanup
	Events     EventPublisher        // notification.EventPublisher{}
	Now        func() time.Time
	// RecipientLimit caps the recipients of one scheduled message; nil is off.
	RecipientLimit limit.Cap
}

// Register adds the scheduled_send and follow_up handlers and the follow-up reply hook. It
// runs once at process start; a duplicate registration panics (a startup misconfiguration).
func Register(jobs *scheduler.Registry, hooks *ingest.Registry, deps Dependencies) {
	var drafts DraftReader
	var sends ScheduledSendStore
	var holds ScheduledSendHolds
	var followUps FollowUpStore
	var featureJobs FeatureJobs
	var tx TxRunner
	if deps.Repository != nil {
		drafts, sends, holds, followUps, featureJobs, tx = deps.Repository, deps.Repository, deps.Repository, deps.Repository, deps.Repository, deps.Repository
	}
	jobs.Register(&ScheduledSendHandler{
		Drafts: drafts, Sends: sends, Runner: deps.Runner, Cleanup: deps.Cleanup, Holds: holds,
		FollowUps: followUps, Jobs: featureJobs, Tx: tx, Events: deps.Events, Now: deps.Now,
		RecipientLimit: deps.RecipientLimit,
	})
	jobs.Register(&FollowUpHandler{Drafts: drafts, FollowUps: followUps, Holds: holds, Jobs: featureJobs, Tx: tx, Events: deps.Events, Now: deps.Now})
	hooks.Register(&FollowUpReplyHook{FollowUps: followUps, Jobs: featureJobs})
}
