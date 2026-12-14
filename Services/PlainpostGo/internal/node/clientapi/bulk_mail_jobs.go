package clientapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/bulkmail"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// POST /v1/bulk-mail-jobs/read (#46, bulk_mail_intents.v1): one bulk_mail job of the mailbox, its state and how
// each of its payload messages ended, so the core can follow a bulk intent it scheduled message by message.

const (
	bulkMailJobsReadPath        = "/v1/bulk-mail-jobs/read"
	bulkMailJobReadRequestKind  = "node-sync.bulk-mail-job-read-request.v1"
	bulkMailJobResultKind       = "node-sync.bulk-mail-job-result.v1"
	maxBulkMailJobResultEntries = bulkmail.MaxMessages
)

// errBulkMailJobNotFound is a read of a job the mailbox doesn't hold as a bulk_mail job: 404.
var errBulkMailJobNotFound = errors.New("bulk mail job not found")

type BulkMailJobReadRequest struct {
	LogicalMailboxID identity.LogicalMailboxID
	JobID            string
}

// BulkMailMessageOutcome is one payload message's outcome: queued, done, failed or skipped.
type BulkMailMessageOutcome struct {
	MessageID string
	Outcome   string
}

type BulkMailJobResult struct {
	JobID    string
	State    string
	Messages []BulkMailMessageOutcome
}

type bulkMailJobReadRequestWire struct {
	JobID            string `json:"jobID"`
	Kind             string `json:"kind"`
	LogicalMailboxID string `json:"logicalMailboxID"`
}
type bulkMailMessageOutcomeWire struct {
	MessageID string `json:"messageID"`
	Outcome   string `json:"outcome"`
}
type bulkMailJobResultWire struct {
	JobID    string                       `json:"jobID"`
	Kind     string                       `json:"kind"`
	Messages []bulkMailMessageOutcomeWire `json:"messages"`
	State    string                       `json:"state"`
}

func DecodeBulkMailJobReadRequestV1(raw []byte) (BulkMailJobReadRequest, error) {
	var w bulkMailJobReadRequestWire
	if err := decodePlatformFamily(raw, bulkMailJobReadRequestKind, &w); err != nil || !scheduler.ValidJobID(w.JobID) {
		return BulkMailJobReadRequest{}, invalid("bulk mail job read request")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return BulkMailJobReadRequest{}, err
	}
	return BulkMailJobReadRequest{LogicalMailboxID: logical, JobID: w.JobID}, nil
}

func EncodeBulkMailJobReadRequestV1(v BulkMailJobReadRequest) ([]byte, error) {
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil || !scheduler.ValidJobID(v.JobID) {
		return nil, invalid("bulk mail job read request")
	}
	return encodePlatformFamily(bulkMailJobReadRequestKind, bulkMailJobReadRequestWire{JobID: v.JobID, Kind: bulkMailJobReadRequestKind, LogicalMailboxID: logical})
}

func DecodeBulkMailJobResultV1(raw []byte) (BulkMailJobResult, error) {
	var w bulkMailJobResultWire
	if err := decodePlatformFamily(raw, bulkMailJobResultKind, &w); err != nil {
		return BulkMailJobResult{}, invalid("bulk mail job result")
	}
	result := BulkMailJobResult{JobID: w.JobID, State: w.State, Messages: make([]BulkMailMessageOutcome, 0, len(w.Messages))}
	for _, item := range w.Messages {
		result.Messages = append(result.Messages, BulkMailMessageOutcome(item))
	}
	if err := result.validate(); err != nil {
		return BulkMailJobResult{}, err
	}
	return result, nil
}

func EncodeBulkMailJobResultV1(v BulkMailJobResult) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	w := bulkMailJobResultWire{JobID: v.JobID, Kind: bulkMailJobResultKind, Messages: make([]bulkMailMessageOutcomeWire, 0, len(v.Messages)), State: v.State}
	for _, item := range v.Messages {
		w.Messages = append(w.Messages, bulkMailMessageOutcomeWire(item))
	}
	return encodePlatformFamily(bulkMailJobResultKind, w)
}

// validate is what the schema can't say: each message once. The schema bounds the rest (states, outcomes, at most
// 5000 entries); this checks them too so an encoder never depends on the schema alone.
func (v BulkMailJobResult) validate() error {
	if !scheduler.ValidJobID(v.JobID) || len(v.Messages) > maxBulkMailJobResultEntries {
		return invalid("bulk mail job result")
	}
	switch v.State {
	case "scheduled", "running", "done", "failed", "cancelled":
	default:
		return invalid("bulk mail job state")
	}
	seen := make(map[string]bool, len(v.Messages))
	for _, item := range v.Messages {
		if !validIdentifier(item.MessageID) || seen[item.MessageID] {
			return invalid("bulk mail job message")
		}
		seen[item.MessageID] = true
		switch item.Outcome {
		case bulkmail.OutcomeQueued, bulkmail.OutcomeDone, bulkmail.OutcomeFailed, bulkmail.OutcomeSkipped:
		default:
			return invalid("bulk mail job outcome")
		}
	}
	return nil
}

// BulkMailJobReader is optional on HTTPService.
type BulkMailJobReader interface {
	ReadBulkMailJob(context.Context, sessionauth.Principal, BulkMailJobReadRequest) (BulkMailJobResult, error)
}

func (service *Service) ReadBulkMailJob(ctx context.Context, principal sessionauth.Principal, request BulkMailJobReadRequest) (BulkMailJobResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return BulkMailJobResult{}, err
	}
	if service == nil || service.bulkMailJobs == nil || service.currentAuthority == nil {
		return BulkMailJobResult{}, serviceProblem(ProblemUnavailable)
	}
	if err := service.requireCurrentPolicyAuthority(ctx, principal); err != nil {
		return BulkMailJobResult{}, err
	}
	row, err := service.bulkMailJobs.BulkMailJob(ctx, principal.AccountID, request.LogicalMailboxID, request.JobID)
	if errors.Is(err, mail.ErrNotFound) {
		return BulkMailJobResult{}, errBulkMailJobNotFound
	}
	if err != nil {
		return BulkMailJobResult{}, serviceProblem(ProblemUnavailable)
	}
	read, err := bulkmail.ReadJob(row)
	if err != nil {
		// A stored bulk_mail payload the handler can't read (it refused it when scheduled, so none should be).
		return BulkMailJobResult{}, serviceProblem(ProblemUnavailable)
	}
	result := BulkMailJobResult{JobID: request.JobID, State: read.State, Messages: make([]BulkMailMessageOutcome, len(read.Messages))}
	for index, item := range read.Messages {
		result.Messages[index] = BulkMailMessageOutcome(item)
	}
	return result, nil
}

func serveBulkMailJobReadHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal) {
	if !requireHTTPMethod(writer, request, http.MethodPost) || !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	reader, ok := dependencies.Service.(BulkMailJobReader)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	raw, ok := readHTTPJSON(writer, request)
	if !ok {
		return
	}
	value, err := DecodeBulkMailJobReadRequestV1(raw)
	if err != nil {
		writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
		return
	}
	result, err := reader.ReadBulkMailJob(request.Context(), principal, value)
	if errors.Is(err, errBulkMailJobNotFound) {
		writeHTTPProblem(writer, http.StatusNotFound, ProblemConflict)
		return
	}
	writeHTTPJSONResult(writer, result, err, EncodeBulkMailJobResultV1)
}

var _ BulkMailJobReader = (*Service)(nil)
