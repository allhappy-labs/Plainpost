package snooze

import (
	"context"
	"errors"
	"testing"
	"time"

	policy "github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var testNodeDevice, _ = identity.ParseDeviceID("20000000-0000-4000-8000-000000000999")

func withRecords(f *returnFixture) *fakeRecords {
	records := &fakeRecords{}
	f.handler.Records = records
	f.handler.NodeDevice = func(context.Context, identity.AccountID) identity.DeviceID { return testNodeDevice }
	return records
}

// runToReturned takes a snoozed fixture through unread and the moves back to the final run.
func runToReturned(t *testing.T, f *returnFixture, job scheduler.Job) {
	t.Helper()
	if err := f.run(t, job); !isWait(err, errUnreadRunning) {
		t.Fatalf("1a: %v", err)
	}
	f.status.finish("snooze", "sjob-1:unread", "done")
	if err := f.run(t, job); !isWait(err, errReturnMovesRunning) {
		t.Fatalf("1b: %v", err)
	}
	f.status.finish("snooze", "sjob-1:out", "done")
	if err := f.run(t, job); err != nil {
		t.Fatalf("finish: %v", err)
	}
}

// Canonical JSON (sorted keys, whole-second UTC), and Message-IDs as the mirror stores them.
func TestTimedReturnWritesTheRecordByteExact(t *testing.T) {
	f := snoozed(t)
	records := withRecords(f)
	runToReturned(t, f, defaultSnoozeJob())
	want := `{"jobID":"sjob-1","kind":"reminder_return.v1","mailboxID":"` + testMailbox + `","returnedAt":"` +
		testNow.UTC().Truncate(time.Second).Format(time.RFC3339) + `","rfcMessageIDs":["<m1@x>","<m2@x>"],"sender":"Ada","subject":"Plans","threadID":"T"}`
	if got := string(records.payloads["sjob-1"]); got != want {
		t.Fatalf("record\n got %s\nwant %s", got, want)
	}
	if records.device != testNodeDevice {
		t.Fatalf("device = %v", records.device)
	}
}

// A deferred return writes nothing until it really returned; a rerun after it writes nothing again.
func TestDeferredReturnWritesNoRecordUntilItReturns(t *testing.T) {
	f := snoozed(t)
	records := withRecords(f)
	job := defaultSnoozeJob()
	if err := f.run(t, job); !isWait(err, errUnreadRunning) || len(records.payloads) != 0 {
		t.Fatalf("1a: %v %v", err, records.payloads)
	}
	f.status.finish("snooze", "sjob-1:unread", "done")
	if err := f.run(t, job); !isWait(err, errReturnMovesRunning) || len(records.payloads) != 0 {
		t.Fatalf("1b: %v %v", err, records.payloads)
	}
	if err := f.run(t, job); !isWait(err, errReturnMovesRunning) || len(records.payloads) != 0 {
		t.Fatalf("moves back running: %v %v", err, records.payloads)
	}
	f.status.finish("snooze", "sjob-1:out", "done")
	if err := f.run(t, job); err != nil || len(records.payloads) != 1 {
		t.Fatalf("finish: %v %v", err, records.payloads)
	}
	delete(records.payloads, "sjob-1")
	if err := f.run(t, job); err != nil || len(records.payloads) != 0 {
		t.Fatalf("rerun: %v %v", err, records.payloads)
	}
}

func TestManualReturnWritesNoRecord(t *testing.T) {
	f := snoozed(t)
	records := withRecords(f)
	runToReturned(t, f, manualSnoozeJob())
	if len(records.payloads) != 0 {
		t.Fatalf("records = %v", records.payloads)
	}
}

func TestReplyWakeWritesNoRecord(t *testing.T) {
	f := snoozed(t)
	records := withRecords(f)
	if err := f.snoozes.MarkReplyWake(context.Background(), nil, identity.AccountID{}, "sjob-1"); err != nil {
		t.Fatal(err)
	}
	runToReturned(t, f, defaultSnoozeJob())
	if len(records.payloads) != 0 || len(f.events.events) != 0 {
		t.Fatalf("records = %v, events = %v", records.payloads, f.events.events)
	}
}

// The Node has no alert to hold back here: a blocked sender's conversation really came back, so
// it is recorded like any other, without a push, and the device suppresses its own alert.
func TestBlockedSenderReturnWritesTheRecordWithoutAPush(t *testing.T) {
	f := snoozed(t)
	records := withRecords(f)
	f.silencer.silenced = map[string]bool{"m2-moved": true}
	runToReturned(t, f, defaultSnoozeJob())
	if len(records.payloads) != 1 || len(f.events.events) != 0 {
		t.Fatalf("records = %v, events = %v", records.payloads, f.events.events)
	}
}

// A return with a failed move back ends with the job failing and the rescue.
func TestFailedMoveBackWritesNoRecord(t *testing.T) {
	f := snoozed(t)
	records := withRecords(f)
	job := defaultSnoozeJob()
	_ = f.run(t, job)
	f.status.finish("snooze", "sjob-1:unread", "done")
	_ = f.run(t, job)
	f.status.finish("snooze", "sjob-1:out", "failed")
	if err := f.run(t, job); err == nil || err.Error() != partialReturnReason {
		t.Fatalf("finish: %v", err)
	}
	if len(records.payloads) != 0 {
		t.Fatalf("records = %v", records.payloads)
	}
}

// A device can't match a record with no Message-ID, and decoding refuses one.
func TestReturnWithoutMessageIDsWritesNoRecord(t *testing.T) {
	f := snoozed(t)
	records := withRecords(f)
	row := f.snoozes.rows["sjob-1"]
	row.Refs = []postgres.SnoozeRef{{MessageID: "m1"}}
	f.snoozes.rows["sjob-1"] = row
	runToReturned(t, f, defaultSnoozeJob())
	if len(records.payloads) != 0 || f.state() != postgres.SnoozeReturned {
		t.Fatalf("records = %v state = %s", records.payloads, f.state())
	}
}

// With this Node's identity unavailable the mail still comes back.
func TestUnknownNodeDeviceStillReturns(t *testing.T) {
	f := snoozed(t)
	records := withRecords(f)
	f.handler.NodeDevice = func(context.Context, identity.AccountID) identity.DeviceID { return identity.DeviceID{} }
	runToReturned(t, f, defaultSnoozeJob())
	if len(records.payloads) != 0 || f.state() != postgres.SnoozeReturned || len(f.events.events) != 1 {
		t.Fatalf("records = %v state = %s events = %d", records.payloads, f.state(), len(f.events.events))
	}
}

// The tag must not hold the mail back: a record that can't be sealed or written is logged, and
// the return finishes with its push.
func TestFailedRecordWriteStillReturns(t *testing.T) {
	f := snoozed(t)
	records := withRecords(f)
	records.err = errors.New("sealing failed")
	runToReturned(t, f, defaultSnoozeJob())
	if f.state() != postgres.SnoozeReturned || len(f.events.events) != 1 {
		t.Fatalf("state = %s events = %d", f.state(), len(f.events.events))
	}
}

// The core's return record (core/policy/snooze) is a user record of this Node: its kind and
// size cap are userrecord's.
func TestReturnRecordKindAndCapAreTheUserRecords(t *testing.T) {
	if policy.ReminderReturnKind != userrecord.KindReminderReturn || policy.MaxReminderReturnBytes != userrecord.MaxPayloadBytes {
		t.Fatalf("core record %q (%d bytes), userrecord %q (%d bytes)", policy.ReminderReturnKind, policy.MaxReminderReturnBytes,
			userrecord.KindReminderReturn, userrecord.MaxPayloadBytes)
	}
}
