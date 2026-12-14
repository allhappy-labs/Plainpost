package snooze

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type fixedEnsurer struct {
	path string
	err  error
}

func (f fixedEnsurer) Ensure(context.Context, identity.AccountID, identity.LogicalMailboxID) (string, error) {
	return f.path, f.err
}

func awaiting() *fakeSnoozes {
	snoozes := newFakeSnoozes()
	snoozes.rows["sjob-1"] = postgres.Snooze{AccountID: account(), JobID: "sjob-1", LogicalMailbox: testLogical, ThreadID: "T",
		State: postgres.SnoozeAwaitingFolder, Refs: []postgres.SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}}}
	return snoozes
}

func TestFolderWorkerMovesAWaitingSnoozeOnceTheFolderIsReady(t *testing.T) {
	snoozes, actions, jobs := awaiting(), &fakeActions{}, &fakeJobs{}
	worker := NewFolderWorker(snoozes, fixedEnsurer{path: "Plainpost/Snoozed"}, actions, jobs, inlineTx{})
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"move m1 → Plainpost/Snoozed"}; !equalLines(actions.summary(), want) || snoozes.rows["sjob-1"].State != postgres.SnoozeActive || snoozes.rows["sjob-1"].FolderPath != "Plainpost/Snoozed" {
		t.Fatalf("actions=%v row=%#v", actions.summary(), snoozes.rows["sjob-1"])
	}
	if action := actions.actions[0]; action.Source != "snooze" || action.SourceRef != "sjob-1:in" || action.MailboxID != testMailbox {
		t.Fatalf("action = %#v", action)
	}
	// A second pass finds nothing waiting: the moves are queued once.
	if err := worker.RunOnce(context.Background()); err != nil || len(actions.actions) != 1 {
		t.Fatalf("second pass: %v %v", err, actions.summary())
	}
}

func TestFolderWorkerFailsTheJobWithTheReasonWhenTheProviderRefuses(t *testing.T) {
	for _, refusal := range []error{ErrFolderRefused, ErrFolderNotSynced} {
		snoozes, actions, jobs := awaiting(), &fakeActions{}, &fakeJobs{}
		worker := NewFolderWorker(snoozes, fixedEnsurer{err: refusal}, actions, jobs, inlineTx{})
		if err := worker.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(actions.actions) != 0 || snoozes.rows["sjob-1"].State != postgres.SnoozeFailed || len(jobs.failed) != 1 || jobs.failed[0] != "sjob-1: "+refusal.Error() {
			t.Fatalf("%v: actions=%v state=%s failed=%v", refusal, actions.summary(), snoozes.rows["sjob-1"].State, jobs.failed)
		}
	}
}

// A refusal for a job that already left 'scheduled' (it came due while the folder was being
// made, or was cancelled) changes nothing: the transaction rolls back, and the return of a
// snooze that never got its folder ends it with nothing moved.
func TestFolderWorkerLeavesASnoozeWhoseJobIsNoLongerScheduled(t *testing.T) {
	snoozes, actions, jobs := awaiting(), &fakeActions{}, &fakeJobs{notScheduled: true}
	worker := NewFolderWorker(snoozes, fixedEnsurer{err: ErrFolderRefused}, actions, jobs, rollbackTx{snoozes: snoozes})
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if state := snoozes.rows["sjob-1"].State; state != postgres.SnoozeAwaitingFolder || len(actions.actions) != 0 || len(jobs.failed) != 0 {
		t.Fatalf("state=%s actions=%v failed=%v; want the snooze left awaiting its folder", state, actions.summary(), jobs.failed)
	}
}

// countEnsurer answers every Ensure with path and counts the calls per mailbox.
type countEnsurer struct {
	path  string
	calls map[identity.LogicalMailboxID]int
}

func (c *countEnsurer) Ensure(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID) (string, error) {
	c.calls[logical]++
	return c.path, nil
}

// Each mail account's folder is ensured once per pass, however many first snoozes wait on it:
// one slow mailbox costs one wait, not one per snooze.
func TestFolderWorkerEnsuresEachMailboxOncePerPass(t *testing.T) {
	snoozes, actions := awaiting(), &fakeActions{}
	other := identity.LogicalMailboxID([32]byte{2})
	snoozes.rows["sjob-2"] = postgres.Snooze{AccountID: account(), JobID: "sjob-2", LogicalMailbox: testLogical, ThreadID: "T2",
		State: postgres.SnoozeAwaitingFolder, Refs: []postgres.SnoozeRef{{MessageID: "m2", RFCMessageID: "<m2@x>"}}}
	snoozes.rows["sjob-3"] = postgres.Snooze{AccountID: account(), JobID: "sjob-3", LogicalMailbox: other, ThreadID: "T3",
		State: postgres.SnoozeAwaitingFolder, Refs: []postgres.SnoozeRef{{MessageID: "m3", RFCMessageID: "<m3@x>"}}}
	ensurer := &countEnsurer{path: "Plainpost/Snoozed", calls: map[identity.LogicalMailboxID]int{}}
	worker := NewFolderWorker(snoozes, ensurer, actions, &fakeJobs{}, inlineTx{})
	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ensurer.calls[testLogical] != 1 || ensurer.calls[other] != 1 || len(actions.actions) != 3 {
		t.Fatalf("ensured %v, actions %v", ensurer.calls, actions.summary())
	}
	for _, job := range []string{"sjob-1", "sjob-2", "sjob-3"} {
		if snoozes.rows[job].State != postgres.SnoozeActive {
			t.Fatalf("%s = %s", job, snoozes.rows[job].State)
		}
	}
}

func TestFolderWorkerRescuesMailThatLandedInTheFolderAfterAFailure(t *testing.T) {
	snoozes, actions, status := newFakeSnoozes(), &fakeActions{}, newFakeStatus()
	snoozes.rows["sjob-1"] = postgres.Snooze{AccountID: account(), JobID: "sjob-1", LogicalMailbox: testLogical, ThreadID: "T",
		FolderPath: "Plainpost/Snoozed", State: postgres.SnoozeFailed, Refs: []postgres.SnoozeRef{{MessageID: "m2", RFCMessageID: "<m2@x>"}}}
	snoozes.present = []postgres.SnoozeRef{{MessageID: "m2-late", RFCMessageID: "<m2@x>"}} // a running move landed after the rescue
	worker := NewFolderWorker(snoozes, fixedEnsurer{}, actions, &fakeJobs{}, inlineTx{})
	worker.Status, worker.Now = status, func() time.Time { return testNow }
	status.set("snooze", "sjob-1:rescue", "m1-moved", "running")
	if err := worker.RescueOnce(context.Background()); err != nil || len(actions.actions) != 0 {
		t.Fatalf("while a rescue is in flight: %v %v", err, actions.summary())
	}
	status.finish("snooze", "sjob-1:rescue", "done")
	if err := worker.RescueOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"move m2-late → inbox"}; !equalLines(actions.summary(), want) || actions.actions[0].SourceRef != "sjob-1:rescue" {
		t.Fatalf("rescue = %v", actions.summary())
	}
}

// The sweep covers every way a snooze ends (returned, cancelled, failed), and is off without
// its status and clock.
func TestFolderWorkerSweepsEveryEndedSnoozeAndNothingLive(t *testing.T) {
	for _, state := range []string{postgres.SnoozeReturned, postgres.SnoozeCancelled, postgres.SnoozeFailed, postgres.SnoozeActive, postgres.SnoozeReturning} {
		snoozes, actions := newFakeSnoozes(), &fakeActions{}
		snoozes.rows["sjob-1"] = postgres.Snooze{AccountID: account(), JobID: "sjob-1", LogicalMailbox: testLogical, ThreadID: "T",
			FolderPath: "Plainpost/Snoozed", State: state, Refs: []postgres.SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}}}
		snoozes.present = []postgres.SnoozeRef{m1Moved}
		worker := NewFolderWorker(snoozes, fixedEnsurer{}, actions, &fakeJobs{}, inlineTx{})
		if err := worker.RescueOnce(context.Background()); err != nil || len(actions.actions) != 0 {
			t.Fatalf("%s without status: %v %v", state, err, actions.summary())
		}
		worker.Status, worker.Now = newFakeStatus(), func() time.Time { return testNow }
		if err := worker.RescueOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		live := state == postgres.SnoozeActive || state == postgres.SnoozeReturning
		if got := len(actions.actions); (live && got != 0) || (!live && got != 1) {
			t.Fatalf("%s: swept %v", state, actions.summary())
		}
	}
}

// failingStatus fails the in-flight check for one job.
type failingStatus struct {
	*fakeStatus
	job string
}

func (f failingStatus) IngestActionStatus(ctx context.Context, account identity.AccountID, source, ref string) ([]postgres.IngestActionState, error) {
	if ref == inRef(f.job) {
		return nil, errors.New("status unreadable")
	}
	return f.fakeStatus.IngestActionStatus(ctx, account, source, ref)
}

// One snooze whose sweep fails doesn't hold back the others.
func TestFolderWorkerSweepGoesOnPastOneSnoozesTrouble(t *testing.T) {
	snoozes, actions := newFakeSnoozes(), &fakeActions{}
	for _, job := range []string{"sjob-1", "sjob-2"} {
		snoozes.rows[job] = postgres.Snooze{AccountID: account(), JobID: job, LogicalMailbox: testLogical, ThreadID: "T-" + job,
			FolderPath: "Plainpost/Snoozed", State: postgres.SnoozeReturned, Refs: []postgres.SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}}}
	}
	snoozes.present = []postgres.SnoozeRef{m1Moved}
	worker := NewFolderWorker(snoozes, fixedEnsurer{}, actions, &fakeJobs{}, inlineTx{})
	worker.Status, worker.Now = failingStatus{fakeStatus: newFakeStatus(), job: "sjob-1"}, func() time.Time { return testNow }
	if err := worker.RescueOnce(context.Background()); err == nil {
		t.Fatal("the failed sweep was not reported")
	}
	if len(actions.actions) != 1 || actions.actions[0].SourceRef != "sjob-2:rescue" {
		t.Fatalf("swept = %v", actions.summary())
	}
}

func TestFolderWorkerRetriesLaterWhileTheFolderIsStillSyncing(t *testing.T) {
	for _, trouble := range []error{ErrFolderNotReady, errors.New("connection reset")} {
		snoozes, actions, jobs := awaiting(), &fakeActions{}, &fakeJobs{}
		worker := NewFolderWorker(snoozes, fixedEnsurer{err: trouble}, actions, jobs, inlineTx{})
		if err := worker.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if snoozes.rows["sjob-1"].State != postgres.SnoozeAwaitingFolder || len(jobs.failed) != 0 || len(actions.actions) != 0 {
			t.Fatalf("%v: state=%s failed=%v", trouble, snoozes.rows["sjob-1"].State, jobs.failed)
		}
	}
}

// countingEnsurer reports every pass that asks it, and keeps the folder not ready.
type countingEnsurer struct{ passes chan struct{} }

func (c *countingEnsurer) Ensure(context.Context, identity.AccountID, identity.LogicalMailboxID) (string, error) {
	c.passes <- struct{}{}
	return "", ErrFolderNotReady
}

// A nudge runs a pass at once, without waiting for the ticker; a second nudge while one is
// pending is folded into it.
func TestFolderWorkerRunsAPassOnANudge(t *testing.T) {
	snoozes, actions := newFakeSnoozes(), &fakeActions{}
	ensurer := &countingEnsurer{passes: make(chan struct{}, 4)}
	worker := NewFolderWorker(snoozes, ensurer, actions, &fakeJobs{}, inlineTx{})
	snoozes.rows["sjob-1"] = awaiting().rows["sjob-1"]
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go worker.Run(ctx, &duework.Signal{})
	<-ensurer.passes // the first pass, at start
	worker.Nudge()
	worker.Nudge()
	select {
	case <-ensurer.passes:
	case <-time.After(5 * time.Second):
		t.Fatal("a nudge ran no pass")
	}
}

// A copy the provider keeps refusing to move back isn't queued every pass: each failed rescue
// spaces the next one (30 min, then doubling), and after maxRescueFailures it is left alone.
func TestFolderWorkerSpacesAndCapsTheRescueOfACopyThatKeepsFailing(t *testing.T) {
	sweep := func(failures int, lastFailed time.Time) []string {
		t.Helper()
		snoozes, actions, status := newFakeSnoozes(), &fakeActions{}, newFakeStatus()
		snoozes.rows["sjob-1"] = postgres.Snooze{AccountID: account(), JobID: "sjob-1", LogicalMailbox: testLogical, ThreadID: "T",
			FolderPath: "Plainpost/Snoozed", State: postgres.SnoozeFailed, Refs: []postgres.SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}}}
		snoozes.present = []postgres.SnoozeRef{m1Moved}
		for index := 0; index < failures; index++ {
			// Older failures first; the last one ended at lastFailed.
			status.addFailed("snooze", "sjob-1:rescue", m1Moved.MessageID, lastFailed.Add(-time.Duration(failures-1-index)*time.Hour))
		}
		worker := NewFolderWorker(snoozes, fixedEnsurer{}, actions, &fakeJobs{}, inlineTx{})
		worker.Status, worker.Now = status, func() time.Time { return testNow }
		if err := worker.RescueOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		return actions.summary()
	}
	queued := []string{"move m1-moved → inbox"}
	for _, step := range []struct {
		name       string
		failures   int
		lastFailed time.Time
		want       []string
	}{
		{"never failed", 0, time.Time{}, queued},
		{"failed 10 min ago", 1, testNow.Add(-10 * time.Minute), nil},
		{"failed 30 min ago", 1, testNow.Add(-30 * time.Minute), queued},
		{"failed twice, 50 min ago", 2, testNow.Add(-50 * time.Minute), nil},
		{"failed twice, an hour ago", 2, testNow.Add(-time.Hour), queued},
		{"failed five times, 7 h ago", 5, testNow.Add(-7 * time.Hour), nil},
		{"failed five times, 8 h ago", 5, testNow.Add(-8 * time.Hour), queued},
		{"failed six times, long ago", maxRescueFailures, testNow.Add(-30 * 24 * time.Hour), nil},
	} {
		if got := sweep(step.failures, step.lastFailed); !equalLines(got, step.want) {
			t.Fatalf("%s: swept %v, want %v", step.name, got, step.want)
		}
	}
}

// The slow sweep walks the stranded snoozes a batch at a time, on from where it stopped and
// over again from the newest at the end; a snooze it rescues is touched back into the window.
func TestFolderWorkerSlowSweepWalksTheStrandedSnoozesInBatches(t *testing.T) {
	status := newFakeStatus()
	snoozes, actions := newFakeSnoozes(), &fakeActions{status: status} // a queued rescue is in flight
	for index := 0; index < slowSweepBatch+1; index++ {
		job := "old-" + string(rune('A'+index/26)) + string(rune('a'+index%26))
		snoozes.rows[job] = postgres.Snooze{AccountID: account(), JobID: job, LogicalMailbox: testLogical, ThreadID: "T-" + job,
			FolderPath: "Plainpost/Snoozed", State: postgres.SnoozeReturned, Refs: []postgres.SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}}}
		snoozes.stranded = append(snoozes.stranded, job)
	}
	snoozes.present = []postgres.SnoozeRef{m1Moved}
	worker := NewFolderWorker(snoozes, fixedEnsurer{}, actions, &fakeJobs{}, inlineTx{})
	worker.Status, worker.Now = status, func() time.Time { return testNow }
	if err := worker.SlowRescueOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(actions.actions) != slowSweepBatch || len(snoozes.touched) != slowSweepBatch || snoozes.touched[0] != snoozes.stranded[0] {
		t.Fatalf("first batch: %d queued, touched %d", len(actions.actions), len(snoozes.touched))
	}
	if err := worker.SlowRescueOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	last := snoozes.stranded[slowSweepBatch]
	if len(actions.actions) != slowSweepBatch+1 || snoozes.touched[slowSweepBatch] != last || snoozes.strandedAsked[1] != snoozes.stranded[slowSweepBatch-1] {
		t.Fatalf("second batch: %d queued, asked after %q", len(actions.actions), snoozes.strandedAsked[1])
	}
	if err := worker.SlowRescueOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if snoozes.strandedAsked[2] != "" {
		t.Fatalf("the walk didn't start over: asked after %q", snoozes.strandedAsked[2])
	}
	// Nothing queued (the rescues are in flight now): nothing touched either.
	if len(snoozes.touched) != slowSweepBatch+1 {
		t.Fatalf("touched %d snoozes with nothing queued", len(snoozes.touched))
	}
}

// The slow sweep runs on the first pass, then once an hour.
func TestFolderWorkerSlowSweepIsDueHourly(t *testing.T) {
	now := testNow
	worker := NewFolderWorker(newFakeSnoozes(), fixedEnsurer{}, &fakeActions{}, &fakeJobs{}, inlineTx{})
	if worker.slowRescueDue() {
		t.Fatal("due without a clock")
	}
	worker.Now = func() time.Time { return now }
	for _, step := range []struct {
		after time.Duration
		want  bool
	}{{0, true}, {time.Minute, false}, {58 * time.Minute, false}, {time.Minute, true}, {30 * time.Second, false}} {
		now = now.Add(step.after)
		if got := worker.slowRescueDue(); got != step.want {
			t.Fatalf("at %v: due=%t", now.Sub(testNow), got)
		}
	}
}
