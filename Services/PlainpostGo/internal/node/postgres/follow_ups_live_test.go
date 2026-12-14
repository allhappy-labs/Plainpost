package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The checks inside Transact closures return errors rather than calling t.Fatalf: a Fatalf
// there leaves the transaction open and the schema cleanup then waits for it.

func TestLiveFollowUpLifecycle(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	other := logicalMailboxID(t, []byte("abcdefghijabcdefghijabcdefghij12"))
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, other, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	due := time.Date(2026, 10, 20, 6, 0, 0, 0, time.UTC)
	row := FollowUp{
		AccountID: liveAccount, FollowUpID: "f1", LogicalMailbox: logical, DraftID: "drf_a",
		RFCMessageID: "<drf_a@plainpost.local>", FromAddress: "me@example.test",
		Recipient: "Ada", Subject: "Plans", DueAt: due, Alerts: true, State: FollowUpPending, JobID: "fjob-1",
	}
	if err := repository.Transact(ctx, func(tx pgx.Tx) error { return repository.UpsertFollowUp(ctx, tx, row) }); err != nil {
		t.Fatal(err)
	}
	got, err := repository.FollowUpByID(ctx, liveAccount, "f1")
	if err != nil || got.JobID != "fjob-1" || got.SentAt != nil || got.State != FollowUpPending || !got.DueAt.Equal(due) ||
		got.LogicalMailbox != logical || got.DraftID != "drf_a" || got.Recipient != "Ada" || got.Subject != "Plans" || !got.Alerts {
		t.Fatalf("FollowUpByID = %#v, %v", got, err)
	}
	sentAt := due.Add(-24 * time.Hour)
	if err := repository.MarkFollowUpsSent(ctx, liveAccount, other, "drf_a", sentAt); err != nil {
		t.Fatal(err)
	}
	if got, _ = repository.FollowUpByID(ctx, liveAccount, "f1"); got.SentAt != nil {
		t.Fatalf("another mailbox's send started this clock: %v", got.SentAt)
	}
	if err := repository.MarkFollowUpsSent(ctx, liveAccount, logical, "drf_a", sentAt); err != nil {
		t.Fatal(err)
	}
	if err := repository.MarkFollowUpsSent(ctx, liveAccount, logical, "drf_a", sentAt.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, _ = repository.FollowUpByID(ctx, liveAccount, "f1"); got.SentAt == nil || !got.SentAt.Equal(sentAt) {
		t.Fatalf("sent_at = %v; the first send time sticks", got.SentAt)
	}
	seedMailboxCopy(t, repository, other, "SENT", provider.SpecialUseSent, "msg-elsewhere", "thr-elsewhere", "<drf_a@plainpost.local>", sentAt)
	seedMailboxCopy(t, repository, logical, "DRAFTS", provider.SpecialUseDrafts, "msg-draft", "thr-draft", "<drf_a@plainpost.local>", sentAt)
	seedMailboxCopy(t, repository, logical, "SENT", provider.SpecialUseSent, "msg-sent", "thr-9", "<drf_a@plainpost.local>", sentAt)
	seedMailboxCopy(t, repository, logical, "SENT", provider.SpecialUseSent, "msg-other", "thr-other", "<drf_a@plainpost.local>", sentAt)
	err = repository.Transact(ctx, func(tx pgx.Tx) error {
		if jobs, err := repository.PendingFollowUpJobs(ctx, tx, liveAccount, "drf_a"); err != nil || len(jobs) != 1 || jobs[0] != "fjob-1" {
			return fmt.Errorf("PendingFollowUpJobs = %v, %v", jobs, err)
		}
		// A Sent copy with the same Message-ID in another mailbox is not this follow-up's.
		if err := repository.AttachFollowUpThread(ctx, tx, liveAccount, other, "<drf_a@plainpost.local>", "thr-elsewhere", "msg-elsewhere", time.Time{}); err != nil {
			return err
		}
		// The provider's Drafts copy shares the Message-ID but is not the Sent copy.
		if err := repository.AttachFollowUpThread(ctx, tx, liveAccount, logical, "<drf_a@plainpost.local>", "thr-draft", "msg-draft", time.Time{}); err != nil {
			return err
		}
		if err := repository.AttachFollowUpThread(ctx, tx, liveAccount, logical, "<drf_a@plainpost.local>", "thr-9", "msg-sent", time.Time{}); err != nil {
			return err
		}
		// A second Sent copy (another provider view of the same message) does not move it.
		if err := repository.AttachFollowUpThread(ctx, tx, liveAccount, logical, "<drf_a@plainpost.local>", "thr-other", "msg-other", time.Time{}); err != nil {
			return err
		}
		if byThread, err := repository.FollowUpsAnsweredBy(ctx, tx, liveAccount, FollowUpReply{LogicalMailbox: logical, RFCMessageID: "<reply@x>", ThreadID: "thr-9"}); err != nil || len(byThread) != 1 || byThread[0].SentMessageID != "msg-sent" || byThread[0].ThreadID != "thr-9" {
			return fmt.Errorf("by thread = %#v, %v", byThread, err)
		}
		if byReference, err := repository.FollowUpsAnsweredBy(ctx, tx, liveAccount, FollowUpReply{LogicalMailbox: logical, RFCMessageID: "<reply@y>", ThreadID: "other", References: []string{"<drf_a@plainpost.local>"}}); err != nil || len(byReference) != 1 {
			return fmt.Errorf("by reference = %#v, %v", byReference, err)
		}
		if elsewhere, err := repository.FollowUpsAnsweredBy(ctx, tx, liveAccount, FollowUpReply{LogicalMailbox: other, RFCMessageID: "<reply@w>", ThreadID: "thr-9", References: []string{"<drf_a@plainpost.local>"}}); err != nil || len(elsewhere) != 0 {
			return fmt.Errorf("a message in another mailbox = %#v, %v", elsewhere, err)
		}
		if unrelated, err := repository.FollowUpsAnsweredBy(ctx, tx, liveAccount, FollowUpReply{LogicalMailbox: logical, RFCMessageID: "<reply@z>"}); err != nil || len(unrelated) != 0 {
			return fmt.Errorf("an unrelated message (no thread, no references) = %#v, %v", unrelated, err)
		}
		if sentCopy, err := repository.FollowUpsAnsweredBy(ctx, tx, liveAccount, FollowUpReply{LogicalMailbox: logical, RFCMessageID: "<drf_a@plainpost.local>", ThreadID: "thr-9"}); err != nil || len(sentCopy) != 0 {
			return fmt.Errorf("the Sent copy is not a reply: %#v, %v", sentCopy, err)
		}
		if moved, err := repository.TransitionFollowUp(ctx, tx, liveAccount, "f1", FollowUpSatisfied, FollowUpDue); err != nil || moved {
			return fmt.Errorf("a transition from a state it is not in = %t, %v", moved, err)
		}
		if moved, err := repository.TransitionFollowUp(ctx, tx, liveAccount, "f1", FollowUpDue, FollowUpPending); err != nil || !moved {
			return fmt.Errorf("to due = %t, %v", moved, err)
		}
		if jobs, err := repository.PendingFollowUpJobs(ctx, tx, liveAccount, "drf_a"); err != nil || len(jobs) != 0 {
			return fmt.Errorf("a due follow-up is not pending: %v, %v", jobs, err)
		}
		return repository.SetFollowUpJob(ctx, tx, liveAccount, "f1", "f1.due.1", due.Add(48*time.Hour), false)
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ = repository.FollowUpByID(ctx, liveAccount, "f1"); got.JobID != "f1.due.1" || got.Alerts || got.State != FollowUpDue || !got.DueAt.Equal(due.Add(48*time.Hour)) {
		t.Fatalf("after SetFollowUpJob = %#v", got)
	}

	// Re-arming (a new reminder time for the same follow-up) makes it pending again with the
	// new job and the current display text, and keeps what was learned: the send time, thread
	// and Sent message.
	rearmed := row
	rearmed.JobID, rearmed.DueAt, rearmed.Subject, rearmed.Recipient = "fjob-2", due.Add(72*time.Hour), "Plans (updated)", "Ada and 1 other"
	err = repository.Transact(ctx, func(tx pgx.Tx) error {
		if err := repository.UpsertFollowUp(ctx, tx, rearmed); err != nil {
			return err
		}
		if moved, err := repository.TransitionFollowUp(ctx, tx, liveAccount, "f1", FollowUpSatisfied, FollowUpPending, FollowUpDue); err != nil || !moved {
			return fmt.Errorf("to satisfied = %t, %v", moved, err)
		}
		if closed, err := repository.FollowUpsAnsweredBy(ctx, tx, liveAccount, FollowUpReply{LogicalMailbox: logical, RFCMessageID: "<reply@x2>", ThreadID: "thr-9"}); err != nil || len(closed) != 0 {
			return fmt.Errorf("a satisfied follow-up is not open: %#v, %v", closed, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ = repository.FollowUpByID(ctx, liveAccount, "f1"); got.JobID != "fjob-2" || got.SentAt == nil || !got.SentAt.Equal(sentAt) || got.ThreadID != "thr-9" ||
		got.SentMessageID != "msg-sent" || got.State != FollowUpSatisfied || got.Subject != "Plans (updated)" || got.Recipient != "Ada and 1 other" {
		t.Fatalf("after re-arm = %#v", got)
	}
	if _, err := repository.FollowUpByID(ctx, liveAccount, "missing"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("missing = %v", err)
	}
}

func TestLiveFollowUpWritesRefuseIncompleteInput(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	err := repository.Transact(ctx, func(tx pgx.Tx) error {
		for name, row := range map[string]FollowUp{
			"no job":     {AccountID: liveAccount, FollowUpID: "f1", LogicalMailbox: logical, DraftID: "drf_a", RFCMessageID: "<drf_a@plainpost.local>", DueAt: time.Now()},
			"no id":      {AccountID: liveAccount, LogicalMailbox: logical, DraftID: "drf_a", RFCMessageID: "<drf_a@plainpost.local>", DueAt: time.Now(), JobID: "j"},
			"no draft":   {AccountID: liveAccount, FollowUpID: "f1", LogicalMailbox: logical, RFCMessageID: "<drf_a@plainpost.local>", DueAt: time.Now(), JobID: "j"},
			"no rfc id":  {AccountID: liveAccount, FollowUpID: "f1", LogicalMailbox: logical, DraftID: "drf_a", DueAt: time.Now(), JobID: "j"},
			"no mailbox": {AccountID: liveAccount, FollowUpID: "f1", DraftID: "drf_a", RFCMessageID: "<drf_a@plainpost.local>", DueAt: time.Now(), JobID: "j"},
		} {
			if err := repository.UpsertFollowUp(ctx, tx, row); !errors.Is(err, mail.ErrConflict) {
				return fmt.Errorf("%s: UpsertFollowUp = %v", name, err)
			}
		}
		if _, err := repository.TransitionFollowUp(ctx, tx, liveAccount, "f1", FollowUpDue); !errors.Is(err, mail.ErrConflict) {
			return fmt.Errorf("a transition with no from-state = %v", err)
		}
		if _, err := repository.FollowUpsAnsweredBy(ctx, tx, liveAccount, FollowUpReply{RFCMessageID: "<r@x>"}); !errors.Is(err, mail.ErrConflict) {
			return fmt.Errorf("a reply with no mailbox = %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.MarkFollowUpsSent(ctx, liveAccount, [32]byte{}, "drf_a", time.Now()); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("MarkFollowUpsSent with no mailbox = %v", err)
	}
}

func TestLiveOpenFollowUpsExistOnlyWhileOneWaitsInThatMailbox(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	other := logicalMailboxID(t, []byte("abcdefghijabcdefghijabcdefghij12"))
	for _, box := range []identity.LogicalMailboxID{logical, other} {
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, box, "INBOX", 1); err != nil {
			t.Fatal(err)
		}
	}
	open := func(box identity.LogicalMailboxID) (exists bool) {
		t.Helper()
		if err := repository.Transact(ctx, func(tx pgx.Tx) error {
			var err error
			exists, err = repository.OpenFollowUpsExist(ctx, tx, liveAccount, box)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return exists
	}
	if open(logical) {
		t.Fatal("no follow-up yet")
	}
	row := FollowUp{AccountID: liveAccount, FollowUpID: "f1", LogicalMailbox: logical, DraftID: "drf_a",
		RFCMessageID: "<drf_a@plainpost.local>", DueAt: time.Now().Add(time.Hour), JobID: "fjob-1"}
	if err := repository.Transact(ctx, func(tx pgx.Tx) error { return repository.UpsertFollowUp(ctx, tx, row) }); err != nil {
		t.Fatal(err)
	}
	if !open(logical) || open(other) {
		t.Fatalf("pending: this mailbox %t, the other %t", open(logical), open(other))
	}
	for _, state := range []string{FollowUpDue, FollowUpSatisfied} {
		if err := repository.Transact(ctx, func(tx pgx.Tx) error {
			_, err := repository.TransitionFollowUp(ctx, tx, liveAccount, "f1", state, FollowUpPending, FollowUpDue)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if want := state == FollowUpDue; open(logical) != want {
			t.Fatalf("%s: open = %t", state, !want)
		}
	}
	if err := repository.Transact(ctx, func(tx pgx.Tx) error {
		_, err := repository.OpenFollowUpsExist(ctx, tx, liveAccount, identity.LogicalMailboxID{})
		if !errors.Is(err, mail.ErrConflict) {
			return fmt.Errorf("no mailbox = %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The follow-up writes added for replies that arrive out of order: a Sent copy attaches only
// to an open follow-up and starts a clock that never started; dismissing a draft's reminders
// ends only those still waiting for its send, with their jobs; the earliest such due time.
func TestLiveFollowUpSentCopiesAndDraftDismissal(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	sentAt := due.Add(-2 * time.Hour)
	copyAt := due.Add(-90 * time.Minute)
	seedMailboxCopy(t, repository, logical, "SENT", provider.SpecialUseSent, "msg-a", "thr-a", "<drf_a@plainpost.local>", copyAt)
	seedMailboxCopy(t, repository, logical, "SENT", provider.SpecialUseSent, "msg-c", "thr-c", "<drf_c@plainpost.local>", copyAt)
	seedMailboxCopy(t, repository, logical, "DRAFTS", provider.SpecialUseDrafts, "msg-b-draft", "thr-b", "<drf_b@plainpost.local>", copyAt)
	insertTestJob(t, repository, logical, "fjob-unsent", "follow_up", "scheduled", `{"follow_up_id":"unsent"}`, due)
	insertTestJob(t, repository, logical, "fjob-sent", "follow_up", "scheduled", `{"follow_up_id":"sent"}`, due)
	err := repository.Transact(ctx, func(tx pgx.Tx) error {
		for _, row := range []FollowUp{
			{AccountID: liveAccount, FollowUpID: "unsent", LogicalMailbox: logical, DraftID: "drf_a", RFCMessageID: "<drf_a@plainpost.local>", DueAt: due.Add(time.Hour), JobID: "fjob-unsent"},
			{AccountID: liveAccount, FollowUpID: "early", LogicalMailbox: logical, DraftID: "drf_a", RFCMessageID: "<drf_a@plainpost.local>", DueAt: due, JobID: "fjob-early"},
			{AccountID: liveAccount, FollowUpID: "sent", LogicalMailbox: logical, DraftID: "drf_a", RFCMessageID: "<drf_a@plainpost.local>", DueAt: due, JobID: "fjob-sent", SentAt: &sentAt},
			{AccountID: liveAccount, FollowUpID: "closed", LogicalMailbox: logical, DraftID: "drf_c", RFCMessageID: "<drf_c@plainpost.local>", DueAt: due, JobID: "fjob-closed"},
		} {
			if err := repository.UpsertFollowUp(ctx, tx, row); err != nil {
				return err
			}
		}
		if earliest, ok, err := repository.EarliestUnsentFollowUpDue(ctx, tx, liveAccount, "drf_a"); err != nil || !ok || !earliest.Equal(due) {
			return fmt.Errorf("earliest unsent = %v %t %v", earliest, ok, err)
		}
		if _, err := repository.TransitionFollowUp(ctx, tx, liveAccount, "closed", FollowUpDismissed, FollowUpPending); err != nil {
			return err
		}
		if err := repository.AttachFollowUpThread(ctx, tx, liveAccount, logical, "<drf_c@plainpost.local>", "thr-c", "msg-c", copyAt); err != nil {
			return err
		}
		if err := repository.AttachFollowUpThread(ctx, tx, liveAccount, logical, "<drf_a@plainpost.local>", "thr-a", "msg-a", copyAt); err != nil {
			return err
		}
		if _, err := repository.TransitionFollowUp(ctx, tx, liveAccount, "early", FollowUpSatisfied, FollowUpPending); err != nil {
			return err
		}
		if dismissed, err := repository.DismissFollowUpsOfDraft(ctx, tx, liveAccount, "drf_a"); err != nil || dismissed != 0 {
			return fmt.Errorf("after the Sent copy every drf_a reminder has a clock: dismissed %d, %v", dismissed, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]*time.Time{"unsent": &copyAt, "sent": &sentAt, "closed": nil} {
		got, err := repository.FollowUpByID(ctx, liveAccount, id)
		if err != nil {
			t.Fatal(err)
		}
		if (want == nil) != (got.SentAt == nil) || (want != nil && !got.SentAt.Equal(*want)) {
			t.Fatalf("%s sent_at = %v, want %v", id, got.SentAt, want)
		}
		if id == "closed" && got.ThreadID != "" {
			t.Fatalf("a dismissed follow-up was attached: %#v", got)
		}
	}
	// A reminder still waiting for its send is dismissed with its job; a sent one is not.
	insertTestJob(t, repository, logical, "fjob-wait", "follow_up", "scheduled", `{"follow_up_id":"wait"}`, due)
	err = repository.Transact(ctx, func(tx pgx.Tx) error {
		if err := repository.UpsertFollowUp(ctx, tx, FollowUp{AccountID: liveAccount, FollowUpID: "wait", LogicalMailbox: logical, DraftID: "drf_b", RFCMessageID: "<drf_b@plainpost.local>", DueAt: due, JobID: "fjob-wait"}); err != nil {
			return err
		}
		// Its only copy is the provider's Drafts copy: no Sent copy, so no clock.
		if _, found, err := repository.IngestedSentCopy(ctx, tx, liveAccount, logical, "<drf_b@plainpost.local>"); err != nil || found {
			return fmt.Errorf("the Drafts copy was found as the Sent copy: %t %v", found, err)
		}
		if err := repository.AttachFollowUpThread(ctx, tx, liveAccount, logical, "<drf_b@plainpost.local>", "thr-b", "msg-b-draft", copyAt); err != nil {
			return err
		}
		if earliest, ok, err := repository.EarliestUnsentFollowUpDue(ctx, tx, liveAccount, "drf_b"); err != nil || !ok || !earliest.Equal(due) {
			return fmt.Errorf("after the Drafts copy, still unsent: %v %t %v", earliest, ok, err)
		}
		if dismissed, err := repository.DismissFollowUpsOfDraft(ctx, tx, liveAccount, "drf_b"); err != nil || dismissed != 1 {
			return fmt.Errorf("dismissed %d, %v", dismissed, err)
		}
		if _, ok, err := repository.EarliestUnsentFollowUpDue(ctx, tx, liveAccount, "drf_b"); err != nil || ok {
			return fmt.Errorf("a dismissed reminder still waits: %t %v", ok, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := repository.FollowUpByID(ctx, liveAccount, "wait"); got.State != FollowUpDismissed {
		t.Fatalf("wait = %s", got.State)
	}
	if state, _ := jobState(t, repository, "fjob-wait"); state != "cancelled" {
		t.Fatalf("its job = %s", state)
	}
	if state, _ := jobState(t, repository, "fjob-sent"); state != "scheduled" {
		t.Fatalf("a sent reminder's job = %s", state)
	}
}

// The due-time reply lookup is served by the 0053 indexes on a mailbox of realistic size
// (thousands of messages of the one account, analyzed): the GIN indexes on In-Reply-To and
// References and the thread index, not a scan of every message of the account.
func TestLiveFollowUpLookupsUseTheReplyIndexes(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_threads(account_id,id) SELECT $1, 't'||n FROM generate_series(1,5000) AS n`, liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document,rfc_message_id,in_reply_to,message_references)
		SELECT $1, 'm'||n, 't'||n, now(), to_tsvector('simple',''), '<m'||n||'@x>', jsonb_build_array('<p'||n||'@x>'), jsonb_build_array('<r'||n||'@x>','<p'||n||'@x>')
		FROM generate_series(1,5000) AS n`, liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "ANALYZE node_messages"); err != nil {
		t.Fatal(err)
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, "EXPLAIN "+followUpReplyInProjectionQuery, liveAccount.String(), logical.Bytes(), time.Now(), "<drf_a@plainpost.local>", "thr-1", "me@example.test")
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(lines, "\n")
	for _, index := range []string{"node_messages_in_reply_to", "node_messages_references", "node_messages_thread"} {
		if !strings.Contains(plan, index) {
			t.Fatalf("the reply lookup does not use %s:\n%s", index, plan)
		}
	}
	// The Sent-copy lookup, made when a reminder is created, finds the message by Message-ID.
	rows, err = tx.Query(ctx, "EXPLAIN "+sentCopyQuery, liveAccount.String(), logical.Bytes(), "<m42@x>")
	if err != nil {
		t.Fatal(err)
	}
	if lines, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		t.Fatal(err)
	}
	if plan := strings.Join(lines, "\n"); !strings.Contains(plan, "node_messages_rfc_message_id") {
		t.Fatalf("the Sent-copy lookup does not use node_messages_rfc_message_id:\n%s", plan)
	}
}

// seedMailboxCopy stores a message with a Message-ID as a member of the logical mailbox's
// provider mailbox box, which holds role (a Sent copy, or the provider's Drafts copy).
func seedMailboxCopy(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, box string, role provider.SpecialUse, messageID, threadID, rfc string, received time.Time) {
	t.Helper()
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, box, 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logical, box, 1, role); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO node_threads(account_id,id) VALUES($1,$2) ON CONFLICT DO NOTHING`, []any{liveAccount.String(), threadID}},
		{`INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document,rfc_message_id) VALUES($1,$2,$3,$4,to_tsvector('simple',''),$5)`, []any{liveAccount.String(), messageID, threadID, received, rfc}},
		{`INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id) VALUES($1,$2,$3,1,$4,$4)`, []any{liveAccount.String(), logical.Bytes(), box, messageID}},
	} {
		if _, err := repository.pool.Exec(ctx, statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
}
