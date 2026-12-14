//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/sendrequest"
)

// CR-4: the approval decisions' store half. An unfinished approvedDelivery or denySend job, or an approvedDelivery
// that failed sendUncertain, holds the account's mail source switch (in the switch's transaction) and a new request
// for the draft; the trim keeps an uncertain one; a resumed job finds its own outbox row.

func deliveryJobRow(t *testing.T, id, kind, requestID string) Job {
	t.Helper()
	payload, err := json.Marshal(ApprovedDeliveryPayload{RequestID: requestID, ActorID: "local-user"})
	if err != nil {
		t.Fatal(err)
	}
	return Job{ID: id, Kind: kind, AccountID: cqAccount, DueAt: jobsEpoch, Payload: payload}
}

func TestDeliveryJobsHoldTheSourceSwitch(t *testing.T) {
	for _, kind := range []string{JobKindApprovedDelivery, JobKindDenySend} {
		t.Run(kind, func(t *testing.T) {
			db := fenceStore(t) // cqAccount Direct at generation 1
			ctx := context.Background()
			if _, _, err := db.ScheduleJob(ctx, deliveryJobRow(t, "job-1", kind, "srq_kept"), jobsEpoch); err != nil {
				t.Fatal(err)
			}
			if unresolved, err := db.DeliveryJobsUnresolved(ctx, cqAccount); err != nil || !unresolved {
				t.Fatalf("unresolved = %v, %v", unresolved, err)
			}
			// The host's facts say nothing is unresolved: the core's own job still holds the join.
			wantRefusal(t, applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource(cqAccount, 2, "node"), 1), nil),
				RefusalOperationUnresolved, "a scheduled "+kind)
			if _, ok, err := db.ClaimDeliveryJob(ctx, "job-1", jobsEpoch); err != nil || !ok {
				t.Fatalf("claim = %v, %v", ok, err)
			}
			wantRefusal(t, applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource(cqAccount, 2, "node"), 1), nil),
				RefusalOperationUnresolved, "a running "+kind)
			if err := db.FinishJob(ctx, "job-1", JobDone, "", "", jobsEpoch); err != nil {
				t.Fatal(err)
			}
			flipToNode(t, db) // a finished decision holds nothing
		})
	}
}

func TestAnUncertainDeliveryKeepsHoldingAndIsNotTrimmed(t *testing.T) {
	db := fenceStore(t)
	ctx := context.Background()
	for _, id := range []string{"job-uncertain", "job-refused"} {
		if _, _, err := db.ScheduleJob(ctx, deliveryJobRow(t, id, JobKindApprovedDelivery, "srq_kept"), jobsEpoch); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := db.ClaimDeliveryJob(ctx, id, jobsEpoch); err != nil || !ok {
			t.Fatalf("claim %s = %v, %v", id, ok, err)
		}
	}
	if err := db.FinishJob(ctx, "job-uncertain", JobFailed, JobFailedSendUncertain, "may have sent", jobsEpoch); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishJob(ctx, "job-refused", JobFailed, JobFailedRefused, "refused", jobsEpoch); err != nil {
		t.Fatal(err)
	}
	if err := db.TrimFinishedJobs(ctx, jobsEpoch.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := db.LoadJob(ctx, "job-refused"); found {
		t.Fatal("a refused delivery wasn't trimmed")
	}
	if _, found, _ := db.LoadJob(ctx, "job-uncertain"); !found {
		t.Fatal("a delivery that may have sent was trimmed")
	}
	wantRefusal(t, applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource(cqAccount, 2, "node"), 1), nil),
		RefusalOperationUnresolved, "an uncertain delivery")
}

// refuseReopeningSendRequest's job half: an approvedDelivery job for the request refuses asking again, as Swift's
// durable job did, even when the request itself reads failed.
func TestDeliveryJobsRefuseReopeningTheRequest(t *testing.T) {
	db := fenceStore(t)
	ctx := context.Background()
	ask := func() error {
		_, err := db.RequestSend(ctx, RequestSendInput{DraftID: "kept",
			Actor: sendrequest.Actor{ID: "local-user", Kind: sendrequest.ActorUser, RequestSend: true}, Now: jobsEpoch})
		return err
	}
	if err := ask(); err != nil {
		t.Fatal(err)
	}
	requestID := sendrequest.RequestID("kept")
	if _, _, err := db.ScheduleJob(ctx, deliveryJobRow(t, "job-approve", JobKindApprovedDelivery, requestID), jobsEpoch); err != nil {
		t.Fatal(err)
	}
	wantMessage := func(err error, message, what string) {
		t.Helper()
		var refusal *ActionRefusal
		if !errors.As(err, &refusal) || refusal.Message != message {
			t.Fatalf("%s: %v, want %q", what, err, message)
		}
	}
	wantMessage(ask(), SendRequestApprovalRunningMessage, "a scheduled approval")
	if _, ok, err := db.ClaimDeliveryJob(ctx, "job-approve", jobsEpoch); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if err := db.FinishJob(ctx, "job-approve", JobFailed, JobFailedSendUncertain, "", jobsEpoch); err != nil {
		t.Fatal(err)
	}
	wantMessage(ask(), SendRequestPossiblySentMessage, "an uncertain approval")
	// A denySend job doesn't hold a new request (Swift's job half reads approved-delivery only).
	if _, err := db.db.ExecContext(ctx, `DELETE FROM core_jobs`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.ScheduleJob(ctx, deliveryJobRow(t, "job-deny", JobKindDenySend, requestID), jobsEpoch); err != nil {
		t.Fatal(err)
	}
	if err := ask(); err != nil {
		t.Fatalf("a scheduled deny: %v", err)
	}
}

func TestApprovedDeliveryOfJobFindsItsOwnRow(t *testing.T) {
	db := fenceStore(t)
	ctx := context.Background()
	if _, found, err := db.ApprovedDeliveryOfJob(ctx, "job-1"); err != nil || found {
		t.Fatalf("before = %v, %v", found, err)
	}
	for _, m := range []Mutation{
		{Kind: MutationApprovedDelivery, AccountID: cqAccount, IdempotencyKey: "approved-delivery:srq_kept", State: MutationCompleted,
			MaxAttempts: 1, PayloadJSON: `{"requestID":"srq_kept","actorID":"local-user"}`},
		{Kind: MutationApprovedDelivery, AccountID: cqAccount, IdempotencyKey: "browser-send:k", State: MutationRunning,
			MaxAttempts: 1, PayloadJSON: `{"requestID":"srq_kept","actorID":"local-user","jobID":"job-1"}`},
	} {
		if _, _, err := db.EnqueueMutation(ctx, m, true); err != nil {
			t.Fatal(err)
		}
	}
	row, found, err := db.ApprovedDeliveryOfJob(ctx, "job-1")
	if err != nil || !found || row.IdempotencyKey != "browser-send:k" || row.State != MutationRunning {
		t.Fatalf("row = %+v, %v, %v", row, found, err)
	}
	if _, found, _ := db.ApprovedDeliveryOfJob(ctx, "job-2"); found {
		t.Fatal("another job's row")
	}
}

func TestClaimDeliveryJobTakesOnlyDecisions(t *testing.T) {
	db := fenceStore(t)
	ctx := context.Background()
	if _, _, err := db.ScheduleJob(ctx, undoJob(t, "job-undo", "kept", "h", jobsEpoch.Add(time.Minute), 1), jobsEpoch); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.ClaimDeliveryJob(ctx, "job-undo", jobsEpoch); err == nil || ok {
		t.Fatalf("an undoSend claimed as a decision: %v, %v", ok, err)
	}
	if job, _, _ := db.LoadJob(ctx, "job-undo"); job.State != JobScheduled {
		t.Fatalf("the refused claim wrote: %+v", job)
	}
	if _, ok, err := db.ClaimDeliveryJob(ctx, "job-missing", jobsEpoch); err != nil || ok {
		t.Fatalf("no job: %v, %v", ok, err)
	}
}
