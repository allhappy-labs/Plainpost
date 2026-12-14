package scheduledmail

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

func newFollowUpHandler() (*FollowUpHandler, *fakeFollowUps, *fakeEvents, *fakeJobs) {
	followUps, events, jobs := newFakeFollowUps(), &fakeEvents{}, newFakeJobs()
	return &FollowUpHandler{
		Drafts:    &fakeDrafts{drafts: map[mail.DraftID]mail.Draft{"drf_a": appendedDraft("drf_a")}},
		FollowUps: followUps, Holds: &fakeHolds{holder: map[mail.DraftID]string{}}, Jobs: jobs, Tx: inlineTx{}, Events: events,
		Now: func() time.Time { return testNow },
	}, followUps, events, jobs
}

func followUpJob(jobID string, sent, alerts bool) scheduler.Job {
	return job(jobID, scheduler.KindFollowUp, map[string]any{
		"follow_up_id": "f1", "draft_id": "drf_a", "alerts": alerts, "sent": sent,
		"to": []string{"Ada <ada@example.test>"}, "subject": "Plans",
	}, testNow.Add(time.Hour))
}

func TestFollowUpHandlerOnScheduledCreatesThePendingRowFromTheDraft(t *testing.T) {
	handler, followUps, _, _ := newFollowUpHandler()
	if err := handler.OnScheduled(context.Background(), nil, followUpJob("fjob-1", true, true)); err != nil {
		t.Fatal(err)
	}
	row := followUps.rows["f1"]
	if row.State != postgres.FollowUpPending || row.RFCMessageID != "<drf_a@plainpost.local>" || row.Recipient != "Ada" ||
		row.FromAddress != "me@example.test" || row.SentAt == nil || !row.Alerts || row.JobID != "fjob-1" || row.LogicalMailbox != testLogical {
		t.Fatalf("row = %#v", row)
	}
	handler, followUps, _, _ = newFollowUpHandler()
	if err := handler.OnScheduled(context.Background(), nil, followUpJob("fjob-1", false, true)); err != nil || followUps.rows["f1"].SentAt != nil {
		t.Fatalf("scheduled with a scheduled send: err=%v sentAt=%v", err, followUps.rows["f1"].SentAt)
	}
	past := followUpJob("fjob-2", true, true)
	past.DueAt = testNow
	if err := handler.OnScheduled(context.Background(), nil, past); err == nil {
		t.Fatal("a past reminder was accepted")
	}
}

func TestFollowUpHandlerOnScheduledRefusesWhatItCannotHonor(t *testing.T) {
	handler, followUps, _, _ := newFollowUpHandler()
	elsewhere := followUpJob("fjob-1", true, true)
	elsewhere.MailboxID = identityEncode([32]byte{9})
	missing := job("fjob-2", scheduler.KindFollowUp, map[string]any{"follow_up_id": "f2", "draft_id": "drf_gone", "sent": true}, testNow.Add(time.Hour))
	due := job("fjob-3", scheduler.KindFollowUp, map[string]any{"follow_up_id": "f3", "draft_id": "drf_a", "sent": true, "due": true}, testNow.Add(time.Hour))
	unreadable := followUpJob("fjob-4", true, true)
	unreadable.Payload = []byte(`{"draft_id":"drf_a"}`)
	for name, j := range map[string]scheduler.Job{"another mailbox's draft": elsewhere, "a missing draft": missing, "a due payload": due, "no follow_up_id": unreadable} {
		if err := handler.OnScheduled(context.Background(), nil, j); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	if len(followUps.rows) != 0 {
		t.Fatalf("rows = %#v", followUps.rows)
	}
}

func TestFollowUpHandlerRunMarksDueParksTheMailboxJobAndPushesWithAlertMe(t *testing.T) {
	for _, alerts := range []bool{true, false} {
		handler, followUps, events, jobs := newFollowUpHandler()
		j := followUpJob("fjob-1", true, alerts)
		_ = handler.OnScheduled(context.Background(), nil, j)
		if err := handler.Run(context.Background(), j, scheduler.Outcome{}); err != nil {
			t.Fatalf("Run() = %v", err)
		}
		row := followUps.rows["f1"]
		parked := parkedJobID("f1", j.DueAt)
		if row.State != postgres.FollowUpDue || row.JobID != parked {
			t.Fatalf("row = %#v", row)
		}
		var payload map[string]any
		_ = json.Unmarshal(jobs.parked[parked].payload, &payload)
		if jobs.parked[parked].source != "fjob-1" || payload["due"] != true || payload["follow_up_id"] != "f1" {
			t.Fatalf("parked = %#v", jobs.parked)
		}
		if alerts != (len(events.events) == 1) {
			t.Fatalf("alerts=%t events=%#v", alerts, events.events)
		}
		if alerts && (events.events[0].Kind != protocolnotification.KindFollowUpDue || events.events[0].Preview != "No reply from Ada yet" || events.events[0].Subject != "Plans") {
			t.Fatalf("push = %#v", events.events[0])
		}
		// The same job run again (a lease that expired after the commit) changes nothing.
		if err := handler.Run(context.Background(), j, scheduler.Outcome{}); err != nil || len(jobs.parked) != 1 || len(events.events) > 1 || followUps.rows["f1"].JobID != parked {
			t.Fatalf("rerun: err=%v parked=%v events=%v", err, jobs.parked, events.events)
		}
	}
}

func TestFollowUpHandlerRunEndsQuietlyWhenNeverSentAnsweredOrSuperseded(t *testing.T) {
	handler, followUps, events, jobs := newFollowUpHandler()
	j := followUpJob("fjob-1", false, true)
	_ = handler.OnScheduled(context.Background(), nil, j)
	if err := handler.Run(context.Background(), j, scheduler.Outcome{}); err != nil || followUps.rows["f1"].State != postgres.FollowUpDismissed || len(jobs.parked) != 0 {
		t.Fatalf("never sent: err=%v state=%s parked=%v", err, followUps.rows["f1"].State, jobs.parked)
	}
	handler, followUps, events, jobs = newFollowUpHandler()
	j = followUpJob("fjob-1", true, true)
	_ = handler.OnScheduled(context.Background(), nil, j)
	row := followUps.rows["f1"]
	row.State = postgres.FollowUpSatisfied
	followUps.rows["f1"] = row
	if err := handler.Run(context.Background(), j, scheduler.Outcome{}); err != nil || len(events.events) != 0 || len(jobs.parked) != 0 {
		t.Fatalf("answered: err=%v events=%v", err, events.events)
	}
	if err := handler.Run(context.Background(), followUpJob("fjob-old", true, true), scheduler.Outcome{}); err != nil || len(jobs.parked) != 0 {
		t.Fatalf("superseded: %v", err)
	}
}

// The Node down past both the send time and the reminder time: the send retries (its lane
// isn't ready yet) when the reminder first runs. The reminder must wait for it, not end, and
// the wait spends none of its attempts (NS-7): a send held for longer than the reminder's
// attempts last used to end the reminder as failed, dismissed with nothing said.
func TestFollowUpHandlerWaitsForAScheduledSendThatStillHoldsTheDraft(t *testing.T) {
	handler, followUps, events, jobs := newFollowUpHandler()
	holds := &fakeHolds{holder: map[mail.DraftID]string{"drf_a": "job-send"}}
	handler.Holds = holds
	j := followUpJob("fjob-1", false, true)
	if err := handler.OnScheduled(context.Background(), nil, j); err != nil {
		t.Fatal(err)
	}
	// However often it looks while the send holds the draft, it is deferred, never retried.
	for range 2 * scheduler.MaxAttempts {
		err := handler.Run(context.Background(), j, scheduler.Outcome{})
		var deferred *scheduler.DeferredError
		if !errors.As(err, &deferred) || deferred.After != followUpSendPoll || isRetryable(err) || followUps.rows["f1"].State != postgres.FollowUpPending {
			t.Fatalf("while held: err=%v state=%s", err, followUps.rows["f1"].State)
		}
	}
	// The send goes out and starts the clock; its job ends, so the draft is no longer held.
	if err := followUps.MarkFollowUpsSent(context.Background(), testAccountID(), testLogical, "drf_a", testNow); err != nil {
		t.Fatal(err)
	}
	delete(holds.holder, "drf_a")
	if err := handler.Run(context.Background(), j, scheduler.Outcome{}); err != nil || followUps.rows["f1"].State != postgres.FollowUpDue || len(jobs.parked) != 1 || len(events.events) != 1 {
		t.Fatalf("after the send: err=%v state=%s parked=%v events=%v", err, followUps.rows["f1"].State, jobs.parked, events.events)
	}
}

func TestFollowUpHandlerDismissAndRemindAgainActOnTheParkedJob(t *testing.T) {
	handler, followUps, _, _ := newFollowUpHandler()
	j := followUpJob("fjob-1", true, true)
	_ = handler.OnScheduled(context.Background(), nil, j)
	_ = handler.Run(context.Background(), j, scheduler.Outcome{})
	parked := followUps.rows["f1"].JobID

	remind := job(parked, scheduler.KindFollowUp, map[string]any{"follow_up_id": "f1", "draft_id": "drf_a", "alerts": false, "sent": true, "due": false}, testNow.Add(48*time.Hour))
	if err := handler.OnUpdated(context.Background(), nil, remind); err != nil {
		t.Fatal(err)
	}
	if row := followUps.rows["f1"]; row.State != postgres.FollowUpPending || row.JobID != parked || row.Alerts || !row.DueAt.Equal(remind.DueAt) {
		t.Fatalf("remind again = %#v", row)
	}
	if err := handler.OnCancelled(context.Background(), nil, remind); err != nil || followUps.rows["f1"].State != postgres.FollowUpDismissed {
		t.Fatalf("dismiss: err=%v state=%s", err, followUps.rows["f1"].State)
	}
	if err := handler.OnUpdated(context.Background(), nil, remind); err == nil || followUps.rows["f1"].State != postgres.FollowUpDismissed {
		t.Fatalf("remind again after dismiss: err=%v state=%s", err, followUps.rows["f1"].State)
	}
}

// Only the job standing for a follow-up can change it: an older job a later schedule
// replaced, or one naming another follow-up, leaves it alone.
func TestFollowUpHandlerOnlyTheStandingJobChangesTheFollowUp(t *testing.T) {
	handler, followUps, _, _ := newFollowUpHandler()
	_ = handler.OnScheduled(context.Background(), nil, followUpJob("fjob-1", true, true))
	_ = handler.OnScheduled(context.Background(), nil, followUpJob("fjob-2", true, true)) // re-armed under a new job
	stale := followUpJob("fjob-1", true, false)
	stale.DueAt = testNow.Add(3 * time.Hour)
	if err := handler.OnUpdated(context.Background(), nil, stale); err == nil {
		t.Fatal("the replaced job changed the follow-up")
	}
	if err := handler.OnCancelled(context.Background(), nil, stale); err != nil {
		t.Fatal(err)
	}
	if row := followUps.rows["f1"]; row.State != postgres.FollowUpPending || row.JobID != "fjob-2" || !row.Alerts {
		t.Fatalf("row = %#v", row)
	}
}

// A reminder for a message already sent starts its clock when the message went out: the
// draft's deletion by the send, or an earlier Sent copy, not when the reminder reached the
// Node. An already-ingested Sent copy's thread is attached at once.
func TestFollowUpHandlerOnScheduledStartsTheClockWhenTheMessageWentOut(t *testing.T) {
	handler, followUps, _, _ := newFollowUpHandler()
	sentDraft := appendedDraft("drf_a")
	wentOut := testNow.Add(-10 * time.Minute)
	sentDraft.SyncState, sentDraft.DeletedAt = mail.DraftDeletePending, &wentOut
	handler.Drafts = &fakeDrafts{drafts: map[mail.DraftID]mail.Draft{"drf_a": sentDraft}}
	if err := handler.OnScheduled(context.Background(), nil, followUpJob("fjob-1", true, true)); err != nil {
		t.Fatal(err)
	}
	if row := followUps.rows["f1"]; row.SentAt == nil || !row.SentAt.Equal(wentOut) {
		t.Fatalf("sent_at = %v, want the send's %v", row.SentAt, wentOut)
	}

	handler, followUps, _, _ = newFollowUpHandler()
	copyAt := testNow.Add(-20 * time.Minute)
	followUps.sentCopies = map[string]postgres.SentCopy{"<drf_a@plainpost.local>": {ThreadID: "thr-1", MessageID: "msg-sent", ReceivedAt: copyAt}}
	if err := handler.OnScheduled(context.Background(), nil, followUpJob("fjob-1", true, true)); err != nil {
		t.Fatal(err)
	}
	if row := followUps.rows["f1"]; row.SentAt == nil || !row.SentAt.Equal(copyAt) || row.ThreadID != "thr-1" || row.SentMessageID != "msg-sent" {
		t.Fatalf("with its Sent copy ingested = %#v", row)
	}
}

// A reminder waiting for a scheduled send must come due after it; Remind Again likewise.
func TestFollowUpHandlerRefusesAReminderDueBeforeItsHeldSend(t *testing.T) {
	handler, followUps, _, _ := newFollowUpHandler()
	reminder := followUpJob("fjob-1", false, true) // due testNow+1h
	for _, sendDue := range []time.Time{reminder.DueAt, reminder.DueAt.Add(time.Minute)} {
		handler.Holds = &fakeHolds{holder: map[mail.DraftID]string{"drf_a": "job-send"}, due: map[mail.DraftID]time.Time{"drf_a": sendDue}}
		if err := handler.OnScheduled(context.Background(), nil, reminder); err == nil || err.Error() != "Pick a reminder time after the send time." {
			t.Fatalf("send due %v: err = %v", sendDue, err)
		}
	}
	handler.Holds = &fakeHolds{holder: map[mail.DraftID]string{"drf_a": "job-send"}, due: map[mail.DraftID]time.Time{"drf_a": reminder.DueAt.Add(-time.Minute)}}
	if err := handler.OnScheduled(context.Background(), nil, reminder); err != nil || followUps.rows["f1"].State != postgres.FollowUpPending {
		t.Fatalf("a reminder after its send: err=%v", err)
	}
	earlier := reminder
	earlier.DueAt = reminder.DueAt.Add(-2 * time.Minute)
	if err := handler.OnUpdated(context.Background(), nil, earlier); err == nil || err.Error() != "Pick a reminder time after the send time." {
		t.Fatalf("moved before its send: err = %v", err)
	}
	if !followUps.rows["f1"].DueAt.Equal(reminder.DueAt) {
		t.Fatalf("due = %v", followUps.rows["f1"].DueAt)
	}
}

// A reminder whose job fails ends quietly; nothing stays open without a job.
func TestFollowUpHandlerOnFailedDismissesTheFollowUp(t *testing.T) {
	handler, followUps, events, _ := newFollowUpHandler()
	j := followUpJob("fjob-1", false, true)
	_ = handler.OnScheduled(context.Background(), nil, j)
	if err := handler.OnFailed(context.Background(), nil, followUpJob("fjob-old", false, true), "x"); err != nil || followUps.rows["f1"].State != postgres.FollowUpPending {
		t.Fatalf("another job's failure: err=%v state=%s", err, followUps.rows["f1"].State)
	}
	if err := handler.OnFailed(context.Background(), nil, j, "lease expired after the last attempt"); err != nil || followUps.rows["f1"].State != postgres.FollowUpDismissed || len(events.events) != 0 {
		t.Fatalf("err=%v state=%s events=%v", err, followUps.rows["f1"].State, events.events)
	}
}

// A reply the hook never recorded but the projection holds: due time satisfies, no push.
func TestFollowUpHandlerRunFindsAReplyAlreadyIngested(t *testing.T) {
	handler, followUps, events, jobs := newFollowUpHandler()
	j := followUpJob("fjob-1", true, true)
	_ = handler.OnScheduled(context.Background(), nil, j)
	followUps.answered = map[string]bool{"f1": true}
	if err := handler.Run(context.Background(), j, scheduler.Outcome{}); err != nil || followUps.rows["f1"].State != postgres.FollowUpSatisfied || len(events.events) != 0 || len(jobs.parked) != 0 {
		t.Fatalf("err=%v state=%s events=%v parked=%v", err, followUps.rows["f1"].State, events.events, jobs.parked)
	}
}
