package clientapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"net/http"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type recordingAuthority struct{ err error }

func (a recordingAuthority) VerifyNodeSyncMutation(context.Context, sessionauth.Principal, []byte, []byte) error {
	return a.err
}

type recordingJobStore struct {
	last  scheduler.SignedOperation
	state string
	err   error
}

func (s *recordingJobStore) ApplyScheduledJobOperation(_ context.Context, _ identity.AccountID, op scheduler.SignedOperation, _ *scheduler.Registry) (scheduler.OperationResult, error) {
	s.last = op
	return scheduler.OperationResult{State: s.state}, s.err
}

func signedScheduleOperation(t *testing.T, principal sessionauth.Principal) Operation {
	t.Helper()
	logical, _ := identity.NewLogicalMailboxID(bytes32(7))
	unsigned := UnsignedOperation{Actor: activity.Human(),
		AccountID: principal.AccountID.String(), ClientID: principal.ClientID.String(), NodeID: principal.NodeID.String(),
		TrustEpoch: "2", AuthorityEpoch: "3", LogicalMailboxID: logical, IdempotencyKey: "op-1", IssuedAt: "2026-10-16T12:00:00Z",
		Variant: OperationVariant{Kind: "schedule_job", JobID: "job-1", JobKind: "follow_up", DueAt: "2026-10-19T09:00:00Z", JobPayload: []byte(`{"thread_id":"t"}`)},
	}
	return Operation{Unsigned: unsigned, Signature: make([]byte, 64)}
}

func TestScheduledJobApplierVerifiesThenApplies(t *testing.T) {
	principal := clientAPIHTTPPrincipalForPolicy()
	store := &recordingJobStore{state: scheduler.ResultApplied}
	applier := &scheduledJobApplier{store: store, authority: recordingAuthority{}, registry: scheduler.NewRegistry()}
	operation := signedScheduleOperation(t, principal)
	result, err := applier.apply(context.Background(), principal, operation)
	if err != nil || result.State != "applied" || result.IdempotencyKey != "op-1" {
		t.Fatalf("result = %#v, %v", result, err)
	}
	unsigned, _ := CanonicalUnsignedOperationV2(operation.Unsigned)
	if store.last.Digest != sha256.Sum256(unsigned) || store.last.AuthorityEpoch != 3 || store.last.DueAt == nil || store.last.JobKind != "follow_up" || store.last.Device != principal.ClientID {
		t.Fatalf("store got %#v", store.last)
	}
}

func TestScheduledJobApplierRefusesABadSignatureAndMapsConflicts(t *testing.T) {
	principal := clientAPIHTTPPrincipalForPolicy()
	bad := &scheduledJobApplier{store: &recordingJobStore{}, authority: recordingAuthority{err: errors.New("bad signature")}, registry: scheduler.NewRegistry()}
	if _, err := bad.apply(context.Background(), principal, signedScheduleOperation(t, principal)); ProblemCategory(err) != ProblemUnauthorized {
		t.Fatalf("bad signature = %v", err)
	}
	conflict := &scheduledJobApplier{store: &recordingJobStore{err: scheduler.ErrConflict}, authority: recordingAuthority{}, registry: scheduler.NewRegistry()}
	if _, err := conflict.apply(context.Background(), principal, signedScheduleOperation(t, principal)); ProblemCategory(err) != ProblemConflict {
		t.Fatalf("conflict = %v", err)
	}
}

func TestApplyMutationRoutesScheduledJobsAwayFromMutationService(t *testing.T) {
	principal := clientAPIHTTPPrincipalForPolicy()
	store := &recordingJobStore{state: scheduler.ResultRejected}
	service := &Service{scheduledJobs: &scheduledJobApplier{store: store, authority: recordingAuthority{}, registry: scheduler.NewRegistry()}}
	canonical, err := EncodeOperationV2(signedScheduleOperation(t, principal))
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical})
	if err != nil || result.State != "rejected" || store.last.JobID != "job-1" {
		t.Fatalf("routed = %#v, %v", result, err)
	}
}

type scheduledJobRouteService struct {
	*clientAPIHTTPServiceSpy
	last ScheduledJobsReadRequest
}

func (s *scheduledJobRouteService) ReadScheduledJobs(_ context.Context, _ sessionauth.Principal, request ScheduledJobsReadRequest) (ScheduledJobsResult, error) {
	s.last = request
	late := int64(7200)
	return ScheduledJobsResult{Jobs: []ScheduledJob{{ID: "job-001", Kind: "scheduled_send", DueAt: time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC), Payload: []byte("{}"), State: "done", LateBySeconds: &late}}}, nil
}

func TestScheduledJobsReadRoute(t *testing.T) {
	service := &scheduledJobRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t)}
	body := `{"jobKind":"scheduled_send","kind":"node-sync.scheduled-jobs-read-request.v1","logicalMailboxID":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"}`
	response := serveUserRecord(t, service, http.MethodPost, "/v1/scheduled-jobs/read", body)
	want := `{"jobs":[{"dueAt":"2026-10-19T09:00:00Z","jobID":"job-001","jobKind":"scheduled_send","lateBySeconds":"7200","payload":"e30","state":"done"}],"kind":"node-sync.scheduled-jobs-result.v1"}`
	if response.Code != http.StatusOK || response.Body.String() != want || service.last.JobKind != "scheduled_send" {
		t.Fatalf("read = %d %s", response.Code, response.Body.String())
	}
	if get := serveUserRecord(t, service, http.MethodGet, "/v1/scheduled-jobs/read", body); get.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", get.Code)
	}
	if bad := serveUserRecord(t, service, http.MethodPost, "/v1/scheduled-jobs/read", `{"jobKind":"Bad","kind":"node-sync.scheduled-jobs-read-request.v1","logicalMailboxID":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"}`); bad.Code != http.StatusBadRequest {
		t.Fatalf("bad kind = %d", bad.Code)
	}
	if unavailable := serveUserRecord(t, newClientAPIHTTPServiceSpy(t), http.MethodPost, "/v1/scheduled-jobs/read", body); unavailable.Code != http.StatusServiceUnavailable {
		t.Fatalf("unsupported service = %d", unavailable.Code)
	}
}
