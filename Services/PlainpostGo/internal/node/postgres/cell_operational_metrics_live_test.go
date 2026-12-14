package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
)

// OPS-6 in multi mode: the runtime role, with no tenant set, reads the
// operational counts summed over every tenant through the SECURITY DEFINER
// aggregate (0103), while a tenant-context read still sees one tenant only.
func TestLiveCellOperationalCountsSumEveryTenant(t *testing.T) {
	f := newTenantIsolationLive(t)
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	insert := func(seeded isolationTenant, id, kind, state, lease string) {
		t.Helper()
		if _, err := f.runtime.pool.Exec(seeded.ctx, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload,state,lease_owner,lease_until)
			VALUES($1,$2,$3,$4,$5,'{}'::bytea,$6,CASE WHEN $6='running' THEN 'w' END,CASE WHEN $6='running' THEN clock_timestamp()+NULLIF($7,'')::interval END)`,
			seeded.account.String(), id, seeded.mailbox.Bytes(), kind, due, state, lease); err != nil {
			t.Fatal(err)
		}
	}
	insert(f.a, "a-send-1", scheduler.KindScheduledSend, "scheduled", "")
	insert(f.a, "a-send-2", scheduler.KindScheduledSend, "scheduled", "")
	insert(f.a, "a-stuck", scheduler.KindScheduledSend, "running", "-10 minutes")
	insert(f.b, "b-send", scheduler.KindScheduledSend, "scheduled", "")
	insert(f.b, "b-failed", scheduler.KindSnoozeReturn, "failed", "")
	insert(f.b, "b-done", scheduler.KindSnoozeReturn, "done", "")
	if _, err := f.runtime.pool.Exec(f.b.ctx, "UPDATE node_provider_mailboxes SET blocked_error_tag='authentication',next_attempt_at=NULL WHERE account_id=$1", f.b.account.String()); err != nil {
		t.Fatal(err)
	}
	stuckBefore := time.Now().Add(-5 * time.Minute)

	// What each tenant sees on its own (RLS), to sum. Seeding scheduled jobs
	// of its own (follow-ups), so the sums are the reference.
	want := map[[2]string]int{}
	var wantStuck, wantOutbox, wantMailboxes, wantBlocked, wantBaseline int
	for _, seeded := range []isolationTenant{f.a, f.b} {
		own, err := f.runtime.OperationalCounts(seeded.ctx, stuckBefore)
		if err != nil {
			t.Fatal(err)
		}
		for key, count := range own.ScheduledJobs {
			want[key] += count
		}
		wantStuck += own.StuckRunning
		wantOutbox += own.OutboxPending
		summary, err := f.runtime.MailboxSyncSummary(seeded.ctx)
		if err != nil {
			t.Fatal(err)
		}
		wantMailboxes += summary.Total
		wantBaseline += summary.BaselineIncomplete
		for _, count := range summary.Blocked {
			wantBlocked += count
		}
	}
	if want[[2]string{"scheduled", scheduler.KindScheduledSend}] != 3 || want[[2]string{"failed", scheduler.KindSnoozeReturn}] != 1 || wantStuck != 1 || wantMailboxes == 0 || wantBlocked == 0 {
		t.Fatalf("fixture sums: jobs %v, stuck %d, %d mailboxes, %d blocked", want, wantStuck, wantMailboxes, wantBlocked)
	}

	counts, mailboxes, err := f.runtime.CellOperationalCounts(context.Background(), stuckBefore)
	if err != nil {
		t.Fatalf("CellOperationalCounts as the runtime role = %v", err)
	}
	if len(counts.ScheduledJobs) != len(want) {
		t.Fatalf("cell scheduled jobs = %v, want %v", counts.ScheduledJobs, want)
	}
	for key, count := range want {
		if counts.ScheduledJobs[key] != count {
			t.Fatalf("cell scheduled jobs %v = %d, want %d (all %v)", key, counts.ScheduledJobs[key], count, counts.ScheduledJobs)
		}
	}
	if counts.StuckRunning != wantStuck || counts.OutboxPending != wantOutbox {
		t.Fatalf("cell stuck running %d, outbox %d; want %d and %d", counts.StuckRunning, counts.OutboxPending, wantStuck, wantOutbox)
	}
	if mailboxes.Total != wantMailboxes || mailboxes.Blocked["all"] != wantBlocked || mailboxes.BaselineIncomplete != wantBaseline {
		t.Fatalf("cell mailboxes = %+v, want total %d blocked %d baseline %d", mailboxes, wantMailboxes, wantBlocked, wantBaseline)
	}

	// A tenant's own read still sees only that tenant.
	own, err := f.runtime.OperationalCounts(f.a.ctx, stuckBefore)
	if err != nil {
		t.Fatal(err)
	}
	if own.ScheduledJobs[[2]string{"scheduled", scheduler.KindScheduledSend}] != 2 || own.ScheduledJobs[[2]string{"failed", scheduler.KindSnoozeReturn}] != 0 {
		t.Fatalf("tenant A's own counts = %v, want only A's jobs", own.ScheduledJobs)
	}
	// Without the aggregate, the runtime role reads nothing across tenants:
	// RLS hides every row from a session with no tenant set.
	var visible int
	if err := f.runtime.raw.QueryRow(context.Background(), "SELECT count(*) FROM node_scheduled_jobs").Scan(&visible); err == nil && visible != 0 {
		t.Fatalf("the runtime role saw %d jobs with no tenant set", visible)
	}
}
