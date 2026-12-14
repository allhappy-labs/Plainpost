package postgres

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// lifecycleWork is a hosted tenant with one account and mailbox, served by
// the runtime role, as the tenant admin listener and a tenant's runtime are.
type lifecycleWork struct {
	repo    *Repository
	owner   *Repository
	id      tenant.ID
	ctx     context.Context
	logical identity.LogicalMailboxID
}

func newLifecycleWork(t *testing.T) *lifecycleWork {
	t.Helper()
	f := newTenantAdminLive(t)
	record, err := f.runtime.CreateTenant(context.Background(), "https://abcdefghijklmnop.eu.sync.plainpost.dev:443")
	if err != nil {
		t.Fatal(err)
	}
	ctx := tenant.WithID(context.Background(), record.ID)
	logical, err := identity.NewLogicalMailboxID(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.runtime.pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runtime.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id,authority_epoch) VALUES($1,$2,1)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	return &lifecycleWork{repo: f.runtime, owner: f.owner, id: record.ID, ctx: ctx, logical: logical}
}

func (w *lifecycleWork) job(t *testing.T, id, kind string, due time.Time) {
	t.Helper()
	if _, err := w.repo.pool.Exec(w.ctx, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload) VALUES($1,$2,$3,$4,$5,'{}'::bytea)`,
		liveAccount.String(), id, w.logical.Bytes(), kind, due); err != nil {
		t.Fatal(err)
	}
}

func (w *lifecycleWork) set(t *testing.T, to tenant.Lifecycle) {
	t.Helper()
	if err := w.repo.SetTenantLifecycleAndSchedule(context.Background(), w.id, to, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func (w *lifecycleWork) state(t *testing.T, id string) (state, lastError string, notice bool) {
	t.Helper()
	var reason *string
	if err := w.repo.pool.QueryRow(w.ctx, `SELECT state,last_error,failure_notice_pending FROM node_scheduled_jobs WHERE account_id=$1 AND id=$2`, liveAccount.String(), id).Scan(&state, &reason, &notice); err != nil {
		t.Fatal(err)
	}
	if reason != nil {
		lastError = *reason
	}
	return state, lastError, notice
}

func (w *lifecycleWork) pausedAt(t *testing.T) *time.Time {
	t.Helper()
	var at *time.Time
	if err := w.owner.raw.QueryRow(context.Background(), `SELECT paused_at FROM node_tenants WHERE tenant_id = $1`, w.id.String()).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

func TestLiveResumeFailsSendsThatFellDueWhilePaused(t *testing.T) {
	w := newLifecycleWork(t)
	w.job(t, "due-in-pause", scheduler.KindScheduledSend, time.Now().Add(150*time.Millisecond))
	w.set(t, tenant.Paused)
	time.Sleep(300 * time.Millisecond)
	if state, _, _ := w.state(t, "due-in-pause"); state != "scheduled" {
		t.Fatalf("while paused the job is %s; the pause itself fails nothing", state)
	}
	w.set(t, tenant.Active)
	state, reason, notice := w.state(t, "due-in-pause")
	if state != "failed" || reason != HeldSendReason || !notice {
		t.Fatalf("after resume = %s %q notice=%t", state, reason, notice)
	}
	// A repeated resume, as Sync Control's retry sends, changes nothing.
	w.job(t, "due-while-active", scheduler.KindScheduledSend, time.Now().Add(-time.Second))
	w.set(t, tenant.Active)
	if state, _, _ := w.state(t, "due-while-active"); state != "scheduled" {
		t.Fatalf("resume of an active tenant touched a due send: %s", state)
	}
}

func TestLiveResumeKeepsSendsStillInTheFuture(t *testing.T) {
	w := newLifecycleWork(t)
	w.job(t, "tomorrow", scheduler.KindScheduledSend, time.Now().Add(24*time.Hour))
	w.set(t, tenant.Paused)
	w.set(t, tenant.Active)
	if state, _, notice := w.state(t, "tomorrow"); state != "scheduled" || notice {
		t.Fatalf("future send = %s notice=%t", state, notice)
	}
}

func TestLiveResumeLeavesFollowUpsAndSnoozesToRun(t *testing.T) {
	w := newLifecycleWork(t)
	w.job(t, "follow", scheduler.KindFollowUp, time.Now().Add(-time.Minute))
	w.job(t, "snooze", scheduler.KindSnoozeReturn, time.Now().Add(-time.Minute))
	w.set(t, tenant.Paused)
	w.set(t, tenant.Active)
	for _, id := range []string{"follow", "snooze"} {
		if state, _, _ := w.state(t, id); state != "scheduled" {
			t.Fatalf("%s = %s", id, state)
		}
	}
}

func TestLiveResumeFromSuspendedFailsHeldSendsToo(t *testing.T) {
	w := newLifecycleWork(t)
	w.job(t, "held", scheduler.KindScheduledSend, time.Now().Add(-time.Minute))
	w.set(t, tenant.Paused)
	w.set(t, tenant.Suspended)
	if state, _, _ := w.state(t, "held"); state != "scheduled" {
		t.Fatalf("paused to suspended failed the send: %s", state)
	}
	w.set(t, tenant.Active)
	if state, reason, _ := w.state(t, "held"); state != "failed" || reason != HeldSendReason {
		t.Fatalf("after resume = %s %q", state, reason)
	}
}

// A retry waiting out its backoff, and a run a crash left behind (its lease
// has expired), are both still unsent: a claim after the resume would send them.
func TestLiveResumeFailsARetryAndAnExpiredRunWithoutAJournal(t *testing.T) {
	w := newLifecycleWork(t)
	w.job(t, "retrying", scheduler.KindScheduledSend, time.Now().Add(-time.Minute))
	w.job(t, "crashed", scheduler.KindScheduledSend, time.Now().Add(-time.Minute))
	if _, err := w.repo.pool.Exec(w.ctx, `UPDATE node_scheduled_jobs SET next_attempt_at=clock_timestamp()+interval '1 hour', attempts=2 WHERE id='retrying'`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.repo.pool.Exec(w.ctx, `UPDATE node_scheduled_jobs SET state='running', lease_owner='gone', lease_until=clock_timestamp()-interval '1 minute', attempts=1 WHERE id='crashed'`); err != nil {
		t.Fatal(err)
	}
	w.set(t, tenant.Paused)
	w.set(t, tenant.Active)
	for _, id := range []string{"retrying", "crashed"} {
		if state, reason, _ := w.state(t, id); state != "failed" || reason != HeldSendReason {
			t.Fatalf("%s = %s %q", id, state, reason)
		}
	}
}

// A job with a journal row is the journal's: its next run never submits, and it
// reports what the journal says, not a pause.
func TestLiveResumeLeavesABegunSendAlone(t *testing.T) {
	w := newLifecycleWork(t)
	w.job(t, "begun", scheduler.KindScheduledSend, time.Now().Add(-time.Minute))
	if _, err := w.repo.pool.Exec(w.ctx, `INSERT INTO node_scheduled_sends(account_id,job_id,draft_id,sending_revision,state) VALUES($1,'begun','drf_begun',1,'sending')`, liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	w.set(t, tenant.Paused)
	w.set(t, tenant.Active)
	if state, _, _ := w.state(t, "begun"); state != "scheduled" {
		t.Fatalf("begun send = %s", state)
	}
}

func TestLivePauseThenPauseKeepsPausedAt(t *testing.T) {
	w := newLifecycleWork(t)
	if at := w.pausedAt(t); at != nil {
		t.Fatalf("a new tenant has paused_at %v", at)
	}
	w.set(t, tenant.Paused)
	first := w.pausedAt(t)
	if first == nil {
		t.Fatal("pause set no paused_at")
	}
	time.Sleep(20 * time.Millisecond)
	w.set(t, tenant.Paused)
	w.set(t, tenant.Suspended)
	if again := w.pausedAt(t); again == nil || !again.Equal(*first) {
		t.Fatalf("paused_at moved: %v then %v", first, again)
	}
	w.set(t, tenant.Active)
	if at := w.pausedAt(t); at != nil {
		t.Fatalf("resume kept paused_at %v", at)
	}
}

// The flip and the failure are one write: a failure after it leaves the send
// scheduled and the tenant paused, and the retry fails it once.
func TestLiveAResumeThatFailsMidwayChangesNothing(t *testing.T) {
	w := newLifecycleWork(t)
	w.job(t, "held", scheduler.KindScheduledSend, time.Now().Add(-time.Minute))
	w.set(t, tenant.Paused)
	w.repo.betweenTenantWrites = func() error { return context.Canceled }
	if err := w.repo.SetTenantLifecycleAndSchedule(context.Background(), w.id, tenant.Active, nil, nil); err == nil {
		t.Fatal("the failpoint did not fail the write")
	}
	if state, _, _ := w.state(t, "held"); state != "scheduled" {
		t.Fatalf("after a failed resume = %s", state)
	}
	w.repo.betweenTenantWrites = nil
	w.set(t, tenant.Active)
	if state, reason, _ := w.state(t, "held"); state != "failed" || reason != HeldSendReason {
		t.Fatalf("after the retry = %s %q", state, reason)
	}
}

type countingSend struct{ runs atomic.Int32 }

func (*countingSend) Kind() string { return scheduler.KindScheduledSend }
func (h *countingSend) Run(context.Context, scheduler.Job, scheduler.Outcome) error {
	h.runs.Add(1)
	return nil
}

func TestLiveWorkerNeverClaimsAHeldSendAcrossResume(t *testing.T) {
	w := newLifecycleWork(t)
	handler := &countingSend{}
	registry := scheduler.NewRegistry()
	registry.Register(handler)
	directory := w.repo.TenantDirectory(0)
	worker := &scheduler.Worker{Store: w.repo, Registry: registry, Owner: "test-worker", Now: time.Now,
		Active: func(ctx context.Context) (bool, error) {
			record, _, err := directory.ByID(ctx, w.id)
			return record.Lifecycle == tenant.Active, err
		}}
	w.job(t, "held", scheduler.KindScheduledSend, time.Now().Add(-time.Second))
	w.set(t, tenant.Paused)
	if err := worker.RunOnce(w.ctx); err != nil {
		t.Fatal(err)
	}
	w.set(t, tenant.Active)
	if err := worker.RunOnce(w.ctx); err != nil {
		t.Fatal(err)
	}
	if runs := handler.runs.Load(); runs != 0 {
		t.Fatalf("the held send ran %d times", runs)
	}
	// A send due after the resume runs as usual.
	w.job(t, "after", scheduler.KindScheduledSend, time.Now().Add(-time.Millisecond))
	if err := worker.RunOnce(w.ctx); err != nil {
		t.Fatal(err)
	}
	if runs := handler.runs.Load(); runs != 1 {
		t.Fatalf("the later send ran %d times", runs)
	}
}

func TestLiveFailHeldSendsAloneLeavesTheLifecycle(t *testing.T) {
	w := newLifecycleWork(t)
	w.job(t, "held", scheduler.KindScheduledSend, time.Now().Add(-time.Minute))
	w.job(t, "later", scheduler.KindScheduledSend, time.Now().Add(time.Hour))
	w.set(t, tenant.Paused)
	failed, err := w.repo.FailHeldSends(context.Background(), w.id, time.Now())
	if err != nil || failed != 1 {
		t.Fatalf("FailHeldSends = %d, %v", failed, err)
	}
	if again, err := w.repo.FailHeldSends(context.Background(), w.id, time.Now()); err != nil || again != 0 {
		t.Fatalf("repeat = %d, %v", again, err)
	}
	record, _, err := w.repo.TenantDirectory(0).ByID(context.Background(), w.id)
	if err != nil || record.Lifecycle != tenant.Paused {
		t.Fatalf("lifecycle = %v, %v", record.Lifecycle, err)
	}
}

// Each failed send's OnFailed runs once, in its own transaction: the push and
// the end of its follow-ups, which SQL could not do.
func TestLiveFailureNoticesRunOncePerHeldSend(t *testing.T) {
	w := newLifecycleWork(t)
	w.job(t, "held", scheduler.KindScheduledSend, time.Now().Add(-time.Minute))
	w.set(t, tenant.Paused)
	w.set(t, tenant.Active)
	notices, err := w.repo.PendingFailureNotices(w.ctx, 10)
	if err != nil || len(notices) != 1 || notices[0].Job.ID != "held" || notices[0].Reason != HeldSendReason || notices[0].Job.Kind != scheduler.KindScheduledSend {
		t.Fatalf("pending = %+v, %v", notices, err)
	}
	observed := 0
	boom := context.DeadlineExceeded
	if err := w.repo.SettleFailureNotice(w.ctx, notices[0], func(context.Context, scheduler.Tx) error { return boom }); err == nil {
		t.Fatal("an observer's error must not settle the notice")
	}
	if left, _ := w.repo.PendingFailureNotices(w.ctx, 10); len(left) != 1 {
		t.Fatalf("after a failed observer = %+v", left)
	}
	observe := func(context.Context, scheduler.Tx) error { observed++; return nil }
	if err := w.repo.SettleFailureNotice(w.ctx, notices[0], observe); err != nil {
		t.Fatal(err)
	}
	if err := w.repo.SettleFailureNotice(w.ctx, notices[0], observe); err != nil {
		t.Fatal(err)
	}
	if observed != 1 {
		t.Fatalf("observed %d times", observed)
	}
	if left, _ := w.repo.PendingFailureNotices(w.ctx, 10); len(left) != 0 {
		t.Fatalf("still pending = %+v", left)
	}
}

func TestLiveUnlessSuspendedLeavesASuspendedTenant(t *testing.T) {
	w := newLifecycleWork(t)
	erases := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	w.job(t, "held", scheduler.KindScheduledSend, time.Now().Add(-time.Minute))
	w.set(t, tenant.Suspended)
	if err := w.repo.SetTenantLifecycleAndScheduleUnlessSuspended(context.Background(), w.id, tenant.Active, nil, &erases); err != nil {
		t.Fatal(err)
	}
	record, _, err := w.repo.TenantDirectory(0).ByID(context.Background(), w.id)
	if err != nil || record.Lifecycle != tenant.Suspended || record.ErasesAt != nil {
		t.Fatalf("record = %+v, %v", record, err)
	}
	if state, _, _ := w.state(t, "held"); state != "scheduled" {
		t.Fatalf("held = %s", state)
	}
	w.set(t, tenant.Active)
	if err := w.repo.SetTenantLifecycleAndScheduleUnlessSuspended(context.Background(), w.id, tenant.Paused, nil, &erases); err != nil {
		t.Fatal(err)
	}
	record, _, _ = w.repo.TenantDirectory(0).ByID(context.Background(), w.id)
	if record.Lifecycle != tenant.Paused || record.ErasesAt == nil {
		t.Fatalf("record = %+v", record)
	}
}

// A paused tenant has nothing the dispatcher can wake it for, or it would look
// busy for up to 30 days, stay pinned to its process and crowd out the rest.
func TestLiveDueJobTenantsLeavesOutAPausedTenant(t *testing.T) {
	w := newLifecycleWork(t)
	ctx := context.Background()
	claims, err := w.repo.ClaimTenantRuntimes(ctx, "dispatch-p", "https://a.cell.test:8443", time.Minute, 1, nil)
	if err != nil || len(claims) != 1 || claims[0].Tenant != w.id {
		t.Fatalf("claims = %+v, %v", claims, err)
	}
	w.job(t, "due", scheduler.KindFollowUp, time.Now().Add(-time.Minute))
	later := time.Now().Add(time.Minute)
	if due, err := w.repo.DueJobTenants(ctx, "dispatch-p", later, 8); err != nil || len(due) != 1 {
		t.Fatalf("active = %v, %v", due, err)
	}
	w.set(t, tenant.Paused)
	if due, err := w.repo.DueJobTenants(ctx, "dispatch-p", later, 8); err != nil || len(due) != 0 {
		t.Fatalf("paused = %v, %v", due, err)
	}
	// A failure notice is still owed, paused or not.
	if _, err := w.repo.pool.Exec(w.ctx, `UPDATE node_scheduled_jobs SET state='failed', failure_notice_pending=true WHERE id='due'`); err != nil {
		t.Fatal(err)
	}
	if due, err := w.repo.DueJobTenants(ctx, "dispatch-p", later, 8); err != nil || len(due) != 1 {
		t.Fatalf("with a notice = %v, %v", due, err)
	}
}

// A claim made before a pause that was short enough for its lease to outlive it.
func TestLiveResumeFailsARunStillHoldingItsLease(t *testing.T) {
	w := newLifecycleWork(t)
	w.job(t, "claimed", scheduler.KindScheduledSend, time.Now().Add(-time.Minute))
	if _, err := w.repo.pool.Exec(w.ctx, `UPDATE node_scheduled_jobs SET state='running', lease_owner='alive', lease_until=clock_timestamp()+interval '1 hour', attempts=1 WHERE id='claimed'`); err != nil {
		t.Fatal(err)
	}
	w.set(t, tenant.Paused)
	w.set(t, tenant.Active)
	if state, reason, _ := w.state(t, "claimed"); state != "failed" || reason != HeldSendReason {
		t.Fatalf("claimed = %s %q", state, reason)
	}
}

// The claim's own Begin is the last gate before the provider: refused while paused,
// and afterwards too, because the resume failed the job under it.
func TestLiveBeginRefusesAClaimMadeBeforeThePause(t *testing.T) {
	w := newLifecycleWork(t)
	w.job(t, "claimed", scheduler.KindScheduledSend, time.Now().Add(-time.Minute))
	if _, err := w.repo.pool.Exec(w.ctx, `UPDATE node_scheduled_jobs SET state='running', lease_owner='alive', lease_until=clock_timestamp()+interval '1 hour', attempts=1 WHERE id='claimed'`); err != nil {
		t.Fatal(err)
	}
	draft := mail.Draft{ID: "drf_claimed", Revision: 1}
	w.set(t, tenant.Paused)
	if _, err := w.repo.BeginScheduledSend(w.ctx, liveAccount, "claimed", draft, time.Now()); !errors.Is(err, ErrScheduledSendHeld) {
		t.Fatalf("while paused = %v", err)
	}
	w.set(t, tenant.Active)
	if _, err := w.repo.BeginScheduledSend(w.ctx, liveAccount, "claimed", draft, time.Now()); !errors.Is(err, ErrScheduledSendHeld) {
		t.Fatalf("after the resume = %v", err)
	}
}
