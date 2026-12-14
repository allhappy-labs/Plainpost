package snooze

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type panicEnsurer struct{ calls *int }

func (p panicEnsurer) Ensure(context.Context, identity.AccountID, identity.LogicalMailboxID) (string, error) {
	*p.calls++
	var folders []string
	return folders[1], nil // index out of range
}

// A folder setup that panics is retried on the next pass, like trouble; after
// safego.DefaultStrikes panics in a row the snooze is refused with the ordinary reason, so a
// poison mailbox never loops.
func TestFolderWorkerRefusesASnoozeWhoseFolderSetupKeepsPanicking(t *testing.T) {
	before := safego.Count(safego.SnoozeFolders)
	snoozes, actions, jobs := awaiting(), &fakeActions{}, &fakeJobs{}
	calls := 0
	worker := NewFolderWorker(snoozes, panicEnsurer{calls: &calls}, actions, jobs, inlineTx{})
	for pass := 1; pass < safego.DefaultStrikes; pass++ {
		if err := worker.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if state := snoozes.rows["sjob-1"].State; state != postgres.SnoozeAwaitingFolder || len(jobs.failed) != 0 {
			t.Fatalf("pass %d: state=%s failed=%v, want still waiting", pass, state, jobs.failed)
		}
	}
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if state := snoozes.rows["sjob-1"].State; state != postgres.SnoozeFailed || len(jobs.failed) != 1 || jobs.failed[0] != "sjob-1: "+ErrFolderRefused.Error() || len(actions.actions) != 0 {
		t.Fatalf("state=%s failed=%v actions=%v", state, jobs.failed, actions.summary())
	}
	if calls != safego.DefaultStrikes || safego.Count(safego.SnoozeFolders)-before != uint64(safego.DefaultStrikes) {
		t.Fatalf("calls=%d counted=%d", calls, safego.Count(safego.SnoozeFolders)-before)
	}
}

// panicStatus panics on one job's in-flight check.
type panicStatus struct {
	*fakeStatus
	job   string
	calls *int
}

func (p panicStatus) IngestActionStatus(ctx context.Context, account identity.AccountID, source, ref string) ([]postgres.IngestActionState, error) {
	if ref == inRef(p.job) {
		*p.calls++
		panic("status bug")
	}
	return p.fakeStatus.IngestActionStatus(ctx, account, source, ref)
}

// An ended snooze whose sweep panics fails alone; after safego.DefaultStrikes panics in a row
// the sweeps leave it out, and the other snoozes are swept every time.
func TestFolderWorkerSweepParksASnoozeWhoseSweepKeepsPanicking(t *testing.T) {
	snoozes, actions := newFakeSnoozes(), &fakeActions{}
	for _, job := range []string{"sjob-1", "sjob-2"} {
		snoozes.rows[job] = postgres.Snooze{AccountID: account(), JobID: job, LogicalMailbox: testLogical, ThreadID: "T-" + job,
			FolderPath: "Plainpost/Snoozed", State: postgres.SnoozeReturned, Refs: []postgres.SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}}}
	}
	snoozes.present = []postgres.SnoozeRef{m1Moved}
	calls := 0
	worker := NewFolderWorker(snoozes, fixedEnsurer{}, actions, &fakeJobs{}, inlineTx{})
	worker.Status, worker.Now = panicStatus{fakeStatus: newFakeStatus(), job: "sjob-1", calls: &calls}, func() time.Time { return testNow }
	for pass := 1; pass <= safego.DefaultStrikes+2; pass++ {
		err := worker.RescueOnce(context.Background())
		if pass <= safego.DefaultStrikes && !safego.IsPanic(err) {
			t.Fatalf("pass %d: err = %v, want the panic", pass, err)
		}
		if pass > safego.DefaultStrikes && err != nil {
			t.Fatalf("pass %d: err = %v, want the poison snooze left out", pass, err)
		}
	}
	if calls != safego.DefaultStrikes {
		t.Fatalf("the poison snooze was swept %d times, want %d", calls, safego.DefaultStrikes)
	}
	if len(actions.actions) == 0 {
		t.Fatal("the healthy snooze was never swept")
	}
}
