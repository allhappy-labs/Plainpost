package ffi

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// A Direct account's snooze through the ABI (P6-d1g): ScheduleJob directSnooze hides the conversation (MailboxChanged),
// SnoozedMessages lists it, CancelJob ends it (JobDue cancel), a later one returns in a RunFor window (JobDue due,
// notify, recorded), and the switcher's port sees the writer's snoozes.
func TestDirectSnoozeThroughTheABI(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)}
	jobsNow = clock.Now
	t.Cleanup(func() { jobsNow = time.Now })

	w := newAccountWorld(t, nil)
	c := lookup(w.handle)
	if err := c.sync.store.ExecScript(context.Background(), `
        INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, mailbox_path, sent_at, rfc_message_id) VALUES
            ('m1', 'acc_snooze', 't1', 'ada@example.test', 'Plans', 'p', 'primary', 'INBOX', 100, '<a@x.test>'),
            ('m2', 'acc_snooze', 't1', 'bob@example.test', 'Re: Plans', 'p', 'primary', 'INBOX', 200, '<b@x.test>');
        INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES
            ('acc_snooze', 'INBOX', 1, 1, 'm1'), ('acc_snooze', 'INBOX', 1, 2, 'm2');`); err != nil {
		t.Fatal(err)
	}
	schedule := func(jobID string, in time.Duration) api.ScheduleJobResult {
		t.Helper()
		due := float64(clock.Now().Add(in).Unix())
		return *w.ok(w.call(fmt.Sprintf(`{"kind":"ScheduleJob","jobID":%q,"jobKind":"directSnooze","accountID":"acc_snooze","dueAt":%v,`+
			`"snooze":{"messageID":"m2","subject":"Plans","sender":"Ada","ownAddresses":["me@example.test"]}}`, jobID, due))).ScheduleJobResult
	}
	scheduled := schedule("snz-1", time.Hour)
	if !scheduled.Created || scheduled.Job.Snooze == nil || scheduled.Job.Snooze.MessageID != "m2" || scheduled.Job.Snooze.Mode == nil ||
		*scheduled.Job.Snooze.Mode != api.CoreReminderModeStandard || scheduled.Job.Snooze.OwnAddresses != nil {
		t.Fatalf("ScheduleJob = %+v", scheduled)
	}
	changed := w.events.waitFor(t, "MailboxChanged", func(e api.EventEnvelope) bool {
		return e.Event.MailboxChanged != nil && e.Event.MailboxChanged.AccountID == "acc_snooze"
	}).Event.MailboxChanged
	if changed.Mailbox == nil || *changed.Mailbox != "INBOX" || changed.Seq == 0 {
		t.Fatalf("MailboxChanged = %+v", changed)
	}
	snoozes := readOK(t, w.handle, `{"kind":"SnoozedMessages","accountID":"acc_snooze"}`).SnoozedMessagesResult.Snoozes
	if len(snoozes) != 1 || snoozes[0].JobID != "snz-1" || len(snoozes[0].MessageIDs) != 2 || snoozes[0].ConversationKey == nil ||
		*snoozes[0].ConversationKey != "t1" || snoozes[0].State != api.CoreJobStateScheduled {
		t.Fatalf("SnoozedMessages = %+v", snoozes)
	}
	if pending, err := c.switchSnoozes(nil).Pending(context.Background(), "acc_snooze"); err != nil || len(pending) != 1 || string(pending[0].Kind) != "directSnooze" {
		t.Fatalf("the switcher's port: %+v %v", pending, err)
	}

	if cancelled := w.ok(w.call(`{"kind":"CancelJob","jobID":"snz-1"}`)).CancelJobResult; !cancelled.Cancelled {
		t.Fatalf("CancelJob = %+v", cancelled)
	}
	due := w.events.waitFor(t, "JobDue cancel", func(e api.EventEnvelope) bool { return e.Event.JobDue != nil }).Event.JobDue
	if due.JobID != "snz-1" || due.End != api.CoreJobDueEndCancel || due.Notify || due.Recorded {
		t.Fatalf("JobDue = %+v", due)
	}

	// Snoozed again; the app suspends, and a window an hour later returns it.
	schedule("snz-2", time.Hour)
	Lifecycle(w.handle, LifecycleSuspending)
	clock.advance(time.Hour)
	w.ok(w.submit(`{"kind":"RunFor","deadlineMs":20000}`))
	due = w.events.waitFor(t, "JobDue due", func(e api.EventEnvelope) bool { return e.Event.JobDue != nil && e.Event.JobDue.JobID == "snz-2" }).Event.JobDue
	if due.End != api.CoreJobDueEndDue || !due.Notify || !due.Recorded || due.Subject != "Plans" || due.Sender != "Ada" ||
		due.DueAt != float64(clock.Now().Unix()) {
		t.Fatalf("JobDue = %+v", due)
	}
	if left := readOK(t, w.handle, `{"kind":"SnoozedMessages"}`).SnoozedMessagesResult.Snoozes; len(left) != 0 {
		t.Fatalf("still snoozed: %+v", left)
	}
}
