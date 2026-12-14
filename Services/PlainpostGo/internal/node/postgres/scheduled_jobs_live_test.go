package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type stubHandler struct{ kind string }

func (h stubHandler) Kind() string                                                { return h.kind }
func (h stubHandler) Run(context.Context, scheduler.Job, scheduler.Outcome) error { return nil }

func schedulerFixture(t *testing.T) (*Repository, identity.LogicalMailboxID, *scheduler.Registry) {
	t.Helper()
	repository, logical := liveRepository(t)
	if _, err := repository.pool.Exec(context.Background(), "INSERT INTO node_logical_mailboxes(account_id,id,authority_epoch) VALUES($1,$2,1)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	registry := scheduler.NewRegistry()
	registry.Register(stubHandler{kind: scheduler.KindFollowUp})
	return repository, logical, registry
}

func scheduleOp(t *testing.T, logical identity.LogicalMailboxID, key, jobID string, due time.Time) scheduler.SignedOperation {
	t.Helper()
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	return scheduler.SignedOperation{IdempotencyKey: key, Digest: sha256.Sum256([]byte(key + jobID + due.String())), Device: device, LogicalMailbox: logical, AuthorityEpoch: 1, Operation: scheduler.OperationSchedule, JobID: jobID, JobKind: scheduler.KindFollowUp, DueAt: &due, Payload: []byte(`{"thread_id":"t1"}`)}
}

func TestLiveScheduleUpdateCancelAndIdempotentReplay(t *testing.T) {
	repository, logical, registry := schedulerFixture(t)
	ctx := context.Background()
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	op := scheduleOp(t, logical, "op-1", "job-1", due)
	result, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, op, registry)
	if err != nil || result.State != scheduler.ResultApplied {
		t.Fatalf("schedule = %#v, %v", result, err)
	}
	replay, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, op, registry)
	if err != nil || replay.State != scheduler.ResultApplied {
		t.Fatalf("replay = %#v, %v", replay, err)
	}
	changed := op
	changed.Digest[0] ^= 1
	if _, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, changed, registry); !errors.Is(err, scheduler.ErrConflict) {
		t.Fatalf("reused key = %v", err)
	}
	later := due.Add(time.Hour)
	update := scheduler.SignedOperation{IdempotencyKey: "op-2", Digest: sha256.Sum256([]byte("op-2")), Device: op.Device, LogicalMailbox: logical, AuthorityEpoch: 1, Operation: scheduler.OperationUpdate, JobID: "job-1", DueAt: &later}
	if result, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, update, registry); err != nil || result.State != scheduler.ResultApplied {
		t.Fatalf("update = %#v, %v", result, err)
	}
	jobs, err := repository.ScheduledJobs(ctx, liveAccount, logical, scheduler.KindFollowUp)
	if err != nil || len(jobs) != 1 || !jobs[0].DueAt.Equal(later) || jobs[0].State != "scheduled" {
		t.Fatalf("jobs = %#v, %v", jobs, err)
	}
	cancel := scheduler.SignedOperation{IdempotencyKey: "op-3", Digest: sha256.Sum256([]byte("op-3")), Device: op.Device, LogicalMailbox: logical, AuthorityEpoch: 1, Operation: scheduler.OperationCancel, JobID: "job-1"}
	if result, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, cancel, registry); err != nil || result.State != scheduler.ResultApplied {
		t.Fatalf("cancel = %#v, %v", result, err)
	}
	again := cancel
	again.IdempotencyKey, again.Digest = "op-4", sha256.Sum256([]byte("op-4"))
	if result, _ := repository.ApplyScheduledJobOperation(ctx, liveAccount, again, registry); result.State != scheduler.ResultRejected {
		t.Fatalf("cancel of a cancelled job = %#v", result)
	}
}

func TestLiveUnknownJobKindAndStaleAuthorityAreRefused(t *testing.T) {
	repository, logical, registry := schedulerFixture(t)
	op := scheduleOp(t, logical, "op-1", "job-1", time.Now().Add(time.Hour))
	op.JobKind = "not_registered"
	if result, err := repository.ApplyScheduledJobOperation(context.Background(), liveAccount, op, registry); err != nil || result.State != scheduler.ResultRejected {
		t.Fatalf("unknown kind = %#v, %v", result, err)
	}
	stale := scheduleOp(t, logical, "op-2", "job-2", time.Now().Add(time.Hour))
	stale.AuthorityEpoch = 9
	if _, err := repository.ApplyScheduledJobOperation(context.Background(), liveAccount, stale, registry); !errors.Is(err, scheduler.ErrConflict) {
		t.Fatalf("stale authority = %v", err)
	}
}

func TestLiveClaimIsExclusiveMarksLatenessAndBacksOff(t *testing.T) {
	repository, logical, registry := schedulerFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, scheduleOp(t, logical, "op-1", "late", now.Add(-10*time.Minute)), registry); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, scheduleOp(t, logical, "op-2", "future", now.Add(time.Hour)), registry); err != nil {
		t.Fatal(err)
	}
	first, err := repository.ClaimDueJobs(ctx, "worker-a", now, scheduler.LeaseDuration, 10)
	if err != nil || len(first) != 1 || first[0].Job.ID != "late" || first[0].LateBy < 9*time.Minute || first[0].Job.Attempts != 1 || first[0].Job.AccountID != liveAccount.String() {
		t.Fatalf("first claim = %#v, %v", first, err)
	}
	second, err := repository.ClaimDueJobs(ctx, "worker-b", now, scheduler.LeaseDuration, 10)
	if err != nil || len(second) != 0 {
		t.Fatalf("a leased job was claimed twice: %#v, %v", second, err)
	}
	if err := repository.RetryJob(ctx, first[0], now.Add(scheduler.Backoff(1)), "busy"); err != nil {
		t.Fatal(err)
	}
	if early, _ := repository.ClaimDueJobs(ctx, "worker-b", now.Add(10*time.Second), scheduler.LeaseDuration, 10); len(early) != 0 {
		t.Fatalf("claimed before its backoff: %#v", early)
	}
	again, err := repository.ClaimDueJobs(ctx, "worker-b", now.Add(scheduler.Backoff(1)), scheduler.LeaseDuration, 10)
	if err != nil || len(again) != 1 || again[0].Job.Attempts != 2 {
		t.Fatalf("after backoff = %#v, %v", again, err)
	}
	if err := repository.CompleteJob(ctx, first[0], now); !errors.Is(err, scheduler.ErrLeaseLost) {
		t.Fatalf("an old lease completed the job: %v", err)
	}
	if err := repository.CompleteJob(ctx, again[0], now); err != nil {
		t.Fatal(err)
	}
	jobs, _ := repository.ScheduledJobs(ctx, liveAccount, logical, scheduler.KindFollowUp)
	for _, job := range jobs {
		if job.ID == "late" && (job.State != "done" || job.LateBySeconds == nil || *job.LateBySeconds < 540) {
			t.Fatalf("late job = %#v", job)
		}
	}
}

func TestLiveScheduledJobLeaseExpiryIsReclaimedAndExhaustedJobsFail(t *testing.T) {
	repository, logical, registry := schedulerFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, scheduleOp(t, logical, "op-1", "job", now.Add(-time.Second)), registry); err != nil {
		t.Fatal(err)
	}
	claim, _ := repository.ClaimDueJobs(ctx, "dead-worker", now, scheduler.LeaseDuration, 1)
	reclaimed, err := repository.ClaimDueJobs(ctx, "worker-b", now.Add(scheduler.LeaseDuration+time.Second), scheduler.LeaseDuration, 1)
	if err != nil || len(claim) != 1 || len(reclaimed) != 1 || reclaimed[0].Job.Attempts != 2 || reclaimed[0].Exhausted {
		t.Fatalf("reclaim = %#v, %v", reclaimed, err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_scheduled_jobs SET attempts=6 WHERE account_id=$1 AND id='job'", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	exhausted, err := repository.ClaimDueJobs(ctx, "worker-c", now.Add(2*scheduler.LeaseDuration+2*time.Second), scheduler.LeaseDuration, 1)
	if err != nil || len(exhausted) != 1 || !exhausted[0].Exhausted || exhausted[0].Job.Attempts != 6 {
		t.Fatalf("exhausted claim = %#v, %v", exhausted, err)
	}
	observed := false
	if err := repository.FailJob(ctx, exhausted[0], now, "lease expired after the last attempt", func(context.Context, scheduler.Tx) error { observed = true; return nil }); err != nil || !observed {
		t.Fatalf("fail = %v observed=%v", err, observed)
	}
}

func TestLiveRenewJobLeaseKeepsAClaimAndFencesAStaleOne(t *testing.T) {
	repository, logical, registry := schedulerFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, scheduleOp(t, logical, "op-1", "job", now.Add(-time.Second)), registry); err != nil {
		t.Fatal(err)
	}
	first, err := repository.ClaimDueJobs(ctx, "worker-a", now, scheduler.LeaseDuration, 1)
	if err != nil || len(first) != 1 || !first[0].LeaseUntil.Equal(now.Add(scheduler.LeaseDuration)) {
		t.Fatalf("claim = %#v, %v", first, err)
	}
	if err := repository.RenewJobLease(ctx, first[0], now.Add(3*scheduler.LeaseDuration)); err != nil {
		t.Fatal(err)
	}
	if stolen, _ := repository.ClaimDueJobs(ctx, "worker-b", now.Add(scheduler.LeaseDuration+time.Second), scheduler.LeaseDuration, 1); len(stolen) != 0 {
		t.Fatalf("a renewed lease was reclaimed: %#v", stolen)
	}
	second, err := repository.ClaimDueJobs(ctx, "worker-b", now.Add(3*scheduler.LeaseDuration+time.Second), scheduler.LeaseDuration, 1)
	if err != nil || len(second) != 1 {
		t.Fatalf("reclaim after the renewed lease = %#v, %v", second, err)
	}
	if err := repository.RenewJobLease(ctx, first[0], now.Add(10*scheduler.LeaseDuration)); !errors.Is(err, scheduler.ErrLeaseLost) {
		t.Fatalf("a stale claim renewed the lease: %v", err)
	}
}

func TestLiveAuthorityLookupFailureIsNotReportedAsAConflict(t *testing.T) {
	repository, logical, registry := schedulerFixture(t)
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, "ALTER TABLE node_logical_mailboxes RENAME COLUMN authority_epoch TO authority_epoch_broken"); err != nil {
		t.Fatal(err)
	}
	_, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, scheduleOp(t, logical, "op-1", "job-1", time.Now().Add(time.Hour)), registry)
	if err == nil || errors.Is(err, scheduler.ErrConflict) {
		t.Fatalf("a database failure must surface as itself, got %v", err)
	}
}

func TestLiveReleasedJobIsClaimableAgainWithoutLosingAnAttempt(t *testing.T) {
	repository, logical, registry := schedulerFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, scheduleOp(t, logical, "op-1", "job", now.Add(-time.Second)), registry); err != nil {
		t.Fatal(err)
	}
	first, err := repository.ClaimDueJobs(ctx, "worker-a", now, scheduler.LeaseDuration, 1)
	if err != nil || len(first) != 1 || first[0].Job.Attempts != 1 {
		t.Fatalf("claim = %#v, %v", first, err)
	}
	if err := repository.ReleaseJob(ctx, first[0]); err != nil {
		t.Fatal(err)
	}
	if err := repository.ReleaseJob(ctx, first[0]); !errors.Is(err, scheduler.ErrLeaseLost) {
		t.Fatalf("a released claim released the job again: %v", err)
	}
	again, err := repository.ClaimDueJobs(ctx, "worker-b", now, scheduler.LeaseDuration, 1)
	if err != nil || len(again) != 1 || again[0].Job.Attempts != 1 {
		t.Fatalf("reclaim right after release = %#v, %v", again, err)
	}
}

// A deferred job (its draft still being filed) is due again at its own time and keeps
// the attempt the claim used, so waiting never runs it out of attempts.
func TestLiveDeferredJobComesBackLaterWithoutLosingAnAttempt(t *testing.T) {
	repository, logical, registry := schedulerFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, scheduleOp(t, logical, "op-1", "job", now.Add(-time.Second)), registry); err != nil {
		t.Fatal(err)
	}
	first, err := repository.ClaimDueJobs(ctx, "worker-a", now, scheduler.LeaseDuration, 1)
	if err != nil || len(first) != 1 || first[0].Job.Attempts != 1 {
		t.Fatalf("claim = %#v, %v", first, err)
	}
	if err := repository.DeferJob(ctx, first[0], now.Add(10*time.Second), "filing"); err != nil {
		t.Fatal(err)
	}
	if err := repository.DeferJob(ctx, first[0], now.Add(10*time.Second), "filing"); !errors.Is(err, scheduler.ErrLeaseLost) {
		t.Fatalf("a deferred claim deferred the job again: %v", err)
	}
	if early, err := repository.ClaimDueJobs(ctx, "worker-b", now.Add(9*time.Second), scheduler.LeaseDuration, 1); err != nil || len(early) != 0 {
		t.Fatalf("claim before the deferral ended = %#v, %v", early, err)
	}
	again, err := repository.ClaimDueJobs(ctx, "worker-b", now.Add(10*time.Second), scheduler.LeaseDuration, 1)
	if err != nil || len(again) != 1 || again[0].Job.Attempts != 1 {
		t.Fatalf("reclaim after the deferral = %#v, %v", again, err)
	}
}

func TestLiveAStaleClaimCannotFinishAJobTheSameOwnerReclaimed(t *testing.T) {
	repository, logical, registry := schedulerFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, scheduleOp(t, logical, "op-1", "job", now.Add(-time.Second)), registry); err != nil {
		t.Fatal(err)
	}
	stale, err := repository.ClaimDueJobs(ctx, "worker-a", now, scheduler.LeaseDuration, 1)
	if err != nil || len(stale) != 1 {
		t.Fatalf("claim = %#v, %v", stale, err)
	}
	later := now.Add(scheduler.LeaseDuration + time.Second)
	current, err := repository.ClaimDueJobs(ctx, "worker-a", later, scheduler.LeaseDuration, 1)
	if err != nil || len(current) != 1 || current[0].Job.Attempts != 2 {
		t.Fatalf("same-owner reclaim = %#v, %v", current, err)
	}
	noop := func(context.Context, scheduler.Tx) error { return nil }
	for name, call := range map[string]error{
		"complete": repository.CompleteJob(ctx, stale[0], later),
		"retry":    repository.RetryJob(ctx, stale[0], later, "busy"),
		"fail":     repository.FailJob(ctx, stale[0], later, "x", noop),
		"release":  repository.ReleaseJob(ctx, stale[0]),
	} {
		if !errors.Is(call, scheduler.ErrLeaseLost) {
			t.Fatalf("%s by a stale claim = %v", name, call)
		}
	}
	if err := repository.CompleteJob(ctx, current[0], later); err != nil {
		t.Fatal(err)
	}
}

func TestLiveScheduledJobsListsEveryActiveJobBeyondTheFinishedLimit(t *testing.T) {
	repository, logical, registry := schedulerFixture(t)
	registry.Register(stubHandler{kind: scheduler.KindScheduledSend})
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	finished := scheduledJobsFinishedLimit + 5
	for _, kind := range []string{scheduler.KindFollowUp, scheduler.KindScheduledSend} {
		// Finished jobs all due earlier than the active ones, so a plain "ORDER BY due_at LIMIT" would fill up with them.
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload,state)
			SELECT $1, $4 || '-done-' || n, $2, $3, $5::timestamptz - (n || ' minutes')::interval, '{}'::bytea, 'done' FROM generate_series(1,$6) n`,
			liveAccount.String(), logical.Bytes(), kind, kind, now.Add(-time.Hour), finished); err != nil {
			t.Fatal(err)
		}
		for i, state := range []string{"scheduled", "running"} {
			id := kind + "-active-" + state
			due := now.Add(time.Duration(i+1) * 24 * time.Hour)
			if state == "running" {
				if _, err := repository.pool.Exec(ctx, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload,state,lease_owner,lease_until,attempts)
					VALUES($1,$2,$3,$4,$5,'{}'::bytea,'running','w',$6,1)`, liveAccount.String(), id, logical.Bytes(), kind, due, now.Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if _, err := repository.pool.Exec(ctx, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload,state) VALUES($1,$2,$3,$4,$5,'{}'::bytea,'scheduled')`,
				liveAccount.String(), id, logical.Bytes(), kind, due); err != nil {
				t.Fatal(err)
			}
		}
		jobs, err := repository.ScheduledJobs(ctx, liveAccount, logical, kind)
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) != scheduledJobsFinishedLimit+2 {
			t.Fatalf("%s listing has %d jobs, want %d (limit applies to finished jobs only)", kind, len(jobs), scheduledJobsFinishedLimit+2)
		}
		active := map[string]string{}
		for _, job := range jobs {
			if job.State == "scheduled" || job.State == "running" {
				active[job.ID] = job.State
			}
		}
		if active[kind+"-active-scheduled"] != "scheduled" || active[kind+"-active-running"] != "running" {
			t.Fatalf("%s active jobs missing from the listing: %#v", kind, active)
		}
		if last := jobs[len(jobs)-1]; last.ID != kind+"-active-running" || jobs[len(jobs)-2].ID != kind+"-active-scheduled" {
			t.Fatalf("%s listing is not in due order: tail %q, %q", kind, jobs[len(jobs)-2].ID, last.ID)
		}
	}
}

// TestLiveDueJobTenantsOnlyHeldTenants: the dispatcher's query
// returns only tenants the holder leases that have a due job, by the
// ClaimDueJobs predicate.
func TestLiveDueJobTenantsOnlyHeldTenants(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	// Each tenant's seeded job is due in an hour.
	later := time.Now().UTC().Add(2 * time.Hour)
	claims, err := f.runtime.ClaimTenantRuntimes(ctx, "dispatch-a", "https://a.cell.test:8443", time.Minute, 1, nil)
	if err != nil || len(claims) != 1 {
		t.Fatalf("ClaimTenantRuntimes(dispatch-a) = %+v, %v; want one tenant", claims, err)
	}
	held := claims[0].Tenant
	other := f.a.record.ID
	if other == held {
		other = f.b.record.ID
	}
	due, err := f.runtime.DueJobTenants(ctx, "dispatch-a", later, 16)
	if err != nil || len(due) != 1 || due[0] != held {
		t.Fatalf("DueJobTenants(both due, holds one) = %v, %v; want [%s]", due, err, held)
	}
	// The other tenant is due too but not held: an unknown holder sees nothing.
	if due, err := f.runtime.DueJobTenants(ctx, "dispatch-nobody", later, 16); err != nil || len(due) != 0 {
		t.Fatalf("DueJobTenants(holds none) = %v, %v; want []", due, err)
	}
	if claims, err := f.runtime.ClaimTenantRuntimes(ctx, "dispatch-b", "https://b.cell.test:8443", time.Minute, 1, nil); err != nil || len(claims) != 1 || claims[0].Tenant != other {
		t.Fatalf("ClaimTenantRuntimes(dispatch-b) = %+v, %v; want %s", claims, err, other)
	}
	if due, err := f.runtime.DueJobTenants(ctx, "dispatch-b", later, 16); err != nil || len(due) != 1 || due[0] != other {
		t.Fatalf("DueJobTenants(dispatch-b) = %v, %v; want [%s]", due, err, other)
	}
	// Nothing is due yet.
	if due, err := f.runtime.DueJobTenants(ctx, "dispatch-a", time.Now().UTC(), 16); err != nil || len(due) != 0 {
		t.Fatalf("DueJobTenants(nothing due) = %v, %v; want []", due, err)
	}
	// A job waiting for its retry is not due before next_attempt_at.
	if _, err := f.owner.raw.Exec(ctx, "UPDATE node_scheduled_jobs SET next_attempt_at=$1 WHERE tenant_id=$2", later.Add(time.Hour), held.String()); err != nil {
		t.Fatal(err)
	}
	if due, err := f.runtime.DueJobTenants(ctx, "dispatch-a", later, 16); err != nil || len(due) != 0 {
		t.Fatalf("DueJobTenants(retry pending) = %v, %v; want []", due, err)
	}
	// A running job whose lease expired is due again; one still leased is not.
	if _, err := f.owner.raw.Exec(ctx, "UPDATE node_scheduled_jobs SET state='running',lease_owner='w',lease_until=$1,next_attempt_at=NULL WHERE tenant_id=$2", later, held.String()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if due, err := f.runtime.DueJobTenants(ctx, "dispatch-a", now, 16); err != nil || len(due) != 0 {
		t.Fatalf("DueJobTenants(running, leased) = %v, %v; want []", due, err)
	}
	if due, err := f.runtime.DueJobTenants(ctx, "dispatch-a", later, 16); err != nil || len(due) != 1 || due[0] != held {
		t.Fatalf("DueJobTenants(running, lease expired) = %v, %v; want [%s]", due, err, held)
	}
	// A finished job is never due.
	if _, err := f.owner.raw.Exec(ctx, "UPDATE node_scheduled_jobs SET state='done',lease_owner=NULL,lease_until=NULL WHERE tenant_id=$1", held.String()); err != nil {
		t.Fatal(err)
	}
	if due, err := f.runtime.DueJobTenants(ctx, "dispatch-a", later, 16); err != nil || len(due) != 0 {
		t.Fatalf("DueJobTenants(done) = %v, %v; want []", due, err)
	}
	// A released lease no longer counts.
	if err := f.runtime.ReleaseTenantRuntime(ctx, "dispatch-b", TenantRuntimeClaim{Tenant: other, Fence: 1}); err != nil {
		t.Fatal(err)
	}
	if due, err := f.runtime.DueJobTenants(ctx, "dispatch-b", later, 16); err != nil || len(due) != 0 {
		t.Fatalf("DueJobTenants(released) = %v, %v; want []", due, err)
	}
	for _, bad := range []struct {
		holder string
		now    time.Time
		limit  int
	}{{"", later, 1}, {strings.Repeat("h", 129), later, 1}, {"dispatch-a", time.Time{}, 1}, {"dispatch-a", later, 0}} {
		if _, err := f.runtime.DueJobTenants(ctx, bad.holder, bad.now, bad.limit); err == nil {
			t.Fatalf("DueJobTenants(%q, %v, %d) accepted invalid arguments", bad.holder, bad.now, bad.limit)
		}
	}
}

// TestLiveDueJobTenantsLimit: at most limit tenants come back.
func TestLiveDueJobTenantsLimit(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	if claims, err := f.runtime.ClaimTenantRuntimes(ctx, "dispatch-all", "https://all.cell.test:8443", time.Minute, 8, nil); err != nil || len(claims) != 2 {
		t.Fatalf("ClaimTenantRuntimes = %+v, %v; want both tenants", claims, err)
	}
	later := time.Now().UTC().Add(2 * time.Hour)
	if due, err := f.runtime.DueJobTenants(ctx, "dispatch-all", later, 16); err != nil || len(due) != 2 {
		t.Fatalf("DueJobTenants(limit 16) = %v, %v; want both tenants", due, err)
	}
	if due, err := f.runtime.DueJobTenants(ctx, "dispatch-all", later, 1); err != nil || len(due) != 1 {
		t.Fatalf("DueJobTenants(limit 1) = %v, %v; want one tenant", due, err)
	}
}

// TestLiveDueJobTenantsRevealsNoJobData: the definer function
// returns tenant IDs only, the runtime role may execute it, and PUBLIC may not.
func TestLiveDueJobTenantsRevealsNoJobData(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	var result, arguments string
	var setof, outColumns, definer, public, runtime bool
	if err := f.owner.raw.QueryRow(ctx, `SELECT pg_get_function_result(p.oid), pg_get_function_identity_arguments(p.oid), p.proretset,
  p.proallargtypes IS NOT NULL, p.prosecdef, has_function_privilege('public', p.oid, 'EXECUTE'), has_function_privilege($1, p.oid, 'EXECUTE')
FROM pg_proc p WHERE p.pronamespace = current_schema()::regnamespace AND p.proname = 'plainpost_due_job_tenants'`, f.role).
		Scan(&result, &arguments, &setof, &outColumns, &definer, &public, &runtime); err != nil {
		t.Fatalf("plainpost_due_job_tenants catalog row: %v", err)
	}
	if result != "SETOF uuid" || !setof || outColumns || !definer {
		t.Fatalf("plainpost_due_job_tenants returns %q (setof=%t, out columns=%t, definer=%t); want SETOF uuid from a SECURITY DEFINER function", result, setof, outColumns, definer)
	}
	if arguments != "p_holder text, p_now timestamp with time zone, p_limit integer" {
		t.Fatalf("plainpost_due_job_tenants arguments = %q", arguments)
	}
	if public || !runtime {
		t.Fatalf("EXECUTE on plainpost_due_job_tenants: PUBLIC=%t runtime=%t; want false, true", public, runtime)
	}
	// The runtime role calls it without a tenant in context.
	if due, err := f.runtime.DueJobTenants(ctx, "dispatch-rt", time.Now().UTC().Add(2*time.Hour), 16); err != nil || len(due) != 0 {
		t.Fatalf("runtime DueJobTenants(holds none) = %v, %v; want []", due, err)
	}
	if claims, err := f.runtime.ClaimTenantRuntimes(ctx, "dispatch-rt", "https://rt.cell.test:8443", time.Minute, 8, nil); err != nil || len(claims) != 2 {
		t.Fatalf("ClaimTenantRuntimes = %+v, %v", claims, err)
	}
	due, err := f.runtime.DueJobTenants(ctx, "dispatch-rt", time.Now().UTC().Add(2*time.Hour), 16)
	if err != nil || len(due) != 2 {
		t.Fatalf("runtime DueJobTenants(holds both) = %v, %v; want both tenants", due, err)
	}
	seen := map[tenant.ID]bool{due[0]: true, due[1]: true}
	if !seen[f.a.record.ID] || !seen[f.b.record.ID] {
		t.Fatalf("runtime DueJobTenants = %v; want A and B", due)
	}
}

// observingHandler is a follow_up handler whose schedule observer returns err.
type observingHandler struct {
	stubHandler
	err *error
}

func (h observingHandler) OnScheduled(context.Context, scheduler.Tx, scheduler.Job) error {
	return *h.err
}
func (h observingHandler) OnUpdated(context.Context, scheduler.Tx, scheduler.Job) error {
	return *h.err
}
func (h observingHandler) OnCancelled(context.Context, scheduler.Tx, scheduler.Job) error { return nil }

// A key outage in a schedule observer (its draft read cannot open sealed content) is
// no veto: the operation fails with no receipt and no job change, and the device's
// retry under the same idempotency key applies once the key is back.
func TestLiveScheduleObserverKeyOutageLeavesNoReceipt(t *testing.T) {
	repository, logical, _ := schedulerFixture(t)
	ctx := context.Background()
	var observerErr error
	registry := scheduler.NewRegistry()
	registry.Register(observingHandler{stubHandler: stubHandler{kind: scheduler.KindFollowUp}, err: &observerErr})
	outage := scheduler.Retryable(fmt.Errorf("read draft: %w", tenantkeys.ErrUnavailable))
	receipts := func(key string) int {
		t.Helper()
		var n int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_scheduled_job_operations WHERE account_id=$1 AND idempotency_key=$2", liveAccount.String(), key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Second)

	schedule := scheduleOp(t, logical, "op-s", "job-1", due)
	observerErr = outage
	if result, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, schedule, registry); !errors.Is(err, tenantkeys.ErrUnavailable) {
		t.Fatalf("schedule during a key outage = %#v, %v; want the outage as an error", result, err)
	}
	if n := receipts("op-s"); n != 0 {
		t.Fatalf("receipts after the outage = %d, want none", n)
	}
	if jobs, err := repository.ScheduledJobs(ctx, liveAccount, logical, scheduler.KindFollowUp); err != nil || len(jobs) != 0 {
		t.Fatalf("jobs after the outage = %#v, %v; want none", jobs, err)
	}
	observerErr = nil
	if result, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, schedule, registry); err != nil || result.State != scheduler.ResultApplied {
		t.Fatalf("retried schedule = %#v, %v; want applied", result, err)
	}

	later := due.Add(time.Hour)
	update := scheduler.SignedOperation{IdempotencyKey: "op-u", Digest: sha256.Sum256([]byte("op-u")), Device: schedule.Device, LogicalMailbox: logical, AuthorityEpoch: 1, Operation: scheduler.OperationUpdate, JobID: "job-1", DueAt: &later}
	observerErr = outage
	if result, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, update, registry); !errors.Is(err, tenantkeys.ErrUnavailable) {
		t.Fatalf("update during a key outage = %#v, %v; want the outage as an error", result, err)
	}
	if n := receipts("op-u"); n != 0 {
		t.Fatalf("update receipts after the outage = %d, want none", n)
	}
	if jobs, _ := repository.ScheduledJobs(ctx, liveAccount, logical, scheduler.KindFollowUp); len(jobs) != 1 || !jobs[0].DueAt.Equal(due) {
		t.Fatalf("jobs after the failed update = %#v; want the original time", jobs)
	}
	observerErr = nil
	if result, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, update, registry); err != nil || result.State != scheduler.ResultApplied {
		t.Fatalf("retried update = %#v, %v; want applied", result, err)
	}

	// A veto is still a recorded rejection.
	observerErr = errors.New("That time has passed. Pick another.")
	veto := scheduleOp(t, logical, "op-v", "job-2", due)
	if result, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, veto, registry); err != nil || result.State != scheduler.ResultRejected || receipts("op-v") != 1 {
		t.Fatalf("veto = %#v, %v; want a recorded rejection", result, err)
	}
}

// A destroyed key or a sealed draft that never opens is a recorded rejection at
// schedule time even when the observer marked the read Retryable: retrying could
// never apply, so the device must not be told to try again for ever.
func TestLiveSchedulePermanentKeyErrorIsARecordedRejection(t *testing.T) {
	repository, logical, _ := schedulerFixture(t)
	ctx := context.Background()
	var observerErr error
	registry := scheduler.NewRegistry()
	registry.Register(observingHandler{stubHandler: stubHandler{kind: scheduler.KindFollowUp}, err: &observerErr})
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	for i, cause := range []error{tenantkeys.ErrDestroyed, tenantkeys.ErrCorrupt, contentseal.ErrCorrupt} {
		observerErr = scheduler.Retryable(fmt.Errorf("read draft: %w", cause))
		key := fmt.Sprintf("op-p%d", i)
		result, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, scheduleOp(t, logical, key, fmt.Sprintf("job-p%d", i), due), registry)
		if err != nil || result.State != scheduler.ResultRejected {
			t.Fatalf("%v at schedule time = %#v, %v; want a recorded rejection", cause, result, err)
		}
		var n int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_scheduled_job_operations WHERE account_id=$1 AND idempotency_key=$2 AND result_state='rejected'", liveAccount.String(), key).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%v receipts = %d, %v; want one rejected receipt", cause, n, err)
		}
	}
}

// HoldExhaustedJob keeps an Exhausted job's attempts: the next claim is Exhausted
// again, so the worker retries its failure, never its handler.
func TestLiveHeldExhaustedJobIsClaimedExhaustedAgain(t *testing.T) {
	repository, logical, registry := schedulerFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := repository.ApplyScheduledJobOperation(ctx, liveAccount, scheduleOp(t, logical, "op-1", "job", now.Add(-time.Second)), registry); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_scheduled_jobs SET state='running',lease_owner='dead',lease_until=$2,attempts=$3 WHERE account_id=$1 AND id='job'", liveAccount.String(), now.Add(-time.Second), scheduler.MaxAttempts); err != nil {
		t.Fatal(err)
	}
	exhausted, err := repository.ClaimDueJobs(ctx, "worker-a", now, scheduler.LeaseDuration, 1)
	if err != nil || len(exhausted) != 1 || !exhausted[0].Exhausted {
		t.Fatalf("exhausted claim = %#v, %v", exhausted, err)
	}
	if err := repository.HoldExhaustedJob(ctx, exhausted[0], now.Add(scheduler.KeyRetryDelay), "Not sent"); err != nil {
		t.Fatal(err)
	}
	if early, _ := repository.ClaimDueJobs(ctx, "worker-b", now.Add(time.Second), scheduler.LeaseDuration, 1); len(early) != 0 {
		t.Fatalf("claimed before the hold ended: %#v", early)
	}
	again, err := repository.ClaimDueJobs(ctx, "worker-b", now.Add(scheduler.KeyRetryDelay), scheduler.LeaseDuration, 1)
	if err != nil || len(again) != 1 || !again[0].Exhausted || again[0].Job.Attempts != scheduler.MaxAttempts {
		t.Fatalf("claim after the hold = %#v, %v; want Exhausted at MaxAttempts", again, err)
	}
	if err := repository.HoldExhaustedJob(ctx, exhausted[0], now, "stale"); !errors.Is(err, scheduler.ErrLeaseLost) {
		t.Fatalf("stale hold = %v, want ErrLeaseLost", err)
	}
}

func TestLiveScheduledSendsCreatedSince(t *testing.T) {
	repository, logical, _ := schedulerFixture(t)
	ctx := context.Background()
	due := time.Now().UTC().Add(time.Hour)
	for id, kind := range map[string]string{"cap-a": scheduler.KindScheduledSend, "cap-b": scheduler.KindScheduledSend, "cap-old": scheduler.KindScheduledSend, "cap-follow": scheduler.KindFollowUp} {
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload,state) VALUES($1,$2,$3,$4,$5,'{}'::bytea,'scheduled')`,
			liveAccount.String(), id, logical.Bytes(), kind, due); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repository.pool.Exec(ctx, `UPDATE node_scheduled_jobs SET created_at=clock_timestamp()-interval '25 hours' WHERE account_id=$1 AND id='cap-old'`, liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	count, err := repository.ScheduledSendsCreatedSince(ctx, liveAccount, time.Now().Add(-24*time.Hour))
	if err != nil || count != 2 {
		t.Fatalf("ScheduledSendsCreatedSince = %d, %v; want 2", count, err)
	}
	for id, want := range map[string]bool{"cap-a": true, "cap-old": true, "cap-follow": true, "cap-none": false} {
		if got, err := repository.ScheduledJobExists(ctx, liveAccount, id); err != nil || got != want {
			t.Fatalf("ScheduledJobExists(%s) = %v, %v; want %v", id, got, err, want)
		}
	}
}
