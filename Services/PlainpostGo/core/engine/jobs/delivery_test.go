package jobs

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/policy/sendrequest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// CR-4: a send request's approval decision as a core job, on the runner's fake clock with a real device outbox
// and a fixture SMTP server: it delivers once, a crash mid-delivery is never resent, a crash before the outbox
// delivers once, a Sync Node account's goes through the router, and denySend denies.

const approver = "user"

// fakeRouter is the router's approved route: it records each call and answers the scripted status or error.
type fakeRouter struct {
	mu     sync.Mutex
	calls  []string
	status string
	err    error
}

func (r *fakeRouter) RouteApprovedSend(_ context.Context, requestID, _ string) (router.ApprovedRoute, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, requestID)
	if r.err != nil {
		return router.ApprovedRoute{}, r.err
	}
	return router.ApprovedRoute{RequestStatus: r.status}, nil
}

type deliveryFixture struct {
	*fixture
	router    *fakeRouter
	done      []Done
	requestID string
}

func newDeliveryFixture(t *testing.T) *deliveryFixture {
	f := &deliveryFixture{fixture: newFixture(t), router: &fakeRouter{status: sqlite.RequestSending}}
	f.runner = f.newDeliveryRunner()
	result, err := f.store.RequestSend(context.Background(), sqlite.RequestSendInput{DraftID: f.draftID,
		Actor: sendrequest.Actor{ID: approver, Kind: sendrequest.ActorUser, RequestSend: true}, Now: f.clock.Now()})
	if err != nil {
		t.Fatal(err)
	}
	f.requestID = result.Request.ID
	return f
}

// newDeliveryRunner is newRunner with the approval decisions' ports, as a restarted process makes it.
func (f *deliveryFixture) newDeliveryRunner() *Runner {
	events := f.events.all()
	events.Done = func(d Done) { f.done = append(f.done, d) }
	return New(Config{Store: f.store, Outbox: f.outbox, Delivery: f.engine, Router: f.router, Now: f.clock.Now, Events: events,
		Nudge: func() { f.nudges++ }, TrustAnchorsDER: [][]byte{f.server.CertificateDER()}})
}

func (f *deliveryFixture) approve(id string) sqlite.Job {
	f.t.Helper()
	job, created, err := f.runner.Schedule(context.Background(), ScheduleRequest{ID: id, Kind: sqlite.JobKindApprovedDelivery,
		AccountID: testAccount, DueAt: f.clock.Now(), ApprovedDelivery: &sqlite.ApprovedDeliveryPayload{RequestID: f.requestID, ActorID: approver}})
	if err != nil || !created {
		f.t.Fatalf("schedule %s: created %v, %v", id, created, err)
	}
	return job
}

func (f *deliveryFixture) requestStatus() string {
	f.t.Helper()
	request, found, err := f.store.LoadSendRequest(context.Background(), f.requestID)
	if err != nil || !found {
		f.t.Fatalf("request: found %v, %v", found, err)
	}
	return request.Status
}

func (f *deliveryFixture) unresolved() bool {
	f.t.Helper()
	unresolved, err := f.store.DeliveryJobsUnresolved(context.Background(), testAccount)
	if err != nil {
		f.t.Fatal(err)
	}
	return unresolved
}

func TestApprovedDeliverySendsOnceAndIsReportedDone(t *testing.T) {
	f := newDeliveryFixture(t)
	ctx := context.Background()
	f.approve("job-approve")
	if !f.unresolved() {
		t.Fatal("a scheduled approval doesn't hold the account's source switch")
	}
	f.clock.advance(3 * time.Hour) // the device slept: an approval is never reported late
	f.runner.Pass(ctx)
	f.runner.Pass(ctx)
	job := f.job("job-approve")
	if job.State != sqlite.JobDone || f.submissions() != 1 || f.requestStatus() != sqlite.RequestSent {
		t.Fatalf("job %+v, submissions %d, request %q", job, f.submissions(), f.requestStatus())
	}
	if len(f.done) != 1 || f.done[0].JobID != "job-approve" || f.done[0].Kind != sqlite.JobKindApprovedDelivery || len(f.events.late) != 0 {
		t.Fatalf("done %+v, late %+v", f.done, f.events.late)
	}
	if f.unresolved() || !f.draftKept() || len(f.router.calls) != 0 {
		t.Fatalf("unresolved %v, draft kept %v, routed %v", f.unresolved(), f.draftKept(), f.router.calls)
	}
}

// A crash after the outbox began the delivery: restart recovery marks its row uncertain, and the resumed job fails
// sendUncertain without a second send; it keeps holding the switch and a new request, past the trim.
func TestApprovedDeliveryCrashMidDeliveryIsNeverResent(t *testing.T) {
	f := newDeliveryFixture(t)
	ctx := context.Background()
	f.approve("job-crash")
	if _, ok, err := f.store.ClaimDeliveryJob(ctx, "job-crash", f.clock.Now()); err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}
	if _, _, err := f.store.EnqueueMutation(ctx, sqlite.Mutation{Kind: sqlite.MutationApprovedDelivery, AccountID: testAccount,
		IdempotencyKey: "approved-delivery:" + f.requestID, State: sqlite.MutationRunning, MaxAttempts: 1,
		PayloadJSON: `{"requestID":"` + f.requestID + `","actorID":"user","jobID":"job-crash"}`}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ClaimSendRequest(ctx, f.requestID, approver, f.hash, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.RecoverRunning(ctx); err != nil { // the restarted engine's recovery
		t.Fatal(err)
	}
	f.runner = f.newDeliveryRunner()
	f.runner.Pass(ctx)
	job := f.job("job-crash")
	if job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedSendUncertain || f.submissions() != 0 {
		t.Fatalf("job %+v, submissions %d", job, f.submissions())
	}
	if len(f.events.failed) != 1 || f.events.failed[0].Reason != sqlite.JobFailedSendUncertain || len(f.done) != 0 {
		t.Fatalf("failed %+v, done %+v", f.events.failed, f.done)
	}
	f.clock.advance(FinishedRetention + time.Hour)
	f.runner.Pass(ctx)
	if f.job("job-crash").State != sqlite.JobFailed || !f.unresolved() {
		t.Fatal("an approval that may have sent was trimmed or stopped holding the switch")
	}
	_, err := f.store.RequestSend(ctx, sqlite.RequestSendInput{DraftID: f.draftID,
		Actor: sendrequest.Actor{ID: approver, Kind: sendrequest.ActorUser, RequestSend: true}, Now: f.clock.Now()})
	var refusal *sqlite.ActionRefusal
	if !errors.As(err, &refusal) {
		t.Fatalf("asking again = %v, want a refusal", err) // the job's own half: core/store/sqlite's delivery_jobs_test.go
	}
}

// A crash after the claim but before the outbox took the delivery: the resumed job delivers once.
func TestApprovedDeliveryCrashBeforeTheOutboxDeliversOnce(t *testing.T) {
	f := newDeliveryFixture(t)
	ctx := context.Background()
	f.approve("job-early")
	if _, ok, err := f.store.ClaimDeliveryJob(ctx, "job-early", f.clock.Now()); err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}
	f.runner = f.newDeliveryRunner()
	f.runner.Pass(ctx)
	f.runner.Pass(ctx)
	job := f.job("job-early")
	if job.State != sqlite.JobDone || job.Attempts != 2 || f.submissions() != 1 || f.requestStatus() != sqlite.RequestSent {
		t.Fatalf("job %+v, submissions %d, request %q", job, f.submissions(), f.requestStatus())
	}
}

// A crash after the delivery completed but before the job finished: the resumed job reads its row and is done.
func TestApprovedDeliveryCrashAfterTheSendIsDone(t *testing.T) {
	f := newDeliveryFixture(t)
	ctx := context.Background()
	f.approve("job-late-crash")
	if _, ok, err := f.store.ClaimDeliveryJob(ctx, "job-late-crash", f.clock.Now()); err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}
	if _, err := f.engine.DeliverApprovedSend(ctx, device.ApprovedSend{RequestID: f.requestID, ActorID: approver, JobID: "job-late-crash",
		TrustAnchorsDER: [][]byte{f.server.CertificateDER()}}); err != nil {
		t.Fatal(err)
	}
	f.runner = f.newDeliveryRunner()
	f.runner.Pass(ctx)
	if job := f.job("job-late-crash"); job.State != sqlite.JobDone || f.submissions() != 1 || len(f.done) != 1 {
		t.Fatalf("job %+v, submissions %d, done %d", job, f.submissions(), len(f.done))
	}
}

func TestApprovedDeliveryRefusedFailsTheJob(t *testing.T) {
	f := newDeliveryFixture(t)
	ctx := context.Background()
	if _, err := f.store.SetSendRequestStatus(ctx, f.requestID, sqlite.RequestCancelled, ""); err != nil {
		t.Fatal(err)
	}
	f.approve("job-cancelled")
	f.runner.Pass(ctx)
	job := f.job("job-cancelled")
	if job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedRefused || f.submissions() != 0 || f.unresolved() {
		t.Fatalf("job %+v, submissions %d, unresolved %v", job, f.submissions(), f.unresolved())
	}
}

// A Sync Node account's approval is claimed for a fresh operation and routed; a resumed one routes again without
// a second claim; a route that journals nothing puts the request back to failed.
func TestApprovedDeliveryOfANodeAccountGoesThroughTheRouter(t *testing.T) {
	f := newDeliveryFixture(t)
	ctx := context.Background()
	f.flipToNode()
	f.approve("job-node")
	f.runner.Pass(ctx)
	request, _, _ := f.store.LoadSendRequest(ctx, f.requestID)
	if job := f.job("job-node"); job.State != sqlite.JobDone || f.submissions() != 0 || len(f.router.calls) != 1 ||
		request.Status != sqlite.RequestSending || request.DeliveryOperationID == "" {
		t.Fatalf("job %+v, submissions %d, routed %v, request %+v", job, f.submissions(), f.router.calls, request)
	}
	operationID := request.DeliveryOperationID

	f.approve("job-node-again") // the request is sending under the first claim: routed as it is
	f.runner.Pass(ctx)
	request, _, _ = f.store.LoadSendRequest(ctx, f.requestID)
	if f.job("job-node-again").State != sqlite.JobDone || len(f.router.calls) != 2 || request.DeliveryOperationID != operationID {
		t.Fatalf("routed %v, request %+v", f.router.calls, request)
	}

	f.router.err = errors.New("notNodeBacked")
	f.approve("job-node-unroutable")
	f.runner.Pass(ctx)
	if job := f.job("job-node-unroutable"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedRefused ||
		f.requestStatus() != sqlite.RequestFailed {
		t.Fatalf("job %+v, request %q", job, f.requestStatus())
	}
}

func TestDenySendJobDenies(t *testing.T) {
	f := newDeliveryFixture(t)
	ctx := context.Background()
	deny := func(id string) {
		if _, _, err := f.runner.Schedule(ctx, ScheduleRequest{ID: id, Kind: sqlite.JobKindDenySend, AccountID: testAccount,
			DueAt: f.clock.Now(), DenySend: &sqlite.DenySendPayload{RequestID: f.requestID, ActorID: approver}}); err != nil {
			t.Fatal(err)
		}
	}
	deny("job-deny")
	if !f.unresolved() {
		t.Fatal("a scheduled deny doesn't hold the account's source switch")
	}
	f.runner.Pass(ctx)
	if job := f.job("job-deny"); job.State != sqlite.JobDone || f.requestStatus() != sqlite.RequestDenied || f.submissions() != 0 ||
		len(f.done) != 1 || f.done[0].Kind != sqlite.JobKindDenySend {
		t.Fatalf("job %+v, request %q, done %+v", job, f.requestStatus(), f.done)
	}
	deny("job-deny-again") // no longer pending
	f.runner.Pass(ctx)
	if job := f.job("job-deny-again"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedRefused || f.unresolved() {
		t.Fatalf("job %+v, unresolved %v", job, f.unresolved())
	}
}

func TestDeliveryJobScheduleChecks(t *testing.T) {
	f := newDeliveryFixture(t)
	ctx := context.Background()
	payload := &sqlite.ApprovedDeliveryPayload{RequestID: f.requestID, ActorID: approver}
	for name, c := range map[string]struct {
		request ScheduleRequest
		want    error
	}{
		"no request": {ScheduleRequest{ID: "j1", Kind: sqlite.JobKindApprovedDelivery, AccountID: testAccount, DueAt: f.clock.Now(),
			ApprovedDelivery: &sqlite.ApprovedDeliveryPayload{RequestID: "srq_missing", ActorID: approver}}, ErrSendRequestNotFound},
		"deny with no request": {ScheduleRequest{ID: "j2", Kind: sqlite.JobKindDenySend, AccountID: testAccount, DueAt: f.clock.Now(),
			DenySend: &sqlite.DenySendPayload{RequestID: "srq_missing", ActorID: approver}}, ErrSendRequestNotFound},
		"another account": {ScheduleRequest{ID: "j3", Kind: sqlite.JobKindApprovedDelivery, AccountID: "acc_other", DueAt: f.clock.Now(),
			ApprovedDelivery: payload}, device.ErrWrongAccount},
		"no payload": {ScheduleRequest{ID: "j4", Kind: sqlite.JobKindApprovedDelivery, AccountID: testAccount, DueAt: f.clock.Now()}, ErrInvalidJob},
		"the deny's payload": {ScheduleRequest{ID: "j5", Kind: sqlite.JobKindApprovedDelivery, AccountID: testAccount, DueAt: f.clock.Now(),
			ApprovedDelivery: payload, DenySend: &sqlite.DenySendPayload{RequestID: f.requestID, ActorID: approver}}, ErrInvalidJob},
		"on an undoSend": {ScheduleRequest{ID: "j6", Kind: sqlite.JobKindUndoSend, AccountID: testAccount, DueAt: f.clock.Now().Add(time.Minute),
			ExpectedSourceGeneration: generation(1), UndoSend: &sqlite.UndoSendPayload{DraftID: f.draftID, ExpectedHash: f.hash},
			ApprovedDelivery: payload}, ErrInvalidJob},
		"no actor": {ScheduleRequest{ID: "j7", Kind: sqlite.JobKindApprovedDelivery, AccountID: testAccount, DueAt: f.clock.Now(),
			ApprovedDelivery: &sqlite.ApprovedDeliveryPayload{RequestID: f.requestID}}, ErrInvalidJob},
	} {
		if _, _, err := f.runner.Schedule(ctx, c.request); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	// A past dueAt is the decision's time, never refused; a replay answers the stored job.
	past := ScheduleRequest{ID: "j-past", Kind: sqlite.JobKindApprovedDelivery, AccountID: testAccount, DueAt: f.clock.Now().Add(-time.Hour),
		ApprovedDelivery: payload}
	if _, created, err := f.runner.Schedule(ctx, past); err != nil || !created {
		t.Fatalf("past: created %v, %v", created, err)
	}
	if _, created, err := f.runner.Schedule(ctx, past); err != nil || created {
		t.Fatalf("replay: created %v, %v", created, err)
	}
}
