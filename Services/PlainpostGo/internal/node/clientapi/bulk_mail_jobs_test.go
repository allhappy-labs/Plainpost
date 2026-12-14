package clientapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

const bulkReadMailboxID = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"

func TestBulkMailJobCodecsRefuseWhatTheSchemaCannotSay(t *testing.T) {
	outcomes := func(n int, outcome string) []BulkMailMessageOutcome {
		items := make([]BulkMailMessageOutcome, n)
		for i := range items {
			items[i] = BulkMailMessageOutcome{MessageID: fmt.Sprintf("m%d", i), Outcome: outcome}
		}
		return items
	}
	full := BulkMailJobResult{JobID: "bk-1", State: "done", Messages: outcomes(maxBulkMailJobResultEntries, "done")}
	raw, err := EncodeBulkMailJobResultV1(full)
	if err != nil {
		t.Fatalf("5000 outcomes: %v", err)
	}
	if decoded, err := DecodeBulkMailJobResultV1(raw); err != nil || len(decoded.Messages) != maxBulkMailJobResultEntries {
		t.Fatalf("decode 5000: %v", err)
	}
	for name, bad := range map[string]BulkMailJobResult{
		"5001 outcomes":   {JobID: "bk-1", State: "done", Messages: outcomes(maxBulkMailJobResultEntries+1, "done")},
		"duplicate":       {JobID: "bk-1", State: "done", Messages: []BulkMailMessageOutcome{{"m1", "done"}, {"m1", "failed"}}},
		"unknown outcome": {JobID: "bk-1", State: "done", Messages: []BulkMailMessageOutcome{{"m1", "moved"}}},
		"unknown state":   {JobID: "bk-1", State: "paused", Messages: []BulkMailMessageOutcome{}},
		"bad job ID":      {JobID: "..", State: "done", Messages: []BulkMailMessageOutcome{}},
		"empty message":   {JobID: "bk-1", State: "done", Messages: []BulkMailMessageOutcome{{"", "done"}}},
	} {
		if _, err := EncodeBulkMailJobResultV1(bad); err == nil {
			t.Errorf("encoded %s", name)
		}
	}
	if _, err := DecodeBulkMailJobResultV1([]byte(`{"jobID":"bk-1","kind":"node-sync.bulk-mail-job-result.v1","messages":[{"messageID":"m1","outcome":"done"},{"messageID":"m1","outcome":"done"}],"state":"done"}`)); err == nil {
		t.Error("decoded a duplicate message")
	}
	logical, _ := identity.NewLogicalMailboxID(bytes32(7))
	if _, err := EncodeBulkMailJobReadRequestV1(BulkMailJobReadRequest{LogicalMailboxID: logical, JobID: "."}); err == nil {
		t.Error("encoded job ID .")
	}
}

type bulkJobStoreStub struct {
	row       postgres.BulkMailJobRow
	err       error
	account   identity.AccountID
	logical   identity.LogicalMailboxID
	requested string
}

func (s *bulkJobStoreStub) BulkMailJob(_ context.Context, account identity.AccountID, logical identity.LogicalMailboxID, jobID string) (postgres.BulkMailJobRow, error) {
	s.account, s.logical, s.requested = account, logical, jobID
	return s.row, s.err
}

func bulkJobService(store *bulkJobStoreStub) *Service {
	p := clientAPIHTTPPrincipalForPolicy()
	return &Service{bulkMailJobs: store, currentAuthority: currentAuthorityLoaderStub{state: accounttrust.Head{Checkpoint: trust.TrustCheckpoint{Epoch: p.TrustEpoch, Revision: 1}, CommitWire: []byte("verified")}}}
}

func TestReadBulkMailJobAnswersEachPayloadMessage(t *testing.T) {
	principal := clientAPIHTTPPrincipalForPolicy()
	logical, _ := identity.NewLogicalMailboxID(bytes32(7))
	store := &bulkJobStoreStub{row: postgres.BulkMailJobRow{State: "failed", Payload: []byte(`{"action":"mark_read","message_ids":["m2","m1","m3"]}`),
		Actions: []postgres.IngestActionState{{MessageID: "m1", State: "done"}, {MessageID: "m2", State: "failed"}}}}
	service := bulkJobService(store)
	result, err := service.ReadBulkMailJob(context.Background(), principal, BulkMailJobReadRequest{LogicalMailboxID: logical, JobID: "bk-1"})
	want := []BulkMailMessageOutcome{{"m2", "failed"}, {"m1", "done"}, {"m3", "skipped"}}
	if err != nil || result.JobID != "bk-1" || result.State != "failed" || fmt.Sprint(result.Messages) != fmt.Sprint(want) {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if store.account != principal.AccountID || store.logical != logical || store.requested != "bk-1" {
		t.Fatalf("store asked %v %v %q", store.account, store.logical, store.requested)
	}
	// A job the mailbox doesn't hold as bulk_mail is not found; a store failure is unavailable.
	store.err = mail.ErrNotFound
	if _, err := service.ReadBulkMailJob(context.Background(), principal, BulkMailJobReadRequest{LogicalMailboxID: logical, JobID: "bk-1"}); !errors.Is(err, errBulkMailJobNotFound) {
		t.Fatalf("missing = %v", err)
	}
	store.err = errors.New("db down")
	if _, err := service.ReadBulkMailJob(context.Background(), principal, BulkMailJobReadRequest{LogicalMailboxID: logical, JobID: "bk-1"}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("store failure = %v", err)
	}
	// A principal on an older trust epoch than the account's current one is refused before the store is read.
	store.err, store.requested = nil, ""
	stale := principal
	stale.TrustEpoch++
	if _, err := service.ReadBulkMailJob(context.Background(), stale, BulkMailJobReadRequest{LogicalMailboxID: logical, JobID: "bk-1"}); err == nil || store.requested != "" {
		t.Fatalf("stale authority = %v, store asked %q", err, store.requested)
	}
	if _, err := (&Service{}).ReadBulkMailJob(context.Background(), principal, BulkMailJobReadRequest{LogicalMailboxID: logical, JobID: "bk-1"}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("no store = %v", err)
	}
}

type bulkJobRouteService struct {
	*clientAPIHTTPServiceSpy
	last BulkMailJobReadRequest
	err  error
}

func (s *bulkJobRouteService) ReadBulkMailJob(_ context.Context, _ sessionauth.Principal, request BulkMailJobReadRequest) (BulkMailJobResult, error) {
	s.last = request
	if s.err != nil {
		return BulkMailJobResult{}, s.err
	}
	return BulkMailJobResult{JobID: request.JobID, State: "running", Messages: []BulkMailMessageOutcome{{"m2", "done"}, {"m1", "queued"}}}, nil
}

func TestBulkMailJobReadRoute(t *testing.T) {
	service := &bulkJobRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t)}
	body := `{"jobID":"bk-1","kind":"node-sync.bulk-mail-job-read-request.v1","logicalMailboxID":"` + bulkReadMailboxID + `"}`
	response := serveUserRecord(t, service, http.MethodPost, "/v1/bulk-mail-jobs/read", body)
	want := `{"jobID":"bk-1","kind":"node-sync.bulk-mail-job-result.v1","messages":[{"messageID":"m2","outcome":"done"},{"messageID":"m1","outcome":"queued"}],"state":"running"}`
	if response.Code != http.StatusOK || response.Body.String() != want || service.last.JobID != "bk-1" {
		t.Fatalf("read = %d %s", response.Code, response.Body.String())
	}
	if get := serveUserRecord(t, service, http.MethodGet, "/v1/bulk-mail-jobs/read", body); get.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", get.Code)
	}
	for _, bad := range []string{
		`{"jobID":"..","kind":"node-sync.bulk-mail-job-read-request.v1","logicalMailboxID":"` + bulkReadMailboxID + `"}`,
		`{"jobID":"bk-1","jobKind":"bulk_mail","kind":"node-sync.bulk-mail-job-read-request.v1","logicalMailboxID":"` + bulkReadMailboxID + `"}`,
		`{"jobID":"bk-1","kind":"node-sync.bulk-mail-job-read-request.v1"}`,
	} {
		if response := serveUserRecord(t, service, http.MethodPost, "/v1/bulk-mail-jobs/read", bad); response.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d", bad, response.Code)
		}
	}
	service.err = errBulkMailJobNotFound
	if missing := serveUserRecord(t, service, http.MethodPost, "/v1/bulk-mail-jobs/read", body); missing.Code != http.StatusNotFound || !strings.Contains(missing.Body.String(), `"conflict"`) {
		t.Fatalf("missing = %d %s", missing.Code, missing.Body.String())
	}
	if unavailable := serveUserRecord(t, newClientAPIHTTPServiceSpy(t), http.MethodPost, "/v1/bulk-mail-jobs/read", body); unavailable.Code != http.StatusServiceUnavailable {
		t.Fatalf("unsupported service = %d", unavailable.Code)
	}
}

// #46: a signed schedule_job's payload is checked against its kind's cap; an update, whose kind the variant
// doesn't carry, against the largest (the repository checks the job's own kind).
func TestScheduleJobVariantPayloadCapFollowsTheKind(t *testing.T) {
	payload := func(size int) []byte { return []byte(`{"p":"` + strings.Repeat("x", size-8) + `"}`) }
	variant := func(kind string, size int) OperationVariant {
		return OperationVariant{Kind: "schedule_job", JobID: "job-1", JobKind: kind, DueAt: "2026-10-19T09:00:00Z", JobPayload: payload(size)}
	}
	if err := variant("bulk_mail", 160<<10).validate(); err != nil {
		t.Fatalf("bulk_mail at its cap: %v", err)
	}
	if variant("bulk_mail", 160<<10+1).validate() == nil || variant("scheduled_send", 16<<10+1).validate() == nil {
		t.Fatal("took a payload over its kind's cap")
	}
	update := OperationVariant{Kind: "update_scheduled_job", JobID: "job-1", JobPayload: payload(160 << 10)}
	if err := update.validate(); err != nil {
		t.Fatalf("update at the bulk cap: %v", err)
	}
	update.JobPayload = payload(160<<10 + 1)
	if update.validate() == nil {
		t.Fatal("update over every cap")
	}
}
