package scheduledmail

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
)

func pendingFollowUp(sentAt time.Time) *fakeFollowUps {
	followUps := newFakeFollowUps()
	followUps.rows["f1"] = postgres.FollowUp{
		FollowUpID: "f1", LogicalMailbox: testLogical, DraftID: "drf_a", RFCMessageID: "<drf_a@plainpost.local>", FromAddress: "me@example.test",
		Recipient: "Ada", SentAt: &sentAt, State: postgres.FollowUpPending, JobID: "fjob-1",
	}
	return followUps
}

func inbound(id, rfc, thread, from string, received time.Time, references ...string) ingest.InboundMessage {
	return ingest.InboundMessage{AccountID: testAccount, MailboxID: testMailbox, MessageID: id, ThreadID: thread, From: from,
		InInbox: true, ReceivedAt: received, RFCMessageID: rfc, References: references}
}

func TestFollowUpReplyHookSatisfiesOnAReplyAndCancelsTheJob(t *testing.T) {
	sent := testNow.Add(-time.Hour)
	followUps, jobs := pendingFollowUp(sent), newFakeJobs()
	hook := &FollowUpReplyHook{FollowUps: followUps, Jobs: jobs}
	sentCopy := inbound("msg-sent", "<drf_a@plainpost.local>", "thr-9", "me@example.test", sent)
	sentCopy.InInbox, sentCopy.InSent = false, true
	reply := inbound("msg-reply", "<reply@ada>", "thr-9", "ada@example.test", testNow)
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{sentCopy, reply}); err != nil {
		t.Fatal(err)
	}
	if followUps.rows["f1"].ThreadID != "thr-9" || followUps.rows["f1"].SentMessageID != "msg-sent" {
		t.Fatalf("thread not attached: %#v", followUps.rows["f1"])
	}
	if followUps.rows["f1"].State != postgres.FollowUpSatisfied || len(jobs.cancelled) != 1 || jobs.cancelled[0] != "fjob-1" {
		t.Fatalf("state=%s cancelled=%v", followUps.rows["f1"].State, jobs.cancelled)
	}
	// The same page committed again, or the reply joining another mailbox (a new membership),
	// changes nothing more: the follow-up is satisfied once and its job cancelled once.
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{sentCopy, reply}); err != nil || len(jobs.cancelled) != 1 {
		t.Fatalf("replay: err=%v cancelled=%v", err, jobs.cancelled)
	}
}

// CAL-7: an out-of-office reply (auto-submitted) neither satisfies the follow-up nor cancels its
// job; the recipient's own reply later still does.
func TestFollowUpReplyHookIgnoresAnAutoReply(t *testing.T) {
	sent := testNow.Add(-time.Hour)
	followUps, jobs := pendingFollowUp(sent), newFakeJobs()
	hook := &FollowUpReplyHook{FollowUps: followUps, Jobs: jobs}
	sentCopy := inbound("msg-sent", "<drf_a@plainpost.local>", "thr-9", "me@example.test", sent)
	sentCopy.InInbox, sentCopy.InSent = false, true
	away := inbound("msg-away", "<away@ada>", "thr-9", "ada@example.test", testNow.Add(-30*time.Minute), "<drf_a@plainpost.local>")
	away.AutoSubmitted = true
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{sentCopy, away}); err != nil {
		t.Fatal(err)
	}
	if followUps.rows["f1"].State != postgres.FollowUpPending || len(jobs.cancelled) != 0 {
		t.Fatalf("auto-reply moved the follow-up: state=%s cancelled=%v", followUps.rows["f1"].State, jobs.cancelled)
	}
	reply := inbound("msg-reply", "<reply@ada>", "thr-9", "ada@example.test", testNow)
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{reply}); err != nil {
		t.Fatal(err)
	}
	if followUps.rows["f1"].State != postgres.FollowUpSatisfied || len(jobs.cancelled) != 1 {
		t.Fatalf("state=%s cancelled=%v", followUps.rows["f1"].State, jobs.cancelled)
	}
}

// A reply listed before the Sent copy in one page (or a page where both arrive together)
// still matches by thread: every Sent copy is attached before any reply is matched.
func TestFollowUpReplyHookAttachesTheSentCopyBeforeMatchingTheSamePage(t *testing.T) {
	sent := testNow.Add(-time.Hour)
	followUps, jobs := pendingFollowUp(sent), newFakeJobs()
	hook := &FollowUpReplyHook{FollowUps: followUps, Jobs: jobs}
	reply := inbound("msg-reply", "<reply@ada>", "thr-9", "ada@example.test", testNow)
	sentCopy := inbound("msg-sent", "<drf_a@plainpost.local>", "thr-9", "me@example.test", sent)
	sentCopy.InInbox, sentCopy.InSent = false, true
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{reply, sentCopy}); err != nil {
		t.Fatal(err)
	}
	if followUps.rows["f1"].State != postgres.FollowUpSatisfied || len(jobs.cancelled) != 1 {
		t.Fatalf("state=%s cancelled=%v", followUps.rows["f1"].State, jobs.cancelled)
	}
}

func TestFollowUpReplyHookMatchesByReferencesWhenThreadsDiffer(t *testing.T) {
	// Generic IMAP: every message is its own thread, so References carry the match. This is
	// also a reply ingested before the Sent copy was seen (no thread attached yet).
	followUps := pendingFollowUp(testNow.Add(-time.Hour))
	hook := &FollowUpReplyHook{FollowUps: followUps, Jobs: newFakeJobs()}
	reply := inbound("msg-reply", "<reply@ada>", "own-thread", "ada@example.test", testNow, "<drf_a@plainpost.local>")
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{reply}); err != nil {
		t.Fatal(err)
	}
	if followUps.rows["f1"].State != postgres.FollowUpSatisfied {
		t.Fatalf("state = %s", followUps.rows["f1"].State)
	}
	followUps = pendingFollowUp(testNow.Add(-time.Hour))
	hook = &FollowUpReplyHook{FollowUps: followUps, Jobs: newFakeJobs()}
	reply = inbound("msg-reply", "<reply@ada>", "own-thread", "ada@example.test", testNow)
	reply.InReplyTo = []string{"<drf_a@plainpost.local>"}
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{reply}); err != nil || followUps.rows["f1"].State != postgres.FollowUpSatisfied {
		t.Fatalf("In-Reply-To: err=%v state=%s", err, followUps.rows["f1"].State)
	}
}

func TestFollowUpReplyHookIgnoresTheSentCopyOwnMessagesAndOlderMail(t *testing.T) {
	sent := testNow.Add(-time.Hour)
	followUps, jobs := pendingFollowUp(sent), newFakeJobs()
	hook := &FollowUpReplyHook{FollowUps: followUps, Jobs: jobs}
	own := inbound("msg-own", "<own@me>", "thr", "Me@Example.test", testNow, "<drf_a@plainpost.local>")
	// Older than the send, e.g. a snoozed reply the Node moves back to Inbox.
	older := inbound("msg-older", "<older@ada>", "thr", "ada@example.test", sent.Add(-time.Minute), "<drf_a@plainpost.local>")
	sentCopy := inbound("msg-sent", "<drf_a@plainpost.local>", "thr", "me@example.test", testNow)
	for _, message := range []ingest.InboundMessage{own, older, sentCopy} {
		if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{message}); err != nil {
			t.Fatal(err)
		}
		if followUps.rows["f1"].State != postgres.FollowUpPending || len(jobs.cancelled) != 0 {
			t.Fatalf("%s changed the follow-up: %s %v", message.MessageID, followUps.rows["f1"].State, jobs.cancelled)
		}
	}
}

func TestFollowUpReplyHookYourOwnReplyDismissesADueFollowUp(t *testing.T) {
	followUps := pendingFollowUp(testNow.Add(-time.Hour))
	row := followUps.rows["f1"]
	row.State, row.JobID = postgres.FollowUpDue, "f1.due.1"
	followUps.rows["f1"] = row
	jobs := newFakeJobs()
	hook := &FollowUpReplyHook{FollowUps: followUps, Jobs: jobs}
	own := inbound("msg-own", "<own@me>", "thr", "me@example.test", testNow, "<drf_a@plainpost.local>")
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{own}); err != nil {
		t.Fatal(err)
	}
	if followUps.rows["f1"].State != postgres.FollowUpDismissed || len(jobs.cancelled) != 1 || jobs.cancelled[0] != "f1.due.1" {
		t.Fatalf("state=%s cancelled=%v", followUps.rows["f1"].State, jobs.cancelled)
	}
}

func TestFollowUpReplyHookStaysInTheMessagesMailbox(t *testing.T) {
	followUps, jobs := pendingFollowUp(testNow.Add(-time.Hour)), newFakeJobs()
	hook := &FollowUpReplyHook{FollowUps: followUps, Jobs: jobs}
	elsewhere := inbound("msg-reply", "<reply@ada>", "thr", "ada@example.test", testNow, "<drf_a@plainpost.local>")
	elsewhere.MailboxID = identityEncode([32]byte{9})
	unreadable := elsewhere
	unreadable.MailboxID = "not a mailbox"
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{elsewhere, unreadable}); err != nil {
		t.Fatal(err)
	}
	if followUps.rows["f1"].State != postgres.FollowUpPending || len(jobs.cancelled) != 0 {
		t.Fatalf("another mailbox's reply changed the follow-up: %s %v", followUps.rows["f1"].State, jobs.cancelled)
	}
}

// A mailbox with no open follow-up costs one query per page, whatever the page holds.
func TestFollowUpReplyHookAsksOnceWhenNothingIsWaiting(t *testing.T) {
	followUps := newFakeFollowUps()
	hook := &FollowUpReplyHook{FollowUps: followUps, Jobs: newFakeJobs()}
	page := []ingest.InboundMessage{
		inbound("m1", "<m1@x>", "t1", "a@example.test", testNow, "<p@x>"),
		inbound("m2", "<m2@x>", "t2", "b@example.test", testNow),
		inbound("m3", "", "t3", "c@example.test", testNow),
	}
	if _, err := hook.OnInbound(context.Background(), nil, page); err != nil {
		t.Fatal(err)
	}
	if followUps.openChecks != 1 || followUps.answeredQueries != 0 {
		t.Fatalf("checks=%d answered queries=%d", followUps.openChecks, followUps.answeredQueries)
	}
}

// The user's own messages are not replies, whichever of their addresses sent them: the
// provider identity or SMTP login, or anything in Sent.
func TestFollowUpReplyHookIgnoresOtherOwnAddressesAndSent(t *testing.T) {
	followUps, jobs := pendingFollowUp(testNow.Add(-time.Hour)), newFakeJobs()
	followUps.own = []string{"me@gmail.example"}
	hook := &FollowUpReplyHook{FollowUps: followUps, Jobs: jobs}
	alias := inbound("msg-alias", "<a@me>", "thr", "Me@Gmail.Example", testNow, "<drf_a@plainpost.local>")
	inSent := inbound("msg-sent-elsewhere", "<b@me>", "thr", "someone@else.example", testNow, "<drf_a@plainpost.local>")
	inSent.InInbox, inSent.InSent = false, true
	for _, message := range []ingest.InboundMessage{alias, inSent} {
		if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{message}); err != nil {
			t.Fatal(err)
		}
		if followUps.rows["f1"].State != postgres.FollowUpPending || len(jobs.cancelled) != 0 {
			t.Fatalf("%s counted as a reply", message.MessageID)
		}
	}
}

// A Sent copy of a send whose outcome was uncertain starts the clock it never got.
func TestFollowUpReplyHookSentCopyStartsAnUnstartedClock(t *testing.T) {
	followUps := pendingFollowUp(testNow)
	row := followUps.rows["f1"]
	row.SentAt = nil
	followUps.rows["f1"] = row
	hook := &FollowUpReplyHook{FollowUps: followUps, Jobs: newFakeJobs()}
	sentAt := testNow.Add(-time.Hour)
	// The provider's Drafts copy shares the Message-ID but was never sent: it starts nothing.
	draftsCopy := inbound("msg-draft", "<drf_a@plainpost.local>", "thr-draft", "me@example.test", sentAt.Add(-time.Hour))
	draftsCopy.InInbox = false
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{draftsCopy}); err != nil {
		t.Fatal(err)
	}
	if got := followUps.rows["f1"]; got.SentAt != nil || got.ThreadID != "" {
		t.Fatalf("the Drafts copy was taken as sent: %#v", got)
	}
	sentCopy := inbound("msg-sent", "<drf_a@plainpost.local>", "thr-9", "me@example.test", sentAt)
	sentCopy.InInbox, sentCopy.InSent = false, true
	if _, err := hook.OnInbound(context.Background(), nil, []ingest.InboundMessage{sentCopy}); err != nil {
		t.Fatal(err)
	}
	if got := followUps.rows["f1"]; got.SentAt == nil || !got.SentAt.Equal(sentAt) || got.ThreadID != "thr-9" {
		t.Fatalf("follow-up = %#v", got)
	}
}
