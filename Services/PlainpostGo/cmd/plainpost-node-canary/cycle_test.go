package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/devicesim"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var testLogical = identity.LogicalMailboxID{7}

// world is a fake clock whose sleep moves it forward.
type world struct{ now time.Time }

func newWorld() *world { return &world{now: time.Date(2026, 10, 29, 10, 0, 0, 0, time.UTC)} }

func (w *world) clock() time.Time { return w.now }

func (w *world) sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w.now = w.now.Add(d)
	return nil
}

// fakeDevice behaves like a Node: the scheduled send is done sendAfter past
// its due time (never when sendAfter < 0), the sent message reaches INBOX
// then, the snooze moves it out 10 s after it is scheduled and back
// returnAfter past its due time (never when returnAfter < 0).
type fakeDevice struct {
	w                      *world
	sendAfter, returnAfter time.Duration
	lateBy                 *int64
	failAt                 string        // "jobs" makes Jobs fail
	hangAt                 string        // "save_draft", "schedule", "jobs" or "sync" blocks that call until its ctx ends
	jobsFailFirst          int           // Jobs fails this many times, then works
	syncFailsAfterSend     bool          // ProviderSync fails once the send is due
	absent                 bool          // while snoozed the message is not in the projection
	snoozeJobStuck         bool          // the snooze job never reads done
	snoozeJobLag           time.Duration // the snooze job reads done this long after the return
	sendJob, snoozeJob     *devicesim.Job
	scheduledAt            time.Time
	drafts                 []devicesim.Draft
	syncs                  int
	cleanupSubjects        []string
	deleted                []string
	cleanupFindErr         error
	deleteState            string // DeleteMessages answers this instead of "applied"
}

// hang blocks until ctx ends when call is f.hangAt.
func (f *fakeDevice) hang(ctx context.Context, call string) error {
	if f.hangAt != call {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeDevice) SaveDraft(ctx context.Context, draft devicesim.Draft) (string, error) {
	if err := f.hang(ctx, "save_draft"); err != nil {
		return "", err
	}
	f.drafts = append(f.drafts, draft)
	return "2", nil
}

func (f *fakeDevice) ScheduleJob(ctx context.Context, job devicesim.Job) (string, error) {
	if err := f.hang(ctx, "schedule"); err != nil {
		return "", err
	}
	switch job.Kind {
	case "scheduled_send":
		f.sendJob = &job
	case "snooze_return":
		f.snoozeJob = &job
		f.scheduledAt = f.w.now
	}
	return "applied", nil
}

func (f *fakeDevice) Jobs(ctx context.Context, _ identity.LogicalMailboxID, kind string) ([]devicesim.JobState, error) {
	if err := f.hang(ctx, "jobs"); err != nil {
		return nil, err
	}
	if f.failAt == "jobs" {
		return nil, errors.New("transport down")
	}
	if f.jobsFailFirst > 0 {
		f.jobsFailFirst--
		return nil, errors.New("transient")
	}
	switch {
	case kind == "scheduled_send" && f.sendJob != nil:
		state := "scheduled"
		if f.sendAfter >= 0 && !f.w.now.Before(f.sendJob.DueAt.Add(f.sendAfter)) {
			state = "done"
		}
		return []devicesim.JobState{{ID: f.sendJob.ID, Kind: kind, State: state, DueAt: f.sendJob.DueAt, LateBySeconds: f.lateBy}}, nil
	case kind == "snooze_return" && f.snoozeJob != nil:
		state := "scheduled"
		if f.returnAfter >= 0 && !f.snoozeJobStuck && !f.w.now.Before(f.snoozeJob.DueAt.Add(f.returnAfter+f.snoozeJobLag)) {
			state = "done"
		}
		return []devicesim.JobState{{ID: f.snoozeJob.ID, Kind: kind, State: state, DueAt: f.snoozeJob.DueAt}}, nil
	}
	return []devicesim.JobState{}, nil
}

func (f *fakeDevice) FindMessage(_ context.Context, _ identity.LogicalMailboxID, subject string) (devicesim.MessageLocation, bool, error) {
	if len(f.drafts) == 0 || subject != f.drafts[0].Subject || f.sendJob == nil || f.sendAfter < 0 || f.w.now.Before(f.sendJob.DueAt.Add(f.sendAfter)) {
		return devicesim.MessageLocation{}, false, nil
	}
	inbox := devicesim.MessageLocation{MessageID: "node-msg-1", MailboxPaths: []string{"INBOX"}}
	if f.snoozeJob == nil || f.w.now.Before(f.scheduledAt.Add(10*time.Second)) {
		return inbox, true, nil
	}
	if f.returnAfter >= 0 && !f.w.now.Before(f.snoozeJob.DueAt.Add(f.returnAfter)) {
		return inbox, true, nil
	}
	if f.absent {
		return devicesim.MessageLocation{}, false, nil
	}
	return devicesim.MessageLocation{MessageID: "node-msg-2", MailboxPaths: []string{"Plainpost/Snoozed"}}, true, nil
}

func (f *fakeDevice) ProviderSync(ctx context.Context, _ identity.LogicalMailboxID) error {
	f.syncs++
	if err := f.hang(ctx, "sync"); err != nil {
		return err
	}
	if f.syncFailsAfterSend && f.sendJob != nil && !f.w.now.Before(f.sendJob.DueAt) {
		return errors.New("sync down")
	}
	return nil
}

func cycle(t *testing.T, f *fakeDevice) cycleResult {
	t.Helper()
	return runNamedCycle(context.Background(), "eu-1", f, testLogical, "canary@example.test", f.w.clock, f.w.sleep)
}

func TestCycleMeasuresLateness(t *testing.T) {
	f := &fakeDevice{w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 95 * time.Second}
	got := cycle(t, f)
	// Polling every 5 s sees the job at the first poll at or after due+7 s.
	if got.Outcome != "ok" || got.SendLate < 7*time.Second || got.SendLate >= 12*time.Second || got.RemindLate < 95*time.Second || got.RemindLate >= 100*time.Second {
		t.Fatalf("result = %+v; want ok, send late ~7 s, remind late ~95 s", got)
	}
	if len(f.drafts) != 1 || f.drafts[0].To[0] != "canary@example.test" || f.sendJob.Kind != "scheduled_send" || f.snoozeJob.Kind != "snooze_return" {
		t.Fatalf("drafts %+v send %+v snooze %+v", f.drafts, f.sendJob, f.snoozeJob)
	}
	if want := "Plainpost canary eu-1 2026-10-29T10:00:00Z"; f.drafts[0].Subject != want {
		t.Fatalf("subject = %q; want %q", f.drafts[0].Subject, want)
	}
	if !f.sendJob.DueAt.Equal(time.Date(2026, 10, 29, 10, 1, 0, 0, time.UTC)) {
		t.Fatalf("send due = %s; want start+60 s", f.sendJob.DueAt)
	}
	var payload map[string]string
	if err := json.Unmarshal(f.snoozeJob.Payload, &payload); err != nil || payload["message_id"] != "node-msg-1" || payload["subject"] != f.drafts[0].Subject || payload["sender"] == "" || len(payload) != 3 {
		t.Fatalf("snooze payload = %s (%v)", f.snoozeJob.Payload, err)
	}
	if f.syncs == 0 {
		t.Fatal("the cycle never asked the Node to sync the provider")
	}
}

func TestRunNamedCycleSubjectOmitsAnEmptyName(t *testing.T) {
	f := &fakeDevice{w: newWorld(), sendAfter: 1, returnAfter: 1}
	runCycle(context.Background(), f, testLogical, "canary@example.test", f.w.clock, f.w.sleep)
	if want := "Plainpost canary 2026-10-29T10:00:00Z"; f.drafts[0].Subject != want {
		t.Fatalf("subject = %q; want %q", f.drafts[0].Subject, want)
	}
}

func TestCyclePrefersLateBySeconds(t *testing.T) {
	three := int64(3)
	f := &fakeDevice{w: newWorld(), sendAfter: 9 * time.Second, returnAfter: 95 * time.Second, lateBy: &three}
	if got := cycle(t, f); got.Outcome != "ok" || got.SendLate != 3*time.Second {
		t.Fatalf("result = %+v; want SendLate 3s", got)
	}
}

func TestCycleSendNeverFiresIsSendFailed(t *testing.T) {
	f := &fakeDevice{w: newWorld(), sendAfter: -1}
	got := cycle(t, f)
	if got.Send != checkMissed {
		t.Fatalf("Send = %v; want the check marked missed", got.Send)
	}
	if got.Outcome != "send_failed" || f.snoozeJob != nil {
		t.Fatalf("result = %+v snooze %+v; want send_failed and no snooze", got, f.snoozeJob)
	}
	if limit := time.Date(2026, 10, 29, 10, 6, 30, 0, time.UTC); f.w.now.After(limit) {
		t.Fatalf("gave up at %s; want within due+5 min", f.w.now)
	}
}

func TestCycleReminderNeverReturnsIsRemindFailed(t *testing.T) {
	f := &fakeDevice{w: newWorld(), sendAfter: 5 * time.Second, returnAfter: -1}
	got := cycle(t, f)
	if got.Outcome != "remind_failed" || got.SendLate == 0 || got.Send != checkMeasured || got.Remind != checkMissed {
		t.Fatalf("result = %+v; want remind_failed with the send lateness kept", got)
	}
}

func TestCycleTransportErrorIsError(t *testing.T) {
	f := &fakeDevice{w: newWorld(), failAt: "jobs"}
	if got := cycle(t, f); got.Outcome != "error" {
		t.Fatalf("result = %+v; want error", got)
	}
}

// A step that never answers (a Node stuck at 503, a draft never filed) ends
// the cycle with outcome error instead of hanging it.
func TestCycleStepThatNeverAnswersIsError(t *testing.T) {
	saved := stepTimeout
	stepTimeout = 20 * time.Millisecond
	t.Cleanup(func() { stepTimeout = saved })
	for _, call := range []string{"save_draft", "schedule", "jobs", "sync"} {
		t.Run(call, func(t *testing.T) {
			f := &fakeDevice{w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 5 * time.Second, hangAt: call}
			done := make(chan cycleResult, 1)
			go func() { done <- cycle(t, f) }()
			select {
			case got := <-done:
				if got.Outcome != "error" {
					t.Fatalf("result = %+v; want error", got)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the cycle hung on a step that never answers")
			}
		})
	}
}

func TestCycleStopsWhenTheContextIsCancelled(t *testing.T) {
	f := &fakeDevice{w: newWorld(), sendAfter: -1}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := runNamedCycle(ctx, "eu-1", f, testLogical, "a@example.test", f.w.clock, f.w.sleep); got.Outcome != "error" {
		t.Fatalf("result = %+v; want error", got)
	}
}

func TestCycleKeepsTheSendValueWhenALaterStepErrors(t *testing.T) {
	f := &fakeDevice{w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 95 * time.Second, syncFailsAfterSend: true}
	got := cycle(t, f)
	if got.Outcome != "error" || got.Send != checkMeasured || got.SendLate < 7*time.Second {
		t.Fatalf("result = %+v; want error with the send measured", got)
	}
}

func TestCycleRetriesTransientErrors(t *testing.T) {
	f := &fakeDevice{w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 95 * time.Second, jobsFailFirst: 3}
	if got := cycle(t, f); got.Outcome != "ok" {
		t.Fatalf("result = %+v; want ok after three failed polls", got)
	}
}

func TestCyclePersistentErrorsEndAsErrorAtTheDeadline(t *testing.T) {
	f := &fakeDevice{w: newWorld(), failAt: "jobs"}
	got := cycle(t, f)
	if got.Outcome != "error" || got.Send != checkUnknown {
		t.Fatalf("result = %+v; want error", got)
	}
	if f.w.now.Before(time.Date(2026, 10, 29, 10, 6, 0, 0, time.UTC)) {
		t.Fatalf("gave up at %s; want it to retry until the deadline", f.w.now)
	}
}

func TestCycleAbsenceFromTheProjectionIsNotLeavingInbox(t *testing.T) {
	f := &fakeDevice{w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 95 * time.Second, absent: true}
	got := cycle(t, f)
	if got.Outcome != "remind_failed" || got.Remind != checkMissed {
		t.Fatalf("result = %+v; want remind_failed: the message was never seen outside INBOX", got)
	}
}

// The "Back in your Inbox" push goes out when the snooze job ends, so a job that ends after
// the message is back sets the lateness, and one that never ends is a reminder that never
// fired.
func TestCycleReminderLatenessIsTheLaterOfTheReturnAndTheJobsEnd(t *testing.T) {
	f := &fakeDevice{w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 40 * time.Second, snoozeJobLag: 60 * time.Second}
	got := cycle(t, f)
	if got.Outcome != "ok" || got.Remind != checkMeasured || got.RemindLate < 100*time.Second || got.RemindLate >= 105*time.Second {
		t.Fatalf("result = %+v; want the job's end (due+100 s)", got)
	}
	g := &fakeDevice{w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 95 * time.Second}
	if got := cycle(t, g); got.Outcome != "ok" || got.Remind != checkMeasured || got.RemindLate < 95*time.Second || got.RemindLate >= 100*time.Second {
		t.Fatalf("result = %+v; want the return (due+95 s)", got)
	}
	h := &fakeDevice{w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 95 * time.Second, snoozeJobStuck: true}
	if got := cycle(t, h); got.Outcome != "remind_failed" || got.Remind != checkMissed || got.Send != checkMeasured {
		t.Fatalf("result = %+v; want remind_failed: the job never ended, so no push", got)
	}
}
