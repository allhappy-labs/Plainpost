package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
)

// OPS-6: OperationalCounts counts jobs by state and kind (done and cancelled
// left out), a running job whose lease ended before the bound as stuck, and
// pending notification envelopes.
func TestLiveOperationalCountsAggregatesJobsAndOutbox(t *testing.T) {
	repository, logical, _ := schedulerFixture(t)
	ctx := context.Background()
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	for _, job := range []struct {
		id, kind, state string
		lease           string
	}{
		{"j-send-1", scheduler.KindScheduledSend, "scheduled", ""},
		{"j-send-2", scheduler.KindScheduledSend, "scheduled", ""},
		{"j-follow", scheduler.KindFollowUp, "running", "1 minute"},
		{"j-stuck", scheduler.KindScheduledSend, "running", "-10 minutes"},
		{"j-failed", scheduler.KindSnoozeReturn, "failed", ""},
		{"j-done", scheduler.KindSnoozeReturn, "done", ""},
	} {
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload,state,lease_owner,lease_until)
			VALUES($1,$2,$3,$4,$5,'{}'::bytea,$6,CASE WHEN $6='running' THEN 'w' END,CASE WHEN $6='running' THEN clock_timestamp()+NULLIF($7,'')::interval END)`,
			liveAccount.String(), job.id, logical.Bytes(), job.kind, due, job.state, job.lease); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := repository.OperationalCounts(ctx, time.Now().Add(-5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	want := map[[2]string]int{
		{"scheduled", scheduler.KindScheduledSend}: 2,
		{"running", scheduler.KindFollowUp}:        1,
		{"running", scheduler.KindScheduledSend}:   1,
		{"failed", scheduler.KindSnoozeReturn}:     1,
	}
	if len(counts.ScheduledJobs) != len(want) {
		t.Fatalf("scheduled jobs = %v, want %v", counts.ScheduledJobs, want)
	}
	for key, count := range want {
		if counts.ScheduledJobs[key] != count {
			t.Fatalf("scheduled jobs %v = %d, want %d (all %v)", key, counts.ScheduledJobs[key], count, counts.ScheduledJobs)
		}
	}
	if counts.StuckRunning != 1 || counts.OutboxPending != 0 {
		t.Fatalf("stuck %d outbox %d, want 1 and 0", counts.StuckRunning, counts.OutboxPending)
	}
}
