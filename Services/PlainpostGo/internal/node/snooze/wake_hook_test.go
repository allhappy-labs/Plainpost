package snooze

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// blockRule is a mail_rule.v1 record that junks and silences block@example.test (Block Sender).
const blockRule = `{"kind":"mail_rule.v1","id":"block","name":"Blocked: block@example.test","isEnabled":true,"scope":{"type":"allAccounts"},"conditions":[{"id":"c","field":"from","operator":"emailIs","value":"block@example.test"}],"actions":["moveToJunk","suppressNotification"],"labelIDs":[],"createdAt":"2026-10-16T12:00:00Z","updatedAt":"2026-10-16T12:00:00Z"}`

func activeSnoozes(state string) *fakeSnoozes {
	snoozes := newFakeSnoozes()
	snoozes.rows["sjob-1"] = postgres.Snooze{JobID: "sjob-1", LogicalMailbox: testLogical, ThreadID: "T", State: state,
		Refs: []postgres.SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}}}
	return snoozes
}

func wakeHook(snoozes *fakeSnoozes, jobs *fakeJobs) *WakeHook {
	return &WakeHook{Snoozes: snoozes, Jobs: jobs, Senders: &fakeSenders{own: []string{"me@example.test"}}, Now: func() time.Time { return testNow }}
}

// reply is a new Inbox message from someone else on the snoozed conversation.
func reply(id string) ingest.InboundMessage {
	return ingest.InboundMessage{AccountID: testAccount, MailboxID: testMailbox, MessageID: id, ThreadID: "T", From: "ada@example.test", InInbox: true}
}

func TestWakeHookWakesOnAReplyByThreadOrReference(t *testing.T) {
	byReference, byInReplyTo := reply("r2"), reply("r3")
	byReference.ThreadID, byReference.References = "own", []string{"<m1@x>"}
	byInReplyTo.ThreadID, byInReplyTo.InReplyTo = "own", []string{"<m1@x>"}
	for name, message := range map[string]ingest.InboundMessage{"thread": reply("r1"), "reference": byReference, "inReplyTo": byInReplyTo} {
		snoozes, jobs := activeSnoozes(postgres.SnoozeActive), &fakeJobs{}
		effects, err := wakeHook(snoozes, jobs).OnInbound(context.Background(), nil, []ingest.InboundMessage{message})
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs.dueNow) != 1 || jobs.dueNow[0] != "sjob-1" || !snoozes.rows["sjob-1"].EarlyWake {
			t.Fatalf("%s: dueNow=%v early=%t", name, jobs.dueNow, snoozes.rows["sjob-1"].EarlyWake)
		}
		if len(effects.SuppressNotification) != 0 {
			t.Fatalf("%s: the reply's own new-mail notification is the alert", name)
		}
	}
}

func TestWakeHookIgnoresReturnedSnoozesAndNonInboxMail(t *testing.T) {
	notInbox := reply("s1")
	notInbox.InInbox = false
	otherMailbox := reply("o1")
	otherMailbox.MailboxID = identity.EncodeLogicalMailboxID(identity.LogicalMailboxID([32]byte{2}))
	ownCopy := reply("m1-back") // the snooze's own message, back in the Inbox under a new ID
	ownCopy.RFCMessageID = "<m1@x>"
	for name, fixture := range map[string]struct {
		state   string
		message ingest.InboundMessage
	}{
		"its own return":         {postgres.SnoozeReturned, ingest.InboundMessage{AccountID: testAccount, MailboxID: testMailbox, MessageID: "m1", ThreadID: "T", InInbox: true}},
		"while returning":        {postgres.SnoozeReturning, reply("r1")},
		"not inbox":              {postgres.SnoozeActive, notInbox},
		"another account":        {postgres.SnoozeActive, otherMailbox},
		"one of its own":         {postgres.SnoozeActive, ownCopy},
		"its own message by ID":  {postgres.SnoozeActive, reply("m1")},
		"awaiting its folder":    {postgres.SnoozeAwaitingFolder, reply("r1")},
		"an unparseable mailbox": {postgres.SnoozeActive, ingest.InboundMessage{AccountID: testAccount, MailboxID: "?", MessageID: "r1", ThreadID: "T", InInbox: true}},
	} {
		snoozes, jobs := activeSnoozes(fixture.state), &fakeJobs{}
		if _, err := wakeHook(snoozes, jobs).OnInbound(context.Background(), nil, []ingest.InboundMessage{fixture.message}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(jobs.dueNow) != 0 || snoozes.rows["sjob-1"].EarlyWake {
			t.Fatalf("%s woke the snooze", name)
		}
	}
}

// The user's own message on the conversation (sent from another app, an alias, a copy to
// yourself) is not a reply.
func TestWakeHookIgnoresTheUsersOwnMessages(t *testing.T) {
	inSent := reply("own1")
	inSent.InSent = true
	fromAlias := reply("own2")
	fromAlias.From = " Me@Example.test "
	for name, message := range map[string]ingest.InboundMessage{"in Sent": inSent, "from an own address": fromAlias} {
		snoozes, jobs := activeSnoozes(postgres.SnoozeActive), &fakeJobs{}
		if _, err := wakeHook(snoozes, jobs).OnInbound(context.Background(), nil, []ingest.InboundMessage{message}); err != nil {
			t.Fatal(err)
		}
		if len(jobs.dueNow) != 0 {
			t.Fatalf("%s woke the snooze", name)
		}
	}
}

// A blocked sender's reply is junked by the rule: it never brings the conversation back.
func TestWakeHookIgnoresABlockedSendersReply(t *testing.T) {
	blocked := reply("b1")
	blocked.From = "block@example.test"
	snoozes, jobs := activeSnoozes(postgres.SnoozeActive), &fakeJobs{}
	hook := wakeHook(snoozes, jobs)
	hook.Senders = &fakeSenders{rules: [][]byte{[]byte(blockRule)}}
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{blocked}); err != nil {
		t.Fatal(err)
	}
	if len(jobs.dueNow) != 0 || snoozes.rows["sjob-1"].EarlyWake {
		t.Fatal("a blocked sender's reply woke the snooze")
	}
	// Someone else's reply on the same page still wakes it.
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{blocked, reply("r1")}); err != nil || len(jobs.dueNow) != 1 {
		t.Fatalf("err=%v dueNow=%v", err, jobs.dueNow)
	}
}

// Fails closed: when the rules or own addresses can't be read, nothing wakes (the hook's
// savepoint rolls back; the snooze returns at its time).
func TestWakeHookWakesNothingWhenItCantTellWhoSentTheReply(t *testing.T) {
	snoozes, jobs := activeSnoozes(postgres.SnoozeActive), &fakeJobs{}
	hook := wakeHook(snoozes, jobs)
	hook.Senders = &fakeSenders{err: errors.New("connection reset")}
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{reply("r1")}); err == nil || len(jobs.dueNow) != 0 {
		t.Fatalf("err=%v dueNow=%v", err, jobs.dueNow)
	}
	hook.Senders = nil
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{reply("r1")}); err == nil || len(jobs.dueNow) != 0 {
		t.Fatalf("unconfigured: err=%v dueNow=%v", err, jobs.dueNow)
	}
}

// Ingest hooks run once per new membership (Gmail: Inbox, All Mail, labels), so one reply can
// arrive several times, and several replies can share a page: the snooze wakes once.
func TestWakeHookIsIdempotentPerMessageAndPerSnooze(t *testing.T) {
	snoozes, jobs := activeSnoozes(postgres.SnoozeActive), &fakeJobs{}
	hook := wakeHook(snoozes, jobs)
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{reply("r1"), reply("r1"), reply("r2")}); err != nil {
		t.Fatal(err)
	}
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{reply("r1")}); err != nil {
		t.Fatal(err)
	}
	if len(jobs.dueNow) != 1 {
		t.Fatalf("dueNow = %v", jobs.dueNow)
	}
	// Nothing at all is read for a page with no snoozed conversation.
	quiet := &fakeSenders{}
	hook = &WakeHook{Snoozes: newFakeSnoozes(), Jobs: &fakeJobs{}, Senders: quiet, Now: func() time.Time { return testNow }}
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{reply("r9")}); err != nil || quiet.reads != 0 {
		t.Fatalf("err=%v reads=%d", err, quiet.reads)
	}
}

// Regardless: the reply shows in the Inbox as normal mail, and the snoozed messages return at
// their time. Nothing about the snooze or its job moves.
func TestWakeHookSkipsRegardlessSnooze(t *testing.T) {
	snoozes := activeSnoozes(postgres.SnoozeActive)
	row := snoozes.rows["sjob-1"]
	row.Mode = postgres.SnoozeModeRegardless
	snoozes.rows["sjob-1"] = row
	jobs := &fakeJobs{}
	if _, err := wakeHook(snoozes, jobs).OnInbound(context.Background(), nil, []ingest.InboundMessage{reply("r1")}); err != nil {
		t.Fatal(err)
	}
	got := snoozes.rows["sjob-1"]
	if got.EarlyWake || got.WakeReason != "" || got.State != postgres.SnoozeActive {
		t.Fatalf("snooze = %+v", got)
	}
	if len(jobs.dueNow) != 0 {
		t.Fatalf("job made due: %v", jobs.dueNow)
	}
}

func TestWakeHookWakesIfNoReplySnooze(t *testing.T) {
	snoozes := activeSnoozes(postgres.SnoozeActive)
	row := snoozes.rows["sjob-1"]
	row.Mode = postgres.SnoozeModeIfNoReply
	snoozes.rows["sjob-1"] = row
	jobs := &fakeJobs{}
	if _, err := wakeHook(snoozes, jobs).OnInbound(context.Background(), nil, []ingest.InboundMessage{reply("r1")}); err != nil {
		t.Fatal(err)
	}
	got := snoozes.rows["sjob-1"]
	if !got.EarlyWake || got.WakeReason != postgres.SnoozeWakeReply {
		t.Fatalf("snooze = %+v", got)
	}
	if len(jobs.dueNow) != 1 {
		t.Fatalf("job made due: %v", jobs.dueNow)
	}
}
