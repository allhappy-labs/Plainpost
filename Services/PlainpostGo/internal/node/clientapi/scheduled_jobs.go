package clientapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/activity"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	wire "github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type scheduledJobStore interface {
	ApplyScheduledJobOperation(context.Context, identity.AccountID, scheduler.SignedOperation, *scheduler.Registry) (scheduler.OperationResult, error)
}

type scheduledJobReader interface {
	ScheduledJobs(context.Context, identity.AccountID, identity.LogicalMailboxID, string) ([]scheduler.JobView, error)
}

// scheduledJobApplier verifies a signed scheduled-job operation with the same
// authority as mail mutations, then applies it to the scheduler table. It
// never reaches mutation.Service or a provider.
type scheduledJobApplier struct {
	store     scheduledJobStore
	authority MutationAuthority
	registry  *scheduler.Registry
	limits    SendingLimits
	counts    scheduledSendCounts
	now       func() time.Time
}

func (applier *scheduledJobApplier) apply(ctx context.Context, principal sessionauth.Principal, operation Operation) (MutationResult, error) {
	if applier == nil || applier.store == nil || applier.authority == nil || applier.registry == nil {
		return MutationResult{}, serviceProblem(ProblemUnavailable)
	}
	parent, err := mutationParentFromOperation(principal, operation)
	if err != nil {
		return MutationResult{}, mapMutationError(err)
	}
	transcript, err := OperationTranscriptV2(operation.Unsigned)
	if err != nil {
		return MutationResult{}, serviceProblem(ProblemInvalidRequest)
	}
	if err := applier.authority.VerifyNodeSyncMutation(ctx, principal, transcript, operation.Signature); err != nil {
		return MutationResult{}, serviceProblem(ProblemUnauthorized)
	}
	unsigned, err := CanonicalUnsignedOperationV2(operation.Unsigned)
	if err != nil {
		return MutationResult{}, serviceProblem(ProblemInvalidRequest)
	}
	variant := operation.Unsigned.Variant
	signed := scheduler.SignedOperation{
		IdempotencyKey: parent.IdempotencyKey, Digest: sha256.Sum256(unsigned), Device: principal.ClientID,
		LogicalMailbox: parent.LogicalMailbox, AuthorityEpoch: parent.AuthorityEpoch, Operation: variant.Kind,
		JobID: variant.JobID, JobKind: variant.JobKind, Payload: variant.JobPayload,
	}
	if variant.DueAt != "" {
		due, err := time.Parse(time.RFC3339, variant.DueAt)
		if err != nil {
			return MutationResult{}, serviceProblem(ProblemInvalidRequest)
		}
		due = due.UTC()
		signed.DueAt = &due
	}
	if err := applier.checkDailyCap(ctx, principal.AccountID, variant); err != nil {
		return MutationResult{}, err
	}
	result, err := applier.store.ApplyScheduledJobOperation(ctx, principal.AccountID, signed, applier.registry)
	if err != nil {
		if errors.Is(err, scheduler.ErrConflict) {
			return MutationResult{}, serviceProblem(ProblemConflict)
		}
		return MutationResult{}, serviceProblem(ProblemUnavailable)
	}
	if err := applier.recordActivity(ctx, principal, operation, parent, result.State); err != nil {
		return MutationResult{}, serviceProblem(ProblemUnavailable)
	}
	return MutationResult{IdempotencyKey: parent.IdempotencyKey, State: result.State}, nil
}

// recordActivity appends the job operation's activity entry once it ended. The log
// skips an entry it already holds, so the replay of a call whose append failed writes
// it then.
func (applier *scheduledJobApplier) recordActivity(ctx context.Context, principal sessionauth.Principal, operation Operation, parent mutation.VerifiedParent, state string) error {
	log, ok := applier.store.(activity.Log)
	if !ok {
		return nil
	}
	var result wire.Result
	switch state {
	case "applied":
		result = wire.ResultApplied
	case "conflicted":
		result = wire.ResultConflicted
	case "rejected":
		result = wire.ResultRejected
	default:
		return nil
	}
	items, err := operationActivity(operation.Unsigned)
	if err != nil {
		return err
	}
	now := time.Now
	if applier.now != nil {
		now = applier.now
	}
	records := make([]activity.Record, len(items))
	for index, item := range items {
		records[index] = activity.Record{At: activity.Second(now()), Actor: parent.Actor, Action: item.Action, Target: item.Target, Result: result, OperationID: parent.IdempotencyKey}
	}
	return log.AppendActivity(ctx, principal.AccountID, records)
}

// ScheduledJobReader is optional on HTTPService.
type ScheduledJobReader interface {
	ReadScheduledJobs(context.Context, sessionauth.Principal, ScheduledJobsReadRequest) (ScheduledJobsResult, error)
}

func (service *Service) ReadScheduledJobs(ctx context.Context, principal sessionauth.Principal, request ScheduledJobsReadRequest) (ScheduledJobsResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return ScheduledJobsResult{}, err
	}
	if service == nil || service.scheduledJobReads == nil || service.currentAuthority == nil {
		return ScheduledJobsResult{}, serviceProblem(ProblemUnavailable)
	}
	if err := service.requireCurrentPolicyAuthority(ctx, principal); err != nil {
		return ScheduledJobsResult{}, err
	}
	jobs, err := service.scheduledJobReads.ScheduledJobs(ctx, principal.AccountID, request.LogicalMailboxID, request.JobKind)
	if err != nil {
		return ScheduledJobsResult{}, serviceProblem(ProblemUnavailable)
	}
	admitted, declared := HandshakeFrom(ctx)
	summaries := declared && admitted.Client.Has(handshake.BulkMailListingSummary)
	result := ScheduledJobsResult{Jobs: make([]ScheduledJob, 0, len(jobs))}
	for _, job := range jobs {
		listed, ok := listedScheduledJob(job, summaries)
		if ok {
			result.Jobs = append(result.Jobs, listed)
		}
	}
	return result, nil
}

// listedScheduledJob is job as a client is listed it (#46). A client that reads summaries gets a bulk_mail job's
// size and SHA-256, never its payload; any other client keeps the old shape and is listed only the bulk_mail jobs
// a client before #46 could write (scheduler.ListsPayload), with their payloads. A core bulk intent is left out
// for it: it never wrote one, and has no use for one. Every other kind lists its payload.
func listedScheduledJob(job scheduler.JobView, summaries bool) (ScheduledJob, bool) {
	listed := ScheduledJob{ID: job.ID, Kind: job.Kind, DueAt: job.DueAt, State: job.State, LateBySeconds: job.LateBySeconds, LastError: job.LastError}
	if job.Kind != scheduler.KindBulkMail {
		listed.Payload = job.Payload
		return listed, true
	}
	size := job.PayloadBytes
	if job.Payload != nil {
		size = len(job.Payload)
	}
	if summaries {
		digest := job.PayloadDigest
		if digest == nil {
			if job.Payload == nil {
				return ScheduledJob{}, false
			}
			sum := sha256.Sum256(job.Payload)
			digest = sum[:]
		}
		listed.PayloadBytes, listed.PayloadDigest = size, digest
		return listed, true
	}
	if job.Payload == nil || !scheduler.ListsPayload(job.Kind, size) {
		return ScheduledJob{}, false
	}
	listed.Payload = job.Payload
	return listed, true
}

func serveScheduledJobsReadHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal) {
	if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	reader, ok := dependencies.Service.(ScheduledJobReader)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	raw, ok := readHTTPJSON(writer, request)
	if !ok {
		return
	}
	value, err := DecodeScheduledJobsReadRequestV1(raw)
	if err != nil {
		writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
		return
	}
	result, err := reader.ReadScheduledJobs(request.Context(), principal, value)
	writeHTTPJSONResult(writer, result, err, EncodeScheduledJobsResultV1)
}

var _ ScheduledJobReader = (*Service)(nil)
