//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// core_jobs (P6-j): the local job runner's table. core/engine/jobs pins the runner on a fake clock; these pin the
// store's half: schedule with its fence, replay and conflict, cancel before a claim, the runnable set, the undoSend
// claim's one transaction, carry-over across a schema bump and the account purge.

var jobsEpoch = time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)

func undoJob(t *testing.T, id, draftID, hash string, due time.Time, generation int64) Job {
	t.Helper()
	payload, err := json.Marshal(UndoSendPayload{DraftID: draftID, ExpectedHash: hash})
	if err != nil {
		t.Fatal(err)
	}
	return Job{ID: id, Kind: JobKindUndoSend, AccountID: cqAccount, DueAt: due, Payload: payload, ExpectedSourceGeneration: &generation}
}

func TestScheduleCancelAndRunnableJobs(t *testing.T) {
	db := fenceStore(t) // cqAccount Direct at generation 1, draft "kept"
	ctx := context.Background()
	stored, created, err := db.ScheduleJob(ctx, undoJob(t, "job-b", "kept", "h", jobsEpoch.Add(20*time.Second), 1), jobsEpoch)
	if err != nil || !created || stored.State != JobScheduled || !stored.RunAt.Equal(stored.DueAt) || !stored.CreatedAt.Equal(jobsEpoch) {
		t.Fatalf("schedule = %+v %v %v", stored, created, err)
	}
	if _, created, err := db.ScheduleJob(ctx, undoJob(t, "job-b", "kept", "h", jobsEpoch.Add(20*time.Second), 1), jobsEpoch.Add(time.Hour)); err != nil || created {
		t.Fatalf("replay: created %v, %v", created, err)
	}
	if _, _, err := db.ScheduleJob(ctx, undoJob(t, "job-b", "kept", "other", jobsEpoch.Add(20*time.Second), 1), jobsEpoch); !errors.Is(err, ErrJobConflict) {
		t.Fatalf("another job under the ID: %v", err)
	}
	wantSourceChanged(t, func() error {
		_, _, err := db.ScheduleJob(ctx, undoJob(t, "job-x", "kept", "h", jobsEpoch.Add(time.Minute), 2), jobsEpoch)
		return err
	}(), "decided under another generation")
	if _, _, err := db.ScheduleJob(ctx, undoJob(t, "job-a", "kept", "h", jobsEpoch.Add(10*time.Second), 1), jobsEpoch); err != nil {
		t.Fatal(err)
	}

	if next, ok, _, err := db.NextJobRun(ctx); err != nil || !ok || !next.Equal(jobsEpoch.Add(10*time.Second)) {
		t.Fatalf("next = %v %v %v", next, ok, err)
	}
	if jobs, _ := db.RunnableJobs(ctx, jobsEpoch.Add(15*time.Second), 10); len(jobs) != 1 || jobs[0].ID != "job-a" {
		t.Fatalf("runnable at +15s = %+v", jobs)
	}
	if jobs, _ := db.RunnableJobs(ctx, jobsEpoch.Add(time.Hour), 10); len(jobs) != 2 || jobs[0].ID != "job-a" || jobs[1].ID != "job-b" {
		t.Fatalf("runnable at +1h = %+v", jobs)
	}

	// Cancel takes a scheduled job only.
	if cancelled, state, err := db.CancelJob(ctx, "job-b"); err != nil || !cancelled || state != "" {
		t.Fatalf("cancel = %v %q %v", cancelled, state, err)
	}
	if cancelled, state, err := db.CancelJob(ctx, "job-b"); err != nil || cancelled || state != "" {
		t.Fatalf("cancel again = %v %q %v", cancelled, state, err)
	}
	err = db.Update(ctx, func(tx *sql.Tx) error {
		_, _, err := claimJob(ctx, tx, "job-a", jobsEpoch.Add(11*time.Second))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if cancelled, state, err := db.CancelJob(ctx, "job-a"); err != nil || cancelled || state != JobRunning {
		t.Fatalf("cancel a claimed job = %v %q %v", cancelled, state, err)
	}
	// A claimed job stays runnable (an interrupted claim) until it finishes; a retry waits for its run time.
	if jobs, _ := db.RunnableJobs(ctx, jobsEpoch, 10); len(jobs) != 1 || jobs[0].State != JobRunning || jobs[0].Attempts != 1 {
		t.Fatalf("runnable after the claim = %+v", jobs)
	}
	if err := db.RetryJob(ctx, "job-a", jobsEpoch.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	job, _, _ := db.LoadJob(ctx, "job-a")
	if job.State != JobScheduled || !job.RunAt.Equal(jobsEpoch.Add(5*time.Minute)) || !job.DueAt.Equal(jobsEpoch.Add(10*time.Second)) ||
		job.ClaimedAt == nil || !job.ClaimedAt.Equal(jobsEpoch.Add(11*time.Second)) {
		t.Fatalf("after the retry = %+v", job)
	}
	if err := db.FinishJob(ctx, "job-a", JobFailed, JobFailedSendFailed, "no", jobsEpoch.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if jobs, err := db.Jobs(ctx, JobFilter{AccountID: cqAccount, States: []string{JobFailed}}); err != nil || len(jobs) != 1 ||
		jobs[0].FailureReason != JobFailedSendFailed || jobs[0].FinishedAt == nil {
		t.Fatalf("failed jobs = %+v %v", jobs, err)
	}
	if _, ok, running, _ := db.NextJobRun(ctx); ok || running {
		t.Fatal("a finished job is still to run")
	}
	if err := db.TrimFinishedJobs(ctx, jobsEpoch.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if jobs, _ := db.Jobs(ctx, JobFilter{}); len(jobs) != 0 {
		t.Fatalf("after the trim = %+v", jobs)
	}
}

// The undoSend claim, in one transaction: a moved generation fails the job and drops an earlier claim's
// reservation (the draft stays sendable); a current one reserves the intent at the job's generation.
func TestClaimUndoSendChecksTheGenerationInItsTransaction(t *testing.T) {
	db := fenceStore(t)
	ctx := context.Background()
	draft, _, _ := db.LoadDraft(ctx, "kept")
	hash := draft.ContentHash()
	if _, _, err := db.ScheduleJob(ctx, undoJob(t, "job-ok", "kept", hash, jobsEpoch.Add(10*time.Second), 1), jobsEpoch); err != nil {
		t.Fatal(err)
	}
	claim, err := db.ClaimUndoSend(ctx, "job-ok", jobsEpoch.Add(10*time.Second))
	if err != nil || !claim.Claimed || claim.Payload.DraftID != "kept" {
		t.Fatalf("claim = %+v %v", claim, err)
	}
	if got := fenceCount(t, db, `SELECT count(*) FROM direct_send_intents WHERE draft_id = 'kept' AND state = 'reserved' AND source_generation = 1`); got != 1 {
		t.Fatal("the claim did not reserve the intent at the job's generation")
	}
	// The process stops here (the claim committed); the account then joins its Node.
	flipToNode(t, db)
	claim, err = db.ClaimUndoSend(ctx, "job-ok", jobsEpoch.Add(time.Minute))
	if err != nil || claim.Claimed || claim.FailedReason != JobFailedSourceChanged {
		t.Fatalf("claim after the flip = %+v %v", claim, err)
	}
	if job, _, _ := db.LoadJob(ctx, "job-ok"); job.State != JobFailed || job.FailureReason != JobFailedSourceChanged || job.Attempts != 2 {
		t.Fatalf("job = %+v", job)
	}
	if got := fenceCount(t, db, `SELECT count(*) FROM direct_send_intents WHERE draft_id = 'kept'`); got != 0 {
		t.Fatal("the failed job left its reservation")
	}
	if got := fenceCount(t, db, `SELECT count(*) FROM drafts WHERE id = 'kept'`); got != 1 {
		t.Fatal("the failed job lost the draft")
	}
	// A finished job isn't claimed again.
	if claim, err := db.ClaimUndoSend(ctx, "job-ok", jobsEpoch.Add(time.Hour)); err != nil || claim.Claimed || claim.FailedReason != "" || claim.AlreadySent {
		t.Fatalf("claim of a failed job = %+v %v", claim, err)
	}
}

// An Undo Send waiting to go out survives a schema bump: core_jobs is carried over.
func TestJobsAreCarriedOverASchemaBump(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	payload := `{"draftID":"d1","expectedHash":"h"}`
	mustExec(t, db.db, `INSERT INTO core_jobs (id, kind, account_id, due_at, run_at, payload_json, state, attempts, expected_source_generation, created_at)
        VALUES ('job-1', 'undoSend', 'acc', 100, 100, '`+payload+`', 'scheduled', 0, 1, 90)`)
	mustExec(t, db.db, `PRAGMA user_version = 12`)
	_ = db.Close()

	db = openStore(t, dir, store.Writer)
	if !db.WasReset() {
		t.Fatal("a schema 12 file wasn't started over")
	}
	job, found, err := db.LoadJob(context.Background(), "job-1")
	if err != nil || !found || job.State != JobScheduled || string(job.Payload) != payload || job.ExpectedSourceGeneration == nil || *job.ExpectedSourceGeneration != 1 {
		t.Fatalf("carried job = %+v %v %v", job, found, err)
	}
}

func TestPurgeAccountMailDeletesTheAccountsJobs(t *testing.T) {
	db := fenceStore(t)
	ctx := context.Background()
	if _, _, err := db.ScheduleJob(ctx, undoJob(t, "job-mine", "kept", "h", jobsEpoch, 1), jobsEpoch); err != nil {
		t.Fatal(err)
	}
	other := undoJob(t, "job-other", "d", "h", jobsEpoch, 1)
	other.AccountID, other.ExpectedSourceGeneration = "other", nil
	if _, _, err := db.ScheduleJob(ctx, other, jobsEpoch); err != nil {
		t.Fatal(err)
	}
	if err := applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": cqAccount, "expectedDirectGeneration": 1}, nil); err != nil {
		t.Fatal(err)
	}
	if jobs, _ := db.Jobs(ctx, JobFilter{}); len(jobs) != 1 || jobs[0].ID != "job-other" {
		t.Fatalf("jobs after the purge = %+v", jobs)
	}
}

// A claim that failed (its transaction rolled back) leaves the job scheduled; RetryJob still moves its run time, so
// the runner waits instead of taking it again at once.
func TestRetryJobMovesAnUnclaimedJob(t *testing.T) {
	db := fenceStore(t)
	ctx := context.Background()
	if _, _, err := db.ScheduleJob(ctx, undoJob(t, "job-r", "kept", "h", jobsEpoch, 1), jobsEpoch); err != nil {
		t.Fatal(err)
	}
	if err := db.RetryJob(ctx, "job-r", jobsEpoch.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if jobs, _ := db.RunnableJobs(ctx, jobsEpoch.Add(30*time.Second), 10); len(jobs) != 0 {
		t.Fatalf("runnable before the retry time = %+v", jobs)
	}
}
