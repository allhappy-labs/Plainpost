package snooze

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

// The sync runtime is the provider sync fence Task 6 wires in.
var _ ProviderSync = (*nodesync.Runtime)(nil)

type returnFixture struct {
	handler  *ReturnHandler
	snoozes  *fakeSnoozes
	folders  *fakeFolders
	actions  *fakeActions
	status   *fakeStatus
	events   *fakeEvents
	silencer *fakeSilencer
	sync     *fakeSync
	nudged   int
}

func newReturnFixture(folderReady bool) *returnFixture {
	status := newFakeStatus()
	f := &returnFixture{snoozes: newFakeSnoozes(), folders: &fakeFolders{}, actions: &fakeActions{status: status}, status: status,
		events: &fakeEvents{}, silencer: &fakeSilencer{}, sync: &fakeSync{}}
	if folderReady {
		f.folders.path, f.folders.found, f.folders.synced = "Plainpost/Snoozed", true, true
	}
	f.snoozes.cancelPending = status
	f.handler = &ReturnHandler{Snoozes: f.snoozes, Folders: f.folders, Actions: f.actions, Status: f.status, Tx: inlineTx{},
		Events: f.events, Sync: f.sync, Silencer: f.silencer, Nudge: func() { f.nudged++ }, Now: func() time.Time { return testNow }}
	return f
}

func snoozeJob(id string, payload map[string]any) scheduler.Job {
	raw, _ := json.Marshal(payload)
	return scheduler.Job{ID: id, AccountID: testAccount, Kind: scheduler.KindSnoozeReturn, DueAt: testNow.Add(time.Hour), Payload: raw, MailboxID: testMailbox}
}

func defaultSnoozeJob() scheduler.Job {
	return snoozeJob("sjob-1", map[string]any{"message_id": "m2", "subject": "Plans", "sender": "Ada"})
}

func manualSnoozeJob() scheduler.Job {
	job := snoozeJob("sjob-1", map[string]any{"message_id": "m2", "subject": "Plans", "sender": "Ada", "manual": true})
	job.DueAt = testNow
	return job
}

func equalLines(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func isRetryable(err error) bool {
	var retry *scheduler.RetryableError
	return errors.As(err, &retry)
}

// isWait reports a run that waits for the return's own steps: deferred one scheduler tick,
// spending no attempt, with no failure reason for the job.
func isWait(err error, cause error) bool {
	var deferred *scheduler.DeferredError
	return errors.As(err, &deferred) && deferred.After == scheduler.TickInterval && errors.Is(err, cause) &&
		!isRetryable(err) && err.Error() != partialReturnReason
}

var (
	m1Moved = postgres.SnoozeRef{MessageID: "m1-moved", RFCMessageID: "<m1@x>"}
	m2Moved = postgres.SnoozeRef{MessageID: "m2-moved", RFCMessageID: "<m2@x>"}
)

// snoozed is a fixture whose moves into the folder all landed, and the projection shows m1
// and m2 there under new IDs.
func snoozed(t *testing.T) *returnFixture {
	t.Helper()
	f := newReturnFixture(true)
	if err := f.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob()); err != nil {
		t.Fatal(err)
	}
	f.status.finish("snooze", "sjob-1:in", "done")
	f.actions.actions = nil
	f.snoozes.present = []postgres.SnoozeRef{m1Moved, m2Moved}
	return f
}

func (f *returnFixture) run(t *testing.T, job scheduler.Job) error {
	t.Helper()
	return f.handler.Run(context.Background(), job, scheduler.Outcome{})
}

func (f *returnFixture) state() string { return f.snoozes.rows["sjob-1"].State }

// returnUntilMovesBack runs the return through 1a (unread) and 1b (moves back queued), the
// unread flag applied in between.
func (f *returnFixture) returnUntilMovesBack(t *testing.T, job scheduler.Job) {
	t.Helper()
	if err := f.run(t, job); !isWait(err, errUnreadRunning) || f.state() != postgres.SnoozeReturning {
		t.Fatalf("1a: err=%v state=%s", err, f.state())
	}
	f.status.finish("snooze", "sjob-1:unread", "done")
	if err := f.run(t, job); !isWait(err, errReturnMovesRunning) {
		t.Fatalf("1b: err=%v", err)
	}
}

func TestReturnHandlerOnScheduledMovesTheThreadWhenTheFolderIsReady(t *testing.T) {
	f := newReturnFixture(true)
	if err := f.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"move m1 → Plainpost/Snoozed", "move m2 → Plainpost/Snoozed"}; !equalLines(f.actions.summary(), want) {
		t.Fatalf("actions = %v", f.actions.summary())
	}
	for _, action := range f.actions.actions {
		if action.Source != "snooze" || action.SourceRef != "sjob-1:in" || action.MailboxID != testMailbox {
			t.Fatalf("action = %#v", action)
		}
	}
	if row := f.snoozes.rows["sjob-1"]; row.State != postgres.SnoozeActive || row.ThreadID != "T" || len(row.Refs) != 2 || row.FolderPath != "Plainpost/Snoozed" {
		t.Fatalf("row = %#v", row)
	}
}

func TestReturnHandlerFirstSnoozeWaitsForTheFolder(t *testing.T) {
	f := newReturnFixture(false)
	if err := f.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob()); err != nil {
		t.Fatal(err)
	}
	if len(f.actions.actions) != 0 || f.state() != postgres.SnoozeAwaitingFolder || f.nudged != 1 {
		t.Fatalf("actions=%v state=%s nudged=%d", f.actions.summary(), f.state(), f.nudged)
	}
}

func TestReturnHandlerRefusesWhatIsntInTheInboxOrAlreadyPast(t *testing.T) {
	f := newReturnFixture(true)
	f.snoozes.inbox.Refs = nil
	if err := f.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob()); err == nil {
		t.Fatal("a conversation not in the Inbox was snoozed")
	}
	g := newReturnFixture(true)
	past := defaultSnoozeJob()
	past.DueAt = testNow
	if err := g.handler.OnScheduled(context.Background(), nil, past); err == nil || len(g.actions.actions) != 0 {
		t.Fatalf("past: %v %v", err, g.actions.summary())
	}
}

// Until the first snooze's moves land, the conversation still shows in the Inbox, so a second
// device can snooze it under another job: that one is refused, and moves nothing. Once the
// first snooze has ended, the conversation can be snoozed again.
func TestReturnHandlerRefusesASecondSnoozeOfTheSameConversation(t *testing.T) {
	for _, ready := range []bool{true, false} {
		f := newReturnFixture(ready)
		if err := f.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob()); err != nil {
			t.Fatal(err)
		}
		queued := len(f.actions.actions)
		second := snoozeJob("sjob-2", map[string]any{"message_id": "m1"})
		err := f.handler.OnScheduled(context.Background(), nil, second)
		if !errors.Is(err, postgres.ErrSnoozeAlreadySnoozed) || err.Error() != "This conversation already has a reminder." || isRetryable(err) {
			t.Fatalf("folder ready %t: second snooze = %v", ready, err)
		}
		if _, recorded := f.snoozes.rows["sjob-2"]; recorded || len(f.actions.actions) != queued {
			t.Fatalf("folder ready %t: the refused snooze left %v, actions %v", ready, f.snoozes.rows["sjob-2"], f.actions.summary())
		}
		row := f.snoozes.rows["sjob-1"]
		row.State = postgres.SnoozeReturned
		f.snoozes.rows["sjob-1"] = row
		if err := f.handler.OnScheduled(context.Background(), nil, second); err != nil {
			t.Fatalf("folder ready %t: snoozing again after the return = %v", ready, err)
		}
	}
}

func TestReturnHandlerWaitsWhileASnoozeInMoveIsStillRetrying(t *testing.T) {
	f := newReturnFixture(true)
	_ = f.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob())
	f.status.finish("snooze", "sjob-1:in", "done")
	f.status.set("snooze", "sjob-1:in", "m2", "pending") // m2's move is in backoff
	f.actions.actions = nil
	err := f.run(t, defaultSnoozeJob())
	if !isWait(err, errSnoozeMovesRunning) || len(f.actions.actions) != 0 || f.state() != postgres.SnoozeActive || len(f.events.events) != 0 {
		t.Fatalf("err=%v actions=%v state=%s", err, f.actions.summary(), f.state())
	}
	// Should the attempts run out once the waiting has turned into retries, the job's reason
	// is what every device shows.
	late := defaultSnoozeJob()
	late.DueAt = testNow.Add(-maxReturnDeferral)
	if err := f.run(t, late); err.Error() != partialReturnReason || !errors.Is(err, errSnoozeMovesRunning) {
		t.Fatalf("the retry's reason = %q", err.Error())
	}
}

// A due return waits on its own steps (moves into the folder, the unread flag, the moves back)
// by looking again every scheduler tick, without spending attempts or recording a failure:
// the mail and its push come back seconds after those steps finish, not after a backoff.
// Past maxReturnDeferral the waits are ordinary retries again, so a step that never ends runs
// the attempts out and the rescue takes over.
func TestReturnHandlerWaitsForItsOwnStepsEveryTick(t *testing.T) {
	f := newReturnFixture(true)
	_ = f.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob())
	f.actions.actions = nil
	if err := f.run(t, defaultSnoozeJob()); !isWait(err, errSnoozeMovesRunning) {
		t.Fatalf("moves in running: %v", err)
	}
	f.status.finish("snooze", "sjob-1:in", "done")
	f.snoozes.present = []postgres.SnoozeRef{m1Moved, m2Moved}
	if err := f.run(t, defaultSnoozeJob()); !isWait(err, errUnreadRunning) || f.state() != postgres.SnoozeReturning {
		t.Fatalf("1a: %v state=%s", err, f.state())
	}
	if err := f.run(t, defaultSnoozeJob()); !isWait(err, errUnreadRunning) {
		t.Fatalf("unread running: %v", err)
	}
	f.status.finish("snooze", "sjob-1:unread", "done")
	if err := f.run(t, defaultSnoozeJob()); !isWait(err, errReturnMovesRunning) {
		t.Fatalf("1b: %v", err)
	}
	if err := f.run(t, defaultSnoozeJob()); !isWait(err, errReturnMovesRunning) {
		t.Fatalf("moves back running: %v", err)
	}
	f.status.finish("snooze", "sjob-1:out", "done")
	if err := f.run(t, defaultSnoozeJob()); err != nil || len(f.events.events) != 1 {
		t.Fatalf("finish: %v events=%d", err, len(f.events.events))
	}

	// A step still running maxReturnDeferral after the due time: a retry with the user's reason.
	g := newReturnFixture(true)
	_ = g.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob())
	stuck := defaultSnoozeJob()
	stuck.DueAt = testNow.Add(-maxReturnDeferral)
	err := g.run(t, stuck)
	if !isRetryable(err) || err.Error() != partialReturnReason || !errors.Is(err, errSnoozeMovesRunning) {
		t.Fatalf("past the bound: %v", err)
	}
	stuck.DueAt = testNow.Add(-maxReturnDeferral + time.Second)
	if err := g.run(t, stuck); !isWait(err, errSnoozeMovesRunning) {
		t.Fatalf("just inside the bound: %v", err)
	}
}

// Flags move with a message, and no message ID survives a generic-IMAP move: the newest is
// marked unread in the folder first, the moves back are queued only once that is done, and the
// return then finishes from the actions' outcomes, without waiting for the Inbox copies.
func TestReturnHandlerMarksTheNewestUnreadBeforeMovingBackThenPushes(t *testing.T) {
	f := snoozed(t)
	err := f.run(t, defaultSnoozeJob())
	if !isWait(err, errUnreadRunning) || f.state() != postgres.SnoozeReturning || !equalLines(f.actions.summary(), []string{"unread m2-moved"}) ||
		f.actions.actions[0].SourceRef != "sjob-1:unread" || f.actions.actions[0].Seen {
		t.Fatalf("1a: err=%v state=%s actions=%v", err, f.state(), f.actions.summary())
	}
	if f.sync.calls != 0 {
		t.Fatal("a projection that shows every landed message needs no provider sync")
	}
	// The flag is still being set: nothing moves yet.
	f.actions.actions = nil
	if err := f.run(t, defaultSnoozeJob()); !isWait(err, errUnreadRunning) || len(f.actions.actions) != 0 {
		t.Fatalf("while the flag is set: err=%v actions=%v", err, f.actions.summary())
	}
	f.status.finish("snooze", "sjob-1:unread", "done")
	if err := f.run(t, defaultSnoozeJob()); !isWait(err, errReturnMovesRunning) || !equalLines(f.actions.summary(), []string{"move m1-moved → inbox", "move m2-moved → inbox"}) ||
		f.actions.actions[0].SourceRef != "sjob-1:out" {
		t.Fatalf("1b: err=%v actions=%v", err, f.actions.summary())
	}
	if len(f.events.events) != 0 {
		t.Fatal("no push before the mail is back")
	}
	f.actions.actions = nil
	if err := f.run(t, defaultSnoozeJob()); !isWait(err, errReturnMovesRunning) || len(f.actions.actions) != 0 {
		t.Fatalf("while moving: err=%v actions=%v", err, f.actions.summary())
	}
	// The moves are done; the projection still shows the folder copies and no Inbox copy yet.
	f.status.finish("snooze", "sjob-1:out", "done")
	if err := f.handler.Run(context.Background(), defaultSnoozeJob(), scheduler.Outcome{LateBy: 3 * time.Hour}); err != nil {
		t.Fatalf("phase 2: %v", err)
	}
	if f.state() != postgres.SnoozeReturned || len(f.actions.actions) != 0 {
		t.Fatalf("state=%s actions=%v", f.state(), f.actions.summary())
	}
	ev := f.events.events
	if len(ev) != 1 || ev[0].Kind != protocolnotification.KindSnoozeReturned || ev[0].Preview != "Back in your Inbox" ||
		ev[0].Subject != "Plans" || ev[0].Sender != "Ada" || ev[0].ThreadID != "T" || ev[0].MessageID != "m2" || ev[0].MailboxID != testMailbox {
		t.Fatalf("events = %#v (opened by thread; a late return says nothing about lateness)", ev)
	}
	if !equalLines(f.silencer.asked, []string{"m2-moved"}) {
		t.Fatalf("the block rules were asked about %v", f.silencer.asked)
	}
	// A rerun after a lost lease does nothing more.
	if err := f.run(t, defaultSnoozeJob()); err != nil || len(f.actions.actions) != 0 || len(f.events.events) != 1 {
		t.Fatalf("rerun: err=%v actions=%v events=%d", err, f.actions.summary(), len(f.events.events))
	}
}

// The moves into the folder landed, but the Node hasn't synced the folder: the projection shows
// none or only some of the copies. The provider sync fence runs, and then everything returns.
func TestReturnHandlerReturnsEverythingWhenTheFolderIsNotSyncedYet(t *testing.T) {
	for name, stale := range map[string][]postgres.SnoozeRef{"none": nil, "some": {m1Moved}} {
		f := snoozed(t)
		f.snoozes.present = stale
		f.sync.onSync = func() { f.snoozes.present = []postgres.SnoozeRef{m1Moved, m2Moved} }
		if err := f.run(t, defaultSnoozeJob()); !isWait(err, errUnreadRunning) || f.sync.calls != 1 || !equalLines(f.actions.summary(), []string{"unread m2-moved"}) {
			t.Fatalf("%s: err=%v syncs=%d actions=%v", name, err, f.sync.calls, f.actions.summary())
		}
		// NS-P2: the fence is the snooze's own mailbox, its Snoozed folder and Inbox, not the whole account.
		if len(f.sync.folders) != 1 || len(f.sync.folders[0]) != 2 || f.sync.folders[0][1] != "INBOX" || f.sync.folders[0][0] == "" {
			t.Fatalf("%s: the fence asked for %v", name, f.sync.folders)
		}
		f.status.finish("snooze", "sjob-1:unread", "done")
		_ = f.run(t, defaultSnoozeJob())
		if want := []string{"unread m2-moved", "move m1-moved → inbox", "move m2-moved → inbox"}; !equalLines(f.actions.summary(), want) || f.sync.calls != 1 {
			t.Fatalf("%s: actions=%v syncs=%d", name, f.actions.summary(), f.sync.calls)
		}
	}
	// The sync can't complete now: nothing is done, and the next attempt tries again.
	for name, prepare := range map[string]func(*returnFixture){
		"sync failed": func(f *returnFixture) { f.sync.err = errors.New("sync runtime is unavailable") },
		"no sync":     func(f *returnFixture) { f.handler.Sync = nil },
	} {
		g := snoozed(t)
		g.snoozes.present = nil
		prepare(g)
		if err := g.run(t, defaultSnoozeJob()); !isRetryable(err) || err.Error() != partialReturnReason || len(g.actions.actions) != 0 || g.state() != postgres.SnoozeActive {
			t.Fatalf("%s: err=%v actions=%v state=%s", name, err, g.actions.summary(), g.state())
		}
	}
}

// Undo right after a snooze (Unsnooze, due now) finds the moves into the folder still running,
// then landed but not synced: every message still comes back, with no push.
func TestReturnHandlerUndoSecondsAfterASnoozeReturnsEveryMessage(t *testing.T) {
	f := newReturnFixture(true)
	_ = f.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob())
	f.actions.actions = nil
	undo := manualSnoozeJob()
	if err := f.handler.OnUpdated(context.Background(), nil, undo); err != nil {
		t.Fatal(err)
	}
	if err := f.run(t, undo); !isWait(err, errSnoozeMovesRunning) || len(f.actions.actions) != 0 {
		t.Fatalf("moves in running: err=%v actions=%v", err, f.actions.summary())
	}
	f.status.finish("snooze", "sjob-1:in", "done") // landed; the folder isn't synced (present is empty)
	f.sync.onSync = func() { f.snoozes.present = []postgres.SnoozeRef{m1Moved, m2Moved} }
	f.returnUntilMovesBack(t, undo)
	f.status.finish("snooze", "sjob-1:out", "done")
	if err := f.run(t, undo); err != nil || f.state() != postgres.SnoozeReturned {
		t.Fatalf("err=%v state=%s", err, f.state())
	}
	if want := []string{"unread m2-moved", "move m1-moved → inbox", "move m2-moved → inbox"}; !equalLines(f.actions.summary(), want) || len(f.events.events) != 0 {
		t.Fatalf("actions=%v events=%d", f.actions.summary(), len(f.events.events))
	}
}

// Nothing was hidden: no move into the folder landed, or the synced folder holds none of it.
func TestReturnHandlerEndsSilentlyWhenNothingIsInTheFolder(t *testing.T) {
	f := snoozed(t)
	f.status.finish("snooze", "sjob-1:in", "failed")
	f.snoozes.present = nil
	if err := f.run(t, defaultSnoozeJob()); err != nil || f.state() != postgres.SnoozeReturned || len(f.actions.actions) != 0 || f.sync.calls != 0 || len(f.events.events) != 0 {
		t.Fatalf("no move landed: err=%v state=%s actions=%v syncs=%d", err, f.state(), f.actions.summary(), f.sync.calls)
	}
	g := snoozed(t)
	g.snoozes.present = nil // deleted or moved away in another app, as the sync confirms
	if err := g.run(t, defaultSnoozeJob()); err != nil || g.state() != postgres.SnoozeReturned || len(g.actions.actions) != 0 || g.sync.calls != 1 || len(g.events.events) != 0 {
		t.Fatalf("gone elsewhere: err=%v state=%s actions=%v syncs=%d", err, g.state(), g.actions.summary(), g.sync.calls)
	}
}

func TestReturnHandlerDoesNotRepeatAStepOnARerun(t *testing.T) {
	f := snoozed(t)
	_ = f.run(t, defaultSnoozeJob())
	f.status.set("snooze", "sjob-1:unread", "m2-moved", "pending")
	_ = f.run(t, defaultSnoozeJob())
	if !equalLines(f.actions.summary(), []string{"unread m2-moved"}) {
		t.Fatalf("rerun while the flag is pending: %v", f.actions.summary())
	}
	f.status.finish("snooze", "sjob-1:unread", "done")
	_ = f.run(t, defaultSnoozeJob())
	_ = f.run(t, defaultSnoozeJob()) // the job re-runs after a lease loss: the moves are queued already
	if want := []string{"unread m2-moved", "move m1-moved → inbox", "move m2-moved → inbox"}; !equalLines(f.actions.summary(), want) {
		t.Fatalf("actions = %v", f.actions.summary())
	}
	// An unread flag that failed doesn't hold the mail back.
	g := snoozed(t)
	_ = g.run(t, defaultSnoozeJob())
	g.status.finish("snooze", "sjob-1:unread", "failed")
	if err := g.run(t, defaultSnoozeJob()); !isWait(err, errReturnMovesRunning) || len(g.actions.actions) != 3 {
		t.Fatalf("after a failed flag: err=%v actions=%v", err, g.actions.summary())
	}
}

func TestReturnHandlerAFailedMoveIsReportedAndNeverHidesMail(t *testing.T) {
	// A move into the folder that failed left that message in the Inbox: the return goes on.
	f := snoozed(t)
	f.status.set("snooze", "sjob-1:in", "m1", "failed")
	f.snoozes.present = []postgres.SnoozeRef{m2Moved}
	f.returnUntilMovesBack(t, defaultSnoozeJob())
	if !equalLines(f.actions.summary(), []string{"unread m2-moved", "move m2-moved → inbox"}) {
		t.Fatalf("failed in-move: actions=%v", f.actions.summary())
	}
	// A move back that failed: the rest comes back with the push, and the job ends with a reason
	// every device shows; OnFailed then rescues what is left.
	g := snoozed(t)
	g.returnUntilMovesBack(t, defaultSnoozeJob())
	g.status.finish("snooze", "sjob-1:out", "done")
	g.status.set("snooze", "sjob-1:out", "m1-moved", "failed")
	err := g.run(t, defaultSnoozeJob())
	if err == nil || isRetryable(err) || err.Error() != partialReturnReason || g.state() != postgres.SnoozeReturned || len(g.events.events) != 1 {
		t.Fatalf("failed out-move: err=%v state=%s events=%d", err, g.state(), len(g.events.events))
	}
	// A rerun (the Node stopped before the failure was recorded) reports it again, and nothing more.
	g.actions.actions = nil
	if err := g.run(t, defaultSnoozeJob()); err == nil || err.Error() != partialReturnReason || len(g.actions.actions) != 0 || len(g.events.events) != 1 {
		t.Fatalf("rerun: err=%v actions=%v events=%d", err, g.actions.summary(), len(g.events.events))
	}
	// Every move back failed: nothing came back, so nothing is pushed yet; the rescue will.
	h := snoozed(t)
	h.returnUntilMovesBack(t, defaultSnoozeJob())
	h.status.finish("snooze", "sjob-1:out", "failed")
	if err := h.run(t, defaultSnoozeJob()); err == nil || err.Error() != partialReturnReason || h.state() != postgres.SnoozeReturning || len(h.events.events) != 0 {
		t.Fatalf("all failed: err=%v state=%s events=%d", err, h.state(), len(h.events.events))
	}
	h.actions.actions = nil
	if err := h.handler.OnFailed(context.Background(), nil, defaultSnoozeJob(), partialReturnReason); err != nil ||
		!equalLines(h.actions.summary(), []string{"move m1-moved → inbox", "move m2-moved → inbox"}) || h.state() != postgres.SnoozeFailed ||
		len(h.events.events) != 1 || h.events.events[0].Preview != rescuedPreview || h.events.events[0].ThreadID != "T" {
		t.Fatalf("rescue after all failed: %v state=%s actions=%v events=%#v", err, h.state(), h.actions.summary(), h.events.events)
	}
}

func TestReturnHandlerRescuesTheMailWhenTheAttemptsRunOutWhileAMoveIntoTheFolderKeepsFailing(t *testing.T) {
	f := newReturnFixture(true)
	_ = f.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob())
	f.status.finish("snooze", "sjob-1:in", "done")
	f.status.set("snooze", "sjob-1:in", "m2", "pending") // m2's move keeps failing and backing off
	f.snoozes.present = []postgres.SnoozeRef{m1Moved}
	f.actions.actions = nil
	// The worker: past maxReturnDeferral every attempt only retries, until the platform's cap.
	job := defaultSnoozeJob()
	job.DueAt = testNow.Add(-maxReturnDeferral)
	for attempt := 1; attempt <= scheduler.MaxAttempts; attempt++ {
		job.Attempts = attempt
		if err := f.handler.Run(context.Background(), job, scheduler.Outcome{}); !isRetryable(err) {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	if len(f.actions.actions) != 0 {
		t.Fatalf("waiting queued %v", f.actions.summary())
	}
	// Exhausted: the platform fails the job and calls the failure observer.
	if err := f.handler.OnFailed(context.Background(), nil, job, partialReturnReason); err != nil {
		t.Fatal(err)
	}
	if want := []string{"move m1-moved → inbox"}; !equalLines(f.actions.summary(), want) || f.actions.actions[0].SourceRef != "sjob-1:rescue" {
		t.Fatalf("rescue = %v", f.actions.summary())
	}
	if f.status.states["snooze|sjob-1:in"]["m2"] != "failed" {
		t.Fatal("the still-pending move into the folder must never run after the rescue")
	}
	if f.state() != postgres.SnoozeFailed {
		t.Fatalf("state = %s", f.state())
	}
	if ev := f.events.events; len(ev) != 1 || ev[0].Kind != protocolnotification.KindSnoozeReturned || ev[0].Preview != "Your mail is coming back to your Inbox." || ev[0].ThreadID != "T" {
		t.Fatalf("events = %#v", ev)
	}
	// A second failure callback (replay) does nothing more.
	if err := f.handler.OnFailed(context.Background(), nil, job, "again"); err != nil || len(f.actions.actions) != 1 || len(f.events.events) != 1 {
		t.Fatalf("replay: %v", err)
	}
	// Mail that landed but the projection doesn't show yet: the push still says it is coming
	// back (the sweep returns it), and asks the block rules about the landed message.
	g := snoozed(t)
	g.snoozes.present = nil
	if err := g.handler.OnFailed(context.Background(), nil, defaultSnoozeJob(), partialReturnReason); err != nil || len(g.actions.actions) != 0 ||
		len(g.events.events) != 1 || !equalLines(g.silencer.asked, []string{"m2"}) {
		t.Fatalf("unsynced: %v actions=%v events=%d asked=%v", err, g.actions.summary(), len(g.events.events), g.silencer.asked)
	}
	// Nothing ever landed in the folder: nothing to say.
	h := newReturnFixture(true)
	_ = h.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob())
	if err := h.handler.OnFailed(context.Background(), nil, defaultSnoozeJob(), partialReturnReason); err != nil || len(h.events.events) != 0 || h.state() != postgres.SnoozeFailed {
		t.Fatalf("nothing hidden: %v events=%d state=%s", err, len(h.events.events), h.state())
	}
}

// A failure after the return pushed leaves the snooze returned: only what a failed move back
// left behind is queued, and nothing is pushed again.
func TestReturnHandlerRescueAfterAPartialReturnDoesNotPushTwice(t *testing.T) {
	g := snoozed(t)
	g.returnUntilMovesBack(t, defaultSnoozeJob())
	g.status.finish("snooze", "sjob-1:out", "done")
	g.status.set("snooze", "sjob-1:out", "m1-moved", "failed")
	err := g.run(t, defaultSnoozeJob())
	if err == nil || err.Error() != partialReturnReason {
		t.Fatalf("err = %v", err)
	}
	g.actions.actions = nil
	if err := g.handler.OnFailed(context.Background(), nil, defaultSnoozeJob(), err.Error()); err != nil {
		t.Fatal(err)
	}
	// m2-moved's move back landed; the projection hasn't seen it, and it isn't moved again.
	if !equalLines(g.actions.summary(), []string{"move m1-moved → inbox"}) || g.state() != postgres.SnoozeReturned || len(g.events.events) != 1 {
		t.Fatalf("actions=%v state=%s events=%d", g.actions.summary(), g.state(), len(g.events.events))
	}
}

func TestReturnHandlerEarlyWakeAndManualUnsnoozeDoNotPush(t *testing.T) {
	for name, prepare := range map[string]func(*fakeSnoozes) scheduler.Job{
		"early wake": func(s *fakeSnoozes) scheduler.Job {
			row := s.rows["sjob-1"]
			row.EarlyWake = true
			s.rows["sjob-1"] = row
			return defaultSnoozeJob()
		},
		"manual": func(*fakeSnoozes) scheduler.Job { return manualSnoozeJob() },
	} {
		f := snoozed(t)
		job := prepare(f.snoozes)
		f.returnUntilMovesBack(t, job)
		f.status.finish("snooze", "sjob-1:out", "done")
		if err := f.run(t, job); err != nil {
			t.Fatal(err)
		}
		if len(f.events.events) != 0 || len(f.silencer.asked) != 0 || !equalLines(f.actions.summary(), []string{"unread m2-moved", "move m1-moved → inbox", "move m2-moved → inbox"}) {
			t.Fatalf("%s: events=%#v asked=%v actions=%v", name, f.events.events, f.silencer.asked, f.actions.summary())
		}
	}
}

// A blocked sender stays silent: the conversation still comes back, unread, but no push names it.
func TestReturnHandlerKeepsABlockedSendersReturnSilent(t *testing.T) {
	f := snoozed(t)
	f.silencer.silenced = map[string]bool{"m2-moved": true}
	f.returnUntilMovesBack(t, defaultSnoozeJob())
	f.status.finish("snooze", "sjob-1:out", "done")
	if err := f.run(t, defaultSnoozeJob()); err != nil {
		t.Fatal(err)
	}
	if len(f.events.events) != 0 || f.state() != postgres.SnoozeReturned || !f.snoozes.rows["sjob-1"].EarlyWake ||
		!equalLines(f.actions.summary(), []string{"unread m2-moved", "move m1-moved → inbox", "move m2-moved → inbox"}) {
		t.Fatalf("events=%#v state=%s actions=%v", f.events.events, f.state(), f.actions.summary())
	}

	// The rules can't be read right now: nothing is done, and the next attempt asks again.
	g := snoozed(t)
	g.silencer.err = errors.New("connection reset")
	err := g.run(t, defaultSnoozeJob())
	if !isRetryable(err) || err.Error() != partialReturnReason || len(g.actions.actions) != 0 || len(g.events.events) != 0 || g.state() != postgres.SnoozeActive {
		t.Fatalf("unreadable rules: err=%v actions=%v events=%d state=%s", err, g.actions.summary(), len(g.events.events), g.state())
	}

	// The rescue's push is silenced the same way, and so is it when the rules can't be read.
	for name, silencer := range map[string]*fakeSilencer{
		"blocked":    {silenced: map[string]bool{"m1-moved": true}},
		"unreadable": {err: errors.New("connection reset")},
	} {
		h := snoozed(t)
		h.handler.Silencer = silencer
		h.snoozes.present = []postgres.SnoozeRef{m1Moved}
		if err := h.handler.OnFailed(context.Background(), nil, defaultSnoozeJob(), partialReturnReason); err != nil ||
			!equalLines(h.actions.summary(), []string{"move m1-moved → inbox"}) || len(h.events.events) != 0 || h.state() != postgres.SnoozeFailed {
			t.Fatalf("rescue, %s: %v actions=%v events=%d", name, err, h.actions.summary(), len(h.events.events))
		}
	}
}

// The folder worker made a first snooze active (and queued its moves) just as its time came:
// the return must not drop it with the mail already on its way into the folder.
func TestReturnHandlerDoesNotDropASnoozeTheFolderWorkerJustStarted(t *testing.T) {
	f := newReturnFixture(false)
	_ = f.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob())
	stale := &staleSnoozes{fakeSnoozes: f.snoozes, state: postgres.SnoozeAwaitingFolder}
	f.handler.Snoozes = stale
	row := f.snoozes.rows["sjob-1"]
	row.State, row.FolderPath = postgres.SnoozeActive, "Plainpost/Snoozed"
	f.snoozes.rows["sjob-1"] = row
	if err := f.run(t, defaultSnoozeJob()); !isRetryable(err) || f.state() != postgres.SnoozeActive {
		t.Fatalf("err=%v state=%s", err, f.state())
	}
	// Nothing was moved for a first snooze whose folder never came: it ends silently.
	g := newReturnFixture(false)
	_ = g.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob())
	if err := g.run(t, defaultSnoozeJob()); err != nil || g.state() != postgres.SnoozeReturned || len(g.events.events) != 0 {
		t.Fatalf("never ready: err=%v state=%s events=%d", err, g.state(), len(g.events.events))
	}
}

// staleSnoozes reports a snooze state read before a concurrent change.
type staleSnoozes struct {
	*fakeSnoozes
	state string
}

func (s *staleSnoozes) SnoozeByJob(ctx context.Context, account identity.AccountID, jobID string) (postgres.Snooze, error) {
	row, err := s.fakeSnoozes.SnoozeByJob(ctx, account, jobID)
	row.State = s.state
	return row, err
}

func TestReturnHandlerUpdateAndCancel(t *testing.T) {
	f := newReturnFixture(true)
	_ = f.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob())
	later := defaultSnoozeJob()
	later.DueAt = testNow.Add(5 * time.Hour)
	if err := f.handler.OnUpdated(context.Background(), nil, later); err != nil || !f.snoozes.rows["sjob-1"].WakeAt.Equal(later.DueAt) {
		t.Fatalf("change time: %v %v", err, f.snoozes.rows["sjob-1"].WakeAt)
	}
	f.actions.actions = nil
	if err := f.handler.OnCancelled(context.Background(), nil, defaultSnoozeJob()); err != nil || f.state() != postgres.SnoozeCancelled || len(f.actions.actions) != 0 {
		t.Fatalf("cancel: %v %s %v", err, f.state(), f.actions.summary())
	}
	if err := f.run(t, defaultSnoozeJob()); err != nil || len(f.actions.actions) != 0 {
		t.Fatalf("Run after cancel: %v %v", err, f.actions.summary())
	}
}

// Clients unsnooze with an update. A cancel that does reach a snooze must not leave its mail in
// the hidden folder: pending moves in end, what is there goes back, and a move that was already
// running when the cancel came is returned by the folder worker's sweep once it lands.
func TestReturnHandlerCancelNeverLeavesMailInTheFolder(t *testing.T) {
	f := snoozed(t)
	f.status.set("snooze", "sjob-1:in", "m2", "pending")
	f.snoozes.present = []postgres.SnoozeRef{m1Moved}
	if err := f.handler.OnCancelled(context.Background(), nil, defaultSnoozeJob()); err != nil {
		t.Fatal(err)
	}
	if !equalLines(f.actions.summary(), []string{"move m1-moved → inbox"}) || f.actions.actions[0].SourceRef != "sjob-1:rescue" ||
		f.status.states["snooze|sjob-1:in"]["m2"] != "failed" || f.state() != postgres.SnoozeCancelled || len(f.events.events) != 0 {
		t.Fatalf("actions=%v in=%v state=%s events=%d", f.actions.summary(), f.status.states["snooze|sjob-1:in"], f.state(), len(f.events.events))
	}

	// The cancel races a move into the folder that is already running.
	g := newReturnFixture(true)
	_ = g.handler.OnScheduled(context.Background(), nil, defaultSnoozeJob())
	g.status.finish("snooze", "sjob-1:in", "done")
	g.status.set("snooze", "sjob-1:in", "m2", "running")
	g.snoozes.present = []postgres.SnoozeRef{m1Moved}
	g.actions.actions = nil
	if err := g.handler.OnCancelled(context.Background(), nil, defaultSnoozeJob()); err != nil || !equalLines(g.actions.summary(), []string{"move m1-moved → inbox"}) {
		t.Fatalf("cancel: %v %v", err, g.actions.summary())
	}
	if g.status.states["snooze|sjob-1:in"]["m2"] != "running" {
		t.Fatal("a running move can't be cancelled")
	}
	sweep := func() int {
		t.Helper()
		ended, err := g.snoozes.RecentlyFinishedSnoozes(context.Background(), testNow.Add(-24*time.Hour), 32)
		if err != nil || len(ended) != 1 {
			t.Fatalf("finished = %v, %v", ended, err)
		}
		queued, err := sweepSnooze(context.Background(), inlineTx{}, g.snoozes, g.status, g.actions, ended[0], testNow)
		if err != nil {
			t.Fatal(err)
		}
		return queued
	}
	if sweep() != 0 {
		t.Fatal("the sweep raced moves still in flight")
	}
	// m2 lands, the rescue of m1 lands, the folder syncs.
	g.status.set("snooze", "sjob-1:in", "m2", "done")
	g.status.finish("snooze", "sjob-1:rescue", "done")
	g.snoozes.present = []postgres.SnoozeRef{m1Moved, m2Moved} // m1's rescue isn't synced yet
	g.actions.actions = nil
	if sweep() != 1 || !equalLines(g.actions.summary(), []string{"move m2-moved → inbox"}) || g.actions.actions[0].SourceRef != "sjob-1:rescue" {
		t.Fatalf("sweep = %v", g.actions.summary())
	}

	// A cancel while the conversation is coming back: the moves back run, nothing is hidden.
	h := snoozed(t)
	h.returnUntilMovesBack(t, defaultSnoozeJob())
	h.actions.actions = nil
	if err := h.handler.OnCancelled(context.Background(), nil, defaultSnoozeJob()); err != nil || h.state() != postgres.SnoozeCancelled ||
		len(h.actions.actions) != 0 {
		t.Fatalf("cancel while returning: %v state=%s actions=%v (the moves back are on their way)", err, h.state(), h.actions.summary())
	}
}

// The rescue of an ended snooze never pulls a newer snooze's mail out: the same conversation,
// back in the Inbox, was snoozed again.
func TestReturnHandlerRescueLeavesANewerSnoozeOfTheConversationAlone(t *testing.T) {
	f := snoozed(t)
	_ = f.handler.OnFailed(context.Background(), nil, defaultSnoozeJob(), partialReturnReason)
	f.status.finish("snooze", "sjob-1:rescue", "done")
	f.snoozes.rows["sjob-2"] = postgres.Snooze{AccountID: account(), JobID: "sjob-2", LogicalMailbox: testLogical, ThreadID: "T", FolderPath: "Plainpost/Snoozed",
		State: postgres.SnoozeActive, Refs: []postgres.SnoozeRef{{MessageID: "m1-back", RFCMessageID: "<m1@x>"}, {MessageID: "m2-back", RFCMessageID: "<m2@x>"}}}
	f.snoozes.present = []postgres.SnoozeRef{{MessageID: "m1-again", RFCMessageID: "<m1@x>"}, {MessageID: "m2-again", RFCMessageID: "<m2@x>"}}
	f.actions.actions = nil
	if queued, err := sweepSnooze(context.Background(), inlineTx{}, f.snoozes, f.status, f.actions, f.snoozes.rows["sjob-1"], testNow); err != nil || queued != 0 || len(f.actions.actions) != 0 {
		t.Fatalf("sweep: %d %v %v", queued, err, f.actions.summary())
	}
}

func TestReturnHandlerChangeTimeAndUnsnoozeOnceTheConversationIsComingBack(t *testing.T) {
	later := defaultSnoozeJob()
	later.DueAt = testNow.Add(5 * time.Hour)
	// The return began: Change Time is refused; Unsnooze is accepted.
	f := snoozed(t)
	_ = f.run(t, defaultSnoozeJob())
	if err := f.handler.OnUpdated(context.Background(), nil, later); err == nil || isRetryable(err) || err.Error() != comingBackReason {
		t.Fatalf("change time while returning: %v", err)
	}
	if err := f.handler.OnUpdated(context.Background(), nil, manualSnoozeJob()); err != nil {
		t.Fatalf("unsnooze while returning: %v", err)
	}
	// A reply woke it: Change Time is refused the same way.
	g := snoozed(t)
	row := g.snoozes.rows["sjob-1"]
	row.EarlyWake = true
	g.snoozes.rows["sjob-1"] = row
	if err := g.handler.OnUpdated(context.Background(), nil, later); err == nil || err.Error() != comingBackReason || !g.snoozes.rows["sjob-1"].WakeAt.Equal(defaultSnoozeJob().DueAt) {
		t.Fatalf("change time after an early wake: %v", err)
	}
}

// A malformed job fails with a reason a device can show, and its failure is recorded.
func TestReturnHandlerAMalformedJobFailsWithAReasonDevicesShow(t *testing.T) {
	f := newReturnFixture(true)
	job := defaultSnoozeJob()
	job.AccountID = "not-an-account"
	if err := f.run(t, job); err == nil || isRetryable(err) || err.Error() != unsnoozableReason {
		t.Fatalf("Run = %v", err)
	}
	if err := f.handler.OnFailed(context.Background(), nil, job, unsnoozableReason); err != nil {
		t.Fatalf("OnFailed of a malformed job must let the failure commit: %v", err)
	}
}

type fakeJobCanceller struct{ cancelled []string }

func (f *fakeJobCanceller) CancelScheduledJobInTx(_ context.Context, _ pgx.Tx, _ identity.AccountID, jobID string) (bool, error) {
	f.cancelled = append(f.cancelled, jobID)
	return true, nil
}

func TestEndForPauseCancelsTheJobAndQueuesTheMoveBack(t *testing.T) {
	f := snoozed(t)
	f.status.set("snooze", "sjob-1:in", "m2", "pending")
	f.snoozes.present = []postgres.SnoozeRef{m1Moved}
	jobs := &fakeJobCanceller{}
	ended, err := EndForPause(context.Background(), nil, f.snoozes, jobs, f.status, f.actions, f.snoozes.rows["sjob-1"], testNow)
	if err != nil || !ended {
		t.Fatalf("EndForPause = %t, %v", ended, err)
	}
	if len(jobs.cancelled) != 1 || jobs.cancelled[0] != "sjob-1" || f.state() != postgres.SnoozeCancelled {
		t.Fatalf("jobs=%v state=%s", jobs.cancelled, f.state())
	}
	if !equalLines(f.actions.summary(), []string{"move m1-moved → inbox"}) || f.actions.actions[0].SourceRef != "sjob-1:rescue" || f.status.states["snooze|sjob-1:in"]["m2"] != "failed" {
		t.Fatalf("actions=%v in=%v", f.actions.summary(), f.status.states["snooze|sjob-1:in"])
	}
	if len(f.events.events) != 0 {
		t.Fatalf("a pause return pushes nothing: %v", f.events.events)
	}
}

func TestEndForPauseOnAnEndedSnoozeDoesNothing(t *testing.T) {
	f := snoozed(t)
	f.snoozes.present = []postgres.SnoozeRef{m1Moved}
	jobs := &fakeJobCanceller{}
	if _, err := EndForPause(context.Background(), nil, f.snoozes, jobs, f.status, f.actions, f.snoozes.rows["sjob-1"], testNow); err != nil {
		t.Fatal(err)
	}
	queued := len(f.actions.actions)
	ended, err := EndForPause(context.Background(), nil, f.snoozes, jobs, f.status, f.actions, f.snoozes.rows["sjob-1"], testNow)
	if err != nil || ended || len(f.actions.actions) != queued {
		t.Fatalf("second = %t, %v, actions %v", ended, err, f.actions.summary())
	}
}

func modeJob(mode any) scheduler.Job {
	return snoozeJob("sjob-1", map[string]any{"message_id": "m2", "subject": "Plans", "sender": "Ada", "mode": mode})
}

func TestParseReturnJobReadsMode(t *testing.T) {
	for _, mode := range []string{postgres.SnoozeModeStandard, postgres.SnoozeModeIfNoReply, postgres.SnoozeModeRegardless} {
		_, _, payload, err := parseReturnJob(modeJob(mode))
		if err != nil || payload.Mode != mode {
			t.Fatalf("%s: %q, %v", mode, payload.Mode, err)
		}
	}
	// A job scheduled before modes (still waiting when this Node starts) is a standard one.
	if _, _, payload, err := parseReturnJob(defaultSnoozeJob()); err != nil || payload.Mode != postgres.SnoozeModeStandard {
		t.Fatalf("no mode: %q, %v", payload.Mode, err)
	}
}

func TestParseReturnJobRefusesUnknownMode(t *testing.T) {
	for _, mode := range []any{"later", 3, "IF_NO_REPLY"} {
		if _, _, _, err := parseReturnJob(modeJob(mode)); !errors.Is(err, errUnsnoozable) {
			t.Fatalf("%v: %v", mode, err)
		}
	}
}

func TestOnScheduledStoresTheMode(t *testing.T) {
	f := newReturnFixture(true)
	if err := f.handler.OnScheduled(context.Background(), nil, modeJob(postgres.SnoozeModeRegardless)); err != nil {
		t.Fatal(err)
	}
	if got := f.snoozes.rows["sjob-1"].Mode; got != postgres.SnoozeModeRegardless {
		t.Fatalf("mode = %q", got)
	}
}

// Change Time in the picker may also change the mode: the listing's payload and the wake hook
// must then agree.
func TestOnUpdatedFollowsTheMode(t *testing.T) {
	f := newReturnFixture(true)
	if err := f.handler.OnScheduled(context.Background(), nil, modeJob(postgres.SnoozeModeIfNoReply)); err != nil {
		t.Fatal(err)
	}
	if err := f.handler.OnUpdated(context.Background(), nil, modeJob(postgres.SnoozeModeRegardless)); err != nil {
		t.Fatal(err)
	}
	if got := f.snoozes.rows["sjob-1"].Mode; got != postgres.SnoozeModeRegardless {
		t.Fatalf("mode = %q", got)
	}
}

// Hosted Sync's wait: for every mode, moves back still running look again next tick within
// maxReturnDeferral of the due time, and only then retry with the user's reason.
func TestReturnKeepsWaitingWhileMovesBackRun(t *testing.T) {
	for _, mode := range []string{postgres.SnoozeModeStandard, postgres.SnoozeModeIfNoReply, postgres.SnoozeModeRegardless} {
		t.Run(mode, func(t *testing.T) {
			job := modeJob(mode)
			f := newReturnFixture(true)
			if err := f.handler.OnScheduled(context.Background(), nil, job); err != nil {
				t.Fatal(err)
			}
			f.status.finish("snooze", "sjob-1:in", "done")
			f.snoozes.present = []postgres.SnoozeRef{m1Moved, m2Moved}
			if err := f.run(t, job); !isWait(err, errUnreadRunning) {
				t.Fatalf("1a: %v", err)
			}
			f.status.finish("snooze", "sjob-1:unread", "done")
			if err := f.run(t, job); !isWait(err, errReturnMovesRunning) {
				t.Fatalf("1b: %v", err)
			}
			inside := job
			inside.DueAt = testNow.Add(-maxReturnDeferral + time.Second)
			if err := f.run(t, inside); !isWait(err, errReturnMovesRunning) {
				t.Fatalf("inside the bound: %v", err)
			}
			if got := f.state(); got != postgres.SnoozeReturning {
				t.Fatalf("state = %s", got)
			}
			past := job
			past.DueAt = testNow.Add(-maxReturnDeferral)
			if err := f.run(t, past); !isRetryable(err) || err.Error() != partialReturnReason || !errors.Is(err, errReturnMovesRunning) {
				t.Fatalf("past the bound: %v", err)
			}
		})
	}
}
