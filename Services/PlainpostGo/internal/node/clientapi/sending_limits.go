package clientapi

import (
	"context"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduledmail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SendingLimits are the per-tenant caps of spec §12.5, each read when it is
// applied: a hosted tenant's own limits change them without a restart. A nil
// or zero cap is off.
type SendingLimits struct {
	ScheduledSendsPerDay limit.Cap
	RecipientsPerMessage limit.Cap
	// Operations is the tenant node's one provider-operation bucket, shared by
	// every service the node assembles (user mutations and search v2's
	// provider gate); nil is no limit.
	Operations *provider.OperationLimiter
}

// scheduledSendCounts is what the daily cap reads; the repository satisfies it.
type scheduledSendCounts interface {
	ScheduledSendsCreatedSince(context.Context, identity.AccountID, time.Time) (int, error)
	ScheduledJobExists(context.Context, identity.AccountID, string) (bool, error)
}

// checkDailyCap refuses a new scheduled send once the account has created the day's limit
// in the last 24 hours. Only a schedule of a job that does not exist yet counts: an update,
// a cancel, another kind and the replay of an applied schedule are never refused. It runs
// outside the schedule transaction, so concurrent requests may pass the cap by the number
// in flight.
func (applier *scheduledJobApplier) checkDailyCap(ctx context.Context, account identity.AccountID, variant OperationVariant) error {
	limit := applier.limits.ScheduledSendsPerDay.At(ctx)
	if !scheduledmail.DailySendCapApplies(limit, variant.Kind, variant.JobKind) {
		return nil
	}
	if applier.counts == nil {
		return serviceProblem(ProblemUnavailable)
	}
	exists, err := applier.counts.ScheduledJobExists(ctx, account, variant.JobID)
	if err != nil {
		return serviceProblem(ProblemUnavailable)
	}
	if exists {
		return nil
	}
	now := time.Now
	if applier.now != nil {
		now = applier.now
	}
	created, err := applier.counts.ScheduledSendsCreatedSince(ctx, account, scheduledmail.DailySendCapWindowStart(now()))
	if err != nil {
		return serviceProblem(ProblemUnavailable)
	}
	if scheduledmail.DailySendCapRefuses(limit, exists, created) {
		refusedScheduledSends.Add(1)
		return serviceProblemBecause(ProblemConflict, ReasonSendingLimitReached)
	}
	return nil
}
