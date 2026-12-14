package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Mail a snooze brings back is a new Inbox upsert, but never a new-mail push: the return has
// its own push (or none, for Undo, Unsnooze or an early wake). A fresh message coming back a
// minute after it arrived is not eligible; the reply that woke the snooze, on the same thread,
// is. Gmail keeps the Node ID, so a message without a Message-ID is matched by it.
func TestLiveMailASnoozeBringsBackNeverPushesAsNewMail(t *testing.T) {
	for _, state := range []string{SnoozeReturning, SnoozeReturned, SnoozeCancelled, SnoozeFailed} {
		t.Run(state, func(t *testing.T) {
			repository, _ := liveRepository(t)
			ctx := context.Background()
			logical := seedRuleMailbox(t, repository, true)
			if err := repository.Transact(ctx, func(tx pgx.Tx) error {
				return repository.InsertSnooze(ctx, tx, Snooze{AccountID: liveAccount, JobID: "sjob-1", LogicalMailbox: logical, ThreadID: "thread-back",
					FolderPath: "Plainpost/Snoozed", WakeAt: time.Now(), State: state, Refs: []SnoozeRef{
						{MessageID: "message-snoozed", RFCMessageID: "<back@example.test>"}, // generic IMAP: back under a new ID
						{MessageID: "message-gmail"},                                        // no Message-ID: back under the same ID
					}})
			}); err != nil {
				t.Fatal(err)
			}
			back := testDelta(logical, 1, "message-back", "thread-back", "raw-2", "second", 1)
			back.ObservedUIDValidity = 7
			back.Messages[0].RFCMessageID = "<back@example.test>"
			back.Messages[0].ReceivedAt = time.Now().UTC().Add(-time.Minute)
			assertNoPush(t, repository, committedChange(t, repository, back, "message-back"))

			same := testDelta(logical, 1, "message-gmail", "thread-back", "raw-3", "third", 2)
			same.Messages[0].ReceivedAt = time.Now().UTC().Add(-time.Minute)
			assertNoPush(t, repository, committedChange(t, repository, same, "message-gmail"))

			reply := testDelta(logical, 1, "message-reply", "thread-back", "raw-4", "fourth", 3)
			reply.Messages[0].RFCMessageID = "<reply@example.test>"
			reply.Messages[0].InReplyTo = []string{"<back@example.test>"}
			change := committedChange(t, repository, reply, "message-reply")
			if _, eligible, err := repository.NotificationContentEvidence(ctx, liveAccount, change); err != nil || !eligible {
				t.Fatalf("the waking reply: eligible=%v err=%v; want eligible", eligible, err)
			}
		})
	}
}

// A snooze that ended more than a day ago, or one still active, says nothing about new mail.
func TestLiveAnOldOrLiveSnoozeDoesNotSilenceNewMail(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, true)
	for _, snooze := range []struct{ job, state, thread string }{{"sjob-old", SnoozeReturned, "thread-old"}, {"sjob-live", SnoozeActive, "thread-live"}} {
		if err := repository.Transact(ctx, func(tx pgx.Tx) error {
			return repository.InsertSnooze(ctx, tx, Snooze{AccountID: liveAccount, JobID: snooze.job, LogicalMailbox: logical, ThreadID: snooze.thread,
				FolderPath: "Plainpost/Snoozed", WakeAt: time.Now(), State: snooze.state, Refs: []SnoozeRef{{MessageID: "m-" + snooze.job, RFCMessageID: "<same@example.test>"}}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repository.pool.Exec(ctx, `UPDATE node_snoozes SET updated_at=clock_timestamp() - interval '25 hours' WHERE account_id=$1 AND job_id='sjob-old'`, liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	fresh := testDelta(logical, 1, "message-fresh", "thread-fresh", "raw-2", "second", 1)
	fresh.ObservedUIDValidity = 7
	fresh.Messages[0].RFCMessageID = "<same@example.test>"
	change := committedChange(t, repository, fresh, "message-fresh")
	if _, eligible, err := repository.NotificationContentEvidence(ctx, liveAccount, change); err != nil || !eligible {
		t.Fatalf("eligible=%v err=%v; want eligible", eligible, err)
	}
}
