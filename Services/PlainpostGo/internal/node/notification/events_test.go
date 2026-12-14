package notification

import (
	"context"
	"strings"
	"testing"
	"time"

	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

func TestPublishEventSealsA3ContentUnderTheEventKey(t *testing.T) {
	harness := newProducerTestHarness(t)
	event := StoredEvent{Account: harness.account, EventID: "follow-up:f1:due", Sequence: 1, Kind: protocolnotification.KindFollowUpDue, LogicalMailbox: harness.mailbox, ThreadID: "t1", MessageID: "m1", Sender: "No reply from Ada yet", Subject: "Lunch?", CreatedAt: harness.now, Badge: 2}
	if delivered, err := harness.producer.PublishEvent(context.Background(), event); err != nil || !delivered {
		t.Fatal(delivered, err)
	}
	key := EventPublicationKey(harness.account, 1)
	if key.Revision != EventPublicationKeyBase+1 || !harness.prepared(key) {
		t.Fatalf("event was not prepared under %v", key)
	}
	opened := harness.openFirstSubmission(t)
	if opened.Content.Kind != protocolnotification.KindFollowUpDue || opened.Content.Sender != "No reply from Ada yet" || opened.Content.Badge != 2 {
		t.Fatalf("content = %#v", opened.Content)
	}
}

func TestPublishEventAppliesTheGenericPolicy(t *testing.T) {
	harness := newProducerTestHarness(t)
	harness.producer.policy = staticPolicy{value: MailboxPolicy{Mode: PolicyGeneric, Version: 3}}
	event := StoredEvent{Account: harness.account, EventID: "e", Sequence: 1, Kind: protocolnotification.KindScheduledSendFailed, LogicalMailbox: harness.mailbox, ThreadID: "t", MessageID: "m", Sender: "Couldn't send to Ada", Subject: "Lunch?", Preview: "private", CreatedAt: harness.now}
	if delivered, err := harness.producer.PublishEvent(context.Background(), event); err != nil || !delivered {
		t.Fatal(delivered, err)
	}
	content := harness.openFirstSubmission(t).Content
	if content.Kind != protocolnotification.KindScheduledSendFailed || content.Sender != "Plainpost" || content.Subject != protocolnotification.KindScheduledSendFailed.GenericText() || content.Preview != "" {
		t.Fatalf("content = %#v", content)
	}
}

func TestPublishEventOlderThanTheLifetimeIsDroppedNotSent(t *testing.T) {
	harness := newProducerTestHarness(t)
	event := StoredEvent{Account: harness.account, EventID: "e", Sequence: 2, Kind: protocolnotification.KindSnoozeReturned, LogicalMailbox: harness.mailbox, ThreadID: "t", MessageID: "m", Sender: "Back from snooze", Subject: "S", CreatedAt: harness.now.Add(-20 * time.Minute)}
	if delivered, err := harness.producer.PublishEvent(context.Background(), event); err != nil || delivered {
		t.Fatal(delivered, err)
	}
	if len(harness.relay.submissions) != 0 {
		t.Fatal("a stale event was sent")
	}
}

func TestPublishEventRefusesNewMailKind(t *testing.T) {
	harness := newProducerTestHarness(t)
	if _, err := harness.producer.PublishEvent(context.Background(), StoredEvent{Account: harness.account, Sequence: 1, Kind: protocolnotification.KindNewMail, LogicalMailbox: harness.mailbox}); err == nil {
		t.Fatal("new mail is published from projections, never as an event")
	}
}

func TestPublishEventReportsNothingDeliveredWhenThePolicyIsOffOrTheRelayRefuses(t *testing.T) {
	event := func(harness *producerTestHarness) StoredEvent {
		return StoredEvent{Account: harness.account, EventID: "e", Sequence: 1, Kind: protocolnotification.KindFollowUpDue, LogicalMailbox: harness.mailbox, ThreadID: "t", MessageID: "m", Sender: "No reply", Subject: "S", CreatedAt: harness.now}
	}
	off := newProducerTestHarness(t)
	off.producer.policy = staticPolicy{value: MailboxPolicy{Mode: PolicyOff, Version: 1}}
	if delivered, err := off.producer.PublishEvent(context.Background(), event(off)); err != nil || delivered || len(off.relay.submissions) != 0 {
		t.Fatalf("policy off: delivered=%v err=%v", delivered, err)
	}
	rejected := newProducerTestHarness(t)
	rejected.relay.outcomes = []Outcome{OutcomeRejected}
	if delivered, err := rejected.producer.PublishEvent(context.Background(), event(rejected)); err != nil || delivered || len(rejected.relay.submissions) != 1 {
		t.Fatalf("rejected: delivered=%v err=%v", delivered, err)
	}
	idempotent := newProducerTestHarness(t)
	idempotent.relay.outcomes = []Outcome{OutcomeIdempotent}
	if delivered, err := idempotent.producer.PublishEvent(context.Background(), event(idempotent)); err != nil || !delivered {
		t.Fatalf("idempotent: delivered=%v err=%v", delivered, err)
	}
}

// A service notice is the owner's warning: an account's "off" for mail doesn't silence it.
func TestAServiceNoticeReachesThePhoneWhenThePolicyIsOff(t *testing.T) {
	harness := newProducerTestHarness(t)
	harness.producer.policy = staticPolicy{value: MailboxPolicy{Mode: PolicyOff, Version: 1}}
	event := StoredEvent{Account: harness.account, EventID: "e", Sequence: 1, Kind: protocolnotification.KindServiceNotice, LogicalMailbox: harness.mailbox, ThreadID: "t", MessageID: "m", Sender: "Plainpost Sync", Subject: "Hidden under off"}
	if delivered, err := harness.producer.PublishEvent(context.Background(), event); err != nil || !delivered {
		t.Fatal(delivered, err)
	}
	content := harness.openFirstSubmission(t).Content
	if content.Subject != protocolnotification.KindServiceNotice.GenericText() {
		t.Fatalf("content = %#v", content)
	}
}

// A recovery key's use has its own words under the generic policy: it isn't an erase warning.
func TestARecoveryNoticeSaysWhatHappenedUnderTheGenericPolicy(t *testing.T) {
	text := protocolnotification.KindRecoveryKeyUsed.GenericText()
	if strings.Contains(text, "erase") || !strings.Contains(text, "recovery key") {
		t.Fatalf("generic text = %q", text)
	}
	if !protocolnotification.KindRecoveryKeyUsed.AlwaysDelivered() {
		t.Fatal("off silences it")
	}
	if kind, ok := protocolnotification.ParseKind("recovery_key_used"); !ok || kind != protocolnotification.KindRecoveryKeyUsed || byte(kind) != 7 {
		t.Fatalf("kind = %v, %v", kind, ok)
	}
}

func TestPlainTextCleansHTMLAndQuotedHistory(t *testing.T) {
	got := PlainText("<p>Reminder&nbsp;<b>due</b></p><script>steal()</script>\nsoon\n> quoted history")
	if got != "Reminder due soon" {
		t.Fatalf("PlainText = %q", got)
	}
}
