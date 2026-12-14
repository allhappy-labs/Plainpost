package scheduledmail

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// liveFollowUps adds the follow-up handler and the reply hook to the live Send Later
// harness: the real worker, repository and ingest commit; only the provider is a fake.
type liveFollowUps struct {
	*liveSend
	handler  *FollowUpHandler
	hook     *switchableHook
	revision map[string]uint64 // the provider mailbox's committed projection revision
}

// switchableHook is the reply hook, failing on demand after it ran (its writes roll back
// with its savepoint, as for any contained hook error).
type switchableHook struct {
	*FollowUpReplyHook
	fail bool
}

func (h *switchableHook) OnInbound(ctx context.Context, tx ingest.Tx, messages []ingest.InboundMessage) (ingest.Effects, error) {
	effects, err := h.FollowUpReplyHook.OnInbound(ctx, tx, messages)
	if err == nil && h.fail {
		err = errors.New("follow-up hook failed")
	}
	return effects, err
}

func newLiveFollowUps(t *testing.T) *liveFollowUps {
	t.Helper()
	l := &liveFollowUps{liveSend: newLiveSend(t), revision: map[string]uint64{}}
	l.handler = &FollowUpHandler{Drafts: l.repository, FollowUps: l.repository, Holds: l.repository, Jobs: l.repository,
		Tx: l.repository, Events: notification.EventPublisher{Sealer: l.repository.ContentSealer()}, Now: func() time.Time { return l.clock }}
	l.registry.Register(l.handler)
	ctx := context.Background()
	for _, box := range []string{"INBOX", "ALL", "SENT", "DRAFTS"} {
		if err := l.repository.EnsureProviderMailbox(ctx, l.account, l.logical, box, 1); err != nil {
			t.Fatal(err)
		}
		// Hooks run only once the mailbox's baseline is complete.
		l.commit(t, box, true, []mail.Message{l.message("m-"+box, "t-"+box, "<base-"+box+"@x>", "old@example.test", l.clock.Add(-48*time.Hour))})
	}
	for box, role := range map[string]provider.SpecialUse{"INBOX": provider.SpecialUseInbox, "SENT": provider.SpecialUseSent, "DRAFTS": provider.SpecialUseDrafts} {
		if err := l.repository.EnsureProviderMailboxRole(ctx, l.account, l.logical, box, 1, role); err != nil {
			t.Fatal(err)
		}
	}
	hooks := ingest.NewRegistry()
	l.hook = &switchableHook{FollowUpReplyHook: &FollowUpReplyHook{FollowUps: l.repository, Jobs: l.repository}}
	hooks.Register(l.hook)
	l.repository.SetIngestRegistry(hooks)
	return l
}

func (l *liveFollowUps) message(id, thread, rfc, from string, received time.Time, inReplyTo ...string) mail.Message {
	return mail.Message{ID: mail.MessageID(id), ThreadID: mail.ThreadID(thread), Sender: from, Recipients: []string{"me@example.test"},
		Subject: "Re: Plans", Body: id, ReceivedAt: received, RFCMessageID: rfc, InReplyTo: inReplyTo,
		From: []mail.Address{{Mailbox: from}}}
}

// commit is one provider page of box: the messages, each a new membership there.
func (l *liveFollowUps) commit(t *testing.T, box string, baseline bool, messages []mail.Message, memberOnly ...mail.MessageID) {
	t.Helper()
	expected := l.revision[box]
	delta := mail.ProviderDelta{LogicalMailbox: l.logical, Provider: mail.ProviderMailbox{ID: box, Epoch: 1},
		ExpectedRevision: expected, Revision: expected + 1, ExpectedCursor: cursor(expected), Cursor: cursor(expected + 1),
		BaselineComplete: baseline, Messages: messages}
	ids := memberOnly
	for _, message := range messages {
		ids = append(ids, message.ID)
	}
	for _, id := range ids {
		delta.Memberships = append(delta.Memberships, mail.Membership{LogicalMailbox: l.logical, Provider: delta.Provider,
			RawID: box + "-" + string(id), MessageID: id})
	}
	if _, err := l.repository.CommitProjectionDelta(context.Background(), l.account, delta); err != nil {
		t.Fatalf("commit %s page %d = %v", box, expected+1, err)
	}
	l.revision[box] = expected + 1
}

func cursor(revision uint64) string {
	if revision == 0 {
		return ""
	}
	return fmt.Sprintf("cursor-%d", revision)
}

func (l *liveFollowUps) scheduleFollowUp(t *testing.T, jobID string, sent bool, due time.Time) {
	t.Helper()
	l.apply(t, scheduler.SignedOperation{Operation: scheduler.OperationSchedule, JobID: jobID, JobKind: scheduler.KindFollowUp, DueAt: &due,
		Payload: []byte(fmt.Sprintf(`{"follow_up_id":"f1","draft_id":"drf_a","alerts":true,"sent":%t,"to":["Ada Lovelace <ada@example.test>"],"subject":"Plans"}`, sent))})
}

func (l *liveFollowUps) apply(t *testing.T, op scheduler.SignedOperation) {
	t.Helper()
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	key := op.Operation + "-" + op.JobID
	op.IdempotencyKey, op.Digest, op.Device, op.LogicalMailbox, op.AuthorityEpoch = key, sha256.Sum256([]byte(key)), device, l.logical, 1
	if result, err := l.repository.ApplyScheduledJobOperation(context.Background(), l.account, op, l.registry); err != nil || result.State != scheduler.ResultApplied {
		t.Fatalf("%s %s = %#v, %v", op.Operation, op.JobID, result, err)
	}
}

func (l *liveFollowUps) followUp(t *testing.T) postgres.FollowUp {
	t.Helper()
	followUp, err := l.repository.FollowUpByID(context.Background(), l.account, "f1")
	if err != nil {
		t.Fatal(err)
	}
	return followUp
}

// Send Later with Remind Me: the Sent copy, then the reply, arrive, so the reminder ends
// without a push, and the reply seen again changes nothing.
func TestLiveAReplyToAScheduledSendEndsItsReminderOnce(t *testing.T) {
	l := newLiveFollowUps(t)
	l.seedDraft(t, "drf_a")
	l.schedule(t, "job-1", "drf_a")
	l.scheduleFollowUp(t, "fjob-1", false, l.due.Add(24*time.Hour))
	l.clock = l.due
	l.runOnce(t)
	if l.jobState(t, "job-1") != "done" || l.followUp(t).SentAt == nil {
		t.Fatalf("send job %s, follow-up %#v", l.jobState(t, "job-1"), l.followUp(t))
	}
	reply := l.message("msg-reply", "thr-1", "<reply@ada>", "ada@example.test", l.clock.Add(time.Hour))
	sentCopy := l.message("msg-sent", "thr-1", "<drf_a@plainpost.local>", "me@example.test", l.clock)
	l.commit(t, "SENT", false, []mail.Message{sentCopy})
	l.commit(t, "INBOX", false, []mail.Message{reply})
	if followUp := l.followUp(t); followUp.State != postgres.FollowUpSatisfied || followUp.ThreadID != "thr-1" || followUp.SentMessageID != "msg-sent" {
		t.Fatalf("follow-up = %#v", followUp)
	}
	if l.jobState(t, "fjob-1") != "cancelled" {
		t.Fatalf("reminder job = %s", l.jobState(t, "fjob-1"))
	}
	l.commit(t, "ALL", false, nil, "msg-reply") // the reply joins another mailbox: a new membership
	l.clock = l.due.Add(25 * time.Hour)
	l.runOnce(t)
	if followUp := l.followUp(t); followUp.State != postgres.FollowUpSatisfied {
		t.Fatalf("follow-up = %#v", followUp)
	}
	if pushes := l.pushes(t); len(pushes) != 1 || pushes[0] != "scheduled_send_sent: Sent to Ada" {
		t.Fatalf("pushes = %q", pushes)
	}
}

// No reply, and only your own message on the thread: one push, a parked job listing it in
// Follow-ups, and Dismiss from a device ends it.
func TestLiveAReminderWithNoReplyAlertsOnceAndIsDismissedFromFollowUps(t *testing.T) {
	l := newLiveFollowUps(t)
	l.seedDraft(t, "drf_a")
	due := l.clock.Add(time.Hour)
	l.scheduleFollowUp(t, "fjob-1", true, due)
	own := l.message("msg-own", "thr-1", "<own@me>", "me@example.test", l.clock.Add(time.Minute), "<drf_a@plainpost.local>")
	l.commit(t, "INBOX", false, []mail.Message{own})
	l.clock = due
	l.runOnce(t)
	l.runOnce(t)
	parked := parkedJobID("f1", due)
	if followUp := l.followUp(t); followUp.State != postgres.FollowUpDue || followUp.JobID != parked {
		t.Fatalf("follow-up = %#v", followUp)
	}
	var state string
	var parkedDue time.Time
	var payload []byte
	if err := l.pool.QueryRow(context.Background(), "SELECT state,due_at,payload FROM node_scheduled_jobs WHERE account_id=$1 AND id=$2", l.account.String(), parked).Scan(&state, &parkedDue, &payload); err != nil {
		t.Fatal(err)
	}
	if state != "scheduled" || !parkedDue.Equal(postgres.ParkedDueAt) || !strings.Contains(string(payload), `"due":true`) || l.jobState(t, "fjob-1") != "done" {
		t.Fatalf("parked %s %s %s; reminder job %s", state, parkedDue, payload, l.jobState(t, "fjob-1"))
	}
	if pushes := l.pushes(t); len(pushes) != 1 || pushes[0] != "follow_up_due: No reply from Ada yet" {
		t.Fatalf("pushes = %q", pushes)
	}
	l.apply(t, scheduler.SignedOperation{Operation: scheduler.OperationCancel, JobID: parked})
	if followUp := l.followUp(t); followUp.State != postgres.FollowUpDismissed || l.jobState(t, parked) != "cancelled" {
		t.Fatalf("after dismiss: %#v, parked %s", l.followUp(t), l.jobState(t, parked))
	}
}

// The Node restarting across both times: the send retries because the lane isn't ready, and
// the reminder that comes due meanwhile waits for it instead of ending unsent.
func TestLiveAReminderWaitsForItsScheduledSendToGoOut(t *testing.T) {
	l := newLiveFollowUps(t)
	l.seedDraft(t, "drf_a")
	l.schedule(t, "job-1", "drf_a")
	l.scheduleFollowUp(t, "fjob-1", false, l.due.Add(time.Minute))
	unavailable := fmt.Errorf("%w: %w", ingest.ErrMailboxUnavailable, fmt.Errorf("sync runtime client API is unavailable"))
	l.runner.errs = []error{unavailable, unavailable}
	l.clock = l.due
	l.runOnce(t) // the send: lane not ready
	l.clock = l.due.Add(61 * time.Second)
	l.runOnce(t) // the send again (not ready), then the reminder, which waits
	if len(l.runner.ops) != 0 || l.followUp(t).State != postgres.FollowUpPending || l.jobState(t, "fjob-1") != "scheduled" {
		t.Fatalf("ops=%d follow-up=%s job=%s", len(l.runner.ops), l.followUp(t).State, l.jobState(t, "fjob-1"))
	}
	l.clock = l.clock.Add(scheduler.Backoff(2) + time.Second)
	l.runOnce(t) // the send goes out; the reminder, now past due with no reply, comes due
	if len(l.runner.ops) != 1 || l.followUp(t).State != postgres.FollowUpDue || l.jobState(t, "fjob-1") != "done" {
		t.Fatalf("ops=%d follow-up=%s job=%s", len(l.runner.ops), l.followUp(t).State, l.jobState(t, "fjob-1"))
	}
	pushes := l.pushes(t)
	if len(pushes) != 2 || !strings.HasPrefix(pushes[0], "scheduled_send_") || pushes[1] != "follow_up_due: No reply from Ada yet" {
		t.Fatalf("pushes = %q", pushes)
	}
}

// dueOnce brings the reminder due and runs the worker.
func (l *liveFollowUps) dueOnce(t *testing.T, due time.Time) {
	t.Helper()
	l.clock = due
	l.runOnce(t)
}

// sendNow is a device's ordinary send of the draft: it leaves the draft delete_pending, its
// deletion time the moment it went out.
func (l *liveFollowUps) sendNow(t *testing.T, draft mail.Draft) time.Time {
	t.Helper()
	next := draft.Clone()
	next.Revision++
	wentOut := l.clock
	next.SyncState, next.DeletedAt = mail.DraftDeletePending, &wentOut
	if err := l.repository.SaveDraft(context.Background(), l.account, next, draft.Revision); err != nil {
		t.Fatal(err)
	}
	return wentOut
}

// Remind Me on an ordinary send reaches the Node after the reply did: the clock starts when
// the message went out, the Sent copy is attached, and at the due time the reply already in
// the projection ends the reminder without a push.
func TestLiveAReplyIngestedBeforeTheReminderStillCounts(t *testing.T) {
	l := newLiveFollowUps(t)
	wentOut := l.sendNow(t, l.seedDraft(t, "drf_a"))
	l.commit(t, "SENT", false, []mail.Message{l.message("msg-sent", "thr-1", "<drf_a@plainpost.local>", "me@example.test", wentOut)})
	l.commit(t, "INBOX", false, []mail.Message{l.message("msg-reply", "thr-1", "<reply@ada>", "ada@example.test", wentOut.Add(time.Minute), "<drf_a@plainpost.local>")})
	l.clock = wentOut.Add(5 * time.Minute)
	due := l.clock.Add(time.Hour)
	l.scheduleFollowUp(t, "fjob-1", true, due)
	if followUp := l.followUp(t); followUp.SentAt == nil || !followUp.SentAt.Equal(wentOut) || followUp.ThreadID != "thr-1" || followUp.SentMessageID != "msg-sent" {
		t.Fatalf("follow-up = %#v; want the send time %v and the Sent copy", followUp, wentOut)
	}
	l.dueOnce(t, due)
	if l.followUp(t).State != postgres.FollowUpSatisfied || l.jobState(t, "fjob-1") != "done" || len(l.pushes(t)) != 0 {
		t.Fatalf("state=%s job=%s pushes=%q", l.followUp(t).State, l.jobState(t, "fjob-1"), l.pushes(t))
	}
}

// A reply with no In-Reply-To or References, ingested before the Sent copy that names its
// thread, counts at the due time.
func TestLiveAHeaderlessReplyInAnEarlierPageCountsAtTheDueTime(t *testing.T) {
	l := newLiveFollowUps(t)
	l.seedDraft(t, "drf_a")
	due := l.clock.Add(time.Hour)
	l.scheduleFollowUp(t, "fjob-1", true, due)
	l.commit(t, "INBOX", false, []mail.Message{l.message("msg-reply", "thr-1", "<reply@ada>", "ada@example.test", l.clock.Add(time.Minute))})
	l.commit(t, "SENT", false, []mail.Message{l.message("msg-sent", "thr-1", "<drf_a@plainpost.local>", "me@example.test", l.clock)})
	if followUp := l.followUp(t); followUp.State != postgres.FollowUpPending || followUp.ThreadID != "thr-1" {
		t.Fatalf("follow-up = %#v", followUp)
	}
	l.dueOnce(t, due)
	if l.followUp(t).State != postgres.FollowUpSatisfied || len(l.pushes(t)) != 0 {
		t.Fatalf("state=%s pushes=%q", l.followUp(t).State, l.pushes(t))
	}
}

// A reply the hook failed on (its writes rolled back with its savepoint) counts at the due time.
func TestLiveAReplyTheHookMissedCountsAtTheDueTime(t *testing.T) {
	l := newLiveFollowUps(t)
	l.seedDraft(t, "drf_a")
	due := l.clock.Add(time.Hour)
	l.scheduleFollowUp(t, "fjob-1", true, due)
	l.hook.fail = true
	l.commit(t, "INBOX", false, []mail.Message{l.message("msg-reply", "own-thread", "<reply@ada>", "ada@example.test", l.clock.Add(time.Minute), "<drf_a@plainpost.local>")})
	if l.followUp(t).State != postgres.FollowUpPending || l.jobState(t, "fjob-1") != "scheduled" {
		t.Fatalf("the failed hook changed the follow-up: %s", l.followUp(t).State)
	}
	l.dueOnce(t, due)
	if l.followUp(t).State != postgres.FollowUpSatisfied || len(l.pushes(t)) != 0 {
		t.Fatalf("state=%s pushes=%q", l.followUp(t).State, l.pushes(t))
	}
}

// The user's other addresses (the provider identity, the SMTP login) and anything in Sent
// never answer a reminder, at ingest or at the due time (also when the hook missed them).
func TestLiveOwnAddressesAndSentNeverAnswerAReminder(t *testing.T) {
	for _, hookFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("hook fails %t", hookFails), func(t *testing.T) {
			l := newLiveFollowUps(t)
			ctx := context.Background()
			for _, statement := range []string{
				`INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username) VALUES($1,$2,'gmail','login@example.test','Me.Alias@example.test')`,
				`INSERT INTO node_provider_imports(account_id,logical_mailbox,provider_identity_normalized,provider_kind,credential_digest,generation) VALUES($1,$2,'me@gmail.example','gmail',decode(repeat('00',32),'hex'),1)`,
			} {
				if _, err := l.pool.Exec(ctx, statement, l.account.String(), l.logical.Bytes()); err != nil {
					t.Fatal(err)
				}
			}
			l.seedDraft(t, "drf_a")
			due := l.clock.Add(time.Hour)
			l.scheduleFollowUp(t, "fjob-1", true, due)
			l.hook.fail = hookFails
			l.commit(t, "INBOX", false, []mail.Message{
				l.message("msg-alias", "own-1", "<alias@me>", "me.alias@example.test", l.clock.Add(time.Minute), "<drf_a@plainpost.local>"),
				l.message("msg-identity", "own-2", "<identity@me>", "ME@gmail.example", l.clock.Add(2*time.Minute), "<drf_a@plainpost.local>"),
			})
			l.commit(t, "SENT", false, []mail.Message{l.message("msg-in-sent", "own-3", "<other@me>", "someone@elsewhere.example", l.clock.Add(3*time.Minute), "<drf_a@plainpost.local>")})
			if l.followUp(t).State != postgres.FollowUpPending {
				t.Fatalf("an own message satisfied it at ingest: %s", l.followUp(t).State)
			}
			l.dueOnce(t, due)
			if pushes := l.pushes(t); l.followUp(t).State != postgres.FollowUpDue || len(pushes) != 1 || pushes[0] != "follow_up_due: No reply from Ada yet" {
				t.Fatalf("state=%s pushes=%q", l.followUp(t).State, pushes)
			}
		})
	}
}

// Cancelling a scheduled send ends the reminder waiting for it: dismissed, its job cancelled,
// nothing left open.
func TestLiveCancellingAScheduledSendEndsItsReminder(t *testing.T) {
	l := newLiveFollowUps(t)
	l.seedDraft(t, "drf_a")
	l.schedule(t, "job-1", "drf_a")
	l.scheduleFollowUp(t, "fjob-1", false, l.due.Add(time.Hour))
	l.apply(t, scheduler.SignedOperation{Operation: scheduler.OperationCancel, JobID: "job-1"})
	if l.followUp(t).State != postgres.FollowUpDismissed || l.jobState(t, "fjob-1") != "cancelled" {
		t.Fatalf("follow-up %s, job %s", l.followUp(t).State, l.jobState(t, "fjob-1"))
	}
	var open bool
	if err := l.repository.Transact(context.Background(), func(tx pgx.Tx) error {
		var err error
		open, err = l.repository.OpenFollowUpsExist(context.Background(), tx, l.account, l.logical)
		return err
	}); err != nil || open {
		t.Fatalf("open follow-ups after the cancel: %t, %v", open, err)
	}
}

// A send that may have gone (its outcome uncertain) never starts its reminder's clock, but
// its Sent copy proves it went: the reminder then works as for any sent message.
func TestLiveASentCopyOfAnUncertainSendStartsItsReminder(t *testing.T) {
	l := newLiveFollowUps(t)
	l.seedDraft(t, "drf_a")
	l.schedule(t, "job-1", "drf_a")
	reminderDue := l.due.Add(time.Hour)
	l.scheduleFollowUp(t, "fjob-1", false, reminderDue)
	l.runner.err = errors.New("connection reset after DATA") // the submit started: uncertain
	l.clock = l.due
	l.runOnce(t)
	if l.jobState(t, "job-1") != "failed" || l.followUp(t).SentAt != nil {
		t.Fatalf("send job %s, follow-up sent at %v", l.jobState(t, "job-1"), l.followUp(t).SentAt)
	}
	l.commit(t, "SENT", false, []mail.Message{l.message("msg-sent", "thr-1", "<drf_a@plainpost.local>", "me@example.test", l.due)})
	if followUp := l.followUp(t); followUp.SentAt == nil || !followUp.SentAt.Equal(l.due) || followUp.ThreadID != "thr-1" {
		t.Fatalf("follow-up = %#v", followUp)
	}
	l.dueOnce(t, reminderDue)
	pushes := l.pushes(t)
	if l.followUp(t).State != postgres.FollowUpDue || len(pushes) != 2 || pushes[0] != "scheduled_send_failed: "+uncertainPreview || pushes[1] != "follow_up_due: No reply from Ada yet" {
		t.Fatalf("state=%s pushes=%q", l.followUp(t).State, pushes)
	}
}

func (l *liveFollowUps) applyResult(t *testing.T, op scheduler.SignedOperation) string {
	t.Helper()
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	key := fmt.Sprintf("%s-%s-%d", op.Operation, op.JobID, time.Now().UnixNano())
	op.IdempotencyKey, op.Digest, op.Device, op.LogicalMailbox, op.AuthorityEpoch = key, sha256.Sum256([]byte(key)), device, l.logical, 1
	result, err := l.repository.ApplyScheduledJobOperation(context.Background(), l.account, op, l.registry)
	if err != nil {
		t.Fatal(err)
	}
	return result.State
}

// A reminder waiting for a scheduled send comes due after it: a reminder at or before the
// send time is refused, and so is moving the send to or past its reminder.
func TestLiveAReminderAndItsSendKeepTheirOrder(t *testing.T) {
	l := newLiveFollowUps(t)
	l.seedDraft(t, "drf_a")
	l.schedule(t, "job-1", "drf_a")
	payload := []byte(`{"follow_up_id":"f1","draft_id":"drf_a","alerts":true,"sent":false}`)
	atSend := l.due
	if state := l.applyResult(t, scheduler.SignedOperation{Operation: scheduler.OperationSchedule, JobID: "fjob-1", JobKind: scheduler.KindFollowUp, DueAt: &atSend, Payload: payload}); state != scheduler.ResultRejected {
		t.Fatalf("a reminder at the send time = %s", state)
	}
	l.scheduleFollowUp(t, "fjob-1", false, l.due.Add(time.Hour))
	late := l.due.Add(time.Hour)
	if state := l.applyResult(t, scheduler.SignedOperation{Operation: scheduler.OperationUpdate, JobID: "job-1", DueAt: &late}); state != scheduler.ResultRejected {
		t.Fatalf("moving the send to its reminder = %s", state)
	}
	earlier := l.due.Add(30 * time.Minute)
	if state := l.applyResult(t, scheduler.SignedOperation{Operation: scheduler.OperationUpdate, JobID: "job-1", DueAt: &earlier}); state != scheduler.ResultApplied {
		t.Fatalf("moving the send before its reminder = %s", state)
	}
}

// The provider's Drafts copy of a scheduled message shares its Message-ID but was never sent:
// it starts no clock and attaches no thread, so the reminder keeps waiting for the send (it
// must still come due after it) and a cancel of the send still ends it.
func TestLiveTheDraftsCopyIsNeverTheSentCopy(t *testing.T) {
	l := newLiveFollowUps(t)
	l.seedDraft(t, "drf_a")
	l.schedule(t, "job-1", "drf_a")
	l.commit(t, "DRAFTS", false, []mail.Message{l.message("msg-draft", "thr-draft", "<drf_a@plainpost.local>", "me@example.test", l.clock.Add(-time.Hour))})
	atSend := l.due
	if state := l.applyResult(t, scheduler.SignedOperation{Operation: scheduler.OperationSchedule, JobID: "fjob-0", JobKind: scheduler.KindFollowUp, DueAt: &atSend,
		Payload: []byte(`{"follow_up_id":"f1","draft_id":"drf_a","alerts":true,"sent":false}`)}); state != scheduler.ResultRejected {
		t.Fatalf("a reminder at the send time, with only a Drafts copy = %s", state)
	}
	l.scheduleFollowUp(t, "fjob-1", false, l.due.Add(time.Hour))
	l.commit(t, "DRAFTS", false, []mail.Message{l.message("msg-draft-2", "thr-draft", "<drf_a@plainpost.local>", "me@example.test", l.clock)})
	if followUp := l.followUp(t); followUp.SentAt != nil || followUp.ThreadID != "" || followUp.SentMessageID != "" {
		t.Fatalf("the Drafts copy was taken as the Sent copy: %#v", followUp)
	}
	l.apply(t, scheduler.SignedOperation{Operation: scheduler.OperationCancel, JobID: "job-1"})
	if l.followUp(t).State != postgres.FollowUpDismissed || l.jobState(t, "fjob-1") != "cancelled" {
		t.Fatalf("after the cancel: %s, job %s", l.followUp(t).State, l.jobState(t, "fjob-1"))
	}
}

// Remind Me after an ordinary send, with both the Drafts copy and the Sent copy ingested:
// the Sent copy is the one attached, and its time starts the clock.
func TestLiveASentReminderPicksTheSentCopyOverTheDraftsCopy(t *testing.T) {
	l := newLiveFollowUps(t)
	l.seedDraft(t, "drf_a")
	sentAt := l.clock.Add(-time.Hour)
	l.commit(t, "DRAFTS", false, []mail.Message{l.message("msg-draft", "thr-draft", "<drf_a@plainpost.local>", "me@example.test", l.clock.Add(-2*time.Hour))})
	l.commit(t, "SENT", false, []mail.Message{l.message("msg-sent", "thr-sent", "<drf_a@plainpost.local>", "me@example.test", sentAt)})
	l.scheduleFollowUp(t, "fjob-1", true, l.clock.Add(time.Hour))
	if followUp := l.followUp(t); followUp.SentAt == nil || !followUp.SentAt.Equal(sentAt) || followUp.ThreadID != "thr-sent" || followUp.SentMessageID != "msg-sent" {
		t.Fatalf("follow-up = %#v; want the Sent copy", followUp)
	}
}

// A send the provider refused ends the reminder waiting for it, so the draft, back in
// Drafts, can be scheduled again at any later time.
func TestLiveARescheduleAfterADefiniteFailureIsAccepted(t *testing.T) {
	l := newLiveFollowUps(t)
	l.seedDraft(t, "drf_a")
	l.schedule(t, "job-1", "drf_a")
	reminderDue := l.due.Add(time.Hour)
	l.scheduleFollowUp(t, "fjob-1", false, reminderDue)
	l.runner.outcome = provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeRecipientRejected, SentCopy: provider.SentCopyNotApplicable}
	l.clock = l.due
	l.runOnce(t)
	if l.jobState(t, "job-1") != "failed" || l.followUp(t).State != postgres.FollowUpDismissed || l.jobState(t, "fjob-1") != "cancelled" {
		t.Fatalf("send %s, reminder %s, its job %s", l.jobState(t, "job-1"), l.followUp(t).State, l.jobState(t, "fjob-1"))
	}
	later := reminderDue.Add(time.Hour)
	if state := l.applyResult(t, scheduler.SignedOperation{Operation: scheduler.OperationSchedule, JobID: "job-2", JobKind: scheduler.KindScheduledSend, DueAt: &later,
		Payload: []byte(`{"draft_id":"drf_a","to":["Ada Lovelace <ada@example.test>"],"subject":"Plans"}`)}); state != scheduler.ResultApplied {
		t.Fatalf("rescheduling after the refusal = %s", state)
	}
}
